// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// A save waits for each stream to pass the save itself: a write accepted after the save (40) does not
// hold it, and a write accepted before it does, until the stream has handled it.
func TestSaveBarrier_AStreamAnswersOnceItPassedTheSave(t *testing.T) {
	gitDest := types.NewResourceReference("target", "team-a")
	key := targetWatchKey{GVR: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team-a"}
	manager := &Manager{targetWatchList: barrierList("12", "40")}
	manager.trackStreamProgress(gitDest, key)
	manager.advanceStreamProgress(gitDest, key, "20")

	var delivered atomic.Int32
	streams, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Equal(t, 1, streams)
	assert.Zero(t, delivered.Load(), "the stream may still hold a write between 20 and the save at 30")

	manager.advanceStreamProgress(gitDest, key, "29")
	assert.Zero(t, delivered.Load())
	manager.advanceStreamProgress(gitDest, key, "40")
	assert.Equal(t, int32(1), delivered.Load(), "past the save, every earlier write is on the worker's queue")
}

// A quiet collection, whose newest write came before the save, answers once it handled that write: it
// has nothing more to deliver, and must not hold the save until a bookmark.
func TestSaveBarrier_AQuietCollectionDoesNotHoldTheSave(t *testing.T) {
	gitDest := types.NewResourceReference("target", "team-a")
	key := targetWatchKey{GVR: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team-a"}
	manager := &Manager{targetWatchList: barrierList("12")}
	manager.trackStreamProgress(gitDest, key)
	manager.advanceStreamProgress(gitDest, key, "12")

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "90", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Equal(t, int32(1), delivered.Load())
}

// A save whose resourceVersion is not a number cannot be placed among the writes: the barrier fails,
// and the caller attaches without it.
func TestSaveBarrier_ANonNumericResourceVersionFails(t *testing.T) {
	manager := &Manager{targetWatchList: barrierList("12")}
	_, err := manager.SaveBarrier(context.Background(), types.NewResourceReference("target", "team-a"), "abc",
		func() {})
	require.Error(t, err)
}
