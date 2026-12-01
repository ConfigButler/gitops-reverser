// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// tooLargeResourceVersion is the API server's answer to a list at a resourceVersion its storage has
// not reached: a 504 Timeout whose cause says so, as k8s.io/apiserver's storage builds it.
func tooLargeResourceVersion() error {
	err := apierrors.NewTimeoutError("Too large resource version: 30, current: 20", 1)
	err.ErrStatus.Details.Causes = []metav1.StatusCause{{
		Type: metav1.CauseTypeResourceVersionTooLarge, Message: "Too large resource version",
	}}
	return err
}

// historyWrite is one write to the fake collection: an object's create or update at rv, or its
// deletion.
type historyWrite struct {
	uid     string
	rv      uint64
	deleted bool
}

// collectionHistory is a fake API server's history of one collection, which answers a barrier's
// lists the way the measured API server does (test/mutationlab/corpus/list/positions-across-types):
// a list now shows each object at its newest write, at the cluster's revision now; a list exactly at
// R shows the collection as it stood at R, at R. Pages hold two objects.
type collectionHistory struct {
	writes []historyWrite
	now    uint64
	// refuseExact and refuseMetadata are what the API server answers a list at a resourceVersion,
	// or a metadata-only list, instead of serving it. hangExact holds a list at a resourceVersion
	// until it is canceled, as one the storage has not reached does for about 43 seconds.
	hangExact      bool
	refuseExact    error
	refuseMetadata error
	calls          []metav1.ListOptions
	metadataCalls  atomic.Int32
	fullCalls      atomic.Int32
}

// at is the collection as it stood at revision r, ordered by UID.
func (h *collectionHistory) at(r uint64) []historyWrite {
	newest := map[string]historyWrite{}
	for _, w := range h.writes {
		if w.rv <= r {
			newest[w.uid] = w
		}
	}
	var objects []historyWrite
	for _, w := range newest {
		if !w.deleted {
			objects = append(objects, w)
		}
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].uid < objects[j].uid })
	return objects
}

// page answers one page of a list, as its revision, its objects, and the next page's token.
func (h *collectionHistory) page(opts metav1.ListOptions) (string, []historyWrite, string, error) {
	h.calls = append(h.calls, opts)
	revision, offset := h.now, 0
	switch {
	case opts.Continue != "":
		// Measured: the token carries the list's resourceVersion, and the API server refuses either
		// field beside it.
		if opts.ResourceVersion != "" || opts.ResourceVersionMatch != "" {
			return "", nil, "", apierrors.NewBadRequest("resourceVersionMatch is forbidden when continue is provided")
		}
		r, o, err := parseContinue(opts.Continue)
		if err != nil {
			return "", nil, "", err
		}
		revision, offset = r, o
	case opts.ResourceVersionMatch == metav1.ResourceVersionMatchExact:
		if h.refuseExact != nil {
			return "", nil, "", h.refuseExact
		}
		r, err := strconv.ParseUint(opts.ResourceVersion, 10, 64)
		if err != nil {
			return "", nil, "", apierrors.NewBadRequest(err.Error())
		}
		revision = r
	}
	objects := h.at(revision)
	end := min(offset+2, len(objects))
	next := ""
	if end < len(objects) {
		next = strconv.FormatUint(revision, 10) + "/" + strconv.Itoa(end)
	}
	return strconv.FormatUint(revision, 10), objects[offset:end], next, nil
}

// parseContinue reads a continue token, "<revision>/<offset>".
func parseContinue(token string) (uint64, int, error) {
	revision, offset, ok := strings.Cut(token, "/")
	if !ok {
		return 0, 0, errors.New("malformed continue token")
	}
	r, err := strconv.ParseUint(revision, 10, 64)
	if err != nil {
		return 0, 0, err
	}
	o, err := strconv.Atoi(offset)
	if err != nil {
		return 0, 0, err
	}
	return r, o, nil
}

func (h *collectionHistory) metadataList(
	ctx context.Context, _ schema.GroupVersionResource, _ string, opts metav1.ListOptions,
) (*metav1.PartialObjectMetadataList, error) {
	h.metadataCalls.Add(1)
	if h.hangExact && opts.ResourceVersionMatch == metav1.ResourceVersionMatchExact {
		h.calls = append(h.calls, opts)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if h.refuseMetadata != nil {
		return nil, h.refuseMetadata
	}
	revision, objects, next, err := h.page(opts)
	if err != nil {
		return nil, err
	}
	list := &metav1.PartialObjectMetadataList{}
	list.ResourceVersion, list.Continue = revision, next
	for _, o := range objects {
		list.Items = append(list.Items, metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
			Name: "cm-" + o.uid, UID: k8stypes.UID(o.uid), ResourceVersion: strconv.FormatUint(o.rv, 10),
		}})
	}
	return list, nil
}

func (h *collectionHistory) fullList(
	_ context.Context, _ schema.GroupVersionResource, _ string, opts metav1.ListOptions,
) (*unstructured.UnstructuredList, error) {
	h.fullCalls.Add(1)
	revision, objects, next, err := h.page(opts)
	if err != nil {
		return nil, err
	}
	list := &unstructured.UnstructuredList{}
	list.SetResourceVersion(revision)
	list.SetContinue(next)
	for _, o := range objects {
		item := unstructured.Unstructured{}
		item.SetName("cm-" + o.uid)
		item.SetUID(k8stypes.UID(o.uid))
		item.SetResourceVersion(strconv.FormatUint(o.rv, 10))
		list.Items = append(list.Items, item)
	}
	return list, nil
}

// historyStream is a stream of team-a's ConfigMaps over history, that has handled everything up to
// seen and whose worker holds held.
func historyStream(
	t *testing.T, history *collectionHistory, seen string, held ...listedObject,
) (*Manager, *streamProgress, types.ResourceReference) {
	t.Helper()
	gitDest := types.NewResourceReference("target", "team-a")
	key := targetWatchKey{GVR: configmapsGVR, Namespace: "team-a"}
	manager := &Manager{targetWatchList: history.fullList, targetWatchMetadataList: history.metadataList}
	progress := manager.trackStreamProgress(gitDest, key)
	for _, object := range held {
		progress.took(k8stypes.UID(object.uid), object.rv, false)
	}
	manager.advanceStreamProgress(gitDest, key, seen)
	return manager, progress, gitDest
}

// saveBarrier runs a save's barrier at save and counts its answers.
func saveBarrier(
	t *testing.T, manager *Manager, gitDest types.ResourceReference, save string,
) *atomic.Int32 {
	t.Helper()
	var delivered atomic.Int32
	_, err := manager.SaveBarrier(context.Background(), gitDest, save, func() { delivered.Add(1) })
	require.NoError(t, err)
	return &delivered
}

// A save's barrier lists the collection as it stood at the save's own resourceVersion, metadata only;
// every later page is continued by its token alone.
func TestSaveBarrier_ListsMetadataExactlyAtTheSave(t *testing.T) {
	history := &collectionHistory{now: 40, writes: []historyWrite{
		{uid: "a", rv: 12}, {uid: "b", rv: 14}, {uid: "c", rv: 16},
	}}
	manager, _, gitDest := historyStream(t, history, "20")

	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.Equal(t, int32(1), delivered.Load())
	require.Len(t, history.calls, 2, "three objects, two to a page")
	assert.Equal(t, "30", history.calls[0].ResourceVersion)
	assert.Equal(t, metav1.ResourceVersionMatchExact, history.calls[0].ResourceVersionMatch)
	assert.Equal(t, int64(barrierListPage), history.calls[0].Limit)
	assert.Empty(t, history.calls[1].ResourceVersion, "a continued page carries no resourceVersion")
	assert.NotEmpty(t, history.calls[1].Continue)
	assert.Zero(t, history.fullCalls.Load(), "the barrier reads no object's content")
}

// An object written before the save and again after it shows its earlier write in the list at the
// save: the save waits for that write, which a list made now could not show.
func TestSaveBarrier_AnObjectWrittenAgainAfterTheSaveHoldsItForTheEarlierWrite(t *testing.T) {
	history := &collectionHistory{now: 40, writes: []historyWrite{
		{uid: "a", rv: 12}, {uid: "a", rv: 25}, {uid: "a", rv: 35},
	}}
	manager, progress, gitDest := historyStream(t, history, "20", listedObject{uid: "a", rv: "12"})

	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.Zero(t, delivered.Load(), "the write at 25 came before the save and is not handled yet")

	progress.took("a", "25", false)
	progress.advance("25")
	assert.Equal(t, int32(1), delivered.Load())
}

// A deletion after the save is still in the list at the save: the save does not wait for it.
func TestSaveBarrier_ADeletionAfterTheSaveDoesNotHoldIt(t *testing.T) {
	history := &collectionHistory{now: 40, writes: []historyWrite{
		{uid: "kept", rv: 12}, {uid: "gone", rv: 15}, {uid: "gone", rv: 35, deleted: true},
	}}
	manager, _, gitDest := historyStream(t, history, "20",
		listedObject{uid: "kept", rv: "12"}, listedObject{uid: "gone", rv: "15"})

	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.Equal(t, int32(1), delivered.Load())
}

// A deletion before the save is in no list at the save: the save waits for its removal.
func TestSaveBarrier_ADeletionBeforeTheSaveHoldsItInTheExactList(t *testing.T) {
	history := &collectionHistory{now: 40, writes: []historyWrite{
		{uid: "kept", rv: 12}, {uid: "gone", rv: 15}, {uid: "gone", rv: 25, deleted: true},
	}}
	manager, progress, gitDest := historyStream(t, history, "20",
		listedObject{uid: "kept", rv: "12"}, listedObject{uid: "gone", rv: "15"})

	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.Zero(t, delivered.Load())

	progress.took("gone", "25", true)
	assert.Equal(t, int32(1), delivered.Load())
}

// A stream that has handled a version past the save has handed on everything before it, and answers
// without a list.
func TestSaveBarrier_AStreamPastTheSaveAnswersWithoutAList(t *testing.T) {
	history := &collectionHistory{now: 40, writes: []historyWrite{{uid: "a", rv: 12}}}
	manager, _, gitDest := historyStream(t, history, "33", listedObject{uid: "a", rv: "12"})

	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.Equal(t, int32(1), delivered.Load())
	assert.Empty(t, history.calls)
}

// A stream past the save whose snapshot's removals are still unsettled lists the collection: one of
// them may be a deletion before the save.
func TestSaveBarrier_AStreamPastTheSaveWithAnUnsettledSnapshotLists(t *testing.T) {
	history := &collectionHistory{now: 40, writes: []historyWrite{
		{uid: "gone", rv: 15}, {uid: "gone", rv: 25, deleted: true},
	}}
	manager, progress, gitDest := historyStream(t, history, "20", listedObject{uid: "gone", rv: "15"})
	settled := progress.adopt(map[k8stypes.UID]uint64{})
	progress.advance("33")

	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.NotEmpty(t, history.calls)
	assert.Zero(t, delivered.Load(), "the snapshot that removes \"gone\" is not settled")

	settled()
	assert.Equal(t, int32(1), delivered.Load())
}

// A collection that refuses the list at the save's resourceVersion, as one served by another API
// server does, is listed as it is now, capped at the save; and the refusal is remembered, so the next
// save does not ask again.
func TestSaveBarrier_ARefusedExactListFallsBackAndIsRemembered(t *testing.T) {
	history := &collectionHistory{
		now:         40,
		writes:      []historyWrite{{uid: "a", rv: 25}, {uid: "b", rv: 35}},
		refuseExact: tooLargeResourceVersion(),
	}
	manager, progress, gitDest := historyStream(t, history, "20")

	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.Zero(t, delivered.Load(), "the plain list still marks the write at 25, before the save")
	progress.advance("25")
	assert.Equal(t, int32(1), delivered.Load(), "the write at 35, after the save, does not hold it")

	history.calls = nil
	saveBarrier(t, manager, gitDest, "31")
	require.Len(t, history.calls, 1)
	assert.Empty(t, history.calls[0].ResourceVersionMatch, "the refusal is remembered")
}

// An expired resourceVersion is the moment's, not the collection's: the barrier falls back, and the
// next save asks for the exact list again.
func TestSaveBarrier_AnExpiredExactListIsNotRemembered(t *testing.T) {
	history := &collectionHistory{
		now:         40,
		writes:      []historyWrite{{uid: "a", rv: 12}},
		refuseExact: apierrors.NewResourceExpired("too old resource version: 30 (35)"),
	}
	manager, _, gitDest := historyStream(t, history, "20")
	saveBarrier(t, manager, gitDest, "30")

	history.refuseExact = nil
	history.calls = nil
	saveBarrier(t, manager, gitDest, "31")
	require.NotEmpty(t, history.calls)
	assert.Equal(t, metav1.ResourceVersionMatchExact, history.calls[0].ResourceVersionMatch)
}

// An error that is no answer of the API server's, such as a dropped connection, is not remembered
// either.
func TestSaveBarrier_AConnectionErrorIsNotRemembered(t *testing.T) {
	history := &collectionHistory{
		now:         40,
		writes:      []historyWrite{{uid: "a", rv: 12}},
		refuseExact: errors.New("connection reset by peer"),
	}
	manager, progress, gitDest := historyStream(t, history, "20")
	saveBarrier(t, manager, gitDest, "30")

	progress.mu.Lock()
	defer progress.mu.Unlock()
	assert.False(t, progress.exactRefused)
}

// An answer about the moment, not the collection, is not remembered: a busy or unavailable API
// server, a timeout that is not the storage's "Too large resource version", or an Internal Error that
// is not etcd's future revision. The next save asks for the exact list again.
func TestSaveBarrier_ATransientRefusalIsNotRemembered(t *testing.T) {
	for name, refusal := range map[string]error{
		"too many requests":   apierrors.NewTooManyRequests("slow down", 1),
		"service unavailable": apierrors.NewServiceUnavailable("starting"),
		"server timeout":      apierrors.NewServerTimeout(schema.GroupResource{Resource: "configmaps"}, "list", 1),
		"timeout":             apierrors.NewTimeoutError("request did not complete", 1),
		"internal error":      apierrors.NewInternalError(errors.New("etcdserver: leader changed")),
	} {
		t.Run(name, func(t *testing.T) {
			history := &collectionHistory{now: 40, writes: []historyWrite{{uid: "a", rv: 12}}, refuseExact: refusal}
			manager, progress, gitDest := historyStream(t, history, "20")
			saveBarrier(t, manager, gitDest, "30")

			progress.mu.Lock()
			defer progress.mu.Unlock()
			assert.False(t, progress.exactRefused)
		})
	}
}

// An Internal Error is the collection's answer: an aggregated API server on its own etcd refuses a
// list at a resourceVersion that etcd has not reached with one.
func TestSaveBarrier_AnInternalErrorRefusalIsRemembered(t *testing.T) {
	history := &collectionHistory{
		now:         40,
		writes:      []historyWrite{{uid: "a", rv: 12}},
		refuseExact: apierrors.NewInternalError(errors.New("etcdserver: mvcc: required revision is a future revision")),
	}
	manager, progress, gitDest := historyStream(t, history, "20")
	saveBarrier(t, manager, gitDest, "30")

	progress.mu.Lock()
	defer progress.mu.Unlock()
	assert.True(t, progress.exactRefused)
}

// A backend error that passes leaves the next save its list at the save: an object written before
// that save, and again after it, still holds it until the earlier write is handed on.
func TestSaveBarrier_AnInternalErrorThatPassesKeepsTheNextSaveOrdered(t *testing.T) {
	history := &collectionHistory{
		now:         40,
		writes:      []historyWrite{{uid: "a", rv: 12}, {uid: "a", rv: 25}, {uid: "a", rv: 35}},
		refuseExact: apierrors.NewInternalError(errors.New("etcdserver: leader changed")),
	}
	manager, progress, gitDest := historyStream(t, history, "20", listedObject{uid: "a", rv: "12"})
	saveBarrier(t, manager, gitDest, "22")

	history.refuseExact = nil
	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.Zero(t, delivered.Load(), "the list at the save shows the write at 25, which the stream has not handed on")
	progress.advance("25")
	assert.Equal(t, int32(1), delivered.Load())
}

// A collection served without metadata-only lists is listed in full, still at the save, so the
// earlier write of an object written again after the save holds it; and the refusal is remembered.
func TestSaveBarrier_ARefusedMetadataListFallsBackToTheFullList(t *testing.T) {
	history := &collectionHistory{
		now:            40,
		writes:         []historyWrite{{uid: "a", rv: 25}, {uid: "a", rv: 35}},
		refuseMetadata: apierrors.NewGenericServerResponse(406, "list", schema.GroupResource{}, "", "", 0, false),
	}
	manager, progress, gitDest := historyStream(t, history, "20")

	delivered := saveBarrier(t, manager, gitDest, "30")
	assert.Zero(t, delivered.Load(), "the full list at the save shows the write at 25, not the one at 35")
	progress.advance("25")
	assert.Equal(t, int32(1), delivered.Load())
	progress.mu.Lock()
	assert.False(t, progress.exactRefused, "the list at the save was not what the collection refused")
	progress.mu.Unlock()

	history.calls = nil
	metadataCalls := history.metadataCalls.Load()
	saveBarrier(t, manager, gitDest, "31")
	assert.Equal(t, metadataCalls, history.metadataCalls.Load(), "the refusal is remembered")
	require.NotEmpty(t, history.calls)
	assert.Equal(t, metav1.ResourceVersionMatchExact, history.calls[0].ResourceVersionMatch,
		"the full list is still taken at the save")
}

// A metadata-only list that failed for no answer of the API server's, such as a dropped connection,
// is not remembered as refused, even though the full list then served.
func TestSaveBarrier_ADroppedMetadataListIsNotRemembered(t *testing.T) {
	history := &collectionHistory{
		now:            40,
		writes:         []historyWrite{{uid: "a", rv: 12}},
		refuseMetadata: errors.New("connection reset by peer"),
	}
	manager, progress, gitDest := historyStream(t, history, "20")
	saveBarrier(t, manager, gitDest, "30")

	progress.mu.Lock()
	defer progress.mu.Unlock()
	assert.False(t, progress.metadataRefused)
}

// A barrier whose limit ends while it lists does not fall back: the caller attaches without it.
func TestSaveBarrier_ACanceledListDoesNotFallBack(t *testing.T) {
	history := &collectionHistory{now: 40, writes: []historyWrite{{uid: "a", rv: 12}}}
	manager, _, gitDest := historyStream(t, history, "5")
	ctx, cancel := context.WithCancel(context.Background())
	manager.targetWatchMetadataList = func(
		context.Context, schema.GroupVersionResource, string, metav1.ListOptions,
	) (*metav1.PartialObjectMetadataList, error) {
		cancel()
		return nil, context.Canceled
	}

	_, err := manager.SaveBarrier(ctx, gitDest, "30", func() {})
	require.Error(t, err)
	assert.Zero(t, history.fullCalls.Load())
}

// An apply window's barrier has no save to list at: it lists metadata as the collection is now.
func TestApplyBarrier_ListsMetadataAsTheCollectionIsNow(t *testing.T) {
	history := &collectionHistory{now: 40, writes: []historyWrite{{uid: "a", rv: 12}, {uid: "a", rv: 35}}}
	manager, progress, gitDest := historyStream(t, history, "20")

	var delivered atomic.Int32
	_, err := manager.ApplyBarrier(context.Background(), gitDest, func() { delivered.Add(1) })
	require.NoError(t, err)
	require.NotEmpty(t, history.calls)
	assert.Empty(t, history.calls[0].ResourceVersion)
	assert.Zero(t, history.fullCalls.Load())
	assert.Zero(t, delivered.Load(), "the newest write, at 35, is not handled yet")

	progress.advance("35")
	assert.Equal(t, int32(1), delivered.Load())
}

// A list at a resourceVersion the collection's storage has not reached, such as a type kept in
// another etcd, fails only after about 43 seconds, past the barrier's limit. The barrier bounds it,
// lists the collection as it is now within its limit, and does not ask again.
func TestSaveBarrier_AnExactListPastItsBoundFallsBackWithinTheLimit(t *testing.T) {
	history := &collectionHistory{
		now: 40, writes: []historyWrite{{uid: "a", rv: 12}}, hangExact: true,
	}
	manager, _, gitDest := historyStream(t, history, "20")
	manager.exactListTimeout = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var delivered atomic.Int32
	_, err := manager.SaveBarrier(ctx, gitDest, "30", func() { delivered.Add(1) })
	require.NoError(t, err)
	assert.Equal(t, int32(1), delivered.Load())

	history.calls = nil
	saveBarrier(t, manager, gitDest, "31")
	require.Len(t, history.calls, 1)
	assert.Empty(t, history.calls[0].ResourceVersionMatch, "the timed-out list is remembered as refused")
}

// Each stream's list is recorded by how it was served: at the save's resourceVersion, and as the
// collection is now once that list was refused. A stream past the save lists nothing and records
// nothing.
func TestBarrierList_RecordsHowEachListWasServed(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	history := &collectionHistory{now: 40, writes: []historyWrite{{uid: "a", rv: 12}}}
	manager, progress, gitDest := historyStream(t, history, "20")

	saveBarrier(t, manager, gitDest, "30")
	history.refuseExact = tooLargeResourceVersion()
	saveBarrier(t, manager, gitDest, "31")
	progress.advance("35")
	saveBarrier(t, manager, gitDest, "32")

	for at, want := range map[string]uint64{"save": 1, "now": 1} {
		count, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_barrier_list_duration_seconds",
			map[string]string{"barrier": "save", "at": at, "objects": "metadata"})
		assert.Equal(t, want, count, at)
	}
	total, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_barrier_list_duration_seconds",
		map[string]string{"barrier": "save"})
	assert.Equal(t, uint64(2), total, "the stream past the save at 32 listed nothing")
}
