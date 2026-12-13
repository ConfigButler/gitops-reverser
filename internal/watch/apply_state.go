// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"maps"

	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// The watch side's half of docs/design/applier-echoes.md: the branch worker judges a snapshot by
// what its appliers were doing when the snapshot's collection started (F3), and asks no applier for
// anything before a GitTarget's initial snapshots are in Git (S2). Both need what only the streams
// know.

// applyStateAtCollectionStart reads the ApplyState of the GitTarget's branch worker, for a snapshot
// whose collection is about to start. Nil without a router, or when the worker cannot be resolved:
// the worker then judges the snapshot only by its state on arrival.
func (m *Manager) applyStateAtCollectionStart(ctx context.Context, gitDest types.ResourceReference) *git.ApplyState {
	if m.EventRouter == nil {
		return nil
	}
	return m.EventRouter.applyState(ctx, gitDest)
}

// InitialSnapshotsSettled reports whether every collection the GitTarget's current plan watches has
// a settled snapshot: the branch worker applied, refused or failed one of it (markSnapshotSettled).
// The worker adds that it holds no resync of the GitTarget still to publish.
//
// A GitTarget with no planned collection has not settled them: its WatchRule may not be resolved
// yet (a CRD not discovered, a rule not reconciled), and its folder holds nothing of the cluster. It
// holds its applier back as a Blocked watch does, rather than let it apply a folder nothing has
// mirrored into.
//
// It is tracked per collection, not read from the stream's state: a stream streams once the worker
// took its snapshot, which may still be discarded.
func (m *Manager) InitialSnapshotsSettled(gitDest types.ResourceReference) bool {
	table, ok := m.watchedTypeTableForGitDest(gitDest)
	if !ok {
		return false
	}
	collections := collectionsForWatchKeys(targetWatchKeys(table))
	return len(collections) > 0 && m.snapshotsSettled(gitDest, collections)
}

// UnsettledSnapshots is the collections the GitTarget's current plan watches that have no settled
// snapshot yet, in a stable order: their first snapshot since the stream started, or since the branch
// worker was replaced (RestartInitialSnapshots), has not been applied, refused or failed. The GitTarget
// is not Ready while any is, since what it mirrors is not in Git yet. A GitTarget with no plan, or a
// plan of no collections, has none.
func (m *Manager) UnsettledSnapshots(gitDest types.ResourceReference) []types.CollectionKey {
	table, ok := m.watchedTypeTableForGitDest(gitDest)
	if !ok {
		return nil
	}
	collections := collectionsForWatchKeys(targetWatchKeys(table))
	m.snapshotsMu.Lock()
	defer m.snapshotsMu.Unlock()
	var settled map[types.CollectionKey]bool
	if record := m.settledSnapshots[gitDest.Key()]; record != nil {
		settled = record.settled
	}
	var unsettled []types.CollectionKey
	for _, collection := range collections {
		if !settled[collection] {
			unsettled = append(unsettled, collection)
		}
	}
	sortCollections(unsettled)
	return unsettled
}

// snapshotRecord is one GitTarget's settled snapshots, under the generation they were settled for.
type snapshotRecord struct {
	generation uint64
	// revisions is the stream revision the plan runs for each planned collection
	// (targetWatchStream.revision), installed by the pass that issues it (retainSettledSnapshots). Only
	// that stream's snapshot settles the collection: a retired stream's answer can still be in flight
	// under the same generation. It is a copy of targetWatchSet.revisions, which only the owner loop may
	// read, because settles arrive on drain goroutines.
	revisions map[types.CollectionKey]uint64
	settled   map[types.CollectionKey]bool
}

// snapshotGeneration is the generation a snapshot of the GitTarget enqueued now settles under
// (markSnapshotSettled). A record is started for a GitTarget that has none.
func (m *Manager) snapshotGeneration(gitDest types.ResourceReference) uint64 {
	m.snapshotsMu.Lock()
	defer m.snapshotsMu.Unlock()
	return m.snapshotRecordLocked(gitDest).generation
}

// snapshotRecordLocked is the GitTarget's record, started under a fresh generation when it has none.
// Called with snapshotsMu held.
func (m *Manager) snapshotRecordLocked(gitDest types.ResourceReference) *snapshotRecord {
	if m.settledSnapshots == nil {
		m.settledSnapshots = map[string]*snapshotRecord{}
	}
	record := m.settledSnapshots[gitDest.Key()]
	if record == nil {
		m.snapshotGenerations++
		record = &snapshotRecord{generation: m.snapshotGenerations, settled: map[types.CollectionKey]bool{}}
		m.settledSnapshots[gitDest.Key()] = record
	}
	return record
}

// markSnapshotSettled records that a snapshot of the collection settled: a later one of it is no
// longer initial (git.ResyncRequest.Initial). Only a snapshot of the stream the plan runs for the
// collection settles it, under the generation it was enqueued for:
//
//   - one from a stream of another revision settles nothing: the stream was retired (the collection
//     left the plan, or was restarted), and its answer was still in flight. Settled by it, a collection
//     that comes back, or a restart that has not snapshotted yet, would read as settled before the new
//     stream's snapshot is in Git.
//   - one enqueued under another generation settles nothing: it was taken for a record that was
//     restarted (RestartInitialSnapshots) or forgotten since, and answered by a worker that may be gone.
//
// The first settle of a collection asks for a reconcile of the GitTarget, whose Ready waits for it
// (UnsettledSnapshots).
func (m *Manager) markSnapshotSettled(
	gitDest types.ResourceReference, collection types.CollectionKey, revision, generation uint64,
) {
	if m.settleSnapshot(gitDest, collection, revision, generation) {
		m.enqueueGitTargetReconcile(gitDest)
	}
}

// settleSnapshot records the settle, and reports whether it is the collection's first under the
// generation from the stream the plan runs for it.
func (m *Manager) settleSnapshot(
	gitDest types.ResourceReference, collection types.CollectionKey, revision, generation uint64,
) bool {
	m.snapshotsMu.Lock()
	defer m.snapshotsMu.Unlock()
	record := m.settledSnapshots[gitDest.Key()]
	if record == nil || record.generation != generation || record.settled[collection] {
		return false
	}
	if current, planned := record.revisions[collection]; !planned || current != revision {
		return false
	}
	record.settled[collection] = true
	return true
}

// snapshotsSettled reports whether a snapshot of every one of the collections settled.
func (m *Manager) snapshotsSettled(gitDest types.ResourceReference, collections []types.CollectionKey) bool {
	m.snapshotsMu.Lock()
	defer m.snapshotsMu.Unlock()
	var settled map[types.CollectionKey]bool
	if record := m.settledSnapshots[gitDest.Key()]; record != nil {
		settled = record.settled
	}
	for _, collection := range collections {
		if !settled[collection] {
			return false
		}
	}
	return true
}

// retainSettledSnapshots installs the revision of each planned collection's stream, the only one whose
// snapshot settles it from now on (markSnapshotSettled), drops the settles of collections that left the
// GitTarget's plan, so one that comes back waits for its first snapshot again, and reports whether any
// started collection has no settled snapshot. A restarted collection keeps its settle: a refused
// GitTarget forces a restart of every stream on each reconcile, and the snapshot that follows is not
// a first one. Owner-loop only, once the pass issued its revisions and before it stops or starts a
// stream, so neither a stream it retires nor one it starts can report against the previous ones.
func (m *Manager) retainSettledSnapshots(
	gitDest types.ResourceReference, revisions map[types.CollectionKey]uint64, started []types.CollectionKey,
) bool {
	m.snapshotsMu.Lock()
	defer m.snapshotsMu.Unlock()
	record := m.snapshotRecordLocked(gitDest)
	record.revisions = maps.Clone(revisions)
	for collection := range record.settled {
		if _, planned := revisions[collection]; !planned {
			delete(record.settled, collection)
		}
	}
	for _, collection := range started {
		if !record.settled[collection] {
			return true
		}
	}
	return false
}

// forgetSettledSnapshots drops a torn-down GitTarget's record, so a same-name recreation starts with
// initial snapshots again.
func (m *Manager) forgetSettledSnapshots(gitDest types.ResourceReference) {
	m.snapshotsMu.Lock()
	defer m.snapshotsMu.Unlock()
	delete(m.settledSnapshots, gitDest.Key())
}

// RestartInitialSnapshots starts the GitTarget's record over, under a fresh generation: every
// collection's next snapshot is initial again, and no applier on its claim is asked for anything
// until each one settled. It is for a branch worker's replacement: what settled was published by the
// old worker, into the repository it wrote, and the new worker holds none of it. A snapshot the old
// worker answers after this settles nothing.
//
// The new record keeps the planned revisions. The forced pass that follows
// (RequestRecheckForGitTarget) restarts every planned collection under a fresh revision, and each new
// stream's snapshot settles it. But that pass can be held back for a while (the source cluster's API
// surface not observed yet, a type within its removal grace), and the force stays pending until one
// runs. Until then the running streams are the plan's, and one whose snapshot is enqueued from now on
// reads the new generation and reaches the new worker: its answer settles the collection. Without the
// revisions it would settle nothing, and that stream, which resumes from its cursor rather than
// replay, would not snapshot again before the pass. A snapshot answered by the old worker is still
// refused, by its generation.
func (m *Manager) RestartInitialSnapshots(gitDest types.ResourceReference) {
	m.snapshotsMu.Lock()
	defer m.snapshotsMu.Unlock()
	var revisions map[types.CollectionKey]uint64
	if previous := m.settledSnapshots[gitDest.Key()]; previous != nil {
		revisions = previous.revisions
	}
	delete(m.settledSnapshots, gitDest.Key())
	m.snapshotRecordLocked(gitDest).revisions = revisions
}
