// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Reads names every file a build opened, whichever kustomization field named it, including the
// ones a hand-written list of fields forgets (configurations, a component of a component).
func TestTreeRenderer_Reads(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [cm.yaml]\ncomponents: [../outer]\n" +
			"configurations: [config.yaml]\n")},
		{Path: "app/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")},
		{Path: "app/config.yaml", Content: []byte("commonLabels:\n- path: data\n  create: true\n")},
		{Path: "outer/kustomization.yaml", Content: []byte("apiVersion: kustomize.config.k8s.io/v1alpha1\n" +
			"kind: Component\ncomponents: [../inner]\n")},
		{Path: "inner/kustomization.yaml", Content: []byte("apiVersion: kustomize.config.k8s.io/v1alpha1\n" +
			"kind: Component\nlabels:\n- pairs:\n    inner: \"yes\"\n")},
		{Path: "unread/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n")},
	}
	r := NewTreeRenderer(files, TreeRenderOptions{})
	reads, err := r.Reads("app")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"app/cm.yaml", "app/config.yaml", "app/kustomization.yaml",
		"inner/kustomization.yaml", "outer/kustomization.yaml",
	}, reads.Files)
	assert.Contains(t, reads.Dirs, "app")
	assert.Contains(t, reads.Dirs, "inner")
	assert.NotContains(t, reads.Dirs, "unread")

	// The recording filesystem is put back: a plain render afterwards is unaffected.
	objects, err := r.Render("app")
	require.NoError(t, err)
	assert.Len(t, objects, 1)
}

// A build that fails still reports what it read before failing.
func TestTreeRenderer_ReadsOfAFailedBuild(t *testing.T) {
	r := NewTreeRenderer([]manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [missing.yaml]\n")},
	}, TreeRenderOptions{})
	reads, err := r.Reads("app")
	require.Error(t, err)
	assert.Contains(t, reads.Files, "app/kustomization.yaml")
	assert.Contains(t, reads.Dirs, "app")
}

// ReadsWith records the build of a rewritten kustomization: here one with a component appended,
// as Flux appends spec.components. The component and the file it patches from are read; the
// plain build reads neither.
func TestTreeRenderer_ReadsWith(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		{Path: "app/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")},
		{Path: "component/kustomization.yaml", Content: []byte("apiVersion: kustomize.config.k8s.io/v1alpha1\n" +
			"kind: Component\npatches:\n- path: ../patches/cm.yaml\n")},
		{Path: "patches/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n" +
			"data:\n  a: b\n")},
	}
	r := NewTreeRenderer(files, TreeRenderOptions{})
	plain, err := r.Reads("app")
	require.NoError(t, err)
	assert.NotContains(t, plain.Files, "patches/cm.yaml")

	reads, err := r.ReadsWith("app", map[string][]byte{
		"app/kustomization.yaml": []byte("resources: [cm.yaml]\ncomponents: [../component]\n"),
	})
	require.NoError(t, err)
	assert.Contains(t, reads.Files, "component/kustomization.yaml")
	assert.Contains(t, reads.Files, "patches/cm.yaml")

	again, err := r.Reads("app")
	require.NoError(t, err)
	assert.Equal(t, plain, again, "the plain tree is left as it was")
}

// RenderRecorded is Render and Reads in one build: the same objects, attribution and reads. A
// build that reads no kustomization the dye rewrites is not dyed, and attributes nothing.
func TestTreeRenderer_RenderRecorded(t *testing.T) {
	deployment := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: 1\n" +
		"  template:\n    spec:\n      containers:\n      - name: web\n        image: nginx:1.0\n"
	files := []manifestedit.FileContent{
		{Path: "base/kustomization.yaml", Content: []byte("resources: [deployment.yaml]\n")},
		{Path: "base/deployment.yaml", Content: []byte(deployment)},
		{Path: "prod/kustomization.yaml", Content: []byte("resources: [../base]\nimages:\n- name: nginx\n" +
			"  newTag: \"2.0\"\n")},
		{Path: "plain/kustomization.yaml", Content: []byte("resources: [deployment.yaml]\n")},
		{Path: "plain/deployment.yaml", Content: []byte(deployment)},
	}
	r := NewTreeRenderer(files, TreeRenderOptions{})
	for _, dir := range []string{"prod", "plain"} {
		objects, reads, err := r.RenderRecorded(dir)
		require.NoError(t, err)
		wantReads, err := r.Reads(dir)
		require.NoError(t, err)
		assert.Equal(t, wantReads, reads, dir)
		want, err := r.Render(dir)
		require.NoError(t, err)
		require.Len(t, objects, len(want), dir)
		assert.Equal(t, want[0].Object, objects[0].Object, dir)
		require.NotNil(t, objects[0].Overrides, dir)
		assert.Equal(t, want[0].Overrides, objects[0].Overrides, "%s: attributed as Render attributes it", dir)
		if dir == "plain" {
			// A build that reads no dyed kustomization is not dyed again: it carries its render and
			// no entry.
			require.NotEmpty(t, objects[0].Overrides.Images)
			for _, image := range objects[0].Overrides.Images {
				assert.Nil(t, image.Tag)
			}
		}
	}

	_, reads, err := r.RenderRecorded("missing")
	require.Error(t, err)
	assert.Empty(t, reads.Files)
}

// RenderWithRecorded is RenderWith and ReadsWith in one build.
func TestTreeRenderer_RenderWithRecorded(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		{Path: "app/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")},
		{Path: "component/kustomization.yaml", Content: []byte("apiVersion: kustomize.config.k8s.io/v1alpha1\n" +
			"kind: Component\npatches:\n- path: ../patches/cm.yaml\n")},
		{Path: "patches/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n" +
			"data:\n  a: b\n")},
	}
	replace := map[string][]byte{"app/kustomization.yaml": []byte("resources: [cm.yaml]\ncomponents: [../component]\n")}
	r := NewTreeRenderer(files, TreeRenderOptions{})
	objects, reads, err := r.RenderWithRecorded("app", replace)
	require.NoError(t, err)
	wantReads, err := r.ReadsWith("app", replace)
	require.NoError(t, err)
	assert.Equal(t, wantReads, reads)
	want, err := r.RenderWith("app", replace)
	require.NoError(t, err)
	assert.Equal(t, want, objects)
	assert.Equal(t, "b", objects[0].Object.Object["data"].(map[string]any)["a"])

	_, failed, err := r.RenderWithRecorded("app", map[string][]byte{
		"app/kustomization.yaml": []byte("resources: [missing.yaml]\n"),
	})
	require.Error(t, err)
	assert.Contains(t, failed.Files, "app/kustomization.yaml")
}

// Whether an images: entry's newName is attributed is decided per build, from the entries the
// build reads: a rename chain in another folder leaves this folder's renames attributed, and one in
// the build's own kustomizations leaves them unattributed.
func TestTreeRenderer_RenameChainElsewhereLeavesNamesAttributed(t *testing.T) {
	deployment := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n" +
		"  template:\n    spec:\n      containers:\n      - name: web\n        image: app:1\n"
	files := []manifestedit.FileContent{
		{Path: "renamed/kustomization.yaml", Content: []byte("resources: [deployment.yaml]\nimages:\n" +
			"- name: app\n  newName: mirror/app\n")},
		{Path: "renamed/deployment.yaml", Content: []byte(deployment)},
		{Path: "chained/kustomization.yaml", Content: []byte("resources: [deployment.yaml]\nimages:\n" +
			"- name: app\n  newName: other\n- name: other\n  newTag: \"2\"\n")},
		{Path: "chained/deployment.yaml", Content: []byte(deployment)},
	}
	nameEntry := func(r *TreeRenderer, dir string) *ImageOverride {
		objects, err := r.Render(dir)
		require.NoError(t, err)
		require.Len(t, objects, 1)
		require.NotNil(t, objects[0].Overrides)
		for _, image := range objects[0].Overrides.Images {
			return image.Name
		}
		t.Fatalf("%s renders no image", dir)
		return nil
	}
	r := NewTreeRenderer(files, TreeRenderOptions{})
	entry := nameEntry(r, "renamed")
	require.NotNil(t, entry, "a chain in another folder leaves the rename attributed")
	assert.Equal(t, "renamed/kustomization.yaml", entry.Source)
	assert.Nil(t, nameEntry(r, "chained"), "a chain the build reads leaves its rename unattributed")

	_, reads, err := r.RenderRecorded("renamed")
	require.NoError(t, err)
	assert.NotContains(t, reads.Files, "chained/kustomization.yaml")
}
