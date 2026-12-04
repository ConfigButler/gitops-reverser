// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// The exported renderer reports what kustomize says about each object: origin, transformers and
// the images: entry that supplies a tag.
func TestTreeRenderer_Evidence(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "base/kustomization.yaml", Content: []byte(
			"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [deploy.yaml]\n")},
		{Path: "base/deploy.yaml", Content: []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n" +
			"spec:\n  template:\n    spec:\n      containers:\n      - name: web\n        image: nginx:1.0\n")},
		{Path: "prod/kustomization.yaml", Content: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
			"kind: Kustomization\nnamePrefix: prod-\nresources: [../base]\nimages:\n- name: nginx\n  newTag: \"2.0\"\n")},
		{Path: "flux/kustomization.yaml", Content: []byte(
			"apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: x\n")},
	}
	r := NewTreeRenderer(files, TreeRenderOptions{
		NotABuild: func(p string, _ []byte) bool { return p == "flux/kustomization.yaml" },
	})
	assert.Equal(t, map[string]string{
		"base": "base/kustomization.yaml",
		"prod": "prod/kustomization.yaml",
	}, r.Builds())
	assert.Equal(t, []string{"prod"}, r.RenderTargets())
	assert.Contains(t, r.Unmodelled("prod"), "namePrefix")
	assert.Nil(t, r.Unmodelled("nowhere"))

	out, err := r.Render("prod")
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.Equal(t, "prod-web", out[0].Object.GetName())
	assert.Equal(t, "base/deploy.yaml", out[0].OriginPath)
	assert.Contains(t, out[0].TransformedBy,
		Transformation{ConfiguredIn: "prod/kustomization.yaml", Kind: "PrefixTransformer"})
	require.NotNil(t, out[0].Overrides)
	for _, img := range out[0].Overrides.Images {
		require.NotNil(t, img.Tag)
		assert.Equal(t, "prod/kustomization.yaml", img.Tag.Source)
	}

	dyed, err := r.RenderWith("prod", map[string][]byte{"base/deploy.yaml": []byte(
		"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  annotations:\n    dye: base\n")})
	require.NoError(t, err)
	require.Len(t, dyed, 1)
	assert.Equal(t, "base", dyed[0].Object.GetAnnotations()["dye"])
	assert.Nil(t, dyed[0].Overrides)

	_, err = r.Render("missing")
	require.Error(t, err)
}

func TestKustomizeEntryHelpers(t *testing.T) {
	assert.Equal(t, "base/x.yaml", KustomizeEntryPath("prod", "../base/x.yaml"))
	assert.Empty(t, KustomizeEntryPath("prod", "../../escape.yaml"))
	assert.True(t, IsRemoteKustomizeEntry("github.com/org/repo//base?ref=v1"))
	assert.False(t, IsRemoteKustomizeEntry("../base"))
	key, file, ok := SplitGeneratorFileSource("app.properties=files/app.properties")
	assert.Equal(t, []any{"app.properties", "files/app.properties", true}, []any{key, file, ok})
}
