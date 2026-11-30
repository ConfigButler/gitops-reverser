// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"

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
// resourceVersions are compared as numbers. The Kubernetes API leaves them opaque, and a source
// whose resourceVersions do not parse as one fails the barrier, so its window closes after its grace
// alone.

// barrierListPage is the page size of the list a barrier takes of a stream's collection.
const barrierListPage = 500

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
}

// progressWaiter is one barrier waiting for a stream to reach mark, and to have handed the worker
// the removal of every object in removals.
type progressWaiter struct {
	mark     uint64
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

// took records that the worker took a live event for uid at rv: its removal, or its object.
func (p *streamProgress) took(uid k8stypes.UID, rv string, removed bool) {
	if p == nil || uid == "" {
		return
	}
	p.update(func() {
		if removed {
			delete(p.held, uid)
			delete(p.leaving, uid)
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
		if _, held := p.held[uid]; held {
			return false
		}
	}
	return true
}

// await answers deliver once the stream has handled view's mark and handed the worker every removal
// the view shows: at once when it already has. A removal is an object the stream holds, taken no
// later than the list, that the list does not show. It was deleted, or left the collection's
// selection, before the list, and the stream has not handed that on yet. An object taken after the
// list is no removal: the list could not have shown it.
func (p *streamProgress) await(view collectionView, deliver func()) {
	p.mu.Lock()
	waiter := progressWaiter{mark: view.mark, deliver: deliver}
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
		view, err := m.listCollection(ctx, clusterID, progress.key, math.MaxUint64)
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

// listCollection lists a stream's collection now, for a barrier whose writes are those not past
// ceiling.
func (m *Manager) listCollection(
	ctx context.Context, clusterID string, key targetWatchKey, ceiling uint64,
) (collectionView, error) {
	var view collectionView
	opts := metav1.ListOptions{Limit: barrierListPage}
	for {
		list, err := m.openTargetList(ctx, clusterID, key, opts)
		if err != nil {
			return collectionView{}, err
		}
		if opts.Continue == "" {
			view.start(list.GetResourceVersion())
		}
		if err := view.add(list.Items, ceiling); err != nil {
			return collectionView{}, err
		}
		if list.GetContinue() == "" {
			return view, nil
		}
		opts.Continue = list.GetContinue()
	}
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
func (v *collectionView) add(items []unstructured.Unstructured, ceiling uint64) error {
	for i := range items {
		rv := items[i].GetResourceVersion()
		n, err := strconv.ParseUint(rv, 10, 64)
		if err != nil {
			return fmt.Errorf("resourceVersion %q of %s is not a number", rv, items[i].GetName())
		}
		if n <= ceiling {
			v.mark = max(v.mark, n)
		}
		if v.uids != nil {
			v.uids[items[i].GetUID()] = struct{}{}
		}
	}
	return nil
}
