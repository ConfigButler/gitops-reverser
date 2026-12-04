// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of the coverage oracle itself. A wrong oracle hides misses: an output it never renders
// can never be missed. Each test pins what the oracle says a small tree deploys.

func appliedKeys(out outputSet, deployer string) []string {
	var keys []string
	for _, k := range sortedKeys(out) {
		if strings.HasPrefix(k, "applied:"+deployer+"|") {
			keys = append(keys, strings.TrimPrefix(k, "applied:"+deployer+"|"))
		}
	}
	return keys
}

// A Flux Kustomization over a built path sets targetNamespace and substitutes inline variables;
// each applied object is covered by the rendered object it came from.
func TestOracle_FluxBuild(t *testing.T) {
	out := oracleOutputs(coverageFiles(fluxTree(nil)), fluxTreeOptions.SelfURLs)
	assert.Equal(t, []string{"ConfigMap|prod|first", "ConfigMap|prod|second"}, appliedKeys(out, fluxTreeDeployer))
	first := out["applied:"+fluxTreeDeployer+"|ConfigMap|prod|first"]
	assert.Contains(t, first.value, `"color":"red"`, "the inline variable is substituted")
	assert.Equal(t, []string{"rendered:app|ConfigMap||first", "build:app"}, first.covers)
	assert.Equal(t, fluxTreeDeployer, first.deployer)
}

// Without a kustomization, Flux applies every manifest under the path, and builds a subdirectory
// that has one instead of reading its files. An opted-out object keeps its token.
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
		appliedKeys(out, fluxTreeDeployer))
	assert.Contains(t, out["applied:"+fluxTreeDeployer+"|ConfigMap|prod|second"].value, `"color":"${color}"`)
	assert.Equal(t, []string{"doc:app/first.yaml#ConfigMap/first"},
		out["applied:"+fluxTreeDeployer+"|ConfigMap|prod|first"].covers)
}

// A source the tree's URLs do not name binds nothing: the oracle applies nothing for it.
func TestOracle_UnboundSourceAppliesNothing(t *testing.T) {
	out := oracleOutputs(coverageFiles(fluxTree(nil)), nil)
	assert.Empty(t, appliedKeys(out, fluxTreeDeployer))
	assert.Contains(t, out, "rendered:app|ConfigMap||first", "the build is still a render root")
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
	dep := "deployer:argo.yaml#Application.argoproj.io/argocd/web"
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
			assert.Equal(t, c.want, appliedKeys(out, dep))
		})
	}
}

// An ApplicationSet directories generator creates one Application per matching directory.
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
	set := "deployer:set.yaml#ApplicationSet.argoproj.io/argocd/apps"
	assert.Equal(t, []string{"ConfigMap||one"}, appliedKeys(out, set+"[apps/one]"),
		"a templated destination namespace is not resolved")
	assert.Equal(t, []string{"ConfigMap||two"}, appliedKeys(out, set+"[apps/two]"))
	assert.Empty(t, appliedKeys(out, set+"[apps/skip]"))
}

// A build that fails is one output, covered by its build.
func TestOracle_FailedBuild(t *testing.T) {
	out := oracleOutputs(coverageFiles(map[string]string{
		"app/kustomization.yaml": coverageKustomization + "resources: [missing.yaml]\n",
	}), nil)
	failed, ok := out["rendered:app|!error"]
	require.True(t, ok)
	assert.Equal(t, []string{"build:app"}, failed.covers)
}

// Substitution leaves a token the inline map does not set, honors defaults by replacing the whole
// token, and does nothing to an object that opts out by label.
func TestSubstitute(t *testing.T) {
	obj, ok := parseObject("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n" +
		"  a: ${set}\n  b: ${set:=fallback}\n  c: ${unset}\n")
	require.True(t, ok)
	got := substitute(obj, map[string]string{"set": "value"})
	assert.Equal(t, map[string]any{"a": "value", "b": "value", "c": "${unset}"}, got.Object["data"])

	obj.SetLabels(map[string]string{"kustomize.toolkit.fluxcd.io/substitute": "disabled"})
	assert.Equal(t, "${set}", substitute(obj, map[string]string{"set": "value"}).Object["data"].(map[string]any)["a"])
}

func TestGlobMatch(t *testing.T) {
	assert.True(t, globMatch("*.yaml", "sub/a.yaml"))
	assert.True(t, globMatch("{a.yaml,b.yaml}", "b.yaml"))
	assert.False(t, globMatch("sub/*.json", "sub/a.yaml"))
	assert.True(t, globMatch("sub/*.yaml", "sub/a.yaml"))
}

// The coverage rule: an output is covered by any of its cover nodes, or by its deployer's
// definition, never by the deployer reached through what it applies.
func TestOutputCoveredBy(t *testing.T) {
	o := output{covers: []string{"rendered:x", "build:x"}, deployer: "deployer:d"}
	assert.True(t, o.coveredBy(setOf([]string{"build:x"}), nil))
	assert.True(t, o.coveredBy(nil, setOf([]string{"deployer:d"})))
	assert.False(t, o.coveredBy(setOf([]string{"deployer:d"}), nil),
		"a deployer reached only as a dependent is not a changed definition")
}

// definitionsReached counts a deployer whose declaration or input is reached, and not one reached
// only through what it applies.
func TestDefinitionsReached(t *testing.T) {
	g := New(coverageFiles(fluxTree(nil)), fluxTreeOptions)
	decl := "doc:clusters/prod/sync.yaml#Kustomization.kustomize.toolkit.fluxcd.io/flux-system/app"
	assert.Contains(t, definitionsReached(setOf([]string{decl}), g), fluxTreeDeployer)
	assert.NotContains(t, definitionsReached(setOf([]string{"rendered:app|ConfigMap||first"}), g), fluxTreeDeployer)
}

// A directories generator nested in a matrix still names the path of each Application.
func TestOracle_MatrixDirectoryGenerator(t *testing.T) {
	tree := map[string]string{
		"apps/one/cm.yaml": coverageConfigMap("one", "", "blue"),
		"set.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata:\n  name: apps\n" +
			"  namespace: argocd\nspec:\n  generators:\n  - matrix:\n      generators:\n      - clusters: {}\n" +
			"      - git:\n          repoURL: https://example.org/self.git\n          directories:\n" +
			"          - path: apps/*\n  template:\n    spec:\n      source:\n" +
			"        repoURL: https://example.org/self.git\n        path: '{{.path.path}}'\n",
	}
	out := oracleOutputs(coverageFiles(tree), []string{"https://example.org/self.git"})
	set := "deployer:set.yaml#ApplicationSet.argoproj.io/argocd/apps"
	assert.Equal(t, []string{"ConfigMap||one"}, appliedKeys(out, set+"[apps/one]"))
}

// After the re-render rule, reaching a build covers an output only when the graphs hold no node
// for the output itself: otherwise that node was compared, and must be reached unsettled.
func TestOutputCoveredSettled(t *testing.T) {
	o := output{covers: []string{"rendered:x", "build:x"}, deployer: "deployer:d"}
	known := func(id string) bool { return id == "rendered:x" }
	unknown := func(string) bool { return false }
	assert.False(t, o.coveredSettled(setOf([]string{"build:x"}), nil, known), "the object itself was compared")
	assert.True(t, o.coveredSettled(setOf([]string{"rendered:x"}), nil, known))
	assert.True(t, o.coveredSettled(setOf([]string{"build:x"}), nil, unknown),
		"no node to compare: the build covers it")
	assert.True(t, o.coveredSettled(nil, setOf([]string{"deployer:d"}), known))
}
