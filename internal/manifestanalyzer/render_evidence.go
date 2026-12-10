// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"fmt"
	"path"
	"reflect"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/kyaml/filesys"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// TreeRenderer renders the kustomize builds of one tree and reports the evidence kustomize
// leaves on each object: the file it came from, the generator that made it, the transformers
// that touched it, and which images: and replicas: entries supply its values.
//
// It is the analyzer's renderer seen from outside the package, for a consumer such as the
// dependency graph (internal/depgraph) that must never model kustomize itself. It holds no
// state beyond the tree it was given.
type TreeRenderer struct {
	opts TreeRenderOptions
	// content is the tree, by slash path; kustFiles its kustomization files, sorted.
	content map[string][]byte
	// onDemand maps each file the tree only names to its blob: it is read when a build opens it
	// (render_on_demand.go). content holds nothing for one.
	onDemand  map[string]string
	kustFiles []string
	sorted    []manifestedit.FileContent
	kusts     map[string]*kustomizationDoc
	// parsed is every kustomization of files, NotABuild ones included, as the renderer's own
	// refusals read them: parsed once, not once per root.
	parsed map[string]*kustomizationDoc
	// patchReaders maps a file to the directories whose kustomization reads it as a patch.
	patchReaders map[string]map[string]struct{}
	dye          *dyePlan
	// noNames is the dye with no newName dyed, for a build whose images: entries form a rename
	// chain (dyeingNamesIsSafe); dyedNoNames is the tree prepared with it. Both are made the first
	// time such a build is attributed, and dropped by every Update.
	noNames     *dyePlan
	dyedNoNames *preparedTree
	// dyeFiles is each kustomization's own dye; dyeChanged the files whose dyed content the last
	// Update changed.
	dyeFiles   map[string]*dyedFile
	dyeChanged map[string]struct{}
	// targets caches RenderTargets, and targetsUnder RenderTargetsUnder by directory, until a
	// kustomization changes.
	targets      []string
	targetsUnder map[string][]string
	// plain and dyed hold the tree, and the tree with the dye, ready to build: a render swaps
	// the root's kustomization in and out instead of copying the tree for every root.
	plain, dyed *preparedTree
}

// preparedTree is one variant of the tree, written once into an in-memory filesystem. Reusing it
// is safe because build runs kustomize with plugins and Helm disabled, so nothing is written to the
// filesystem but the root files render swaps and restores. A TreeRenderer is not for concurrent use.
type preparedTree struct {
	input []manifestedit.FileContent
	kusts map[string]*kustomizationDoc
	fSys  filesys.FileSystem
	// named is fSys as the filesystem that reads a file the tree only names when it is opened.
	named *onDemandFS
	// err is why the tree could not be written; every render reports it, as renderParsed
	// would for each root.
	err error
	// roots maps a directory to its kustomization files and their content.
	roots map[string][]manifestedit.FileContent
}

// NewTreeRenderer prepares the builds of a tree. Nothing renders until Render is called.
func NewTreeRenderer(files []manifestedit.FileContent, opts TreeRenderOptions) *TreeRenderer {
	r := &TreeRenderer{
		opts: opts, content: map[string][]byte{}, onDemand: map[string]string{}, kusts: map[string]*kustomizationDoc{},
		parsed: map[string]*kustomizationDoc{}, patchReaders: map[string]map[string]struct{}{},
		dye: &dyePlan{
			replace: map[string][]byte{}, byNonce: map[string]dyeMark{}, byReplicaCount: map[int64]dyeMark{},
		},
		dyeFiles: map[string]*dyedFile{},
	}
	changes := make([]FileChange, len(files))
	for i, f := range files {
		changes[i] = FileChange{Path: f.Path, Content: f.Content}
	}
	r.Update(changes)
	return r
}

// prepareTree writes the renderer's tree with replace layered over it, whose kustomizations are kusts.
func (r *TreeRenderer) prepareTree(replace map[string][]byte, kusts map[string]*kustomizationDoc) *preparedTree {
	input := replacedFiles(r.files(), replace)
	t := &preparedTree{input: input, kusts: kusts, roots: map[string][]manifestedit.FileContent{}}
	held, err := treeFilesystem(input, "")
	t.err = err
	if err == nil {
		t.named = r.filesystem(held, replace)
		t.fSys = t.named
	}
	for _, f := range input {
		if rel := filepathToSlash(f.Path); isKustomizationFile(rel) {
			dir := slashDir(rel)
			t.roots[dir] = append(t.roots[dir], manifestedit.FileContent{Path: rel, Content: f.Content})
		}
	}
	return t
}

// render builds dir as renderParsed does, with the root's kustomization files asking for
// provenance for the length of the build only.
func (t *preparedTree) render(dir string) ([]renderedObject, error) {
	if t.err != nil {
		return nil, t.err
	}
	if err := refuseBeforeBuild(t.kusts, dir); err != nil {
		return nil, err
	}
	if err := t.named.refuseUnreadRoot(dir); err != nil {
		return nil, err
	}
	for _, f := range t.roots[dir] {
		content, err := rootWithBuildMetadata(f.Path, f.Content)
		if err != nil {
			return nil, err
		}
		if err := t.fSys.WriteFile(path.Join(renderMountPoint, f.Path), content); err != nil {
			return nil, fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	defer func() {
		for _, f := range t.roots[dir] {
			_ = t.fSys.WriteFile(path.Join(renderMountPoint, f.Path), f.Content)
		}
	}()
	resMap, err := t.named.build(t.fSys, dir)
	if err != nil {
		return nil, err
	}
	objects, err := collectRendered(resMap, dir)
	if err == nil {
		markConfiguredFieldSpecs(objects, t.kusts, dir)
	}
	return objects, err
}

// TreeRenderOptions tune what counts as a build.
type TreeRenderOptions struct {
	// NotABuild reports a file named kustomization.yaml that is not a build directive, such as a
	// Flux Kustomization custom resource saved under that name. Nil treats every such file as
	// a build.
	NotABuild func(path string, content []byte) bool
	// Read returns the content of a file the tree only names by its blob (FileChange.Blob). It is
	// called when a build opens the file, and its result is not kept.
	Read func(path, blob string) ([]byte, error)
}

// RenderedEvidence is one rendered object with the provenance kustomize reports for it.
type RenderedEvidence struct {
	// Object is the rendered result: what a GitOps controller applies.
	Object *unstructured.Unstructured
	// OriginPath is the source file kustomize names as the object's origin, relative to the
	// tree root. Empty for a generated object.
	OriginPath string
	// GeneratedIn is the kustomization file whose configMapGenerator produced the
	// object. Empty for an object with an OriginPath.
	GeneratedIn string
	// GeneratedBy is the kustomization file and the builtin generator ("ConfigMapGenerator",
	// "SecretGenerator", "HelmChartInflationGenerator") that made the object. Zero for an object
	// read from a file. An object with neither an OriginPath nor a GeneratedBy has lost its
	// provenance, for example to a patch that removed its annotations.
	GeneratedBy Transformation
	// TransformedBy lists, innermost base first, which kustomization file configured which
	// builtin transformer that touched the object.
	TransformedBy []Transformation
	// Overrides is the object's render, and which images: and replicas: entries supply its
	// values. A build with no entries still carries the render, naming no entry. Nil for an
	// object with no source document (GeneratedBy), and for every object of a build the dyed
	// render could not attribute: the dyed build failed, or its objects did not align.
	Overrides *RenderedOverrides
	// NamesConfigured says a kustomization of the build declares configurations:, which can give
	// any builtin a metadata/name path: an images: entry, or the name reference transformer, which
	// kustomize records in no transformation, may then have renamed the object, whatever
	// TransformedBy lists.
	NamesConfigured bool
}

// Transformation is one entry of kustomize's transformations annotation.
type Transformation struct {
	// ConfiguredIn is the kustomization file that configured the transformer.
	ConfiguredIn string
	// Kind is the builtin transformer, such as "ImageTagTransformer".
	Kind string
}

// files is the tree in path order, a file it only names with no content.
func (r *TreeRenderer) files() []manifestedit.FileContent {
	if r.sorted == nil {
		r.sorted = make([]manifestedit.FileContent, 0, len(r.content)+len(r.onDemand))
		for p := range r.onDemand {
			if _, unreadKustomization := r.content[p]; !unreadKustomization {
				r.sorted = append(r.sorted, manifestedit.FileContent{Path: p})
			}
		}
		for p, c := range r.content {
			r.sorted = append(r.sorted, manifestedit.FileContent{Path: p, Content: c})
		}
		sort.Slice(r.sorted, func(i, j int) bool { return r.sorted[i].Path < r.sorted[j].Path })
	}
	return r.sorted
}

// parsedWith is the tree's kustomizations with replace layered over the files: those replace
// rewrites are parsed again, against the replaced tree; the rest are the ones parsed already.
func (r *TreeRenderer) parsedWith(replace map[string][]byte) map[string]*kustomizationDoc {
	var rewritten []string
	for p := range replace {
		if isKustomizationFile(p) {
			rewritten = append(rewritten, p)
		}
	}
	if len(rewritten) == 0 {
		return r.parsed
	}
	out := make(map[string]*kustomizationDoc, len(r.parsed))
	for dir, k := range r.parsed {
		out[dir] = k
	}
	tree := func(p string) ([]byte, bool) {
		content, held := r.file(p)
		if replaced, ok := replace[p]; held && ok {
			return replaced, true
		}
		return content, held
	}
	for _, p := range rewritten {
		if content, ok := tree(p); ok {
			doc, _ := parseKustomization(content, p, tree)
			out[slashDir(p)] = doc
		}
	}
	return out
}

// render builds dir over files with replace layered over them. The tree as it is and the dyed
// tree are prepared once and reused; any other counterfactual is written afresh.
func (r *TreeRenderer) render(dir string, replace map[string][]byte) ([]renderedObject, error) {
	switch {
	case len(replace) == 0:
		return r.plainTree().render(dir)
	case sameReplacement(replace, r.dye.replace):
		if r.dyed == nil {
			// The dye changes only image and replica values, which no refusal reads: the dyed tree
			// is refused exactly where the plain one is.
			r.dyed = r.prepareTree(replace, r.parsed)
		}
		return r.dyed.render(dir)
	case r.noNames != nil && sameReplacement(replace, r.noNames.replace):
		if r.dyedNoNames == nil {
			r.dyedNoNames = r.prepareTree(replace, r.parsed)
		}
		return r.dyedNoNames.render(dir)
	}
	return r.renderParsed(replace, r.parsedWith(replace), dir)
}

// plainTree is the tree prepared to build, prepared on first use.
func (r *TreeRenderer) plainTree() *preparedTree {
	if r.plain == nil {
		r.plain = r.prepareTree(nil, r.parsed)
	}
	return r.plain
}

// Build is the kustomization file of a directory, when it holds one that is a build.
func (r *TreeRenderer) Build(dir string) (string, bool) {
	k, ok := r.kusts[dir]
	if !ok {
		return "", false
	}
	return k.path, true
}

// sameReplacement reports whether two replacement maps are the same map.
func sameReplacement(a, b map[string][]byte) bool {
	return len(a) > 0 && reflect.ValueOf(a).UnsafePointer() == reflect.ValueOf(b).UnsafePointer()
}

// Builds maps every kustomization directory of the tree to its kustomization file.
func (r *TreeRenderer) Builds() map[string]string {
	out := make(map[string]string, len(r.kusts))
	for dir, k := range r.kusts {
		out[dir] = k.path
	}
	return out
}

// Unmodelled lists the features of the build in dir that the analyzer's writer does not model,
// such as "namePrefix" or "remote-base". Empty for an unknown directory.
func (r *TreeRenderer) Unmodelled(dir string) []string {
	if k, ok := r.kusts[dir]; ok {
		return append([]string(nil), k.features...)
	}
	return nil
}

// RenderTargets lists the directories a build is invoked on: every render root, and every
// kustomization no root reaches. Sorted. A Component is never one: kustomize applies it only
// inside the build that includes it.
func (r *TreeRenderer) RenderTargets() []string {
	if r.targets == nil {
		r.targets = []string{}
		for _, dir := range renderTargets(r.kusts) {
			if !r.kusts[dir].component {
				r.targets = append(r.targets, dir)
			}
		}
	}
	return append([]string(nil), r.targets...)
}

// RenderTargetsUnder lists the directories a build is invoked on within dir alone, as a writer that
// scans dir finds them: the render targets of the kustomizations under dir, whether or not a
// kustomization outside dir includes one. Sorted. A Component is never one.
func (r *TreeRenderer) RenderTargetsUnder(dir string) []string {
	if cached, ok := r.targetsUnder[dir]; ok {
		return append([]string(nil), cached...)
	}
	under := map[string]*kustomizationDoc{}
	for d, k := range r.kusts {
		if pathWithin(d, dir) {
			under[d] = k
		}
	}
	targets := []string{}
	for _, d := range renderTargets(under) {
		if !under[d].component {
			targets = append(targets, d)
		}
	}
	sort.Strings(targets)
	if r.targetsUnder == nil {
		r.targetsUnder = map[string][]string{}
	}
	r.targetsUnder[dir] = targets
	return append([]string(nil), targets...)
}

// Render builds dir and attributes the images: and replicas: values of what it produces.
func (r *TreeRenderer) Render(dir string) ([]RenderedEvidence, error) {
	objects, reads, err := r.plainTree().recorded(dir)
	if err != nil {
		return nil, err
	}
	return r.attributed(dir, objects, reads), nil
}

// attributed is the evidence of a plain build of dir, with the images: and replicas: values the
// dyed build attributes. Each object with a source document carries its render, unless the dyed
// build fails or does not align, when none does; a build that reads no dyed kustomization is not
// built again, and its objects carry their render and name no entry.
//
// Whether an entry's newName is attributed is decided per build, from the images: entries of the
// kustomizations it read: dyeing names is unsafe only where one of them renames to a name another
// of them matches (dyeingNamesIsSafe), and an entry the build never reads cannot match in it.
func (r *TreeRenderer) attributed(dir string, objects []renderedObject, reads BuildReads) []RenderedEvidence {
	attribution := attributeRoot(objects, objects, nil, r.dye)
	if readsAny(reads, r.dye.replace) {
		plan := r.dye
		if !dyeingNamesIsSafe(r.imagesRead(reads)) {
			plan = r.namesUndyed()
		}
		dyed, dyeErr := r.render(dir, plan.replace)
		attribution = attributeRoot(objects, dyed, dyeErr, plan)
	}
	out := evidenceOf(objects)
	for i, o := range objects {
		out[i].Overrides = attribution[renderedKey(o)]
	}
	return out
}

// imagesRead is the images: entries of the kustomizations a build read.
func (r *TreeRenderer) imagesRead(reads BuildReads) []ImageOverride {
	var out []ImageOverride
	for _, p := range reads.Files {
		if f := r.dyeFiles[p]; f != nil {
			out = append(out, f.images...)
		}
	}
	return out
}

// namesUndyed is the dye plan with no newName dyed, made on first use.
func (r *TreeRenderer) namesUndyed() *dyePlan {
	if r.noNames == nil {
		r.noNames = planDyeNames(r.files(), false)
	}
	return r.noNames
}

// RenderWith builds dir over a counterfactual tree: replace substitutes content for the paths
// it names. It attributes no overrides. A caller dyes the inputs it wants to trace and reads
// the dye off the result.
func (r *TreeRenderer) RenderWith(dir string, replace map[string][]byte) ([]RenderedEvidence, error) {
	objects, err := r.render(dir, replace)
	if err != nil {
		return nil, err
	}
	return evidenceOf(objects), nil
}

// objectsOf is evidenceOf turned back: the rendered objects the evidence describes, for the
// comparisons this package keys by the document an object came from.
func objectsOf(evidence []RenderedEvidence) []renderedObject {
	out := make([]renderedObject, len(evidence))
	for i, e := range evidence {
		out[i] = renderedObject{
			Object:          e.Object,
			OriginPath:      e.OriginPath,
			GeneratedIn:     e.GeneratedIn,
			GeneratedBy:     transformation(e.GeneratedBy),
			NamesConfigured: e.NamesConfigured,
		}
		for _, t := range e.TransformedBy {
			out[i].TransformedBy = append(out[i].TransformedBy, transformation(t))
		}
	}
	return out
}

func evidenceOf(objects []renderedObject) []RenderedEvidence {
	out := make([]RenderedEvidence, len(objects))
	for i, o := range objects {
		out[i] = RenderedEvidence{
			Object:          o.Object,
			OriginPath:      o.OriginPath,
			GeneratedIn:     o.GeneratedIn,
			GeneratedBy:     Transformation(o.GeneratedBy),
			NamesConfigured: o.NamesConfigured,
		}
		for _, t := range o.TransformedBy {
			out[i].TransformedBy = append(out[i].TransformedBy, Transformation(t))
		}
	}
	return out
}

// KustomizeEntryPath resolves a kustomization entry (a resources item, a patch path) against the
// kustomization's directory into a clean slash path. Empty when the entry escapes the tree.
func KustomizeEntryPath(dir, entry string) string {
	return cleanJoin(dir, entry)
}

// IsRemoteKustomizeEntry reports whether a resources entry names a remote base, which the
// analyzer never fetches.
func IsRemoteKustomizeEntry(entry string) bool {
	return isRemoteResource(entry)
}

// SplitGeneratorFileSource splits a configMapGenerator files entry ("key=path" or "path") into its
// key and file. ok is false for an entry kustomize would reject.
func SplitGeneratorFileSource(source string) (string, string, bool) {
	return parseFileSource(source)
}
