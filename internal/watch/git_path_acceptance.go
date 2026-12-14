// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"fmt"
	"maps"
	"strings"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// gitPathRefusal is one producer's standing verdict on a GitTarget's folder. The zero value is
// "nothing refused", which is what a target with no record and a producer that has found nothing
// both mean.
type gitPathRefusal struct {
	Refused bool
	Reason  string
	Message string
	At      metav1.Time
}

// same compares two verdicts by what they say. The timestamp is out, as in sameAs.
func (r gitPathRefusal) same(o gitPathRefusal) bool {
	return r.Refused == o.Refused && r.Reason == o.Reason && r.Message == o.Message
}

// gitPathAcceptance holds the verdicts about one folder SEPARATELY, and that separation is the
// design rather than an implementation detail.
//
// Two producers answer the same question and they are not interchangeable. A WRITE refusal is
// evidence that something with work in hand could not proceed; it names a collection, and only a resync
// that wrote that collection proves it gone. A SCAN refusal is evidence that a read of the folder found
// structure nobody can write; it has no collection, and the read that raised it is what clears it.
//
// They shared one slot in the first cut, and every one of the three defects a review found came
// from that: each producer overwrote the other's verdict, so a scan could erase an unresolved
// write refusal and then clear itself; a scan refusal that looked identical to a standing write
// refusal was discarded as "no change", leaving a record no scan could ever clear; and the two
// producers flipped the record back and forth on their own cadences, each flip counting as news
// and enqueueing another reconcile, which drove the next scan and resync.
//
// Write refusals are kept per collection for the same reason. In one slot, a refusal of secrets
// replaced a standing refusal of configmaps, and a clean snapshot of secrets then published the
// target as accepted while configmaps still could not be written; two collections refused in turn
// also moved the published view on every report, each move enqueueing a reconcile that restarts
// every stream.
type gitPathAcceptance struct {
	// writes is every standing write refusal, by the collection it was found for. The zero
	// CollectionKey holds the one refusal that names no collection: only a resync that names none
	// clears it.
	writes map[types.CollectionKey]gitPathRefusal
	scan   gitPathRefusal
}

// published is what an operator reads: a write verdict when one stands, otherwise the scan's.
//
// The precedence is fixed rather than most-recent on purpose. Recency would let two producers
// running at their own cadences move the published view back and forth, which is the feedback
// loop this structure exists to remove. A write refusal wins because it is the more actionable of
// the two: it names the collection whose successful resync is the way out. Among write refusals
// the first collection in a stable order is published, and the message counts the others, so the
// view moves only when a refusal starts or ends.
func (a gitPathAcceptance) published() GitPathAcceptanceStatus {
	if len(a.writes) > 0 {
		collections := make([]types.CollectionKey, 0, len(a.writes))
		for collection := range a.writes {
			collections = append(collections, collection)
		}
		sortCollections(collections)
		first := collections[0]
		refusal := a.writes[first]
		message := refusal.Message
		if others := len(collections) - 1; others > 0 {
			message = fmt.Sprintf("%s (and %d other collection(s) refused: %s)",
				message, others, collectionNames(collections[1:]))
		}
		return GitPathAcceptanceStatus{
			Accepted:             false,
			Reason:               refusal.Reason,
			Message:              message,
			At:                   refusal.At,
			RefusedCollection:    first,
			RefusedCollectionSet: first != (types.CollectionKey{}),
		}
	}
	if a.scan.Refused {
		return GitPathAcceptanceStatus{
			Accepted: false,
			Reason:   a.scan.Reason,
			Message:  a.scan.Message,
			At:       a.scan.At,
		}
	}
	return acceptedGitPathStatus()
}

// collectionNames lists collections for a message, in the order given.
func collectionNames(collections []types.CollectionKey) string {
	names := make([]string, 0, len(collections))
	for _, collection := range collections {
		names = append(names, collection.String())
	}
	return strings.Join(names, ", ")
}

// same reports whether two records hold the same verdicts, timestamps aside.
func (a gitPathAcceptance) same(o gitPathAcceptance) bool {
	if !a.scan.same(o.scan) || len(a.writes) != len(o.writes) {
		return false
	}
	for collection, refusal := range a.writes {
		other, ok := o.writes[collection]
		if !ok || !refusal.same(other) {
			return false
		}
	}
	return true
}

// sameAs compares two published views by what a reader would see. The timestamp is deliberately
// out: it moves on every report, and comparing it would enqueue a reconcile per report forever.
func sameAs(a, b GitPathAcceptanceStatus) bool {
	return a.Accepted == b.Accepted &&
		a.Reason == b.Reason &&
		a.Message == b.Message &&
		a.RefusedCollection == b.RefusedCollection &&
		a.RefusedCollectionSet == b.RefusedCollectionSet
}

// ReportGitPathRefusal records a write plan the branch worker refused on a live-event path,
// where no result channel carries the error back to the router. It is installed on the
// WorkerManager (git.GitPathRefusalReporter) at startup, and applies the same reason mapping
// the resync path uses, so a refusal reaches the user as GitPathAccepted=False / Stalled=True
// whether it was a live write or a background resync that hit it. A live value written over a
// rendered token is one of them (reason RenderDoesNotMatchLive).
func (m *Manager) ReportGitPathRefusal(
	gitDest types.ResourceReference,
	collection types.CollectionKey,
	refused *manifestanalyzer.AcceptanceRefusedError,
) {
	m.MarkTargetGitPathScopeRefused(gitDest, collection, gitPathRefusalReason(refused), refused.BlockMessage())
}

// ReportGitPathScan publishes what a read-only scan of the folder found: a structural refusal
// nobody tried to write, or its recovery when refused is nil.
//
// It is the refresher's channel, and it is separate from ReportGitPathRefusal because a scan has
// no collection: it reads the whole folder, so its verdict is target-wide and cannot take part in the
// scoped recovery that write refusals depend on.
func (m *Manager) ReportGitPathScan(
	gitDest types.ResourceReference,
	refused *manifestanalyzer.AcceptanceRefusedError,
) {
	if refused == nil {
		m.MarkTargetGitPathScanAccepted(gitDest)
		return
	}
	m.MarkTargetGitPathScanRefused(gitDest, gitPathRefusalReason(refused), refused.BlockMessage())
}

// MarkTargetGitPathRefused records that the GitTarget path failed the structure-only
// acceptance gate. The refusal is target-wide, not stream-specific.
//
// It is a report from a branch-worker drain goroutine. Only a real TRANSITION republishes the
// snapshot and enqueues a reconcile, so the happy-path resync stream does not enqueue one per
// event.
func (m *Manager) MarkTargetGitPathRefused(gitDest types.ResourceReference, reason, message string) {
	m.MarkTargetGitPathScopeRefused(gitDest, types.CollectionKey{}, reason, message)
}

// MarkTargetGitPathScopeRefused records that a scoped writer pass failed the structure-only
// acceptance gate. The status remains target-level, but the refusal is kept for its collection, so
// only a successful resync of that collection clears it.
func (m *Manager) MarkTargetGitPathScopeRefused(
	gitDest types.ResourceReference,
	collection types.CollectionKey,
	reason string,
	message string,
) {
	m.mutateGitPathAcceptance(gitDest, writeRefused(collection, reason, message))
}

// writeRefused is the change a write refusal of the collection makes: it stands beside the
// refusals of other collections, and replaces only one of the same collection.
func writeRefused(collection types.CollectionKey, reason, message string) func(*gitPathAcceptance) {
	return func(a *gitPathAcceptance) {
		a.writes[collection] = gitPathRefusal{Refused: true, Reason: reason, Message: message, At: metav1.Now()}
	}
}

// markSnapshotGitPath applies a resync's verdict on the Git path, accepted or refused, only when the
// snapshot it wrote is one the plan still runs: from the stream revision the plan runs for the
// collection, under the GitTarget's current snapshot generation. It is the check a settle passes
// (markSnapshotSettled), for the reason it exists there: a retired stream's answer can still be in
// flight. Applied, a late success from a stream a restart retired would clear the refusal its
// replacement reported, and a late answer from a replaced worker would describe a repository the
// GitTarget no longer writes. snapshotsMu is held across the change, so no pass can retire the
// stream between the check and the record.
func (m *Manager) markSnapshotGitPath(
	gitDest types.ResourceReference,
	collection types.CollectionKey,
	revision, generation uint64,
	apply func(*gitPathAcceptance),
) {
	m.snapshotsMu.Lock()
	moved := m.snapshotCurrentLocked(gitDest, collection, revision, generation) &&
		m.applyGitPathAcceptance(gitDest, apply)
	m.snapshotsMu.Unlock()
	if moved {
		m.enqueueGitTargetReconcile(gitDest)
	}
}

// MarkTargetGitPathScanRefused records that a READ of the folder failed the structure-only gate.
//
// It touches only the scan verdict. A write refusal standing beside it is untouched evidence: it
// was raised by something that had work in hand, and nothing a read can do proves it resolved.
func (m *Manager) MarkTargetGitPathScanRefused(gitDest types.ResourceReference, reason, message string) {
	m.mutateGitPathAcceptance(gitDest, func(a *gitPathAcceptance) {
		a.scan = gitPathRefusal{Refused: true, Reason: reason, Message: message, At: metav1.Now()}
	})
}

// MarkTargetGitPathAccepted clears any prior refusal for the GitTarget path, write and scan alike.
// Scoped resyncs should call MarkTargetGitPathScopeAccepted so they only clear the refusal they
// proved.
func (m *Manager) MarkTargetGitPathAccepted(gitDest types.ResourceReference) {
	m.mutateGitPathAcceptance(gitDest, func(a *gitPathAcceptance) {
		clear(a.writes)
		a.scan = gitPathRefusal{}
	})
}

// MarkTargetGitPathScopeAccepted clears a write refusal only when the successful resync covered
// the same collection that produced it, and leaves the refusals of other collections standing. A successful replay of secrets must not hide a still impossible
// configmaps path, because the GitTarget status is the operator's only durable clue.
//
// It clears the SCAN verdict unconditionally, and that asymmetry is deliberate: the resync ran the
// same structure-only gate the scan runs, over the same folder, and passed. That is strictly
// stronger evidence than a read, so a scan refusal left standing beside it would be stale.
func (m *Manager) MarkTargetGitPathScopeAccepted(gitDest types.ResourceReference, collection types.CollectionKey) {
	m.mutateGitPathAcceptance(gitDest, writeAccepted(collection))
}

// writeAccepted is the change a successful resync of the collection makes: it clears the scan
// verdict and the collection's own write refusal. One that names no collection clears every write
// refusal; one that names a collection leaves the refusal that names none.
func writeAccepted(collection types.CollectionKey) func(*gitPathAcceptance) {
	return func(a *gitPathAcceptance) {
		a.scan = gitPathRefusal{}
		if collection == (types.CollectionKey{}) {
			clear(a.writes)
			return
		}
		delete(a.writes, collection)
	}
}

// MarkTargetGitPathScanAccepted records that a read of the folder found nothing wrong.
//
// It clears ONLY the scan verdict. A structural read sees the files; it cannot see that a write
// may not touch one of them, or that a new document has no single root to go into, so clearing a
// write refusal here would report a target as writable that is not.
func (m *Manager) MarkTargetGitPathScanAccepted(gitDest types.ResourceReference) {
	m.mutateGitPathAcceptance(gitDest, func(a *gitPathAcceptance) {
		a.scan = gitPathRefusal{}
	})
}

// acceptedGitPathStatus is the canonical healthy GitPathAccepted condition payload.
func acceptedGitPathStatus() GitPathAcceptanceStatus {
	return GitPathAcceptanceStatus{
		Accepted: true,
		Reason:   fluxmeta.SucceededReason,
		Message:  "GitTarget path accepted",
	}
}

// mutateGitPathAcceptance applies one producer's verdict and wakes the controller only if the
// PUBLISHED view moved.
func (m *Manager) mutateGitPathAcceptance(gitDest types.ResourceReference, apply func(*gitPathAcceptance)) {
	if m.applyGitPathAcceptance(gitDest, apply) {
		m.enqueueGitTargetReconcile(gitDest)
	}
}

// applyGitPathAcceptance applies one producer's verdict, and reports whether the PUBLISHED view
// moved. It enqueues nothing.
//
// The two are separate questions, and conflating them was a defect rather than a shortcut. The
// record must always be written, because it is what a later recovery is compared against: a
// verdict dropped for looking like the one already published (a second collection's refusal behind
// the first's) leaves nothing a later report can clear or keep. The reconcile must only be enqueued
// when a reader would see something different, or two producers reporting the same standing
// problem on their own cadences drive each other round a loop that outruns the intended ten-second
// re-check. A report that changes no verdict publishes no new state at all.
func (m *Manager) applyGitPathAcceptance(gitDest types.ResourceReference, apply func(*gitPathAcceptance)) bool {
	var moved bool
	m.mutateWatchPlane(func(s *watchPlaneState) bool {
		stored := s.acceptance[gitDest.Key()]
		current := gitPathAcceptance{writes: maps.Clone(stored.writes), scan: stored.scan}
		if current.writes == nil {
			current.writes = map[types.CollectionKey]gitPathRefusal{}
		}
		apply(&current)
		if current.same(stored) {
			return false
		}
		if len(current.writes) == 0 {
			current.writes = nil
		}
		s.acceptance[gitDest.Key()] = current
		moved = !sameAs(stored.published(), current.published())
		return true
	})
	return moved
}

// GitPathAcceptanceForGitTarget returns the latest acceptance status for the GitTarget.
// Missing state means no refusal has been observed, so the path is accepted.
func (m *Manager) GitPathAcceptanceForGitTarget(gitDest types.ResourceReference) GitPathAcceptanceStatus {
	if st, ok := m.watchPlane().acceptance[gitDest.Key()]; ok {
		return st.published()
	}
	return acceptedGitPathStatus()
}
