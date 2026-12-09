// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

func TestGeneratorInputs_NamesEveryInputWithItsEntryFieldAndKey(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/markdown-input")
	entry := GeneratorInput{
		Kustomization: "apps/site/kustomization.yaml", Generator: "generator:apps/site|ConfigMap||site",
		Kind: "ConfigMap", Name: "site", Field: "files",
	}
	guide, conf := entry, entry
	guide.File, guide.Key = "apps/site/docs/guide.md", "guide.md"
	conf.File, conf.Key = "apps/site/nginx.conf", "nginx.conf"
	assert.Equal(t, []GeneratorInput{guide, conf}, g.GeneratorInputs("apps/site"))
	assert.Equal(t, []GeneratorInput{guide, conf}, g.GeneratorInputs("."))
	assert.Empty(t, g.GeneratorInputs("apps/other"))
}

func TestGeneratorInputs_ABasesEnvFileIsAnInputOfTheBaseNotOfTheOverlays(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/base-env-file-two-overlays-two-appliers")
	want := []GeneratorInput{{
		File: "apps/base/config/site.env", Kustomization: "apps/base/kustomization.yaml",
		Generator: "generator:apps/base|ConfigMap||site", Kind: "ConfigMap", Name: "site", Field: "envs",
	}}
	assert.Equal(t, want, g.GeneratorInputs("apps/base"))
	assert.Empty(t, g.GeneratorInputs("apps/prod"), "an overlay that includes the base declares no entry")
}

// A build of an overlay runs the generator of the base it includes, so the inputs it runs are the
// base's, whichever kustomization declares them. A kustomization runs leaves out starts no build: the
// bases only it includes run nothing.
func TestGeneratorInputsRun_AnOverlayRunsTheGeneratorOfItsBase(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/base-env-file-two-overlays-two-appliers")
	want := []GeneratorInput{{
		File: "apps/base/config/site.env", Kustomization: "apps/base/kustomization.yaml",
		Generator: "generator:apps/base|ConfigMap||site", Kind: "ConfigMap", Name: "site", Field: "envs",
	}}
	assert.Equal(t, want, g.GeneratorInputsRun("apps/prod", nil))
	assert.Empty(t, g.GeneratorInputsRun("apps/prod", func(string) bool { return false }))
	assert.Equal(t, g.GeneratorInputs("apps/base"), g.GeneratorInputsRun("apps/base", nil))
}

func TestGeneratorInputs_ASecretGeneratorsInputsAreListedWithTheirKind(t *testing.T) {
	g := depGraphOf(t, "2-rendered/kustomize-overlays")
	var kinds []string
	for _, in := range g.GeneratorInputs("apps/frontend/overlays/production") {
		kinds = append(kinds, in.Kind+" "+in.File)
	}
	assert.Equal(t, []string{
		"ConfigMap apps/frontend/overlays/production/config.properties",
		"Secret apps/frontend/overlays/production/secrets.env",
	}, kinds)
}

// TestGeneratorInputs_AgreesWithTheScanOverTheCorpus holds the graph's inputs to the ones the
// onboarding scan finds without a graph (manifestanalyzer.GeneratorInputFiles), fixture by fixture.
func TestGeneratorInputs_AgreesWithTheScanOverTheCorpus(t *testing.T) {
	root := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts")
	compared := 0
	for _, dir := range fixtureDirs(t, root) {
		rel, err := filepath.Rel(root, dir)
		require.NoError(t, err)
		files, err := ReadTreeFiles(os.DirFS(dir))
		require.NoError(t, err)
		g := New(files, Options{SelfURLs: corpusSelfURLs})
		var graph []string
		for _, in := range g.GeneratorInputs(".") {
			if in.Kind == "ConfigMap" {
				graph = append(graph, in.File)
			}
		}
		scan := manifestanalyzer.GeneratorInputFiles(files)
		assert.Equal(t, scan, dedupeSorted(graph), filepath.ToSlash(rel))
		compared += len(scan)
	}
	assert.Positive(t, compared, "the corpus holds configMapGenerator inputs to compare")
}

func TestReadersOf_AFileTwoEntriesReadNamesBothEntries(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/one-file-two-entries")
	assert.Equal(t, []Reader{
		{Node: "generator:app|ConfigMap||internal", How: "files: motd"},
		{Node: "generator:app|ConfigMap||public", How: "files: banner.txt"},
	}, g.ReadersOf("app/banner.txt"))
}

func TestReadersOf_AnInputAnApplicationAlsoNamesAsAValuesFile(t *testing.T) {
	g := New(scenarioFiles(map[string]string{
		"app/kustomization.yaml": "configMapGenerator:\n- name: values\n  files: [values.yaml]\n" +
			"generatorOptions:\n  disableNameSuffixHash: true\n",
		"app/values.yaml": "replicas: 2\n",
		"argo/app.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: web\n" +
			"  namespace: argocd\nspec:\n  source:\n    repoURL: https://example.org/self.git\n    path: chart\n" +
			"    helm:\n      valueFiles: [../app/values.yaml]\n  destination:\n    namespace: web\n",
		"chart/Chart.yaml":            "apiVersion: v2\nname: web\nversion: 0.1.0\n",
		"chart/templates/config.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web\n",
	}), Options{SelfURLs: []string{"https://example.org/self.git"}})
	readers := g.ReadersOf("app/values.yaml")
	require.Len(t, readers, 2, "%v", readers)
	assert.Equal(t, Reader{Node: "generator:app|ConfigMap||values", How: "files: values.yaml"}, readers[1])
	assert.Equal(t, KindDeployer, g.Kind(readers[0].Node), "%v", readers[0])
	assert.Equal(t, "source[0].helm.valueFiles[0]", readers[0].How)
}

func TestReadersOf_AResourceIsReadByItsBuild(t *testing.T) {
	g := scenarioGraph(t, "kustomize-generators/files-input-fills-its-configmap")
	assert.Equal(t, []Reader{{Node: "build:apps/site", How: "resources"}},
		g.ReadersOf("apps/site/deployment.yaml"))
	assert.Equal(t, []Reader{{Node: "generator:apps/site|ConfigMap||site", How: "files: nginx.conf"}},
		g.ReadersOf("apps/site/nginx.conf"), "the build's own read of an input is its generator's")
}
