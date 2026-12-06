// SPDX-License-Identifier: Apache-2.0

package depgraph

// Package depgraph is a dependency graph over one repository tree: for a change to the tree, it
// says what the change can affect, and says so when it cannot know. See
// docs/future/spike-2-0-dependency-graph.md for the rules it follows and the evidence behind them,
// and docs/future/dependency-graph-in-production.md for how the operator is to use it.
//
// No production code calls this package yet. It reaches the analyzer only through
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
//
// A caller holds one Graph per tree. New builds it; Apply returns the graph of the tree after a
// commit; ChangedNodes, Reach and Settle say what the commit reaches; ReadScope,
// RenderRootsReading and RootsReached answer the writer's questions, each with whether the answer
// is complete. A Graph is never changed once built, so a caller may keep the graph before a
// commit beside the one after it.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

// Graph is the dependency graph over one tree. It is immutable once built: Apply returns a new
// graph and leaves this one as it was.
type Graph struct {
	Nodes map[string]NodeKind
	Edges []Edge
	// Gaps name every place the graph knows it is missing evidence, each at the node where the
	// evidence runs out: a build that failed, a binding that could not be resolved, an input
	// set that cannot be enumerated, a file no consumer is known to read. A change whose reach
	// includes a gap's node has no complete answer; see GapsReached.
	Gaps []Gap

	out, in map[string][]int
	seen    map[Edge]struct{}
	// content fingerprints every document, rendered object and applied object, by node: what
	// Settle compares between two revisions. A node without one is never settled.
	content map[string]string
	// renders keeps what each build rendered, so Apply can reuse the builds a change does not
	// reach.
	renders map[string]*renderResult
	// transforms keeps what each deployer transform made of each object, so Apply can reuse it
	// for an object and a transform that did not change. See transformed.
	transforms map[string]transformed
	// parsed keeps the documents of every file, so Apply parses only the files that changed.
	parsed map[string]parsedFile
	// roots are the render targets: the builds kustomize is invoked on, sorted.
	roots []string

	// files and tree are the tree the graph describes, in path order and by path; opts are the
	// options it was built under. Apply starts from them.
	files []manifestedit.FileContent
	tree  map[string][]byte
	opts  Options
	// work counts what building this graph cost.
	work Work
}

// Work is what one build of a graph had to do, counted, not timed: the files it parsed, the builds
// it rendered and the objects a deployer transformed, each left out when Apply carried it over from
// the graph before. An isolated change costs the same work whatever the size of the repository.
type Work struct {
	FilesParsed        int
	BuildsRendered     int
	ObjectsTransformed int
}

// Work returns what building this graph had to do.
func (g *Graph) Work() Work { return g.work }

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
	// reuse holds renders of an earlier graph that Apply knows the change does not reach.
	reuse map[string]*renderResult
	// reuseTransforms holds what an earlier graph's deployers made of the objects they applied.
	reuseTransforms map[string]transformed
	// reuseParsed holds the documents an earlier graph parsed, by file.
	reuseParsed map[string]parsedFile
	// overridesMatched are the .argocd-source files an Application reads.
	overridesMatched map[string]struct{}
}

// New builds the dependency graph of one tree from scratch.
func New(files []manifestedit.FileContent, opts Options) *Graph {
	return build(sortedFiles(files), opts, carried{})
}

// Change is one file a commit changed: its content after the commit, or its removal. A change
// whose content equals the file's content before is not a change, and is ignored.
type Change struct {
	// Path is the file's slash path, relative to the tree root.
	Path string
	// Content is the file's content after the change; unused when Removed.
	Content []byte
	// Removed says the commit deleted the file.
	Removed bool
}

// Diff is the changes that turn one list of files into another, sorted by path: for a caller that
// holds both revisions as lists rather than as a Git diff.
func Diff(before, after []manifestedit.FileContent) []Change {
	old, cur := contentByPath(before), contentByPath(after)
	var out []Change
	for _, p := range sortedKeys(cur) {
		if c, existed := old[p]; !existed || !bytes.Equal(c, cur[p]) {
			out = append(out, Change{Path: p, Content: cur[p]})
		}
	}
	for _, p := range sortedKeys(old) {
		if _, kept := cur[p]; !kept {
			out = append(out, Change{Path: p, Removed: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Files returns the tree the graph describes, in path order. The slice is the graph's own: a
// caller must not change it.
func (g *Graph) Files() []manifestedit.FileContent { return g.files }

// Apply returns the graph of the tree after changes, under the same options. g stays as it was.
//
// It renders again only the builds the changes reach. The result must equal New over the tree
// after the changes: a build the graph says the change leaves alone is reused as it was, so a
// dependency the graph misses shows up as a difference (every scenario, generated sequence and
// corpus mutation checks it). That makes the incremental path the graph's own completeness check.
//
// It also takes over, by content, the documents of every file whose bytes did not change and what
// each deployer made of an object it applies under the same settings (carried). The rest is drawn
// again from the start: Work counts what an update parses, renders and transforms, and that does
// not grow with the tree, but drawing the graph again still does.
func (g *Graph) Apply(changes []Change) *Graph {
	changes = g.effective(changes)
	if len(changes) == 0 {
		return g
	}
	reached, _ := Reach(g.ChangedNodes(changes), g)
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
	for _, gap := range g.Gaps {
		stale[gap.Node] = struct{}{}
	}
	reuse := map[string]*renderResult{}
	for dir, r := range g.renders {
		if _, ok := stale[string(KindBuild)+":"+dir]; !ok {
			reuse[dir] = r
		}
	}
	return build(g.patched(changes), g.opts, carried{renders: reuse, transforms: g.transforms, parsed: g.parsed})
}

// effective drops the changes that change nothing: a file written with the bytes it holds, a
// removal of a file the tree does not hold. The last change to a path wins.
func (g *Graph) effective(changes []Change) []Change {
	last := map[string]Change{}
	for _, c := range changes {
		last[c.Path] = c
	}
	var out []Change
	for _, p := range sortedKeys(last) {
		c := last[p]
		old, existed := g.tree[p]
		if (c.Removed && existed) || (!c.Removed && (!existed || !bytes.Equal(old, c.Content))) {
			out = append(out, c)
		}
	}
	return out
}

// patched is the graph's files with changes applied, in path order.
func (g *Graph) patched(changes []Change) []manifestedit.FileContent {
	byPath := make(map[string]Change, len(changes))
	for _, c := range changes {
		byPath[c.Path] = c
	}
	out := make([]manifestedit.FileContent, 0, len(g.files)+len(changes))
	for _, f := range g.files {
		c, changed := byPath[f.Path]
		switch {
		case !changed:
			out = append(out, f)
		case !c.Removed:
			out = append(out, manifestedit.FileContent{Path: f.Path, Content: c.Content})
		case fault(faultKeepsRemovedFiles):
			out = append(out, f)
		}
		delete(byPath, f.Path)
	}
	for _, c := range byPath {
		if !c.Removed {
			out = append(out, manifestedit.FileContent{Path: c.Path, Content: c.Content})
		}
	}
	return sortedFiles(out)
}

// sortedFiles is files in path order. The same tree in any order builds the same graph.
func sortedFiles(files []manifestedit.FileContent) []manifestedit.FileContent {
	out := append([]manifestedit.FileContent(nil), files...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// carried is what Apply takes over from the graph of the tree before a change. Only the renders
// depend on the graph being right about what the change reaches; parsed files and transforms are
// reused by content, and are the same whatever the graph says.
type carried struct {
	renders    map[string]*renderResult
	transforms map[string]transformed
	parsed     map[string]parsedFile
}

func build(files []manifestedit.FileContent, opts Options, reuse carried) *Graph {
	g := newGraph()
	g.files, g.opts = files, opts
	g.tree = contentByPath(files)
	g.renders = map[string]*renderResult{}
	g.transforms = map[string]transformed{}
	g.parsed = map[string]parsedFile{}
	b := &builder{
		g:     g,
		base:  g,
		opts:  opts,
		files: files,
		tree:  g.tree,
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
	g.roots = append([]string(nil), b.targets...)
	sort.Strings(g.roots)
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
	b.g.sortGaps()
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

func (g *Graph) sortGaps() {
	sort.Slice(g.Gaps, func(i, j int) bool {
		if g.Gaps[i].Node != g.Gaps[j].Node {
			return g.Gaps[i].Node < g.Gaps[j].Node
		}
		return g.Gaps[i].Reason < g.Gaps[j].Reason
	})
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
