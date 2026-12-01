// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// The watch side of an apply window's barrier (internal/git/apply_barrier.go). A window whose
// operation completed asks, for each GitTarget its applier covers, to hear from every running stream
// once that stream has handled every write its collection held at that moment. The mark is the
// newest resourceVersion among the collection's objects, from a list made now: the position of the
// latest write to anything in it. A stream records how far it has got each time it records its
// cursor, after the event was routed, so the answer it sends from there rides the worker's queue
// behind every event it routed first.
//
// The mark is an object's resourceVersion, not the list's. The list's is the source cluster's
// current position, which a quiet stream only passes on a bookmark, and a bookmark can be a minute
// away. An object's is a write the stream will see, or has seen.
//
// A deletion is in no list, so no mark covers it. The stream knows what the worker holds from it,
// though: an object it holds, taken no later than the list, that the list no longer shows was
// deleted, or left the selection, and the stream will hand that removal on. The barrier waits for
// those removals too (streamProgress.await).
//
// A barrier reads only each object's UID and resourceVersion, so it lists metadata only. A save's
// barrier lists the collection as it stood at the save's own resourceVersion (save_barrier.go). A
// collection that refuses either list gets the plain one, in full, as it is now; a refusal that is
// the collection's own, not the moment's, is remembered for the stream's life, so later barriers do
// not pay for it again.
//
// resourceVersions are compared as numbers. The Kubernetes API leaves them opaque, and a source
// whose resourceVersions do not parse as one fails the barrier, so its window closes after its grace
// alone.

// barrierListPage is the page size of the list a barrier takes of a stream's collection.
const barrierListPage = 500

// exactListTimeout bounds one list at a resourceVersion. A healthy one takes a fraction of a second;
// one at a resourceVersion the collection's storage has not reached, such as a type kept in another
// etcd, waits for it and fails "Too large resource version" only after about 43 seconds
// (test/mutationlab/corpus/list/positions-across-types), past the barrier's own limit. Past this
// bound the barrier lists the collection as it is now, and remembers the refusal.
const exactListTimeout = 2 * time.Second

// streamProgress is how far one running target stream has got: the newest resourceVersion it has
// handled, an event or a bookmark; the objects the branch worker holds from it; and the barriers
// waiting for it to get further.
type streamProgress struct {
	key targetWatchKey

	mu   sync.Mutex
	seen uint64
	// held is every object the worker took from this stream and has not taken the removal of, by
	// UID, with the resourceVersion it was taken at (zero when that is not a number). The stream
	// writes it where its change filter does: a routed event, or an enqueued snapshot.
	held map[k8stypes.UID]uint64
	// leaving is every held object a snapshot left out, by that snapshot's number. The snapshot is the
	// object's removal, and the worker can still discard it, so the object stays held until the
	// worker has settled that snapshot (adopt).
	leaving   map[k8stypes.UID]uint64
	snapshots uint64
	waiting   []progressWaiter
	// exactRefused and metadataRefused are the barrier lists this collection refused once, by an
	// answer of the API server's, not of the moment: a type served by another API server or another
	// etcd, whose resourceVersions the save's mean nothing to, or one served without metadata-only
	// lists.
	exactRefused    bool
	metadataRefused bool
}

// progressWaiter is one barrier waiting for a stream to reach mark, and to have handed the worker
// the removal of every object in removals.
type progressWaiter struct {
	mark uint64
	// at is the list's resourceVersion: a removal is handed on once the stream no longer holds the
	// object as it took it no later than the list.
	at       uint64
	removals []k8stypes.UID
	deliver  func()
}

// advance records that the stream handled rv, and answers every barrier it has now reached. A
// resourceVersion that is not a number advances nothing.
func (p *streamProgress) advance(rv string) {
	n, err := strconv.ParseUint(rv, 10, 64)
	if err != nil {
		return
	}
	p.update(func() { p.seen = max(p.seen, n) })
}

// took records that the worker took a live event for uid at rv: its removal, or its object. An
// object a snapshot left out that is back is no longer leaving: the event rides the worker's queue
// behind that snapshot, so settling the snapshot must not release it.
func (p *streamProgress) took(uid k8stypes.UID, rv string, removed bool) {
	if p == nil || uid == "" {
		return
	}
	p.update(func() {
		delete(p.leaving, uid)
		if removed {
			delete(p.held, uid)
			return
		}
		if p.held == nil {
			p.held = map[k8stypes.UID]uint64{}
		}
		p.held[uid] = parseVersion(rv)
	})
}

// adopt replaces the held objects with an enqueued snapshot's, and returns what releases the objects
// the snapshot left out, once the worker has settled it. An object the snapshot leaves out was
// deleted, or left the selection, and the snapshot is its removal. A snapshot the worker discards
// or supersedes is never settled: the one that replaces it marks the object again, and its own
// settling releases it.
func (p *streamProgress) adopt(snapshot map[k8stypes.UID]uint64) func() {
	if p == nil {
		return func() {}
	}
	held := make(map[k8stypes.UID]uint64, len(snapshot))
	for uid, at := range snapshot {
		held[uid] = at
	}
	var number uint64
	p.update(func() {
		p.snapshots++
		number = p.snapshots
		p.markLeavingLocked(held, number)
	})
	return func() { p.update(func() { p.releaseLocked(number) }) }
}

// markLeavingLocked makes held, the objects of snapshot number, the stream's: every object held now
// that the snapshot leaves out stays held, marked as leaving by that snapshot, and an earlier
// snapshot's mark gives way to it.
func (p *streamProgress) markLeavingLocked(held map[k8stypes.UID]uint64, number uint64) {
	leaving := map[k8stypes.UID]uint64{}
	for uid, at := range p.held {
		if _, kept := held[uid]; !kept {
			held[uid] = at
			leaving[uid] = number
		}
	}
	p.held, p.leaving = held, leaving
}

// releaseLocked lets go of the objects snapshot number left out, unless a later snapshot marked them.
func (p *streamProgress) releaseLocked(number uint64) {
	for uid, by := range p.leaving {
		if by == number {
			delete(p.leaving, uid)
			delete(p.held, uid)
		}
	}
}

// update applies change under the lock, then answers every barrier it let through.
func (p *streamProgress) update(change func()) {
	p.mu.Lock()
	change()
	var due []func()
	kept := p.waiting[:0]
	for _, waiter := range p.waiting {
		if p.reachedLocked(waiter) {
			due = append(due, waiter.deliver)
		} else {
			kept = append(kept, waiter)
		}
	}
	p.waiting = kept
	p.mu.Unlock()
	for _, deliver := range due {
		deliver()
	}
}

// reachedLocked reports whether the stream has handled waiter's mark and every removal it waits for.
func (p *streamProgress) reachedLocked(waiter progressWaiter) bool {
	if waiter.mark > p.seen {
		return false
	}
	for _, uid := range waiter.removals {
		if at, held := p.held[uid]; held && at <= waiter.at {
			return false
		}
	}
	return true
}

// await answers deliver once the stream has handled view's mark and handed the worker every removal
// the view shows: at once when it already has. A removal is an object the stream holds, taken no
// later than the list, that the list does not show. It was deleted, or left the collection's
// selection, before the list, and the stream has not handed that on yet. An object taken after the
// list is no removal: the list could not have shown it. Nor is one taken again after the list, while
// the snapshot that left it out settles: its event rides the worker's queue behind that snapshot.
func (p *streamProgress) await(view collectionView, deliver func()) {
	p.mu.Lock()
	waiter := progressWaiter{mark: view.mark, at: view.at, deliver: deliver}
	if view.uids != nil {
		for uid, at := range p.held {
			if _, listed := view.uids[uid]; !listed && at <= view.at {
				waiter.removals = append(waiter.removals, uid)
			}
		}
	}
	if p.reachedLocked(waiter) {
		p.mu.Unlock()
		deliver()
		return
	}
	p.waiting = append(p.waiting, waiter)
	p.mu.Unlock()
}

// answerPast answers deliver at once when the stream has handled a version at or past ceiling, and
// no snapshot's removals are still unsettled: a watch hands on one collection in order, so every write
// and removal up to ceiling is on the worker's queue already, and a list would show nothing more.
func (p *streamProgress) answerPast(ceiling uint64, deliver func()) bool {
	p.mu.Lock()
	past := p.seen >= ceiling && len(p.leaving) == 0
	p.mu.Unlock()
	if past {
		deliver()
	}
	return past
}

// parseVersion is rv as a number, or zero when it is not one.
func parseVersion(rv string) uint64 {
	n, err := strconv.ParseUint(rv, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// trackStreamProgress registers a running stream's progress, replacing a previous stream's for the
// same collection.
func (m *Manager) trackStreamProgress(gitDest types.ResourceReference, key targetWatchKey) *streamProgress {
	progress := &streamProgress{key: key}
	m.streamProgressMu.Lock()
	defer m.streamProgressMu.Unlock()
	if m.streamProgress == nil {
		m.streamProgress = map[string]map[types.CollectionKey]*streamProgress{}
	}
	streams := m.streamProgress[gitDest.Key()]
	if streams == nil {
		streams = map[types.CollectionKey]*streamProgress{}
		m.streamProgress[gitDest.Key()] = streams
	}
	streams[key.Collection()] = progress
	return progress
}

// untrackStreamProgress removes a stopped stream's progress, unless a newer stream replaced it. Its
// waiting barriers are never answered; their windows close at their limit.
func (m *Manager) untrackStreamProgress(gitDest types.ResourceReference, key targetWatchKey, progress *streamProgress) {
	m.streamProgressMu.Lock()
	defer m.streamProgressMu.Unlock()
	streams := m.streamProgress[gitDest.Key()]
	if streams[key.Collection()] != progress {
		return
	}
	delete(streams, key.Collection())
	if len(streams) == 0 {
		delete(m.streamProgress, gitDest.Key())
	}
}

// advanceStreamProgress records that the stream of gitDest's collection handled rv.
func (m *Manager) advanceStreamProgress(gitDest types.ResourceReference, key targetWatchKey, rv string) {
	if rv == "" {
		return
	}
	m.streamProgressMu.Lock()
	progress := m.streamProgress[gitDest.Key()][key.Collection()]
	m.streamProgressMu.Unlock()
	if progress != nil {
		progress.advance(rv)
	}
}

// ApplyBarrier is the watch side of an apply window's barrier (git.ApplyBarrierFunc): it marks every
// running stream of gitDest at the newest write its collection holds now, has each call deliver once
// it has handled that write, and returns how many streams will. It lists the source cluster, so it
// runs off the branch worker's loop.
func (m *Manager) ApplyBarrier(ctx context.Context, gitDest types.ResourceReference, deliver func()) (int, error) {
	streams := m.runningStreams(gitDest)
	clusterID := m.clusterIDForGitTarget(gitDest)
	for _, progress := range streams {
		view, err := m.listCollection(ctx, clusterID, progress, barrierApply, "", math.MaxUint64)
		if err != nil {
			return 0, fmt.Errorf("mark %s for %s: %w", progress.key.Collection().String(), gitDest.String(), err)
		}
		progress.await(view, deliver)
	}
	return len(streams), nil
}

// runningStreams is the progress of every running stream of gitDest.
func (m *Manager) runningStreams(gitDest types.ResourceReference) []*streamProgress {
	m.streamProgressMu.Lock()
	defer m.streamProgressMu.Unlock()
	streams := make([]*streamProgress, 0, len(m.streamProgress[gitDest.Key()]))
	for _, progress := range m.streamProgress[gitDest.Key()] {
		streams = append(streams, progress)
	}
	return streams
}

// collectionView is what a barrier's list of a stream's collection shows.
type collectionView struct {
	// mark is the newest resourceVersion among the listed objects that is not past the barrier's
	// ceiling: the position of the latest write to any of them. An empty collection is zero.
	mark uint64
	// at is the list's own resourceVersion, the position uids is true at.
	at uint64
	// uids is every listed object's UID; nil when the list's resourceVersion is not a number, and
	// then the barrier waits for no removal.
	uids map[k8stypes.UID]struct{}
}

// listWay is one way a barrier lists a stream's collection: at a resourceVersion, exactly, or as
// it is now when at is empty; and metadata only, or in full.
type listWay struct {
	at       string
	metadata bool
}

// barrierLists is every list a barrier at at tries, in order, leaving out what this collection
// refused before: exactly at at and metadata only first, and last as it is now and in full, the list
// any collection serves. The metadata-only list made now comes second, so a failure of the first
// says which of the two the collection refuses: when that one fails too, it is metadata-only lists,
// and the full list is still asked for at at, which keeps the save's order.
func (p *streamProgress) barrierLists(at string) []listWay {
	p.mu.Lock()
	exact := at != "" && !p.exactRefused
	metadata := !p.metadataRefused
	p.mu.Unlock()
	var lists []listWay
	if exact && metadata {
		lists = append(lists, listWay{at: at, metadata: true})
	}
	if metadata {
		lists = append(lists, listWay{metadata: true})
	}
	if exact {
		lists = append(lists, listWay{at: at})
	}
	return append(lists, listWay{})
}

// failedList is a barrier list that failed, and its error.
type failedList struct {
	list listWay
	err  error
	// timedOut is a list at a resourceVersion that ran past exactListTimeout while the barrier had
	// time left: the collection's storage did not reach the resourceVersion.
	timedOut bool
}

// listRefusals is which barrier lists a collection refuses.
type listRefusals struct {
	exact    bool
	metadata bool
}

// learn remembers what the collection refused, from the lists that failed before served did, and
// returns what it learned now.
func (p *streamProgress) learn(served listWay, failed []failedList) listRefusals {
	refused := refusals(served, failed)
	p.mu.Lock()
	defer p.mu.Unlock()
	learned := listRefusals{
		exact:    refused.exact && !p.exactRefused,
		metadata: refused.metadata && !p.metadataRefused,
	}
	p.exactRefused = p.exactRefused || refused.exact
	p.metadataRefused = p.metadataRefused || refused.metadata
	return learned
}

// refusals is what the lists that failed before served did say the collection refuses. A list at a
// resourceVersion is refused when the same kind of list, made now, then served, and it either ran
// past exactListTimeout or failed with the API server's answer about the collection. A metadata-only
// list is refused when the full one then served, and the metadata-only list made now failed with such
// an answer, or for want of a metadata client.
func refusals(served listWay, failed []failedList) listRefusals {
	var refused listRefusals
	for _, f := range failed {
		refusedExact := f.timedOut || refusedByServer(f.err)
		if f.list.at != "" && served.at == "" && f.list.metadata == served.metadata && refusedExact {
			refused.exact = true
		}
		metadataRefused := refusedByServer(f.err) || errors.Is(f.err, errNoMetadataClient)
		if f.list.metadata && !served.metadata && f.list.at == "" && metadataRefused {
			refused.metadata = true
		}
	}
	return refused
}

// refusedByServer reports whether err is the API server's answer about the collection, not about the
// moment. Any status answers, but these, which a later list may not meet: an expired
// resourceVersion, too many requests, an unavailable server, a timeout that is not the storage's
// "Too large resource version", and an Internal Error that is not etcd's future revision. A dropped
// connection is no answer at all.
func refusedByServer(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	switch {
	case apierrors.IsResourceExpired(err), apierrors.IsGone(err),
		apierrors.IsTooManyRequests(err), apierrors.IsServiceUnavailable(err), apierrors.IsServerTimeout(err):
		return false
	case apierrors.IsTimeout(err):
		return apierrors.HasStatusCause(err, metav1.CauseTypeResourceVersionTooLarge)
	case apierrors.IsInternalError(err):
		return isFutureRevision(status)
	}
	return true
}

// etcdFutureRevision is etcd's ErrFutureRev, which an API server passes on as an Internal Error.
const etcdFutureRevision = "required revision is a future revision"

// isFutureRevision reports whether status is etcd refusing a read at a revision it has not reached.
// An aggregated API server on its own etcd, such as wardle's, answers a list at the save's
// resourceVersion with it, every time: that is the collection's answer. Any other Internal Error is
// the moment's, such as a backend that recovers.
func isFutureRevision(status apierrors.APIStatus) bool {
	return strings.Contains(status.Status().Message, etcdFutureRevision)
}

// listCollection lists a stream's collection for a barrier whose writes are those not past ceiling:
// as it stood at at, or as it is now when at is empty. A list the collection does not serve falls
// back to the next of barrierLists, the last of which is the plain one.
func (m *Manager) listCollection(
	ctx context.Context, clusterID string, progress *streamProgress, barrier, at string, ceiling uint64,
) (collectionView, error) {
	started := time.Now()
	var failed []failedList
	for _, list := range progress.barrierLists(at) {
		view, timedOut, err := m.listCollectionWithin(ctx, clusterID, progress.key, list, ceiling)
		if err == nil {
			recordBarrierList(ctx, barrier, list, time.Since(started))
			learned := progress.learn(list, failed)
			switch {
			case learned.exact || learned.metadata:
				m.Log.Info("a barrier's list of this collection falls back for the stream's life",
					"collection", progress.key.Collection().String(), "barrier", barrier,
					"exactRefused", learned.exact, "metadataRefused", learned.metadata,
					"reason", failed[0].err.Error())
			case len(failed) > 0:
				m.Log.Info("a barrier's list of this collection fell back for this barrier only; "+
					"the next barrier tries the first list again",
					"collection", progress.key.Collection().String(), "barrier", barrier,
					"failed", listNames(failed), "served", list.String(),
					"reason", failed[0].err.Error())
			}
			return view, nil
		}
		if ctx.Err() != nil {
			return collectionView{}, err
		}
		failed = append(failed, failedList{list: list, err: err, timedOut: timedOut})
	}
	return collectionView{}, failed[len(failed)-1].err
}

// The barrier label of barrier_list_duration_seconds: which barrier listed.
const (
	barrierSave  = "save"
	barrierApply = "apply"
)

// String names a list as at=<save|now>,objects=<metadata|full>, as its metric labels do.
func (l listWay) String() string {
	at, objects := l.labels()
	return "at=" + at + ",objects=" + objects
}

// listNames names the lists that failed, in the order they were tried.
func listNames(failed []failedList) []string {
	names := make([]string, 0, len(failed))
	for _, f := range failed {
		names = append(names, f.list.String())
	}
	return names
}

// labels are how barrier_list_duration_seconds names the way a list was served: at the save's
// resourceVersion or as the collection is now, and metadata only or full objects.
func (l listWay) labels() (string, string) {
	at, objects := "now", "full"
	if l.at != "" {
		at = "save"
	}
	if l.metadata {
		objects = "metadata"
	}
	return at, objects
}

// recordBarrierList observes one stream's list for a barrier: how long it took, by how it was served.
func recordBarrierList(ctx context.Context, barrier string, list listWay, took time.Duration) {
	if telemetry.BarrierListDurationSeconds == nil {
		return
	}
	at, objects := list.labels()
	telemetry.BarrierListDurationSeconds.Record(ctx, took.Seconds(), metric.WithAttributes(
		attribute.String("barrier", barrier), attribute.String("at", at), attribute.String("objects", objects)))
}

// listCollectionWithin lists the collection the one way list says, a list at a resourceVersion
// within exactListTimeout, and reports whether that bound, not the barrier's, ended it.
func (m *Manager) listCollectionWithin(
	ctx context.Context, clusterID string, key targetWatchKey, list listWay, ceiling uint64,
) (collectionView, bool, error) {
	if list.at == "" {
		view, err := m.listCollectionAs(ctx, clusterID, key, list, ceiling)
		return view, false, err
	}
	timeout := m.exactListTimeout
	if timeout == 0 {
		timeout = exactListTimeout
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	view, err := m.listCollectionAs(bounded, clusterID, key, list, ceiling)
	timedOut := err != nil && ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded)
	return view, timedOut, err
}

// listCollectionAs lists a stream's collection the one way list says, page by page.
func (m *Manager) listCollectionAs(
	ctx context.Context, clusterID string, key targetWatchKey, list listWay, ceiling uint64,
) (collectionView, error) {
	var view collectionView
	opts := metav1.ListOptions{Limit: barrierListPage}
	if list.at != "" {
		opts.ResourceVersion = list.at
		opts.ResourceVersionMatch = metav1.ResourceVersionMatchExact
	}
	for first := true; ; first = false {
		page, err := m.listBarrierPage(ctx, clusterID, key, opts, list.metadata)
		if err != nil {
			return collectionView{}, err
		}
		if first {
			view.start(page.resourceVersion)
		}
		if err := view.add(page.items, ceiling); err != nil {
			return collectionView{}, err
		}
		if page.next == "" {
			return view, nil
		}
		// A continued page is at its list's resourceVersion already, and the API server refuses one
		// given beside the token.
		opts.Continue = page.next
		opts.ResourceVersion = ""
		opts.ResourceVersionMatch = ""
	}
}

// barrierPage is one page of a barrier's list.
type barrierPage struct {
	resourceVersion string
	next            string
	items           []metav1.Object
}

// listBarrierPage lists one page, metadata only or in full.
func (m *Manager) listBarrierPage(
	ctx context.Context, clusterID string, key targetWatchKey, opts metav1.ListOptions, metadataOnly bool,
) (barrierPage, error) {
	if metadataOnly {
		list, err := m.openTargetMetadataList(ctx, clusterID, key, opts)
		if err != nil {
			return barrierPage{}, err
		}
		page := barrierPage{resourceVersion: list.GetResourceVersion(), next: list.GetContinue()}
		for i := range list.Items {
			page.items = append(page.items, &list.Items[i])
		}
		return page, nil
	}
	list, err := m.openTargetList(ctx, clusterID, key, opts)
	if err != nil {
		return barrierPage{}, err
	}
	page := barrierPage{resourceVersion: list.GetResourceVersion(), next: list.GetContinue()}
	for i := range list.Items {
		page.items = append(page.items, &list.Items[i])
	}
	return page, nil
}

// openTargetMetadataList lists a stream's collection as PartialObjectMetadata.
func (m *Manager) openTargetMetadataList(
	ctx context.Context, clusterID string, key targetWatchKey, opts metav1.ListOptions,
) (*metav1.PartialObjectMetadataList, error) {
	opts = key.listOptions(opts)
	if m.targetWatchMetadataList != nil {
		return m.targetWatchMetadataList(ctx, key.GVR, key.Namespace, opts)
	}
	if m.targetWatchList != nil {
		return nil, errNoMetadataClient
	}
	mc, err := m.clusterMetadataClient(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	resource := mc.Resource(key.GVR)
	if key.Namespace != "" {
		return resource.Namespace(key.Namespace).List(ctx, opts)
	}
	return resource.List(ctx, opts)
}

// start places the view at the list's resourceVersion, which every page of one list shares. One that
// is not a number keeps no UIDs.
func (v *collectionView) start(listResourceVersion string) {
	at, err := strconv.ParseUint(listResourceVersion, 10, 64)
	if err != nil {
		return
	}
	v.at = at
	v.uids = map[k8stypes.UID]struct{}{}
}

// add folds one page's objects into the view.
func (v *collectionView) add(items []metav1.Object, ceiling uint64) error {
	for _, item := range items {
		rv := item.GetResourceVersion()
		n, err := strconv.ParseUint(rv, 10, 64)
		if err != nil {
			return fmt.Errorf("resourceVersion %q of %s is not a number", rv, item.GetName())
		}
		if n <= ceiling {
			v.mark = max(v.mark, n)
		}
		if v.uids != nil {
			v.uids[item.GetUID()] = struct{}{}
		}
	}
	return nil
}
