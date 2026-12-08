// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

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

// A configurations: file can make an images: entry rewrite metadata/name: kustomize renames the
// ConfigMap site to prod-site, and the renderer says the transformation may have renamed it, whether
// the configuration is the kustomization's own or a base's, which kustomize merges into the overlay.
// A build that declares none, beside it in the tree, is not marked.
func TestRender_AConfigurationMarksEveryTransformationOfTheBuildAsMayRename(t *testing.T) {
	gen := "configMapGenerator:\n- name: site\n  literals: [a=1]\ngeneratorOptions:\n  disableNameSuffixHash: true\n"
	images := "images:\n- name: site\n  newName: prod-site\n"
	files := map[string]string{
		"base/kustomization.yaml":    "configurations: [names.yaml]\n" + gen,
		"base/names.yaml":            "images:\n- path: metadata/name\n  kind: ConfigMap\n",
		"overlay/kustomization.yaml": "resources: [../base]\n" + images,
		"plain/kustomization.yaml":   images + gen,
	}
	got := renderedTransformations(t, files, "overlay")
	assert.Equal(t, []Transformation{
		{ConfiguredIn: "overlay/kustomization.yaml", Kind: "ImageTagTransformer", WritesName: true},
	}, got["prod-site"], "kustomize renamed site through the base's configuration")

	got = renderedTransformations(t, files, "plain")
	assert.Equal(t, []Transformation{{ConfiguredIn: "plain/kustomization.yaml", Kind: "ImageTagTransformer"}},
		got["site"], "no configuration: the images: entry keeps the name")
}
