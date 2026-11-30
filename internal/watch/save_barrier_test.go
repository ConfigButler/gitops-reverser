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

// A save waits for each stream to handle the newest write accepted before it (25), and no further: a
// write accepted after the save (40) does not hold it.
func TestSaveBarrier_AStreamAnswersOnceItHandledTheWritesBeforeTheSave(t *testing.T) {
	gitDest := types.NewResourceReference("target", "team-a")
	key := targetWatchKey{GVR: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team-a"}
	manager := &Manager{targetWatchList: barrierList("12", "25", "40")}
	manager.trackStreamProgress(gitDest, key)
	manager.advanceStreamProgress(gitDest, key, "20")

	var delivered atomic.Int32
	streams, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Equal(t, 1, streams)
	assert.Zero(t, delivered.Load(), "the write at 25 came before the save at 30 and is not handled yet")

	manager.advanceStreamProgress(gitDest, key, "25")
	assert.Equal(t, int32(1), delivered.Load(), "every write before the save is on the worker's queue")
}

// A write accepted after the save does not hold it: the person who filed the save and then made the
// edit it is for must have the save attached before that edit is committed. A mark at the save itself
// held it until exactly that edit was handled, and with a short window the edit was committed alone.
func TestSaveBarrier_AWriteAfterTheSaveDoesNotHoldIt(t *testing.T) {
	gitDest := types.NewResourceReference("target", "team-a")
	key := targetWatchKey{GVR: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team-a"}
	manager := &Manager{targetWatchList: barrierList("12", "40")}
	manager.trackStreamProgress(gitDest, key)
	manager.advanceStreamProgress(gitDest, key, "20")

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Equal(t, int32(1), delivered.Load(), "the stream has handled every write before the save")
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
