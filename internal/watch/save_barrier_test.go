// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/ConfigButler/gitops-reverser/internal/reconcile"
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

// listedObject is one object a barrier's list shows.
type listedObject struct{ uid, rv string }

// barrierListAt lists objects on one page, at the list resourceVersion at.
func barrierListAt(at string, objects ...listedObject) func(
	context.Context, schema.GroupVersionResource, string, metav1.ListOptions,
) (*unstructured.UnstructuredList, error) {
	return func(
		context.Context, schema.GroupVersionResource, string, metav1.ListOptions,
	) (*unstructured.UnstructuredList, error) {
		list := &unstructured.UnstructuredList{}
		list.SetResourceVersion(at)
		for _, object := range objects {
			item := unstructured.Unstructured{}
			item.SetName("cm-" + object.uid)
			item.SetUID(k8stypes.UID(object.uid))
			item.SetResourceVersion(object.rv)
			list.Items = append(list.Items, item)
		}
		return list, nil
	}
}

// deletionBarrierStream is a stream of team-a's ConfigMaps that has handled everything up to 20, and
// whose worker holds the objects held, each taken at its resourceVersion.
func deletionBarrierStream(
	t *testing.T, list func(context.Context, schema.GroupVersionResource, string, metav1.ListOptions,
	) (*unstructured.UnstructuredList, error), held ...listedObject,
) (*Manager, *streamProgress, types.ResourceReference) {
	t.Helper()
	gitDest := types.NewResourceReference("target", "team-a")
	key := targetWatchKey{GVR: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team-a"}
	manager := &Manager{targetWatchList: list}
	progress := manager.trackStreamProgress(gitDest, key)
	for _, object := range held {
		progress.took(k8stypes.UID(object.uid), object.rv, false)
	}
	manager.advanceStreamProgress(gitDest, key, "20")
	return manager, progress, gitDest
}

// A deletion just before the save is in no list, but the stream still holds the object: the save
// waits until the stream has handed the worker that removal, though it has handled the newest write
// the list shows.
func TestSaveBarrier_ADeletionJustBeforeTheSaveHoldsIt(t *testing.T) {
	manager, progress, gitDest := deletionBarrierStream(t,
		barrierListAt("31", listedObject{uid: "kept", rv: "12"}),
		listedObject{uid: "kept", rv: "12"}, listedObject{uid: "deleted", rv: "15"})

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Zero(t, delivered.Load(), "the deletion of \"deleted\" is not on the worker's queue yet")

	progress.took("kept", "26", false)
	assert.Zero(t, delivered.Load(), "another object's write is not the removal the save waits for")

	progress.took("deleted", "25", true)
	assert.Equal(t, int32(1), delivered.Load(), "the removal is on the worker's queue, ahead of the save")
}

// An object the stream took after the list could not be in it: it is no removal, and does not hold
// the save until the barrier's limit.
func TestSaveBarrier_AnObjectTakenAfterTheListIsNoRemoval(t *testing.T) {
	manager, _, gitDest := deletionBarrierStream(t,
		barrierListAt("31", listedObject{uid: "kept", rv: "12"}),
		listedObject{uid: "kept", rv: "12"}, listedObject{uid: "created-later", rv: "35"})

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Equal(t, int32(1), delivered.Load())
}

// A snapshot that leaves the deleted object out is its removal, but the worker can still discard it:
// the object stays held until the worker has settled that snapshot.
func TestSaveBarrier_ASnapshotWithoutTheObjectAnswersOnceSettled(t *testing.T) {
	manager, progress, gitDest := deletionBarrierStream(t,
		barrierListAt("31"), listedObject{uid: "deleted", rv: "15"})

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	settled := progress.adopt(map[k8stypes.UID]uint64{})
	assert.Zero(t, delivered.Load(), "the worker has not settled the snapshot that removes the object")

	settled()
	assert.Equal(t, int32(1), delivered.Load())
}

// An object a snapshot and the save's list both left out, that the stream takes again after the list
// before the snapshot settles, no longer holds the save: its event rides the worker's queue behind
// the snapshot that removes it.
func TestSaveBarrier_AnObjectBackAfterTheListIsNoLongerARemoval(t *testing.T) {
	manager, progress, gitDest := deletionBarrierStream(t,
		barrierListAt("31"), listedObject{uid: "back", rv: "15"})

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	settled := progress.adopt(map[k8stypes.UID]uint64{})
	assert.Zero(t, delivered.Load(), "the snapshot that removes \"back\" is not settled")

	progress.took("back", "35", false)
	assert.Equal(t, int32(1), delivered.Load(), "the stream took \"back\" again after the list")
	settled()
	assert.Equal(t, int32(1), delivered.Load())
}

// A snapshot the worker discards is never settled. The fresh one that replaces it marks the object
// again, and only its settling releases it: a late answer for the first does not.
func TestSaveBarrier_ADiscardedSnapshotReleasesNothing(t *testing.T) {
	manager, progress, gitDest := deletionBarrierStream(t,
		barrierListAt("31"), listedObject{uid: "deleted", rv: "15"})

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	discarded := progress.adopt(map[k8stypes.UID]uint64{})
	fresh := progress.adopt(map[k8stypes.UID]uint64{})

	discarded()
	assert.Zero(t, delivered.Load(), "the discarded snapshot removed nothing")
	fresh()
	assert.Equal(t, int32(1), delivered.Load())
}

// An object a snapshot left out that is back on a live event before the worker settled that snapshot
// stays held when it is settled: its later deletion, not yet handed on, still holds a save.
func TestSaveBarrier_AnObjectBackBeforeItsSnapshotSettledStaysHeld(t *testing.T) {
	manager, progress, gitDest := deletionBarrierStream(t,
		barrierListAt("31", listedObject{uid: "kept", rv: "12"}),
		listedObject{uid: "kept", rv: "12"}, listedObject{uid: "back", rv: "15"})
	settled := progress.adopt(map[k8stypes.UID]uint64{"kept": 12})
	progress.took("back", "20", false)
	settled()

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Zero(t, delivered.Load(), "the list at the save no longer shows \"back\": it was deleted")

	progress.took("back", "25", true)
	assert.Equal(t, int32(1), delivered.Load())
}

// An object deleted and created again under its name has a new UID. The list shows the new one, and
// the save waits for the removal of the old one, which the stream hands on first.
func TestSaveBarrier_ARecreateWaitsForTheOldUID(t *testing.T) {
	manager, progress, gitDest := deletionBarrierStream(t,
		barrierListAt("31", listedObject{uid: "new", rv: "28"}), listedObject{uid: "old", rv: "15"})

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Zero(t, delivered.Load())

	progress.took("old", "27", true)
	progress.advance("27")
	assert.Zero(t, delivered.Load(), "the new object's create at 28 is before the save too")

	progress.took("new", "28", false)
	progress.advance("28")
	assert.Equal(t, int32(1), delivered.Load())
}

// A list whose own resourceVersion is not a number cannot tell a removal from a later create: the
// barrier waits for no removal, as it did before it knew any.
func TestSaveBarrier_AListWithoutANumericVersionWaitsForNoRemoval(t *testing.T) {
	manager, _, gitDest := deletionBarrierStream(t, barrierListAt(""), listedObject{uid: "deleted", rv: "15"})

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Equal(t, int32(1), delivered.Load())
}

// The stream records what the worker took where its change filter does: a routed create is held, and
// a routed delete releases it, which answers a save that waits for that removal.
func TestSaveBarrier_TheStreamReleasesAnObjectWhenItRoutesItsDeletion(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	events := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	key := targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}
	manager := &Manager{
		EventRouter: &EventRouter{
			Log:              logr.Discard(),
			gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): events},
		},
		targetWatchList: barrierListAt("31"),
	}
	stream := testStream(key)
	stream.progress = manager.trackStreamProgress(gitDest, key)

	created := configMapObject("12")
	created.SetUID("demo-uid")
	route := func(eventType watch.EventType, obj *unstructured.Unstructured) {
		t.Helper()
		rv, err := manager.routeLiveTargetWatchEvent(context.Background(), logr.Discard(), gitDest, stream,
			watch.Event{Type: eventType, Object: obj})
		require.NoError(t, err)
		manager.advanceStreamProgress(gitDest, key, rv)
	}
	route(watch.Added, created)

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, "30", func() {
		// Checked as the barrier answers: the DELETE is on the worker's queue before the save is let go.
		assert.Len(t, enqueuer.events, 2, "the deletion is queued before the save is answered")
		delivered.Add(1)
	})
	require.NoError(t, err)
	assert.Zero(t, delivered.Load(), "the stream holds demo, which the list made after its deletion lacks")

	deleted := configMapObject("25")
	deleted.SetUID("demo-uid")
	route(watch.Deleted, deleted)
	assert.Equal(t, int32(1), delivered.Load())
	assert.Equal(t, "DELETE", enqueuer.events[1].Operation)
}
