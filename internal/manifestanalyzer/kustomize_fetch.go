// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"path"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"sigs.k8s.io/kustomize/api/konfig"
	"sigs.k8s.io/kustomize/api/provider"
	"sigs.k8s.io/kustomize/api/resmap"
	"sigs.k8s.io/kustomize/api/resource"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// A build never reaches the network. Kustomize would: its loader fetches any path it loads that is an
// http or https URL, with an http.Client that has no timeout, and clones any base that is a Git
// repository by running git. Neither can be turned off or replaced: krusty makes its own loader, and
// no option reaches it. So every build runs over fetchGuard, which reads each kustomization kustomize
// opens before kustomize can act on it, and refuses the build when any string kustomize could hand to
// its loader names a remote location.
//
// What makes the refusal total, not a list of fields:
//
//   - Which kustomizations are checked is kustomize's own answer. Every kustomization a build reaches
//     (the root, a base, a component, a kustomization of transformers, under any file name kustomize
//     recognizes) is read through the filesystem, so the guard meets each one, and nothing the build
//     does not reach. Kustomize reads a kustomization only from a directory it has opened as a
//     kustomization root, and it opens every root by confirming it (filesys.ConfirmDir), so the guard
//     knows each root before kustomize reads from it. A file named like a kustomization anywhere else
//     is read as data, a generator's input: its strings are copied into objects, never loaded, and it
//     is not checked.
//   - Every string of a kustomization is checked, except the fields neverLoaded names: the values a
//     build writes into objects or matches objects by. A field kustomize adds is checked.
//   - Whether a string is remote is kustomize's own test: the scheme its loader fetches, and the Git
//     URL parser its loader clones by.
//   - A transformer, generator or validator is configured by objects, and their paths are loaded too.
//     Objects written inline or in a file are checked, every string of them. Objects a kustomization
//     builds are refused: their strings exist only inside the build. A configuration file is read
//     once: the bytes that were checked are the bytes kustomize is given, however often it reads the
//     file and whatever a second read of the wrapped filesystem would return.

// errRemoteFetch refuses a build that would fetch over the network.
var errRemoteFetch = errors.New("a build never fetches over the network")

// fetchGuard is the filesystem a build runs over: the one it wraps, with every kustomization checked
// as kustomize reads it. Kustomize takes a kustomization it cannot read for one that is missing, so
// the first refusal is kept, and the build fails on it whatever kustomize does next.
type fetchGuard struct {
	filesys.FileSystem

	refusal error
	// roots are the directories kustomize has confirmed, by cleaned path: every kustomization root
	// is one.
	roots map[string]bool
	// checked holds the bytes of each plugin configuration file that was checked, by cleaned path.
	checked map[string][]byte
}

// CleanedAbs cleans a path. Kustomize opens every kustomization root by confirming it with
// CleanedAbs (filesys.ConfirmDir), before it reads a kustomization there: a directory it returns is
// kept as a root.
func (g *fetchGuard) CleanedAbs(p string) (filesys.ConfirmedDir, string, error) {
	dir, file, err := g.FileSystem.CleanedAbs(p)
	if err == nil && file == "" {
		if g.roots == nil {
			g.roots = map[string]bool{}
		}
		g.roots[path.Clean(string(dir))] = true
	}
	return dir, file, err
}

// ReadFile reads a file, refusing a kustomization that names a remote location. A plugin
// configuration that was checked is read as the bytes that were checked.
func (g *fetchGuard) ReadFile(p string) ([]byte, error) {
	content, err := g.read(p)
	if err != nil || !g.isKustomization(p) {
		return content, err
	}
	if refusal := g.refuseKustomization(p, content); refusal != nil {
		if g.refusal == nil {
			g.refusal = refusal
		}
		return nil, refusal
	}
	return content, nil
}

// Open opens a file. Kustomize reads every file with ReadFile; one opened instead is read and checked
// the same way.
func (g *fetchGuard) Open(p string) (filesys.File, error) {
	_, pinned := g.checked[path.Clean(p)]
	if !pinned && !g.isKustomization(p) {
		return g.FileSystem.Open(p)
	}
	content, err := g.ReadFile(p)
	if err != nil {
		return nil, err
	}
	served := filesys.MakeFsInMemory()
	if err := served.WriteFile(p, content); err != nil {
		return nil, err
	}
	return served.Open(p)
}

// read reads a file: the checked bytes of a plugin configuration, from the wrapped filesystem
// otherwise.
func (g *fetchGuard) read(p string) ([]byte, error) {
	if content, ok := g.checked[path.Clean(p)]; ok {
		return bytes.Clone(content), nil
	}
	return g.FileSystem.ReadFile(p)
}

// isKustomization reports whether kustomize reads the file at p as a kustomization: a file of a
// name it recognizes, in a directory it opened as a kustomization root.
func (g *fetchGuard) isKustomization(p string) bool {
	return isKustomizeFileName(path.Base(p)) && g.roots[path.Dir(path.Clean(p))]
}

// isKustomizeFileName reports a file name kustomize reads as a kustomization.
func isKustomizeFileName(name string) bool {
	for _, n := range konfig.RecognizedKustomizationFileNames() {
		if name == n {
			return true
		}
	}
	return false
}

// refuseKustomization refuses the kustomization at p when a string kustomize could load names a
// remote location. Content kustomize cannot decode is not refused here: kustomize fails the build on
// it before it loads anything it names.
func (g *fetchGuard) refuseKustomization(p string, content []byte) error {
	var k kustypes.Kustomization
	if err := k.Unmarshal(content); err == nil {
		k.FixKustomization()
		return g.refuseDecoded(p, k)
	}
	return nil
}

// refuseDecoded is refuseKustomization for the kustomization k at p, decoded as kustomize decodes it.
func (g *fetchGuard) refuseDecoded(p string, k kustypes.Kustomization) error {
	file := treePath(p)
	for _, s := range loadableStrings(reflect.ValueOf(k), "", neverLoaded()) {
		if kustomizeFetches(s.value) {
			return fmt.Errorf("%s: %s %q names a remote location kustomize would fetch: %w",
				file, s.field, s.value, errRemoteFetch)
		}
	}
	for _, plugins := range []struct {
		field   string
		entries []string
	}{{"transformers", k.Transformers}, {"generators", k.Generators}, {"validators", k.Validators}} {
		for i, entry := range plugins.entries {
			field := plugins.field + "[" + strconv.Itoa(i) + "]"
			if err := g.refusePluginEntry(path.Dir(p), entry); err != nil {
				return fmt.Errorf("%s: %s%w", file, field, err)
			}
		}
	}
	return nil
}

// refusePluginEntry refuses a transformers:, generators: or validators: entry whose configuration
// names a remote location, or that kustomize configures from a kustomization's output. Kustomize
// reads an entry as objects written inline when it can, as a file next, and as a kustomization last.
// An entry that is itself remote is refused with the kustomization's other strings.
func (g *fetchGuard) refusePluginEntry(dir, entry string) error {
	if objects, err := pluginConfigFactory().NewResMapFromBytes([]byte(entry)); err == nil {
		return refuseConfigObjects(": ", objects)
	}
	p := entry
	if !path.IsAbs(p) {
		p = path.Join(dir, p)
	}
	if g.IsDir(p) {
		return fmt.Errorf(" %q is a kustomization whose output configures plugins, "+
			"and only the build knows what they load: %w", entry, errRemoteFetch)
	}
	if !g.Exists(p) {
		return nil // kustomize finds nothing there either, and fails the build on it
	}
	// A file the tree only names is read from its blob, and a read that fails now could succeed when
	// kustomize reads it next: the file is refused rather than passed unchecked. A read that succeeds
	// is kept, and kustomize is given those bytes, not a second read's.
	content, err := g.read(p)
	if err != nil {
		return fmt.Errorf(": %s could not be read to check what it loads: %w", treePath(p), err)
	}
	if g.checked == nil {
		g.checked = map[string][]byte{}
	}
	g.checked[path.Clean(p)] = content
	// Content kustomize cannot configure a plugin from fails the build on its own.
	if objects, parseErr := pluginConfigFactory().NewResMapFromBytes(content); parseErr == nil {
		return refuseConfigObjects(": "+treePath(p)+": ", objects)
	}
	return nil
}

// refuseConfigObjects refuses plugin configuration objects of which any string but their metadata
// names a remote location. Every string is checked: which ones a builtin loads is its own code.
func refuseConfigObjects(at string, objects resmap.ResMap) error {
	for _, obj := range objects.Resources() {
		m, err := obj.Map()
		if err != nil {
			continue
		}
		delete(m, "metadata")
		for _, s := range loadableStrings(reflect.ValueOf(m), "", nil) {
			if kustomizeFetches(s.value) {
				return fmt.Errorf("%s%s %q names a remote location kustomize would fetch: %w",
					at, s.field, s.value, errRemoteFetch)
			}
		}
	}
	return nil
}

// pluginConfigFactory reads plugin configuration objects as kustomize does.
func pluginConfigFactory() *resmap.Factory {
	return resmap.NewFactory(provider.NewDepProvider().GetResourceFactory())
}

// treePath is the tree path of a filesystem path, or the path itself outside the tree.
func treePath(p string) string {
	if r := rel(p); r != "" {
		return r
	}
	return p
}

// kustomizeFetches reports whether kustomize's loader would fetch s over the network: as an http or
// https URL its loader fetches, or as a Git repository it clones. A generator's file source is
// "key=path", so the part after its "=" is tested as well.
func kustomizeFetches(s string) bool {
	candidates := []string{s, strings.TrimSpace(s)}
	if _, after, found := strings.Cut(s, "="); found {
		candidates = append(candidates, after, strings.TrimSpace(after))
	}
	for _, c := range candidates {
		if isRemoteFileURL(c) || isGitRepositoryURL(c) {
			return true
		}
	}
	return false
}

// isRemoteFileURL is kustomize's own test (api/internal/loader.IsRemoteFile) for a path its loader
// fetches with an HTTP GET.
func isRemoteFileURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

// isGitRepositoryURL reports a path kustomize's loader clones with git. The parser it clones by
// (api/internal/git.NewRepoSpecFromURL) is internal; resource.Origin.Append runs it and sets Repo
// only when it accepts the path.
func isGitRepositoryURL(s string) bool {
	remote := true // a path the parser panics on is not a local one
	func() {
		defer func() { _ = recover() }()
		remote = (&resource.Origin{}).Append(s).Repo != ""
	}()
	return remote
}

// loadable is one string kustomize could hand to its loader, and the field it sits in.
type loadable struct {
	field, value string
}

// neverLoaded names the fields of kustomize's types that kustomize never hands to its loader. Most
// hold what a build writes into objects, or matches objects by: annotations, labels, literal values,
// inline patches and their targets, image and replica overrides, inline Helm values, replacement
// rules and vars. A URL is an ordinary value in each, and checking them would refuse folders
// kustomize builds without fetching. A Helm chart's repository is read by the helm binary alone,
// which a build never runs (helm is disabled, so the build fails first). Every field not named here
// is checked.
func neverLoaded() map[reflect.Type]map[string]bool {
	return map[reflect.Type]map[string]bool{
		reflect.TypeFor[kustypes.Kustomization](): {
			"MetaData": true, "CommonLabels": true, "Labels": true, "CommonAnnotations": true,
			"Images": true, "ImageTags": true, "Replicas": true, "Vars": true, "GeneratorOptions": true,
		},
		reflect.TypeFor[kustypes.Patch]():            {"Patch": true, "Target": true},
		reflect.TypeFor[kustypes.GeneratorArgs]():    {"Options": true},
		reflect.TypeFor[kustypes.KvPairSources]():    {"LiteralSources": true},
		reflect.TypeFor[kustypes.HelmChart]():        {"ValuesInline": true, "Repo": true},
		reflect.TypeFor[kustypes.ReplacementField](): {"Replacement": true},
	}
}

// loadableStrings lists every string reachable from v, with its field path as a user writes it
// ("patches[0].path"), leaving out the struct fields skip names (neverLoaded).
func loadableStrings(v reflect.Value, field string, skip map[reflect.Type]map[string]bool) []loadable {
	kind := v.Kind()
	if kind == reflect.Pointer || kind == reflect.Interface {
		if v.IsNil() {
			return nil
		}
		return loadableStrings(v.Elem(), field, skip)
	}
	if kind == reflect.String && v.String() != "" {
		return []loadable{{field: field, value: v.String()}}
	}
	var out []loadable
	if kind == reflect.Slice || kind == reflect.Array {
		for i := range v.Len() {
			out = append(out, loadableStrings(v.Index(i), field+"["+strconv.Itoa(i)+"]", skip)...)
		}
	}
	if kind == reflect.Map {
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
		for _, key := range keys {
			out = append(out, loadableStrings(v.MapIndex(key), joinField(field, fmt.Sprint(key)), skip)...)
		}
	}
	if kind == reflect.Struct {
		out = loadableFields(v, field, skip)
	}
	return out
}

// loadableFields is loadableStrings for a struct: each field by the key a user writes, an inline
// field without a key of its own.
func loadableFields(v reflect.Value, field string, skip map[reflect.Type]map[string]bool) []loadable {
	var out []loadable
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() || skip[t][f.Name] {
			continue
		}
		key, inline := fieldKey(f)
		sub := field
		if !inline {
			sub = joinField(field, key)
		}
		out = append(out, loadableStrings(v.Field(i), sub, skip)...)
	}
	return out
}

// fieldKey is the key a user writes for a struct field, and whether the field is inline.
func fieldKey(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("json")
	if tag == "" {
		tag = f.Tag.Get("yaml")
	}
	name, opts, _ := strings.Cut(tag, ",")
	if name == "" && (f.Anonymous || strings.Contains(opts, "inline")) {
		return "", true
	}
	if name == "" || name == "-" {
		return f.Name, false
	}
	return name, false
}

func joinField(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}
