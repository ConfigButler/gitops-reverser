// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Two kinds named Kustomization in two groups are two objects, and neither overwrites the other.
func TestRenderedView_KeysCarryTheGroup(t *testing.T) {
	view, err := RenderedView([]manifestedit.FileContent{
		{Path: "flux.yaml", Content: []byte("apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\n" +
			"metadata:\n  name: apps\n  namespace: flux-system\n")},
		{Path: "other.yaml", Content: []byte("apiVersion: example.org/v1\nkind: Kustomization\n" +
			"metadata:\n  name: apps\n  namespace: flux-system\n")},
		{Path: "values.yaml", Content: []byte("replicas: 2\n")},
	})
	require.NoError(t, err)
	assert.Contains(t, view, "flux.yaml|Kustomization.kustomize.toolkit.fluxcd.io|flux-system|apps")
	assert.Contains(t, view, "other.yaml|Kustomization.example.org|flux-system|apps")
	assert.Len(t, view, 2, "a document without a kind is not deployed")
}

// One object deployed from two files makes the view unavailable, not a silent overwrite.
func TestRenderedView_DuplicateIdentityIsAnError(t *testing.T) {
	cm := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  namespace: a\n")
	_, err := RenderedView([]manifestedit.FileContent{
		{Path: "one.yaml", Content: cm},
		{Path: "two.yaml", Content: cm},
	})
	require.ErrorIs(t, err, errDuplicateIdentity)

	_, err = RenderedView(
		[]manifestedit.FileContent{{Path: "all.yaml", Content: append(append(cm, "---\n"...), cm...)}},
	)
	require.ErrorIs(t, err, errDuplicateIdentity)
}

// A file holding an empty document keeps every document after it: DocumentCount skips the empty
// one, so a loop bounded by the count stopped short of the last.
func TestRenderedView_EmptyDocumentKeepsTheLast(t *testing.T) {
	view, err := RenderedView([]manifestedit.FileContent{{Path: "all.yaml", Content: []byte(
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n---\n---\n" +
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: b\n")}})
	require.NoError(t, err)
	assert.Contains(t, view, "all.yaml|ConfigMap.||a")
	assert.Contains(t, view, "all.yaml|ConfigMap.||b")
}

// A file under a kustomization that the build does not list is not deployed, nor is a patch:
// a deployer builds the directory and applies only what the build lists. Without a
// kustomization above it, a file is deployed on its own.
func TestRenderedView_UnlistedFileUnderKustomizationIsNotDeployed(t *testing.T) {
	cm := func(name string) []byte {
		return []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  a: b\n")
	}
	view, err := RenderedView([]manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
			"kind: Kustomization\nresources: [listed.yaml]\npatches:\n- path: patch.yaml\n")},
		{Path: "app/listed.yaml", Content: cm("listed")},
		{Path: "app/patch.yaml", Content: cm("listed")},
		{Path: "app/unlisted.yaml", Content: cm("unlisted")},
		{Path: "app/sub/nested.yaml", Content: cm("nested")},
		{Path: "plain/alone.yaml", Content: cm("alone")},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"app|ConfigMap.||listed", "plain/alone.yaml|ConfigMap.||alone"}, sortedViewKeys(view))
}

func sortedViewKeys(view map[string]string) []string {
	out := make([]string, 0, len(view))
	for k := range view {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
