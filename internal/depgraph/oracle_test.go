// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of the output model itself (simulation_test.go). A wrong model hides misses: an output it
// never computes can never be missed. Each test pins what the model says a small tree deploys.

const fluxTreeChain = "clusters/prod/sync.yaml#Kustomization.kustomize.toolkit.fluxcd.io/flux-system/app"

func deployedKeys(out outputSet, chain string) []string {
	var keys []string
	for _, k := range sortedKeys(out) {
		if rest, ok := strings.CutPrefix(k, "deployed:"+chain+"|"); ok {
			keys = append(keys, rest)
		}
	}
	return keys
}

// A Flux Kustomization over a built path sets targetNamespace and substitutes inline variables,
// as Flux's own generator and substitution do.
func TestOracle_FluxBuild(t *testing.T) {
	out := oracleOutputs(coverageFiles(fluxTree(nil)), fluxTreeOptions.SelfURLs)
	assert.Equal(t, []string{"ConfigMap|prod|first", "ConfigMap|prod|second"}, deployedKeys(out, fluxTreeChain))
	assert.Contains(t, out["deployed:"+fluxTreeChain+"|ConfigMap|prod|first"].value, `"color":"red"`,
		"the inline variable is substituted")
	assert.Contains(t, out, "rendered:app|ConfigMap||first", "the render target is an output too")
}

// Without a kustomization, Flux generates one: every manifest under the path, and a subdirectory
// that has one is built instead of read. An opted-out object keeps its token.
func TestOracle_FluxGeneratedPath(t *testing.T) {
	tree := fluxTree(nil)
	delete(tree, "app/kustomization.yaml")
	tree["app/second.yaml"] = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: second\n  annotations:\n" +
		"    kustomize.toolkit.fluxcd.io/substitute: disabled\ndata:\n  color: ${color}\n"
	tree["app/nested/kustomization.yaml"] = coverageKustomization + "resources: [third.yaml]\n"
	tree["app/nested/third.yaml"] = coverageConfigMap("third", "", "blue")
	tree["app/nested/unlisted.yaml"] = coverageConfigMap("unlisted", "", "blue")
	out := oracleOutputs(coverageFiles(tree), fluxTreeOptions.SelfURLs)
	assert.Equal(t, []string{"ConfigMap|prod|first", "ConfigMap|prod|second", "ConfigMap|prod|third"},
		deployedKeys(out, fluxTreeChain))
	assert.Contains(t, out["deployed:"+fluxTreeChain+"|ConfigMap|prod|second"].value, `"color":"${color}"`)
}

// Flux's own transforms apply: a patch and a name prefix in the Kustomization's spec.
func TestOracle_FluxPatchesAndPrefix(t *testing.T) {
	tree := fluxTree(nil)
	tree["clusters/prod/sync.yaml"] = strings.Replace(tree["clusters/prod/sync.yaml"], "  targetNamespace: prod\n",
		"  targetNamespace: prod\n  namePrefix: x-\n  patches:\n  - target:\n      kind: ConfigMap\n"+
			"      name: second\n    patch: |-\n      - op: replace\n        path: /data/color\n        value: green\n", 1)
	out := oracleOutputs(coverageFiles(tree), fluxTreeOptions.SelfURLs)
	assert.Equal(t, []string{"ConfigMap|prod|x-first", "ConfigMap|prod|x-second"}, deployedKeys(out, fluxTreeChain))
	assert.Contains(t, out["deployed:"+fluxTreeChain+"|ConfigMap|prod|x-second"].value, `"color":"green"`)
}

// substituteFrom reads a ConfigMap the tree supplies; one it does not supply is cluster state,
// the same value before and after a commit.
func TestOracle_SubstituteFrom(t *testing.T) {
	tree := fluxTree(nil)
	tree["clusters/prod/sync.yaml"] = strings.Replace(
		tree["clusters/prod/sync.yaml"],
		"  postBuild:\n    substitute:\n      color: red\n",
		"  postBuild:\n    substituteFrom:\n    - kind: ConfigMap\n      name: vars\n    - kind: Secret\n      name: elsewhere\n",
		1,
	)
	tree["clusters/prod/vars.yaml"] = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: vars\n" +
		"  namespace: flux-system\ndata:\n  color: purple\n"
	tree["app/second.yaml"] = coverageConfigMap("second", "", "${shade}")
	out := oracleOutputs(coverageFiles(tree), fluxTreeOptions.SelfURLs)
	assert.Contains(
		t,
		out["deployed:"+fluxTreeChain+"|ConfigMap|prod|first"].value,
		`"color":"cluster:Secret/elsewhere:color"`,
		"a later source overrides an earlier one",
	)
	assert.Contains(
		t,
		out["deployed:"+fluxTreeChain+"|ConfigMap|prod|second"].value,
		`"color":"cluster:Secret/elsewhere:shade"`,
	)
}

// A source the tree's URLs do not name binds nothing: the deployer is unobserved.
func TestOracle_UnboundSourceIsUnobserved(t *testing.T) {
	out := oracleOutputs(coverageFiles(fluxTree(nil)), nil)
	assert.Empty(t, deployedKeys(out, fluxTreeChain))
	assert.Contains(t, out, "unobserved:"+fluxTreeChain)
	assert.Contains(t, out, "rendered:app|ConfigMap||first", "the build is still a render target")
}

// A deployer that another deployer applies is run as applied: the parent's substitution reaches
// the child's spec, and the child's own substitution uses it. The child's document is never read.
func TestOracle_ChildRunsAsApplied(t *testing.T) {
	tree := fluxTree(nil)
	tree["app/kustomization.yaml"] = coverageKustomization + "resources: [child.yaml]\n"
	delete(tree, "app/first.yaml")
	delete(tree, "app/second.yaml")
	tree["app/child.yaml"] = "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n" +
		"  name: child\n  namespace: flux-system\nspec:\n  path: ./child\n  sourceRef:\n    kind: GitRepository\n" +
		"    name: self\n  postBuild:\n    substitute:\n      color: ${color}\n"
	tree["child/kustomization.yaml"] = coverageKustomization + "resources: [cm.yaml]\n"
	tree["child/cm.yaml"] = coverageConfigMap("leaf", "", "${color}")
	tree["clusters/prod/sync.yaml"] = strings.Replace(tree["clusters/prod/sync.yaml"], "targetNamespace: prod",
		"targetNamespace: flux-system", 1)
	out := oracleOutputs(coverageFiles(tree), fluxTreeOptions.SelfURLs)
	child := fluxTreeChain + " > Kustomization.kustomize.toolkit.fluxcd.io/flux-system/child"
	require.Equal(t, []string{"ConfigMap||leaf"}, deployedKeys(out, child))
	assert.Contains(t, out["deployed:"+child+"|ConfigMap||leaf"].value, `"color":"red"`)
}

// A render target no deployer applies is applied by hand, as built: the deployers it renders run
// with the spec the build gives them, a patched path included.
func TestOracle_RenderTargetIsAnEntry(t *testing.T) {
	tree := map[string]string{
		"bootstrap/kustomization.yaml": coverageKustomization + "resources: [app.yaml]\npatches:\n- target:\n" +
			"    kind: Application\n  patch: |-\n    - op: replace\n      path: /spec/source/path\n      value: apps/two\n",
		"bootstrap/app.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: app\n" +
			"  namespace: argocd\nspec:\n  source:\n    repoURL: https://example.org/self.git\n    path: apps/one\n" +
			"  destination:\n    namespace: shop\n",
		"apps/one/cm.yaml": coverageConfigMap("first", "", "blue"),
		"apps/two/cm.yaml": coverageConfigMap("second", "", "blue"),
	}
	out := oracleOutputs(coverageFiles(tree), []string{"https://example.org/self.git"})
	assert.Equal(t, []string{"ConfigMap|shop|second"},
		deployedKeys(out, "build:bootstrap > Application.argoproj.io/argocd/app"))
}

// An Argo CD directory source applies the top level only, unless it recurses, filtered by include
// and exclude, and the destination namespace fills a missing one.
func TestOracle_ArgoDirectory(t *testing.T) {
	app := func(directory string) string {
		return "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: web\n  namespace: argocd\n" +
			"spec:\n  source:\n    repoURL: https://example.org/self.git\n    path: web\n" + directory +
			"  destination:\n    namespace: shop\n"
	}
	tree := map[string]string{
		"web/a.yaml":        coverageConfigMap("a", "", "blue"),
		"web/b.yaml":        coverageConfigMap("b", "other", "blue"),
		"web/skip.yaml":     coverageConfigMap("skip", "", "blue"),
		"web/sub/deep.yaml": coverageConfigMap("deep", "", "blue"),
	}
	chain := "argo.yaml#Application.argoproj.io/argocd/web"
	for _, c := range []struct {
		name, directory string
		want            []string
	}{
		{"top level", "", []string{"ConfigMap|other|b", "ConfigMap|shop|a", "ConfigMap|shop|skip"}},
		{"recurse and exclude", "    directory:\n      recurse: true\n      exclude: 'skip.yaml'\n",
			[]string{"ConfigMap|other|b", "ConfigMap|shop|a", "ConfigMap|shop|deep"}},
		{"include alternatives", "    directory:\n      include: '{a.yaml,b.yaml}'\n",
			[]string{"ConfigMap|other|b", "ConfigMap|shop|a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree["argo.yaml"] = app(c.directory)
			out := oracleOutputs(coverageFiles(tree), []string{"https://example.org/self.git"})
			assert.Equal(t, c.want, deployedKeys(out, chain))
		})
	}
}

// An ApplicationSet directories generator creates one Application per matching directory; any
// other generator is unobserved.
func TestOracle_DirectoryGenerator(t *testing.T) {
	tree := map[string]string{
		"apps/one/cm.yaml":  coverageConfigMap("one", "", "blue"),
		"apps/two/cm.yaml":  coverageConfigMap("two", "", "blue"),
		"apps/skip/cm.yaml": coverageConfigMap("skip", "", "blue"),
		"set.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: apps\n" +
			"  namespace: argocd\nspec:\n  generators:\n  - git:\n      repoURL: https://example.org/self.git\n" +
			"      directories:\n      - path: apps/*\n      - path: apps/skip\n        exclude: true\n" +
			"  template:\n    spec:\n      source:\n        repoURL: https://example.org/self.git\n" +
			"        path: '{{.path.path}}'\n      destination:\n        namespace: '{{.path.basename}}'\n",
	}
	out := oracleOutputs(coverageFiles(tree), []string{"https://example.org/self.git"})
	set := "set.yaml#ApplicationSet.argoproj.io/argocd/apps"
	assert.Equal(t, []string{"ConfigMap||one"}, deployedKeys(out, set+"[apps/one]"),
		"a templated destination namespace is not resolved")
	assert.Equal(t, []string{"ConfigMap||two"}, deployedKeys(out, set+"[apps/two]"))
	assert.Empty(t, deployedKeys(out, set+"[apps/skip]"))

	tree["set.yaml"] = strings.Replace(tree["set.yaml"], "  - git:", "  - list:\n      elements: []\n  - git:", 1)
	assert.Contains(t, oracleOutputs(coverageFiles(tree), []string{"https://example.org/self.git"}), "unobserved:"+set)
}

// A build that fails is one output.
func TestOracle_FailedBuild(t *testing.T) {
	out := oracleOutputs(coverageFiles(map[string]string{
		"app/kustomization.yaml": coverageKustomization + "resources: [missing.yaml]\n",
	}), nil)
	assert.Contains(t, out, "rendered:app|!error")
}

// The rule that maps an output to the node whose reach covers it.
func TestCoverNode(t *testing.T) {
	assert.Equal(t, "rendered:app|ConfigMap||x", coverNode("rendered:app|ConfigMap||x"))
	assert.Equal(t, "build:app", coverNode("rendered:app|!error"))
	assert.Equal(t, "applied:a > b|ConfigMap|ns|x", coverNode("deployed:a > b|ConfigMap|ns|x"))
	assert.Equal(t, "deployer:a > b", coverNode("deployed:a > b|!error"))
	assert.Empty(t, coverNode("unobserved:a"), "only a gap covers an unobserved output")
	assert.Equal(t, "deployer:a", recheckNode("unobserved:a"))
	assert.Equal(t, "deployer:a > b", producerNode("deployed:a > b|ConfigMap|ns|x"))
	assert.Equal(t, "build:app", producerNode("rendered:app|ConfigMap||x"))
	assert.Equal(t, "chart:charts/web", producerNode("unobserved:chart:charts/web"))
	assert.Equal(t, "deployer:a", producerNode("unobserved:a"))
	assert.Equal(t, []string{"deployer:a > b > c", "deployer:a > b", "deployer:a"},
		producerNodes("deployed:a > b > c|ConfigMap|ns|x"))
	assert.Equal(t, []string{"build:app"}, producerNodes("rendered:app|ConfigMap||x"))
}
