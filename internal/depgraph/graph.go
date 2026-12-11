// SPDX-License-Identifier: Apache-2.0

package depgraph

// Package depgraph is a dependency graph over one repository tree: for a change to the tree, it
// says what the change can affect, and says so when it cannot know. See
// docs/future/spike-2-0-dependency-graph.md for the rules it follows and the evidence behind them,
// and docs/spec/dependency-graph-on-the-write-path.md for what the operator asks it.
//
// It reaches the analyzer only through manifestanalyzer.TreeRenderer: the renderer decides what
// kustomize does, never this package.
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
// lookups, not with the Flux or Argo CD Go types. Whether a deployer reads this tree is what an
// applier claim observed on the cluster (Options.Appliers) when one binds it, and otherwise is
// ASSUMED from the URLs the caller names. Both are recorded on the edge, never hidden.
//
// A caller holds one Graph per tree. New builds it; Apply returns the graph of the tree after a
// commit, drawing again only the pieces the commit reaches (drawing.go); ChangedNodes, Reach and
// Settle say what the commit reaches; ReadScope, RenderRootsReading and RootsReached answer the
// writer's questions, each with whether the answer is complete. A Graph is never changed once
// built, so a caller may keep the graph before a commit beside the one after it, and read either
// on another goroutine while Apply builds the next.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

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
	// KindGenerator is one configMapGenerator or secretGenerator entry of a kustomization: the files
	// it reads fill it, and it produces the objects the render proves it made. Keyed
	// "<dir>|<ConfigMap or Secret>|<namespace>|<name>", by the entry's own namespace and name.
	KindGenerator NodeKind = "generator"
	// KindTransformer is one builtin transformer a kustomization configures, as kustomize runs it:
	// each images: entry, which kustomize runs as an ImageTagTransformer of its own. Keyed
	// "<dir>|<builtin>|<name>", by the image name the entry matches. The kustomization holds it, its
	// configurations: files are read by it (they can give it paths beyond kustomize's own), and it
	// supplies the image values it sets.
	KindTransformer NodeKind = "transformer"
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
	// KindApplier is an applier a cluster is observed to run (Options.Appliers): it binds the
	// deployers the tree declares for it. Keyed "<Kind>/<namespace>/<name>".
	KindApplier NodeKind = "applier"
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
// graph and leaves this one as it was, sharing every piece the change left alone.
type Graph struct {
	st *state
	// work counts what building this graph cost.
	work Work

	once  sync.Once
	nodes map[string]NodeKind
	edges []Edge
	gaps  []Gap
}

// New builds the dependency graph of one tree from scratch: an update of the empty graph that adds
// every file. The graph keeps the files' content as given: a caller must not change it afterwards.
func New(files []manifestedit.FileContent, opts Options) *Graph {
	last := map[string][]byte{}
	for _, f := range files {
		last[filepathToSlash(f.Path)] = f.Content
	}
	changes := make([]FileChange, 0, len(last))
	for _, p := range sortedKeys(last) {
		changes = append(changes, FileChange{Path: p, Content: last[p]})
	}
	return advance(emptyState(), changes, opts)
}

// Empty is the graph of the empty tree under opts: what a caller over a Git object store applies
// the entries of a tree to, each a FileChange that names its blob.
func Empty(opts Options) *Graph {
	return advance(emptyState(), nil, opts)
}

// Work is what one build of a graph had to do, counted, not timed: the files it parsed, the builds
// it rendered, the objects a deployer transformed, and the nodes and edges it drew, each left out
// when Apply took it over from the graph before. An isolated change costs the same work whatever
// the size of the repository.
type Work struct {
	FilesParsed        int
	BuildsRendered     int
	ObjectsTransformed int
	Drawn              int
}

// Work returns what building this graph had to do.
func (g *Graph) Work() Work { return g.work }

// export lists the graph's nodes, edges and gaps once, for a caller that wants all of them:
// an export or a test. Nothing on an update's path calls it.
func (g *Graph) export() {
	g.once.Do(func() {
		g.nodes = make(map[string]NodeKind, g.st.nodes.len())
		g.st.nodes.each(func(id string, n nodeCount) { g.nodes[id] = n.kind })
		g.edges = make([]Edge, 0, g.st.edges.len())
		g.st.out.each(func(_ string, edges []Edge) { g.edges = append(g.edges, edges...) })
		sort.Slice(g.edges, func(i, j int) bool { return edgeLess(g.edges[i], g.edges[j]) })
		for _, node := range g.st.gaps.keys() {
			g.gaps = append(g.gaps, g.st.gaps.at(node)...)
		}
	})
}

// Nodes lists every node of the graph with its kind. The map is the graph's own: a caller must not
// change it.
func (g *Graph) Nodes() map[string]NodeKind {
	g.export()
	return g.nodes
}

// Edges lists every edge of the graph, sorted. The slice is the graph's own.
func (g *Graph) Edges() []Edge {
	g.export()
	return g.edges
}

// Gaps names every place the graph knows it is missing evidence, each at the node where the
// evidence runs out: a build that failed, a source that could not be resolved, an input set that
// cannot be enumerated, a file nothing is known to read. A change whose reach includes a gap's
// node has no complete answer; see GapsReached. Sorted by node, then reason. The slice is the
// graph's own.
func (g *Graph) Gaps() []Gap {
	g.export()
	return g.gaps
}

// Kind is the kind of a node, "" for a node the graph does not hold.
func (g *Graph) Kind(id string) NodeKind { return g.st.nodes.at(id).kind }

// outEdges and inEdges are the edges leaving and entering a node, in the order Edges lists them.
func (g *Graph) outEdges(id string) []Edge { return g.st.out.at(id) }

func (g *Graph) inEdges(id string) []Edge { return g.st.in.at(id) }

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
	// of them reads this tree; every other URL is external. An empty list names none.
	SelfURLs []string
	// Targets are the GitTargets that read folders of this tree.
	Targets []Target
	// Appliers are the appliers a cluster is observed to run from this tree: the ones an applier
	// claim holds, and the ones it lists as applying the claim's source besides. Each binds the
	// deployers the tree declares under its kind, namespace and name (and its path, when observed),
	// and a deployer it binds reads this tree whatever URL its source names. One the tree declares no
	// deployer for is drawn from its Declaration. See Bind.
	Appliers []Applier
	// Read returns the content of a blob, for a FileChange that names one instead of carrying its
	// content. Nil reads nothing: such a change must carry its content. See BlobReader.
	Read BlobReader
}

// BlobReader returns the content of a blob, or a manifestanalyzer.FileTooLargeError without reading
// one of more than limit bytes.
//
// A graph does not read every file of its tree: a repository holds images and videos as well. Apply
// and ChangedNodes read the changed files whose name says they can hold manifests. Any other file is
// read when something asks for its bytes, such as a build that opens it, and its content is not
// kept. So the reader is called for as long as the graph is used, from any goroutine that uses it.
type BlobReader func(blob string, limit int64) ([]byte, error)

// Target is a GitTarget as the graph sees it: a reader of one folder.
//
// The graph draws only what changes how the target interprets its folder: the kustomizations at
// and under it. Which files it leaves alone is its spec.ignoredFiles, a change of the GitTarget and
// not of the tree. It draws no edge from the documents in the
// folder to the target, because that would make every change in a folder reach every window
// of it; the objects a target deploys are its rendered outputs, which callers match themselves.
type Target struct {
	// Name identifies the target; its node is "target:<Name>".
	Name string
	// Path is the folder the target reads, relative to the tree root.
	Path string
}

// Applier is an applier a cluster runs from this tree, as observed on the cluster, not read from
// the tree: a Flux Kustomization or HelmRelease, or an Argo CD Application.
//
// The tree may declare an applier more than once (one cluster root per cluster, each declaring
// flux-system/flux-system), and may not declare it at all (an Application created by hand). The
// observation is what decides which declaration a cluster runs: by kind, namespace and name, and
// by path when the claim read it.
type Applier struct {
	// Kind is "Kustomization", "HelmRelease" or "Application".
	Kind string
	// Namespace and Name name the object in its cluster.
	Namespace, Name string
	// Path is the folder it applies, as its cluster runs it: a Kustomization's spec.path or an
	// Application's spec.source.path. Empty when not observed: the applier then binds every
	// declaration of its name.
	Path string
	// Declaration is the object as its cluster runs it (DeclarationOf), when the claim read it. An
	// applier the tree does not declare is drawn from it: without it, what such an applier applies is
	// not known. Path is then what its spec names.
	Declaration string
	// Held says an applier claim holds it. An applier no claim holds applies each new revision of
	// its source the moment it arrives.
	Held bool
}

// Key names the applier: "<Kind>/<namespace>/<name>".
func (a Applier) Key() string { return a.Kind + "/" + a.Namespace + "/" + a.Name }

// nodeKey names the applier's node: its key, and the path it was observed applying when one was.
// Two clusters can each run an applier of one name from their own folder; each is its own node, and
// binds its own declaration only.
func (a Applier) nodeKey() string {
	if a.Path == "" || fault(faultApplierNodeIgnoresPath) {
		return a.Key()
	}
	return a.Key() + "@" + cleanPath(a.Path)
}

// sourceDoc is one parsed YAML document with the node that stands for it.
type sourceDoc struct {
	id     string
	file   string
	obj    *unstructured.Unstructured
	digest string
}

// FileChange is one file a commit changed: its content after the commit, or its removal. One
// whose content equals the file's content before is not a change, and is ignored.
//
// A caller over a Git object store names the file's blob instead of its content: the blob is then
// the file's identity, so a change to the blob the file already holds is no change, and the graph
// reads the content through Options.Read when it needs it.
type FileChange struct {
	// Path is the file's slash path, relative to the tree root.
	Path string
	// Content is the file's content after the change; unused when Removed, and read through
	// Options.Read when nil and Blob is set. The graph keeps it as given: a caller must not
	// change it afterwards.
	Content []byte
	// Blob names the content: a Git blob hash, or any ID that is equal exactly when the content
	// is. Optional.
	Blob string
	// Removed says the commit deleted the file.
	Removed bool
}

// Diff is the changes that turn one list of files into another, sorted by path: for a caller that
// holds both revisions as lists rather than as a Git diff.
func Diff(before, after []manifestedit.FileContent) []FileChange {
	old, cur := contentByPath(before), contentByPath(after)
	var out []FileChange
	for _, p := range sortedKeys(cur) {
		if c, existed := old[p]; !existed || !bytes.Equal(c, cur[p]) {
			out = append(out, FileChange{Path: p, Content: cur[p]})
		}
	}
	for _, p := range sortedKeys(old) {
		if _, kept := cur[p]; !kept {
			out = append(out, FileChange{Path: p, Removed: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Files reads the whole tree the graph describes, in path order, for an export or a test: the
// content the graph does not hold is read on every call. A file that cannot be read has none. A caller
// that needs some files takes FilesUnder and File.
func (g *Graph) Files() []manifestedit.FileContent {
	paths := g.st.files.keys()
	out := make([]manifestedit.FileContent, 0, len(paths))
	for _, p := range paths {
		content, _ := g.st.bytesOf(p, g.st.files.at(p))
		out = append(out, manifestedit.FileContent{Path: p, Content: content})
	}
	return out
}

// Apply returns the graph of the tree after changes, under the same options. g stays as it was.
//
// It draws again only the pieces the changes reach: a piece whose inputs all kept their values is
// taken over as it was (drawing.go). The result must equal New over the tree after the changes:
// an input a piece read without recording it shows up as a difference, which every scenario,
// generated sequence and corpus mutation checks. Work counts what it parsed, rendered, transformed
// and drew, and that does not grow with the tree.
func (g *Graph) Apply(changes []FileChange) *Graph {
	changes = g.effective(changes)
	if len(changes) == 0 {
		return g
	}
	return advance(g.st, changes, g.st.opts)
}

// WithOptions returns the graph of the same tree under other options: other GitTargets, other URLs
// that address the tree, another reader. It draws again only what the options decide. Options that
// differ only in Read draw nothing: the graph returned holds g's drawing, and reads the blobs of
// later changes through the new reader. Readers cannot be compared: with no reader on either side,
// equal options return g itself.
func (g *Graph) WithOptions(opts Options) *Graph {
	if joined(opts.SelfURLs) != joined(g.st.opts.SelfURLs) ||
		targetsValue(opts.Targets) != targetsValue(g.st.opts.Targets) ||
		appliersValue(opts.Appliers) != appliersValue(g.st.opts.Appliers) {
		return advance(g.st, nil, opts)
	}
	if opts.Read == nil && g.st.opts.Read == nil {
		return g
	}
	s := *g.st
	s.opts = opts
	if s.rend != nil && s.rend.at == g.st {
		// The same tree: the lineage's renderer goes on with the new graph, as it would after an
		// Apply.
		s.rend.at = &s
		s.rend.r.ReadWith(treeRenderOptions(opts.Read, s.rend.failed).Read)
	}
	return &Graph{st: &s}
}

// effective drops the changes that change nothing: a file written with the bytes it holds, a
// removal of a file the tree does not hold. The last change to a path wins.
func (g *Graph) effective(changes []FileChange) []FileChange {
	last := map[string]FileChange{}
	for _, c := range changes {
		c.Path = filepathToSlash(c.Path)
		last[c.Path] = c
	}
	var out []FileChange
	for _, p := range sortedKeys(last) {
		c := last[p]
		old, existed := g.st.files.get(p)
		if (c.Removed && existed) || (!c.Removed && (!existed || !g.sameContent(old, c))) {
			if c.Removed && fault(faultKeepsRemovedFiles) {
				continue
			}
			out = append(out, c)
		}
	}
	return out
}

// sameContent reports a change that leaves a file's content as it is: the same blob, or the same
// bytes. A file whose blob could not be read is never the same, unless it is too large to read: a
// change naming it again is how a caller retries the read.
func (g *Graph) sameContent(old fileEntry, c FileChange) bool {
	if old.unread != nil {
		return old.tooLarge && c.Blob != "" && c.Blob == old.blob
	}
	if old.retry {
		return false
	}
	if c.Blob != "" && old.blob != "" {
		return c.Blob == old.blob
	}
	if c.Content == nil && c.Blob != "" {
		return false
	}
	before, err := g.st.bytesOf(c.Path, old)
	return err == nil && bytes.Equal(before, c.Content)
}

// isFluxKustomizationCR reports a Flux Kustomization custom resource. Saved as
// kustomization.yaml, it is a document, not a build file.
func isFluxKustomizationCR(content []byte) bool {
	return manifestanalyzer.IsFluxKustomizationResource(content)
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
			for _, e := range g.outEdges(cur) {
				if n := e.To; !contains(set, n) {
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
// graph decides what a change reaches"): it walks the graphs of the tree before and after a change
// as one, and stops at a document or a rendered object that both revisions hold with the same
// content. Such a node is settled: the change re-rendered it and it came out the same, so nothing
// downstream of it can change through it. reached excludes the settled nodes; settled lists them.
// A changed node is never settled.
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
//
// A build's status as a render target is settled when both revisions agree on it, forced or not: the
// node stands for that status alone, so a change that leaves it as it was, such as an overlay's new
// image tag above the base it includes, changes nothing of the build's outputs through it.
func (s *settler) visit(cur string) {
	_, isChanged := s.start[cur]
	_, isForced := s.forced[cur]
	if !isChanged && (!isForced || fault(faultNoForcedSettle)) && sameIn(cur, s.before, s.after) {
		s.settled[cur] = struct{}{}
		return
	}
	if !isChanged && sameRootStatus(cur, s.before, s.after) {
		s.settled[cur] = struct{}{}
		return
	}
	s.follow(cur, isForced && strings.HasPrefix(cur, string(KindApplied)+":") && !fault(faultNoForcedChildren))
}

// follow walks on from a node that is not settled, in both revisions: what a controls-discovery
// edge reaches is forced, and with forcesAll what any edge reaches.
func (s *settler) follow(cur string, forcesAll bool) {
	for _, g := range []*Graph{s.before, s.after} {
		for _, e := range g.outEdges(cur) {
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
// sameRootStatus reports a node of a build's status as a render target (targetNode) whose build both
// revisions hold as a render target, or both do not.
func sameRootStatus(id string, before, after *Graph) bool {
	key, ok := strings.CutPrefix(id, string(KindBuild)+":")
	if !ok {
		return false
	}
	dir, ok := strings.CutSuffix(key, renderTargetSuffix)
	return ok && before.st.roots.has(dir) == after.st.roots.has(dir)
}

func sameIn(id string, before, after *Graph) bool {
	a, inBefore := before.st.content.get(id)
	b, inAfter := after.st.content.get(id)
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

// GapsReached returns the gaps at any of the given nodes, in the order Gaps lists them. A caller
// passes a change's changed nodes and their dependents: a gap among them means the graph cannot
// prove what the change leaves alone, and the caller falls back to a full check.
func (g *Graph) GapsReached(nodes []string) []Gap {
	sorted := append([]string(nil), nodes...)
	sort.Strings(sorted)
	var out []Gap
	for i, n := range sorted {
		if i > 0 && sorted[i-1] == n {
			continue
		}
		out = append(out, g.st.gaps.at(n)...)
	}
	return out
}

// Dependents returns every node reachable forward from start (what a change to it can affect),
// following only the given edge kinds, or all kinds when none are given. start is excluded.
func (g *Graph) Dependents(start string, kinds ...EdgeKind) []string {
	return g.walk(start, g.outEdges, func(e Edge) string { return e.To }, kinds)
}

// Sources returns every node reachable backward from start (what can affect it).
func (g *Graph) Sources(start string, kinds ...EdgeKind) []string {
	return g.walk(start, g.inEdges, func(e Edge) string { return e.From }, kinds)
}

func (g *Graph) walk(start string, adj func(string) []Edge, next func(Edge) string, kinds []EdgeKind) []string {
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
		for _, e := range adj(cur) {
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
	for _, e := range g.inEdges(deployer) {
		if e.Kind == EdgeApplies {
			out = append(out, e.From)
		}
	}
	sort.Strings(out)
	return dedupeSorted(out)
}

// Explain returns the shortest edge path from one node to another, or nil when there is none.
// It is the answer to "why does this change affect that output".
func (g *Graph) Explain(from, to string) []Edge {
	prev := map[string]*Edge{from: nil}
	queue := []string{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == to {
			var path []Edge
			for n := to; prev[n] != nil; n = prev[n].From {
				path = append([]Edge{*prev[n]}, path...)
			}
			return path
		}
		for _, e := range g.outEdges(cur) {
			if _, ok := prev[e.To]; !ok {
				e := e
				prev[e.To] = &e
				queue = append(queue, e.To)
			}
		}
	}
	return nil
}
