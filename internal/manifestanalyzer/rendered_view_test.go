// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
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
