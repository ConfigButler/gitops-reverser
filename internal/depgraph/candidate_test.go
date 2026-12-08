// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A candidate is the graph of the tree after its change, as Apply builds it, and the graph it was
// planned on keeps the lineage's renderer: two candidates of one graph, and the next Apply of it,
// each build on the renderer instead of building one over the whole tree.
func TestCandidate_LeavesTheRendererWithTheGraphItIsPlannedOn(t *testing.T) {
	tree := queryTree()
	g := New(coverageFiles(tree), queryOptions())
	require.Same(t, g.st, g.st.rend.at, "precondition: a new graph holds its lineage's renderer")
	renderer := g.st.rend.r

	edit := func(name, from, to string) FileChange {
		return FileChange{Path: name, Content: []byte(strings.Replace(tree[name], from, to, 1))}
	}
	staging := edit("apps/web/staging/replicas.yaml", "replicas: 2", "replicas: 3")
	base := edit("apps/web/base/config.yaml", "blue", "green")

	first := g.Candidate([]FileChange{staging})
	assert.Same(t, g.st, g.st.rend.at, "the renderer stays with the graph a candidate is planned on")
	second := g.Candidate([]FileChange{base})
	assert.Same(t, g.st, g.st.rend.at)
	assert.Same(t, renderer, g.st.rend.r, "and is the one renderer of the lineage")

	for name, c := range map[string]struct {
		got  *Graph
		tree map[string]string
	}{
		"first":  {first, withChange(tree, staging.Path, string(staging.Content))},
		"second": {second, withChange(tree, base.Path, string(base.Content))},
	} {
		want := New(coverageFiles(c.tree), queryOptions())
		assert.Equal(t, want.Nodes(), c.got.Nodes(), name)
		assert.Equal(t, want.Edges(), c.got.Edges(), name)
	}

	next := g.Apply([]FileChange{base})
	assert.Same(t, renderer, next.st.rend.r, "the next Apply takes the renderer over")
	want := New(coverageFiles(withChange(tree, base.Path, string(base.Content))), queryOptions())
	assert.Equal(t, want.Edges(), next.Edges())
	assert.Equal(t, want.Render("apps/web/production").Objects, next.Render("apps/web/production").Objects)
}

// A write's own object is found by kind and name, among the documents and what render targets
// render; and a node for a directory's membership is not a file or an object.
func TestObjectsNamedAndMembershipNodes(t *testing.T) {
	g := New(coverageFiles(queryTree()), queryOptions())
	named := g.ObjectsNamed("Deployment", "api")
	assert.Contains(t, named, "doc:apps/api/deployment.yaml#Deployment.apps/api")
	for _, id := range named {
		assert.True(t, strings.HasPrefix(id, "doc:") || strings.HasPrefix(id, "rendered:"), id)
	}
	assert.Empty(t, g.ObjectsNamed("Deployment", "nothing"))

	assert.True(t, IsMembershipNode("file:apps/api/"))
	assert.True(t, IsMembershipNode("file:apps/**"))
	assert.False(t, IsMembershipNode("file:apps/api/deployment.yaml"))
	assert.False(t, IsMembershipNode("doc:apps/api/deployment.yaml#Deployment.apps/api"))
}

// A list is what an applier makes of it: kustomize, Flux and Argo CD apply the items of a kind
// ending in "List" that holds an items array, nested lists included, never the list itself. So a
// write of one of those objects finds the file that declares it, and the list is no object.
func TestObjectsNamed_FindsTheItemsOfAList(t *testing.T) {
	g := New(coverageFiles(map[string]string{
		"legacy/list.yaml": "apiVersion: v1\nkind: List\nitems:\n" +
			"- apiVersion: v1\n  kind: ConfigMap\n  metadata:\n    name: api\n    namespace: shop\n" +
			"- apiVersion: v1\n  kind: ConfigMapList\n  items:\n" +
			"  - apiVersion: v1\n    kind: ConfigMap\n    metadata:\n      name: nested\n      namespace: shop\n",
		"legacy/not-a-list.yaml": "apiVersion: example.com/v1\nkind: Inventory\nmetadata:\n  name: inv\n" +
			"items:\n- apiVersion: v1\n  kind: ConfigMap\n  metadata:\n    name: hidden\n",
	}), Options{})

	assert.Equal(t, []string{"doc:legacy/list.yaml#ConfigMap/shop/api"}, g.ObjectsNamed("ConfigMap", "api"))
	assert.Equal(t, []string{"doc:legacy/list.yaml#ConfigMap/shop/nested"}, g.ObjectsNamed("ConfigMap", "nested"))
	assert.Empty(t, g.ObjectsNamed("ConfigMap", "hidden"), "only a kind ending in List is expanded")
	assert.Equal(t, []string{"doc:legacy/not-a-list.yaml#Inventory.example.com/inv"},
		g.ObjectsNamed("Inventory", "inv"))

	assert.True(t, HoldsList("legacy/list.yaml", []byte("kind: ConfigMapList\nitems: []\n")))
	assert.False(t, HoldsList("legacy/not-a-list.yaml", []byte("kind: Inventory\nitems: []\n")))
	assert.False(t, HoldsList("notes.txt", []byte("kind: List\nitems: []\n")))
}
