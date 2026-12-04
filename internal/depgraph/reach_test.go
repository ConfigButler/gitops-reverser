// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fluxTree is a Flux bootstrap applying app/ with a targetNamespace and an inline variable, beside
// the build of app/ itself: two ConfigMaps, one carrying the variable.
func fluxTree(extra map[string]string) map[string]string {
	tree := map[string]string{
		"clusters/prod/sync.yaml": "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\n" +
			"metadata:\n  name: self\n  namespace: flux-system\nspec:\n  url: https://example.org/self.git\n" +
			"---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: app\n" +
			"  namespace: flux-system\nspec:\n  path: ./app\n  targetNamespace: prod\n  sourceRef:\n" +
			"    kind: GitRepository\n    name: self\n  postBuild:\n    substitute:\n      color: red\n",
		"app/kustomization.yaml": coverageKustomization + "resources: [first.yaml, second.yaml]\n",
		"app/first.yaml":         coverageConfigMap("first", "", "${color}"),
		"app/second.yaml":        coverageConfigMap("second", "", "blue"),
	}
	for p, s := range extra {
		tree[p] = s
	}
	return tree
}

var fluxTreeOptions = Options{SelfURLs: []string{"https://example.org/self.git"}}

const fluxTreeDeployer = "deployer:clusters/prod/sync.yaml#Kustomization.kustomize.toolkit.fluxcd.io/flux-system/app"

// A change to one object a deployer applies reaches the deployer, and not the deployer's other
// objects: the deployer's transforms start at its definition, which that change does not touch.
func TestDeployerTransformsStartAtTheDefinition(t *testing.T) {
	before := coverageFiles(fluxTree(nil))
	g := New(before, fluxTreeOptions)
	first, second := "rendered:app|ConfigMap||first", "rendered:app|ConfigMap||second"
	assert.Equal(t, []string{first, second}, g.AppliedBy(fluxTreeDeployer))

	content := coverageFiles(fluxTree(map[string]string{"app/first.yaml": coverageConfigMap("first", "", "${tone}")}))
	reached, gaps := Reach(ChangedNodes(before, content), g)
	require.Empty(t, gaps)
	assert.Contains(t, reached, first)
	assert.Contains(t, reached, fluxTreeDeployer, "the deployer applies what changed")
	assert.NotContains(t, reached, second, "its targetNamespace does not change with what it applies")

	tree := fluxTree(nil)
	tree["clusters/prod/sync.yaml"] = strings.Replace(tree["clusters/prod/sync.yaml"], "targetNamespace: prod",
		"targetNamespace: staging", 1)
	reached, _ = Reach(ChangedNodes(before, coverageFiles(tree)), g)
	assert.Contains(t, reached, first, "a definition change reaches what the deployer transforms")
	assert.Contains(t, reached, second)
}

// A build another kustomization includes is not a root. Removing that kustomization makes it one,
// and the directory of the including file reaches it.
func TestIncludedBuildBecomesARoot(t *testing.T) {
	tree := map[string]string{
		"base/kustomization.yaml": coverageKustomization + "resources: [settings.yaml]\n",
		"base/settings.yaml":      coverageConfigMap("settings", "", "blue"),
		"prod/kustomization.yaml": coverageKustomization + "namespace: prod\nresources: [../base]\n",
	}
	before := coverageFiles(tree)
	g := New(before, Options{})
	delete(tree, "prod/kustomization.yaml")
	reached, _ := Reach(ChangedNodes(before, coverageFiles(tree)), g)
	assert.Contains(t, reached, "build:base")

	// A value change of the including kustomization changes no root status.
	value := coverageFiles(map[string]string{
		"base/kustomization.yaml": coverageKustomization + "resources: [settings.yaml]\n",
		"base/settings.yaml":      coverageConfigMap("settings", "", "blue"),
		"prod/kustomization.yaml": coverageKustomization + "namespace: production\nresources: [../base]\n",
	})
	reached, _ = Reach(ChangedNodes(before, value), g)
	assert.NotContains(t, reached, "build:base")
}

// A new kustomization that includes an existing root is drawn only in the graph after the change.
// Reach over both revisions finds the root it takes over; the graph before cannot.
func TestReachUsesTheGraphAfterTheChange(t *testing.T) {
	tree := map[string]string{
		"app/kustomization.yaml": coverageKustomization + "resources: [settings.yaml]\n",
		"app/settings.yaml":      coverageConfigMap("settings", "", "blue"),
	}
	before := coverageFiles(tree)
	tree["wrap/kustomization.yaml"] = coverageKustomization + "resources: [../app]\n"
	after := coverageFiles(tree)
	changed := ChangedNodes(before, after)

	onlyBefore, _ := Reach(changed, New(before, Options{}))
	assert.NotContains(t, onlyBefore, "build:app")
	both, _ := Reach(changed, New(before, Options{}), New(after, Options{}))
	assert.Contains(t, both, "build:app")
	assert.Contains(t, both, "rendered:app|ConfigMap||settings")
}

// A change that breaks a build opens a gap only the graph after it holds; Reach reports it.
func TestReachReportsGapsOfEitherRevision(t *testing.T) {
	tree := map[string]string{
		"app/kustomization.yaml": coverageKustomization + "resources: [settings.yaml]\n",
		"app/settings.yaml":      coverageConfigMap("settings", "", "blue"),
	}
	before := coverageFiles(tree)
	delete(tree, "app/settings.yaml")
	after := coverageFiles(tree)
	changed := ChangedNodes(before, after)
	_, gaps := Reach(changed, New(before, Options{}))
	assert.Empty(t, gaps)
	_, gaps = Reach(changed, New(before, Options{}), New(after, Options{}))
	require.NotEmpty(t, gaps)
	assert.Equal(t, "build:app", gaps[0].Node)
}

// An empty document does not hide the documents after it.
func TestParseDocumentsKeepsDocumentsAfterAnEmptyOne(t *testing.T) {
	docs := parseDocuments("all.yaml", []byte(coverageConfigMap("a", "", "blue")+"---\n---\n"+
		coverageConfigMap("b", "", "blue")))
	var ids []string
	for _, d := range docs {
		ids = append(ids, d.id)
	}
	assert.Equal(t, []string{"doc:all.yaml#ConfigMap/a", "doc:all.yaml#ConfigMap/b"}, ids)
}

// Without renders there is no provenance: a document reaches the build that reads it, and through
// it every build above. The graph has no rendered objects to reach.
func TestStructureOnlyReachesTheBuild(t *testing.T) {
	before := coverageFiles(map[string]string{
		"base/kustomization.yaml": coverageKustomization + "resources: [settings.yaml]\n",
		"base/settings.yaml":      coverageConfigMap("settings", "", "blue"),
		"prod/kustomization.yaml": coverageKustomization + "namespace: prod\nresources: [../base]\n",
	})
	g := New(before, Options{StructureOnly: true})
	for id, kind := range g.Nodes {
		assert.NotEqual(t, KindRendered, kind, "%s: a structure-only graph renders nothing", id)
	}
	reached, gaps := Reach([]string{"doc:base/settings.yaml#ConfigMap/settings"}, g)
	assert.Empty(t, gaps)
	assert.Contains(t, reached, "build:base")
	assert.Contains(t, reached, "build:prod")
}

// settle traverses one change with Settle over the graphs of both revisions.
func settle(t *testing.T, before, after map[string]string) ([]string, []string, []Gap) {
	t.Helper()
	b, a := coverageFiles(before), coverageFiles(after)
	return Settle(ChangedNodes(b, a), New(b, Options{}), New(a, Options{}))
}

func withChange(tree map[string]string, p, content string) map[string]string {
	out := make(map[string]string, len(tree)+1)
	for k, v := range tree {
		out[k] = v
	}
	if content == "" {
		delete(out, p)
	} else {
		out[p] = content
	}
	return out
}

// A base tag an overlay pins: Reach reaches the overlay's Deployment, and Settle finds it
// re-rendered unchanged and stops there.
func TestSettle_ShadowedField(t *testing.T) {
	tree := map[string]string{
		"base/kustomization.yaml": coverageKustomization + "resources: [app.yaml]\n",
		"base/app.yaml":           coverageDeployment("app", "settings"),
		"prod/kustomization.yaml": coverageKustomization + "resources: [../base]\nimages:\n- name: app\n  newTag: \"9\"\n",
	}
	bumped := strings.Replace(coverageDeployment("app", "settings"), "app:1", "app:2", 1)
	after := withChange(tree, "base/app.yaml", bumped)
	overlay := "rendered:prod|Deployment.apps||app"

	b, a := coverageFiles(tree), coverageFiles(after)
	reached, _ := Reach(ChangedNodes(b, a), New(b, Options{}), New(a, Options{}))
	assert.Contains(t, reached, overlay)

	reached, settled, gaps := settle(t, tree, after)
	assert.Empty(t, gaps)
	assert.NotContains(t, reached, overlay)
	assert.Contains(t, settled, overlay)
	assert.Contains(t, reached, "doc:base/app.yaml#Deployment.apps/app", "a changed node is never settled")
}

// A create appends to resources:. The build is re-rendered, the objects it already rendered come
// out the same, and only the new one is reached.
func TestSettle_AppendToResources(t *testing.T) {
	tree := map[string]string{
		"app/kustomization.yaml": coverageKustomization + "resources: [one.yaml]\n",
		"app/one.yaml":           coverageConfigMap("one", "", "blue"),
	}
	after := withChange(tree, "app/kustomization.yaml", coverageKustomization+"resources: [one.yaml, two.yaml]\n")
	after["app/two.yaml"] = coverageConfigMap("two", "", "blue")
	reached, settled, gaps := settle(t, tree, after)
	assert.Empty(t, gaps)
	assert.Contains(t, settled, "rendered:app|ConfigMap||one")
	assert.Contains(t, reached, "rendered:app|ConfigMap||two")
	assert.Contains(t, reached, "build:app", "the build itself is what re-renders")
}

// A patch is read whole, so its build is reached; the object it does not patch settles.
func TestSettle_PatchOfOneObject(t *testing.T) {
	tree := map[string]string{
		"app/kustomization.yaml": coverageKustomization + "resources: [all.yaml]\npatches:\n- path: patch.yaml\n",
		"app/all.yaml": coverageConfigMap("first", "", "blue") + "---\n" +
			coverageConfigMap("second", "", "blue"),
		"app/patch.yaml": coverageConfigMap("first", "", "red"),
	}
	after := withChange(tree, "app/patch.yaml", coverageConfigMap("first", "", "green"))
	reached, settled, _ := settle(t, tree, after)
	assert.Contains(t, reached, "rendered:app|ConfigMap||first")
	assert.Contains(t, settled, "rendered:app|ConfigMap||second")
}

// A change that breaks a build renders nothing to compare: its outputs are reached through the
// graph before it, and the gap of the graph after it is reported.
func TestSettle_BrokenBuild(t *testing.T) {
	tree := map[string]string{
		"app/kustomization.yaml": coverageKustomization + "resources: [one.yaml]\n",
		"app/one.yaml":           coverageConfigMap("one", "", "blue"),
	}
	reached, settled, gaps := settle(t, tree, withChange(tree, "app/one.yaml", ""))
	assert.Empty(t, settled)
	assert.Contains(t, reached, "rendered:app|ConfigMap||one")
	require.NotEmpty(t, gaps)
	assert.Equal(t, "build:app", gaps[0].Node)
}
