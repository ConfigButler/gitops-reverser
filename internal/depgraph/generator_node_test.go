// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The generator node: one per configMapGenerator or secretGenerator entry, which the files it reads
// fill, and which produces the objects the render proves it made (docs/future/
// dependency-graph-plan-and-backlog.md, "In the graph").

// scenarioGraph is the graph of a described scenario's tree before its first commit.
func scenarioGraph(t *testing.T, name string) *Graph {
	t.Helper()
	for _, sc := range loadScenarios(t) {
		if sc.name == name {
			return New(scenarioFiles(sc.tree), Options{SelfURLs: sc.self, Appliers: sc.appliers})
		}
	}
	t.Fatalf("no scenario %s", name)
	return nil
}

// hasEdge reports an edge of the graph, its evidence included.
func hasEdge(g *Graph, from, to string, kind EdgeKind, evidence string) bool {
	for _, e := range g.outEdges(from) {
		if e.To == to && e.Kind == kind && e.Evidence == evidence {
			return true
		}
	}
	return false
}

// producersOf lists what has a produces edge into a node.
func producersOf(g *Graph, id string) []string {
	var out []string
	for _, e := range g.inEdges(id) {
		if e.Kind == EdgeProduces {
			out = append(out, e.From)
		}
	}
	return out
}

func TestGeneratorNode_EachInputFillsItsEntryAndTheEntryProducesItsConfigMap(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/markdown-input")
	gen := "generator:apps/site|ConfigMap||site"
	require.Equal(t, KindGenerator, g.Kind(gen))
	assert.True(t, hasEdge(g, "file:apps/site/kustomization.yaml", gen, EdgeContains, "configMapGenerator[0]"))
	assert.True(t, hasEdge(g, "file:apps/site/nginx.conf", gen, EdgeReads, "files: nginx.conf"))
	assert.True(t, hasEdge(g, "file:apps/site/docs/guide.md", gen, EdgeReads, "files: guide.md"))
	assert.True(t, hasEdge(g, gen, "rendered:apps/site|ConfigMap||site", EdgeProduces, "configMapGenerator"))
	assert.Empty(t, filterKind(g, producersOf(g, "rendered:apps/site|Deployment.apps||web"), KindGenerator, true),
		"the Deployment is a document's, no generator's")
}

func TestGeneratorNode_AnEnvFileOfABaseFillsTheConfigMapOfEveryOverlay(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/base-env-file-two-overlays-two-appliers")
	gen := "generator:apps/base|ConfigMap||site"
	assert.True(t, hasEdge(g, "file:apps/base/config/site.env", gen, EdgeReads, "envs"))
	for _, root := range []string{"apps/prod|ConfigMap|prod|site", "apps/staging|ConfigMap|staging|site"} {
		assert.True(t, hasEdge(g, gen, "rendered:"+root, EdgeProduces, "configMapGenerator"), root)
	}
}

func TestGeneratorNode_AHashedEntryProducesItsRenamedConfigMap(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/hashed-files-input-renames-the-configmap")
	gen := "generator:apps/site|ConfigMap||site"
	var produced []string
	for _, e := range g.outEdges(gen) {
		if e.Kind == EdgeProduces {
			produced = append(produced, e.To)
		}
	}
	require.Len(t, produced, 1)
	assert.Regexp(t, `^rendered:apps/site\|ConfigMap\|\|site-[a-z0-9]{10}$`, produced[0])
}

func TestGeneratorNode_TwoEntriesOneRenamedIntoTheOthersNameProduceNothing(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/prefix-renders-one-entry-under-the-others-name")
	for _, gen := range []string{"generator:app|ConfigMap||site", "generator:app|ConfigMap||prod-site"} {
		require.Equal(t, KindGenerator, g.Kind(gen), gen)
		for _, e := range g.outEdges(gen) {
			assert.NotEqual(t, EdgeProduces, e.Kind, "%s: the rendered names prove no entry, so %s", gen, e)
		}
	}
	assert.True(t, hasEdge(g, "file:app/site.conf", "generator:app|ConfigMap||site", EdgeReads, "files: site.conf"))
	assert.True(t, hasEdge(g, "build:app", "rendered:app|ConfigMap||prod-site", EdgeProduces, "configMapGenerator"),
		"an object no entry is proven for keeps the build's edge")
}

func TestGeneratorNode_AMergeEntryReadsItsInputsAndProducesNothing(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/overlay-generator-merges-into-the-base")
	merge := "generator:overlay|ConfigMap||settings"
	require.Equal(t, KindGenerator, g.Kind(merge))
	for _, e := range g.outEdges(merge) {
		assert.NotEqual(t, EdgeProduces, e.Kind, "kustomize names the base's entry as the origin: %s", e)
	}
	assert.True(t, producedByPrefix(g, "generator:base|ConfigMap||settings", "rendered:overlay|ConfigMap||settings-"),
		"the base's entry produces the object the overlay renders")
}

// producedByPrefix reports a produces edge from a node into one whose ID starts with prefix.
func producedByPrefix(g *Graph, from, prefix string) bool {
	for _, e := range g.outEdges(from) {
		if e.Kind == EdgeProduces && strings.HasPrefix(e.To, prefix) {
			return true
		}
	}
	return false
}

// filterKind keeps the nodes of a kind, or, with keep false, the nodes of every other kind.
func filterKind(g *Graph, nodes []string, kind NodeKind, keep bool) []string {
	var out []string
	for _, n := range nodes {
		if (g.Kind(n) == kind) == keep {
			out = append(out, n)
		}
	}
	return out
}

func TestGeneratorNode_AReplaceEntryProducesWhatItReplacesAndTheCreatingEntryItsOwn(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/replace-entry-beside-a-creating-entry")
	assert.Equal(t, []string{"generator:overlay|ConfigMap||settings"},
		filterKind(g, producersOf(g, "rendered:overlay|ConfigMap||settings"), KindGenerator, true))
	assert.Equal(t, []string{"generator:overlay|ConfigMap||sidecar"},
		filterKind(g, producersOf(g, "rendered:overlay|ConfigMap||sidecar"), KindGenerator, true))
}

// The transformer node: an images: entry as the ImageTagTransformer kustomize runs for it.

func TestTransformerNode_AnImagesEntrySuppliesTheTagItPins(t *testing.T) {
	g := scenarioGraph(t, "kustomize-overlays/overlay-pins-the-image-tag")
	tr := "transformer:production|ImageTagTransformer|app"
	require.Equal(t, KindTransformer, g.Kind(tr))
	assert.True(t, hasEdge(g, "file:production/kustomization.yaml", tr, EdgeContains, "images[0]"))
	assert.True(t, hasEdge(g, tr, "rendered:production|Deployment.apps||web", EdgeSupplies,
		"images[0] tag of /spec/template/spec/containers/web"))
	assert.True(t, hasEdge(g, tr, "rendered:production|Deployment.apps||web", EdgeMayInfluence,
		"ImageTagTransformer"))
	var suppliers []string
	for _, e := range g.inEdges("rendered:production|Deployment.apps||web") {
		if e.Kind == EdgeSupplies {
			suppliers = append(suppliers, e.From)
		}
	}
	assert.Equal(t, []string{tr}, filterKind(g, suppliers, KindTransformer, true))
	assert.Empty(t, filterKind(g, suppliers, KindTransformer, false),
		"the tag comes from the transformer, not the build")
}

func TestTransformerNode_AConfiguredNamePathMakesItMayRenameAndProvesNoEntry(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/configured-image-field-spec-renames-a-generated-object")
	tr := "transformer:app|ImageTagTransformer|site"
	assert.True(t, hasEdge(g, "file:app/names.yaml", tr, EdgeReads, "configurations"))
	for _, obj := range []string{"rendered:app|ConfigMap||prod-site", "rendered:app|ConfigMap|other|prod-site"} {
		assert.True(t, hasEdge(g, tr, obj, EdgeMayInfluence,
			"ImageTagTransformer (may rename: a configurations: field spec writes metadata/name)"), obj)
		assert.Empty(t, filterKind(g, producersOf(g, obj), KindGenerator, true),
			"%s: a name it may have rewritten proves no entry", obj)
	}
}
