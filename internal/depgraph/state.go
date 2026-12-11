// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"crypto/sha256"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// state is everything a Graph is: its tree, the pieces it was drawn from with what each read, the
// indexes the pieces share, and the graph assembled from them. A state is never changed once a
// Graph holds it: an update builds the next one in persistent maps, sharing what it leaves alone.
type state struct {
	opts Options
	// files is the tree: path to content.
	files pmap[fileEntry]
	// frags is every piece of the builder in use, by ref: "<class>|<key>" (fragment classes).
	frags pmap[*frag]
	// deps indexes the frags by the tokens they read: what a changed input draws again.
	deps pmap[pmap[struct{}]]

	// What the frags share. Each is kept up to date as frags come and go.
	objects pmap[objRec]   // document or rendered object, by node ID
	named   pmap[[]string] // kind/name: the documents and render-target objects of that name
	builds  pmap[string]   // directory: its kustomization file
	roots   pmap[struct{}] // render targets
	// targetBuilds are the builds a GitTarget's writer makes: each render target of its folder
	// alone (TreeRenderer.RenderTargetsUnder), drawn whether or not a root of the tree includes it.
	targetBuilds pmap[struct{}]
	fileReads    pmap[[]buildRead] // file: the builds whose kustomization names it
	readers      pmap[[]buildRead] // build: the builds whose kustomization names it
	components   pmap[[]string]    // build: the component builds it includes
	cross        pmap[[]string]    // build: its cross-object features, and objects without an origin
	chains       pmap[string]      // build: crossObjectChain, as a token value
	recordedBy   pmap[[]string]    // file: the render targets kustomize recorded reading it
	users        pmap[int]         // build key: the render target, GitTarget and deployer instances using it
	spawns       pmap[instance]    // chain: the instance its parent starts
	covers       pmap[[]coverRec]  // build or document a deployer applies: who applies it
	kept         pmap[bool]        // entry: applied by hand (keptEntries)
	matched      pmap[int]         // .argocd-source file: how many Applications read it
	declared     pmap[int]         // applier and path (Applier.nodeKey): how many instances of the tree declare it

	// rend is the renderer of this lineage of graphs, and which state it renders (rendererSlot).
	rend *rendererSlot

	// The assembled graph.
	nodes   pmap[nodeCount]
	edges   pmap[int]
	out, in pmap[[]Edge]
	gaps    pmap[[]Gap]
	content pmap[string]
}

// rendererSlot holds the renderer a lineage of graphs shares. The renderer keeps what it parsed and
// prepared, and an update patches it with the changed files (TreeRenderer.Update), so it renders
// the tree of one state at a time: at. An update from that state takes it over; an update from any
// other state, such as a second candidate built from the same graph, builds a renderer of its own.
// Only one goroutine builds the graphs of a lineage (Graph.Apply, Graph.WithOptions).
type rendererSlot struct {
	r  *manifestanalyzer.TreeRenderer
	at *state
	// failed are the files a read on demand failed for while a graph was drawn.
	failed *failedReads
}

// failedReads notes the files that could not be read on demand, and may be read another time: what was
// drawn without them is drawn again once they are named again (fileEntry.retry).
type failedReads struct {
	mu    sync.Mutex
	paths map[string]struct{}
}

func (f *failedReads) note(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paths == nil {
		f.paths = map[string]struct{}{}
	}
	f.paths[p] = struct{}{}
}

// take returns the files noted so far, and forgets them.
func (f *failedReads) take() map[string]struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	paths := f.paths
	f.paths = nil
	return paths
}

// fileEntry is one file of the tree: its content, the identity of the content, and the blob it
// was read from when a change named one.
type fileEntry struct {
	content []byte
	sum     string
	blob    string
	// onDemand says content is not held: the file is known by its blob, and read when something asks
	// for its bytes (state.bytesOf). It is every file that cannot hold manifests by its name, and
	// every large one that could and does not (updateFiles).
	onDemand bool
	// unread says why the content could not be read, nil when it could. tooLarge says the reason is
	// its size, so reading it again would give the same answer.
	unread   error
	tooLarge bool
	// retry says a read of an onDemand file failed while the graph was drawn, and may succeed another
	// time. tries counts the times it was named again for that: it is part of sum, so that what was
	// drawn without the content is drawn again.
	retry bool
	tries int
}

// maxIdleBytes is the largest YAML or JSON file whose content the graph holds although it declares
// no object, such as a values file. A larger one, such as a package lock or a data set, is read
// again when a piece asks for it.
const maxIdleBytes = 16 << 10

func newFileEntry(content []byte) fileEntry {
	sum := sha256.Sum256(content)
	return fileEntry{content: content, sum: string(sum[:])}
}

// entryOf is the file a change leaves: its content as given, or read from its blob. A file named by
// its blob that cannot hold manifests is not read.
func entryOf(c FileChange, read BlobReader) fileEntry {
	if c.Content == nil && c.Blob != "" && !isManifestPath(c.Path) {
		return fileEntry{sum: "blob:" + c.Blob, blob: c.Blob, onDemand: true}
	}
	content, err := contentOf(c, read)
	if err != nil {
		return unreadEntry(c.Blob, err)
	}
	e := newFileEntry(content)
	if c.Blob != "" {
		e.sum, e.blob = "blob:"+c.Blob, c.Blob
	}
	return e
}

// contentOf is the content a change leaves: as given, or read from its blob.
func contentOf(c FileChange, read BlobReader) ([]byte, error) {
	if c.Content != nil || c.Blob == "" {
		return c.Content, nil
	}
	return readBlob(read, c.Path, c.Blob)
}

// readBlob reads the file at p by its blob, never more than the operator reads of such a file.
func readBlob(read BlobReader, p, blob string) ([]byte, error) {
	if read == nil {
		return nil, errors.New("no reader for blob " + blob)
	}
	return read(blob, manifestanalyzer.MaxFileBytes(p))
}

// bytesOf is the content of a file of the tree, read now when the graph holds only its blob.
func (s *state) bytesOf(p string, e fileEntry) ([]byte, error) {
	switch {
	case e.unread != nil:
		return nil, e.unread
	case e.onDemand:
		return readBlob(s.opts.Read, p, e.blob)
	}
	return e.content, nil
}

// rendererChange is the file at p as the renderer is given it: its content, or its blob when the graph
// does not hold the content, so that a build that opens the file reads it, or fails with why it
// cannot.
func (s *state) rendererChange(p string) manifestanalyzer.FileChange {
	e, held := s.files.get(p)
	c := manifestanalyzer.FileChange{Path: p, Content: e.content, Removed: !held}
	if e.onDemand || e.unread != nil {
		c.Blob = e.blob
	}
	return c
}

// unreadEntry is a file whose blob could not be read. Its identity is not the blob's: once the
// blob reads, the file's content changes, and with it every piece that read the file.
func unreadEntry(blob string, err error) fileEntry {
	return fileEntry{
		sum: "unread:" + blob + "\x00" + err.Error(), blob: blob, unread: err,
		tooLarge: manifestanalyzer.IsFileTooLarge(err),
	}
}

// objRec is an object a reference can resolve to: a document or a rendered object.
type objRec struct {
	obj    *unstructured.Unstructured
	digest string
}

type nodeCount struct {
	kind  NodeKind
	count int
}

// coverRec is one deployer instance applying a build or a document: what keeps it from being an
// entry of its own (keptEntries, drawPromotion).
type coverRec struct {
	// key is what is applied: "build:<dir>", or a document node.
	key          string
	entry, chain string
	// by are the nodes that decide it: the deployer's declaration, and its source when it has one.
	by []string
}

// frag is one piece of the builder: a file, a build, a deployer instance, and so on (the classes
// below). It owns its drawings, what its readers need from it, and the pieces of its drawing that
// an update may take over one by one.
type frag struct {
	ref  string
	head *drawing
	// pieces are the parts drawn per object: what a build renders, what a deployer applies.
	pieces []*piece
	// base is what a deployer instance draws into the graph of the tree, in use whether or not its
	// entry is applied by hand.
	base *drawing
	// entry is the entry a deployer instance belongs to: its head and pieces are in use only
	// while that entry is kept.
	entry string

	// file
	docs []sourceDoc
	sum  string
	// decl
	reads []buildRead
	comps []string
	cross []string
	// named is every local entry the kustomization names, found in the tree or not, and whether it
	// names an input whose own reads the graph does not list (a generator, transformer or validator
	// configuration, a Helm chart). A failed build reads no more than this (Graph.mayRead).
	named      []buildRead
	opensOther bool
	// gens are the kustomization's generator entries (Graph.GeneratorInputs).
	gens []generatorDecl
	// render
	spec  renderSpec
	res   *renderResult
	ids   []string
	notes []string
	// entry
	insts []instance
	order string
	// instance
	in       *instance
	covers   []coverRec
	matched  []string
	requests []string
	// derived
	sig string
}

// piece is the part of a frag drawn for one object, taken over by an update when its signature
// and its reads are unchanged.
type piece struct {
	key   string
	sig   string
	d     *drawing
	spawn *instance
	// t and tkey are what a deployer's transform made of the object, and from what.
	t    transformed
	tkey string
}

// Fragment classes: the prefix of a frag's ref.
const (
	fragFile       = "file|"
	fragDecl       = "decl|"
	fragRender     = "render|"
	fragChart      = "chart|"
	fragDocDep     = "docdep|"
	fragTarget     = "target|"
	fragEntry      = "entry|"
	fragInst       = "inst|"
	fragRoute      = "route|"
	fragUnconsumed = "unconsumed|"
	fragChartGap   = "chartgap|"
	fragOverride   = "override|"
	fragPromotion  = "promotion|"
)

// drawings lists every drawing of a frag.
func (f *frag) drawings() []*drawing {
	var out []*drawing
	if f.head != nil {
		out = append(out, f.head)
	}
	for _, p := range f.pieces {
		out = append(out, p.d)
	}
	if f.base != nil {
		out = append(out, f.base)
	}
	return out
}

// inUse lists the drawings of a frag that are part of the graph: an instance's head and pieces
// only while its entry is kept.
func (f *frag) inUse(kept bool) []*drawing {
	if f.entry == "" || kept {
		return f.drawings()
	}
	if f.base == nil {
		return nil
	}
	return []*drawing{f.base}
}

// ---------------------------------------------------------------------------------------------
// Assembly: the graph is the union of the drawings in use. A node, edge or gap drawn by several
// drawings stays while one of them is in use.

func edgeKey(e Edge) string {
	return e.From + "\x00" + string(e.Kind) + "\x00" + e.To + "\x00" + e.Evidence
}

// assembler applies drawings to a state's graph, and notes what changed for the pieces that
// read the graph itself (tokOut).
type assembler struct {
	s     *state
	dirty func(token string)
	// ownOut and ownIn are the nodes whose edge lists this assembly made: no graph before it holds
	// them, so it inserts and drops in place. Copying a list on every edge would cost the square of
	// a node's edges, and a cluster root that applies every app has an edge per app.
	ownOut, ownIn map[string]struct{}
}

func (a *assembler) add(d *drawing) {
	for _, n := range d.nodes {
		c, _ := a.s.nodes.get(n.id)
		a.s.nodes = a.s.nodes.set(n.id, nodeCount{kind: n.kind, count: c.count + 1})
	}
	for _, e := range d.edges {
		a.incEdge(e)
	}
	for _, gap := range d.gaps {
		a.s.gaps = a.s.gaps.set(gap.Node, insertedGap(a.s.gaps.at(gap.Node), gap))
	}
	for id, sum := range d.content {
		a.s.content = a.s.content.set(id, sum)
	}
}

func (a *assembler) remove(d *drawing) {
	for _, n := range d.nodes {
		c, _ := a.s.nodes.get(n.id)
		if c.count <= 1 || fault(faultSharedEdgeDropped) {
			a.s.nodes = a.s.nodes.del(n.id)
			continue
		}
		a.s.nodes = a.s.nodes.set(n.id, nodeCount{kind: n.kind, count: c.count - 1})
	}
	for _, e := range d.edges {
		a.decEdge(e)
	}
	for _, gap := range d.gaps {
		rest := removedGap(a.s.gaps.at(gap.Node), gap)
		if len(rest) == 0 {
			a.s.gaps = a.s.gaps.del(gap.Node)
			continue
		}
		a.s.gaps = a.s.gaps.set(gap.Node, rest)
	}
	for id := range d.content {
		a.s.content = a.s.content.del(id)
	}
}

// insertedGap is gaps, sorted by reason, with one more gap.
func insertedGap(gaps []Gap, gap Gap) []Gap {
	out := make([]Gap, 0, len(gaps)+1)
	i := sort.Search(len(gaps), func(i int) bool { return gaps[i].Reason >= gap.Reason })
	out = append(out, gaps[:i]...)
	out = append(out, gap)
	return append(out, gaps[i:]...)
}

// removedGap is gaps with one copy of gap fewer.
func removedGap(gaps []Gap, gap Gap) []Gap {
	for i, g := range gaps {
		if g == gap {
			return append(append([]Gap(nil), gaps[:i]...), gaps[i+1:]...)
		}
	}
	return gaps
}

// incEdge adds one owner of an edge; the first owner puts it in the graph, with the edges its
// documents draw when it comes from a file read whole (wholeFile).
func (a *assembler) incEdge(e Edge) {
	key := edgeKey(e)
	n, _ := a.s.edges.get(key)
	a.s.edges = a.s.edges.set(key, n+1)
	if n > 0 {
		return
	}
	a.s.out = a.insert(a.s.out, &a.ownOut, e.From, e, outLess)
	a.s.in = a.insert(a.s.in, &a.ownIn, e.To, e, inLess)
	a.noteOut(e.From)
	if file, ok := wholeFile(e); ok {
		for _, d := range a.s.fileDocs(file) {
			a.incEdge(wholeFileEdge(d, e))
		}
	}
}

// decEdge drops one owner of an edge; the last one takes it out of the graph.
func (a *assembler) decEdge(e Edge) {
	key := edgeKey(e)
	n, _ := a.s.edges.get(key)
	if n > 1 && !fault(faultSharedEdgeDropped) {
		a.s.edges = a.s.edges.set(key, n-1)
		return
	}
	if n == 0 {
		return
	}
	a.s.edges = a.s.edges.del(key)
	a.s.out = a.drop(a.s.out, a.ownOut, e.From, e)
	a.s.in = a.drop(a.s.in, a.ownIn, e.To, e)
	a.noteOut(e.From)
	if file, ok := wholeFile(e); ok {
		for _, d := range a.s.fileDocs(file) {
			a.decEdge(wholeFileEdge(d, e))
		}
	}
}

// redoWholeFile moves the edges a file's documents draw for its whole-file reads from the
// documents it held to the ones it holds.
func (a *assembler) redoWholeFile(file string, before, after []string) {
	for _, e := range slices.Clone(a.s.out.at(string(KindFile) + ":" + file)) {
		if _, ok := wholeFile(e); !ok {
			continue
		}
		for _, d := range before {
			a.decEdge(wholeFileEdge(d, e))
		}
		for _, d := range after {
			a.incEdge(wholeFileEdge(d, e))
		}
	}
}

// noteOut marks what reads the edges leaving a node: the file whose documents it is part of, or
// a chart.
func (a *assembler) noteOut(from string) {
	switch {
	case strings.HasPrefix(from, string(KindFile)+":"):
		a.dirty(tokOut + strings.TrimPrefix(from, string(KindFile)+":"))
	case strings.HasPrefix(from, string(KindDocument)+":"):
		file, _, _ := strings.Cut(strings.TrimPrefix(from, string(KindDocument)+":"), "#")
		a.dirty(tokOut + file)
	case strings.HasPrefix(from, string(KindChart)+":"):
		a.dirty(tokOut + from)
	}
}

// wholeFile reports an edge from a file a reader reads as a whole (a patch kustomize recorded
// reading, a chart template, a values file), and the file. A change to one document of a file is
// named by the document, not the file (ChangedNodes), so an edge from the file alone would never
// be walked: every document of the file draws the same edge. A file read as resources is not read
// whole: its documents are routed by provenance (routeFile).
func wholeFile(e Edge) (string, bool) {
	file, isFile := strings.CutPrefix(e.From, string(KindFile)+":")
	if !isFile || e.Kind == EdgeContains || isResourceRead(e) || fault(faultNoWholeFileRouting) {
		return "", false
	}
	return file, true
}

func wholeFileEdge(doc string, e Edge) Edge {
	return Edge{From: doc, To: e.To, Kind: e.Kind, Evidence: e.Evidence + " (the file is read whole)"}
}

// fileDocs lists the document nodes of a file.
func (s *state) fileDocs(file string) []string {
	f, ok := s.frags.get(fragFile + file)
	if !ok {
		return nil
	}
	out := make([]string, len(f.docs))
	for i, d := range f.docs {
		out[i] = d.id
	}
	return out
}

func outLess(a, b Edge) bool {
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.To != b.To {
		return a.To < b.To
	}
	return a.Evidence < b.Evidence
}

func inLess(a, b Edge) bool {
	if a.From != b.From {
		return a.From < b.From
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.Evidence < b.Evidence
}

// insert adds e to node's sorted edge list in m: in place when this assembly made the list, into a
// copy it then owns otherwise.
func (a *assembler) insert(
	m pmap[[]Edge], own *map[string]struct{}, node string, e Edge, less func(a, b Edge) bool,
) pmap[[]Edge] {
	edges := m.at(node)
	if _, owned := (*own)[node]; !owned && !fault(faultEdgeListsInPlace) {
		if *own == nil {
			*own = map[string]struct{}{}
		}
		(*own)[node] = struct{}{}
		return m.set(node, insertedEdge(edges, e, less))
	}
	i := sort.Search(len(edges), func(i int) bool { return !less(edges[i], e) })
	edges = append(edges, Edge{})
	copy(edges[i+1:], edges[i:])
	edges[i] = e
	return m.set(node, edges)
}

// drop takes e out of node's edge list in m: in place when this assembly made the list.
func (a *assembler) drop(m pmap[[]Edge], own map[string]struct{}, node string, e Edge) pmap[[]Edge] {
	if _, owned := own[node]; !owned && !fault(faultEdgeListsInPlace) {
		return dropEdge(m, node, e)
	}
	edges := m.at(node)
	i := slices.Index(edges, e)
	switch {
	case i < 0:
		return m
	case len(edges) == 1:
		delete(own, node)
		return m.del(node)
	}
	return m.set(node, slices.Delete(edges, i, i+1))
}

func insertedEdge(edges []Edge, e Edge, less func(a, b Edge) bool) []Edge {
	i := sort.Search(len(edges), func(i int) bool { return !less(edges[i], e) })
	out := make([]Edge, 0, len(edges)+1)
	out = append(out, edges[:i]...)
	out = append(out, e)
	return append(out, edges[i:]...)
}

func dropEdge(m pmap[[]Edge], node string, e Edge) pmap[[]Edge] {
	edges := m.at(node)
	for i, x := range edges {
		if x == e {
			if len(edges) == 1 {
				return m.del(node)
			}
			return m.set(node, append(append([]Edge(nil), edges[:i]...), edges[i+1:]...))
		}
	}
	return m
}
