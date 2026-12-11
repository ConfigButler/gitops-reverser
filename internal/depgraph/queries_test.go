// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The writer's queries, over one repository: an app "web" with a base and two overlays, each
// overlay its own GitTarget, and an app "api" with a GitTarget of its own. Flux applies the staging
// overlay and api from a cluster folder.
//
// What the writer does with each answer is the decision under test as much as the answer: a
// complete answer narrows the work, an incomplete one takes today's conservative branch (every
// root, a fan-in of more than one), and a gap elsewhere in the tree changes neither.

const querySelf = "https://example.org/fleet.git"

func queryTree() map[string]string {
	return map[string]string{
		"apps/web/base/kustomization.yaml": coverageKustomization + "resources: [deployment.yaml, config.yaml]\n",
		"apps/web/base/deployment.yaml":    coverageDeployment("web", "web-config"),
		"apps/web/base/config.yaml":        coverageConfigMap("web-config", "", "blue"),
		"apps/web/staging/kustomization.yaml": coverageKustomization + "resources: [../base]\n" +
			"patches:\n- path: replicas.yaml\n",
		"apps/web/staging/replicas.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n" +
			"spec:\n  replicas: 2\n",
		"apps/web/production/kustomization.yaml": coverageKustomization + "resources: [../base]\n" +
			"images:\n- name: app\n  newTag: \"2\"\n",
		"apps/api/kustomization.yaml": coverageKustomization + "resources: [deployment.yaml]\n",
		"apps/api/deployment.yaml":    coverageDeployment("api", "api-config"),
		"clusters/staging/sync.yaml": "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\n" +
			"metadata:\n  name: fleet\n  namespace: flux-system\nspec:\n  url: " + querySelf + "\n",
		"clusters/staging/apps.yaml": queryDeployer("web-staging", "./apps/web/staging", "") + "---\n" +
			queryDeployer("api", "./apps/api", ""),
	}
}

// queryDeployer is a Flux Kustomization applying path from this tree, substituting vars inline
// when vars is set.
func queryDeployer(name, path, vars string) string {
	out := "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: " + name +
		"\n  namespace: flux-system\nspec:\n  path: " + path + "\n  sourceRef:\n    kind: GitRepository\n" +
		"    name: fleet\n"
	if vars != "" {
		out += "  postBuild:\n    substitute:\n" + vars
	}
	return out
}

func queryOptions() Options {
	return Options{SelfURLs: []string{querySelf}, Targets: []Target{
		{Name: "staging", Path: "apps/web/staging"},
		{Name: "production", Path: "apps/web/production"},
		{Name: "api", Path: "apps/api"},
	}}
}

func queryGraph(t *testing.T, edit func(map[string]string)) *Graph {
	t.Helper()
	tree := queryTree()
	if edit != nil {
		edit(tree)
	}
	return New(coverageFiles(tree), queryOptions())
}

var allRoots = []string{"apps/api", "apps/web/production", "apps/web/staging"}

// An overlay's read scope reaches past its folder into the base it builds on, and stops there: it
// holds nothing of the other overlay, which reads the same base, nor of another app.
func TestReadScope_OverlayReadsItsBaseAndNothingElse(t *testing.T) {
	g := queryGraph(t, nil)
	staging := g.ReadScope("staging")
	require.True(t, staging.Complete(), "%v", staging.Unknown)
	assert.Equal(t, []string{
		"apps/web/base/config.yaml",
		"apps/web/base/deployment.yaml",
		"apps/web/base/kustomization.yaml",
		"apps/web/staging/kustomization.yaml",
		"apps/web/staging/replicas.yaml",
	}, staging.Items)

	api := g.ReadScope("api")
	require.True(t, api.Complete())
	assert.Equal(t, []string{"apps/api/deployment.yaml", "apps/api/kustomization.yaml"}, api.Items)
}

// A component and a patch file outside the overlay are read as well: the scope is what kustomize
// opened, whichever field named it.
func TestReadScope_FollowsComponentsAndReplacements(t *testing.T) {
	g := queryGraph(t, func(tree map[string]string) {
		tree["apps/web/staging/kustomization.yaml"] = coverageKustomization + "resources: [../base]\n" +
			"components: [../../../components/tracing]\n"
		tree["components/tracing/kustomization.yaml"] = "apiVersion: kustomize.config.k8s.io/v1alpha1\n" +
			"kind: Component\npatches:\n- path: env.yaml\n"
		tree["components/tracing/env.yaml"] = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n" +
			"spec:\n  template:\n    metadata:\n      labels:\n        tracing: \"on\"\n"
	})
	staging := g.ReadScope("staging")
	require.True(t, staging.Complete(), "%v", staging.Unknown)
	assert.Contains(t, staging.Items, "components/tracing/kustomization.yaml")
	assert.Contains(t, staging.Items, "components/tracing/env.yaml")
	assert.NotContains(t, g.ReadScope("production").Items, "components/tracing/env.yaml")
}

// A cluster root that includes the overlay makes it no root of the tree, but its GitTarget's writer
// builds the folder on its own, and that build reads the base: the overlay's scope is what it was.
func TestReadScope_AnOverlayAClusterRootIncludesReadsItsBase(t *testing.T) {
	g := queryGraph(t, func(tree map[string]string) {
		tree["clusters/staging/kustomization.yaml"] = coverageKustomization + "resources: [../../apps/web/staging]\n"
	})
	require.NotContains(t, g.roots(), "apps/web/staging", "the cluster root includes the overlay")
	staging := g.ReadScope("staging")
	require.True(t, staging.Complete(), "%v", staging.Unknown)
	assert.Equal(t, queryGraph(t, nil).ReadScope("staging").Items, staging.Items)
	assert.True(t, g.HoldsRender("apps/web/staging"), "the overlay's own build is drawn")
}

// A build that fails stops reading at its first error, so what it read is only a prefix of its
// inputs: its target's scope is unknown, and the writer scans as it does today. The other targets
// keep their narrow scopes.
func TestReadScope_FailingBuildIsUnknownForItsTargetOnly(t *testing.T) {
	g := queryGraph(t, func(tree map[string]string) {
		tree["apps/web/staging/kustomization.yaml"] = coverageKustomization +
			"resources: [missing.yaml, ../base]\n"
	})
	staging := g.ReadScope("staging")
	assert.False(t, staging.Complete())
	assert.Contains(t, staging.Unknown[0].Reason, "fails")
	everything := []string{"(the whole folder walk)"}
	assert.Equal(t, everything, staging.OrElse(everything))

	production := g.ReadScope("production")
	require.True(t, production.Complete(), "%v", production.Unknown)
	assert.Equal(t, production.Items, production.OrElse(everything))
}

// A remote base is never fetched: every overlay that reads it, through the base or directly, has
// an unknown scope. The app that does not read it is unaffected.
func TestReadScope_RemoteBaseIsUnknown(t *testing.T) {
	g := queryGraph(t, func(tree map[string]string) {
		tree["apps/web/base/kustomization.yaml"] = coverageKustomization +
			"resources: [deployment.yaml, config.yaml, https://github.com/example/shared//base?ref=v1]\n"
	})
	assert.False(t, g.ReadScope("staging").Complete())
	assert.False(t, g.ReadScope("production").Complete())
	assert.True(t, g.ReadScope("api").Complete())
}

// A name the graph was not built with is not an empty scope: it is unknown.
func TestReadScope_UnknownTarget(t *testing.T) {
	a := queryGraph(t, nil).ReadScope("canary")
	assert.False(t, a.Complete())
	assert.Empty(t, a.Items)
}

// The fan-in of a file is how many render roots read it, across every GitTarget. A base read by
// both overlays has two, which the writer refuses to write a live change through; a patch of one
// overlay has one; a file no build reads has none, and none is a proven answer too.
func TestRenderRootsReading_FanIn(t *testing.T) {
	g := queryGraph(t, nil)
	cases := []struct {
		file      string
		roots     []string
		atMostOne bool
	}{
		{"apps/web/base/config.yaml", []string{"apps/web/production", "apps/web/staging"}, false},
		{"apps/web/base/kustomization.yaml", []string{"apps/web/production", "apps/web/staging"}, false},
		{"apps/web/staging/replicas.yaml", []string{"apps/web/staging"}, true},
		{"clusters/staging/apps.yaml", nil, true},
	}
	for _, c := range cases {
		a := g.RenderRootsReading(c.file)
		assert.True(t, a.Complete(), c.file)
		assert.Equal(t, c.roots, a.Items, c.file)
		assert.Equal(t, c.atMostOne, a.AtMostOne(), c.file)
	}
}

// A root that fails stops reading at its first error, and may read a file it names after it, so no
// fan-in of one is proven for such a file while it fails: the writer refuses as for a shared file.
// The same holds when a kustomization it names cannot be parsed, which names nothing the graph can
// see. A root that fails without naming the file, such as one with a missing resource elsewhere,
// leaves the file's fan-in proven, and so does a gap that is not a failing build, such as a
// deployer whose substitution fails.
func TestRenderRootsReading_FailingRootThatMayReadTheFileLeavesFanInUnproven(t *testing.T) {
	const file = "apps/web/staging/replicas.yaml"
	naming := queryGraph(t, func(tree map[string]string) {
		tree["apps/broken/kustomization.yaml"] = coverageKustomization +
			"resources: [missing.yaml]\npatches:\n- path: ../web/staging/replicas.yaml\n"
	})
	a := naming.RenderRootsReading(file)
	assert.Equal(t, []string{"apps/web/staging"}, a.Items)
	assert.False(t, a.Complete())
	assert.False(t, a.AtMostOne())
	assert.Equal(t, "build:apps/broken", a.Unknown[0].Node)

	unparseable := queryGraph(t, func(tree map[string]string) {
		tree["apps/broken/kustomization.yaml"] = coverageKustomization + "resources: [missing.yaml, ../garbled]\n"
		tree["apps/garbled/kustomization.yaml"] = "resources: {not: a list}\n"
	})
	assert.False(t, unparseable.RenderRootsReading(file).AtMostOne())

	elsewhere := queryGraph(t, func(tree map[string]string) {
		tree["apps/broken/kustomization.yaml"] = coverageKustomization + "resources: [missing.yaml]\n"
	})
	b := elsewhere.RenderRootsReading(file)
	assert.True(t, b.Complete(), "%v", b.Unknown)
	assert.True(t, b.AtMostOne())

	deployerGap := queryGraph(t, func(tree map[string]string) {
		tree["clusters/staging/apps.yaml"] = queryDeployer("web-staging", "./apps/web/staging", "      bad-name: x\n") +
			"---\n" + queryDeployer("api", "./apps/api", "")
	})
	require.NotEmpty(t, deployerGap.Gaps())
	assert.True(t, deployerGap.RenderRootsReading("apps/web/staging/replicas.yaml").AtMostOne())
}

// A change to the base reaches both overlays; a change to one overlay's patch reaches that overlay
// alone; a change to another app reaches only that app. These are the roots to render again.
func TestRootsReached_WhatAChangeMakesToRenderAgain(t *testing.T) {
	before := coverageFiles(queryTree())
	g := New(before, queryOptions())
	cases := []struct {
		file, from, to string
		roots          []string
	}{
		{"apps/web/base/config.yaml", "blue", "red", []string{"apps/web/production", "apps/web/staging"}},
		{"apps/web/staging/replicas.yaml", "replicas: 2", "replicas: 3", []string{"apps/web/staging"}},
		{"apps/api/deployment.yaml", "app:1", "app:2", []string{"apps/api"}},
		{"clusters/staging/apps.yaml", "name: api", "name: api-v2", []string{}},
	}
	for _, c := range cases {
		after := g.Apply([]FileChange{{Path: c.file, Content: []byte(strings.Replace(
			string(g.st.files.at(c.file).content), c.from, c.to, 1))}})
		a := RootsReached(g.ChangedNodes(Diff(before, after.Files())), g, after)
		assert.True(t, a.Complete(), "%s: %v", c.file, a.Unknown)
		assert.Equal(t, c.roots, a.Items, c.file)
		assert.Equal(t, c.roots, a.OrElse(allRoots), c.file)
	}
}

// When a deployer above the changed object has a gap (here, a substitution that fails), the graph
// cannot prove what the change leaves alone: every root is rendered again. A change under a
// deployer without a gap still renders only its own root.
func TestRootsReached_GapAtTheDeployerAboveFallsBack(t *testing.T) {
	tree := queryTree()
	tree["clusters/staging/apps.yaml"] = queryDeployer("web-staging", "./apps/web/staging", "      bad-name: x\n") +
		"---\n" + queryDeployer("api", "./apps/api", "")
	g := New(coverageFiles(tree), queryOptions())

	staging := g.ChangedNodes([]FileChange{{Path: "apps/web/staging/replicas.yaml",
		Content: []byte(strings.Replace(tree["apps/web/staging/replicas.yaml"], "replicas: 2", "replicas: 3", 1))}})
	a := RootsReached(staging, g)
	assert.False(t, a.Complete())
	assert.Contains(t, a.Unknown[0].Reason, "bad-name")
	assert.Equal(t, allRoots, a.OrElse(allRoots))

	api := g.ChangedNodes([]FileChange{{Path: "apps/api/deployment.yaml",
		Content: []byte(strings.Replace(tree["apps/api/deployment.yaml"], "app:1", "app:2", 1))}})
	b := RootsReached(api, g)
	require.True(t, b.Complete(), "%v", b.Unknown)
	assert.Equal(t, []string{"apps/api"}, b.OrElse(allRoots))
}

// Settle compares the renders of both trees and stops at an object that came out the same, so the
// roots to compare are those whose render a change does alter. An edit to the base Deployment's
// replicas is shadowed by the staging overlay's patch: staging renders what it rendered before,
// and only production is compared. RootsReached, which does not look at the renders, names both.
func TestRootsSettled_WhatAChangeLeavesToCompare(t *testing.T) {
	before := coverageFiles(queryTree())
	g := New(before, queryOptions())
	cases := []struct {
		name, file, from, to string
		roots                []string
	}{
		{"a base value both overlays render", "apps/web/base/config.yaml", "blue", "red",
			[]string{"apps/web/production", "apps/web/staging"}},
		{"a base field the staging overlay shadows", "apps/web/base/deployment.yaml", "spec:\n",
			"spec:\n  replicas: 5\n", []string{"apps/web/production"}},
		{"another app", "apps/api/deployment.yaml", "app:1", "app:2", []string{"apps/api"}},
		{"a deployer's name", "clusters/staging/apps.yaml", "name: api", "name: api-v2", []string{}},
	}
	for _, c := range cases {
		after := g.Apply([]FileChange{{Path: c.file, Content: []byte(strings.Replace(
			string(g.st.files.at(c.file).content), c.from, c.to, 1))}})
		changed := g.ChangedNodes(Diff(before, after.Files()))
		a := RootsSettled(changed, g, after)
		assert.True(t, a.Complete(), "%s: %v", c.name, a.Unknown)
		assert.Equal(t, c.roots, a.Items, c.name)
	}
}

// The graph holds the render of a render target, object by object; a base only overlays include
// is built when asked, and no query can say what a change does to its render.
func TestHoldsRender_RenderTargetsOnly(t *testing.T) {
	g := queryGraph(t, nil)
	assert.True(t, g.HoldsRender("apps/web/staging"))
	assert.True(t, g.HoldsRender("./apps/api"))
	assert.False(t, g.HoldsRender("apps/web/base"))
	assert.False(t, g.HoldsRender("apps/missing"))
}

// An overlay that stops including the base turns the base into a render root of its own. Only the
// graph after the change holds that root, so the query takes both graphs.
func TestRootsReached_BaseBecomesARoot(t *testing.T) {
	g := queryGraph(t, nil)
	tree := queryTree()
	content := coverageKustomization + "resources: [../../api]\n"
	changes := []FileChange{
		{Path: "apps/web/staging/kustomization.yaml", Content: []byte(content)},
		{Path: "apps/web/production/kustomization.yaml", Content: []byte(content)},
	}
	after := g.Apply(changes)
	tree["apps/web/staging/kustomization.yaml"] = content
	tree["apps/web/production/kustomization.yaml"] = content
	require.Empty(t, graphDiff(after, New(coverageFiles(tree), queryOptions())))

	a := RootsReached(g.ChangedNodes(changes), g, after)
	assert.Contains(t, a.Items, "apps/web/base")
	assert.Contains(t, a.Items, "apps/web/staging")
	assert.NotContains(t, RootsReached(g.ChangedNodes(changes), g).Items, "apps/web/base",
		"the graph before the change alone does not know the new root")
}

// fallbackCase is one decision a caller takes from a query: the conservative branch exactly when
// the graph cannot say, the narrow one otherwise. run returns what is wrong, or "".
type fallbackCase struct {
	name string
	run  func() string
}

func fallbackCases() []fallbackCase {
	staging := func(content string) map[string]string {
		tree := queryTree()
		tree["apps/web/staging/kustomization.yaml"] = content
		return tree
	}
	brokenStaging := staging(coverageKustomization + "resources: [missing.yaml, ../base]\n")
	brokenElsewhere := queryTree()
	brokenElsewhere["apps/broken/kustomization.yaml"] = coverageKustomization + "resources: [missing.yaml]\n"
	brokenNaming := queryTree()
	brokenNaming["apps/broken/kustomization.yaml"] = coverageKustomization +
		"resources: [missing.yaml]\npatches:\n- path: ../web/staging/replicas.yaml\n"
	brokenGarbled := queryTree()
	brokenGarbled["apps/broken/kustomization.yaml"] = coverageKustomization + "resources: [missing.yaml, ../garbled]\n"
	brokenGarbled["apps/garbled/kustomization.yaml"] = "resources: {not: a list}\n"
	brokenMissing := queryTree()
	brokenMissing["apps/broken/kustomization.yaml"] = coverageKustomization + "resources: [../shared/new.yaml]\n"
	brokenMissingDir := queryTree()
	brokenMissingDir["apps/broken/kustomization.yaml"] = coverageKustomization + "resources: [../shared]\n"
	brokenGenerator := queryTree()
	brokenGenerator["apps/broken/kustomization.yaml"] = coverageKustomization +
		"resources: [missing.yaml]\ngenerators: [gen.yaml]\n"
	brokenGenerator["apps/broken/gen.yaml"] = "apiVersion: builtin\nkind: ConfigMapGenerator\n" +
		"metadata:\n  name: gen\nfiles: [../web/staging/replicas.yaml]\n"
	brokenNamingBase := queryTree()
	brokenNamingBase["apps/solo/base/kustomization.yaml"] = coverageKustomization + "resources: [config.yaml]\n"
	brokenNamingBase["apps/solo/base/config.yaml"] = coverageConfigMap("solo-config", "", "blue")
	brokenNamingBase["apps/solo/overlay/kustomization.yaml"] = coverageKustomization + "resources: [../base]\n"
	brokenNamingBase["apps/broken/kustomization.yaml"] = coverageKustomization +
		"resources: [missing.yaml, ../solo/base]\n"
	badVariable := queryTree()
	badVariable["clusters/staging/apps.yaml"] = queryDeployer("web-staging", "./apps/web/staging",
		"      bad-name: x\n") + "---\n" + queryDeployer("api", "./apps/api", "")
	patchEdit := func(tree map[string]string) []FileChange {
		return []FileChange{{Path: "apps/web/staging/replicas.yaml",
			Content: []byte(strings.Replace(tree["apps/web/staging/replicas.yaml"], "replicas: 2", "replicas: 3", 1))}}
	}
	apiEdit := func(tree map[string]string) []FileChange {
		return []FileChange{{Path: "apps/api/deployment.yaml",
			Content: []byte(strings.Replace(tree["apps/api/deployment.yaml"], "app:1", "app:2", 1))}}
	}
	graph := func(tree map[string]string) *Graph { return New(coverageFiles(tree), queryOptions()) }
	scan := []string{"(the folder walk)"}
	underCluster := queryTree()
	underCluster["clusters/staging/kustomization.yaml"] = coverageKustomization + "resources: [../../apps/web/staging]\n"
	return []fallbackCase{
		{"an overlay a cluster root includes reads the base its own build reads", func() string {
			scope := graph(underCluster).ReadScope("staging")
			if !scope.Complete() || !slices.Contains(scope.Items, "apps/web/base/deployment.yaml") {
				return fmt.Sprintf("ReadScope(staging) = %v (unknown: %v), want the base", scope.Items, scope.Unknown)
			}
			return ""
		}},
		{"a failing overlay's writer scans its whole folder", func() string {
			return expectBranch(graph(brokenStaging).ReadScope("staging").OrElse(scan), scan)
		}},
		{"another target's failing overlay leaves this target's scope narrow", func() string {
			g := graph(brokenStaging)
			return expectBranch(g.ReadScope("api").OrElse(scan), g.ReadScope("api").Items)
		}},
		{"a deployer's failing substitution leaves every scope narrow", func() string {
			g := graph(badVariable)
			return expectBranch(g.ReadScope("staging").OrElse(scan), g.ReadScope("staging").Items)
		}},
		{"a failing root that names the file refuses a write into a file one overlay reads", func() string {
			return expectProof(graph(brokenNaming).RenderRootsReading("apps/web/staging/replicas.yaml"), false)
		}},
		{"a failing root that names a garbled kustomization refuses a write into any file", func() string {
			return expectProof(graph(brokenGarbled).RenderRootsReading("apps/web/staging/replicas.yaml"), false)
		}},
		{"a failing root that names a file the tree does not hold yet refuses creating it", func() string {
			return expectProof(graph(brokenMissing).RenderRootsReading("apps/shared/new.yaml"), false)
		}},
		{"a failing root that names a folder the tree does not hold yet refuses creating a file in it", func() string {
			return expectProof(graph(brokenMissingDir).RenderRootsReading("apps/shared/kustomization.yaml"), false)
		}},
		{"a failing root that names a base refuses an edit to the base's own kustomization", func() string {
			return expectProof(graph(brokenNamingBase).RenderRootsReading("apps/solo/base/kustomization.yaml"), false)
		}},
		{"a failing root with a generator configuration refuses a write into any file", func() string {
			return expectProof(graph(brokenGenerator).RenderRootsReading("apps/web/staging/replicas.yaml"), false)
		}},
		{"a root failing elsewhere still proves a fan-in of one", func() string {
			return expectProof(graph(brokenElsewhere).RenderRootsReading("apps/web/staging/replicas.yaml"), true)
		}},
		{"a deployer's failing substitution still proves a fan-in of one", func() string {
			return expectProof(graph(badVariable).RenderRootsReading("apps/web/staging/replicas.yaml"), true)
		}},
		{"an edit under a deployer with a gap renders every root again", func() string {
			g := graph(badVariable)
			return expectBranch(RootsReached(g.ChangedNodes(patchEdit(badVariable)), g).OrElse(allRoots), allRoots)
		}},
		{"an edit under a deployer without a gap renders its own root", func() string {
			g := graph(badVariable)
			return expectBranch(RootsReached(g.ChangedNodes(apiEdit(badVariable)), g).OrElse(allRoots),
				[]string{"apps/api"})
		}},
		{"an edit an overlay shadows is compared in the other overlay alone", func() string {
			g := graph(queryTree())
			edit := []FileChange{{Path: "apps/web/base/deployment.yaml", Content: []byte(strings.Replace(
				queryTree()["apps/web/base/deployment.yaml"], "spec:\n", "spec:\n  replicas: 5\n", 1))}}
			return expectBranch(RootsSettled(g.ChangedNodes(edit), g, g.Apply(edit)).OrElse(allRoots),
				[]string{"apps/web/production"})
		}},
		{"an edit that breaks a build is compared in every root", func() string {
			g := graph(queryTree())
			edit := []FileChange{{Path: "apps/web/staging/kustomization.yaml",
				Content: []byte(coverageKustomization + "resources: [missing.yaml, ../base]\n")}}
			return expectBranch(RootsSettled(g.ChangedNodes(edit), g, g.Apply(edit)).OrElse(allRoots), allRoots)
		}},
		{"a failing overlay elsewhere does not widen what an edit renders", func() string {
			g := graph(brokenElsewhere)
			return expectBranch(RootsReached(g.ChangedNodes(apiEdit(brokenElsewhere)), g).OrElse(allRoots),
				[]string{"apps/api"})
		}},
		{"a kustomization appearing in a GitTarget's folder changes how its writer reads it", func() string {
			return expectTargetReached(queryTree(), FileChange{Path: "apps/api/sub/kustomization.yaml",
				Content: []byte(coverageKustomization + "resources: [extra.yaml]\n")}, "target:api", true)
		}},
		{"a kustomization removed from a GitTarget's folder changes how its writer reads it", func() string {
			return expectTargetReached(queryTree(), FileChange{Path: "apps/api/kustomization.yaml", Removed: true},
				"target:api", true)
		}},
		{"a plain file appearing in a GitTarget's folder leaves how its writer reads it alone", func() string {
			return expectTargetReached(queryTree(), FileChange{Path: "apps/api/extra.yaml",
				Content: []byte(coverageConfigMap("extra", "", "red"))}, "target:api", false)
		}},
		{"a rewrite of a whole folder changes every document in it", func() string {
			tree := queryTree()
			g := graph(tree)
			edit := patchEdit(tree)
			under := g.NodesUnder("apps/web/staging")
			for _, n := range g.ChangedNodes(edit) {
				if !slices.Contains(under, n) {
					return fmt.Sprintf("NodesUnder(apps/web/staging) leaves out %s, which an edit there changes", n)
				}
			}
			return ""
		}},
	}
}

// expectTargetReached says whether a change reaches a GitTarget's node, over the trees before and
// after it, as want says.
func expectTargetReached(tree map[string]string, change FileChange, target string, want bool) string {
	before := New(coverageFiles(tree), queryOptions())
	after := before.Apply([]FileChange{change})
	reached, _ := Reach(before.ChangedNodes([]FileChange{change}), before, after)
	if got := slices.Contains(reached, target); got != want {
		return fmt.Sprintf("%s reached: %t, want %t", target, got, want)
	}
	return ""
}

func expectBranch(got, want []string) string {
	if !slices.Equal(got, want) {
		return fmt.Sprintf("took %v, want %v", got, want)
	}
	return ""
}

func expectProof(a Answer, atMostOne bool) string {
	if a.AtMostOne() != atMostOne {
		return fmt.Sprintf("AtMostOne() = %t for %v (unknown: %v), want %t", a.AtMostOne(), a.Items, a.Unknown,
			atMostOne)
	}
	return ""
}

// fallbackProblems runs every fallback case: what the fault test runs as one of its checks.
func fallbackProblems() []string {
	var out []string
	for _, c := range fallbackCases() {
		if p := c.run(); p != "" {
			out = append(out, c.name+": "+p)
		}
	}
	return out
}

// A caller takes its conservative branch when a query answers "unknown", and only then: a gap that
// says nothing about the question leaves the narrow answer standing.
func TestCallersFallBackOnlyWhenTheGraphCannotSay(t *testing.T) {
	for _, c := range fallbackCases() {
		t.Run(c.name, func(t *testing.T) {
			if p := c.run(); p != "" {
				t.Error(p)
			}
		})
	}
}

// An applier the tree does not declare names itself once, its claim, and the folder it was observed
// applying: the text reaches a GitTarget's ApplierClaimReady condition.
func TestAppliesFolder_AnUndeclaredApplierSaysWhichItIs(t *testing.T) {
	tenant := Applier{Kind: "Kustomization", Namespace: "tenant-x", Name: "sel", Path: "./apps", Held: true}
	opts := queryOptions()
	opts.Appliers = []Applier{tenant}
	answer := New(coverageFiles(queryTree()), opts).AppliesFolder(tenant, "apps")
	assert.Equal(t, FolderUnknown, answer.Verdict)
	assert.Equal(t, "Kustomization tenant-x/sel is an applier a claim holds, and the tree declares no "+
		"Kustomization of that name that applies apps: what it applies is not known", answer.Reason)
}

// One drawn from what its cluster runs says so: a person looks for its declaration there, not in the
// repository.
func TestAppliesFolder_AnApplierReadFromItsClusterSaysSo(t *testing.T) {
	byHand := observedKustomization(t, "by-hand", "./apps/web/production", "shop")
	opts := queryOptions()
	opts.Appliers = []Applier{byHand}
	g := New(coverageFiles(queryTree()), opts)

	applied := g.AppliesFolder(byHand, "apps/web/production")
	assert.Equal(t, FolderApplied, applied.Verdict)
	assert.Equal(t, "Kustomization flux-system/by-hand is read from its cluster, and applies apps/web/production",
		applied.Reason)
	require.Len(t, applied.AppliedBy, 1)
	assert.Equal(t, "Kustomization flux-system/by-hand (read from its cluster)", g.DeployerName(applied.AppliedBy[0]))

	other := g.AppliesFolder(byHand, "apps/api")
	assert.Equal(t, FolderNotApplied, other.Verdict)
	assert.Equal(t, "Kustomization flux-system/by-hand is read from its cluster, and applies nothing under apps/api",
		other.Reason)
}

// The repository's own declaration wins: what a claim read changes nothing while the tree declares the
// applier, and what it read of another object, or could not be parsed, is no declaration of it.
func TestBind_AClaimsReadingOnlyStandsInForAMissingDeclaration(t *testing.T) {
	files := coverageFiles(queryTree())
	declared := observedKustomization(t, "api", "./apps/api", "elsewhere")
	with, without := queryOptions(), queryOptions()
	with.Appliers = []Applier{declared}
	unread := declared
	unread.Declaration = ""
	without.Appliers = []Applier{unread}
	assert.Empty(t, graphDiff(New(files, with), New(files, without)))

	for name, declaration := range map[string]string{
		"of another object": observedKustomization(t, "other", "./apps/web", "").Declaration,
		"not JSON":          "spec: {",
		"null":              "null",
	} {
		t.Run(name, func(t *testing.T) {
			byHand := Applier{Kind: "Kustomization", Namespace: "flux-system", Name: "by-hand", Path: "./apps/web",
				Declaration: declaration, Held: true}
			opts := queryOptions()
			opts.Appliers = []Applier{byHand}
			b := New(files, opts).Bind(byHand)
			assert.Empty(t, b.Deployers)
			assert.False(t, b.Complete())
		})
	}
	assert.Empty(t, DeclarationOf(&unstructured.Unstructured{Object: map[string]any{"kind": "Kustomization"}}),
		"an object with no spec declares nothing")
}
