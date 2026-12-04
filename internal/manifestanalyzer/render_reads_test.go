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
