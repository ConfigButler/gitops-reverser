// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// What the explorer test (explorer_page_test.go, package depgraph_test) needs from this package's
// own tests: the described scenarios played commit by commit with the output model's verdict, and
// the corpus fixtures. It lives outside the package because the explorer imports depgraph.

// ScenarioRun is one described scenario, played.
type ScenarioRun struct {
	Name, Folder, Title, About string
	Tree                       *Graph
	Commits                    []ScenarioCommit
}

// ScenarioCommit is one commit of a scenario: the graphs around it and the output model's verdict.
type ScenarioCommit struct {
	Before, After              *Graph
	Changes                    []FileChange
	Changed, Rechecked, Missed []string
	Class                      string
	Expect                     []string
}

// PlayScenarios plays every described scenario as TestScenarios does, keeping each graph. The
// graph after a commit is the one Apply builds from the graph before.
func PlayScenarios(t testing.TB) []ScenarioRun {
	var out []ScenarioRun
	for _, sc := range loadScenarios(t) {
		folder, _, _ := strings.Cut(sc.name, "/")
		run := ScenarioRun{Name: sc.name, Folder: folder, Title: sc.title, About: sc.about}
		tree := sc.tree
		files := coverageFiles(tree)
		g := New(files, Options{SelfURLs: sc.self})
		run.Tree = g
		before := oracleOutputs(files, sc.self)
		for _, c := range sc.commits {
			tree = applyCommit(tree, c)
			afterFiles := coverageFiles(tree)
			after := oracleOutputs(afterFiles, sc.self)
			changes := Diff(files, afterFiles)
			gAfter := g.Apply(changes)
			reached, _, gaps := Settle(g.ChangedNodes(changes), g, gAfter)
			var s mutationResult
			s.compare(before, after, attribute(gaps, g, gAfter), setOf(reached))
			s.classify(g.GapsReached(reached), gaps)
			run.Commits = append(run.Commits, ScenarioCommit{
				Before: g, After: gAfter, Changes: changes,
				Changed: s.changed, Rechecked: s.rechecked, Missed: s.missed, Class: string(s.class),
				Expect: expectLines(c.expect),
			})
			g, files, before = gAfter, afterFiles, after
		}
		out = append(out, run)
	}
	return out
}

func expectLines(e scenarioExpect) []string {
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

// CorpusFixture is one fixture of the layout corpus and its graph.
type CorpusFixture struct {
	// Name is "<tier>/<fixture>".
	Name  string
	Graph *Graph
}

// CorpusFixtures builds the graph of every layout fixture, as TestCorpus does.
func CorpusFixtures(t testing.TB) []CorpusFixture {
	root := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts")
	var out []CorpusFixture
	for _, dir := range fixtureDirs(t, root) {
		rel, err := filepath.Rel(root, dir)
		require.NoError(t, err)
		files, err := ReadTreeFiles(os.DirFS(dir))
		require.NoError(t, err)
		out = append(
			out,
			CorpusFixture{Name: filepath.ToSlash(rel), Graph: New(files, Options{SelfURLs: corpusSelfURLs})},
		)
	}
	return out
}
