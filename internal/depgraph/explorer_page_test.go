// SPDX-License-Identifier: Apache-2.0

package depgraph_test

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph/explorer"
)

// TestExplorer writes the graph explorer over every described scenario, commit by commit with the
// output model's verdict, and every layout fixture. cmd/depgraph-explorer draws a repository of
// your own instead.
//
//	DEPGRAPH_EXPLORER=/tmp/depgraph-explorer.html go test ./internal/depgraph -run TestExplorer
func TestExplorer(t *testing.T) {
	out := os.Getenv("DEPGRAPH_EXPLORER")
	if out == "" {
		t.Skip("set DEPGRAPH_EXPLORER=<file.html> to write the graph explorer")
	}
	data := explorer.Data{Title: "Dependency graph explorer", Source: "the depgraph scenarios and layout corpus"}
	for _, run := range depgraph.PlayScenarios(t) {
		g := explorer.Graph{Name: run.Name, Group: "Scenarios: " + run.Folder, Title: run.Title, About: run.About,
			States: []explorer.State{explorer.TreeState(run.Tree, "Tree")}}
		for i, c := range run.Commits {
			st := explorer.CommitState(c.Before, c.After, c.Changes, "Commit "+strconv.Itoa(i+1))
			st.Commit.Model = &explorer.Model{Changed: nonNil(c.Changed), Rechecked: nonNil(c.Rechecked),
				Missed: nonNil(c.Missed), Class: c.Class, Expect: c.Expect}
			g.States = append(g.States, st)
		}
		data.Graphs = append(data.Graphs, g)
	}
	for _, f := range depgraph.CorpusFixtures(t) {
		tier, _, _ := strings.Cut(f.Name, "/")
		data.Graphs = append(data.Graphs, explorer.Graph{Name: "corpus/" + f.Name, Group: "Layout corpus: " + tier,
			Title: f.Name, States: []explorer.State{explorer.TreeState(f.Graph, "Tree")}})
	}
	page, err := explorer.Page(data)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(out, page, 0o600))
	t.Logf("wrote %s: %d graphs, %d KB", out, len(data.Graphs), len(page)>>10)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
