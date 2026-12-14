// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// barrierList lists objects with the given resourceVersions, two to a page.
func barrierList(rvs ...string) func(
	context.Context, schema.GroupVersionResource, string, metav1.ListOptions,
) (*unstructured.UnstructuredList, error) {
	return func(
		_ context.Context, _ schema.GroupVersionResource, _ string, opts metav1.ListOptions,
	) (*unstructured.UnstructuredList, error) {
		start := 0
		if opts.Continue != "" {
			start = 2
		}
		list := &unstructured.UnstructuredList{}
		for i := start; i < len(rvs) && i < start+2; i++ {
			item := unstructured.Unstructured{}
			item.SetName("cm")
			item.SetResourceVersion(rvs[i])
			list.Items = append(list.Items, item)
		}
		if start == 0 && len(rvs) > 2 {
			list.SetContinue("next")
		}
		return list, nil
	}
}

// A stream replaced by a newer one for the same collection keeps the newer one's progress when it
// stops: a save's barrier waits for the stream that runs.
func TestStreamProgress_AStoppedStreamDoesNotRemoveItsReplacement(t *testing.T) {
	gitDest := types.NewResourceReference("target", "team-a")
	key := targetWatchKey{GVR: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team-a"}
	manager := &Manager{}
	old := manager.trackStreamProgress(gitDest, key)
	newer := manager.trackStreamProgress(gitDest, key)
	manager.untrackStreamProgress(gitDest, key, old)
	assert.Same(t, newer, manager.streamProgress[gitDest.Key()][key.Collection()])
	manager.untrackStreamProgress(gitDest, key, newer)
	assert.Empty(t, manager.streamProgress)
}
