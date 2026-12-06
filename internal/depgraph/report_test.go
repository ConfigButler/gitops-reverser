// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"bytes"
	"fmt"
	"strings"
)

// ---------------------------------------------------------------------------------------------
// The diagnostic export.

// WriteReport writes the graph as text: a summary, the inputs no commit controls, the
// sources more than one deployer or build depends on, what each deployer depends on outside the
// tree, every gap, and then every edge. It is the "diagnostic graph export" of the proposal,
// meant to be diffed.
func WriteReport(g *Graph) []byte {
	nodeCounts := make(map[string]int)
	for _, k := range g.Nodes() {
		nodeCounts[string(k)]++
	}
	edgeCounts := make(map[string]int)
	for _, e := range g.Edges() {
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
		{"incomplete", incomplete(g)},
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
	for _, k := range sortedKeys(counts) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	return strings.Join(parts, " ")
}

func (g *Graph) outside(id string) bool {
	return g.Nodes()[id] == KindCluster || g.Nodes()[id] == KindExternal
}

// outsideInputs lists every input no commit controls, with the deployers and expanded output
// a change in it reaches.
func (g *Graph) outsideInputs() []string {
	var out []string
	for _, id := range sortedKeys(g.Nodes()) {
		if !g.outside(id) {
			continue
		}
		var reached []string
		for _, d := range g.Dependents(id) {
			if g.Nodes()[d] == KindDeployer || g.Nodes()[d] == KindExpanded {
				reached = append(reached, d)
			}
		}
		out = append(out, fmt.Sprintf("%s -> %v", id, reached))
	}
	return out
}

// deployerLines lists each deployer with how many objects it applies and the inputs outside the
// tree that reach it or what it materialises.
func (g *Graph) deployerLines() []string {
	var out []string
	for _, id := range sortedKeys(g.Nodes()) {
		if g.Nodes()[id] != KindDeployer {
			continue
		}
		ext := g.outsideInputsOf(id)
		applied := 0
		for _, e := range g.inEdges(id) {
			if e.Kind == EdgeApplies {
				applied++
			}
		}
		out = append(out, fmt.Sprintf("%s applies %d object(s); outside inputs %v", id, applied, ext))
	}
	return out
}

// outsideInputsOf lists the inputs outside the tree that reach a deployer or what it materialises.
func (g *Graph) outsideInputsOf(id string) []string {
	ext := map[string]struct{}{}
	for _, n := range append([]string{id}, g.Dependents(id, EdgeProduces)...) {
		if n != id && g.Nodes()[n] != KindExpanded {
			continue
		}
		for _, src := range g.Sources(n) {
			if g.outside(src) {
				ext[src] = struct{}{}
			}
		}
	}
	return sortedKeys(ext)
}

func (g *Graph) edgeLines() []string {
	out := make([]string, 0, len(g.Edges()))
	for _, e := range g.Edges() {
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
func (g *Graph) sharedSources() []string {
	var out []string
	for _, id := range sortedKeys(g.Nodes()) {
		if g.Nodes()[id] != KindFile {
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
func (g *Graph) contentReach(id string) ([]string, []string) {
	deployers := map[string]struct{}{}
	builds := map[string]struct{}{}
	seen := map[string]struct{}{id: {}}
	queue := []string{id}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range g.outEdges(cur) {
			if _, ok := seen[e.To]; ok || !carriesContent(e) {
				continue
			}
			seen[e.To] = struct{}{}
			if g.Nodes()[e.To] == KindDeployer {
				deployers[e.To] = struct{}{}
				continue
			}
			if g.Nodes()[e.To] == KindRendered {
				root, _, _ := strings.Cut(strings.TrimPrefix(e.To, "rendered:"), "|")
				builds[root] = struct{}{}
			}
			queue = append(queue, e.To)
		}
	}
	return sortedKeys(deployers), sortedKeys(builds)
}

func carriesContent(e Edge) bool {
	if strings.HasPrefix(e.Evidence, "declares") {
		return false
	}
	return e.Kind == EdgeContains || e.Kind == EdgeReads || e.Kind == EdgeProduces ||
		e.Kind == EdgeSupplies || e.Kind == EdgeApplies
}
