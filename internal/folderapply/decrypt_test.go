// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	extage "filippo.io/age"
	"github.com/getsops/sops/v3"
	"github.com/getsops/sops/v3/aes"
	"github.com/getsops/sops/v3/age"
	"github.com/getsops/sops/v3/cmd/sops/common"
	"github.com/getsops/sops/v3/cmd/sops/formats"
	"github.com/getsops/sops/v3/config"
	"github.com/getsops/sops/v3/keys"
	"github.com/getsops/sops/v3/keyservice"
	"github.com/getsops/sops/v3/pgp"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meta "github.com/fluxcd/pkg/apis/meta"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// plaintext is the value the tests encrypt, and look for where it may not be.
const plaintext = "correct-horse-battery-staple"

// keyPair is an age key of one test.
type keyPair struct{ private, public string }

func newKeyPair(t *testing.T) keyPair {
	t.Helper()
	id, err := extage.GenerateX25519Identity()
	require.NoError(t, err)
	return keyPair{private: id.String(), public: id.Recipient().String()}
}

// encryptFor encrypts content as the sops command does, the values whose key matches regex, or all for "".
func encryptFor(t *testing.T, public, content string, format formats.Format, regex string) string {
	t.Helper()
	key, err := age.MasterKeyFromRecipient(public)
	require.NoError(t, err)
	return encryptWith(t, key, content, format, regex)
}

func encryptWith(t *testing.T, key keys.MasterKey, content string, format formats.Format, regex string) string {
	t.Helper()
	store := common.StoreForFormat(format, config.NewStoresConfig())
	branches, err := store.LoadPlainFile([]byte(content))
	require.NoError(t, err)
	tree := sops.Tree{Branches: branches, Metadata: sops.Metadata{
		KeyGroups: []sops.KeyGroup{{key}}, EncryptedRegex: regex, Version: "3.13.3",
	}}
	dataKey := []byte(strings.Repeat("k", 32))
	if key.TypeToIdentifier() == age.KeyTypeIdentifier {
		var errs []error
		dataKey, errs = tree.GenerateDataKeyWithKeyServices([]keyservice.KeyServiceClient{keyservice.NewLocalClient()})
		require.Empty(t, errs)
	}
	mac, err := tree.Encrypt(dataKey, aes.NewCipher())
	require.NoError(t, err)
	tree.Metadata.LastModified = time.Now().UTC()
	tree.Metadata.MessageAuthenticationCode, err = aes.NewCipher().Encrypt(mac, dataKey,
		tree.Metadata.LastModified.Format(time.RFC3339))
	require.NoError(t, err)
	out, err := store.EmitEncryptedFile(tree)
	require.NoError(t, err)
	require.NotContains(t, string(out), plaintext)
	return string(out)
}

// keySecrets answers the decryption Secret, or an error, and counts how often it was read.
type keySecrets struct {
	client.Reader

	data  map[string]string
	err   error
	reads int
}

func (k *keySecrets) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	k.reads++
	if k.err != nil {
		return k.err
	}
	secret := obj.(*corev1.Secret) //nolint:forcetypeassert // the only kind read
	secret.Data = map[string][]byte{}
	for name, value := range k.data {
		secret.Data[name] = []byte(value)
	}
	return nil
}

func decryptWith(k *keySecrets) *decryptor {
	return newDecryptor(&Decryption{Secret: types.NamespacedName{Namespace: "team-a", Name: "sops-age"}, Reader: k})
}

const secretDataRegex = "^(data|stringData)$"

func secretYAML(value string) string {
	return "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\n  namespace: team-a\nstringData:\n  password: " + value + "\n"
}

// Everything Flux decrypts in a folder is decrypted: a manifest of any kind, what a secretGenerator and a patch
// read, also in a base, and an entry of a Secret that holds an encrypted file.
func TestBuildFolder_OpensWhatFluxOpens(t *testing.T) {
	pair := newKeyPair(t)
	enc := func(content string, format formats.Format, regex string) string {
		return encryptFor(t, pair.public, content, format, regex)
	}
	inData := base64.StdEncoding.EncodeToString([]byte(enc("password: "+plaintext+"\n", formats.Yaml, "")))
	generator := func(lines string) string {
		return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nsecretGenerator:\n" +
			"  - name: db\n    options: {disableNameSuffixHash: true}\n" + lines
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		// at is where the plaintext is, and base64 that it is there as a Secret's data is.
		at     []string
		base64 bool
	}{
		{name: "a Secret of a plain folder", files: map[string]string{
			"apps/db.sops.yaml": enc(secretYAML(plaintext), formats.Yaml, secretDataRegex),
			"apps/.sops.yaml":   "creation_rules: []\n",
		}, at: []string{"data", "password"}, base64: true},
		{name: "another kind", files: map[string]string{
			"apps/login.yaml": enc("apiVersion: example.com/v1\nkind: Login\nmetadata:\n  name: db\nspec:\n  password: "+
				plaintext+"\n", formats.Yaml, "^spec$"),
		}, at: []string{"spec", "password"}},
		{name: "a Secret a kustomization puts in a namespace", files: map[string]string{
			"apps/kustomization.yaml": kustomizationYAML("db.yaml") + "namespace: team-b\n",
			"apps/db.yaml":            enc(secretYAML(plaintext), formats.Yaml, secretDataRegex),
		}, at: []string{"data", "password"}, base64: true},
		{name: "a file of a secretGenerator", files: map[string]string{
			"apps/kustomization.yaml": generator("    files: [password=password.enc]\n"),
			"apps/password.enc":       enc(plaintext, formats.Binary, ""),
		}, at: []string{"data", "password"}, base64: true},
		{name: "an env file of a secretGenerator in a base", files: map[string]string{
			"apps/kustomization.yaml": kustomizationYAML("../base"),
			"base/kustomization.yaml": generator("    envs: [db.env]\n"),
			"base/db.env":             enc("password="+plaintext+"\n", formats.Dotenv, ""),
		}, at: []string{"data", "password"}, base64: true},
		{name: "a patch", files: map[string]string{
			"apps/kustomization.yaml": kustomizationYAML("db.yaml") + "patches: [{path: patch.yaml}]\n",
			"apps/db.yaml":            secretYAML("to-be-patched"),
			"apps/patch.yaml":         enc(secretYAML(plaintext), formats.Yaml, secretDataRegex),
		}, at: []string{"data", "password"}, base64: true},
		{name: "an entry of a Secret that holds an encrypted file", files: map[string]string{
			"apps/db.yaml": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\ndata:\n  login.yaml: " + inData + "\n",
		}, at: []string{"data", "login.yaml"}, base64: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := decryptWith(&keySecrets{data: map[string]string{"identity.agekey": "# a comment\n" + pair.private}})
			objects, err := buildFolder(context.Background(), toBytes(tc.files), "apps", "", dec)
			require.NoError(t, err)
			require.Len(t, objects, 1)
			require.NotContains(t, objects[0].Object, "sops")
			value, _, err := unstructured.NestedString(objects[0].Object, tc.at...)
			require.NoError(t, err)
			if tc.base64 {
				raw, err := base64.StdEncoding.DecodeString(value)
				require.NoError(t, err)
				value = string(raw)
			}
			require.Contains(t, value, plaintext)
			require.True(t, dec.holds(objects[0]), "what the API server says of it is withheld")

			_, err = buildFolder(context.Background(), toBytes(tc.files), "apps", "", decryptWith(&keySecrets{
				data: map[string]string{"identity.agekey": newKeyPair(t).private},
			}))
			require.ErrorContains(t, err, "no age key of Secret team-a/sops-age opens it")
		})
	}
}

// A file that cannot be opened is named, with why. Neither the key nor a value is in the words, also when SOPS
// would quote one: somebody who can push to Git, and holds no key, could have a value printed by calling it a number.
func TestBuildFolder_NamesTheFileItCannotOpen(t *testing.T) {
	pair, other := newKeyPair(t), newKeyPair(t)
	encrypted := encryptFor(t, pair.public, secretYAML(plaintext), formats.Yaml, secretDataRegex)
	gone := apierrors.NewNotFound(corev1.Resource("secrets"), "sops-age")
	for _, tc := range []struct {
		name, file string
		keys       keySecrets
		says       string
		cause      protocol.Cause
	}{
		{name: "the Secret does not exist", file: encrypted, keys: keySecrets{err: gone}, says: "not found"},
		{name: "the API server does not answer", file: encrypted, keys: keySecrets{err: errConnectionReset},
			says: "read the decryption key", cause: protocol.CauseNoAnswer},
		{name: "the Secret holds no entry for age", file: encrypted,
			keys: keySecrets{data: map[string]string{"identity": pair.private}}, says: "holds no age key"},
		{name: "the entry holds no age key", file: encrypted,
			keys: keySecrets{data: map[string]string{"identity.agekey": "AGE-SECRET-KEY-1" + plaintext}},
			says: "the entry identity.agekey"},
		{name: "another key", file: encrypted, keys: keySecrets{data: map[string]string{"identity.agekey": other.private}},
			says: "no age key of Secret team-a/sops-age opens it"},
		{name: "encrypted for a PGP key alone", file: encryptWith(t, pgp.NewMasterKeyFromFingerprint("ABCD"),
			secretYAML(plaintext), formats.Yaml, secretDataRegex),
			keys: keySecrets{data: map[string]string{"identity.agekey": pair.private}}, says: "not encrypted for an age key"},
		{name: "a value whose type was changed", file: strings.Replace(encrypted, "type:str]", "type:int]", 1),
			keys: keySecrets{data: map[string]string{"identity.agekey": pair.private}}, says: "encrypt the file again"},
		{name: "a value that was never encrypted", file: regexp.MustCompile(`password: ENC\[.*`).
			ReplaceAllString(encrypted, "password: "+plaintext),
			keys: keySecrets{data: map[string]string{"identity.agekey": pair.private}}, says: "encrypt the file again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildFolder(context.Background(), toBytes(map[string]string{
				"apps/a.yaml": configMapYAML("a"), "apps/db.sops.yaml": tc.file,
			}), "apps", "", decryptWith(&tc.keys))
			require.ErrorContains(t, err, "apps/db.sops.yaml")
			require.ErrorContains(t, err, tc.says)
			require.NotContains(t, err.Error(), plaintext)
			require.NotContains(t, err.Error(), "AGE-SECRET-KEY")
			var known *failure
			require.ErrorAs(t, failed(protocol.CauseBuildFailed, err), &known)
			if tc.cause == "" {
				tc.cause = protocol.CauseBuildFailed
			}
			require.Equal(t, tc.cause, known.cause)
		})
	}
}

// kustomize quotes a patch it cannot read. Once a file was decrypted for a build, its words are left out.
func TestBuildFolder_LeavesOutWhatKustomizeSaysOfADecryptedFile(t *testing.T) {
	pair := newKeyPair(t)
	_, err := buildFolder(context.Background(), toBytes(map[string]string{
		"apps/kustomization.yaml": kustomizationYAML("a.yaml") + "patches: [{path: patch.yaml}]\n",
		"apps/a.yaml":             configMapYAML("a"),
		"apps/patch.yaml":         encryptFor(t, pair.public, "password: "+plaintext+"\n", formats.Yaml, ""),
	}), "apps", "", decryptWith(&keySecrets{data: map[string]string{"identity.agekey": pair.private}}))
	require.ErrorContains(t, err, "apps/patch.yaml")
	require.NotContains(t, err.Error(), plaintext)
}

// The key is read once in a run, and only when the folder holds something encrypted.
func TestBuildFolder_ReadsTheKeyOnceAndOnlyWhenItIsNeeded(t *testing.T) {
	pair := newKeyPair(t)
	keySecret := &keySecrets{data: map[string]string{"identity.agekey": pair.private}}
	plain := map[string]string{"apps/a.yaml": configMapYAML("a")}
	_, err := buildFolder(context.Background(), toBytes(plain), "apps", "", decryptWith(keySecret))
	require.NoError(t, err)
	require.Zero(t, keySecret.reads)

	for _, name := range []string{"one", "two"} {
		plain["apps/"+name+".yaml"] = encryptFor(t, pair.public,
			strings.Replace(secretYAML(plaintext), "name: db", "name: "+name, 1), formats.Yaml, secretDataRegex)
	}
	_, err = buildFolder(context.Background(), toBytes(plain), "apps", "", decryptWith(keySecret))
	require.NoError(t, err)
	require.Equal(t, 1, keySecret.reads)
}

// An object annotated as Flux has it is applied as it is, for a controller of its own to decrypt.
func TestBuildFolder_LeavesAnObjectEncryptedThatSaysSo(t *testing.T) {
	pair := newKeyPair(t)
	files := toBytes(map[string]string{"apps/x.yaml": encryptFor(t, pair.public,
		"apiVersion: isindir.github.com/v1alpha3\nkind: SopsSecret\nmetadata:\n  name: db\n  annotations:\n"+
			"    kustomize.toolkit.fluxcd.io/decrypt: disabled\nspec:\n  password: "+plaintext+"\n",
		formats.Yaml, "^spec$")})
	for _, dec := range []*decryptor{nil, decryptWith(&keySecrets{})} {
		objects, err := buildFolder(context.Background(), files, "apps", "", dec)
		require.NoError(t, err)
		require.Contains(t, objects[0].Object, "sops")
		password, _, _ := unstructured.NestedString(objects[0].Object, "spec", "password")
		require.True(t, strings.HasPrefix(password, "ENC["))
	}
}

// decrypting gives the fixture's applier the key of its namespace's Secret sops-age.
func (f *fixture) decrypting(key string) {
	f.t.Helper()
	require.NoError(f.t, f.env.client.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sops-age", Namespace: f.ns},
		StringData: map[string]string{"identity.agekey": key},
	}))
	cfg, c, _ := f.applier.settings()
	cfg.Decryption = &Decryption{
		Secret: types.NamespacedName{Namespace: f.ns, Name: "sops-age"}, Reader: f.env.client,
	}
	f.applier.Update(cfg, c, c.RESTMapper())
}

// says is everything a run leaves behind in words: its answer, describe and the stored state.
func (f *fixture) says(run protocol.Run) string {
	f.t.Helper()
	d, err := f.applier.Describe(context.Background())
	require.NoError(f.t, err)
	st, err := f.store.Load(context.Background())
	require.NoError(f.t, err)
	out, err := json.Marshal([]any{run, d, st})
	require.NoError(f.t, err)
	return string(out)
}

// An encrypted Secret is applied decrypted, and its write is in the answer, so the operator does not take it for
// an edit. Nothing the applier says holds the value.
func TestScenario_AnEncryptedSecretIsAppliedAndItsWriteIsListed(t *testing.T) {
	fx := newFixture(t, "encrypted", true)
	pair := newKeyPair(t)
	fx.decrypting(pair.private)
	files := webFolder(fx.ns, 1)
	files["apps/web/kustomization.yaml"] += "  - db.sops.yaml\n"
	files["apps/web/db.sops.yaml"] = encryptFor(t, pair.public, secretYAML(plaintext), formats.Yaml, secretDataRegex)

	run := fx.run(files)

	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	var live corev1.Secret
	require.NoError(t, fx.env.client.Get(context.Background(), client.ObjectKey{Namespace: fx.ns, Name: "db"}, &live))
	require.Equal(t, map[string][]byte{"password": []byte(plaintext)}, live.Data)
	require.Contains(t, run.Written, protocol.Write{UID: string(live.UID), Version: live.ResourceVersion})
	require.NotContains(t, fx.says(run), plaintext)
	require.NotContains(t, fx.says(run), base64.StdEncoding.EncodeToString([]byte(plaintext)))

	again := fx.run(files)
	require.Equal(t, protocol.PhaseSucceeded, again.Phase, again.Reason)
	require.Empty(t, again.Written, "an unchanged Secret makes no version")
}

// With a wrong key nothing of the folder is written, as without one.
func TestScenario_AWrongKeyWritesNothing(t *testing.T) {
	for _, decrypts := range []bool{true, false} {
		fx := newFixture(t, "wrong-key", true)
		if decrypts {
			fx.decrypting(newKeyPair(t).private)
		}
		files := webFolder(fx.ns, 1)
		files["apps/web/kustomization.yaml"] += "  - db.sops.yaml\n"
		files["apps/web/db.sops.yaml"] = encryptFor(t, newKeyPair(t).public, secretYAML(plaintext), formats.Yaml,
			secretDataRegex)

		run := fx.run(files)

		require.Equal(t, protocol.PhaseFailed, run.Phase)
		require.Equal(t, protocol.CauseBuildFailed, run.Cause)
		require.Contains(t, run.Reason, "apps/web/db.sops.yaml")
		require.Empty(t, run.Written)
		err := fx.env.client.Get(context.Background(), client.ObjectKey{Namespace: fx.ns, Name: "settings"},
			&corev1.ConfigMap{})
		require.True(t, apierrors.IsNotFound(err), "%v", err)
	}
}

// The API server quotes a value it refuses, in the dry run already. The reason then names the field, and not the
// value.
func TestScenario_AReasonNeverQuotesADecryptedValue(t *testing.T) {
	pair := newKeyPair(t)
	deployment := func(fx *fixture, policy string) map[string]string {
		files := webFolder(fx.ns, 1)
		files["apps/web/deployment.yaml"] += "          imagePullPolicy: " + policy + "\n"
		return files
	}
	plain := newFixture(t, "quoted", true)
	run := plain.run(deployment(plain, plaintext))
	require.Equal(t, protocol.CauseWriteRefused, run.Cause)
	require.Contains(t, run.Reason, plaintext, "what the API server says of a value that was never encrypted")
	require.Contains(t, run.Reason, "dry run")

	fx := newFixture(t, "not-quoted", true)
	fx.decrypting(pair.private)
	files := deployment(fx, plaintext)
	files["apps/web/deployment.yaml"] = encryptFor(t, pair.public, files["apps/web/deployment.yaml"], formats.Yaml,
		"^imagePullPolicy$")
	run = fx.run(files)
	require.Equal(t, protocol.CauseWriteRefused, run.Cause)
	require.Contains(t, run.Reason, "dry run")
	require.Contains(t, run.Reason, "spec.template.spec.containers[0].imagePullPolicy")
	require.NotContains(t, fx.says(run), plaintext)
	require.Empty(t, run.Written)
}

// A refusal of a delete is withheld too, and a lost answer is still told from a refusal.
func TestScenario_APruneOfADecryptedSecretSaysNothingOfIt(t *testing.T) {
	fx := newFixture(t, "encrypted-prune", true)
	pair := newKeyPair(t)
	f := &faults{}
	fx.withFaults(f)
	fx.decrypting(pair.private)
	files := webFolder(fx.ns, 1)
	with := map[string]string{"apps/web/db.sops.yaml": encryptFor(t, pair.public, secretYAML(plaintext), formats.Yaml,
		secretDataRegex)}
	for p, content := range files {
		with[p] = content
	}
	with["apps/web/kustomization.yaml"] += "  - db.sops.yaml\n"
	require.Equal(t, protocol.PhaseSucceeded, fx.run(with).Phase)

	f.mu.Lock()
	f.rules = append(f.rules, &faultRule{method: http.MethodDelete, resource: "secrets", name: "db", act: forbidden})
	f.mu.Unlock()
	run := fx.run(files)
	require.Equal(t, protocol.CausePruneFailed, run.Cause)
	require.NotContains(t, run.Reason, "refused by the test")
	require.Contains(t, run.Reason, "403 Forbidden")

	require.True(t, isAmbiguous(withhold(errConnectionReset)))
	require.True(t, isConflict(withhold(apierrors.NewConflict(corev1.Resource("secrets"), "db", errors.New("x"))), "1"))
	require.Equal(t, protocol.PhaseSucceeded, fx.run(files).Phase)
}

// The key is folder-apply's to read: the ServiceAccount a FolderApplier applies as needs no access to it.
func TestProcess_ReadsTheKeyAsItselfAndNotAsWhoItAppliesAs(t *testing.T) {
	ctx := context.Background()
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-decrypt")
	pair := newKeyPair(t)
	objects := []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sops-age", Namespace: ns},
			StringData: map[string]string{"identity.agekey": pair.private}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "deployer", Namespace: ns}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "deployer", Namespace: ns}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"db"},
			Verbs: []string{"get", "patch"},
		}, {APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create"}}}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "deployer", Namespace: ns},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "deployer"},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "deployer", Namespace: ns}}},
		&v1alpha3.FolderApplier{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns},
			Spec: v1alpha3.FolderApplierSpec{
				Repository: testRepo, Branch: testBranch, Path: "apps", ServiceAccountName: "deployer",
				Decryption: &v1alpha3.FolderApplierDecryption{
					Provider: "sops", SecretRef: meta.LocalObjectReference{Name: "sops-age"},
				},
			},
		},
	}
	for _, obj := range objects {
		require.NoError(t, p.client.Create(ctx, obj))
	}
	key := types.NamespacedName{Namespace: ns, Name: "web"}
	p.reconcile(t, key)

	_, body := p.call(t, http.MethodPost, key, "/apply", protocol.Request{
		Protocol: protocol.Version, ID: "run-1", Repository: testRepo, Branch: testBranch, Commit: "c1", Reason: "Test",
		Path: "apps", Files: toBytes(map[string]string{"apps/db.sops.yaml": encryptFor(t, pair.public,
			strings.Replace(secretYAML(plaintext), "team-a", ns, 1), formats.Yaml, secretDataRegex)}),
	})

	var run protocol.Run
	require.NoError(t, json.Unmarshal(body, &run), "%s", body)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 1)
	status, err := json.Marshal(p.get(t, key).Status)
	require.NoError(t, err)
	require.NotContains(t, string(status)+string(body), plaintext)
}

// The CRD refuses a decryption that cannot work: one that is not SOPS's, or names no Secret.
func TestFolderApplier_DecryptionNamesSOPSAndASecret(t *testing.T) {
	ns := startAPIServer(t).namespace(t, "decryption-crd")
	for name, decryption := range map[string]map[string]any{
		"another provider": {"provider": "vault", "secretRef": map[string]any{"name": "sops-age"}},
		"no secret":        {"provider": "sops"},
		"an empty name":    {"provider": "sops", "secretRef": map[string]any{"name": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": v1alpha3.GroupVersion.String(), "kind": "FolderApplier",
				"metadata": map[string]any{"name": "web", "namespace": ns},
				"spec":     map[string]any{"repository": testRepo, "branch": testBranch, "decryption": decryption},
			}}
			err := shared.client.Create(context.Background(), obj)
			require.True(t, apierrors.IsInvalid(err), "%v", err)
			require.ErrorContains(t, err, "spec.decryption")
		})
	}
}
