// SPDX-License-Identifier: Apache-2.0

package depgraph

// Package depgraph is the Spike 2.0 dependency graph over one repository tree. See
// docs/future/spike-2-0-dependency-graph.md.
//
// EXPERIMENTAL. Nothing on the production path calls this package yet; its tests and the graph
// exports under testdata/ are its only consumers. It lives in its own package so that a future
// caller depends on a small API, and so that it reaches the analyzer only through
// manifestanalyzer.TreeRenderer: the renderer decides what kustomize does, never this package.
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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// NodeKind says what a graph node stands for.
type NodeKind string

// The node kinds. A node ID is "<kind>:<key>", so the kind can be read off any ID.
const (
	// KindFile is a file of the tree.
	KindFile NodeKind = "file"
	// KindDocument is one YAML document inside a file.
	KindDocument NodeKind = "doc"
	// KindBuild is a kustomization directory: something kustomize builds or includes.
	KindBuild NodeKind = "build"
	// KindChart is a local Helm chart directory.
	KindChart NodeKind = "chart"
	// KindRendered is one object a kustomize build produced, keyed by the directory built.
	KindRendered NodeKind = "rendered"
	// KindApplied is one object as a deployer applies it: after the deployer's own transforms
	// (targetNamespace, substitution), in the place it lands. Keyed by the deployer's chain and
	// the object's identity there: "applied:<chain>|<kind>|<namespace>|<name>".
	KindApplied NodeKind = "applied"
	// KindDeployer is a Flux or Argo CD object that applies, renders, generates or writes.
	KindDeployer NodeKind = "deployer"
	// KindExpanded is output a controller materialises with no file: a chart release, the
	// Applications an ApplicationSet generates, a ResourceSet's objects.
	KindExpanded NodeKind = "expanded"
	// KindCluster is state read from a cluster that the tree does not hold.
	KindCluster NodeKind = "cluster"
	// KindExternal is a repository, registry or API outside the tree.
	KindExternal NodeKind = "external"
	// KindTarget is a GitTarget the caller names: the operator itself, reading a folder.
	KindTarget NodeKind = "target"
)

// EdgeKind is the relationship an edge records. From is always the side whose change can
// affect To.
type EdgeKind string

// The edge vocabulary of docs/future/spike-2-0-dependency-graph.md, "What the graph is".
const (
	EdgeContains          EdgeKind = "contains"
	EdgeReads             EdgeKind = "reads"
	EdgeProduces          EdgeKind = "produces"
	EdgeSupplies          EdgeKind = "supplies"
	EdgeMayInfluence      EdgeKind = "may-influence"
	EdgeApplies           EdgeKind = "applies"
	EdgeControlsDiscovery EdgeKind = "controls-discovery"
	EdgeWrites            EdgeKind = "writes"
)

// Edge is one relationship with the evidence it was drawn from.
type Edge struct {
	From, To string
	Kind     EdgeKind
	Evidence string
}

// Graph is the dependency graph over one tree.
type Graph struct {
	Nodes map[string]NodeKind
	Edges []Edge
	// Gaps name every place the graph knows it is missing evidence, each at the node where the
	// evidence runs out: a build that failed, a binding that could not be resolved, an input
	// set that cannot be enumerated, a file no consumer is known to read. A change whose reach
	// includes a gap's node has no complete answer; see GapsReached.
	Gaps []Gap
	// Incomplete is the sorted, distinct reasons of the gaps: the report's summary.
	Incomplete []string

	out, in map[string][]int
	seen    map[Edge]struct{}
	// content fingerprints every document, rendered object and applied object, by node: what
	// Settle compares between two revisions. A node without one is never settled.
	content map[string]string
	// renders keeps what each build rendered, so Update can reuse the builds a change does not
	// reach.
	renders map[string]*renderResult
	// transforms keeps what each deployer transform made of each object, so Update can reuse it
	// for an object and a transform that did not change. See transformed.
	transforms map[string]transformed
	// parsed keeps the documents of every file, so Update parses only the files that changed.
	parsed map[string]parsedFile
}

func newGraph() *Graph {
	return &Graph{
		Nodes: map[string]NodeKind{},
		out:   map[string][]int{},
		in:    map[string][]int{},
		seen:  map[Edge]struct{}{},
	}
}

// merge adds another graph's nodes, edges and gaps.
func (g *Graph) merge(o *Graph) {
	for id, kind := range o.Nodes {
		g.Nodes[id] = kind
	}
	for _, e := range o.Edges {
		g.edge(e.From, e.To, e.Kind, e.Evidence)
	}
	g.Gaps = append(g.Gaps, o.Gaps...)
}

// Gap is one place the graph is missing evidence.
type Gap struct {
	// Node is where the evidence runs out.
	Node string
	// Reason says what is missing.
	Reason string
}

// Options names what the tree is, which a tree cannot say about itself.
type Options struct {
	// SelfURLs are the Git URLs that address this tree. A deployer whose source URL is one
	// of them is bound to the tree; every other URL is external. An empty list binds none.
	SelfURLs []string
	// Targets are the GitTargets that read folders of this tree.
	Targets []Target
}

// Target is a GitTarget as the graph sees it: a consumer of one folder.
//
// The graph draws only what changes how the target interprets its folder: a file appearing or
// going away under it, and its root .gittargetignore. It draws no edge from the documents in the
// folder to the target, because that would make every change in a folder reach every window
// of it; the objects a target deploys are its rendered outputs, which callers match themselves.
type Target struct {
	// Name identifies the target; its node is "target:<Name>".
	Name string
	// Path is the folder the target reads, relative to the tree root.
	Path string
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

// sourceDoc is one parsed YAML document with the node that stands for it.
type sourceDoc struct {
	id     string
	file   string
	obj    *unstructured.Unstructured
	digest string
}

// builder holds the state of one graph build.
type builder struct {
	g     *Graph
	opts  Options
	files []manifestedit.FileContent
	tree  map[string][]byte
	// builds maps each kustomization directory to its kustomization file.
	builds map[string]string
	// targets are the directories a build is invoked on (TreeRenderer.RenderTargets).
	targets  []string
	renderer *manifestanalyzer.TreeRenderer
	docs     []sourceDoc
	// rendered caches each built directory's outputs by node ID; a failed build maps to nil.
	rendered map[string][]string
	objects  map[string]*unstructured.Unstructured
	// named indexes the documents and rendered objects by kind and name, for objectRef.
	named map[string][]string
	// digests holds the content digest of every document and rendered object.
	digests map[string]string
	// fileDocs lists the document nodes of each file that holds documents.
	fileDocs map[string][]string
	// fileReads and readers record, per file and per build directory, the builds that read it
	// and the field that names it: entry is the reading build's directory.
	fileReads, readers map[string][]buildRead
	// crossObject lists, per build directory, the features that may make one resource change
	// another object; empty for a build that passes resources through.
	crossObject map[string][]string
	// componentsOf lists, per build directory, the component builds it includes.
	componentsOf map[string][]string
	// near is the file of the deployer being read: a reference resolves to the candidate
	// nearest to it, a stand-in for the deployment context the tree cannot name.
	near string

	// base is the graph of the tree itself; g is where edges are drawn now: base, or the graph
	// of the entry whose deployers are running (cur).
	base *Graph
	cur  *entryTree
	// recordedBy lists, per file, the builds that read it as kustomize recorded while building.
	recordedBy map[string][]string
	// recipes say how each applied node's fingerprint is made.
	recipes map[string]recipe
	// reuse holds renders of an earlier graph that Update knows the change does not reach.
	reuse map[string]*renderResult
	// reuseTransforms holds what an earlier graph's deployers made of the objects they applied.
	reuseTransforms map[string]transformed
	// reuseParsed holds the documents an earlier graph parsed, by file.
	reuseParsed map[string]parsedFile
	// overridesMatched are the .argocd-source files an Application reads.
	overridesMatched map[string]struct{}
}

// New builds the spike's dependency graph over one tree.
func New(files []manifestedit.FileContent, opts Options) *Graph {
	return build(files, opts, carried{})
}

// Update builds the graph of a tree after a change from the graph of the tree before it,
// rendering again only the builds the change reaches. The result must equal New(files, opts):
// a build the graph says the change leaves alone is reused as it was, so a dependency the graph
// misses shows up as a difference (TestUpdateMatchesNew). That makes the incremental path the
// graph's own completeness check, and the cheap way to keep a graph per branch.
//
// It also takes over, by content, the documents of every file whose bytes did not change and what
// each deployer made of an object it applies under the same settings (carried). The rest is drawn
// again from the start: an update costs a fresh build without the renders, parses and transforms
// the change does not call for, and still grows with the tree.
func Update(prev *Graph, prevFiles, files []manifestedit.FileContent, opts Options) *Graph {
	reached, _ := Reach(ChangedNodes(prevFiles, files), prev)
	stale := make(map[string]struct{}, len(reached))
	for _, n := range reached {
		stale[n] = struct{}{}
		// A change that reaches an object a build renders reaches the build: provenance edges go
		// from a document straight to its rendered object.
		if key, ok := strings.CutPrefix(n, string(KindRendered)+":"); ok && !fault(faultStaleRenders) {
			dir, _, _ := strings.Cut(key, "|")
			stale[string(KindBuild)+":"+dir] = struct{}{}
		}
	}
	for _, gap := range prev.Gaps {
		stale[gap.Node] = struct{}{}
	}
	reuse := map[string]*renderResult{}
	for dir, r := range prev.renders {
		if _, ok := stale[string(KindBuild)+":"+dir]; !ok {
			reuse[dir] = r
		}
	}
	return build(files, opts, carried{renders: reuse, transforms: prev.transforms, parsed: prev.parsed})
}

// carried is what Update takes over from the graph of the tree before a change. Only the renders
// depend on the graph being right about what the change reaches; parsed files and transforms are
// reused by content, and are the same whatever the graph says.
type carried struct {
	renders    map[string]*renderResult
	transforms map[string]transformed
	parsed     map[string]parsedFile
}

func build(files []manifestedit.FileContent, opts Options, reuse carried) *Graph {
	g := newGraph()
	g.renders = map[string]*renderResult{}
	g.transforms = map[string]transformed{}
	g.parsed = map[string]parsedFile{}
	b := &builder{
		g:     g,
		base:  g,
		opts:  opts,
		files: files,
		tree:  contentByPath(files),
		renderer: manifestanalyzer.NewTreeRenderer(files, manifestanalyzer.TreeRenderOptions{
			NotABuild: func(_ string, content []byte) bool { return isFluxKustomizationCR(content) },
		}),
		rendered:         map[string][]string{},
		objects:          map[string]*unstructured.Unstructured{},
		named:            map[string][]string{},
		digests:          map[string]string{},
		fileDocs:         map[string][]string{},
		fileReads:        map[string][]buildRead{},
		readers:          map[string][]buildRead{},
		crossObject:      map[string][]string{},
		componentsOf:     map[string][]string{},
		recordedBy:       map[string][]string{},
		recipes:          map[string]recipe{},
		reuse:            reuse.renders,
		reuseTransforms:  reuse.transforms,
		reuseParsed:      reuse.parsed,
		overridesMatched: map[string]struct{}{},
	}
	b.builds = b.renderer.Builds()
	b.addDocuments()
	b.addBuilds()
	b.targets = b.renderer.RenderTargets()
	for _, root := range b.targets {
		b.render(root)
	}
	b.addCharts()
	b.addDeployers()
	b.addTargets()
	b.routeDocuments()
	b.routeWholeFileReads()
	b.g.reindex()
	b.addUnconsumed()
	sort.Slice(b.g.Edges, func(i, j int) bool { return edgeLess(b.g.Edges[i], b.g.Edges[j]) })
	b.g.reindex()
	b.g.summarizeGaps()
	b.g.content = b.fingerprints()
	return b.g
}

// fingerprints are the contents Settle compares: a digest of every document and rendered object,
// and for every applied object, a digest of what made it (recipe).
func (b *builder) fingerprints() map[string]string {
	out := map[string]string{}
	for id, sum := range b.digests {
		if _, isNode := b.g.Nodes[id]; isNode {
			out[id] = sum
		}
	}
	for id, r := range b.recipes {
		from, ok := out[r.from]
		if _, isNode := b.g.Nodes[id]; !isNode || !ok || !r.known {
			continue
		}
		sum := sha256.Sum256(
			[]byte(from + "\x00" + r.params + "\x00" + canonicalJSON(r.vars) + "\x00" + string(r.runs)),
		)
		out[id] = hex.EncodeToString(sum[:])
	}
	return out
}

// addObject records the object a node stands for. Documents and rendered objects are indexed by
// kind and name, which is how a deployer's reference finds them; an applied object is not one a
// reference can name.
func (b *builder) addObject(id string, obj *unstructured.Unstructured, digest string) {
	b.objects[id] = obj
	if strings.HasPrefix(id, string(KindApplied)+":") {
		return
	}
	key := obj.GetKind() + "/" + obj.GetName()
	b.named[key] = append(b.named[key], id)
	if digest != "" {
		b.digests[id] = digest
	}
}

// isFluxKustomizationCR reports a Flux Kustomization custom resource. Saved as
// kustomization.yaml, it is a document, not a build file.
func isFluxKustomizationCR(content []byte) bool {
	var head struct {
		APIVersion string `json:"apiVersion"`
	}
	_ = yaml.Unmarshal(content, &head)
	return groupOf(head.APIVersion) == groupFluxKustomize
}

func edgeLess(a, b Edge) bool {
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

func (g *Graph) node(kind NodeKind, key string) string {
	id := string(kind) + ":" + key
	g.Nodes[id] = kind
	return id
}

func (g *Graph) edge(from, to string, kind EdgeKind, evidence string) {
	e := Edge{From: from, To: to, Kind: kind, Evidence: evidence}
	if _, dup := g.seen[e]; dup {
		return
	}
	g.seen[e] = struct{}{}
	g.Edges = append(g.Edges, e)
}

// gapf records missing evidence at a node.
func (g *Graph) gapf(node, format string, args ...any) {
	g.Gaps = append(g.Gaps, Gap{Node: node, Reason: fmt.Sprintf(format, args...)})
}

func (g *Graph) summarizeGaps() {
	sort.Slice(g.Gaps, func(i, j int) bool {
		if g.Gaps[i].Node != g.Gaps[j].Node {
			return g.Gaps[i].Node < g.Gaps[j].Node
		}
		return g.Gaps[i].Reason < g.Gaps[j].Reason
	})
	g.Incomplete = make([]string, 0, len(g.Gaps))
	for _, gap := range g.Gaps {
		g.Incomplete = append(g.Incomplete, gap.Reason)
	}
	sort.Strings(g.Incomplete)
	g.Incomplete = dedupeSorted(g.Incomplete)
}

// Reach is what a change reaches: the changed nodes and every dependent of them, in the graph of
// each revision given, and the gaps among them. Pass the graph of the tree before the change and,
// when it is known, the graph of the tree after it: a structure change can create a dependency
// only the later revision holds, such as a renamed deployer or a new kustomization that includes
// an existing build (docs/future/spike-2-0-dependency-graph.md, rule 5).
//
// The walk follows the edges of every revision at once: a node one revision reaches continues
// through the other's edges too, so the outputs of a build that stops being a root are reached
// through the edges of the revision that still renders them.
func Reach(changed []string, graphs ...*Graph) ([]string, []Gap) {
	set := map[string]struct{}{}
	queue := make([]string, 0, len(changed))
	for _, n := range changed {
		if _, ok := set[n]; !ok {
			set[n] = struct{}{}
			queue = append(queue, n)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, g := range graphs {
			for _, i := range g.out[cur] {
				if n := g.Edges[i].To; !contains(set, n) {
					set[n] = struct{}{}
					queue = append(queue, n)
				}
			}
		}
	}
	reached := sortedKeys(set)
	var gaps []Gap
	for _, g := range graphs {
		gaps = append(gaps, g.GapsReached(reached)...)
	}
	return reached, gaps
}

// Settle is Reach with the re-render rule (docs/future/spike-2-0-dependency-graph.md, "How the
// graph decides what a change reaches"): it walks the graphs of the tree before and after a change as one, and stops at a
// document or a rendered object that both revisions hold with the same content. Such a node is
// settled: the change re-rendered it and it came out the same, so nothing downstream of it can
// change through it. reached excludes the settled nodes; settled lists them. A changed node is
// never settled.
//
// The comparison is only as good as the renders the graphs hold: after must be built over the
// tree after the change, with the same options as before. A build that fails in either revision
// renders nothing to compare, and its gap is reported.
func Settle(changed []string, before, after *Graph) ([]string, []string, []Gap) {
	s := settler{
		before: before, after: after,
		start: map[string]struct{}{}, set: map[string]struct{}{},
		settled: map[string]struct{}{}, forced: map[string]struct{}{},
	}
	for _, n := range changed {
		s.start[n] = struct{}{}
	}
	for n := range s.start {
		s.set[n] = struct{}{}
		s.queue = append(s.queue, n)
	}
	for len(s.queue) > 0 {
		cur := s.queue[0]
		s.queue = s.queue[1:]
		s.visit(cur)
	}
	var reached []string
	for _, n := range sortedKeys(s.set) {
		if _, ok := s.settled[n]; !ok {
			reached = append(reached, n)
		}
	}
	var gaps []Gap
	for _, g := range []*Graph{before, after} {
		gaps = append(gaps, g.GapsReached(reached)...)
	}
	return reached, sortedKeys(s.settled), gaps
}

// settler is the state of one Settle walk.
type settler struct {
	before, after               *Graph
	start, set, settled, forced map[string]struct{}
	queue                       []string
}

// visit settles a node both revisions hold the same, or walks on from it. A node reached through
// a controls-discovery edge is forced: what decides whether it exists, or what it belongs to,
// changed, and equal content says nothing about that, so it is never settled. A forced applied
// object forces everything it reaches: when it is a deployer, whether it exists decides whether
// what it deploys exists.
func (s *settler) visit(cur string) {
	_, isChanged := s.start[cur]
	_, isForced := s.forced[cur]
	if !isChanged && (!isForced || fault(faultNoForcedSettle)) && sameIn(cur, s.before, s.after) {
		s.settled[cur] = struct{}{}
		return
	}
	s.follow(cur, isForced && strings.HasPrefix(cur, string(KindApplied)+":") && !fault(faultNoForcedChildren))
}

// follow walks on from a node that is not settled, in both revisions: what a controls-discovery
// edge reaches is forced, and with forcesAll what any edge reaches.
func (s *settler) follow(cur string, forcesAll bool) {
	for _, g := range []*Graph{s.before, s.after} {
		for _, i := range g.out[cur] {
			e := g.Edges[i]
			if (e.Kind == EdgeControlsDiscovery || forcesAll) && !contains(s.forced, e.To) {
				s.forced[e.To] = struct{}{}
				if contains(s.settled, e.To) {
					delete(s.settled, e.To)
					s.queue = append(s.queue, e.To)
				}
			}
			if !contains(s.set, e.To) {
				s.set[e.To] = struct{}{}
				s.queue = append(s.queue, e.To)
			}
		}
	}
}

// sameIn reports a document or rendered object both revisions hold with the same content.
func sameIn(id string, before, after *Graph) bool {
	a, inBefore := before.content[id]
	b, inAfter := after.content[id]
	return inBefore && inAfter && a == b
}

// contentDigest digests an object as canonical JSON. It is empty for one that does not marshal:
// such an object is never settled.
func contentDigest(obj *unstructured.Unstructured) string {
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func contains(set map[string]struct{}, n string) bool {
	_, ok := set[n]
	return ok
}

// GapsReached returns the gaps at any of the given nodes. A caller passes a change's changed
// nodes and their dependents: a gap among them means the graph cannot prove what the change
// leaves alone, and the caller falls back to a full check.
func (g *Graph) GapsReached(nodes []string) []Gap {
	set := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		set[n] = struct{}{}
	}
	var out []Gap
	for _, gap := range g.Gaps {
		if _, ok := set[gap.Node]; ok {
			out = append(out, gap)
		}
	}
	return out
}

func (g *Graph) reindex() {
	g.out = map[string][]int{}
	g.in = map[string][]int{}
	for i, e := range g.Edges {
		g.out[e.From] = append(g.out[e.From], i)
		g.in[e.To] = append(g.in[e.To], i)
	}
}

// Dependents returns every node reachable forward from start (what a change to it can affect),
// following only the given edge kinds, or all kinds when none are given. start is excluded.
func (g *Graph) Dependents(start string, kinds ...EdgeKind) []string {
	return g.walk(start, g.out, func(e Edge) string { return e.To }, kinds)
}

// Sources returns every node reachable backward from start (what can affect it).
func (g *Graph) Sources(start string, kinds ...EdgeKind) []string {
	return g.walk(start, g.in, func(e Edge) string { return e.From }, kinds)
}

func (g *Graph) walk(start string, adj map[string][]int, next func(Edge) string, kinds []EdgeKind) []string {
	allowed := make(map[EdgeKind]struct{}, len(kinds))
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

// AppliedBy lists what a deployer applies: the documents and rendered objects with an applies
// edge into it, sorted. A change that reaches a deployer's definition (its declaration, or an
// input it reads, like its source or a substitution object) can change every one of them; a
// change to one of them reaches the deployer without changing the others.
func (g *Graph) AppliedBy(deployer string) []string {
	var out []string
	for _, i := range g.in[deployer] {
		if e := g.Edges[i]; e.Kind == EdgeApplies {
			out = append(out, e.From)
		}
	}
	sort.Strings(out)
	return dedupeSorted(out)
}

// Explain returns the shortest edge path from one node to another, or nil when there is none.
// It is the answer to "why does this change affect that output".
func (g *Graph) Explain(from, to string) []Edge {
	prev := map[string]int{from: -1}
	queue := []string{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == to {
			var path []Edge
			for n := to; prev[n] >= 0; n = g.Edges[prev[n]].From {
				path = append([]Edge{g.Edges[prev[n]]}, path...)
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
