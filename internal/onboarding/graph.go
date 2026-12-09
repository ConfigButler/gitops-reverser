// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// What the dependency graph of the repository tells a check about its folder: what the folder's
// kustomize builds render, which files they read, which Flux or Argo CD object applies the folder,
// and where the graph is blind. The graph is the one the operator's writer builds
// (docs/spec/dependency-graph-on-the-write-path.md), drawn here over the checkout on disk, once per
// run. The scanner stays the folder gate: the graph answers what the scanner cannot.

// targetNodeName names the GitTarget in the graph's options: the graph draws the builds the
// writer makes of its folder.
const targetNodeName = "gittarget"

// BuildAnswer is one kustomize build the writer makes of the folder.
type BuildAnswer struct {
	// Dir is the build's directory, a slash path from the repository root.
	Dir string `json:"dir"`
	// Objects is how many objects it renders.
	Objects int `json:"objects"`
	// Error is why it fails: what it renders is then unknown.
	Error string `json:"error,omitempty"`
}

// BuildReads are the files the folder's builds read outside the folder: its bases, components and
// generator inputs elsewhere.
type BuildReads struct {
	// Outside are the files, slash paths from the repository root, sorted.
	Outside []string `json:"outside"`
	// Complete says no build failed before it was known what it reads.
	Complete bool `json:"complete"`
}

// ApplierVerdict says whether an object applies the folder.
type ApplierVerdict string

const (
	// ApplierApplies is a Flux or Argo CD object the graph shows applying a file of the folder.
	ApplierApplies ApplierVerdict = "applies"
	// ApplierMayApply is one whose path holds the folder or lies in it, and whose source the graph
	// cannot tie to this repository: it applies the folder if its source is this repository.
	ApplierMayApply ApplierVerdict = "may apply"
)

// ApplierAnswer is one Flux or Argo CD object that applies the folder, or may.
type ApplierAnswer struct {
	// Name is the object as its cluster names it, with where the repository declares it.
	Name string `json:"name"`
	// Kind is its kind: "Kustomization", "Application", ...
	Kind string `json:"kind"`
	// Paths are the folders it applies, as it names them.
	Paths   []string       `json:"paths,omitempty"`
	Applies ApplierVerdict `json:"applies"`
	// Transforms are the fields it sets that change what it applies on the way to the cluster.
	Transforms []string `json:"transforms,omitempty"`
	// ChangesCoverage says a transform can change an object's namespace, name or labels, so which
	// rule covers the object in the cluster is unknown.
	ChangesCoverage bool `json:"changesCoverage,omitempty"`
	// Reason says why it only may apply the folder.
	Reason string `json:"reason,omitempty"`
}

// AppliedBy is who applies the folder, as far as the repository says.
type AppliedBy struct {
	Appliers []ApplierAnswer `json:"appliers"`
	// Complete says no object may apply the folder beyond those listed as applying it. An object the
	// repository does not declare, such as one created by hand, is the cluster's to say.
	Complete bool `json:"complete"`
}

// FileReaders is one file and what reads it.
type FileReaders struct {
	Path    string   `json:"path"`
	Readers []string `json:"readers"`
}

// folderGraph is the graph of the repository and what it says about the folder.
type folderGraph struct {
	g      *depgraph.Graph
	folder string
	// leftOut names what leaves a file of the folder out of its scan; see newFolderGraph.
	leftOut func(rel string) string
	builds  []BuildAnswer
	// rendered are the objects the folder's builds render.
	rendered []renderedObject
	reads    BuildReads
	applied  AppliedBy
	gaps     []string
}

// renderedObject is one object a build of the folder renders.
type renderedObject struct {
	build string
	ev    manifestanalyzer.RenderedEvidence
	// index is the document of ev.OriginPath it renders, -1 when the graph names none.
	index int
}

// newFolderGraph builds the graph of the repository and asks it about the folder. leftOut names
// what leaves a file of the folder, relative to it, out of the scan, "" for a file the scan reads: a
// build that reads such a file fails, as the writer fails it (docs/spec/gittarget-folder-rule.md).
func newFolderGraph(repoRoot, folder string, selfURLs []string, leftOut func(rel string) string) (
	*folderGraph, error,
) {
	files, err := depgraph.ReadDir(repoRoot)
	if err != nil {
		return nil, err
	}
	g := depgraph.New(files, depgraph.Options{
		SelfURLs: selfURLs,
		Targets:  []depgraph.Target{{Name: targetNodeName, Path: folder}},
	})
	fg := &folderGraph{g: g, folder: folder, leftOut: leftOut}
	fg.readBuilds()
	scope := g.ReadScope(targetNodeName)
	fg.reads = BuildReads{Outside: []string{}, Complete: scope.Complete()}
	for _, f := range scope.Items {
		if !within(f, folder) {
			fg.reads.Outside = append(fg.reads.Outside, f)
		}
	}
	fg.applied = fg.appliers()
	fg.gaps = fg.describeGaps(scope.Unknown)
	return fg, nil
}

// readBuilds reads what each build of the folder renders.
func (fg *folderGraph) readBuilds() {
	fg.builds = []BuildAnswer{}
	for _, dir := range fg.g.TargetBuilds(fg.folder) {
		objects, err := fg.render(dir)
		b := BuildAnswer{Dir: dir, Objects: len(objects)}
		if err != nil {
			b.Error = err.Error()
		}
		fg.builds = append(fg.builds, b)
		for _, ev := range objects {
			fg.rendered = append(fg.rendered, renderedObject{build: dir, ev: ev, index: fg.sourceIndex(dir, ev)})
		}
	}
}

// render is the build of dir as the writer takes it: the graph's, failed when it reads a file of
// the folder the scan leaves out.
func (fg *folderGraph) render(dir string) ([]manifestanalyzer.RenderedEvidence, error) {
	r := fg.g.Render(dir)
	if r.Err != nil {
		return nil, r.Err
	}
	for _, f := range r.Reads.Files {
		if fg.leftOut == nil || !within(f, fg.folder) {
			continue
		}
		if by := fg.leftOut(relativeTo(fg.folder, f)); by != "" {
			return nil, fmt.Errorf("it reads %s, which %s excludes: an ignored file is never read", f, by)
		}
	}
	return r.Objects, nil
}

// storeBuilds are the folder's builds for its store, in the scan's coordinates: the store renders
// what the writer renders, a base outside the folder included.
func (fg *folderGraph) storeBuilds() manifestanalyzer.Builds {
	return manifestanalyzer.BuildsUnder(fg.folder, fg.render)
}

// failure is the error of the first build of the folder that fails, "" when none does.
func (fg *folderGraph) failure() string {
	for _, b := range fg.builds {
		if b.Error != "" {
			return fmt.Sprintf("the build of %s fails: %s", b.Dir, b.Error)
		}
	}
	return ""
}

// rendersDocument reports whether a build of the folder renders an object from the document at
// index of the file at p, a slash path from the repository root. An object whose document the graph
// does not name counts for every document of its file.
func (fg *folderGraph) rendersDocument(p string, index int) bool {
	return slices.ContainsFunc(fg.rendered, func(o renderedObject) bool {
		return o.ev.OriginPath == p && (o.index == index || o.index < 0)
	})
}

// sourceIndex is the document of the object's origin file the graph draws it from, -1 when it
// names none: a generated object, or one whose origin kustomize lost.
func (fg *folderGraph) sourceIndex(build string, ev manifestanalyzer.RenderedEvidence) int {
	if ev.OriginPath == "" {
		return -1
	}
	var docs []string
	for _, n := range fg.g.Sources(depgraph.RenderedNode(build, ev.Object), depgraph.EdgeProduces) {
		if strings.HasPrefix(n, string(depgraph.KindDocument)+":"+ev.OriginPath+"#") {
			docs = append(docs, n)
		}
	}
	if len(docs) == 0 {
		return -1
	}
	content, _, err := fg.g.File(ev.OriginPath)
	if err != nil {
		return -1
	}
	for i := 0; ; i++ {
		body, ok := manifestedit.DocumentBody(content, i)
		if !ok {
			return -1
		}
		var obj unstructured.Unstructured
		if yaml.Unmarshal(body, &obj.Object) != nil || obj.Object == nil {
			continue
		}
		if slices.Contains(docs, depgraph.DocumentNode(ev.OriginPath, &obj, i)) {
			return i
		}
	}
}

// appliers are the Flux and Argo CD objects that apply the folder, and those that may.
func (fg *folderGraph) appliers() AppliedBy {
	out := AppliedBy{Appliers: []ApplierAnswer{}, Complete: true}
	applying := fg.g.DeployersApplying(fg.folder)
	for _, dep := range applying {
		a := fg.describeApplier(dep)
		a.Applies = ApplierApplies
		out.Appliers = append(out.Appliers, a)
	}
	var deployers []string
	for id, kind := range fg.g.Nodes() {
		if kind == depgraph.KindDeployer && !slices.Contains(applying, id) {
			deployers = append(deployers, id)
		}
	}
	sort.Strings(deployers)
	for _, dep := range deployers {
		obj := fg.g.DeployerObject(dep)
		if obj == nil || !pathsMeet(deployerPaths(obj), fg.folder) {
			continue
		}
		reason, unknown := fg.unknownSource(dep, obj)
		if !unknown {
			continue
		}
		a := fg.describeApplier(dep)
		a.Applies, a.Reason = ApplierMayApply, reason
		out.Appliers = append(out.Appliers, a)
		out.Complete = false
	}
	return out
}

// describeApplier is a deployer as the report names it.
func (fg *folderGraph) describeApplier(dep string) ApplierAnswer {
	a := ApplierAnswer{Name: fg.deployerName(dep)}
	if obj := fg.g.DeployerObject(dep); obj != nil {
		a.Kind = obj.GetKind()
		a.Paths = deployerPaths(obj)
		a.Transforms, a.ChangesCoverage = transformsOf(obj)
	}
	return a
}

// deployerName names a deployer as its cluster names the object, "<Kind> <namespace>/<name>", with
// the file whose document declares it: one a parent deployer applies is named by that document too,
// not by the parent's chain.
func (fg *folderGraph) deployerName(dep string) string {
	obj := fg.g.DeployerObject(dep)
	if obj == nil {
		return fg.g.DeployerName(dep)
	}
	name := fmt.Sprintf("%s %s", obj.GetKind(), qualifiedName(obj.GetNamespace(), obj.GetName()))
	for _, n := range fg.g.Sources(dep, depgraph.EdgeProduces) {
		if key, ok := strings.CutPrefix(n, string(depgraph.KindDocument)+":"); ok {
			file, _, _ := strings.Cut(key, "#")
			return fmt.Sprintf("%s (declared at %s)", name, file)
		}
	}
	return name
}

// qualifiedName is namespace/name, or name.
func qualifiedName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "/" + name
}

// unknownSource says why the graph cannot tie a deployer's source to this repository, and whether
// it cannot: the source names a URL that is not one of --self-url, or a source the repository does
// not hold.
func (fg *folderGraph) unknownSource(dep string, obj *unstructured.Unstructured) (string, bool) {
	external := slices.ContainsFunc(fg.g.Sources(dep, depgraph.EdgeReads), func(n string) bool {
		return fg.g.Kind(n) == depgraph.KindExternal
	})
	unbound := slices.ContainsFunc(fg.g.GapsReached([]string{dep}), func(gap depgraph.Gap) bool {
		return strings.Contains(gap.Reason, "is not one of this tree's URLs")
	})
	if !external && !unbound {
		return "", false
	}
	source := "its source"
	if url := sourceURL(obj); url != "" {
		source = fmt.Sprintf("its source, %s,", url)
	}
	return source + " is not known to be this repository: if it is, pass --self-url with the URL it uses", true
}

// sourceURL is the repository URL an Argo CD Application names; a Flux object names its source by
// reference, and says nothing here.
func sourceURL(obj *unstructured.Unstructured) string {
	if url, _, _ := unstructured.NestedString(obj.Object, "spec", "source", "repoURL"); url != "" {
		return url
	}
	sources, _, _ := unstructured.NestedSlice(obj.Object, "spec", "sources")
	for _, s := range sources {
		if m, ok := s.(map[string]any); ok {
			if url, _ := m["repoURL"].(string); url != "" {
				return url
			}
		}
	}
	return ""
}

// deployerPaths are the folders a deployer applies, as slash paths from the repository root: a Flux
// Kustomization's spec.path, an Argo CD Application's source paths.
func deployerPaths(obj *unstructured.Unstructured) []string {
	var out []string
	add := func(p string) {
		if p != "" {
			out = append(out, cleanSlash(p))
		}
	}
	switch obj.GetKind() {
	case "Kustomization":
		p, _, _ := unstructured.NestedString(obj.Object, "spec", "path")
		add(p)
	case "Application":
		p, _, _ := unstructured.NestedString(obj.Object, "spec", "source", "path")
		add(p)
		sources, _, _ := unstructured.NestedSlice(obj.Object, "spec", "sources")
		for _, s := range sources {
			if m, ok := s.(map[string]any); ok {
				p, _ := m["path"].(string)
				add(p)
			}
		}
	}
	return out
}

// pathsMeet reports a path at or above the folder, or within it: what a deployer of that path may
// apply of the folder.
func pathsMeet(paths []string, folder string) bool {
	return slices.ContainsFunc(paths, func(p string) bool { return within(folder, p) || within(p, folder) })
}

// fluxTransform is a field of a Flux Kustomization that changes what it applies on the way to the
// cluster; coverage says it can change an object's namespace, name or labels, and with them which
// rule covers it.
type fluxTransform struct {
	field    string
	coverage bool
}

// fluxTransforms are the Flux Kustomization's transforms.
func fluxTransforms() []fluxTransform {
	return []fluxTransform{
		{"targetNamespace", true}, {"postBuild", true}, {"patches", true}, {"commonMetadata", true},
		{"namePrefix", true}, {"nameSuffix", true}, {"components", true}, {"images", false},
	}
}

// argoKustomizeChangesCoverage reports an Argo CD source's kustomize option that can change an
// object's namespace, name or labels.
func argoKustomizeChangesCoverage(option string) bool {
	switch option {
	case "namespace", "namePrefix", "nameSuffix", "commonLabels", "patches", "components", "labelWithoutSelector":
		return true
	}
	return false
}

// transformsOf names the transforms a deployer injects, and whether one can change coverage. An
// Argo CD Application's destination namespace is not one: it only fills the namespace of an object
// that has none, which coverage already reports as unknown.
func transformsOf(obj *unstructured.Unstructured) ([]string, bool) {
	switch obj.GetKind() {
	case "Kustomization":
		return fluxTransformsOf(obj)
	case "Application":
		return argoTransformsOf(obj)
	}
	return nil, false
}

// fluxTransformsOf names the transforms a Flux Kustomization sets.
func fluxTransformsOf(obj *unstructured.Unstructured) ([]string, bool) {
	var out []string
	coverage := false
	for _, t := range fluxTransforms() {
		v, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", t.field)
		if !found || v == nil || v == "" {
			continue
		}
		name := "spec." + t.field
		if s, ok := v.(string); ok {
			name += ": " + s
		}
		out = append(out, name)
		coverage = coverage || t.coverage
	}
	return out, coverage
}

// argoTransformsOf names the transforms the sources of an Argo CD Application set: a kustomize
// option, Helm, a plugin, or directory options.
func argoTransformsOf(obj *unstructured.Unstructured) ([]string, bool) {
	var out []string
	coverage := false
	for _, src := range applicationSources(obj) {
		for _, field := range []string{"helm", "plugin", "directory"} {
			if _, ok := src.spec[field]; ok {
				out = append(out, src.field+"."+field)
				coverage = coverage || field != "directory"
			}
		}
		kustomize, _ := src.spec["kustomize"].(map[string]any)
		for _, key := range sortedMapKeys(kustomize) {
			if key != "version" {
				out = append(out, src.field+".kustomize."+key)
				coverage = coverage || argoKustomizeChangesCoverage(key)
			}
		}
	}
	return out, coverage
}

// applicationSource is one source of an Argo CD Application, with the field that holds it.
type applicationSource struct {
	field string
	spec  map[string]any
}

func applicationSources(obj *unstructured.Unstructured) []applicationSource {
	var out []applicationSource
	if src, found, _ := unstructured.NestedMap(obj.Object, "spec", "source"); found {
		out = append(out, applicationSource{field: "spec.source", spec: src})
	}
	sources, _, _ := unstructured.NestedSlice(obj.Object, "spec", "sources")
	for i, s := range sources {
		if m, ok := s.(map[string]any); ok {
			out = append(out, applicationSource{field: fmt.Sprintf("spec.sources[%d]", i), spec: m})
		}
	}
	return out
}

// describeGaps says, in words a team can act on, where the graph is blind about the folder: the
// gaps of its builds, and the gaps at what its files become. A gap at an applier already listed is
// left out: the applier says it.
func (fg *folderGraph) describeGaps(buildGaps []depgraph.Gap) []string {
	gaps := append([]depgraph.Gap(nil), buildGaps...)
	gaps = append(gaps, fg.g.GapsReached(fg.reached())...)
	listed := map[string]bool{}
	for _, a := range fg.applied.Appliers {
		listed[a.Name] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, b := range fg.builds {
		if b.Error != "" {
			text := fmt.Sprintf("the kustomize build of %s fails, so what it renders is unknown: %s", b.Dir, b.Error)
			seen[text] = true
			out = append(out, text)
		}
	}
	for _, gap := range gaps {
		if fg.g.Kind(gap.Node) == depgraph.KindDeployer && listed[fg.deployerName(gap.Node)] {
			continue
		}
		text := fg.describeGap(gap)
		if !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	return out
}

// reached is every node the folder's files reach: what they become, and who applies it.
func (fg *folderGraph) reached() []string {
	seen := map[string]struct{}{}
	for _, f := range fg.g.FilesUnder(fg.folder) {
		start := string(depgraph.KindFile) + ":" + f
		if _, done := seen[start]; done {
			continue
		}
		seen[start] = struct{}{}
		for _, n := range fg.g.Dependents(start) {
			seen[n] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	return out
}

// describeGap words one gap for the report: a failed build by its directory and error, and a
// deployer by the name its cluster knows it by rather than its node.
func (fg *folderGraph) describeGap(gap depgraph.Gap) string {
	if dir, ok := strings.CutPrefix(gap.Node, string(depgraph.KindBuild)+":"); ok {
		if _, err, failed := strings.Cut(gap.Reason, " fails: "); failed {
			return fmt.Sprintf("the kustomize build of %s fails, so what it renders is unknown: %s", dir, err)
		}
	}
	reason := gap.Reason
	_, chain, _ := strings.Cut(gap.Node, ":")
	if dep := string(depgraph.KindDeployer) + ":" + chain; fg.g.Kind(dep) == depgraph.KindDeployer {
		reason = strings.ReplaceAll(reason, dep, fg.deployerName(dep))
	}
	return "the repository does not tell: " + reason
}

// readersOf describes what reads a file of the repository, for a person.
func (fg *folderGraph) readersOf(file string) []string {
	var out []string
	for _, r := range fg.g.ReadersOf(file) {
		out = append(out, fg.describeReader(r))
	}
	return out
}

// The parts of a generator node's key, "<dir>|<Kind>|<namespace>|<name>", and of a transformer's,
// "<dir>|<builtin>|<name>".
const (
	generatorKeyParts   = 4
	transformerKeyParts = 3
)

func (fg *folderGraph) describeReader(r depgraph.Reader) string {
	kind := fg.g.Kind(r.Node)
	key := strings.TrimPrefix(r.Node, string(kind)+":")
	parts := strings.Split(key, "|")
	if kind == depgraph.KindBuild {
		return fmt.Sprintf("the kustomize build of %s (%s)", key, r.How)
	}
	if kind == depgraph.KindGenerator && len(parts) == generatorKeyParts {
		return fmt.Sprintf("the %s generator %s of %s (%s)", parts[1], parts[3], parts[0], r.How)
	}
	if kind == depgraph.KindTransformer && len(parts) == transformerKeyParts {
		return fmt.Sprintf("the %s %s of %s (%s)", parts[1], parts[2], parts[0], r.How)
	}
	if kind == depgraph.KindDeployer {
		return fmt.Sprintf("%s (%s)", fg.deployerName(r.Node), r.How)
	}
	return fmt.Sprintf("%s (%s)", r.Node, r.How)
}

// scanLeavesOut names what leaves a file of the folder, at rel, out of its scan: an ignore line
// that ignores it or a folder above it, or "" for a file the scan reads. A generator input is read
// by its path, whatever a line says. It is the writer's rule (scanLeavesOut in internal/git).
func scanLeavesOut(rel string, ignore *manifestanalyzer.IgnoreMatcher) string {
	if ignore.IsInput(rel) {
		return ""
	}
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		if manifestanalyzer.ClassifyEntry(dir, entry{name: parts[i-1], dir: true}, ignore) ==
			manifestanalyzer.RoleSkipDir {
			if by := ignore.Describe(dir, true); by != "" {
				return by
			}
			return "the folder rule"
		}
	}
	if manifestanalyzer.ClassifyEntry(rel, entry{name: path.Base(rel)}, ignore) == manifestanalyzer.RoleIgnored {
		return ignore.Describe(rel, false)
	}
	return ""
}

// entry is a file or folder as a directory entry, for ClassifyEntry.
type entry struct {
	name string
	dir  bool
}

func (e entry) Name() string { return e.name }
func (e entry) IsDir() bool  { return e.dir }
func (e entry) Type() fs.FileMode {
	if e.dir {
		return fs.ModeDir
	}
	return 0
}
func (e entry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

// within reports a slash path at or under dir; "" and "." are the whole repository.
func within(p, dir string) bool {
	if dir == "" || dir == "." {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// cleanSlash is a path as the graph keys it: slash, relative, clean.
func cleanSlash(p string) string {
	return strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(p)), "/")
}

// relativeTo is a slash path from the repository root as a path from the folder: "cm.yaml",
// "../base/cm.yaml".
func relativeTo(folder, p string) string {
	rel, err := filepath.Rel(filepath.FromSlash(folder), filepath.FromSlash(p))
	if err != nil {
		return p
	}
	return filepath.ToSlash(rel)
}

func sortedMapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
