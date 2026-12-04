// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

// Spike 2.0: a dependency graph over one repository tree. See
// docs/future/spike-2-0-dependency-graph.md.
//
// THROWAWAY. Nothing on the production path calls this file; its tests and the per-fixture
// graph exports under testdata/depgraph-spike/ are its only consumers. Deleting the
// depgraph_spike* files and that testdata folder removes the spike without touching anything else.
//
// What it does: it reads every file of a tree, builds every kustomize render root with the
// analyzer's own renderer, reads the origin and transformation annotations kustomize leaves,
// reuses the dye attribution for images and replicas, and reads the Flux and Argo CD objects
// that consume the tree. Every edge points from a thing to what a change in it can affect, and
// carries the evidence it was drawn from. Anything a deployer reads that the tree does not hold
// becomes a cluster or external node, so a traversal can say which deployed outcome depends on
// state no Git commit controls.
//
// It is deliberately shallow outside kustomize: a deployer's fields are read with unstructured
// lookups, not with the Flux or Argo CD Go types, and a binding between a deployer and this tree
// is ASSUMED from the URLs the caller names. Both are recorded on the edge, never hidden.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// DepNodeKind says what a graph node stands for.
type DepNodeKind string

// The node kinds. A node ID is "<kind>:<key>", so the kind can be read off any ID.
const (
	// DepFile is a file of the tree.
	DepFile DepNodeKind = "file"
	// DepDocument is one YAML document inside a file.
	DepDocument DepNodeKind = "doc"
	// DepBuild is a kustomization directory: something kustomize builds or includes.
	DepBuild DepNodeKind = "build"
	// DepChart is a local Helm chart directory.
	DepChart DepNodeKind = "chart"
	// DepRendered is one object a kustomize build produced, keyed by the directory built.
	DepRendered DepNodeKind = "rendered"
	// DepDeployer is a Flux or Argo CD object that applies, renders, generates or writes.
	DepDeployer DepNodeKind = "deployer"
	// DepExpanded is output a controller materialises with no file: a chart release, the
	// Applications an ApplicationSet generates, a ResourceSet's objects.
	DepExpanded DepNodeKind = "expanded"
	// DepCluster is state read from a cluster that the tree does not hold.
	DepCluster DepNodeKind = "cluster"
	// DepExternal is a repository, registry or API outside the tree.
	DepExternal DepNodeKind = "external"
)

// DepEdgeKind is the relationship an edge records. From is always the side whose change can
// affect To.
type DepEdgeKind string

// The edge vocabulary of docs/future/spike-2-0-dependency-graph.md, "The map".
const (
	EdgeContains          DepEdgeKind = "contains"
	EdgeReads             DepEdgeKind = "reads"
	EdgeProduces          DepEdgeKind = "produces"
	EdgeSupplies          DepEdgeKind = "supplies"
	EdgeMayInfluence      DepEdgeKind = "may-influence"
	EdgeApplies           DepEdgeKind = "applies"
	EdgeControlsDiscovery DepEdgeKind = "controls-discovery"
	EdgeWrites            DepEdgeKind = "writes"
)

// DepEdge is one relationship with the evidence it was drawn from.
type DepEdge struct {
	From, To string
	Kind     DepEdgeKind
	Evidence string
}

// DepGraph is the spike's dependency graph over one tree.
type DepGraph struct {
	Nodes map[string]DepNodeKind
	Edges []DepEdge
	// Incomplete names every place the graph knows it is missing evidence: a build that
	// failed, a binding that could not be resolved, an input set that cannot be enumerated.
	// No path between two nodes proves independence only while this is empty for the region.
	Incomplete []string

	out, in map[string][]int
	seen    map[DepEdge]struct{}
}

// DepGraphOptions names what the tree is, which a tree cannot say about itself.
type DepGraphOptions struct {
	// SelfURLs are the Git URLs that address this tree. A deployer whose source URL is one
	// of them is bound to the tree; every other URL is external. An empty list binds none.
	SelfURLs []string
}

// ReadTreeFiles reads every regular file under root as slash, root-relative FileContent,
// skipping README files: they are prose, and no deployer reads them.
func ReadTreeFiles(fsys fs.FS) ([]manifestedit.FileContent, error) {
	var out []manifestedit.FileContent
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || strings.EqualFold(path.Base(p), "README.md") {
			return nil
		}
		content, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		out = append(out, manifestedit.FileContent{Path: p, Content: content})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading tree: %w", err)
	}
	return out, nil
}

// depDoc is one parsed YAML document with the node that stands for it.
type depDoc struct {
	id   string
	file string
	obj  *unstructured.Unstructured
}

// depBuilder holds the state of one graph build.
type depBuilder struct {
	g     *DepGraph
	opts  DepGraphOptions
	files []manifestedit.FileContent
	tree  map[string][]byte
	kusts map[string]*kustomizationDoc
	docs  []depDoc
	// rendered caches each built directory's outputs by node ID; a failed build maps to nil.
	rendered map[string][]string
	objects  map[string]*unstructured.Unstructured
	// dye is the one dye plan for the tree, so a base reached by two builds is dyed alike.
	dye *dyePlan
	// near is the file of the deployer being read: a reference resolves to the candidate
	// nearest to it, a stand-in for the deployment context the tree cannot name.
	near string
}

// BuildDepGraph builds the spike's dependency graph over one tree.
func BuildDepGraph(files []manifestedit.FileContent, opts DepGraphOptions) *DepGraph {
	b := &depBuilder{
		g: &DepGraph{
			Nodes: map[string]DepNodeKind{},
			out:   map[string][]int{},
			in:    map[string][]int{},
			seen:  map[DepEdge]struct{}{},
		},
		opts:     opts,
		files:    files,
		tree:     contentByPath(files),
		kusts:    buildDirectives(files),
		rendered: map[string][]string{},
		objects:  map[string]*unstructured.Unstructured{},
		dye:      planDye(files),
	}
	b.addDocuments()
	b.addBuilds()
	for _, root := range renderTargets(b.kusts) {
		b.render(root)
	}
	b.addCharts()
	b.addDeployers()
	b.addArgoSourceOverrides()
	b.addRenderedDeclarations()
	sort.Slice(b.g.Edges, func(i, j int) bool { return edgeLess(b.g.Edges[i], b.g.Edges[j]) })
	b.g.reindex()
	sort.Strings(b.g.Incomplete)
	b.g.Incomplete = dedupeSorted(b.g.Incomplete)
	return b.g
}

// buildDirectives is parseKustomizations without the files that only share the name: a Flux
// Kustomization custom resource saved as kustomization.yaml is a document, not a build.
func buildDirectives(files []manifestedit.FileContent) map[string]*kustomizationDoc {
	kusts := parseKustomizations(files)
	for dir, k := range kusts {
		if isFluxKustomizationCR(contentByPath(files)[k.path]) {
			delete(kusts, dir)
		}
	}
	return kusts
}

func isFluxKustomizationCR(content []byte) bool {
	var head struct {
		APIVersion string `json:"apiVersion"`
	}
	_ = yaml.Unmarshal(content, &head)
	return groupOf(head.APIVersion) == groupFluxKustomize
}

func edgeLess(a, b DepEdge) bool {
	if a.From != b.From {
		return a.From < b.From
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.To != b.To {
		return a.To < b.To
	}
	return a.Evidence < b.Evidence
}

func dedupeSorted(in []string) []string {
	out := in[:0]
	for i, s := range in {
		if i == 0 || s != in[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func (g *DepGraph) node(kind DepNodeKind, key string) string {
	id := string(kind) + ":" + key
	g.Nodes[id] = kind
	return id
}

func (g *DepGraph) edge(from, to string, kind DepEdgeKind, evidence string) {
	e := DepEdge{From: from, To: to, Kind: kind, Evidence: evidence}
	if _, dup := g.seen[e]; dup {
		return
	}
	g.seen[e] = struct{}{}
	g.Edges = append(g.Edges, e)
}

func (g *DepGraph) incompletef(format string, args ...any) {
	g.Incomplete = append(g.Incomplete, fmt.Sprintf(format, args...))
}

func (g *DepGraph) reindex() {
	g.out = map[string][]int{}
	g.in = map[string][]int{}
	for i, e := range g.Edges {
		g.out[e.From] = append(g.out[e.From], i)
		g.in[e.To] = append(g.in[e.To], i)
	}
}

// Dependents returns every node reachable forward from start (what a change to it can affect),
// following only the given edge kinds, or all kinds when none are given. start is excluded.
func (g *DepGraph) Dependents(start string, kinds ...DepEdgeKind) []string {
	return g.walk(start, g.out, func(e DepEdge) string { return e.To }, kinds)
}

// Sources returns every node reachable backward from start (what can affect it).
func (g *DepGraph) Sources(start string, kinds ...DepEdgeKind) []string {
	return g.walk(start, g.in, func(e DepEdge) string { return e.From }, kinds)
}

func (g *DepGraph) walk(start string, adj map[string][]int, next func(DepEdge) string, kinds []DepEdgeKind) []string {
	allowed := make(map[DepEdgeKind]struct{}, len(kinds))
	for _, k := range kinds {
		allowed[k] = struct{}{}
	}
	seen := map[string]struct{}{start: {}}
	queue := []string{start}
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, i := range adj[cur] {
			e := g.Edges[i]
			if _, ok := allowed[e.Kind]; len(allowed) > 0 && !ok {
				continue
			}
			n := next(e)
			if _, ok := seen[n]; ok {
				continue
			}
			seen[n] = struct{}{}
			out = append(out, n)
			queue = append(queue, n)
		}
	}
	sort.Strings(out)
	return out
}

// Explain returns the shortest edge path from one node to another, or nil when there is none.
// It is the answer to "why does this change affect that output".
func (g *DepGraph) Explain(from, to string) []DepEdge {
	prev := map[string]int{from: -1}
	queue := []string{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == to {
			var path []DepEdge
			for n := to; prev[n] >= 0; n = g.Edges[prev[n]].From {
				path = append([]DepEdge{g.Edges[prev[n]]}, path...)
			}
			return path
		}
		for _, i := range g.out[cur] {
			n := g.Edges[i].To
			if _, ok := prev[n]; !ok {
				prev[n] = i
				queue = append(queue, n)
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------------------------
// Files, documents and kustomize builds.

func docKey(file string, obj *unstructured.Unstructured, index int) string {
	ns := obj.GetNamespace()
	name := obj.GetName()
	if name == "" {
		name = fmt.Sprintf("#%d", index)
	}
	if ns != "" {
		return fmt.Sprintf("%s#%s/%s/%s", file, obj.GetKind(), ns, name)
	}
	return fmt.Sprintf("%s#%s/%s", file, obj.GetKind(), name)
}

// addDocuments adds a file node for every YAML file and a document node for every document
// that carries a kind. A kustomization file is a build directive, not a document: addBuilds
// gives it its own edge.
func (b *depBuilder) addDocuments() {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		if !holdsDocuments(p, f.Content) {
			continue
		}
		fileID := b.g.node(DepFile, p)
		for _, d := range parseDocuments(p, f.Content) {
			b.g.node(DepDocument, strings.TrimPrefix(d.id, string(DepDocument)+":"))
			b.g.edge(fileID, d.id, EdgeContains, "")
			b.docs = append(b.docs, d)
			b.objects[d.id] = d.obj
		}
	}
}

// holdsDocuments reports whether a file is read as documents: YAML that is not a build file.
func holdsDocuments(p string, content []byte) bool {
	return isYAMLPath(p) && (!isKustomizationFile(p) || isFluxKustomizationCR(content))
}

// parseDocuments reads every document of a file that carries a kind, with its node ID.
func parseDocuments(p string, content []byte) []depDoc {
	var out []depDoc
	for i := range manifestedit.DocumentCount(content) {
		body, ok := manifestedit.DocumentBody(content, i)
		if !ok {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || obj.GetKind() == "" {
			continue
		}
		out = append(out, depDoc{id: string(DepDocument) + ":" + docKey(p, obj, i), file: p, obj: obj})
	}
	return out
}

// ChangedNodes names what changed between two revisions of a tree, as precisely as the graph can
// address it: the documents whose content changed, appeared or went away, or the whole file when
// the file holds no documents (a build file, a generator input) or its documents did not change
// although its bytes did (a comment, an unparsed part). A new file is named by its path, which no
// graph of the old revision holds; its build file changing too is what reaches the build.
func ChangedNodes(before, after []manifestedit.FileContent) []string {
	old, cur := contentByPath(before), contentByPath(after)
	paths := map[string]struct{}{}
	for p := range old {
		paths[p] = struct{}{}
	}
	for p := range cur {
		paths[p] = struct{}{}
	}
	set := map[string]struct{}{}
	for p := range paths {
		a, inOld := old[p]
		c, inCur := cur[p]
		if inOld && inCur && bytes.Equal(a, c) {
			continue
		}
		docs := changedDocuments(p, a, c)
		if len(docs) == 0 {
			set[string(DepFile)+":"+p] = struct{}{}
		}
		for _, d := range docs {
			set[d] = struct{}{}
		}
	}
	return depKeys(set)
}

// changedDocuments compares the documents of two versions of one file, by identity.
func changedDocuments(p string, before, after []byte) []string {
	if !holdsDocuments(p, before) && !holdsDocuments(p, after) {
		return nil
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
	for id, v := range c {
		if a[id] != v {
			out = append(out, id)
		}
	}
	for id := range a {
		if _, ok := c[id]; !ok {
			out = append(out, id)
		}
	}
	return out
}

// addBuilds adds every kustomization directory and what it reads. It reads the kustomization
// again with the kustomize types, because the analyzer's own parse keeps only what the writer
// models, and a dependency graph must name every input, modelled or not.
func (b *depBuilder) addBuilds() {
	for _, dir := range depKeys(b.kusts) {
		k := b.kusts[dir]
		buildID := b.g.node(DepBuild, dir)
		b.g.edge(b.g.node(DepFile, k.path), buildID, EdgeControlsDiscovery, "kustomization")
		var kt kustypes.Kustomization
		if err := kt.Unmarshal(b.tree[k.path]); err != nil {
			b.g.incompletef("%s: unparseable kustomization: %v", k.path, err)
			continue
		}
		kt.FixKustomization()
		for _, r := range kustomizationReads(&kt) {
			b.buildReads(dir, buildID, r.entry, r.field)
		}
		for _, h := range kt.HelmCharts {
			ext := b.g.node(DepExternal, "helm:"+h.Repo+"/"+h.Name+"@"+h.Version)
			b.g.edge(ext, buildID, EdgeReads, "helmCharts")
		}
		if len(k.features) > 0 {
			b.g.edge(buildID, buildID, EdgeMayInfluence, "unmodelled: "+strings.Join(k.features, ","))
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
	for i, p := range kt.Replacements {
		add(fmt.Sprintf("replacements[%d]", i), p.Path)
	}
	gens := append(append([]kustypes.ConfigMapArgs(nil), kt.ConfigMapGenerator...),
		secretAsConfigMapArgs(kt.SecretGenerator)...)
	for _, gen := range gens {
		for _, src := range append(append([]string(nil), gen.FileSources...), gen.EnvSources...) {
			if _, file, ok := parseFileSource(src); ok {
				add("generator "+gen.Name, file)
			}
		}
	}
	for _, h := range kt.HelmCharts {
		add("helmCharts valuesFile", h.ValuesFile)
	}
	add("generators/transformers", kt.Generators...)
	add("generators/transformers", kt.Transformers...)
	return out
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
func (b *depBuilder) buildReads(dir, buildID, entry, field string) {
	if isRemoteResource(entry) {
		b.g.edge(b.g.node(DepExternal, "kustomize:"+entry), buildID, EdgeReads, field)
		b.g.incompletef("build %s reads remote %s (%s); never fetched", dir, entry, field)
		return
	}
	target := cleanJoin(dir, entry)
	if target == "" {
		b.g.incompletef("build %s: %s entry %q escapes the tree", dir, field, entry)
		return
	}
	if _, isKust := b.kusts[target]; isKust {
		b.g.edge(b.g.node(DepBuild, target), buildID, EdgeReads, field)
		return
	}
	if _, ok := b.tree[target]; !ok {
		b.g.incompletef("build %s: %s entry %q names nothing in the tree", dir, field, entry)
		return
	}
	b.g.edge(b.g.node(DepFile, target), buildID, EdgeReads, field)
}

// render builds one directory once and adds what it produces. It is called for every render
// root and again for any directory a deployer applies directly, which Flux and Argo CD build
// on its own even when another kustomization includes it.
func (b *depBuilder) render(dir string) []string {
	if ids, done := b.rendered[dir]; done {
		return ids
	}
	b.rendered[dir] = nil
	objects, err := renderRoot(b.files, dir)
	if err != nil {
		b.g.incompletef("build %s fails: %v", dir, err)
		return nil
	}
	var attribution map[chainKey]*RenderedOverrides
	if len(b.dye.replace) > 0 {
		dyed, dyeErr := renderRootWith(b.files, dir, b.dye.replace)
		attribution = attributeRoot(objects, dyed, dyeErr, b.dye)
	}
	buildID := b.g.node(DepBuild, dir)
	ids := make([]string, 0, len(objects))
	for _, ro := range objects {
		o := ro.Object
		id := b.g.node(DepRendered, fmt.Sprintf("%s|%s|%s|%s", dir, o.GetKind(), o.GetNamespace(), o.GetName()))
		ids = append(ids, id)
		b.objects[id] = o
		b.g.edge(buildID, id, EdgeProduces, "")
		switch {
		case ro.OriginPath != "":
			b.g.edge(b.originNode(ro), id, EdgeProduces, "origin")
		case ro.GeneratedIn != "":
			b.g.edge(b.g.node(DepBuild, slashDir(ro.GeneratedIn)), id, EdgeProduces, "configMapGenerator")
		}
		for _, t := range ro.TransformedBy {
			b.g.edge(b.g.node(DepBuild, slashDir(t.ConfiguredIn)), id, EdgeMayInfluence, t.Kind)
		}
		b.addAttribution(id, attribution[renderedKey(ro)])
	}
	b.rendered[dir] = ids
	return ids
}

// originNode finds the source document an object came from: the one document of its origin file
// whose kind matches and whose name the rendered name contains (a prefix or suffix transformer
// renames). It falls back to the file, which is the conservative answer.
func (b *depBuilder) originNode(ro renderedObject) string {
	var match string
	for _, d := range b.docs {
		if d.file != ro.OriginPath || d.obj.GetKind() != ro.Object.GetKind() {
			continue
		}
		if d.obj.GetName() == ro.Object.GetName() {
			return d.id
		}
		if d.obj.GetName() != "" && strings.Contains(ro.Object.GetName(), d.obj.GetName()) {
			match = d.id
		}
	}
	if match != "" {
		return match
	}
	return b.g.node(DepFile, ro.OriginPath)
}

// addAttribution draws the dye's answer: which images: or replicas: entry supplies a value.
func (b *depBuilder) addAttribution(id string, rd *RenderedOverrides) {
	if rd == nil {
		return
	}
	slots := depKeys(rd.Images)
	for _, slot := range slots {
		img := rd.Images[slot]
		for field, entry := range map[string]*ImageOverride{"name": img.Name, "tag": img.Tag, "digest": img.Digest} {
			if entry != nil {
				b.g.edge(b.g.node(DepBuild, slashDir(entry.Source)), id, EdgeSupplies,
					fmt.Sprintf("images[%d] %s of %s", entry.Index, field, slot))
			}
		}
	}
	if rd.Replicas != nil && rd.Replicas.Entry != nil {
		b.g.edge(b.g.node(DepBuild, slashDir(rd.Replicas.Entry.Source)), id, EdgeSupplies,
			fmt.Sprintf("replicas[%d]", rd.Replicas.Entry.Index))
	}
}

// ---------------------------------------------------------------------------------------------
// Local Helm charts: their templates read cluster state the tree cannot hold.

var (
	helmLookup      = regexp.MustCompile(`\blookup\s+"`)
	helmAPIVersions = regexp.MustCompile(`\.Capabilities\.APIVersions`)
	helmKubeVersion = regexp.MustCompile(`\.Capabilities\.KubeVersion`)
)

// clusterStateUses maps a template construct to the cluster state it reads at render time.
func clusterStateUses() []struct {
	pattern *regexp.Regexp
	reads   string
} {
	return []struct {
		pattern *regexp.Regexp
		reads   string
	}{
		{helmLookup, "live objects (Helm lookup)"},
		{helmAPIVersions, "served API versions"},
		{helmKubeVersion, "Kubernetes version"},
	}
}

func (b *depBuilder) addCharts() {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		if path.Base(p) != "Chart.yaml" {
			continue
		}
		dir := slashDir(p)
		chartID := b.g.node(DepChart, dir)
		for _, g := range b.files {
			q := filepathToSlash(g.Path)
			if !strings.HasPrefix(q, dir+"/") {
				continue
			}
			b.g.edge(b.g.node(DepFile, q), chartID, EdgeReads, "chart file")
			if !strings.Contains(q, "/templates/") {
				continue
			}
			for _, use := range clusterStateUses() {
				if use.pattern.Match(g.Content) {
					b.g.edge(b.g.node(DepCluster, use.reads), chartID, EdgeReads, q)
				}
			}
		}
		b.depsOfChart(dir, chartID)
	}
}

// depsOfChart records a chart's dependencies: fetched from a repository at build time.
func (b *depBuilder) depsOfChart(dir, chartID string) {
	var chart struct {
		Dependencies []struct {
			Name, Version, Repository string
		} `json:"dependencies"`
	}
	if err := yaml.Unmarshal(b.tree[dir+"/Chart.yaml"], &chart); err != nil {
		return
	}
	for _, d := range chart.Dependencies {
		ext := b.g.node(DepExternal, "helm:"+d.Repository+"/"+d.Name+"@"+d.Version)
		b.g.edge(ext, chartID, EdgeReads, "Chart.yaml dependencies")
	}
}

// ---------------------------------------------------------------------------------------------
// Deployers: the Flux and Argo CD objects that consume the tree.

const (
	groupFluxKustomize = "kustomize.toolkit.fluxcd.io"
	groupFluxSource    = "source.toolkit.fluxcd.io"
	groupFluxImage     = "image.toolkit.fluxcd.io"
	groupFluxOperator  = "fluxcd.controlplane.io"
	groupArgo          = "argoproj.io"
)

func (b *depBuilder) addDeployers() {
	byKind := map[string]func(depDoc){
		groupFluxKustomize + "/Kustomization": b.fluxKustomization,
		fluxHelmGroup + "/HelmRelease":        b.fluxHelmRelease,
		groupFluxSource + "/*":                b.fluxSource,
		groupFluxImage + "/*":                 b.fluxImage,
		groupFluxOperator + "/*":              b.fluxOperator,
		groupArgo + "/Application":            func(d depDoc) { b.argoApplication(d.obj.Object, b.deployer(d)) },
		groupArgo + "/ApplicationSet":         b.argoApplicationSet,
		"external-secrets.io/ExternalSecret":  b.materialisedSecret,
		"bitnami.com/SealedSecret":            b.materialisedSecret,
	}
	for _, d := range b.docs {
		b.near = d.file
		group := groupOf(d.obj.GetAPIVersion())
		if read, ok := byKind[group+"/"+d.obj.GetKind()]; ok {
			read(d)
		} else if read, ok := byKind[group+"/*"]; ok {
			read(d)
		}
	}
}

func (b *depBuilder) deployer(d depDoc) string {
	id := b.g.node(DepDeployer, strings.TrimPrefix(d.id, string(DepDocument)+":"))
	b.g.edge(d.id, id, EdgeProduces, "declares")
	return id
}

// isSelf reports whether a Git URL addresses this tree.
func (b *depBuilder) isSelf(url string) bool {
	for _, s := range b.opts.SelfURLs {
		if strings.TrimSuffix(url, ".git") == strings.TrimSuffix(s, ".git") {
			return true
		}
	}
	return false
}

// objectRef resolves a reference to a ConfigMap, Secret or other object: to the document or
// rendered object that holds it when the tree has one, or to a cluster node when it does not.
// The tree holding it does not prove the cluster object is that one; it proves only that Git
// can supply it, and the evidence says so.
func (b *depBuilder) objectRef(kind, namespace, name string) (string, bool) {
	var best string
	bestScore := -1
	for id, obj := range b.objects {
		if obj.GetKind() != kind || obj.GetName() != name {
			continue
		}
		if namespace != "" && obj.GetNamespace() != "" && obj.GetNamespace() != namespace {
			continue
		}
		score := sharedDirDepth(b.near, b.fileOf(id))
		if score > bestScore || (score == bestScore && id < best) {
			best, bestScore = id, score
		}
	}
	if best != "" {
		return best, true
	}
	if namespace == "" {
		namespace = "<deployer namespace>"
	}
	return b.g.node(DepCluster, fmt.Sprintf("%s/%s/%s", kind, namespace, name)), false
}

// fileOf is the file a document or rendered object comes from: the document's own file, or for a
// rendered object the directory that was built.
func (b *depBuilder) fileOf(id string) string {
	_, key, _ := strings.Cut(id, ":")
	if strings.HasPrefix(id, string(DepRendered)+":") {
		root, _, _ := strings.Cut(key, "|")
		return root + "/"
	}
	file, _, _ := strings.Cut(key, "#")
	return file
}

// sharedDirDepth counts the leading directories two paths share.
func sharedDirDepth(a, b string) int {
	as, bs := strings.Split(slashDir(a), "/"), strings.Split(slashDir(b), "/")
	n := 0
	for n < len(as) && n < len(bs) && as[n] == bs[n] {
		n++
	}
	return n
}

func nested(obj map[string]any, fields ...string) map[string]any {
	m, _, _ := unstructured.NestedMap(obj, fields...)
	return m
}

func nestedStr(obj map[string]any, fields ...string) string {
	s, _, _ := unstructured.NestedString(obj, fields...)
	return s
}

func nestedList(obj map[string]any, fields ...string) []map[string]any {
	raw, _, _ := unstructured.NestedSlice(obj, fields...)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// clusterRef draws a reference a deployer reads from the cluster, like a secretRef.
func (b *depBuilder) clusterRef(deployer, kind, namespace, name, field string) {
	if name == "" {
		return
	}
	ref, inTree := b.objectRef(kind, namespace, name)
	b.g.edge(ref, deployer, EdgeReads, field+refNote(inTree))
}

func refNote(inTree bool) string {
	if inTree {
		return " (held in the tree)"
	}
	return " (not in the tree)"
}

// materialisedSecret: an ExternalSecret or a SealedSecret is committed intent for a Secret whose
// data the tree does not hold. The Secret exists only on the cluster; its values come from a
// secret store, or from a controller's private key.
func (b *depBuilder) materialisedSecret(d depDoc) {
	spec := nested(d.obj.Object, "spec")
	name := nestedStr(spec, "target", "name")
	if name == "" {
		name = nestedStr(spec, "template", "metadata", "name")
	}
	if name == "" {
		name = d.obj.GetName()
	}
	secret := b.g.node(DepCluster, fmt.Sprintf("Secret/%s/%s", d.obj.GetNamespace(), name))
	b.g.edge(d.id, secret, EdgeProduces, d.obj.GetKind()+" (materialised on the cluster)")
	store := "sealed-secrets controller key"
	if d.obj.GetKind() == "ExternalSecret" {
		ref := nested(spec, "secretStoreRef")
		store = "secret store " + nestedStr(ref, "kind") + "/" + nestedStr(ref, "name")
	}
	b.g.edge(b.g.node(DepExternal, store), secret, EdgeSupplies, "Secret data")
}

// fluxKustomization: a Flux Kustomization builds spec.path of its source, then substitutes,
// decrypts and applies the result, possibly to another cluster.
func (b *depBuilder) fluxKustomization(d depDoc) {
	dep := b.deployer(d)
	spec := nested(d.obj.Object, "spec")
	ns := d.obj.GetNamespace()
	srcKind := nestedStr(spec, "sourceRef", "kind")
	srcName := nestedStr(spec, "sourceRef", "name")
	srcNS := nestedStr(spec, "sourceRef", "namespace")
	if srcNS == "" {
		srcNS = ns
	}
	src, inTree := b.objectRef(srcKind, srcNS, srcName)
	b.g.edge(src, dep, EdgeReads, "spec.sourceRef"+refNote(inTree))

	outputs := []string(nil)
	if b.sourceIsSelf(srcKind, srcNS, srcName) {
		outputs = b.applyFluxPath(dep, strings.TrimPrefix(path.Clean(nestedStr(spec, "path")), "/"))
	} else {
		b.g.incompletef("%s: source %s/%s is not bound to this tree", dep, srcKind, srcName)
		b.g.edge(dep, b.g.node(DepExpanded, strings.TrimPrefix(dep, "deployer:")), EdgeProduces, "out-of-tree source")
	}

	b.fluxSubstitution(dep, spec, ns, outputs)
	b.fluxDecryption(dep, spec, ns, outputs)
	b.remoteCluster(dep, spec, ns)
	b.fluxTransforms(dep, spec, outputs)
}

// fluxSubstitution draws the post-build substitution sources of a Flux Kustomization.
func (b *depBuilder) fluxSubstitution(dep string, spec map[string]any, ns string, outputs []string) {
	inline := nested(spec, "postBuild", "substitute")
	notInline := func(v string) bool { _, ok := inline[v]; return !ok }
	for i, ref := range nestedList(spec, "postBuild", "substituteFrom") {
		from, _ := b.objectRef(nestedStr(ref, "kind"), ns, nestedStr(ref, "name"))
		_, inTree := b.objects[from]
		field := fmt.Sprintf("spec.postBuild.substituteFrom[%d]", i)
		if opt, _, _ := unstructured.NestedBool(ref, "optional"); opt {
			field += " optional"
		}
		b.g.edge(from, dep, EdgeReads, field+refNote(inTree))
		b.substitutionEdges(from, outputs, field, notInline)
	}
	if len(inline) > 0 {
		b.substitutionEdges(dep, outputs, "spec.postBuild.substitute", func(v string) bool { return !notInline(v) })
	}
}

// fluxDecryption draws the SOPS key onto every encrypted output.
func (b *depBuilder) fluxDecryption(dep string, spec map[string]any, ns string, outputs []string) {
	if name := nestedStr(spec, "decryption", "secretRef", "name"); name != "" {
		key, inTree := b.objectRef("Secret", ns, name)
		b.g.edge(key, dep, EdgeReads, "spec.decryption.secretRef"+refNote(inTree))
		for _, o := range outputs {
			if _, encrypted := b.objects[o].Object["sops"]; encrypted {
				b.g.edge(key, o, EdgeSupplies, "SOPS decryption key")
			}
		}
	}
}

// fluxTransforms draws the transforms a Flux Kustomization applies on top of the build.
func (b *depBuilder) fluxTransforms(dep string, spec map[string]any, outputs []string) {
	for _, field := range []string{"patches", "images", "components", "commonMetadata", "namePrefix", "nameSuffix"} {
		if _, found := spec[field]; found {
			for _, o := range outputs {
				b.g.edge(dep, o, EdgeMayInfluence, "spec."+field)
			}
		}
	}
	if tn := nestedStr(spec, "targetNamespace"); tn != "" {
		for _, o := range outputs {
			b.g.edge(dep, o, EdgeSupplies, "spec.targetNamespace "+tn)
		}
	}
}

// remoteCluster records a deployer that applies to another cluster: the kubeconfig decides the
// deployment context of everything it applies.
func (b *depBuilder) remoteCluster(dep string, spec map[string]any, ns string) {
	if name := nestedStr(spec, "kubeConfig", "secretRef", "name"); name != "" {
		b.clusterRef(dep, "Secret", ns, name, "spec.kubeConfig.secretRef (deployment context)")
	}
	if name := nestedStr(spec, "kubeConfig", "configMapRef", "name"); name != "" {
		b.clusterRef(dep, "ConfigMap", ns, name, "spec.kubeConfig.configMapRef (deployment context)")
	}
}

// sourceIsSelf reports whether a Flux source object addresses this tree.
func (b *depBuilder) sourceIsSelf(kind, namespace, name string) bool {
	if kind != "GitRepository" {
		return false
	}
	ref, inTree := b.objectRef(kind, namespace, name)
	if !inTree {
		return false
	}
	return b.isSelf(nestedStr(b.objects[ref].Object, "spec", "url"))
}

// applyFluxPath draws what a Flux Kustomization applies from dir: the build of dir when it holds
// a kustomization, or else what kustomize-controller generates, every YAML file under dir plus
// the build of every top-level kustomization below it.
func (b *depBuilder) applyFluxPath(dep, dir string) []string {
	if dir == "" || dir == "." {
		dir = "."
	}
	if _, ok := b.kusts[dir]; ok {
		return b.applyBuild(dep, dir, "spec.path")
	}
	if !b.dirExists(dir) {
		b.g.incompletef("%s: spec.path %q is not in the tree", dep, dir)
		return nil
	}
	var outputs []string
	for _, sub := range b.topKustomizationsUnder(dir) {
		outputs = append(outputs, b.applyBuild(dep, sub, "spec.path (generated kustomization)")...)
	}
	for _, d := range b.docs {
		if !under(d.file, dir) || b.coveredByKustomization(d.file, dir) {
			continue
		}
		b.g.edge(d.id, dep, EdgeApplies, "spec.path (generated kustomization)")
		outputs = append(outputs, d.id)
	}
	return outputs
}

func (b *depBuilder) applyBuild(dep, dir, field string) []string {
	outputs := b.render(dir)
	b.g.edge(b.g.node(DepBuild, dir), dep, EdgeControlsDiscovery, field)
	for _, o := range outputs {
		b.g.edge(o, dep, EdgeApplies, field)
	}
	return outputs
}

func under(file, dir string) bool {
	return dir == "." || strings.HasPrefix(file, dir+"/")
}

func (b *depBuilder) dirExists(dir string) bool {
	for p := range b.tree {
		if under(p, dir) {
			return true
		}
	}
	return false
}

// topKustomizationsUnder lists the kustomization directories under dir that no other
// kustomization directory under dir contains.
func (b *depBuilder) topKustomizationsUnder(dir string) []string {
	var out []string
	for _, k := range depKeys(b.kusts) {
		if k == dir || !under(k, dir) {
			continue
		}
		nestedInAnother := false
		for _, other := range out {
			if under(k, other) {
				nestedInAnother = true
			}
		}
		if !nestedInAnother {
			out = append(out, k)
		}
	}
	return out
}

func (b *depBuilder) coveredByKustomization(file, dir string) bool {
	for k := range b.kusts {
		if k != dir && under(k, dir) && under(file, k) {
			return true
		}
	}
	return false
}

// tokenPattern is a Flux post-build variable: ${var}, with an optional default.
var tokenPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:?[-=][^}]*)?\}`)

// substitutionEdges draws a substitution source onto every output carrying a token it may
// supply. Flux substitutes only tokens, so an output without one is unaffected whatever the source
// holds. An inline variable overrides every substituteFrom source (kustomize-controller's
// pkg/kustomize/kustomize_varsub.go), so a source never supplies a variable set inline; beyond
// that, which source holds which variable is cluster state, so each may supply every other token.
func (b *depBuilder) substitutionEdges(from string, outputs []string, field string, supplies func(string) bool) {
	const key = "kustomize.toolkit.fluxcd.io/substitute"
	for _, o := range outputs {
		obj := b.objects[o]
		if obj.GetAnnotations()[key] == "disabled" || obj.GetLabels()[key] == "disabled" {
			continue
		}
		raw, err := yaml.Marshal(obj.Object)
		if err != nil {
			continue
		}
		var vars []string
		for _, v := range tokenNames(raw) {
			if supplies(v) {
				vars = append(vars, "${"+v+"}")
			}
		}
		if len(vars) > 0 {
			b.g.edge(from, o, EdgeSupplies, field+" "+strings.Join(vars, ","))
		}
	}
}

func tokenNames(raw []byte) []string {
	set := map[string]struct{}{}
	for _, m := range tokenPattern.FindAllSubmatch(raw, -1) {
		set[string(m[1])] = struct{}{}
	}
	return depKeys(set)
}

// fluxHelmRelease: a HelmRelease renders a chart from a source with values merged from inline
// values and valuesFrom references, then applies the release.
func (b *depBuilder) fluxHelmRelease(d depDoc) {
	dep := b.deployer(d)
	spec := nested(d.obj.Object, "spec")
	ns := d.obj.GetNamespace()
	release := b.g.node(DepExpanded, strings.TrimPrefix(dep, "deployer:"))
	b.g.edge(dep, release, EdgeProduces, "chart render")
	if kind := nestedStr(spec, "chartRef", "kind"); kind != "" {
		ref, inTree := b.objectRef(kind, nestedStr(spec, "chartRef", "namespace"), nestedStr(spec, "chartRef", "name"))
		b.g.edge(ref, dep, EdgeReads, "spec.chartRef"+refNote(inTree))
	}
	if chart := nested(spec, "chart", "spec"); chart != nil {
		srcKind := nestedStr(chart, "sourceRef", "kind")
		srcNS := nestedStr(chart, "sourceRef", "namespace")
		ref, inTree := b.objectRef(srcKind, srcNS, nestedStr(chart, "sourceRef", "name"))
		b.g.edge(ref, dep, EdgeReads, "spec.chart.spec.sourceRef"+refNote(inTree))
		if b.sourceIsSelf(srcKind, srcNS, nestedStr(chart, "sourceRef", "name")) {
			dir := strings.TrimPrefix(path.Clean(nestedStr(chart, "chart")), "/")
			if _, ok := b.g.Nodes["chart:"+dir]; ok {
				b.g.edge("chart:"+dir, dep, EdgeReads, "spec.chart.spec.chart")
			}
		}
		if version := nestedStr(chart, "version"); strings.ContainsAny(version, "<>~^*x") {
			b.g.edge(b.g.node(DepExternal, "chart version range "+version), dep, EdgeReads,
				"spec.chart.spec.version resolves against the repository at reconcile time")
		}
	}
	if _, inline := spec["values"]; inline {
		b.g.edge(dep, release, EdgeSupplies, "spec.values")
	}
	for i, ref := range nestedList(spec, "valuesFrom") {
		from, inTree := b.objectRef(nestedStr(ref, "kind"), ns, nestedStr(ref, "name"))
		field := fmt.Sprintf("spec.valuesFrom[%d]", i)
		if tp := nestedStr(ref, "targetPath"); tp != "" {
			field += " targetPath " + tp
		}
		if opt, _, _ := unstructured.NestedBool(ref, "optional"); opt {
			field += " optional"
		}
		b.g.edge(from, release, EdgeSupplies, field+refNote(inTree))
	}
	if _, found := spec["postRenderers"]; found {
		b.g.edge(dep, release, EdgeMayInfluence, "spec.postRenderers")
	}
	b.remoteCluster(dep, spec, ns)
}

// fluxSource: a source object reads a URL and maybe a credential.
func (b *depBuilder) fluxSource(d depDoc) {
	spec := nested(d.obj.Object, "spec")
	url := nestedStr(spec, "url")
	if url != "" && !b.isSelf(url) {
		b.g.edge(b.g.node(DepExternal, url), d.id, EdgeReads, "spec.url")
	}
	if semver := nestedStr(spec, "ref", "semver"); semver != "" {
		b.g.edge(b.g.node(DepExternal, url+" semver "+semver), d.id, EdgeReads,
			"spec.ref.semver resolves against the registry at reconcile time")
	}
	if name := nestedStr(spec, "secretRef", "name"); name != "" {
		ref, inTree := b.objectRef("Secret", d.obj.GetNamespace(), name)
		b.g.edge(ref, d.id, EdgeReads, "spec.secretRef"+refNote(inTree))
	}
}

// imagePolicyMarker is the setter comment Flux image automation rewrites.
var imagePolicyMarker = regexp.MustCompile(`\{"\$imagepolicy":\s*"([^"]+)"\}`)

// fluxImage: image automation reads a registry and WRITES the tree. An ImagePolicy supplies the
// lines that carry its marker; an ImageUpdateAutomation writes files under its update path.
func (b *depBuilder) fluxImage(d depDoc) {
	spec := nested(d.obj.Object, "spec")
	ns := d.obj.GetNamespace()
	switch d.obj.GetKind() {
	case "ImageRepository":
		if image := nestedStr(spec, "image"); image != "" {
			b.g.edge(b.g.node(DepExternal, "registry "+image), d.id, EdgeReads, "spec.image (tags at scan time)")
		}
		if name := nestedStr(spec, "secretRef", "name"); name != "" {
			ref, inTree := b.objectRef("Secret", ns, name)
			b.g.edge(ref, d.id, EdgeReads, "spec.secretRef"+refNote(inTree))
		}
	case "ImagePolicy":
		b.imagePolicy(d, spec, ns)
	case "ImageUpdateAutomation":
		dep := b.deployer(d)
		dir := strings.TrimPrefix(path.Clean(nestedStr(spec, "update", "path")), "/")
		for _, f := range b.files {
			p := filepathToSlash(f.Path)
			if under(p, dir) && imagePolicyMarker.Match(f.Content) {
				b.g.edge(dep, b.g.node(DepFile, p), EdgeWrites, "spec.update.path "+dir)
			}
		}
	}
}

// imagePolicy: a policy supplies every line that carries its marker.
func (b *depBuilder) imagePolicy(d depDoc, spec map[string]any, ns string) {
	ref, inTree := b.objectRef("ImageRepository", ns, nestedStr(spec, "imageRepositoryRef", "name"))
	b.g.edge(ref, d.id, EdgeReads, "spec.imageRepositoryRef"+refNote(inTree))
	key := ns + ":" + d.obj.GetName()
	for _, f := range b.files {
		for _, m := range imagePolicyMarker.FindAllSubmatch(f.Content, -1) {
			if string(m[1]) == key || strings.HasPrefix(string(m[1]), key+":") {
				b.g.edge(d.id, b.g.node(DepFile, filepathToSlash(f.Path)), EdgeSupplies, "$imagepolicy "+string(m[1]))
			}
		}
	}
}

// fluxOperator: a ResourceSet expands templates over inputs, inline or from providers that read
// outside the tree.
func (b *depBuilder) fluxOperator(d depDoc) {
	spec := nested(d.obj.Object, "spec")
	switch d.obj.GetKind() {
	case "ResourceSet":
		dep := b.deployer(d)
		out := b.g.node(DepExpanded, strings.TrimPrefix(dep, "deployer:"))
		b.g.edge(dep, out, EdgeProduces, "spec.resources x spec.inputs")
		for i, ref := range nestedList(spec, "inputsFrom") {
			from, inTree := b.objectRef(nestedStr(ref, "kind"), d.obj.GetNamespace(), nestedStr(ref, "name"))
			b.g.edge(from, out, EdgeSupplies, fmt.Sprintf("spec.inputsFrom[%d]", i)+refNote(inTree))
		}
	case "ResourceSetInputProvider":
		if url := nestedStr(spec, "url"); url != "" {
			b.g.edge(b.g.node(DepExternal, nestedStr(spec, "type")+" "+url), d.id, EdgeReads, "spec.url")
			b.g.incompletef("%s reads its inputs from %s: the input set is not in the tree", d.id, url)
		}
		if name := nestedStr(spec, "secretRef", "name"); name != "" {
			ref, inTree := b.objectRef("Secret", d.obj.GetNamespace(), name)
			b.g.edge(ref, d.id, EdgeReads, "spec.secretRef"+refNote(inTree))
		}
	}
}

// argoBuildEnv is the Argo CD build environment: variables the repo server sets per
// Application, two of them read from the destination cluster.
var argoBuildEnv = regexp.MustCompile(`\$\{?(ARGOCD_[A-Z_]+|KUBE_VERSION|KUBE_API_VERSIONS)\b`)

// argoApplication: an Application renders one or more sources and applies the result to its
// destination. app is the Application object, or the template an ApplicationSet stamps.
func (b *depBuilder) argoApplication(app map[string]any, dep string) {
	spec := nested(app, "spec")
	sources := nestedList(spec, "sources")
	if src := nested(spec, "source"); src != nil {
		sources = append([]map[string]any{src}, sources...)
	}
	refs := map[string]string{}
	for _, src := range sources {
		if ref := nestedStr(src, "ref"); ref != "" {
			refs[ref] = nestedStr(src, "repoURL")
		}
	}
	for i, src := range sources {
		b.argoSource(dep, src, refs, fmt.Sprintf("source[%d]", i))
	}
	b.argoDestination(dep, nested(spec, "destination"))
	raw, _ := yaml.Marshal(spec)
	for _, m := range dedupeSorted(sortedMatches(argoBuildEnv, raw)) {
		switch m {
		case "KUBE_VERSION":
			b.g.edge(b.g.node(DepCluster, "Kubernetes version"), dep, EdgeSupplies, "$KUBE_VERSION of the destination")
		case "KUBE_API_VERSIONS":
			b.g.edge(
				b.g.node(DepCluster, "served API versions"),
				dep,
				EdgeSupplies,
				"$KUBE_API_VERSIONS of the destination",
			)
		default:
			b.g.edge(dep, dep, EdgeSupplies, "$"+m+" (build environment)")
		}
	}
}

func sortedMatches(re *regexp.Regexp, raw []byte) []string {
	var out []string
	for _, m := range re.FindAllSubmatch(raw, -1) {
		out = append(out, string(m[1]))
	}
	sort.Strings(out)
	return out
}

func (b *depBuilder) argoSource(dep string, src map[string]any, refs map[string]string, field string) {
	repo := nestedStr(src, "repoURL")
	if chart := nestedStr(src, "chart"); chart != "" {
		ext := b.g.node(DepExternal, "helm:"+repo+"/"+chart+"@"+nestedStr(src, "targetRevision"))
		b.g.edge(ext, dep, EdgeReads, field+".chart")
		b.expandedOf(dep, field+" chart render")
	}
	if nestedStr(src, "ref") != "" && nestedStr(src, "path") == "" {
		return // a values-only source: read through $ref by the others
	}
	srcPath := nestedStr(src, "path")
	if srcPath != "" {
		switch {
		case strings.Contains(srcPath, "{{"):
			// an ApplicationSet template: argoApplicationSet resolves the path per generated app
		case !b.isSelf(repo):
			b.g.edge(b.g.node(DepExternal, repo+"//"+srcPath), dep, EdgeReads, field+".path")
		default:
			b.argoPath(dep, path.Clean(srcPath), src, field)
		}
	}
	for i, vf := range nestedStringList(src, "helm", "valueFiles") {
		b.argoValueFile(dep, vf, srcPath, refs, fmt.Sprintf("%s.helm.valueFiles[%d]", field, i))
	}
	for _, f := range []string{"values", "valuesObject", "parameters"} {
		if _, found := nested(src, "helm")[f]; found {
			b.g.edge(dep, dep, EdgeSupplies, field+".helm."+f)
		}
	}
	if plugin := nested(src, "plugin"); plugin != nil {
		b.g.edge(
			b.g.node(DepExternal, "config management plugin "+nestedStr(plugin, "name")),
			dep,
			EdgeReads,
			field+".plugin",
		)
		b.g.incompletef("%s renders through a config management plugin: its inputs are unknown", dep)
	}
}

func nestedStringList(obj map[string]any, fields ...string) []string {
	out, _, _ := unstructured.NestedStringSlice(obj, fields...)
	return out
}

func (b *depBuilder) argoValueFile(dep, entry, srcPath string, refs map[string]string, field string) {
	if strings.HasPrefix(entry, "$") {
		name, rest, _ := strings.Cut(strings.TrimPrefix(entry, "$"), "/")
		if repo, ok := refs[name]; !ok || !b.isSelf(repo) {
			b.g.edge(b.g.node(DepExternal, refs[name]+"//"+rest), dep, EdgeReads, field)
			return
		}
		entry = rest
	} else if srcPath != "" {
		entry = path.Join(srcPath, entry)
	}
	p := path.Clean(entry)
	if _, ok := b.tree[p]; !ok {
		b.g.incompletef("%s: %s %q is not in the tree", dep, field, entry)
		return
	}
	b.g.edge(b.g.node(DepFile, p), dep, EdgeSupplies, field)
}

// argoPath draws what an Application applies from a path of this tree: a kustomize build, a
// chart, or a plain directory.
func (b *depBuilder) argoPath(dep, dir string, src map[string]any, field string) {
	if _, ok := b.kusts[dir]; ok {
		b.applyBuild(dep, dir, field+".path")
		return
	}
	if _, ok := b.g.Nodes["chart:"+dir]; ok {
		b.g.edge("chart:"+dir, dep, EdgeReads, field+".path")
		b.expandedOf(dep, field+" chart render")
		return
	}
	if !b.dirExists(dir) {
		b.g.incompletef("%s: %s.path %q is not in the tree", dep, field, dir)
		return
	}
	recurse, _, _ := unstructured.NestedBool(src, "directory", "recurse")
	include := nestedStr(src, "directory", "include")
	exclude := nestedStr(src, "directory", "exclude")
	b.g.edge(b.g.node(DepFile, dir+"/"), dep, EdgeControlsDiscovery, field+" directory membership")
	for _, d := range b.docs {
		if !under(d.file, dir) {
			continue
		}
		rel := strings.TrimPrefix(d.file, dir+"/")
		if !recurse && strings.Contains(rel, "/") {
			continue
		}
		if !argoGlob(include, rel, true) || argoGlob(exclude, rel, false) {
			continue
		}
		b.g.edge(d.id, dep, EdgeApplies, field+".path directory")
	}
}

// expandedOf draws the edge to what a deployer materialises with no file. An ApplicationSet
// template is already such a node, and is its own output.
func (b *depBuilder) expandedOf(dep, evidence string) {
	if b.g.Nodes[dep] == DepExpanded {
		return
	}
	b.g.edge(dep, b.g.node(DepExpanded, strings.TrimPrefix(dep, string(DepDeployer)+":")), EdgeProduces, evidence)
}

// argoGlob matches Argo CD's directory include/exclude: one glob or {a,b} alternatives, on the
// base name when the pattern has no slash.
func argoGlob(pattern, rel string, empty bool) bool {
	if pattern == "" {
		return empty
	}
	alts := []string{pattern}
	if strings.HasPrefix(pattern, "{") && strings.HasSuffix(pattern, "}") {
		alts = strings.Split(strings.Trim(pattern, "{}"), ",")
	}
	for _, alt := range alts {
		target := rel
		if !strings.Contains(alt, "/") {
			target = path.Base(rel)
		}
		if ok, _ := path.Match(alt, target); ok {
			return true
		}
	}
	return false
}

// argoDestination: a destination named by cluster name or a remote server is resolved through
// an Argo CD cluster Secret, which is often registered at bootstrap and never committed.
func (b *depBuilder) argoDestination(dep string, dest map[string]any) {
	server := nestedStr(dest, "server")
	name := nestedStr(dest, "name")
	if strings.Contains(server+name, "{{") {
		return // resolved per generated Application
	}
	if name == "in-cluster" || server == "https://kubernetes.default.svc" || (name == "" && server == "") {
		return
	}
	if secret := b.clusterSecret(name, server); secret != "" {
		b.g.edge(secret, dep, EdgeReads, "spec.destination (cluster Secret held in the tree)")
		return
	}
	b.g.edge(b.g.node(DepCluster, "Argo CD cluster "+name+server), dep, EdgeReads,
		"spec.destination (deployment context; cluster Secret not in the tree)")
}

// clusterSecret finds an Argo CD cluster Secret in the tree by name or server.
func (b *depBuilder) clusterSecret(name, server string) string {
	for _, d := range b.docs {
		if d.obj.GetKind() != "Secret" || d.obj.GetLabels()["argocd.argoproj.io/secret-type"] != "cluster" {
			continue
		}
		data := nested(d.obj.Object, "stringData")
		if (name != "" && nestedStr(data, "name") == name) || (server != "" && nestedStr(data, "server") == server) {
			return d.id
		}
	}
	return ""
}

// argoApplicationSet: generators decide which Applications exist; each one is a deployer with
// no home file. Git directory generators are resolved against the tree, so "creating a folder
// deploys an app" becomes a controls-discovery edge.
func (b *depBuilder) argoApplicationSet(d depDoc) {
	dep := b.deployer(d)
	apps := b.g.node(DepExpanded, strings.TrimPrefix(dep, "deployer:"))
	b.g.edge(dep, apps, EdgeProduces, "generated Applications")
	template := nested(d.obj.Object, "spec", "template")
	b.argoGenerators(dep, apps, template, nestedList(d.obj.Object, "spec", "generators"), "spec.generators")
	b.argoApplication(template, apps)
}

func (b *depBuilder) argoGenerators(
	dep, apps string, template map[string]any, gens []map[string]any, field string,
) {
	for i, gen := range gens {
		f := fmt.Sprintf("%s[%d]", field, i)
		for kind, raw := range gen {
			body, _ := raw.(map[string]any)
			switch kind {
			case "git":
				b.argoGitGenerator(apps, template, body, f+".git")
			case "clusters":
				b.argoClusterGenerator(dep, apps, template, body, f+".clusters")
			case "matrix", "merge":
				b.argoGenerators(dep, apps, template, nestedList(body, "generators"), f+"."+kind+".generators")
			case "list":
				b.g.edge(dep, apps, EdgeSupplies, f+".list")
			case "pullRequest", "scmProvider", "plugin", "clusterDecisionResource":
				b.g.edge(b.g.node(DepExternal, "ApplicationSet "+kind+" generator"), apps, EdgeSupplies, f+"."+kind)
				b.g.incompletef("%s: %s.%s reads its input set outside the tree", dep, f, kind)
			}
		}
	}
}

func (b *depBuilder) argoGitGenerator(apps string, template, gen map[string]any, field string) {
	if !b.isSelf(nestedStr(gen, "repoURL")) {
		b.g.edge(b.g.node(DepExternal, nestedStr(gen, "repoURL")), apps, EdgeSupplies, field)
		return
	}
	var include, exclude []string
	for _, dir := range nestedList(gen, "directories") {
		if ex, _, _ := unstructured.NestedBool(dir, "exclude"); ex {
			exclude = append(exclude, nestedStr(dir, "path"))
		} else {
			include = append(include, nestedStr(dir, "path"))
		}
	}
	for _, dir := range b.allDirs() {
		if !matchesAny(include, dir) || matchesAny(exclude, dir) {
			continue
		}
		app := b.g.node(DepDeployer, fmt.Sprintf("%s[%s]", strings.TrimPrefix(apps, "expanded:"), dir))
		b.g.edge(apps, app, EdgeProduces, field+".directories "+dir)
		b.g.edge(
			b.g.node(DepFile, dir+"/"),
			app,
			EdgeControlsDiscovery,
			field+".directories (the directory existing creates the app)",
		)
		if nestedStr(template, "spec", "source", "path") == "{{.path.path}}" ||
			nestedStr(template, "spec", "source", "path") == "{{path}}" {
			b.argoPath(app, dir, nested(template, "spec", "source"), "template.spec.source")
		}
	}
	for _, file := range nestedList(gen, "files") {
		pattern := nestedStr(file, "path")
		for _, p := range depKeys(b.tree) {
			if ok, _ := path.Match(pattern, p); ok {
				b.g.edge(
					b.g.node(DepFile, p),
					apps,
					EdgeSupplies,
					field+".files "+pattern+" (one Application per file)",
				)
			}
		}
	}
}

// clusterMetaPattern is a cluster generator template reading a cluster Secret's metadata.
var clusterMetaPattern = regexp.MustCompile(`\.metadata\.(labels|annotations)(?:\.([A-Za-z0-9_-]+)|\s+"([^"]+)")`)

// clusterMetadataReads names the cluster Secret fields a template reads, always including the
// cluster's name and server, which every clusters generator yields.
func clusterMetadataReads(raw []byte) []string {
	set := map[string]struct{}{}
	for _, m := range clusterMetaPattern.FindAllSubmatch(raw, -1) {
		set[string(m[1])+"."+string(m[2])+string(m[3])] = struct{}{}
	}
	for _, f := range []string{".name", ".server"} {
		if bytes.Contains(raw, []byte("{{"+f+"}}")) || bytes.Contains(raw, []byte("{{ "+f+" }}")) ||
			bytes.Contains(raw, []byte(f+"}}")) {
			set[strings.TrimPrefix(f, ".")] = struct{}{}
		}
	}
	return depKeys(set)
}

func matchesAny(patterns []string, dir string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, dir); ok {
			return true
		}
	}
	return false
}

// allDirs lists every directory of the tree, sorted.
func (b *depBuilder) allDirs() []string {
	set := map[string]struct{}{}
	for p := range b.tree {
		for dir := slashDir(p); dir != "." && dir != ""; dir = slashDir(dir) {
			set[dir] = struct{}{}
		}
	}
	return depKeys(set)
}

// argoClusterGenerator: the clusters generator yields one Application per registered cluster
// Secret its selector matches. The tree can hold some of those Secrets; it can never prove it
// holds all of them, because `argocd cluster add` registers one without a commit.
func (b *depBuilder) argoClusterGenerator(dep, apps string, template, gen map[string]any, field string) {
	selector := nested(gen, "selector", "matchLabels")
	for _, d := range b.docs {
		labels := d.obj.GetLabels()
		if d.obj.GetKind() != "Secret" || labels["argocd.argoproj.io/secret-type"] != "cluster" {
			continue
		}
		match := true
		for k, v := range selector {
			if fmt.Sprint(v) != labels[k] {
				match = false
			}
		}
		if match {
			b.g.edge(d.id, apps, EdgeSupplies, field+" (cluster Secret held in the tree)")
		}
	}
	raw, _ := yaml.Marshal(template)
	reads := clusterMetadataReads(raw)
	b.g.edge(b.g.node(DepCluster, "Argo CD cluster Secrets matching "+fmt.Sprint(selector)), apps, EdgeSupplies,
		field+" (registered clusters; template reads "+strings.Join(reads, ",")+")")
	b.g.incompletef("%s: %s matches registered cluster Secrets, which the tree cannot enumerate", dep, field)
}

// addArgoSourceOverrides: .argocd-source.yaml and .argocd-source-<app>.yaml in an
// Application's source path are merged over its spec.source, ahead of any file a reader looks at.
func (b *depBuilder) addArgoSourceOverrides() {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		base := path.Base(p)
		if !strings.HasPrefix(base, ".argocd-source") {
			continue
		}
		app := strings.TrimSuffix(strings.TrimPrefix(base, ".argocd-source-"), path.Ext(base))
		fileID := b.g.node(DepFile, p)
		matched := false
		for id, kind := range b.g.Nodes {
			if kind != DepDeployer || !strings.Contains(id, "#Application/") {
				continue
			}
			obj := b.objects["doc:"+strings.TrimPrefix(id, "deployer:")]
			if obj == nil || path.Clean(nestedStr(obj.Object, "spec", "source", "path")) != slashDir(p) {
				continue
			}
			if base == ".argocd-source.yaml" || app == obj.GetName() {
				b.g.edge(fileID, id, EdgeSupplies, "merged over spec.source")
				matched = true
			}
		}
		if !matched {
			b.g.incompletef("%s overrides the spec.source of an Application the tree does not hold", p)
		}
	}
}

// addRenderedDeclarations: a deployer declared in a file a build reads is applied as the build
// renders it, so the rendered object declares the deployer as well. A transformer that changes
// it, like a targetNamespace, then reaches what the deployer produces.
func (b *depBuilder) addRenderedDeclarations() {
	for _, e := range append([]DepEdge(nil), b.g.Edges...) {
		if e.Kind != EdgeProduces || e.Evidence != "origin" {
			continue
		}
		dep := string(DepDeployer) + ":" + strings.TrimPrefix(e.From, string(DepDocument)+":")
		if _, ok := b.g.Nodes[dep]; ok {
			b.g.edge(e.To, dep, EdgeProduces, "declares (as rendered)")
		}
	}
}

func depKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------------------------
// The diagnostic export.

// WriteDepGraphReport writes the graph as text: a summary, the inputs no commit controls, the
// sources more than one deployer or build depends on, what each deployer depends on outside the
// tree, every gap, and then every edge. It is the "diagnostic graph export" of the proposal,
// meant to be diffed.
func WriteDepGraphReport(g *DepGraph) []byte {
	nodeCounts := make(map[string]int)
	for _, k := range g.Nodes {
		nodeCounts[string(k)]++
	}
	edgeCounts := make(map[string]int)
	for _, e := range g.Edges {
		edgeCounts[string(e.Kind)]++
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "nodes: %s\nedges: %s\n", countLine(nodeCounts), countLine(edgeCounts))
	sections := []struct {
		title string
		lines []string
	}{
		{"inputs outside the tree", g.outsideInputs()},
		{"shared sources", g.sharedSources()},
		{"deployers", g.deployerLines()},
		{"incomplete", g.Incomplete},
		{"edges", g.edgeLines()},
	}
	for _, sec := range sections {
		fmt.Fprintf(&buf, "\n## %s (%d)\n", sec.title, len(sec.lines))
		for _, l := range sec.lines {
			fmt.Fprintf(&buf, "- %s\n", l)
		}
	}
	return buf.Bytes()
}

func countLine(counts map[string]int) string {
	parts := make([]string, 0, len(counts))
	for _, k := range depKeys(counts) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	return strings.Join(parts, " ")
}

func (g *DepGraph) outside(id string) bool {
	return g.Nodes[id] == DepCluster || g.Nodes[id] == DepExternal
}

// outsideInputs lists every input no commit controls, with the deployers and expanded output
// a change in it reaches.
func (g *DepGraph) outsideInputs() []string {
	var out []string
	for _, id := range depKeys(g.Nodes) {
		if !g.outside(id) {
			continue
		}
		var reached []string
		for _, d := range g.Dependents(id) {
			if g.Nodes[d] == DepDeployer || g.Nodes[d] == DepExpanded {
				reached = append(reached, d)
			}
		}
		out = append(out, fmt.Sprintf("%s -> %v", id, reached))
	}
	return out
}

// deployerLines lists each deployer with how many objects it applies and the inputs outside the
// tree that reach it or what it materialises.
func (g *DepGraph) deployerLines() []string {
	var out []string
	for _, id := range depKeys(g.Nodes) {
		if g.Nodes[id] != DepDeployer {
			continue
		}
		ext := g.outsideInputsOf(id)
		applied := 0
		for _, i := range g.in[id] {
			if g.Edges[i].Kind == EdgeApplies {
				applied++
			}
		}
		out = append(out, fmt.Sprintf("%s applies %d object(s); outside inputs %v", id, applied, ext))
	}
	return out
}

// outsideInputsOf lists the inputs outside the tree that reach a deployer or what it materialises.
func (g *DepGraph) outsideInputsOf(id string) []string {
	ext := map[string]struct{}{}
	for _, n := range append([]string{id}, g.Dependents(id, EdgeProduces)...) {
		if n != id && g.Nodes[n] != DepExpanded {
			continue
		}
		for _, src := range g.Sources(n) {
			if g.outside(src) {
				ext[src] = struct{}{}
			}
		}
	}
	return depKeys(ext)
}

func (g *DepGraph) edgeLines() []string {
	out := make([]string, 0, len(g.Edges))
	for _, e := range g.Edges {
		l := fmt.Sprintf("%s --%s--> %s", e.From, e.Kind, e.To)
		if e.Evidence != "" {
			l += "  [" + e.Evidence + "]"
		}
		out = append(out, l)
	}
	return out
}

// sharedSources lists the files whose CONTENT more than one build renders or more than one
// deployer consumes: the files a write must coordinate across consumers.
func (g *DepGraph) sharedSources() []string {
	var out []string
	for _, id := range depKeys(g.Nodes) {
		if g.Nodes[id] != DepFile {
			continue
		}
		deployers, builds := g.contentReach(id)
		if len(deployers) > 1 || len(builds) > 1 {
			out = append(out, fmt.Sprintf("%s -> builds %v, deployers %v", id, builds, deployers))
		}
	}
	return out
}

// contentReach follows content only (contains, reads, produces, supplies, applies) from a file and
// stops at a deployer, so a file that merely declares a deployer further down a bootstrap chain
// is not counted as consumed by it. It returns the deployers and the builds it reaches.
func (g *DepGraph) contentReach(id string) ([]string, []string) {
	deployers := map[string]struct{}{}
	builds := map[string]struct{}{}
	seen := map[string]struct{}{id: {}}
	queue := []string{id}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, i := range g.out[cur] {
			e := g.Edges[i]
			if _, ok := seen[e.To]; ok || !carriesContent(e) {
				continue
			}
			seen[e.To] = struct{}{}
			if g.Nodes[e.To] == DepDeployer {
				deployers[e.To] = struct{}{}
				continue
			}
			if g.Nodes[e.To] == DepRendered {
				root, _, _ := strings.Cut(strings.TrimPrefix(e.To, "rendered:"), "|")
				builds[root] = struct{}{}
			}
			queue = append(queue, e.To)
		}
	}
	return depKeys(deployers), depKeys(builds)
}

func carriesContent(e DepEdge) bool {
	if strings.HasPrefix(e.Evidence, "declares") {
		return false
	}
	return e.Kind == EdgeContains || e.Kind == EdgeReads || e.Kind == EdgeProduces ||
		e.Kind == EdgeSupplies || e.Kind == EdgeApplies
}
