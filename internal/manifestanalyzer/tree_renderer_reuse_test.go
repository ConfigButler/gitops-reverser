// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

func evidenceTree() []manifestedit.FileContent {
	kust := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"
	return []manifestedit.FileContent{
		{Path: "base/kustomization.yaml", Content: []byte(kust + "resources: [deploy.yaml]\n")},
		{Path: "base/deploy.yaml", Content: []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n" +
			"spec:\n  template:\n    spec:\n      containers:\n      - name: app\n        image: app:1\n")},
		{Path: "prod/kustomization.yaml", Content: []byte(kust + "namespace: prod\nresources: [../base]\n" +
			"images:\n- name: app\n  newTag: \"2\"\n")},
	}
}

// The renderer prepares the tree once and swaps each root's kustomization in and out. Rendering
// roots in any order, a base on its own included, gives what a fresh render of each gives.
func TestTreeRenderer_ReusedTreeRendersAsFresh(t *testing.T) {
	files := evidenceTree()
	r := NewTreeRenderer(files, TreeRenderOptions{})
	for _, dir := range []string{"base", "prod", "base", "prod"} {
		got, err := r.Render(dir)
		require.NoError(t, err)
		fresh, err := NewTreeRenderer(files, TreeRenderOptions{}).Render(dir)
		require.NoError(t, err)
		assert.Equal(t, fresh, got, dir)
	}
	prod, err := r.Render("prod")
	require.NoError(t, err)
	require.Len(t, prod, 1)
	assert.Equal(t, "base/deploy.yaml", prod[0].OriginPath)
	require.NotNil(t, prod[0].Overrides, "the dyed tree attributes the overlay's images: entry")
}

// A counterfactual other than the dye renders afresh, and a replaced kustomization is read again.
func TestTreeRenderer_RenderWithReadsReplacedKustomizations(t *testing.T) {
	r := NewTreeRenderer(evidenceTree(), TreeRenderOptions{})
	staging := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: staging\n" +
		"resources: [../base]\n"
	got, err := r.RenderWith("prod", map[string][]byte{"prod/kustomization.yaml": []byte(staging)})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "staging", got[0].Object.GetNamespace())

	plain, err := r.Render("prod")
	require.NoError(t, err)
	assert.Equal(t, "prod", plain[0].Object.GetNamespace(), "the counterfactual left the prepared tree alone")
}

// A tree that cannot be written fails every render, as a fresh render of each root would.
func TestTreeRenderer_UnwritableTreeFailsEveryRender(t *testing.T) {
	files := append(evidenceTree(), manifestedit.FileContent{Path: "prod/bad\x00name.yaml", Content: []byte("x: 1\n")})
	r := NewTreeRenderer(files, TreeRenderOptions{})
	_, freshErr := renderRoot(files, "prod")
	_, err := r.Render("prod")
	assert.Equal(t, freshErr != nil, err != nil)
}
