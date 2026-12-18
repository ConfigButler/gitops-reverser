// SPDX-License-Identifier: Apache-2.0

/*
This file is ported from kustomize-controller's decryptor (https://github.com/fluxcd/kustomize-controller,
internal/decryptor and internal/sops/keyservice at v1.9.6), and changed: age is the only kind of key, the
files are a request's and stay in memory, and no error repeats what SOPS says. Its notice:

Copyright 2020 The Flux authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package folderapply

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/getsops/sops/v3"
	"github.com/getsops/sops/v3/aes"
	"github.com/getsops/sops/v3/age"
	"github.com/getsops/sops/v3/cmd/sops/common"
	"github.com/getsops/sops/v3/cmd/sops/formats"
	"github.com/getsops/sops/v3/config"
	"github.com/getsops/sops/v3/keyservice"
	"github.com/getsops/sops/v3/logging"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/kustomize/api/konfig"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Decryption is how a FolderApplier's encrypted files are opened: spec.decryption.
type Decryption struct {
	// Secret holds the private age keys, in every entry named *.agekey.
	Secret types.NamespacedName
	// Reader reads it, as folder-apply itself and uncached: the key is read for each apply.
	Reader client.Reader
}

const (
	// ageKeyExt is the extension of a Secret entry that holds age keys, as Flux has it.
	ageKeyExt = ".agekey"
	// decryptAnnotation, set to "disabled", has an object applied as it is, encrypted: a custom resource whose
	// own controller decrypts it, for instance. Flux's key, so a folder written for Flux keeps working.
	decryptAnnotation = "kustomize.toolkit.fluxcd.io/decrypt"
	disabledValue     = "disabled"
)

// sopsMarkers are the bytes that tell a file SOPS encrypted, by its format. The binary format is JSON at rest.
func sopsMarkers() map[formats.Format][]byte {
	return map[formats.Format][]byte{
		formats.Binary: []byte("\"mac\": \"ENC["),
		formats.Dotenv: []byte("sops_mac=ENC["),
		formats.Ini:    []byte("[sops]"),
		formats.Json:   []byte("\"mac\": \"ENC["),
		formats.Yaml:   []byte("mac: ENC["),
	}
}

// decryptor opens what SOPS encrypted in the folder of one run. A nil one opens nothing.
//
// It says which file it cannot open and why in words of its own: an error of SOPS can quote a value it
// decrypted (one whose type it cannot read, for instance), and the words end in the claim's status.
type decryptor struct {
	Decryption

	// keys is the key service of the Secret's identities, and keysErr why there is none, once keysRead.
	keys     []keyservice.KeyServiceClient
	keysErr  error
	keysRead bool
	// sources are the files a kustomization reads that were opened before the build, and objects the objects
	// opened after it.
	sources []string
	objects map[objectKey]bool
}

func newDecryptor(d *Decryption) *decryptor {
	if d == nil {
		return nil
	}
	return &decryptor{Decryption: *d, objects: map[objectKey]bool{}}
}

// holds reports whether obj can hold a decrypted value. What a kustomization reads, a patch for instance, can
// end in any object.
func (d *decryptor) holds(obj client.Object) bool {
	return d != nil && (len(d.sources) > 0 || d.objects[keyOf(obj)])
}

// opened reports whether obj is a Secret, or was encrypted itself: GitOps Reverser keeps no content of it.
func (d *decryptor) opened(obj client.Object) bool {
	return isSecret(obj) || (d != nil && d.objects[keyOf(obj)])
}

// decryptSources opens the encrypted files that the kustomizations of dir's build read before the build: the files and envs
// of a secretGenerator, and patches. It returns tree with their content replaced.
func (d *decryptor) decryptSources(
	ctx context.Context, tree []manifestedit.FileContent, dir string,
) ([]manifestedit.FileContent, error) {
	if d == nil {
		return tree, nil
	}
	tree = slices.Clone(tree)
	at := map[string]int{}
	for i, f := range tree {
		at[f.Path] = i
	}
	opened := map[string]bool{}
	open := func(dir, ref string, format formats.Format) error {
		i, found := at[path.Join(dir, ref)]
		if !found || opened[tree[i].Path] || !bytes.Contains(tree[i].Content, sopsMarkers()[format]) {
			return nil // a file that is missing, or outside the request, fails the build
		}
		content, err := d.open(ctx, tree[i].Content, format, format)
		if err != nil {
			return fmt.Errorf("%s: %w", tree[i].Path, err)
		}
		tree[i].Content, opened[tree[i].Path] = content, true
		d.sources = append(d.sources, tree[i].Path)
		return nil
	}

	visited := map[string]bool{}
	var visit func(dir string) error
	visit = func(dir string) error {
		kus := kustomizationAt(tree, at, dir)
		if visited[dir] || kus == nil {
			return nil
		}
		visited[dir] = true
		for _, src := range kustomizationSources(kus) {
			if err := open(dir, src.path, src.format); err != nil {
				return err
			}
		}
		for _, below := range append(slices.Clone(kus.Resources), kus.Components...) {
			if err := visit(folderAt(path.Join(dir, below))); err != nil {
				return err
			}
		}
		return nil
	}
	return tree, visit(dir)
}

// folderAt is a joined path as a folder of the tree; "" is the root of the repository.
func folderAt(p string) string {
	if p == "." {
		return ""
	}
	return p
}

// kustomizationAt is the kustomization of the folder dir, or nil: one that cannot be read fails the build.
func kustomizationAt(tree []manifestedit.FileContent, at map[string]int, dir string) *kustypes.Kustomization {
	for _, name := range konfig.RecognizedKustomizationFileNames() {
		if i, found := at[path.Join(dir, name)]; found {
			var kus kustypes.Kustomization
			if yaml.Unmarshal(tree[i].Content, &kus) != nil {
				return nil
			}
			return &kus
		}
	}
	return nil
}

// source is a file a kustomization reads, and the format it is in when it is encrypted.
type source struct {
	path   string
	format formats.Format
}

func kustomizationSources(kus *kustypes.Kustomization) []source {
	var out []source
	for _, gen := range kus.SecretGenerator {
		for _, ref := range gen.FileSources {
			// [key=]path: the key's extension says the format.
			key, file, named := strings.Cut(ref, "=")
			if !named {
				file = key
			}
			out = append(out, source{file, formatForPath(key)})
		}
		for _, file := range gen.EnvSources {
			format := formatForPath(file)
			if format == formats.Binary {
				format = formats.Dotenv
			}
			out = append(out, source{file, format})
		}
	}
	for _, patch := range kus.Patches {
		if patch.Path != "" {
			out = append(out, source{patch.Path, formatForPath(patch.Path)})
		}
	}
	return out
}

// decryptObject opens obj, which the build read from file, when SOPS encrypted it, or an entry of its data when
// it is a Secret: a secretGenerator puts an encrypted file there. The MAC of the file is not checked, as Flux
// does not: a kustomization may have changed a field beside the encrypted ones. Each value is authenticated with its
// own path.
func (d *decryptor) decryptObject(ctx context.Context, obj *unstructured.Unstructured, file string) error {
	if d == nil || decryptDisabled(obj) {
		return nil
	}
	if isEncrypted(obj) {
		raw, err := obj.MarshalJSON()
		if err != nil {
			return fmt.Errorf("%s: %w", in(file, obj), errUndecryptable)
		}
		content, err := d.open(ctx, raw, formats.Json, formats.Json)
		if err != nil {
			return fmt.Errorf("%s: %w", in(file, obj), err)
		}
		plain := &unstructured.Unstructured{}
		if plain.UnmarshalJSON(content) != nil {
			return fmt.Errorf("%s: %w", in(file, obj), errUndecryptable)
		}
		obj.Object = plain.Object
		d.objects[keyOf(obj)] = true
		return nil
	}
	if !isSecret(obj) {
		return nil
	}
	data, _, _ := unstructured.NestedMap(obj.Object, "data")
	for key, value := range data {
		encoded, _ := value.(string)
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			continue // no base64 fails later, as any Secret's
		}
		format, encrypted := encryptedFormat(raw)
		if !encrypted {
			continue
		}
		content, err := d.open(ctx, raw, format, formatForPath(key))
		if err != nil {
			return fmt.Errorf("%s: data[%s]: %w", in(file, obj), key, err)
		}
		data[key] = base64.StdEncoding.EncodeToString(content)
		d.objects[keyOf(obj)] = true
	}
	if d.objects[keyOf(obj)] {
		return unstructured.SetNestedMap(obj.Object, data, "data")
	}
	return nil
}

// in names an object and the file it was read from, which is empty for one the build generated.
func in(file string, obj *unstructured.Unstructured) string {
	if file == "" {
		return refOf(obj).String()
	}
	return fmt.Sprintf("%s (%s)", file, refOf(obj))
}

func isSecret(obj client.Object) bool {
	gvk := obj.GetObjectKind().GroupVersionKind()
	return gvk.Group == "" && gvk.Kind == "Secret"
}

// isEncrypted reports whether obj carries the block SOPS leaves beside what it encrypted.
func isEncrypted(obj *unstructured.Unstructured) bool {
	block, isMap := obj.Object["sops"].(map[string]any)
	return isMap && block["mac"] != nil
}

func decryptDisabled(obj *unstructured.Unstructured) bool {
	return strings.EqualFold(obj.GetAnnotations()[decryptAnnotation], disabledValue)
}

// encryptedFormat is the format of a file SOPS encrypted, told by its marker.
func encryptedFormat(content []byte) (formats.Format, bool) {
	for _, format := range []formats.Format{formats.Json, formats.Dotenv, formats.Ini, formats.Yaml} {
		if bytes.Contains(content, sopsMarkers()[format]) {
			return format, true
		}
	}
	return 0, false
}

func formatForPath(p string) formats.Format {
	if strings.HasSuffix(p, corev1.DockerConfigJsonKey) {
		return formats.Json
	}
	return formats.FormatForPath(p)
}

var (
	// errUndecryptable is a file whose key was found, and whose content is not what SOPS wrote.
	errUndecryptable = errors.New("its content cannot be decrypted: encrypt the file again")
	// errNotSOPS is a file that looks encrypted, and whose block SOPS cannot read.
	errNotSOPS = errors.New("SOPS cannot read it: encrypt the file again")
)

// open decrypts a file SOPS encrypted in format from, and writes it in format to.
func (d *decryptor) open(ctx context.Context, content []byte, from, to formats.Format) ([]byte, error) {
	quietSOPS()
	plain, err := []byte(nil), errUndecryptable // what stays when malformed input makes SOPS panic
	func() {
		defer func() { _ = recover() }()
		plain, err = d.openFile(ctx, content, from, to)
	}()
	return plain, err
}

func (d *decryptor) openFile(ctx context.Context, content []byte, from, to formats.Format) ([]byte, error) {
	tree, err := common.StoreForFormat(from, config.NewStoresConfig()).LoadEncryptedFile(content)
	if err != nil {
		return nil, errNotSOPS
	}
	if !forAge(tree.Metadata) {
		return nil, errors.New("it is not encrypted for an age key, and age is the only kind that is supported")
	}
	keys, err := d.keyServices(ctx)
	if err != nil {
		return nil, err
	}
	dataKey, err := tree.Metadata.GetDataKeyWithKeyServices(keys, sops.DefaultDecryptionOrder)
	if err != nil {
		return nil, fmt.Errorf("no age key of Secret %s opens it", d.Secret)
	}
	if _, err := tree.Decrypt(dataKey, aes.NewCipher()); err != nil {
		return nil, errUndecryptable
	}
	plain, err := common.StoreForFormat(to, config.NewStoresConfig()).EmitPlainFile(tree.Branches)
	if err != nil {
		return nil, errUndecryptable
	}
	return plain, nil
}

// forAge reports whether a file was encrypted for an age key, among others.
func forAge(metadata sops.Metadata) bool {
	for _, group := range metadata.KeyGroups {
		for _, key := range group {
			if key.TypeToIdentifier() == age.KeyTypeIdentifier {
				return true
			}
		}
	}
	return false
}

// quietSOPS silences the loggers of SOPS.
var quietSOPS = sync.OnceFunc(func() { //nolint:gochecknoglobals // the loggers are SOPS's globals
	logging.SetLevel(logrus.PanicLevel)
})

// keyServices serves the private keys of the Secret, which is read once in a run, when the first encrypted file needs
// it.
func (d *decryptor) keyServices(ctx context.Context) ([]keyservice.KeyServiceClient, error) {
	if !d.keysRead {
		d.keysRead = true
		var ids age.ParsedIdentities
		if ids, d.keysErr = d.identities(ctx); d.keysErr == nil {
			d.keys = []keyservice.KeyServiceClient{keyservice.NewCustomLocalClient(ageKeyService{ids})}
		}
	}
	return d.keys, d.keysErr
}

// identities reads the private keys. It errs without one: SOPS would then look for a key in the process's own environment.
func (d *decryptor) identities(ctx context.Context) (age.ParsedIdentities, error) {
	var secret corev1.Secret
	if err := d.Reader.Get(ctx, d.Secret, &secret); err != nil {
		err = fmt.Errorf("read the decryption key: Secret %s: %w", d.Secret, err)
		if isAmbiguous(err) {
			return nil, failed(protocol.CauseNoAnswer, err)
		}
		return nil, err
	}
	var ids age.ParsedIdentities
	for name, value := range secret.Data {
		if path.Ext(name) == ageKeyExt && ids.Import(string(value)) != nil {
			return nil, fmt.Errorf("the entry %s of Secret %s holds no age key that can be read", name, d.Secret)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("the Secret %s holds no age key: name its entry *%s", d.Secret, ageKeyExt)
	}
	return ids, nil
}

// ageKeyService opens data keys with the identities of one run, and with nothing of the process's environment.
type ageKeyService struct{ identities age.ParsedIdentities }

var errAgeDecryptsOnly = errors.New("only an age key can be decrypted with")

// Encrypt is refused: folder-apply encrypts nothing.
func (ageKeyService) Encrypt(context.Context, *keyservice.EncryptRequest) (*keyservice.EncryptResponse, error) {
	return nil, errAgeDecryptsOnly
}

// Decrypt opens a data key that is encrypted for an age key.
func (s ageKeyService) Decrypt(_ context.Context, req *keyservice.DecryptRequest) (*keyservice.DecryptResponse, error) {
	k, isAge := req.GetKey().GetKeyType().(*keyservice.Key_AgeKey)
	if !isAge {
		return nil, errAgeDecryptsOnly
	}
	key := age.MasterKey{Recipient: k.AgeKey.GetRecipient(), EncryptedKey: string(req.GetCiphertext())}
	s.identities.ApplyToMasterKey(&key)
	plain, err := key.Decrypt()
	if err != nil {
		return nil, err
	}
	return &keyservice.DecryptResponse{Plaintext: plain}, nil
}
