// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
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
// its content included, reaches. A consumer whose reads the graph does not know, such as an Argo
// CD plugin, depends on the whole subtree it could read.
func subtreeNode(dir string) string {
	return string(KindFile) + ":" + dir + "/**"
}

// addDocuments adds a file node for every YAML file and a document node for every document
// that carries a kind. A kustomization file is a build directive, not a document: addBuilds
// gives it its own edge.
func (b *builder) addDocuments() {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		if !holdsDocuments(p, f.Content) {
			continue
		}
		fileID := b.g.node(KindFile, p)
		seen := map[string]struct{}{}
		for _, d := range b.parseFile(p, f.Content) {
			if _, dup := seen[d.id]; dup {
				b.g.gapf(fileID, "%s holds two documents with the identity %s", p, d.id)
			}
			seen[d.id] = struct{}{}
			b.fileDocs[p] = append(b.fileDocs[p], d.id)
			b.g.node(KindDocument, strings.TrimPrefix(d.id, string(KindDocument)+":"))
			b.g.edge(fileID, d.id, EdgeContains, "")
			b.docs = append(b.docs, d)
			b.addObject(d.id, d.obj, d.digest)
		}
	}
}

// holdsDocuments reports whether a file is read as documents: a manifest that is not a build file.
func holdsDocuments(p string, content []byte) bool {
	return isManifestPath(p) && (!isKustomizationFile(p) || isFluxKustomizationCR(content))
}

// parsedFile is the documents of one file, with a digest of the bytes they were parsed from.
type parsedFile struct {
	sum  [sha256.Size]byte
	docs []sourceDoc
}

// parseFile is parseDocuments, reused from the graph Apply started from when the file's bytes
// are the same.
func (b *builder) parseFile(p string, content []byte) []sourceDoc {
	sum := sha256.Sum256(content)
	parsed, ok := b.reuseParsed[p]
	if !ok || (parsed.sum != sum && !fault(faultParsedByPath)) {
		parsed = parsedFile{sum: sum, docs: parseDocuments(p, content)}
		b.base.work.FilesParsed++
	}
	b.g.parsed[p] = parsed
	return parsed.docs
}

// parseDocuments reads every document of a file that carries a kind, with its node ID.
func parseDocuments(p string, content []byte) []sourceDoc {
	var out []sourceDoc
	for i, body := range documentBodies(content) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || obj.GetKind() == "" {
			continue
		}
		out = append(out, sourceDoc{
			id: string(KindDocument) + ":" + docKey(p, obj, i), file: p, obj: obj, digest: contentDigest(obj),
		})
	}
	return out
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
//     change is a structure change, which the file's consumers must see; and when either
//     revision holds a document that does not parse (unparsedPart);
//   - for a file that appeared or went away, the file and every directory above it, so a
//     consumer of a directory's membership (a GitTarget, a Flux path without a kustomization,
//     an Argo CD directory source or generator) is reached;
//   - for every changed file, the subtree of every directory above it (subtreeNode).
func (g *Graph) ChangedNodes(changes []Change) []string {
	set := map[string]struct{}{}
	for _, c := range g.effective(changes) {
		before, existed := g.tree[c.Path]
		var after []byte
		if !c.Removed {
			after = c.Content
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
// one that does not parse, or has no kind. Whether such a document fails its consumer (an Argo CD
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

// addBuilds adds every kustomization directory and what it reads. It reads the kustomization
// again with the kustomize types, because the analyzer's own parse keeps only what the writer
// models, and a dependency graph must name every input, modelled or not.
func (b *builder) addBuilds() {
	for _, dir := range sortedKeys(b.builds) {
		file := b.builds[dir]
		buildID := b.g.node(KindBuild, dir)
		b.g.edge(b.g.node(KindFile, file), buildID, EdgeControlsDiscovery, "kustomization")
		var kt kustypes.Kustomization
		if err := kt.Unmarshal(b.tree[file]); err != nil {
			b.g.gapf(buildID, "%s: unparseable kustomization: %v", file, err)
			continue
		}
		kt.FixKustomization()
		b.crossObject[dir] = crossObjectFeatures(b.tree[file])
		for _, r := range kustomizationReads(&kt) {
			b.buildReads(dir, buildID, r.entry, r.field)
		}
		for _, h := range kt.HelmCharts {
			ext := b.g.node(KindExternal, "helm:"+h.Repo+"/"+h.Name+"@"+h.Version)
			b.g.edge(ext, buildID, EdgeReads, "helmCharts")
		}
		if features := b.renderer.Unmodelled(dir); len(features) > 0 {
			b.g.edge(buildID, buildID, EdgeMayInfluence, "unmodelled: "+strings.Join(features, ","))
		}
	}
}

// buildRead is one local entry a kustomization reads, with the field that names it.
type buildRead struct{ entry, field string }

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
	gens := append(append([]kustypes.ConfigMapArgs(nil), kt.ConfigMapGenerator...),
		secretAsConfigMapArgs(kt.SecretGenerator)...)
	for _, gen := range gens {
		for _, src := range append(append([]string(nil), gen.FileSources...), gen.EnvSources...) {
			if _, file, ok := manifestanalyzer.SplitGeneratorFileSource(src); ok {
				add("generator "+gen.Name, file)
			}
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

func secretAsConfigMapArgs(in []kustypes.SecretArgs) []kustypes.ConfigMapArgs {
	out := make([]kustypes.ConfigMapArgs, 0, len(in))
	for _, s := range in {
		out = append(out, kustypes.ConfigMapArgs{GeneratorArgs: s.GeneratorArgs})
	}
	return out
}

// buildReads records that the build in dir reads one entry: a file, another build, or
// something outside the tree.
func (b *builder) buildReads(dir, buildID, entry, field string) {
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
	if _, isKust := b.builds[target]; isKust {
		b.g.edge(b.g.node(KindBuild, target), buildID, EdgeReads, field)
		b.readers[target] = append(b.readers[target], buildRead{entry: dir, field: field})
		if field == "components" {
			b.componentsOf[dir] = append(b.componentsOf[dir], target)
		}
		// The included build is not a root while this kustomization exists. When it goes away,
		// or when a new one includes a root, the build's own outputs appear or disappear: its
		// root status hangs off the presence of the including file, which its directory names.
		b.g.edge(dirNode(dir), b.g.node(KindBuild, target), EdgeControlsDiscovery,
			"included by "+b.builds[dir]+" ("+field+"): a root without it")
		// The including kustomization's content decides it as well: dropping the entry makes the
		// included build a render target, whose objects are outputs of their own even when they
		// render the same.
		if !fault(faultNoRenderTargetStatus) {
			b.g.edge(b.g.node(KindFile, b.builds[dir]), targetNode(target), EdgeControlsDiscovery,
				"included by "+b.builds[dir]+" ("+field+"): a render target without it")
			b.g.edge(dirNode(dir), targetNode(target), EdgeControlsDiscovery,
				"included by "+b.builds[dir]+" ("+field+"): a render target without it")
		}
		return
	}
	if _, ok := b.tree[target]; !ok {
		b.g.gapf(buildID, "build %s: %s entry %q names nothing in the tree", dir, field, entry)
		return
	}
	b.g.edge(b.g.node(KindFile, target), buildID, EdgeReads, field)
	b.fileReads[target] = append(b.fileReads[target], buildRead{entry: dir, field: field})
}

// targetNode stands for whether a build is a render target: what includes it decides that, and
// each object it renders is an output only while it is one.
func targetNode(dir string) string {
	return string(KindBuild) + ":" + dir + " (as a render target)"
}

// renderResult is everything one build produced: its objects with their origins, and what
// kustomize read while building it.
type renderResult struct {
	objects []manifestanalyzer.RenderedEvidence
	// digests are the objects' content digests, in the same order.
	digests []string
	origins []origin
	reads   manifestanalyzer.BuildReads
	err     error
}

// renderOnce builds dir, or reuses the render of an earlier graph that Apply vouches for.
func (b *builder) renderOnce(dir string) *renderResult {
	if r, ok := b.reuse[dir]; ok {
		return r
	}
	b.base.work.BuildsRendered++
	r := &renderResult{}
	r.objects, r.reads, r.err = b.renderer.RenderRecorded(dir)
	r.digests = digestsOf(r.objects)
	if r.err == nil {
		r.origins = b.origins(dir, r.objects)
	}
	return r
}

// digestsOf is the content digest of every rendered object, in order.
func digestsOf(objects []manifestanalyzer.RenderedEvidence) []string {
	out := make([]string, len(objects))
	for i, ro := range objects {
		out[i] = contentDigest(ro.Object)
	}
	return out
}

// render builds one directory once and adds what it produces. It is called for every render
// root and again for any directory a deployer applies directly, which Flux and Argo CD build
// on its own even when another kustomization includes it. What it draws is a fact of the tree,
// so it is drawn into the base graph, whichever deployer asked.
func (b *builder) render(dir string) []string {
	if ids, done := b.rendered[dir]; done {
		return ids
	}
	saved := b.g
	b.g = b.base
	defer func() { b.g = saved }()
	b.rendered[dir] = nil
	buildID := b.g.node(KindBuild, dir)
	r := b.renderOnce(dir)
	b.base.renders[dir] = r
	b.addRecordedReads(dir, buildID, r.reads)
	if r.err != nil {
		b.g.gapf(buildID, "build %s fails: %v", dir, r.err)
		return nil
	}
	objects, origins := r.objects, r.origins
	ids := make([]string, 0, len(objects))
	for i, ro := range objects {
		o := ro.Object
		id := b.g.node(KindRendered, renderedKey(dir, o))
		ids = append(ids, id)
		b.addObject(id, o, r.digests[i])
		b.g.edge(buildID, id, EdgeProduces, "")
		b.g.edge(b.g.node(KindBuild, strings.TrimPrefix(targetNode(dir), string(KindBuild)+":")), id,
			EdgeControlsDiscovery, "an output only while the build is a render target")
		switch {
		case ro.OriginPath != "":
			for _, origin := range origins[i].docs {
				b.g.edge(origin, id, EdgeProduces, origins[i].evidence)
			}
		case ro.GeneratedBy.ConfiguredIn != "":
			b.g.edge(b.g.node(KindBuild, slashDir(ro.GeneratedBy.ConfiguredIn)), id, EdgeProduces,
				generatorEvidence(ro.GeneratedBy.Kind))
		default:
			// kustomize reports no origin (a patch removed the annotations, or a generator made
			// it): which resource became this object is unknown, so every resource reaches it.
			b.crossObject[dir] = append(b.crossObject[dir], "no origin reported for "+renderedKey(dir, o))
		}
		for _, t := range ro.TransformedBy {
			b.g.edge(b.g.node(KindBuild, slashDir(t.ConfiguredIn)), id, EdgeMayInfluence, t.Kind)
		}
		b.addAttribution(id, ro.Overrides)
	}
	b.rendered[dir] = ids
	return ids
}

// renderWithComponents builds dir as a controller builds it with components appended to its
// kustomization: Flux's spec.components, Argo CD's spec.source.kustomize.components. No
// kustomization in the tree lists them, so this build is a node of its own, keyed by the
// components. Every file it records reading is drawn onto it, and every document of such a file
// reaches it whole (routeWholeFileReads): Settle re-renders the build and keeps what did not
// change. A component directory appearing or going away reaches it as well, for a controller that
// skips a missing component.
func (b *builder) renderWithComponents(dir string, components []string, ignoreMissing bool) (string, []string) {
	var kept []string
	for _, c := range components {
		if !ignoreMissing || b.dirExists(cleanPath(path.Join(dir, c))) {
			kept = append(kept, c)
		}
	}
	key := dir + " with components " + strings.Join(kept, ",")
	saved := b.g
	b.g = b.base
	defer func() { b.g = saved }()
	buildID := b.g.node(KindBuild, key)
	if ids, done := b.rendered[key]; done {
		return buildID, ids
	}
	b.rendered[key] = nil
	r := b.reuse[key]
	if r == nil {
		b.base.work.BuildsRendered++
		r = &renderResult{}
		replace := map[string][]byte{b.builds[dir]: withComponents(b.tree[b.builds[dir]], kept)}
		r.objects, r.reads, r.err = b.renderer.RenderWithRecorded(dir, replace)
		r.digests = digestsOf(r.objects)
	}
	b.base.renders[key] = r
	for _, c := range components {
		b.g.edge(dirNode(cleanPath(path.Join(dir, c))), buildID, EdgeControlsDiscovery, "a component it appends")
	}
	if !fault(faultNoComponentBuild) {
		for _, f := range r.reads.Files {
			b.g.edge(b.g.node(KindFile, f), buildID, EdgeReads, "read while building with the components (recorded)")
		}
		for _, d := range r.reads.Dirs {
			b.g.edge(dirNode(d), buildID, EdgeControlsDiscovery, "probed while building (recorded)")
		}
	}
	if r.err != nil {
		b.g.gapf(buildID, "build %s fails: %v", key, r.err)
		return buildID, nil
	}
	ids := make([]string, 0, len(r.objects))
	for i, ro := range r.objects {
		id := b.g.node(KindRendered, renderedKey(key, ro.Object))
		ids = append(ids, id)
		b.addObject(id, ro.Object, r.digests[i])
		b.g.edge(buildID, id, EdgeProduces, "")
	}
	b.rendered[key] = ids
	return buildID, ids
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
func (b *builder) addRecordedReads(dir, buildID string, reads manifestanalyzer.BuildReads) {
	if fault(faultNoRecordedReads) {
		return
	}
	for _, f := range reads.Files {
		b.recordedBy[f] = append(b.recordedBy[f], dir)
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
	if len(b.fileReads[file]) > 0 {
		return true
	}
	_, isBuildFile := b.builds[slashDir(file)]
	return isBuildFile && isKustomizationFile(file)
}

// addAttribution draws the dye's answer: which images: or replicas: entry supplies a value.
func (b *builder) addAttribution(id string, rd *manifestanalyzer.RenderedOverrides) {
	if rd == nil {
		return
	}
	slots := sortedKeys(rd.Images)
	for _, slot := range slots {
		img := rd.Images[slot]
		// The analyzer keys a slot as "<list>\x00<container>"; a NUL in the evidence makes every
		// export of it a binary file.
		label := strings.ReplaceAll(slot, "\x00", "/")
		for field, entry := range map[string]*manifestanalyzer.ImageOverride{"name": img.Name, "tag": img.Tag, "digest": img.Digest} {
			if entry != nil {
				b.g.edge(b.g.node(KindBuild, slashDir(entry.Source)), id, EdgeSupplies,
					fmt.Sprintf("images[%d] %s of %s", entry.Index, field, label))
			}
		}
	}
	if rd.Replicas != nil && rd.Replicas.Entry != nil {
		b.g.edge(b.g.node(KindBuild, slashDir(rd.Replicas.Entry.Source)), id, EdgeSupplies,
			fmt.Sprintf("replicas[%d]", rd.Replicas.Entry.Index))
	}
}
