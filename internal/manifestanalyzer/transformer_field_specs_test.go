// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// imagesOnConfigMapNames is a configurations: file that makes every images: entry rewrite the name of
// a ConfigMap whose name matches its image name.
const imagesOnConfigMapNames = "images:\n- path: metadata/name\n  kind: ConfigMap\n"

// renderedTransformations builds dir of files and returns, per rendered object name, the
// transformations kustomize recorded on it.
func renderedTransformations(t *testing.T, files map[string]string, dir string) map[string][]Transformation {
	t.Helper()
	var tree []manifestedit.FileContent
	for p, c := range files {
		tree = append(tree, manifestedit.FileContent{Path: p, Content: []byte(c)})
	}
	objects, err := NewTreeRenderer(tree, TreeRenderOptions{}).Render(dir)
	require.NoError(t, err)
	out := map[string][]Transformation{}
	for _, o := range objects {
		out[o.Object.GetName()] = o.TransformedBy
	}
	return out
}

// An images: entry renames a generated ConfigMap when a configurations: file lists metadata/name for
// it, and the renderer says so on the transformation kustomize recorded.
func TestRender_AConfiguredImageFieldSpecOnNamesMarksTheTransformation(t *testing.T) {
	got := renderedTransformations(t, map[string]string{
		"app/kustomization.yaml": "configurations: [names.yaml]\nimages:\n- name: site\n  newName: prod-site\n" +
			"configMapGenerator:\n- name: site\n  literals: [a=1]\n" +
			"generatorOptions:\n  disableNameSuffixHash: true\n",
		"app/names.yaml": imagesOnConfigMapNames,
	}, "app")
	require.Contains(t, got, "prod-site", "kustomize renamed site through the configured field spec")
	assert.Equal(t, []Transformation{
		{ConfiguredIn: "app/kustomization.yaml", Kind: "ImageTagTransformer", WritesName: true},
	}, got["prod-site"])
}

// A base's configuration reaches the overlay's images: entries, which kustomize merges it into; an
// overlay's configuration never reaches the base's.
func TestRender_ABaseConfigurationReachesTheOverlaysImageEntries(t *testing.T) {
	gen := "configMapGenerator:\n- name: site\n  literals: [a=1]\ngeneratorOptions:\n  disableNameSuffixHash: true\n"
	got := renderedTransformations(t, map[string]string{
		"base/kustomization.yaml":    "configurations: [names.yaml]\n" + gen,
		"base/names.yaml":            imagesOnConfigMapNames,
		"overlay/kustomization.yaml": "resources: [../base]\nimages:\n- name: site\n  newName: prod-site\n",
	}, "overlay")
	assert.Equal(t, []Transformation{
		{ConfiguredIn: "overlay/kustomization.yaml", Kind: "ImageTagTransformer", WritesName: true},
	}, got["prod-site"])

	got = renderedTransformations(t, map[string]string{
		"base/kustomization.yaml": "images:\n- name: nginx\n  newTag: \"1.27\"\nresources: [deploy.yaml]\n",
		"base/deploy.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  template:\n" +
			"    spec:\n      containers:\n      - name: web\n        image: nginx\n",
		"overlay/kustomization.yaml": "resources: [../base]\nconfigurations: [names.yaml]\n" +
			"images:\n- name: other\n  newTag: \"2\"\n",
		"overlay/names.yaml": "images:\n- path: metadata/name\n  kind: Deployment\n",
	}, "overlay")
	assert.Equal(t, []Transformation{
		{ConfiguredIn: "base/kustomization.yaml", Kind: "ImageTagTransformer"},
		{ConfiguredIn: "overlay/kustomization.yaml", Kind: "ImageTagTransformer", WritesName: true},
	}, got["web"], "the base's entry runs with the base's field specs alone")
}

func TestNameSpecsOfConfiguration(t *testing.T) {
	specs := nameSpecsOfConfiguration([]byte("images:\n- path: /metadata/name/\n  kind: ConfigMap\n" +
		"- path: spec/image\n  kind: Widget\nnameReference:\n- kind: Secret\n  fieldSpecs: []\n" +
		"commonLabels:\n- path: metadata/name\n  group: example.com\n"))
	assert.Len(t, specs["ImageTagTransformer"], 1, "only the name path counts; slashes are trimmed")
	assert.Len(t, specs["LabelTransformer"], 1)
	assert.Empty(t, specs["NamespaceTransformer"])
	assert.Nil(t, nameSpecsOfConfiguration([]byte("images: [unclosed")))
}
