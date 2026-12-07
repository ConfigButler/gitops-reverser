// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Apply is how a caller keeps one graph per tree: the graph of the tree after a commit, from the
// graph before it and the files the commit changed. Every scenario, generated sequence and corpus
// mutation checks it equals New; these tests hold what a caller relies on besides.

// The graph before a commit stays usable after Apply: a caller compares the two (Settle,
// RootsReached), and keeps the one before for a commit that is rolled back.
func TestApply_LeavesTheGraphBeforeAsItWas(t *testing.T) {
	before := coverageFiles(queryTree())
	g := New(before, queryOptions())
	edges, gaps := slices.Clone(g.Edges()), slices.Clone(g.Gaps())

	after := g.Apply([]FileChange{
		{Path: "apps/web/base/config.yaml", Content: []byte(coverageConfigMap("web-config", "", "red"))},
		{Path: "apps/api/deployment.yaml", Removed: true},
		{Path: "apps/api/config.yaml", Content: []byte(coverageConfigMap("api-config", "", "green"))},
	})
	assert.Equal(t, edges, g.Edges())
	assert.Equal(t, gaps, g.Gaps())
	assert.Equal(t, before, g.Files())
	assert.Empty(t, graphDiff(g, New(before, queryOptions())))

	tree := queryTree()
	tree["apps/web/base/config.yaml"] = coverageConfigMap("web-config", "", "red")
	delete(tree, "apps/api/deployment.yaml")
	tree["apps/api/config.yaml"] = coverageConfigMap("api-config", "", "green")
	assert.Equal(t, coverageFiles(tree), after.Files())
	assert.Empty(t, graphDiff(after, New(coverageFiles(tree), queryOptions())))
}

// A change that changes nothing is not a change: a file written with the bytes it holds, a removal
// of a file the tree does not hold. Apply returns the same graph, and ChangedNodes names nothing.
// Of several changes to one path, the last one counts.
func TestApply_ChangesThatChangeNothing(t *testing.T) {
	tree := queryTree()
	g := New(coverageFiles(tree), queryOptions())
	same := []FileChange{
		{Path: "apps/web/base/config.yaml", Content: []byte(tree["apps/web/base/config.yaml"])},
		{Path: "apps/never/there.yaml", Removed: true},
	}
	assert.Same(t, g, g.Apply(same))
	assert.Empty(t, g.ChangedNodes(same))

	writtenBack := []FileChange{
		{Path: "apps/web/base/config.yaml", Content: []byte(coverageConfigMap("web-config", "", "red"))},
		{Path: "apps/web/base/config.yaml", Content: []byte(tree["apps/web/base/config.yaml"])},
	}
	assert.Same(t, g, g.Apply(writtenBack))

	removedThenRestored := []FileChange{
		{Path: "apps/api/deployment.yaml", Removed: true},
		{Path: "apps/api/deployment.yaml", Content: []byte(coverageDeployment("api", "api-config-2"))},
	}
	tree["apps/api/deployment.yaml"] = coverageDeployment("api", "api-config-2")
	assert.Empty(t, graphDiff(g.Apply(removedThenRestored), New(coverageFiles(tree), queryOptions())))
	assert.Equal(t, []string{"doc:apps/api/deployment.yaml#Deployment.apps/api", "file:./**", "file:apps/**",
		"file:apps/api/**"}, g.ChangedNodes(removedThenRestored), "an edit of the document, not a removal")
}

// The same tree in any order is the same graph: the order a caller lists files in, or a Git diff
// names them in, is not an input.
func TestNew_FileOrderIsNotAnInput(t *testing.T) {
	files := coverageFiles(queryTree())
	reversed := slices.Clone(files)
	slices.Reverse(reversed)
	assert.Empty(t, graphDiff(New(files, queryOptions()), New(reversed, queryOptions())))
}

// Diff and Apply are inverse: applying the difference of two trees to the graph of the first is
// the graph of the second, with additions, removals and edits at once.
func TestDiff_ApplyReachesTheOtherTree(t *testing.T) {
	before := queryTree()
	after := queryTree()
	after["apps/web/production/kustomization.yaml"] += "namePrefix: prod-\n"
	delete(after, "apps/web/staging/replicas.yaml")
	after["apps/web/staging/kustomization.yaml"] = coverageKustomization + "resources: [../base]\n"
	after["apps/worker/kustomization.yaml"] = coverageKustomization + "resources: [../web/base]\n"

	changes := Diff(coverageFiles(before), coverageFiles(after))
	edit := func(p string) FileChange { return FileChange{Path: p, Content: []byte(after[p])} }
	assert.Equal(t, []FileChange{
		edit("apps/web/production/kustomization.yaml"),
		edit("apps/web/staging/kustomization.yaml"),
		{Path: "apps/web/staging/replicas.yaml", Removed: true},
		edit("apps/worker/kustomization.yaml"),
	}, changes)
	g := New(coverageFiles(before), queryOptions())
	assert.Empty(t, graphDiff(g.Apply(changes), New(coverageFiles(after), queryOptions())))
	assert.Empty(t, Diff(coverageFiles(after), coverageFiles(after)))
}

// What an update does is what the change reaches: a patch of one overlay parses that file,
// renders that overlay and transforms the object Flux applies from it, and nothing else. New does
// all of it: six files hold documents, three builds are render roots (the base is included, not a
// root), and Flux applies three objects (two from the staging overlay, one from api).
func TestApply_WorkIsWhatTheChangeReaches(t *testing.T) {
	tree := queryTree()
	g := New(coverageFiles(tree), queryOptions())
	assert.Equal(t, Work{FilesParsed: 6, BuildsRendered: 3, ObjectsTransformed: 3}, counted(g.Work()))

	patch := g.Apply([]FileChange{{Path: "apps/web/staging/replicas.yaml",
		Content: []byte(strings.Replace(tree["apps/web/staging/replicas.yaml"], "replicas: 2", "replicas: 3", 1))}})
	assert.Equal(t, Work{FilesParsed: 1, BuildsRendered: 1, ObjectsTransformed: 1}, counted(patch.Work()))

	base := g.Apply([]FileChange{{Path: "apps/web/base/config.yaml",
		Content: []byte(coverageConfigMap("web-config", "", "red"))}})
	assert.Equal(t, Work{FilesParsed: 1, BuildsRendered: 2, ObjectsTransformed: 1}, counted(base.Work()),
		"both overlays render again; Flux applies only the staging overlay's ConfigMap")
}

// Flatness: one isolated edit costs the same work at ten times the apps. Counted, not timed, so the
// test is deterministic; TestMeasureGraph keeps the wall-clock rows. DEPGRAPH_MEASURE=1 adds the
// 200 and 2,000 app pair the production plan names.
//
// What an update parses, renders and transforms is pinned; what it draws, nodes and edges, is held
// equal across the sizes: the pieces a change does not reach are taken over, not drawn again.
func TestApply_WorkDoesNotGrowWithTheRepository(t *testing.T) {
	sizes := [][2]int{{10, 100}}
	if os.Getenv("DEPGRAPH_MEASURE") != "" {
		sizes = append(sizes, [2]int{200, 2000})
	}
	edits := []struct {
		name string
		edit func([]manifestedit.FileContent) []manifestedit.FileContent
		want Work
	}{
		// The ConfigMap's file; the app's two overlays; the ConfigMap as each cluster's deployer applies it.
		{"a value in one app's base", oneValueChange, Work{FilesParsed: 1, BuildsRendered: 2, ObjectsTransformed: 2}},
		// The file that declares every deployer of the cluster, parsed once; the cluster root, which
		// renders that file; the deployer itself as its parent applies it, and the app's six objects
		// as the changed deployer applies them.
		{
			"one deployer among all of a cluster's", deployerEdit,
			Work{FilesParsed: 1, BuildsRendered: 1, ObjectsTransformed: 7},
		},
		// The new file (the kustomization holds no documents); the app's two overlays; the new
		// ConfigMap as each cluster applies it.
		{"a new file in one app", newFileInOneApp, Work{FilesParsed: 1, BuildsRendered: 2, ObjectsTransformed: 2}},
	}
	for _, size := range sizes {
		for _, e := range edits {
			t.Run(fmt.Sprintf("%s/%d and %d apps", e.name, size[0], size[1]), func(t *testing.T) {
				var drawn []int
				for _, apps := range size {
					files := measureRepo(apps, 5, false)
					g := New(files, measureOptions())
					after := e.edit(files)
					require.NotEmpty(t, Diff(files, after))
					work := g.Apply(Diff(files, after)).Work()
					assert.Equal(t, e.want, counted(work), "%d apps", apps)
					drawn = append(drawn, work.Drawn)
				}
				assert.Positive(t, drawn[0])
				assert.Equal(t, drawn[0], drawn[1], "nodes and edges drawn at %d and at %d apps", size[0], size[1])
			})
		}
	}
}

// counted is what an update parsed, rendered and transformed, without what it drew.
func counted(w Work) Work {
	w.Drawn = 0
	return w
}

// newFileInOneApp adds a ConfigMap to the first app's base, and lists it in the base's
// kustomization.
func newFileInOneApp(files []manifestedit.FileContent) []manifestedit.FileContent {
	out := slices.Clone(files)
	for i, f := range out {
		if f.Path == "apps/app-000/base/kustomization.yaml" {
			out[i].Content = []byte(strings.Replace(string(f.Content), "resources: [", "resources: [extra.yaml, ", 1))
		}
	}
	return append(out, manifestedit.FileContent{Path: "apps/app-000/base/extra.yaml",
		Content: []byte(coverageConfigMap("app-000-extra", "", "${color}"))})
}
