// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	onDemandOverlay = "resources: [../base]\n"
	onDemandBase    = "resources: [cm.yaml]\n"
	onDemandObject  = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n"
)

// A base's kustomization that could not be read was never checked for what a build must not do, such as
// fetching a resource over the network. A build does not read it later, when the reader works again: it
// fails until an update gives its content.
func TestTreeRenderer_AnUnreadBaseStaysUnreadUntilAnUpdate(t *testing.T) {
	const remote = "resources: [https://example.invalid/deploy.yaml]\n"
	reads := 0
	r := NewTreeRenderer(nil, TreeRenderOptions{Read: func(string, string) ([]byte, error) {
		reads++
		return []byte(remote), nil
	}})
	r.Update([]FileChange{
		{Path: "overlay/kustomization.yaml", Content: []byte(onDemandOverlay)},
		{Path: "base/kustomization.yaml", Blob: "remote"},
		{Path: "base/cm.yaml", Content: []byte(onDemandObject)},
	})
	_, err := r.Render("overlay")
	require.ErrorContains(t, err, "read base/kustomization.yaml: it could not be read when the tree was")
	assert.Positive(t, reads, "the reader works again")

	r.Update([]FileChange{{Path: "base/kustomization.yaml", Content: []byte(remote)}})
	_, err = r.Render("overlay")
	require.ErrorIs(t, err, errRemoteFetch)

	r.Update([]FileChange{{Path: "base/kustomization.yaml", Content: []byte(onDemandBase)}})
	objects, err := r.Render("overlay")
	require.NoError(t, err)
	assert.Len(t, objects, 1)
}

// Kustomize refuses a folder with two kustomization files, and takes the second when it cannot read the
// first. A build that went past a read that failed is not what a controller builds, so it fails.
func TestTreeRenderer_ASecondKustomizationDoesNotHideAnUnreadOne(t *testing.T) {
	r := NewTreeRenderer(nil, TreeRenderOptions{Read: func(string, string) ([]byte, error) {
		return nil, errors.New("the file is too large")
	}})
	r.Update([]FileChange{
		{Path: "overlay/kustomization.yaml", Content: []byte(onDemandOverlay)},
		{Path: "base/kustomization.yaml", Blob: "large"},
		{Path: "base/kustomization.yml", Content: []byte(onDemandBase)},
		{Path: "base/cm.yaml", Content: []byte(onDemandObject)},
	})
	_, err := r.Render("overlay")
	require.ErrorContains(t, err, "read base/kustomization.yaml: the file is too large")
}
