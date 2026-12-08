// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// This file plans the write of a live ConfigMap back into the configMapGenerator entry that
// renders it. The plan is an attribution, and like every attribution it may be wrong: the oracle
// re-renders the folder with the planned bytes and refuses the write unless kustomize then
// produces exactly the live object.
//
// The rules, per data key:
//
//   - a files: key whose value changed: the file's whole content becomes the live value;
//   - an envs: key whose value changed: its line is edited in place, so comments, order and
//     every other line keep their bytes;
//   - a literals: key whose value changed: its KEY=value item in kustomization.yaml is edited in
//     place, as an images: entry is;
//   - a key the live object added: appended to the entry's env file when it has exactly one, and
//     otherwise to its literals: when it has some and no env file;
//   - a key the live object removed: its env line or literal goes; a files: key, whose value is
//     a whole file, has nothing to remove;
//   - binaryData, and anything outside data, have no input to land in.
//
// A live delete removes the entry from configMapGenerator: and the input files only it reads; see
// PlanGeneratedDelete.

// GeneratedObject is one object a configMapGenerator entry renders, as kustomize renders it.
type GeneratedObject struct {
	// GeneratedIn is the kustomization whose generator produced it (slash).
	GeneratedIn string
	// Entry is the configMapGenerator entry that produced it. Nil when the kustomization holds
	// no entry of the rendered name, or more than one: the object then has no single source.
	Entry *ConfigMapGeneratorEntry
	// Rendered is the object as the render produces it.
	Rendered *unstructured.Unstructured
	// ValuesInputs are the entry's input files a release names as a values file: an Argo CD
	// Application's helm.valueFiles or a Flux HelmRelease's valuesFiles. A write to one is
	// refused, since the render shows nothing of what it does to the release.
	ValuesInputs map[string]struct{}
	// Resource is the API-side identity of the rendered object, as a document's ResourceIdentity
	// is: set only when the registry resolves its GVK to a followable resource. The resync sweep
	// drops only a generated object it can name this way.
	Resource *types.ResourceIdentifier
}

// Identity is the manifest identity of the rendered object.
func (g *GeneratedObject) Identity() manifestedit.Identity {
	return manifestedit.Identity{
		APIVersion: g.Rendered.GetAPIVersion(),
		Kind:       g.Rendered.GetKind(),
		Namespace:  g.Rendered.GetNamespace(),
		Name:       g.Rendered.GetName(),
	}
}

// resolveGeneratedResources resolves every generated object's API-side identity, as
// resolveMapping does a document's. A rendered object with no namespace takes the declared one,
// as a namespace-less document does (WithDeclaredNamespace).
func (s *ManifestStore) resolveGeneratedResources(
	ctx context.Context,
	lookup typeset.Lookup,
	declaredNamespace string,
) {
	if ctx.Err() != nil || !lookup.Ready() {
		return
	}
	for _, g := range s.generated {
		gvk := g.Rendered.GroupVersionKind()
		record, known := lookup.ByGVK(gvk)
		if !known || !record.Followable() {
			continue
		}
		namespace := ""
		if record.Identity.Scope == typeset.ScopeNamespaced {
			namespace = g.Rendered.GetNamespace()
			if namespace == "" {
				namespace = declaredNamespace
			}
		}
		gvr := record.Identity.GVR
		ri := types.NewResourceIdentifier(gvr.Group, gvr.Version, gvr.Resource, namespace, g.Rendered.GetName())
		g.Resource = &ri
	}
}

// generatedRender is one generated object one render root produced, with the transformations
// kustomize recorded on it.
type generatedRender struct {
	root     string
	in       string
	rendered RenderedEvidence
}

// generatedObjects groups the generated renders of a scan into one GeneratedObject per entry and
// namespace. valuesFiles are the files a release names as a values file (helmValueFileRefs).
//
// Whether two render roots share an entry, and what else reads its inputs, is the dependency
// graph's to say, on the write path: the fan-in check refuses a write into a file two roots read,
// and the writer tells PlanGeneratedDelete which inputs are shared.
func generatedObjects(
	renders []generatedRender,
	kusts map[string]*kustomizationDoc,
	valuesFiles map[string]struct{},
) []*GeneratedObject {
	type objectKey struct{ in, kind, name, namespace string }
	seen := map[objectKey]struct{}{}
	var out []*GeneratedObject
	for _, r := range renders {
		key := objectKey{
			in: r.in, kind: r.rendered.Object.GetKind(), name: r.rendered.Object.GetName(),
			namespace: r.rendered.Object.GetNamespace(),
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		entry := generatorEntryFor(kusts[slashDir(r.in)], r)
		out = append(out, &GeneratedObject{
			GeneratedIn:  r.in,
			Entry:        entry,
			Rendered:     r.rendered.Object,
			ValuesInputs: valuesInputsOf(entry, valuesFiles),
		})
	}
	return out
}

// valuesInputsOf is the entry's inputs a release names as a values file.
func valuesInputsOf(entry *ConfigMapGeneratorEntry, valuesFiles map[string]struct{}) map[string]struct{} {
	if entry == nil {
		return nil
	}
	out := map[string]struct{}{}
	for _, p := range entry.inputPaths() {
		if _, ok := valuesFiles[p]; ok {
			out[p] = struct{}{}
		}
	}
	return out
}

// generatorEntryFor finds the entry that rendered a generated object, when the render proves one
// (GeneratorEntryOf).
func generatorEntryFor(doc *kustomizationDoc, r generatedRender) *ConfigMapGeneratorEntry {
	if doc == nil {
		return nil
	}
	candidates := make([]GeneratorCandidate, len(doc.configMapGenerators))
	for i, e := range doc.configMapGenerators {
		candidates[i] = e.candidate
	}
	i, ok := GeneratorEntryOf(candidates, r.rendered)
	if !ok {
		return nil
	}
	return &doc.configMapGenerators[i]
}

// GeneratedObjectsFor returns every generated object the live object can be: same apiVersion,
// kind and name, and either the same namespace or none, which is the render of a folder whose
// namespace is supplied downstream. More than one result is an object with no single source.
func (s *ManifestStore) GeneratedObjectsFor(live *unstructured.Unstructured) []*GeneratedObject {
	if live == nil {
		return nil
	}
	var out []*GeneratedObject
	for _, g := range s.generated {
		r := g.Rendered
		if r.GetAPIVersion() != live.GetAPIVersion() || r.GetKind() != live.GetKind() ||
			r.GetName() != live.GetName() {
			continue
		}
		if r.GetNamespace() != live.GetNamespace() && r.GetNamespace() != "" {
			continue
		}
		out = append(out, g)
	}
	return out
}

// GeneratedWrite is one file a generator write rewrites: an input file, or the kustomization for
// a literal, a files: item or a removed entry. A nil Content deletes the file.
type GeneratedWrite struct {
	Path    string
	Content []byte
	// NewInput says the file is new, written for a new key and added to the entry's files: list: it
	// is a generator input before any scan has registered it as one.
	NewInput bool
}

// GeneratorTree is what a generator write reads of the tree, every path slash and relative to the
// scan root.
type GeneratorTree struct {
	// WriteScope is the write jail: empty, everything is writable.
	WriteScope string
	// Read returns a file's current bytes, as the batch has left them.
	Read func(path string) ([]byte, bool)
	// Shared reports an input something besides the entry reads: another generator entry, a
	// resources: entry, a patch, a release. A file it reports is kept when the entry stops reading
	// it. Nil reports every file shared.
	Shared func(path string) bool
	// Occupied reports a path the tree holds, as a file of any kind or as a folder, whether or not
	// the scan reads it: a new input file is never written over one. Nil reports every path
	// occupied.
	Occupied func(path string) bool
}

// shared is Shared, or true when it is nil.
func (t GeneratorTree) shared(path string) bool { return t.Shared == nil || t.Shared(path) }

// occupied is Occupied, or true when it is nil.
func (t GeneratorTree) occupied(path string) bool { return t.Occupied == nil || t.Occupied(path) }

// errGeneratedWrite marks a generated object the writer cannot write back. The message says why;
// the caller names the object and the kustomization.
var errGeneratedWrite = errors.New("no destination for the change")

// PlanGeneratedWrite plans the write of desired, the live object as the writer projects it, into
// the inputs of the generator that renders gen, over tree. An error is a refusal and names the
// reason; nothing has been written.
//
// A changed key lands in the input it came from. A new key lands in the entry's one env file, else
// in its literals:, else in a new file named after the key in the folder of its files: inputs, or
// beside the kustomization when it has none, which joins files:. A removed key leaves its env line,
// its literal or its files: item; a file no other input reads goes with its item.
//
// A desired object the generator already renders plans nothing, and so needs no input it may
// write: a generator in a read-only base, or one two render roots share, is matched as it stands.
// The oracle still proves the render equals the live object.
func PlanGeneratedWrite(
	gen *GeneratedObject,
	desired *unstructured.Unstructured,
	tree GeneratorTree,
) ([]GeneratedWrite, error) {
	if rendersUnchanged(gen.Rendered, desired) {
		return nil, nil
	}
	entry, err := writableEntry(gen, tree.WriteScope)
	if err != nil {
		return nil, err
	}
	if fields := changedOutsideData(desired, gen.Rendered); len(fields) > 0 {
		return nil, fmt.Errorf("%w: %s changed, and a generated ConfigMap takes it from the kustomization, "+
			"not from an input file", errGeneratedWrite, strings.Join(fields, ", "))
	}

	current, err := readGeneratorSources(entry, tree.Read)
	if err != nil {
		return nil, err
	}
	liveBinary, _, _ := unstructured.NestedStringMap(desired.Object, "binaryData")
	if !equalStringMaps(liveBinary, current.binary) {
		return nil, fmt.Errorf("%w: binaryData changed, and the operator writes no binary input file",
			errGeneratedWrite)
	}

	plan := generatorPlan{
		entry: entry, tree: tree, valuesInputs: gen.ValuesInputs,
		files: map[string][]byte{}, created: map[string]bool{}, dropped: map[string]bool{},
	}
	liveData, _, _ := unstructured.NestedStringMap(desired.Object, "data")
	for _, key := range sortedKeysOfSet(unionStringKeys(liveData, current.data)) {
		if err := plan.key(key, liveData, current); err != nil {
			return nil, err
		}
	}
	if err := plan.applyLiterals(); err != nil {
		return nil, err
	}
	if err := plan.applyFileEdits(); err != nil {
		return nil, err
	}
	return plan.writes(), nil
}

// rendersUnchanged reports whether rendered, the generator's render as Git stands, already is
// desired, setting the namespace aside as changedOutsideData does: the oracle compares it.
func rendersUnchanged(rendered, desired *unstructured.Unstructured) bool {
	if len(changedOutsideData(desired, rendered)) > 0 {
		return false
	}
	for _, field := range []string{"data", "binaryData"} {
		want, _, _ := unstructured.NestedStringMap(desired.Object, field)
		have, _, _ := unstructured.NestedStringMap(rendered.Object, field)
		if !equalStringMaps(want, have) {
			return false
		}
	}
	return true
}

// writableEntry is the entry behind gen, or the refusal that says why its inputs are not this
// target's to write: no single entry, or one in a read-only base. An entry two render roots share
// is the fan-in check's to refuse, which counts the roots that read each file the write changes.
func writableEntry(gen *GeneratedObject, writeScope string) (*ConfigMapGeneratorEntry, error) {
	entry := gen.Entry
	if entry == nil {
		return nil, fmt.Errorf("%w: %s holds no single configMapGenerator entry named %q",
			errGeneratedWrite, gen.GeneratedIn, gen.Rendered.GetName())
	}
	if writeScope != "" && !pathWithin(entry.KustomizationPath, writeScope) {
		return nil, fmt.Errorf("%w: the generator lives in %s, which this target reads and never writes",
			errGeneratedWrite, entry.KustomizationPath)
	}
	return entry, nil
}

// PlanGeneratedDelete plans the removal of the object gen renders: its entry leaves
// configMapGenerator:, and every input file only that entry reads is deleted. An input shared
// reports stays, and so does one a release names as a values file and one outside the write jail.
// read returns a file's current bytes; shared reports an input something besides this entry reads:
// another generator entry, a resources: entry, a patch, a release. An error is a refusal and names
// the reason.
func PlanGeneratedDelete(gen *GeneratedObject, tree GeneratorTree) ([]GeneratedWrite, error) {
	entry, err := writableEntry(gen, tree.WriteScope)
	if err != nil {
		return nil, err
	}
	kustomization, ok := tree.Read(entry.KustomizationPath)
	if !ok {
		return nil, fmt.Errorf("%w: cannot read %s", errGeneratedWrite, entry.KustomizationPath)
	}
	res, diags := manifestedit.RemoveConfigMapGeneratorEntry(entry.KustomizationPath, kustomization, entry.ID())
	if res.Mode != manifestedit.EditPatched {
		return nil, fmt.Errorf("%w: the entry cannot be removed from %s%s",
			errGeneratedWrite, entry.KustomizationPath, diagnosticSuffix(diags))
	}
	writes := []GeneratedWrite{{Path: entry.KustomizationPath, Content: res.Content}}
	for _, p := range sortedKeysOfSet(pathsSet(entry.inputPaths())) {
		if !deletable(p, gen.ValuesInputs, tree) {
			continue
		}
		writes = append(writes, GeneratedWrite{Path: p})
	}
	return writes, nil
}

// deletable reports an input the entry stops reading that can go with it: the tree holds it inside
// the write jail, and nothing else reads it, a release's values file included.
func deletable(p string, valuesInputs map[string]struct{}, tree GeneratorTree) bool {
	_, values := valuesInputs[p]
	_, present := tree.Read(p)
	return present && !values && !tree.shared(p) && (tree.WriteScope == "" || pathWithin(p, tree.WriteScope))
}

func pathsSet(paths []string) map[string]struct{} {
	out := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		out[p] = struct{}{}
	}
	return out
}

// diagnosticSuffix renders an editor's diagnostics after a refusal's sentence.
func diagnosticSuffix(diags []manifestedit.Diagnostic) string {
	if len(diags) == 0 {
		return ""
	}
	parts := make([]string, 0, len(diags))
	for _, d := range diags {
		parts = append(parts, d.Message)
	}
	return ": " + strings.Join(parts, "; ")
}

// generatorPlan accumulates the new content of each input file a write touches.
type generatorPlan struct {
	entry *ConfigMapGeneratorEntry
	tree  GeneratorTree
	// valuesInputs are the inputs a release names as a values file, which no write may touch.
	valuesInputs map[string]struct{}
	files        map[string][]byte
	// created are the new files written for new keys; dropped are the files: items removed keys
	// leave, by source.
	created, dropped map[string]bool
	// literals and fileEdits are the literals: and files: edits, applied to the kustomization in one
	// call each at the end.
	literals  []manifestedit.LiteralEdit
	fileEdits []manifestedit.FileSourceEdit
}

// key routes one data key's difference between the live object and the inputs.
func (p *generatorPlan) key(key string, live map[string]string, current generatorSources) error {
	value, inLive := live[key]
	was, inCurrent := current.data[key]
	switch {
	case inLive && inCurrent && value == was:
		return nil
	case !inCurrent:
		return p.added(key, value)
	}
	src, known := current.source[key]
	switch {
	case !known:
		return fmt.Errorf("%w: key %q has no input file", errGeneratedWrite, key)
	case src.kind == sourceLiteral && !inLive:
		p.literals = append(p.literals, manifestedit.LiteralEdit{Key: key, Remove: true})
		return nil
	case src.kind == sourceLiteral:
		p.literals = append(p.literals, manifestedit.LiteralEdit{Key: key, Value: value})
		return nil
	case !inLive:
		return p.removed(key, src)
	case src.kind == sourceFile:
		if err := p.writable(src.path); err != nil {
			return err
		}
		p.files[src.path] = []byte(value)
		return nil
	default:
		return p.setEnv(src.path, key, value)
	}
}

// added routes a key the live object has and the inputs do not: to the entry's one env file, or,
// for an entry with no env file, to its literals:.
func (p *generatorPlan) added(key, value string) error {
	switch {
	case len(p.entry.Envs) == 1:
		return p.setEnv(p.entry.Envs[0], key, value)
	case len(p.entry.Envs) > 1:
		return fmt.Errorf("%w: key %q is new, and the entry has %d envs: files, so no single one to add it to",
			errGeneratedWrite, key, len(p.entry.Envs))
	case len(p.entry.Literals) > 0:
		p.literals = append(p.literals, manifestedit.LiteralEdit{Key: key, Value: value})
		return nil
	default:
		return p.addFile(key, value)
	}
}

// addFile writes a new key of an entry with no env file and no literals: to a file named after the
// key, in the one folder of the entry's files: inputs, or beside the kustomization when it has none,
// and adds the file to files:. Inputs in more than one folder leave no folder to choose; a file or
// folder the tree holds at that path is never written over.
func (p *generatorPlan) addFile(key, value string) error {
	dir, err := p.newInputFolder(key)
	if err != nil {
		return err
	}
	if key == "." || key == ".." || strings.ContainsAny(key, "/=") || isRecognizedArtifact(key) ||
		key == ObsoleteIgnoreFile {
		return fmt.Errorf("%w: key %q is new, and it cannot name a file of its own", errGeneratedWrite, key)
	}
	target := cleanJoin(dir, key)
	if _, planned := p.files[target]; planned || p.tree.occupied(target) {
		return fmt.Errorf("%w: key %q is new, and %s already exists", errGeneratedWrite, key, target)
	}
	if err := p.writable(target); err != nil {
		return err
	}
	source, ok := relativeTo(slashDir(p.entry.KustomizationPath), target)
	if !ok || strings.Contains(source, "=") {
		return fmt.Errorf("%w: key %q is new, and the files: list cannot name %s", errGeneratedWrite, key, target)
	}
	p.files[target] = []byte(value)
	p.created[target] = true
	p.fileEdits = append(p.fileEdits, manifestedit.FileSourceEdit{Source: source})
	return nil
}

// newInputFolder is the folder a new key's file goes to: the one folder of the entry's files:
// inputs, or the kustomization's own when it has none.
func (p *generatorPlan) newInputFolder(key string) (string, error) {
	folders := map[string]struct{}{}
	for _, f := range p.entry.Files {
		folders[slashDir(f.Path)] = struct{}{}
	}
	switch len(folders) {
	case 0:
		return slashDir(p.entry.KustomizationPath), nil
	case 1:
		for dir := range folders {
			return dir, nil
		}
	}
	return "", fmt.Errorf("%w: key %q is new, and the entry's files: inputs are in %d folders (%s), "+
		"so no single one to add it to", errGeneratedWrite, key, len(folders),
		strings.Join(orDotAll(sortedKeysOfSet(folders)), ", "))
}

// orDotAll is dirs with the tree root named ".".
func orDotAll(dirs []string) []string {
	out := make([]string, len(dirs))
	for i, d := range dirs {
		out[i] = orDot(d)
	}
	return out
}

// relativeTo is target as a path relative to dir, both slash and relative to one root: what a
// kustomization in dir lists to read target.
func relativeTo(dir, target string) (string, bool) {
	if dir == "" || dir == "." {
		return target, target != ""
	}
	if rest, ok := strings.CutPrefix(target, dir+"/"); ok {
		return rest, true
	}
	parent := slashDir(dir)
	up, ok := relativeTo(parent, target)
	if !ok {
		return "", false
	}
	return "../" + up, true
}

// applyFileEdits folds the files: edits into the kustomization, in one edit of the entry.
func (p *generatorPlan) applyFileEdits() error {
	if len(p.fileEdits) == 0 {
		return nil
	}
	path := p.entry.KustomizationPath
	res, diags := manifestedit.EditConfigMapGeneratorFiles(path, p.content(path), p.entry.ID(), p.fileEdits)
	switch res.Mode {
	case manifestedit.EditPatched:
		p.files[path] = res.Content
		return nil
	case manifestedit.EditNoChange:
		return nil
	case manifestedit.EditSkipped, manifestedit.EditDeleted, manifestedit.EditWholeReplace:
	}
	return fmt.Errorf("%w: the files: of the entry cannot be edited%s", errGeneratedWrite, diagnosticSuffix(diags))
}

// applyLiterals folds the literal edits into the kustomization, in one edit of the entry.
func (p *generatorPlan) applyLiterals() error {
	if len(p.literals) == 0 {
		return nil
	}
	path := p.entry.KustomizationPath
	res, diags := manifestedit.EditConfigMapGeneratorLiterals(path, p.content(path), p.entry.ID(), p.literals)
	switch res.Mode {
	case manifestedit.EditPatched:
		p.files[path] = res.Content
		return nil
	case manifestedit.EditNoChange:
		return nil
	case manifestedit.EditSkipped, manifestedit.EditDeleted, manifestedit.EditWholeReplace:
	}
	return fmt.Errorf("%w: the literals: of the entry cannot be edited%s",
		errGeneratedWrite, diagnosticSuffix(diags))
}

// removed routes a key the inputs have and the live object does not: its env line goes, and a
// files: key's item leaves files:, with the file when nothing else reads it (writes).
func (p *generatorPlan) removed(key string, src generatorSource) error {
	if src.kind == sourceFile {
		p.dropped[src.item] = true
		p.fileEdits = append(p.fileEdits, manifestedit.FileSourceEdit{Source: src.item, Remove: true})
		return nil
	}
	if err := p.writable(src.path); err != nil {
		return err
	}
	p.files[src.path] = removeEnvKey(p.content(src.path), key)
	return nil
}

// setEnv sets key on its line of the env file at path, appending a line when there is none.
func (p *generatorPlan) setEnv(path, key, value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("%w: the value of key %q spans lines, which a line of %s cannot hold",
			errGeneratedWrite, key, path)
	}
	if err := p.writable(path); err != nil {
		return err
	}
	p.files[path] = setEnvValue(p.content(path), key, value)
	return nil
}

// writable refuses an input file outside the write jail, and one a release reads as a values file:
// the oracle renders the kustomization, and cannot see what the edit does to the release.
func (p *generatorPlan) writable(path string) error {
	if p.tree.WriteScope != "" && !pathWithin(path, p.tree.WriteScope) {
		return fmt.Errorf("%w: %s is outside spec.path", errGeneratedWrite, path)
	}
	if _, values := p.valuesInputs[path]; values {
		return fmt.Errorf("%w: %s is also a release's values file, which the render cannot check",
			errGeneratedWrite, path)
	}
	return nil
}

// content is an input file's bytes as the plan has left them so far.
func (p *generatorPlan) content(path string) []byte {
	if c, ok := p.files[path]; ok {
		return c
	}
	c, _ := p.tree.Read(path)
	return c
}

// writes returns the planned files that differ from what the tree holds, and the files dropped
// items leave that nothing reads any more, sorted by path.
func (p *generatorPlan) writes() []GeneratedWrite {
	for _, path := range p.unread() {
		p.files[path] = nil
	}
	paths := make([]string, 0, len(p.files))
	for path := range p.files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var out []GeneratedWrite
	for _, path := range paths {
		if before, ok := p.tree.Read(path); ok && p.files[path] != nil && bytes.Equal(before, p.files[path]) {
			continue
		}
		out = append(out, GeneratedWrite{Path: path, Content: p.files[path], NewInput: p.created[path]})
	}
	return out
}

// unread lists the files the dropped files: items read that can go: no item of the entry left reads
// them, and deletable says nothing else does.
func (p *generatorPlan) unread() []string {
	if len(p.dropped) == 0 {
		return nil
	}
	kept := pathsSet(p.entry.Envs)
	for _, f := range p.entry.Files {
		if !p.dropped[f.Source] {
			kept[f.Path] = struct{}{}
		}
	}
	var out []string
	for _, f := range p.entry.Files {
		if _, read := kept[f.Path]; !p.dropped[f.Source] || read || !deletable(f.Path, p.valuesInputs, p.tree) {
			continue
		}
		kept[f.Path] = struct{}{} // listed twice under one source: deleted once
		out = append(out, f.Path)
	}
	return out
}

// changedOutsideData names the top-level fields, and the metadata fields, in which desired and
// rendered differ once data, binaryData and the namespace are set aside. The namespace is the
// oracle's to compare: it knows when a target supplies it downstream.
func changedOutsideData(desired, rendered *unstructured.Unstructured) []string {
	strip := func(o *unstructured.Unstructured) map[string]interface{} {
		c := o.DeepCopy().Object
		delete(c, "data")
		delete(c, "binaryData")
		unstructured.RemoveNestedField(c, "metadata", "namespace")
		return c
	}
	a, b := strip(desired), strip(rendered)
	var out []string
	for _, key := range sortedKeysOfSet(unionAnyKeys(a, b)) {
		if key != "metadata" {
			if !sameValue(a[key], b[key]) {
				out = append(out, key)
			}
			continue
		}
		am, _ := a[key].(map[string]interface{})
		bm, _ := b[key].(map[string]interface{})
		for _, field := range sortedKeysOfSet(unionAnyKeys(am, bm)) {
			if !sameValue(am[field], bm[field]) {
				out = append(out, "metadata."+field)
			}
		}
	}
	return out
}

func sameValue(a, b interface{}) bool {
	return sameObject(&unstructured.Unstructured{Object: map[string]interface{}{"v": a}},
		&unstructured.Unstructured{Object: map[string]interface{}{"v": b}})
}

// sourceKind is where a generated key's value comes from.
type sourceKind int

const (
	sourceFile sourceKind = iota
	sourceEnv
	sourceLiteral
)

type generatorSource struct {
	kind sourceKind
	path string
	// item is a files: source's item as the list holds it.
	item string
}

// generatorSources is the data an entry's inputs produce, read the way kustomize reads them
// (api/kv), and where each key came from.
type generatorSources struct {
	data   map[string]string
	binary map[string]string
	source map[string]generatorSource
}

// readGeneratorSources reads an entry's inputs as they stand. kustomize loads envs:, then
// literals:, then files:, and a key repeated across them fails the build, so the order only
// decides which source a refusal names.
func readGeneratorSources(
	entry *ConfigMapGeneratorEntry,
	read func(string) ([]byte, bool),
) (generatorSources, error) {
	out := generatorSources{
		data:   map[string]string{},
		binary: map[string]string{},
		source: map[string]generatorSource{},
	}
	for _, env := range entry.Envs {
		if err := out.readEnv(env, read); err != nil {
			return generatorSources{}, err
		}
	}
	for _, literal := range entry.Literals {
		key, value, ok := parseLiteralSource(literal)
		if !ok {
			return generatorSources{}, fmt.Errorf("%w: literal %q does not parse", errGeneratedWrite, literal)
		}
		if err := out.add(key, value, generatorSource{kind: sourceLiteral}); err != nil {
			return generatorSources{}, err
		}
	}
	for _, f := range entry.Files {
		if err := out.readFile(f, read); err != nil {
			return generatorSources{}, err
		}
	}
	return out, nil
}

// add records one key, refusing a key a second input repeats.
func (g generatorSources) add(key, value string, src generatorSource) error {
	if _, dup := g.source[key]; dup {
		return fmt.Errorf("%w: key %q is set by more than one input of the entry", errGeneratedWrite, key)
	}
	g.source[key] = src
	g.data[key] = value
	return nil
}

// readEnv records every pair of one envs: file.
func (g generatorSources) readEnv(env string, read func(string) ([]byte, bool)) error {
	content, ok := read(env)
	if !ok {
		return fmt.Errorf("%w: cannot read %s", errGeneratedWrite, env)
	}
	for _, kv := range envPairs(content) {
		if err := g.add(kv.key, kv.value, generatorSource{kind: sourceEnv, path: env}); err != nil {
			return err
		}
	}
	return nil
}

// readFile records one files: source. kustomize puts a file that is not UTF-8 into binaryData,
// base64-encoded.
func (g generatorSources) readFile(f GeneratorFileSource, read func(string) ([]byte, bool)) error {
	content, ok := read(f.Path)
	if !ok {
		return fmt.Errorf("%w: cannot read %s", errGeneratedWrite, f.Path)
	}
	src := generatorSource{kind: sourceFile, path: f.Path, item: f.Source}
	if err := g.add(f.Key, string(content), src); err != nil {
		return err
	}
	if !utf8.Valid(content) {
		delete(g.data, f.Key)
		g.binary[f.Key] = base64.StdEncoding.EncodeToString(content)
	}
	return nil
}

// parseLiteralSource splits a literals: entry the way kustomize does (kv.parseLiteralSource):
// at the first "=", with one pair of matching surrounding quotes removed from the value.
func parseLiteralSource(source string) (string, string, bool) {
	key, value, found := strings.Cut(source, "=")
	if !found || key == "" {
		return "", "", false
	}
	if len(value) >= 2 && value[0] == value[len(value)-1] && (value[0] == '"' || value[0] == '\'') {
		value = value[1 : len(value)-1]
	}
	return key, value, true
}

// utf8BOM is the byte-order mark kustomize strips from an env file's first line.
const utf8BOM = "\xEF\xBB\xBF"

// envLine is one line of an env file, as kustomize reads it (kv.keyValuesFromLine).
type envLine struct {
	// raw is the line with its terminator.
	raw []byte
	// prefix is what precedes the key: a byte-order mark and leading whitespace.
	prefix []byte
	// key is empty for a blank line or a comment.
	key, value string
	// terminator is "\n", "\r\n", or empty on a last line without one.
	terminator string
}

type envPair struct{ key, value string }

// envLines splits an env file into lines and parses each as kustomize does: leading whitespace
// is trimmed, a line starting with "#" is a comment, the key is everything before the first "="
// and the value everything after it, verbatim. A line with no "=" is a key with an empty value.
func envLines(content []byte) []envLine {
	var out []envLine
	for i := 0; len(content) > 0; i++ {
		end := bytes.IndexByte(content, '\n')
		raw := content
		if end >= 0 {
			raw = content[:end+1]
		}
		content = content[len(raw):]

		line := envLine{raw: raw}
		body := raw
		switch {
		case bytes.HasSuffix(body, []byte("\r\n")):
			body, line.terminator = body[:len(body)-2], "\r\n"
		case bytes.HasSuffix(body, []byte("\n")):
			body, line.terminator = body[:len(body)-1], "\n"
		}
		start := 0
		if i == 0 && bytes.HasPrefix(body, []byte(utf8BOM)) {
			start = len(utf8BOM)
		}
		trimmed := bytes.TrimLeftFunc(body[start:], unicode.IsSpace)
		line.prefix = body[:len(body)-len(trimmed)]
		if len(trimmed) > 0 && trimmed[0] != '#' {
			key, value, _ := strings.Cut(string(trimmed), "=")
			line.key, line.value = key, value
		}
		out = append(out, line)
	}
	return out
}

// envPairs is the key/value pairs of an env file, in order.
func envPairs(content []byte) []envPair {
	var out []envPair
	for _, l := range envLines(content) {
		if l.key != "" {
			out = append(out, envPair{key: l.key, value: l.value})
		}
	}
	return out
}

// setEnvValue sets key to value on the first line that defines it, keeping the line's indent and
// terminator, or appends "key=value" when no line does.
func setEnvValue(content []byte, key, value string) []byte {
	var out []byte
	set := false
	for _, l := range envLines(content) {
		if !set && l.key == key {
			out = append(out, l.prefix...)
			out = append(out, key+"="+value+l.terminator...)
			set = true
			continue
		}
		out = append(out, l.raw...)
	}
	if set {
		return out
	}
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return append(out, key+"="+value+"\n"...)
}

// removeEnvKey drops every line that defines key.
func removeEnvKey(content []byte, key string) []byte {
	out := []byte{}
	for _, l := range envLines(content) {
		if l.key == key {
			continue
		}
		out = append(out, l.raw...)
	}
	return out
}

func equalStringMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func unionStringKeys(a, b map[string]string) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

func unionAnyKeys(a, b map[string]interface{}) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

// pathSet is the set of slash paths of files.
func pathSet(files []manifestedit.FileContent) map[string]struct{} {
	if len(files) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(files))
	for _, f := range files {
		out[filepathToSlash(f.Path)] = struct{}{}
	}
	return out
}
