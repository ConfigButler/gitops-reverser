// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// The graph explorer: one self-contained HTML page holding the graph of every described scenario,
// commit by commit, and of every layout fixture. A commit shows the graph after it, with the nodes
// and edges it removed, what it changed, what Settle reaches and where it settles, and the outputs
// the output model says changed. The page is testdata/explorer.html with the data filled in.
//
//	DEPGRAPH_EXPLORER=/tmp/depgraph-explorer.html go test ./internal/depgraph -run TestExplorer

// explorerFileLimit is the most of one file the page carries: enough to read a manifest, not a
// chart archive.
const explorerFileLimit = 16 << 10

type explorerData struct {
	Graphs []explorerGraph `json:"graphs"`
}

type explorerGraph struct {
	Name   string          `json:"name"`
	Group  string          `json:"group"`
	Title  string          `json:"title"`
	About  string          `json:"about,omitempty"`
	States []explorerState `json:"states"`
}

// explorerState is the graph of one revision: the tree, or the tree after one commit.
type explorerState struct {
	Label string `json:"label"`
	// Nodes are [id, kind]; Edges [from, to, kind, evidence]; Gaps [node, reason].
	Nodes [][2]string `json:"nodes"`
	Edges [][4]string `json:"edges"`
	Gaps  [][2]string `json:"gaps,omitempty"`
	// Removed are the nodes and edges of the revision before that this one no longer holds.
	RemovedNodes [][2]string `json:"removedNodes,omitempty"`
	RemovedEdges [][4]string `json:"removedEdges,omitempty"`
	// Files are the files this revision wrote: every file for the tree, the changed ones for a
	// commit. A removed file is null.
	Files  map[string]*string `json:"files"`
	Commit *explorerCommit    `json:"commit,omitempty"`
}

// explorerWork is the Work of the Apply that built a commit's graph from the graph before.
type explorerWork struct {
	FilesParsed        int `json:"filesParsed"`
	BuildsRendered     int `json:"buildsRendered"`
	ObjectsTransformed int `json:"objectsTransformed"`
	Drawn              int `json:"drawn"`
}

// explorerCommit is what one commit did, as the scenario tests measure it.
type explorerCommit struct {
	ChangedNodes []string `json:"changedNodes"`
	Reached      []string `json:"reached"`
	Settled      []string `json:"settled"`
	// Changed are the outputs the output model says changed; Rechecked the ones Settle re-checks;
	// Missed the changed ones neither reached nor excused by a gap.
	Changed   []string     `json:"changed"`
	Rechecked []string     `json:"rechecked"`
	Missed    []string     `json:"missed"`
	Gaps      []string     `json:"gaps"`
	Class     string       `json:"class"`
	Work      explorerWork `json:"work"`
	Expect    []string     `json:"expect,omitempty"`
}

func TestExplorer(t *testing.T) {
	out := os.Getenv("DEPGRAPH_EXPLORER")
	if out == "" {
		t.Skip("set DEPGRAPH_EXPLORER=<file.html> to write the graph explorer")
	}
	var data explorerData
	for _, sc := range loadScenarios(t) {
		data.Graphs = append(data.Graphs, explorerScenario(sc))
	}
	root := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts")
	for _, dir := range fixtureDirs(t, root) {
		rel, err := filepath.Rel(root, dir)
		require.NoError(t, err)
		rel = filepath.ToSlash(rel)
		files, err := ReadTreeFiles(os.DirFS(dir))
		require.NoError(t, err)
		tier, _, _ := strings.Cut(rel, "/")
		data.Graphs = append(data.Graphs, explorerGraph{
			Name: "corpus/" + rel, Group: "Layout corpus: " + tier, Title: rel,
			States: []explorerState{explorerTree(New(files, Options{SelfURLs: corpusSelfURLs}), files)},
		})
	}
	page, err := os.ReadFile(filepath.Join("testdata", "explorer.html"))
	require.NoError(t, err)
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	const slot = "/*GRAPH-DATA*/null"
	require.Equal(t, 1, bytes.Count(page, []byte(slot)), "testdata/explorer.html holds one data slot")
	page = bytes.Replace(page, []byte(slot), raw, 1)
	require.NoError(t, os.WriteFile(out, page, 0o600))
	t.Logf("wrote %s: %d graphs, %d KB", out, len(data.Graphs), len(page)>>10)
}

// explorerScenario plays a scenario as runScenario does, and keeps each revision's graph.
func explorerScenario(sc scenario) explorerGraph {
	folder, _, _ := strings.Cut(sc.name, "/")
	eg := explorerGraph{Name: sc.name, Group: "Scenarios: " + folder, Title: sc.title, About: sc.about}
	opts := Options{SelfURLs: sc.self}
	tree := sc.tree
	files := coverageFiles(tree)
	g := New(files, opts)
	before := oracleOutputs(files, sc.self)
	eg.States = append(eg.States, explorerTree(g, files))
	for i, c := range sc.commits {
		tree = applyCommit(tree, c)
		afterFiles := coverageFiles(tree)
		after := oracleOutputs(afterFiles, sc.self)
		changes := Diff(files, afterFiles)
		applied := g.Apply(changes)
		gAfter := New(afterFiles, opts)
		changedNodes := changedNodes(files, afterFiles)
		reached, settled, gaps := Settle(changedNodes, g, gAfter)
		var s mutationResult
		s.compare(before, after, attribute(gaps, g, gAfter), setOf(reached))
		s.classify(g.GapsReached(reached), gaps)

		st := explorerGraphState(gAfter)
		st.Label = "Commit " + strconv.Itoa(i+1)
		st.RemovedNodes, st.RemovedEdges = explorerRemoved(g, gAfter)
		st.Files = map[string]*string{}
		for _, ch := range changes {
			if ch.Removed {
				st.Files[ch.Path] = nil
				continue
			}
			st.Files[ch.Path] = explorerText(ch.Content)
		}
		var gapReasons []string
		for _, gap := range gaps {
			gapReasons = append(gapReasons, gap.Node+": "+gap.Reason)
		}
		st.Commit = &explorerCommit{
			ChangedNodes: nonNil(changedNodes),
			Reached:      nonNil(reached),
			Settled:      nonNil(settled),
			Changed:      nonNil(s.changed),
			Rechecked:    nonNil(s.rechecked),
			Missed:       nonNil(s.missed),
			Gaps: nonNil(
				dedupeSorted(sortedStrings(gapReasons)),
			),
			Class:  string(s.class),
			Work:   explorerWorkOf(applied.Work()),
			Expect: explorerExpect(c.expect),
		}
		eg.States = append(eg.States, st)
		g, files, before = gAfter, afterFiles, after
	}
	return eg
}

// explorerTree is the first revision: the graph and every file of the tree.
func explorerTree(g *Graph, files []manifestedit.FileContent) explorerState {
	st := explorerGraphState(g)
	st.Label = "Tree"
	st.Files = map[string]*string{}
	for _, f := range files {
		st.Files[filepathToSlash(f.Path)] = explorerText(f.Content)
	}
	return st
}

func explorerGraphState(g *Graph) explorerState {
	var st explorerState
	for _, id := range sortedKeys(g.Nodes()) {
		st.Nodes = append(st.Nodes, [2]string{id, string(g.Nodes()[id])})
	}
	for _, e := range g.Edges() {
		st.Edges = append(st.Edges, explorerEdge(e))
	}
	for _, gap := range g.Gaps() {
		st.Gaps = append(st.Gaps, [2]string{gap.Node, gap.Reason})
	}
	return st
}

func explorerEdge(e Edge) [4]string {
	return [4]string{e.From, e.To, string(e.Kind), e.Evidence}
}

// explorerRemoved is what the graph before holds and the graph after does not.
func explorerRemoved(before, after *Graph) ([][2]string, [][4]string) {
	var nodes [][2]string
	for _, id := range sortedKeys(before.Nodes()) {
		if _, kept := after.Nodes()[id]; !kept {
			nodes = append(nodes, [2]string{id, string(before.Nodes()[id])})
		}
	}
	kept := map[Edge]struct{}{}
	for _, e := range after.Edges() {
		kept[e] = struct{}{}
	}
	var edges [][4]string
	for _, e := range before.Edges() {
		if _, ok := kept[e]; !ok {
			edges = append(edges, explorerEdge(e))
		}
	}
	return nodes, edges
}

func explorerExpect(e scenarioExpect) []string {
	var out []string
	for _, s := range e.changed {
		out = append(out, "changed: "+s)
	}
	for _, s := range e.unchanged {
		out = append(out, "unchanged: "+s)
	}
	for _, s := range e.unreached {
		out = append(out, "unreached: "+s)
	}
	if e.fallback != "" {
		out = append(out, "fallback: "+e.fallback)
	}
	return out
}

// explorerText is a file as the page shows it: text up to the limit, a note for anything else.
func explorerText(content []byte) *string {
	var s string
	switch {
	case !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0:
		s = "(binary, " + strconv.Itoa(len(content)) + " bytes)"
	case len(content) > explorerFileLimit:
		s = string(
			content[:explorerFileLimit],
		) + "\n... (" + strconv.Itoa(
			len(content)-explorerFileLimit,
		) + " more bytes)"
	default:
		s = string(content)
	}
	return &s
}

func explorerWorkOf(w Work) explorerWork {
	return explorerWork(w)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func sortedStrings(s []string) []string {
	sort.Strings(s)
	return s
}
