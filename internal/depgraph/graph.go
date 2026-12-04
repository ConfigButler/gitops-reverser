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
	// KindDeployer is a Flux or Argo CD object that applies, renders, generates or writes.
	KindDeployer NodeKind = "deployer"
	// KindExpanded is output a controller materialises with no file: a chart release, the
	// Applications an ApplicationSet generates, a ResourceSet's objects.
	KindExpanded NodeKind = "expanded"
	// KindCluster is state read from a cluster that the tree does not hold.
	KindCluster NodeKind = "cluster"
	// KindExternal is a repository, registry or API outside the tree.
	KindExternal NodeKind = "external"
)

// EdgeKind is the relationship an edge records. From is always the side whose change can
// affect To.
type EdgeKind string

// The edge vocabulary of docs/future/spike-2-0-dependency-graph.md, "The map".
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

// Graph is the spike's dependency graph over one tree.
type Graph struct {
	Nodes map[string]NodeKind
	Edges []Edge
	// Incomplete names every place the graph knows it is missing evidence: a build that
	// failed, a binding that could not be resolved, an input set that cannot be enumerated.
	// No path between two nodes proves independence only while this is empty for the region.
	Incomplete []string

	out, in map[string][]int
	seen    map[Edge]struct{}
}

// Options names what the tree is, which a tree cannot say about itself.
type Options struct {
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

// sourceDoc is one parsed YAML document with the node that stands for it.
type sourceDoc struct {
	id   string
	file string
	obj  *unstructured.Unstructured
}

// builder holds the state of one graph build.
type builder struct {
	g     *Graph
	opts  Options
	files []manifestedit.FileContent
	tree  map[string][]byte
	// builds maps each kustomization directory to its kustomization file.
	builds   map[string]string
	renderer *manifestanalyzer.TreeRenderer
	docs     []sourceDoc
	// rendered caches each built directory's outputs by node ID; a failed build maps to nil.
	rendered map[string][]string
	objects  map[string]*unstructured.Unstructured
	// near is the file of the deployer being read: a reference resolves to the candidate
	// nearest to it, a stand-in for the deployment context the tree cannot name.
	near string
}

// New builds the spike's dependency graph over one tree.
func New(files []manifestedit.FileContent, opts Options) *Graph {
	b := &builder{
		g: &Graph{
			Nodes: map[string]NodeKind{},
			out:   map[string][]int{},
			in:    map[string][]int{},
			seen:  map[Edge]struct{}{},
		},
		opts:  opts,
		files: files,
		tree:  contentByPath(files),
		renderer: manifestanalyzer.NewTreeRenderer(files, manifestanalyzer.TreeRenderOptions{
			NotABuild: func(_ string, content []byte) bool { return isFluxKustomizationCR(content) },
		}),
		rendered: map[string][]string{},
		objects:  map[string]*unstructured.Unstructured{},
	}
	b.builds = b.renderer.Builds()
	b.addDocuments()
	b.addBuilds()
	for _, root := range b.renderer.RenderTargets() {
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

func (g *Graph) incompletef(format string, args ...any) {
	g.Incomplete = append(g.Incomplete, fmt.Sprintf(format, args...))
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
