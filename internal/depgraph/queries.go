// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// The queries the writer asks. Each answer says whether it is complete: "none" and "unknown" are
// different answers, and a caller treats an incomplete answer as the conservative one for that
// decision (AtMostOne, OrElse), never as a smaller set.

// Answer is what one query found, and whether that is all there is.
type Answer struct {
	// Items are what the query found, sorted and distinct.
	Items []string
	// Unknown says why Items may miss something, one gap per reason: empty when the answer is
	// complete.
	Unknown []Gap
}

// Complete reports an answer that names everything there is to name.
func (a Answer) Complete() bool { return len(a.Unknown) == 0 }

// AtMostOne reports an answer that proves there is no more than one item. An incomplete answer
// proves nothing, however few items it holds: a fan-in of one is shown, never assumed.
func (a Answer) AtMostOne() bool { return a.Complete() && len(a.Items) <= 1 }

// OrElse is the answer's items when it is complete, and all otherwise: what a caller narrows a
// set of work to, falling back to all of it when the graph cannot say.
func (a Answer) OrElse(all []string) []string {
	if a.Complete() {
		return a.Items
	}
	return all
}

// ReadScope is the files the builds of a GitTarget read: every file kustomize opened while
// building a render root under the target's folder, inside the folder or outside it (a base, a
// component, a patch, a generator input). The writer scans these besides the folder itself.
//
// It is incomplete when one of those builds failed, since kustomize stops reading at the first
// error and its recorded reads are only what it read until then, or when a build it reads has a
// gap of its own (a kustomization that does not parse, a remote base, an entry naming nothing). A
// gap anywhere else in the tree does not make it incomplete.
func (g *Graph) ReadScope(target string) Answer {
	t, ok := g.target(target)
	if !ok {
		return Answer{Unknown: []Gap{{
			Node: string(KindTarget) + ":" + target, Reason: "the graph was built without a GitTarget named " + target,
		}}}
	}
	files := map[string]struct{}{}
	var unknown []Gap
	for _, dir := range g.buildsOfTarget(t.Path) {
		r := g.renderOf(dir)
		for _, f := range r.reads.Files {
			files[f] = struct{}{}
		}
		unknown = append(unknown, g.buildGaps(dir)...)
	}
	if fault(faultEveryGapUnknown) {
		unknown = g.Gaps()
	}
	return Answer{Items: sortedKeys(files), Unknown: distinctGaps(unknown)}
}

// RenderRootsReading is the render roots whose build reads a file, across the whole tree and every
// GitTarget: the file's fan-in. A write into a file more than one root reads changes every one of
// them.
//
// It is incomplete when a render root failed without having read the file but may read it: that
// build stopped reading at its first error, and might have read the file after it. A failed build
// reads no more than its kustomization, and the kustomizations it names, declare; so it may read
// the file when it is one of those kustomizations or one of them names it, or when one of them
// cannot be read or parsed, and says nothing about what it names. A root failing elsewhere in the tree, such as one with a remote base,
// leaves the fan-in of every file it does not name proven.
func (g *Graph) RenderRootsReading(file string) Answer {
	var roots []string
	var unknown []Gap
	for _, root := range g.roots() {
		r := g.renderOf(root)
		if slices.Contains(r.reads.Files, file) {
			roots = append(roots, root)
			continue
		}
		if r.err != nil && !fault(faultFailedReadsComplete) && g.mayRead(root, file) {
			unknown = append(unknown, Gap{
				Node:   string(KindBuild) + ":" + root,
				Reason: fmt.Sprintf("build %s fails before it is known whether it reads %s: %v", root, file, r.err),
			})
		}
	}
	return Answer{Items: roots, Unknown: unknown}
}

// mayRead reports whether the build of root may read file, from what its kustomization and every
// kustomization it names declare: the file is one of those kustomizations; one of them names the
// file, or a directory it is under that the tree does not hold yet; one of them cannot be read or parsed; or one of them names an input whose
// own reads the graph does not list (a generator, transformer or validator configuration, a Helm
// chart), which may read any file.
func (g *Graph) mayRead(root, file string) bool {
	if fault(faultFailedReadsAnywhere) {
		return true
	}
	return g.declaresRead(root, file, map[string]bool{})
}

// declaresRead is mayRead for the build of dir and every build it names, each visited once.
func (g *Graph) declaresRead(dir, file string, seen map[string]bool) bool {
	if seen[dir] {
		return false
	}
	seen[dir] = true
	if g.ownDeclarationMayRead(dir, file) {
		return true
	}
	f := g.st.frags.at(fragDecl + dir)
	if f == nil || (f.opensOther && !fault(faultOtherInputsReadNothing)) {
		return true
	}
	for _, r := range f.named {
		if g.namesFile(r, file) || (r.isBuild && g.declaresRead(r.entry, file, seen)) {
			return true
		}
	}
	return false
}

// ownDeclarationMayRead reports a build that may read file by its kustomization alone: the file is
// that kustomization, or the kustomization cannot be read or parsed, and says nothing about what it
// names.
func (g *Graph) ownDeclarationMayRead(dir, file string) bool {
	if own, ok := g.st.builds.get(dir); ok && own == file && !fault(faultOwnKustomizationUnread) {
		return true
	}
	return !fault(faultUnparseableDeclaresNothing) && g.declarationUnknown(dir)
}

// namesFile reports an entry that names file: the file itself, or a folder the tree does not hold
// yet that the file will be in.
func (g *Graph) namesFile(r buildRead, file string) bool {
	missing := !r.isBuild && !g.st.files.has(r.entry)
	if missing && fault(faultMissingNamesNothing) {
		return false
	}
	return r.entry == file || (missing && pathWithin(file, r.entry))
}

// declarationUnknown reports a build whose kustomization cannot be read or parsed: what it names is
// not known.
func (g *Graph) declarationUnknown(dir string) bool {
	unknown := func(gap Gap) bool {
		return strings.Contains(gap.Reason, unparseableKustomization) || strings.Contains(gap.Reason, unreadableContent)
	}
	if slices.ContainsFunc(g.st.gaps.at(string(KindBuild)+":"+dir), unknown) {
		return true
	}
	file, ok := g.st.builds.get(dir)
	return ok && slices.ContainsFunc(g.st.gaps.at(string(KindFile)+":"+file), unknown)
}

// RootsReached is the render roots a change reaches in any of the given graphs: the roots whose
// build, whose status as a render target, or whose rendered objects the change can affect. These
// are the builds to render again to verify the change. Pass the graph of the tree before the
// change and, when known, the one after it, as for Reach.
//
// It is incomplete when the change reaches a gap: the graph cannot prove the change leaves the
// other roots alone.
func RootsReached(changed []string, graphs ...*Graph) Answer {
	reached, gaps := Reach(changed, graphs...)
	isRoot := map[string]struct{}{}
	for _, g := range graphs {
		for _, root := range g.roots() {
			isRoot[root] = struct{}{}
		}
	}
	roots := map[string]struct{}{}
	for _, n := range reached {
		if dir, ok := rootOf(n); ok && contains(isRoot, dir) {
			roots[dir] = struct{}{}
		}
	}
	if fault(faultRootsIgnoreGaps) {
		gaps = nil
	}
	return Answer{Items: sortedKeys(roots), Unknown: distinctGaps(gaps)}
}

// RootsSettled is the builds whose output a change can alter, as Settle walks it over the graphs
// of the tree before and after the change: the build of every rendered object the walk reaches,
// and every build whose status as a render target it reaches. A rendered object both renders
// produce the same is settled, and names no build: an overlay that shadows an edited field
// renders what it rendered before. These are the roots to compare to verify the change. Items are
// build directories as the graph keys them; a build the graph holds no render of (HoldsRender) is
// never among them, since what it renders is not in the graph.
//
// It is incomplete when the walk reaches a gap: the graph cannot prove which builds the change
// leaves alone.
func RootsSettled(changed []string, before, after *Graph) Answer {
	reached, _, gaps := Settle(changed, before, after)
	roots := map[string]struct{}{}
	for _, n := range reached {
		if !strings.HasPrefix(n, string(KindRendered)+":") && !strings.HasSuffix(n, renderTargetSuffix) {
			continue
		}
		if dir, ok := rootOf(n); ok {
			roots[dir] = struct{}{}
		}
	}
	if fault(faultSettledRootsIgnoreGaps) {
		gaps = nil
	}
	return Answer{Items: sortedKeys(roots), Unknown: distinctGaps(gaps)}
}

// HoldsRender reports a directory whose build the graph drew: a render target, or a directory a
// deployer applies. The graph holds what such a build renders, object by object; any other
// directory is built only when asked (Render), and no query can say what a change does to it.
func (g *Graph) HoldsRender(dir string) bool {
	f := g.st.frags.at(fragRender + cleanPath(dir))
	return f != nil && f.res != nil
}

// rootOf reads the build directory off a build, render-target or rendered node.
func rootOf(node string) (string, bool) {
	if key, ok := strings.CutPrefix(node, string(KindRendered)+":"); ok {
		dir, _, found := strings.Cut(key, "|")
		return dir, found
	}
	if key, ok := strings.CutPrefix(node, string(KindBuild)+":"); ok {
		return strings.TrimSuffix(key, renderTargetSuffix), true
	}
	return "", false
}

// buildGaps are the gaps of a root's build: its failure, and a gap at it or at any build it reads.
func (g *Graph) buildGaps(root string) []Gap {
	buildID := string(KindBuild) + ":" + root
	builds := map[string]struct{}{buildID: {}}
	for _, n := range g.Sources(buildID, EdgeReads) {
		if g.Kind(n) == KindBuild {
			builds[n] = struct{}{}
		}
	}
	var out []Gap
	for _, gap := range g.GapsReached(sortedKeys(builds)) {
		failure := strings.Contains(gap.Reason, " fails: ")
		if !failure || !fault(faultFailedReadsComplete) {
			out = append(out, gap)
		}
	}
	return out
}

// roots are the render targets: the builds kustomize is invoked on, sorted.
func (g *Graph) roots() []string { return g.st.roots.keys() }

// RenderRoots are the render targets of the tree, sorted: the kustomization directories no other
// kustomization of the tree includes, and one directory of every cycle of them. A kustomization a
// Flux Kustomization saved as kustomization.yaml is not one.
func (g *Graph) RenderRoots() []string { return g.roots() }

// BuildGaps are the gaps of the build of dir: its failure, and a gap at it or at any build it reads.
// What the build reads is complete only when there are none.
func (g *Graph) BuildGaps(dir string) []Gap { return distinctGaps(g.buildGaps(cleanPath(dir))) }

// buildsOfTarget are the builds a GitTarget's writer makes of its folder at dir, sorted: its render
// targets as the folder alone holds them, whether or not a root of the tree includes the folder,
// and every root within it.
func (g *Graph) buildsOfTarget(dir string) []string {
	builds := map[string]struct{}{}
	for _, root := range g.roots() {
		if pathWithin(root, dir) {
			builds[root] = struct{}{}
		}
	}
	if !fault(faultReadScopeRootsOnly) {
		g.st.targetBuilds.each(func(build string, _ struct{}) {
			if pathWithin(build, dir) {
				builds[build] = struct{}{}
			}
		})
	}
	return sortedKeys(builds)
}

// TargetBuilds are the builds a GitTarget's writer makes of its folder at dir, sorted: its render
// targets as the folder alone holds them, and every root of the tree within it. Each is a directory,
// slash from the tree root, and Render returns what it rendered.
func (g *Graph) TargetBuilds(dir string) []string { return g.buildsOfTarget(cleanPath(dir)) }

// TargetBuildObjects are the rendered objects of the builds a GitTarget's writer makes of its folder
// at dir (buildsOfTarget), by node ID, sorted: what the writer renders there, which a root of the
// tree may render under another build's name, or not at all.
func (g *Graph) TargetBuildObjects(dir string) []string {
	var out []string
	for _, build := range g.buildsOfTarget(cleanPath(dir)) {
		if f := g.st.frags.at(fragRender + build); f != nil {
			out = append(out, f.ids...)
		}
	}
	return dedupeSorted(sortedCopy(out))
}

// renderOf is what a build rendered and read.
func (g *Graph) renderOf(key string) *renderResult {
	if f := g.st.frags.at(fragRender + key); f != nil {
		return f.res
	}
	return &renderResult{}
}

// target is the GitTarget of the graph's options with the given name.
func (g *Graph) target(name string) (Target, bool) {
	for _, t := range g.st.opts.Targets {
		if t.Name == name {
			return t, true
		}
	}
	return Target{}, false
}

// pathWithin reports a slash path at or under dir; "" and "." are the whole tree.
func pathWithin(p, dir string) bool {
	if dir = cleanPath(dir); dir == "." {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// distinctGaps is gaps without repeats, in order.
func distinctGaps(gaps []Gap) []Gap {
	seen := map[Gap]struct{}{}
	var out []Gap
	for _, gap := range gaps {
		if _, dup := seen[gap]; !dup {
			seen[gap] = struct{}{}
			out = append(out, gap)
		}
	}
	return out
}

// GeneratorInput is one file a generator entry reads: a configMapGenerator's or a secretGenerator's
// files: or envs: source.
type GeneratorInput struct {
	// File is the input, a slash path from the tree root. The tree may not hold it: kustomize then
	// fails the build.
	File string
	// Kustomization is the file that declares the entry.
	Kustomization string
	// Generator is the entry's node, "generator:<dir>|<Kind>|<namespace>|<name>".
	Generator string
	// Kind is "ConfigMap" or "Secret"; Namespace and Name are the entry's own fields.
	Kind, Namespace, Name string
	// Field is "files" or "envs"; Key is the data key of a files: source, empty for envs.
	Field, Key string
}

// GeneratorNode is the node of a generator entry: the kustomization's directory, slash from the tree
// root, the kind it generates ("ConfigMap" or "Secret"), and the entry's own namespace and name.
func GeneratorNode(dir, kind, namespace, name string) string {
	return fmt.Sprintf("%s:%s|%s|%s|%s", KindGenerator, cleanPath(dir), kind, namespace, name)
}

// RenderedNode is the node of an object the build of dir rendered: what TargetBuildObjects lists.
func RenderedNode(dir string, obj *unstructured.Unstructured) string {
	return string(KindRendered) + ":" + renderedKey(cleanPath(dir), obj)
}

// DocumentNode is the node of the document at index in file, whose object is obj.
func DocumentNode(file string, obj *unstructured.Unstructured, index int) string {
	return string(KindDocument) + ":" + docKey(filepathToSlash(file), obj, index)
}

// DocumentIndexes maps the node of every object a file declares to the index of the document that
// declares it, the nodes DocumentNode names: the items of a list map to the list's document. One
// split of the file answers every object of it.
func DocumentIndexes(file string, content []byte) map[string]int {
	p := filepathToSlash(file)
	out := map[string]int{}
	for i, body := range documentBodies(content) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || obj.GetKind() == "" {
			continue
		}
		items, isList := listItems(obj)
		if !isList {
			out[string(KindDocument)+":"+docKey(p, obj, i)] = i
			continue
		}
		for j, item := range items {
			out[string(KindDocument)+":"+docKey(p, item, i*listIndexStride+j+1)] = i
		}
	}
	return out
}

// GeneratorInputs lists every file a generator entry of a kustomization at or under dir reads, sorted
// by file, then by entry. It reads what the kustomizations declare, never the ignore patterns of a
// GitTarget: the writer registers these files as inputs before it applies its patterns. An input
// may lie outside dir (a base's env file read through ../), and a remote source or one that
// escapes the tree is left out.
//
// It is the declaration, not the render: a file a kustomization also lists under resources: is
// listed here too, and the caller decides which role wins.
func (g *Graph) GeneratorInputs(dir string) []GeneratorInput {
	var out []GeneratorInput
	g.st.builds.each(func(build, file string) {
		if pathWithin(build, dir) {
			out = g.appendGeneratorInputs(out, build, file)
		}
	})
	return sortedInputs(out)
}

// GeneratorInputsRun lists every file a generator entry reads of a kustomization a build of the folder
// at dir runs, sorted as GeneratorInputs sorts them: one at or under dir for whose file runs reports
// true, and every one those include through resources: or components:, inside dir or outside it. An
// overlay's base outside the folder can read a file inside it (../overlay/guide.md), and the folder's
// build runs that generator. runs is how the writer leaves out a kustomization its patterns ignore;
// one an included build reaches is run whatever runs says of it.
func (g *Graph) GeneratorInputsRun(dir string, runs func(kustomization string) bool) []GeneratorInput {
	seen := map[string]bool{}
	var out []GeneratorInput
	var visit func(build string)
	visit = func(build string) {
		file, ok := g.st.builds.get(build)
		if !ok || seen[build] {
			return
		}
		seen[build] = true
		out = g.appendGeneratorInputs(out, build, file)
		if f := g.st.frags.at(fragDecl + build); f != nil {
			for _, r := range f.named {
				if r.isBuild {
					visit(r.entry)
				}
			}
		}
	}
	for _, build := range g.st.builds.keys() {
		if pathWithin(build, dir) && (runs == nil || runs(g.st.builds.at(build))) {
			visit(build)
		}
	}
	return sortedInputs(out)
}

// appendGeneratorInputs appends the inputs of the generator entries of the kustomization file of
// build to out.
func (g *Graph) appendGeneratorInputs(out []GeneratorInput, build, file string) []GeneratorInput {
	f := g.st.frags.at(fragDecl + build)
	if f == nil {
		return out
	}
	for _, d := range f.gens {
		for _, in := range d.inputs {
			if manifestanalyzer.IsRemoteKustomizeEntry(in.entry) {
				continue
			}
			target := manifestanalyzer.KustomizeEntryPath(build, in.entry)
			if target == "" {
				continue
			}
			out = append(out, GeneratorInput{
				File: target, Kustomization: file,
				Generator: string(KindGenerator) + ":" + generatorKey(build, d),
				Kind:      d.kind, Namespace: d.candidate.Namespace, Name: d.candidate.Name,
				Field: in.field, Key: in.key,
			})
		}
	}
	return out
}

// sortedInputs sorts inputs by file, then by entry, and drops repeats.
func sortedInputs(out []GeneratorInput) []GeneratorInput {
	slices.SortFunc(out, func(a, b GeneratorInput) int {
		return strings.Compare(a.File+"\x00"+a.Generator+"\x00"+a.Field+"\x00"+a.Key,
			b.File+"\x00"+b.Generator+"\x00"+b.Field+"\x00"+b.Key)
	})
	return slices.Compact(out)
}

// Reader is one thing that reads a file, and how.
type Reader struct {
	// Node reads the file: a build ("build:<dir>"), a generator entry ("generator:..."), a
	// transformer that reads a configurations: file ("transformer:..."), or a deployer
	// ("deployer:...").
	Node string
	// How is the field it reads the file under, as the graph records it: "resources",
	// "patches[0]", "files: guide.md", "envs", "source[0].helm.valueFiles[0]", or "read while
	// building (recorded)" for a file kustomize opened that no field names.
	How string
}

// ReadersOf lists what reads a file's content, sorted: every build, generator entry, transformer and
// deployer with a reads or supplies edge from the file. A generator entry stands for its kustomization's
// build, so the build's own "generator <name>" read of the file is not listed beside it.
//
// It is what the graph draws, and the graph draws a release's values files only where it models
// the release: an Argo CD Application's helm.valueFiles, not a Flux HelmRelease's valuesFiles.
func (g *Graph) ReadersOf(file string) []Reader {
	var out []Reader
	for _, e := range g.outEdges(string(KindFile) + ":" + file) {
		if e.Kind != EdgeReads && e.Kind != EdgeSupplies {
			continue
		}
		if g.Kind(e.To) == KindBuild && strings.HasPrefix(e.Evidence, generatorReadField) {
			continue
		}
		out = append(out, Reader{Node: e.To, How: e.Evidence})
	}
	slices.SortFunc(out, func(a, b Reader) int { return strings.Compare(a.Node+"\x00"+a.How, b.Node+"\x00"+b.How) })
	return slices.Compact(out)
}
