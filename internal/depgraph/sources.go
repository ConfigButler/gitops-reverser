// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// ---------------------------------------------------------------------------------------------
// Files, documents and kustomize builds.

func docKey(file string, obj *unstructured.Unstructured, index int) string {
	ns := obj.GetNamespace()
	name := obj.GetName()
	if name == "" {
		name = fmt.Sprintf("#%d", index)
	}
	if ns != "" {
		return fmt.Sprintf("%s#%s/%s/%s", file, qualifiedKind(obj), ns, name)
	}
	return fmt.Sprintf("%s#%s/%s", file, qualifiedKind(obj), name)
}

// qualifiedKind is an object's kind with its API group: "Deployment.apps", or "ConfigMap" for
// the core group. Two kinds of one name in different groups are different objects.
func qualifiedKind(obj *unstructured.Unstructured) string {
	if group := groupOf(obj.GetAPIVersion()); group != "" {
		return obj.GetKind() + "." + group
	}
	return obj.GetKind()
}

// renderedKey is the key of a rendered node: the directory built and the object's identity.
func renderedKey(dir string, obj *unstructured.Unstructured) string {
	return fmt.Sprintf("%s|%s|%s|%s", dir, qualifiedKind(obj), obj.GetNamespace(), obj.GetName())
}

// generatorEvidence names the generator on a produces edge, in the kustomization's own field
// names: "configMapGenerator", "secretGenerator".
func generatorEvidence(builtin string) string {
	if builtin == "" {
		return "generator"
	}
	return strings.ToLower(builtin[:1]) + builtin[1:]
}

// dirNode is the node of a directory: what a change to the set of files under it reaches.
func dirNode(dir string) string {
	return string(KindFile) + ":" + dir + "/"
}

// subtreeNode is the node of everything under a directory: what any change to a file under it,
// its content included, reaches. A reader whose reads the graph does not know, such as an Argo
// CD plugin, depends on the whole subtree it could read.
func subtreeNode(dir string) string {
	return string(KindFile) + ":" + dir + "/**"
}

// fileFrag draws a file of documents: a file node, and a document node for every document that
// carries a kind. A kustomization file is a build directive, not a document: declFrag gives it its
// own edge. The frag of the file before is taken over when its bytes are the same.
func (b *builder) fileFrag(p string, entry fileEntry, old *frag) *frag {
	if old != nil && (old.sum == entry.sum || fault(faultParsedByPath)) {
		return old
	}
	b.work.FilesParsed++
	return b.drawFrag(fragFile+p, old, func(f *frag) {
		f.sum = entry.sum
		fileID := b.g.node(KindFile, p)
		if entry.unread != "" {
			b.g.gapf(fileID, "%s: "+unreadableContent+": %s", p, entry.unread)
		}
		seen := map[string]struct{}{}
		for _, d := range parseDocuments(p, entry.content) {
			_, dup := seen[d.id]
			seen[d.id] = struct{}{}
			f.docs = append(f.docs, d)
			// One piece per document: a file of many documents draws again only the ones that
			// changed.
			b.drawPiece(d.id, canonicalJSON([]any{d.digest, dup}), func(*piece) {
				if dup {
					b.g.gapf(fileID, "%s holds two documents with the identity %s", p, d.id)
				}
				b.g.node(KindDocument, strings.TrimPrefix(d.id, string(KindDocument)+":"))
				b.g.edge(fileID, d.id, EdgeContains, "")
				if d.digest != "" {
					b.g.fingerprint(d.id, d.digest)
				}
			})
		}
	})
}

// holdsDocuments reports whether a file is read as documents: a manifest that is not a build file.
func holdsDocuments(p string, content []byte) bool {
	return isManifestPath(p) && (!isKustomizationFile(p) || isFluxKustomizationCR(content))
}

// parseDocuments reads every object a file declares, with its node ID: each document that carries a
// kind, and each item of a list in place of the list (listItems).
func parseDocuments(p string, content []byte) []sourceDoc {
	var out []sourceDoc
	for i, body := range documentBodies(content) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || obj.GetKind() == "" {
			continue
		}
		items, isList := listItems(obj)
		if !isList {
			out = append(out, sourceDoc{
				id: string(KindDocument) + ":" + docKey(p, obj, i), file: p, obj: obj, digest: contentDigest(obj),
			})
			continue
		}
		for j, item := range items {
			// An unnamed item is told apart by its place in the list, after its document's.
			out = append(out, sourceDoc{
				id:   string(KindDocument) + ":" + docKey(p, item, i*listIndexStride+j+1),
				file: p, obj: item, digest: contentDigest(item),
			})
		}
	}
	return out
}

// listIndexStride spaces the positions of a list's items apart from the next document's.
const listIndexStride = 1 << 16

// listItems is what an applier makes of a list: kustomize, and so Flux, and Argo CD each apply the
// items of a kind ending in "List" that holds an items array, never the list itself, and a list
// among the items is expanded the same way (inlineAnyEmbeddedLists in kustomize's resource factory).
// An item that is not an object with a kind is dropped, as a document without one is. isList is false
// for any other object.
func listItems(obj *unstructured.Unstructured) ([]*unstructured.Unstructured, bool) {
	raw, held := obj.Object["items"]
	if !strings.HasSuffix(obj.GetKind(), "List") || !held {
		return nil, false
	}
	slice, _ := raw.([]any)
	var out []*unstructured.Unstructured
	for _, it := range slice {
		m, isObject := it.(map[string]any)
		if !isObject {
			continue
		}
		item := &unstructured.Unstructured{Object: m}
		if item.GetKind() == "" {
			continue
		}
		if nested, isList := listItems(item); isList {
			out = append(out, nested...)
			continue
		}
		out = append(out, item)
	}
	return out, true
}

// HoldsList reports a manifest file holding a list: a document of a kind ending in "List" with an
// items array, which appliers expand into its items. The operator manages documents, not the items
// of a list, so a file holding one is a file it cannot manage.
func HoldsList(p string, content []byte) bool {
	if !isManifestPath(p) {
		return false
	}
	for _, body := range documentBodies(content) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil {
			continue
		}
		if _, isList := listItems(obj); isList {
			return true
		}
	}
	return false
}

// documentBodies is every document of a file, empty ones included. manifestedit.DocumentCount
// counts only the documents that are not empty, so a loop over that count stops short of the
// last document of a file holding an empty one.
func documentBodies(content []byte) [][]byte {
	return manifestedit.DocumentBodies(content)
}

// ChangedNodes names what changes would change in the tree g describes, as precisely as the graph
// can address it. It reads only the changed files, whatever the size of the tree:
//
//   - the documents whose content changed, appeared or went away;
//   - the whole file as well when it holds no documents (a build file, a generator input), when
//     its bytes changed but its documents did not (a comment, an unparsed part), or when the set
//     of document identities in it changed (a document added, removed or renamed): an identity
//     change is a structure change, which the file's readers must see; and when either
//     revision holds a document that does not parse (unparsedPart);
//   - for a file that appeared or went away, the file and every directory above it, so a
//     reader of a directory's membership (a GitTarget, a Flux path without a kustomization,
//     an Argo CD directory source or generator) is reached;
//   - for every changed file, the subtree of every directory above it (subtreeNode).
//
// A change that names only a blob is read through Options.Read, as Apply reads it. A blob that
// cannot be read leaves no content to compare: the file and every document it held change.
func (g *Graph) ChangedNodes(changes []FileChange) []string {
	set := map[string]struct{}{}
	for _, c := range g.effective(changes) {
		entry, existed := g.st.files.get(c.Path)
		before := entry.content
		var after []byte
		if !c.Removed {
			after, _ = contentOf(c, g.st.opts.Read)
		}
		addChangedFile(set, c.Path, before, after, existed == c.Removed)
	}
	return sortedKeys(set)
}

// addChangedFile adds what one changed file changes to set; appeared says the file appeared or
// went away.
func addChangedFile(set map[string]struct{}, p string, before, after []byte, appeared bool) {
	for _, dir := range ancestorDirs(p) {
		set[subtreeNode(dir)] = struct{}{}
		if appeared {
			set[dirNode(dir)] = struct{}{}
		}
	}
	docs, identityChanged := changedDocuments(p, before, after)
	if len(docs) == 0 || identityChanged || appeared || unparsedPart(p, before) || unparsedPart(p, after) {
		set[string(KindFile)+":"+p] = struct{}{}
	}
	for _, d := range docs {
		set[d] = struct{}{}
	}
}

// unparsedPart reports a manifest file holding a document the graph does not read as an object:
// one that does not parse, or has no kind. Whether such a document fails its reader (an Argo CD
// directory, Flux's generated kustomization) depends on all of the file, so a change to the file
// is a change to the file itself, not only to the documents that parse.
func unparsedPart(p string, content []byte) bool {
	if !holdsDocuments(p, content) {
		return false
	}
	for _, body := range documentBodies(content) {
		var v any
		if err := yaml.Unmarshal(body, &v); err != nil {
			return true
		}
		if obj, isObject := v.(map[string]any); v != nil && (!isObject || obj["kind"] == nil || obj["kind"] == "") {
			return true
		}
	}
	return false
}

// ancestorDirs lists the directories above a path, nearest first, ending with ".".
func ancestorDirs(p string) []string {
	var out []string
	for dir := slashDir(p); ; dir = slashDir(dir) {
		out = append(out, dir)
		if dir == "." {
			return out
		}
	}
}

// changedDocuments compares the documents of two versions of one file, by identity, and reports
// whether the set of identities differs.
func changedDocuments(p string, before, after []byte) ([]string, bool) {
	if !holdsDocuments(p, before) && !holdsDocuments(p, after) {
		return nil, false
	}
	canonical := func(content []byte) map[string]string {
		out := map[string]string{}
		for _, d := range parseDocuments(p, content) {
			raw, err := json.Marshal(d.obj.Object)
			if err != nil {
				raw = nil
			}
			out[d.id] = string(raw)
		}
		return out
	}
	a, c := canonical(before), canonical(after)
	var out []string
	identityChanged := false
	for id, v := range c {
		old, existed := a[id]
		identityChanged = identityChanged || !existed
		if old != v || !existed {
			out = append(out, id)
		}
	}
	for id := range a {
		if _, ok := c[id]; !ok {
			out = append(out, id)
			identityChanged = true
		}
	}
	return out, identityChanged
}

// declFrag draws a kustomization directory and what its kustomization names. It reads the
// kustomization again with the kustomize types, because the analyzer's own parse keeps only what
// the writer models, and a dependency graph must name every input, modelled or not.
func (b *builder) declFrag(dir string) *frag {
	saved := b.saveDrawing()
	defer b.restoreDrawing(saved)
	return b.drawFrag(fragDecl+dir, nil, func(f *frag) {
		file, _ := b.buildOf(dir)
		buildID := b.g.node(KindBuild, dir)
		b.g.edge(b.g.node(KindFile, file), buildID, EdgeControlsDiscovery, "kustomization")
		raw, _ := b.content(file)
		var kt kustypes.Kustomization
		if err := kt.Unmarshal(raw); err != nil {
			b.g.gapf(buildID, "%s: "+unparseableKustomization+": %v", file, err)
			return
		}
		kt.FixKustomization()
		f.cross = crossObjectFeatures(raw)
		for _, r := range kustomizationReads(&kt) {
			b.buildReads(f, dir, file, buildID, r.entry, r.field)
			if target := manifestanalyzer.KustomizeEntryPath(dir, r.entry); target != "" &&
				!manifestanalyzer.IsRemoteKustomizeEntry(r.entry) {
				_, isBuild := b.s.builds.get(target)
				f.named = append(f.named, buildRead{entry: target, field: r.field, isBuild: isBuild})
			}
			f.opensOther = f.opensOther || opensOtherFiles(r.field)
		}
		f.gens = kustomizationGenerators(&kt)
		b.drawGenerators(dir, file, f.gens)
		b.drawTransformers(dir, file, &kt)
		f.opensOther = f.opensOther || len(kt.HelmCharts) > 0
		for _, h := range kt.HelmCharts {
			ext := b.g.node(KindExternal, "helm:"+h.Repo+"/"+h.Name+"@"+h.Version)
			b.g.edge(ext, buildID, EdgeReads, "helmCharts")
		}
		if features := b.renderer.Unmodelled(dir); len(features) > 0 {
			b.g.edge(buildID, buildID, EdgeMayInfluence, "unmodelled: "+strings.Join(features, ","))
		}
	})
}

// generatorDecl is one configMapGenerator or secretGenerator entry of a kustomization, as the graph
// draws it: its field, the kind it generates, the entry as the analyzer matches a rendered object
// to it, and the files it reads.
type generatorDecl struct {
	// field names the entry in the kustomization: "configMapGenerator[0]".
	field string
	// kind is the object it generates, "ConfigMap" or "Secret"; builtin is the generator as
	// kustomize names it in a generated object's origin, "ConfigMapGenerator" or "SecretGenerator".
	kind, builtin string
	candidate     manifestanalyzer.GeneratorCandidate
	inputs        []generatorInput
}

// generatorInput is one file an entry reads, as the entry names it, with the field it reads it under
// ("files" or "envs") and, for a files: source, the data key.
type generatorInput struct{ entry, field, key string }

// evidence is the input's edge evidence: "files: <key>" or "envs".
func (in generatorInput) evidence() string {
	if in.field == "files" {
		return "files: " + in.key
	}
	return in.field
}

// kustomizationGenerators lists every generator entry of a kustomization, configMapGenerator first,
// each in field order. A files: source that does not parse names no file: kustomize fails the build
// on it.
func kustomizationGenerators(kt *kustypes.Kustomization) []generatorDecl {
	var out []generatorDecl
	add := func(field, kind string, i int, args kustypes.GeneratorArgs) {
		d := generatorDecl{
			field: fmt.Sprintf("%s[%d]", field, i), kind: kind, builtin: kind + "Generator",
			candidate: manifestanalyzer.GeneratorCandidateOf(args, kt.GeneratorOptions),
		}
		for _, src := range args.FileSources {
			if key, file, ok := manifestanalyzer.SplitGeneratorFileSource(src); ok {
				d.inputs = append(d.inputs, generatorInput{entry: file, field: "files", key: key})
			}
		}
		for _, env := range args.EnvSources {
			if env != "" {
				d.inputs = append(d.inputs, generatorInput{entry: env, field: "envs"})
			}
		}
		out = append(out, d)
	}
	for i, g := range kt.ConfigMapGenerator {
		add("configMapGenerator", "ConfigMap", i, g.GeneratorArgs)
	}
	for i, g := range kt.SecretGenerator {
		add("secretGenerator", "Secret", i, g.GeneratorArgs)
	}
	return out
}

// generatorKey is the key of one generator entry's node: "<dir>|<kind>|<namespace>|<name>".
func generatorKey(dir string, d generatorDecl) string {
	return strings.TrimPrefix(GeneratorNode(dir, d.kind, d.candidate.Namespace, d.candidate.Name),
		string(KindGenerator)+":")
}

// drawGenerators draws every generator entry of the kustomization in dir: the kustomization holds
// it, and each file it reads that the tree holds fills it. What the entry produces the render draws
// (generatorOf).
func (b *builder) drawGenerators(dir, file string, gens []generatorDecl) {
	for _, d := range gens {
		id := b.g.node(KindGenerator, generatorKey(dir, d))
		b.g.edge(b.g.node(KindFile, file), id, EdgeContains, d.field)
		for _, in := range d.inputs {
			if manifestanalyzer.IsRemoteKustomizeEntry(in.entry) {
				continue
			}
			target := manifestanalyzer.KustomizeEntryPath(dir, in.entry)
			if target != "" && b.exists(target) {
				b.g.edge(b.g.node(KindFile, target), id, EdgeReads, in.evidence())
			}
		}
	}
}

// declared is what a render reads of a kustomization its objects name, as the graph draws it: the
// generator entries, and the image names of the images: entries.
type declared struct {
	gens   []generatorDecl
	images []string
}

// declaredIn is what the kustomization file declares, read once per render: cache holds it by
// file. A kustomization that does not parse declares nothing.
func (b *builder) declaredIn(file string, cache map[string]*declared) *declared {
	if d, ok := cache[file]; ok {
		return d
	}
	d := &declared{}
	raw, _ := b.content(file)
	var kt kustypes.Kustomization
	if err := kt.Unmarshal(raw); err == nil {
		kt.FixKustomization()
		d.gens = kustomizationGenerators(&kt)
		for _, img := range kt.Images {
			d.images = append(d.images, img.Name)
		}
	}
	cache[file] = d
	return d
}

// imageTransformer is the builtin kustomize runs for an images: entry.
const imageTransformer = "ImageTagTransformer"

// transformerKey is the key of a transformer node: "<dir>|<builtin>|<name>".
func transformerKey(dir, builtin, name string) string {
	return cleanPath(dir) + "|" + builtin + "|" + name
}

// transformerNode is the node of a transformer.
func transformerNode(dir, builtin, name string) string {
	return string(KindTransformer) + ":" + transformerKey(dir, builtin, name)
}

// drawTransformers draws every images: entry of the kustomization in dir as the ImageTagTransformer
// kustomize runs for it: the kustomization holds it, and each configurations: file the kustomization
// names is read by it, since one may give it paths beyond kustomize's own, metadata/name among them.
// A base's configurations: reach it too, through the base's build the kustomization reads. What it
// supplies, and what it may rename, the render draws (drawRendered).
func (b *builder) drawTransformers(dir, file string, kt *kustypes.Kustomization) {
	for i, img := range kt.Images {
		id := b.g.node(KindTransformer, transformerKey(dir, imageTransformer, img.Name))
		b.g.edge(b.g.node(KindFile, file), id, EdgeContains, fmt.Sprintf("images[%d]", i))
		for _, c := range kt.Configurations {
			if manifestanalyzer.IsRemoteKustomizeEntry(c) {
				continue
			}
			if target := manifestanalyzer.KustomizeEntryPath(dir, c); target != "" && b.exists(target) {
				b.g.edge(b.g.node(KindFile, target), id, EdgeReads, "configurations")
			}
		}
	}
}

// touchedBy is the transformations kustomize recorded on a rendered object, each from the node that
// runs it: an ImageTagTransformer from every images: entry of the kustomization that configured it,
// since the annotation names the kustomization and not the entry, and any other builtin, or an
// images: transformation whose kustomization lists no entry the graph reads, from the build.
func (b *builder) touchedBy(ro manifestanalyzer.RenderedEvidence, decls map[string]*declared) []touch {
	var out []touch
	for _, t := range ro.TransformedBy {
		evidence := t.Kind
		if t.WritesName {
			evidence += " (may rename: a configurations: field spec writes metadata/name)"
		}
		var images []string
		if t.Kind == imageTransformer {
			images = b.declaredIn(t.ConfiguredIn, decls).images
		}
		if len(images) == 0 {
			out = append(out, touch{node: string(KindBuild) + ":" + slashDir(t.ConfiguredIn), evidence: evidence})
			continue
		}
		for _, name := range images {
			out = append(out, touch{node: transformerNode(slashDir(t.ConfiguredIn), t.Kind, name), evidence: evidence})
		}
	}
	return out
}

// touch is one may-influence edge a transformation draws onto a rendered object: the node that ran
// it, and the builtin.
type touch struct{ node, evidence string }

// generatorOf is the key of the generator node of the entry that made a generated object, when the
// render proves the entry (manifestanalyzer.GeneratorEntryOf), and "" otherwise. decls caches what
// each kustomization the render names declares, read as inputs of the render.
func (b *builder) generatorOf(dir string, ro manifestanalyzer.RenderedEvidence, decls map[string]*declared) string {
	in := ro.GeneratedBy.ConfiguredIn
	if in == "" || (fault(faultGeneratorOwnBuildOnly) && slashDir(in) != dir) {
		return ""
	}
	var of []generatorDecl
	var candidates []manifestanalyzer.GeneratorCandidate
	for _, d := range b.declaredIn(in, decls).gens {
		if d.builtin == ro.GeneratedBy.Kind {
			of = append(of, d)
			candidates = append(candidates, d.candidate)
		}
	}
	i, proven := manifestanalyzer.GeneratorEntryOf(candidates, ro.Object, ro.TransformedBy)
	if fault(faultGeneratorByRenderedName) {
		i, proven = entryByRenderedName(candidates, ro.Object.GetName())
	}
	if !proven {
		return ""
	}
	return generatorKey(slashDir(in), of[i])
}

// entryByRenderedName is the entry whose own name is the rendered name: the match the writer once
// made, which a prefix that renders one entry under another's name defeats. Only
// faultGeneratorByRenderedName uses it.
func entryByRenderedName(candidates []manifestanalyzer.GeneratorCandidate, name string) (int, bool) {
	for i, c := range candidates {
		if c.Name == name {
			return i, true
		}
	}
	return 0, false
}

// opensOtherFiles reports a kustomization field whose files list inputs of their own that the graph
// does not follow: a generator, transformer or validator configuration may name any file.
func opensOtherFiles(field string) bool {
	return field == "generators/transformers" || field == "validators"
}

// buildRead is one local entry a kustomization reads, with the field that names it. isBuild says
// the entry is a kustomization directory, not a file.
type buildRead struct {
	entry, field string
	isBuild      bool
}

// kustomizationReads lists every local entry a kustomization reads, in field order.
func kustomizationReads(kt *kustypes.Kustomization) []buildRead {
	var out []buildRead
	add := func(field string, entries ...string) {
		for _, e := range entries {
			if e != "" {
				out = append(out, buildRead{entry: e, field: field})
			}
		}
	}
	add("resources", kt.Resources...)
	add("components", kt.Components...)
	add("crds", kt.Crds...)
	for i, p := range kt.Patches {
		add(fmt.Sprintf("patches[%d]", i), p.Path)
	}
	// The legacy patch fields move into patches only when kustomize reads them with a filesystem
	// (FixKustomizationPreMarshalling): FixKustomization leaves them where they are.
	//nolint:staticcheck // deprecated, but kustomize still reads it, and so must the graph
	for i, p := range kt.PatchesJson6902 {
		add(fmt.Sprintf("patchesJson6902[%d]", i), p.Path)
	}
	//nolint:staticcheck // deprecated, but kustomize still reads it, and so must the graph
	for i, p := range kt.PatchesStrategicMerge {
		if !strings.Contains(string(p), "\n") {
			add(fmt.Sprintf("patchesStrategicMerge[%d]", i), string(p))
		}
	}
	for i, p := range kt.Replacements {
		add(fmt.Sprintf("replacements[%d]", i), p.Path)
	}
	for _, gen := range kustomizationGenerators(kt) {
		for _, in := range gen.inputs {
			add(generatorReadField+gen.candidate.Name, in.entry)
		}
	}
	for _, h := range kt.HelmCharts {
		add("helmCharts valuesFile", h.ValuesFile)
		add("helmCharts additionalValuesFiles", h.AdditionalValuesFiles...)
	}
	add("generators/transformers", kt.Generators...)
	add("generators/transformers", kt.Transformers...)
	add("validators", kt.Validators...)
	if !fault(faultNoConfigurations) {
		add("configurations", kt.Configurations...)
		add("openapi", kt.OpenAPI["path"])
	}
	return out
}

// generatorReadField starts the field of a build's read of a generator input: "generator <name>".
const generatorReadField = "generator "

// kustomizationFields classifies every field of a kustomization: whether kustomizationReads
// lists the files it names. TestKustomizationFieldsClassified fails on a field kustomize adds that
// is in neither list, so a new file-bearing field cannot be forgotten silently.
func kustomizationFields() ([]string, []string) {
	readsFiles := []string{
		"resources", "bases", "components", "crds", "patches", "patchesStrategicMerge", "patchesJson6902",
		"replacements", "configMapGenerator", "secretGenerator", "helmCharts", "generators", "transformers",
		"validators", "configurations", "openapi",
	}
	noFiles := []string{
		"apiVersion", "kind", "metadata", "namePrefix", "nameSuffix", "namespace", "commonLabels", "labels",
		"commonAnnotations", "images", "imageTags", "replicas", "vars", "sortOptions", "helmGlobals",
		"helmChartInflationGenerator", "generatorOptions", "buildMetadata",
	}
	return readsFiles, noFiles
}

// buildReads records that the build in dir reads one entry: a file, another build, or
// something outside the tree.
func (b *builder) buildReads(f *frag, dir, file, buildID, entry, field string) {
	if manifestanalyzer.IsRemoteKustomizeEntry(entry) {
		b.g.edge(b.g.node(KindExternal, "kustomize:"+entry), buildID, EdgeReads, field)
		b.g.gapf(buildID, "build %s reads remote %s (%s); never fetched", dir, entry, field)
		return
	}
	target := manifestanalyzer.KustomizeEntryPath(dir, entry)
	if target == "" {
		b.g.gapf(buildID, "build %s: %s entry %q escapes the tree", dir, field, entry)
		return
	}
	if _, isKust := b.buildOf(target); isKust {
		b.g.edge(b.g.node(KindBuild, target), buildID, EdgeReads, field)
		f.reads = append(f.reads, buildRead{entry: target, field: field, isBuild: true})
		if field == "components" {
			f.comps = append(f.comps, target)
		}
		// The included build is not a root while this kustomization exists. When it goes away,
		// or when a new one includes a root, the build's own outputs appear or disappear: its
		// root status hangs off the presence of the including file, which its directory names.
		b.g.edge(dirNode(dir), b.g.node(KindBuild, target), EdgeControlsDiscovery,
			"included by "+file+" ("+field+"): a root without it")
		// The including kustomization's content decides it as well: dropping the entry makes the
		// included build a render target, whose objects are outputs of their own even when they
		// render the same.
		if !fault(faultNoRenderTargetStatus) {
			b.g.edge(b.g.node(KindFile, file), targetNode(target), EdgeControlsDiscovery,
				"included by "+file+" ("+field+"): a render target without it")
			b.g.edge(dirNode(dir), targetNode(target), EdgeControlsDiscovery,
				"included by "+file+" ("+field+"): a render target without it")
		}
		return
	}
	// The analyzer reads a patch file to decide whether it models the patch (Unmodelled): its
	// content is an input, where only the presence of any other file is.
	var ok bool
	if strings.HasPrefix(field, "patches") {
		_, ok = b.content(target)
	} else {
		ok = b.exists(target)
	}
	if !ok {
		b.g.gapf(buildID, "build %s: %s entry %q names nothing in the tree", dir, field, entry)
		return
	}
	b.g.edge(b.g.node(KindFile, target), buildID, EdgeReads, field)
	f.reads = append(f.reads, buildRead{entry: target, field: field})
}

// targetNode stands for whether a build is a render target: what includes it decides that, and
// each object it renders is an output only while it is one.
func targetNode(dir string) string {
	return string(KindBuild) + ":" + dir + renderTargetSuffix
}

// renderTargetSuffix ends the node of a build's status as a render target.
const renderTargetSuffix = " (as a render target)"

// renderResult is everything one build produced: its objects with their origins, and what
// kustomize read while building it.
type renderResult struct {
	objects []manifestanalyzer.RenderedEvidence
	// digests are the objects' content digests, in the same order.
	digests []string
	reads   manifestanalyzer.BuildReads
	err     error
}

// renderSpec says what to build: a kustomization directory, or one with components appended as a
// controller appends them (renderWithComponents).
type renderSpec struct {
	dir        string
	components []string
	appended   bool
}

// key is the build's key: its directory, or "<dir> with components <a>,<b>".
func (s renderSpec) key() string {
	if !s.appended {
		return s.dir
	}
	return s.dir + " with components " + strings.Join(s.components, ",")
}

func (s renderSpec) withComponents() bool { return s.appended }

// renderFrag draws one build: what it produces, and what kustomize recorded reading. It is drawn
// for every render target and for any directory a deployer applies directly, which Flux and Argo
// CD build on its own even when another kustomization includes it. What it draws is a fact of the
// tree, in use whichever deployer asked.
func (b *builder) renderFrag(spec renderSpec, old *frag) *frag {
	return b.drawFrag(fragRender+spec.key(), old, func(f *frag) {
		f.spec = spec
		if spec.withComponents() {
			b.renderWithComponents(f, spec)
			return
		}
		b.render(f, spec.dir)
	})
}

// readBuild records what a build read as the frag's inputs. A build that fails stops reading at
// its error, and one the analyzer refuses reads nothing: what it read is not all it depends on,
// so it is drawn again on every update.
func (b *builder) readBuild(r *renderResult) {
	if !fault(faultNoRecordedReads) {
		for _, f := range r.reads.Files {
			b.g.read(tokContent+f, b.s.files.at(f).sum)
		}
	}
	if !fault(faultNoDirectoryProbes) {
		for _, d := range r.reads.Dirs {
			b.g.read(tokUnder+d, "")
		}
	}
	if r.err != nil {
		b.g.read(tokAlways, "")
	}
}

// digestsOf is the content digest of every rendered object, in order.
func digestsOf(objects []manifestanalyzer.RenderedEvidence) []string {
	out := make([]string, len(objects))
	for i, ro := range objects {
		out[i] = contentDigest(ro.Object)
	}
	return out
}

// render builds one directory and draws what it produces, one piece per object.
func (b *builder) render(f *frag, dir string) {
	buildID := b.g.node(KindBuild, dir)
	b.work.BuildsRendered++
	r := &renderResult{}
	r.objects, r.reads, r.err = b.renderer.RenderRecorded(dir)
	r.digests = digestsOf(r.objects)
	f.res = r
	b.readBuild(r)
	b.addRecordedReads(buildID, r.reads)
	if r.err != nil {
		b.g.gapf(buildID, "build %s fails: %v", dir, r.err)
		return
	}
	origins := b.origins(dir, r.objects)
	decls := map[string]*declared{}
	for i, ro := range r.objects {
		key := renderedKey(dir, ro.Object)
		id := string(KindRendered) + ":" + key
		f.ids = append(f.ids, id)
		if ro.OriginPath == "" && ro.GeneratedBy.ConfiguredIn == "" {
			// kustomize reports no origin (a patch removed the annotations, or a generator made
			// it): which resource became this object is unknown, so every resource reaches it.
			f.notes = append(f.notes, "no origin reported for "+key)
		}
		attribution := attributionOf(ro.Overrides)
		gen := b.generatorOf(dir, ro, decls)
		touched := b.touchedBy(ro, decls)
		sig := canonicalJSON([]any{dir, r.digests[i], ro.OriginPath, ro.GeneratedBy, touchSig(touched),
			attributionSig(attribution), origins[i].docs, origins[i].evidence, gen})
		digest := r.digests[i]
		b.drawPiece(id, sig, func(*piece) {
			b.drawRendered(buildID, dir, key, ro, origins[i], renderedEdges{
				attribution: attribution, touched: touched, digest: digest, gen: gen,
			})
		})
	}
}

// renderedEdges is what a render says of one object beyond its origin: the entries that supply its
// values, the transformers that touched it, its content digest, and the key of the generator node of
// the entry that made it, when the render proves one.
type renderedEdges struct {
	attribution []attributed
	touched     []touch
	digest, gen string
}

// drawRendered draws one object a build renders.
func (b *builder) drawRendered(buildID, dir, key string, ro manifestanalyzer.RenderedEvidence, o origin,
	e renderedEdges,
) {
	id := b.g.node(KindRendered, key)
	if e.digest != "" {
		b.g.fingerprint(id, e.digest)
	}
	b.g.edge(buildID, id, EdgeProduces, "")
	b.g.edge(b.g.node(KindBuild, strings.TrimPrefix(targetNode(dir), string(KindBuild)+":")), id,
		EdgeControlsDiscovery, "an output only while the build is a render target")
	switch {
	case ro.OriginPath != "":
		for _, doc := range o.docs {
			b.g.edge(doc, id, EdgeProduces, o.evidence)
		}
	case ro.GeneratedBy.ConfiguredIn != "":
		b.g.edge(b.g.node(KindBuild, slashDir(ro.GeneratedBy.ConfiguredIn)), id, EdgeProduces,
			generatorEvidence(ro.GeneratedBy.Kind))
		if e.gen != "" {
			b.g.edge(b.g.node(KindGenerator, e.gen), id, EdgeProduces, generatorEvidence(ro.GeneratedBy.Kind))
		}
	}
	for _, t := range e.touched {
		b.g.edge(b.nodeOf(t.node), id, EdgeMayInfluence, t.evidence)
	}
	for _, a := range e.attribution {
		b.g.edge(b.nodeOf(a.node), id, EdgeSupplies, a.evidence)
	}
}

// nodeOf adds a node by its ID, "<kind>:<key>".
func (b *builder) nodeOf(id string) string {
	kind, key, _ := strings.Cut(id, ":")
	return b.g.node(NodeKind(kind), key)
}

// touchSig is touched as a piece's signature.
func touchSig(touched []touch) []string {
	out := make([]string, len(touched))
	for i, t := range touched {
		out[i] = t.node + "\x00" + t.evidence
	}
	return out
}

// renderWithComponents builds dir as a controller builds it with components appended to its
// kustomization: Flux's spec.components, Argo CD's spec.source.kustomize.components. No
// kustomization in the tree lists them, so this build is a node of its own, keyed by the
// components. Every file it records reading is drawn onto it, and every document of such a file
// reaches it whole (wholeFile): Settle re-renders the build and keeps what did not change. A
// component directory appearing or going away reaches it as well, for a controller that skips a
// missing component: the deployer draws that (applyBuildWithComponents).
func (b *builder) renderWithComponents(f *frag, spec renderSpec) {
	key := spec.key()
	buildID := b.g.node(KindBuild, key)
	file, _ := b.buildOf(spec.dir)
	raw, _ := b.content(file)
	b.work.BuildsRendered++
	r := &renderResult{}
	replace := map[string][]byte{file: withComponents(raw, spec.components)}
	r.objects, r.reads, r.err = b.renderer.RenderWithRecorded(spec.dir, replace)
	r.digests = digestsOf(r.objects)
	f.res = r
	b.readBuild(r)
	if !fault(faultNoComponentBuild) {
		for _, file := range r.reads.Files {
			b.g.edge(b.g.node(KindFile, file), buildID, EdgeReads, "read while building with the components (recorded)")
		}
		for _, d := range r.reads.Dirs {
			b.g.edge(dirNode(d), buildID, EdgeControlsDiscovery, "probed while building (recorded)")
		}
	}
	if r.err != nil {
		b.g.gapf(buildID, "build %s fails: %v", key, r.err)
		return
	}
	for i, ro := range r.objects {
		id := string(KindRendered) + ":" + renderedKey(key, ro.Object)
		f.ids = append(f.ids, id)
		digest := r.digests[i]
		b.drawPiece(id, canonicalJSON([]any{key, digest}), func(*piece) {
			b.g.node(KindRendered, strings.TrimPrefix(id, string(KindRendered)+":"))
			if digest != "" {
				b.g.fingerprint(id, digest)
			}
			b.g.edge(buildID, id, EdgeProduces, "")
		})
	}
}

// withComponents is a kustomization with components appended, as kustomize-controller and Argo
// CD's kustomize edit add component write it.
func withComponents(kustomization []byte, components []string) []byte {
	k := map[string]any{}
	if err := yaml.Unmarshal(kustomization, &k); err != nil || k == nil {
		return kustomization
	}
	list, _ := k["components"].([]any)
	for _, c := range components {
		list = append(list, c)
	}
	k["components"] = list
	out, err := yaml.Marshal(k)
	if err != nil {
		return kustomization
	}
	return out
}

// addRecordedReads draws what kustomize recorded reading while it built dir: a file no field the
// graph lists names, and every directory it probed, where a file appearing changes the build.
func (b *builder) addRecordedReads(buildID string, reads manifestanalyzer.BuildReads) {
	if fault(faultNoRecordedReads) {
		return
	}
	for _, f := range reads.Files {
		if b.drawnAsInput(f) {
			continue
		}
		b.g.edge(b.g.node(KindFile, f), buildID, EdgeReads, "read while building (recorded)")
	}
	if fault(faultNoDirectoryProbes) {
		return
	}
	for _, d := range reads.Dirs {
		b.g.edge(dirNode(d), buildID, EdgeControlsDiscovery, "probed while building (recorded)")
	}
}

// drawnAsInput reports a file the graph already draws as an input of some build.
func (b *builder) drawnAsInput(file string) bool {
	if len(b.fileReadsOf(file)) > 0 {
		return true
	}
	_, isBuildFile := b.buildOf(slashDir(file))
	return isBuildFile && isKustomizationFile(file)
}

// attributed is one supplies edge the dye draws: the node that supplies a value, and which entry.
// An images: entry's value comes from its transformer, a replicas: entry's from its kustomization's
// build.
type attributed struct{ node, evidence string }

// attributionSig is attribution as a piece's signature.
func attributionSig(attribution []attributed) []string {
	out := make([]string, len(attribution))
	for i, a := range attribution {
		out[i] = a.node + "\x00" + a.evidence
	}
	return out
}

// attributionOf is the dye's answer: which images: or replicas: entry supplies a value.
func attributionOf(rd *manifestanalyzer.RenderedOverrides) []attributed {
	if rd == nil {
		return nil
	}
	var out []attributed
	for _, slot := range sortedKeys(rd.Images) {
		img := rd.Images[slot]
		// The analyzer keys a slot as "<list>\x00<container>"; a NUL in the evidence makes every
		// export of it a binary file.
		label := strings.ReplaceAll(slot, "\x00", "/")
		for _, field := range []struct {
			name  string
			entry *manifestanalyzer.ImageOverride
		}{{"digest", img.Digest}, {"name", img.Name}, {"tag", img.Tag}} {
			if field.entry != nil {
				out = append(out, attributed{
					node:     transformerNode(slashDir(field.entry.Source), imageTransformer, field.entry.Name),
					evidence: fmt.Sprintf("images[%d] %s of %s", field.entry.Index, field.name, label),
				})
			}
		}
	}
	if rd.Replicas != nil && rd.Replicas.Entry != nil {
		out = append(out, attributed{
			node:     string(KindBuild) + ":" + slashDir(rd.Replicas.Entry.Source),
			evidence: fmt.Sprintf("replicas[%d]", rd.Replicas.Entry.Index),
		})
	}
	return out
}
