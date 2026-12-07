// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"encoding/json"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// A renderer kept across commits renders what a renderer built over the tree after them renders:
// the builds, their render targets, their refusals, their objects with provenance and override
// attribution, and what each build read. Each commit changes one thing the renderer keeps: a
// kustomization (and with it the dye's nonces of every later one), a patch file whose presence
// decides a refusal, a file whose removal empties its directory, a kustomization that becomes a
// Component, a file that takes the place of a directory and the other way round.
func TestTreeRenderer_UpdateRendersWhatAFreshRendererRenders(t *testing.T) {
	const kust = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"
	const deploy = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: 1\n" +
		"  template:\n    spec:\n      containers:\n      - name: app\n        image: app:1\n"
	tree := map[string]string{
		"base/kustomization.yaml":      kust + "resources: [deploy.yaml]\n",
		"base/deploy.yaml":             deploy,
		"a/kustomization.yaml":         kust + "resources: [../base]\nimages:\n- name: app\n  newTag: \"2\"\n",
		"b/kustomization.yaml":         kust + "resources: [../base]\nimages:\n- name: app\n  newTag: \"3\"\n",
		"c/kustomization.yaml":         kust + "resources: [../base]\npatches:\n- path: patch.yaml\n",
		"extra/kustomization.yaml":     kust + "resources: [cm/one.yaml]\n",
		"extra/cm/one.yaml":            "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: one\n",
		"component/kustomization.yaml": kust + "resources: [../base]\n",
	}
	commits := []map[string]*string{
		// a gains a second image entry: every nonce after a's shifts.
		{"a/kustomization.yaml": ptr(kust + "resources: [../base]\nimages:\n- name: app\n  newTag: \"2\"\n" +
			"- name: other\n  newTag: \"9\"\nreplicas:\n- name: web\n  count: 4\n")},
		// The patch c names appears: its refusal changes, and the build with it.
		{"c/patch.yaml": ptr("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: 5\n")},
		// The only file under extra/cm goes: the directory goes with it, and the build fails.
		{"extra/cm/one.yaml": nil},
		// A kustomization becomes a Component, which is never a render target.
		{"component/kustomization.yaml": ptr("apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\n")},
		// The file comes back, and b's images go.
		{"extra/cm/one.yaml": ptr("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: one\n"),
			"b/kustomization.yaml": ptr(kust + "resources: [../base]\n")},
		// A file takes the place of the directory that held it: extra/cm/one.yaml becomes extra/cm.
		{"extra/cm/one.yaml": nil, "extra/cm": ptr("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: one\n"),
			"extra/kustomization.yaml": ptr(kust + "resources: [cm]\n")},
		// And a directory takes the place of the file.
		{"extra/cm": nil, "extra/cm/two.yaml": ptr("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: two\n"),
			"extra/kustomization.yaml": ptr(kust + "resources: [cm/two.yaml]\n")},
	}
	kept := NewTreeRenderer(filesOfTree(tree), TreeRenderOptions{})
	renderAll(kept) // prepare both filesystems, so the updates patch them
	for i, commit := range commits {
		var changes []FileChange
		for p, content := range commit {
			if content == nil {
				delete(tree, p)
				changes = append(changes, FileChange{Path: p, Removed: true})
				continue
			}
			tree[p] = *content
			changes = append(changes, FileChange{Path: p, Content: []byte(*content)})
		}
		kept.Update(changes)
		fresh := NewTreeRenderer(filesOfTree(tree), TreeRenderOptions{})
		require.Equal(t, fresh.RenderTargets(), kept.RenderTargets(), "commit %d", i+1)
		assert.Equal(t, fresh.Builds(), kept.Builds(), "commit %d", i+1)
		for dir := range fresh.Builds() {
			assert.Equal(t, fresh.Unmodelled(dir), kept.Unmodelled(dir), "commit %d: %s", i+1, dir)
		}
		assert.Equal(t, renderAll(fresh), renderAll(kept), "commit %d", i+1)
	}
}

// renderAll renders every target, with what each read, as comparable text.
func renderAll(r *TreeRenderer) map[string]string {
	out := map[string]string{}
	for _, dir := range r.RenderTargets() {
		objects, reads, err := r.RenderRecorded(dir)
		text := mustJSON(objects) + "\n" + mustJSON(reads)
		if err != nil {
			text += "\nerror: " + err.Error()
		}
		out[dir] = text
	}
	return out
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(raw)
}

func filesOfTree(tree map[string]string) []manifestedit.FileContent {
	paths := make([]string, 0, len(tree))
	for p := range tree {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]manifestedit.FileContent, len(paths))
	for i, p := range paths {
		out[i] = manifestedit.FileContent{Path: p, Content: []byte(tree[p])}
	}
	return out
}

func ptr(s string) *string { return &s }

// A rendered object holds only the types an unstructured object may hold, so a caller can copy it.
// kustomize's resources decode an integer as a Go int, which DeepCopy refuses with a panic.
func TestTreeRenderer_RenderedObjectsCanBeCopied(t *testing.T) {
	const kust = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"
	r := NewTreeRenderer(filesOfTree(map[string]string{
		"app/kustomization.yaml": kust + "resources: [deploy.yaml]\n",
		"app/deploy.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: 2\n" +
			"  template:\n    spec:\n      containers:\n      - name: app\n        ports:\n        - containerPort: 8080\n",
	}), TreeRenderOptions{})
	objects, _, err := r.RenderRecorded("app")
	require.NoError(t, err)
	require.Len(t, objects, 1)
	assert.NotPanics(t, func() { objects[0].Object.DeepCopy() })
	replicas, found, err := unstructured.NestedInt64(objects[0].Object.Object, "spec", "replicas")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, int64(2), replicas)
}
