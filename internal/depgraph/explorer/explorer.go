// SPDX-License-Identifier: Apache-2.0

// Package explorer turns dependency graphs into the graph explorer: one self-contained HTML page
// that draws a graph in layers, from Git files to what gets applied, and steps through commits to
// show what each one changed, what it reaches and where the walk settles.
//
// The data comes from a Git repository's history (FromGit), a directory (FromDir), or a caller
// that builds the states itself (TreeState, CommitState), such as the depgraph tests, which add
// what their output model says changed.
package explorer

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"unicode/utf8"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
)

//go:embed explorer.html
var pageTemplate []byte

// dataSlot is where the page template takes its data.
const dataSlot = "/*GRAPH-DATA*/null"

// FileLimit is the most of one file the page carries: enough to read a manifest, not an archive.
const FileLimit = 16 << 10

// Data is everything one page shows.
type Data struct {
	// Title heads the page.
	Title string `json:"title"`
	// Source says where the graphs come from: a repository path, a test run.
	Source string  `json:"source,omitempty"`
	Graphs []Graph `json:"graphs"`
}

// Graph is one tree and the commits that follow it.
type Graph struct {
	// Name identifies the graph on the page and in its URL.
	Name string `json:"name"`
	// Group puts graphs together in the picker.
	Group  string  `json:"group"`
	Title  string  `json:"title"`
	About  string  `json:"about,omitempty"`
	States []State `json:"states"`
}

// State is the graph of one revision: the tree, or the tree after one commit.
type State struct {
	// Label names the revision on its button: "Tree", "Commit 1", a short commit hash.
	Label string `json:"label"`
	// Message is the commit message's first line, when there is one.
	Message string `json:"message,omitempty"`
	// Nodes are [id, kind]; Edges [from, to, kind, evidence]; Gaps [node, reason].
	Nodes [][2]string `json:"nodes"`
	Edges [][4]string `json:"edges"`
	Gaps  [][2]string `json:"gaps,omitempty"`
	// RemovedNodes and RemovedEdges are what the revision before holds and this one does not.
	RemovedNodes [][2]string `json:"removedNodes,omitempty"`
	RemovedEdges [][4]string `json:"removedEdges,omitempty"`
	// Files are the files this revision wrote: every file of the tree the graph has a node for, and
	// every file a commit changed. A removed file is null; a file the graph does not read is
	// listed without its content.
	Files map[string]*string `json:"files"`
	// NewlyRead are the files the commit left as they were that its graph reads and the graph
	// before did not, such as a file a new generator names: no revision before showed their
	// content.
	NewlyRead map[string]*string `json:"newlyRead,omitempty"`
	Commit    *Commit            `json:"commit,omitempty"`
}

// Commit is what one commit did to the graph.
type Commit struct {
	// ChangedNodes are where the commit starts; Reached what Settle walks to; Settled where it
	// stops, because a re-render came out the same.
	ChangedNodes []string `json:"changedNodes"`
	Reached      []string `json:"reached"`
	Settled      []string `json:"settled"`
	// Gaps are the gaps the commit reaches, as "<node>: <reason>".
	Gaps []string `json:"gaps"`
	Work Work     `json:"work"`
	// Model is what an output model says the commit changed, when a caller has one.
	Model *Model `json:"model,omitempty"`
}

// Work is what Apply drew again to build the commit's graph from the graph before.
type Work struct {
	FilesParsed        int `json:"filesParsed"`
	BuildsRendered     int `json:"buildsRendered"`
	ObjectsTransformed int `json:"objectsTransformed"`
	Drawn              int `json:"drawn"`
}

// Model is what the depgraph tests' output model says a commit changed.
type Model struct {
	// Changed are the outputs that changed; Rechecked the ones Settle re-checks; Missed the
	// changed ones neither reached nor excused by a gap.
	Changed   []string `json:"changed"`
	Rechecked []string `json:"rechecked"`
	Missed    []string `json:"missed"`
	// Class is exact, widened, fallback, breaks or none.
	Class string `json:"class"`
	// Expect is what the scenario's author wrote down.
	Expect []string `json:"expect,omitempty"`
}

// Page is the explorer with data filled in.
func Page(data Data) ([]byte, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	if bytes.Count(pageTemplate, []byte(dataSlot)) != 1 {
		return nil, errors.New("explorer.html must hold one data slot")
	}
	// json.Marshal escapes <, > and &, so the data cannot close the script it sits in.
	return bytes.Replace(pageTemplate, []byte(dataSlot), raw, 1), nil
}

// TreeState is the first revision of a graph: the graph and the files of its tree it has a node
// for. A file the graph does not read, such as source code, is left out.
func TreeState(g *depgraph.Graph, label string) State {
	st := graphState(g)
	st.Label = label
	st.Files = map[string]*string{}
	nodes := g.Nodes()
	for _, f := range g.Files() {
		if _, ok := nodes[fileNode+f.Path]; ok {
			st.Files[f.Path] = Text(f.Content)
		}
	}
	return st
}

// fileNode is the prefix of a file's node ID.
const fileNode = string(depgraph.KindFile) + ":"

// notRead is what the page shows for a file the graph has no node for.
const notRead = "(the graph does not read this file)"

// CommitState is the revision a commit makes: the graph after it, with what it removed from the
// graph before, the files it wrote, the files its graph starts to read, and what it reaches. after
// must be the graph of before's tree with changes applied.
func CommitState(before, after *depgraph.Graph, changes []depgraph.FileChange, label string) State {
	st := graphState(after)
	st.Label = label
	st.RemovedNodes, st.RemovedEdges = removed(before, after)
	var resolved []depgraph.FileChange
	st.Files, st.NewlyRead, resolved = commitFiles(before, after, changes)
	changed := before.ChangedNodes(resolved)
	reached, settled, gaps := depgraph.Settle(changed, before, after)
	var reasons []string
	for _, gap := range gaps {
		reasons = append(reasons, gap.Node+": "+gap.Reason)
	}
	w := after.Work()
	st.Commit = &Commit{
		ChangedNodes: nonNil(changed), Reached: nonNil(reached), Settled: nonNil(settled),
		Gaps: nonNil(distinct(reasons)),
		Work: Work{FilesParsed: w.FilesParsed, BuildsRendered: w.BuildsRendered,
			ObjectsTransformed: w.ObjectsTransformed, Drawn: w.Drawn},
	}
	return st
}

// commitFiles is what a commit's revision shows of its files: the files it wrote, and the files it
// left as they were that the graph after reads and the graph before did not. It returns those
// two, and the changes with the content the graph after read from their blobs, so ChangedNodes
// need not read them a second time.
func commitFiles(
	before, after *depgraph.Graph, changes []depgraph.FileChange,
) (map[string]*string, map[string]*string, []depgraph.FileChange) {
	content := map[string][]byte{}
	for _, f := range after.Files() {
		content[f.Path] = f.Content
	}
	written := map[string]*string{}
	nodes := after.Nodes()
	resolved := make([]depgraph.FileChange, 0, len(changes))
	for _, c := range changes {
		switch _, read := nodes[fileNode+c.Path]; {
		case c.Removed:
			written[c.Path] = nil
		case read:
			written[c.Path] = Text(content[c.Path])
		default:
			s := notRead
			written[c.Path] = &s
		}
		if !c.Removed && c.Content == nil {
			c.Content = content[c.Path]
		}
		resolved = append(resolved, c)
	}
	var newlyRead map[string]*string
	wasRead := before.Nodes()
	for _, f := range after.Files() {
		_, read := nodes[fileNode+f.Path]
		_, readBefore := wasRead[fileNode+f.Path]
		if _, ok := written[f.Path]; read && !readBefore && !ok {
			if newlyRead == nil {
				newlyRead = map[string]*string{}
			}
			newlyRead[f.Path] = Text(f.Content)
		}
	}
	return written, newlyRead, resolved
}

func graphState(g *depgraph.Graph) State {
	st := State{Nodes: [][2]string{}, Edges: [][4]string{}}
	nodes := g.Nodes()
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		st.Nodes = append(st.Nodes, [2]string{id, string(nodes[id])})
	}
	for _, e := range g.Edges() {
		st.Edges = append(st.Edges, edge(e))
	}
	for _, gap := range g.Gaps() {
		st.Gaps = append(st.Gaps, [2]string{gap.Node, gap.Reason})
	}
	return st
}

func edge(e depgraph.Edge) [4]string {
	return [4]string{e.From, e.To, string(e.Kind), e.Evidence}
}

// removed is what the graph before holds and the graph after does not.
func removed(before, after *depgraph.Graph) ([][2]string, [][4]string) {
	var nodes [][2]string
	kinds, kept := before.Nodes(), after.Nodes()
	ids := make([]string, 0, len(kinds))
	for id := range kinds {
		if _, ok := kept[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		nodes = append(nodes, [2]string{id, string(kinds[id])})
	}
	keptEdges := map[depgraph.Edge]struct{}{}
	for _, e := range after.Edges() {
		keptEdges[e] = struct{}{}
	}
	var edges [][4]string
	for _, e := range before.Edges() {
		if _, ok := keptEdges[e]; !ok {
			edges = append(edges, edge(e))
		}
	}
	return nodes, edges
}

// Text is a file as the page shows it: its text up to FileLimit, or a note for anything else.
func Text(content []byte) *string {
	var s string
	switch {
	case !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0:
		s = "(binary, " + strconv.Itoa(len(content)) + " bytes)"
	case len(content) > FileLimit:
		s = string(content[:FileLimit]) + "\n... (" + strconv.Itoa(len(content)-FileLimit) + " more bytes)"
	default:
		s = string(content)
	}
	return &s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func distinct(s []string) []string {
	sort.Strings(s)
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}
