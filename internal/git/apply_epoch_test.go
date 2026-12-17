// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// F3 (docs/design/applier-echoes.md): a resync never decides from a snapshot collected while Git was
// ahead of the cluster, or across an apply. These drive the worker's side deterministically.

// epochLoop is a loop whose applier covers alpha, with alpha's initial snapshots published, and the
// GitTargets it was asked to snapshot again.
func epochLoop(t *testing.T) (*branchWorkerEventLoop, *recordingRequester, *[]itypes.ResourceReference) {
	t.Helper()
	loop, requester := manualLoop(t, applierTestTarget("alpha", true))
	asked := &[]itypes.ResourceReference{}
	loop.w.resyncRecheck = func(target itypes.ResourceReference) { *asked = append(*asked, target) }
	loop.followRecordedOperations()
	require.True(t, loop.initialSnapshotsPublished(alphaRef))
	return loop, requester, asked
}

// alphaRef is the GitTarget alpha.
var alphaRef = itypes.NewResourceReference("alpha", "team-a")

// alphaSnapshot is a snapshot of alpha whose collection started at start.
func alphaSnapshot(start *ApplyState) *ResyncRequest {
	return &ResyncRequest{GitTargetName: "alpha", GitTargetNamespace: "team-a", CollectionStart: start,
		Result: make(chan ResyncResult, 1)}
}

func discarded(t *testing.T, req *ResyncRequest) bool {
	t.Helper()
	select {
	case res := <-req.Result:
		return errors.Is(res.Err, ErrResyncDiscarded)
	default:
		return false
	}
}

// TestApplyEpoch_ASnapshotCollectedAcrossAnApplyIsDiscarded: the collection starts while an apply is
// out, the apply completes, and the snapshot arrives with nothing pending. It holds a mix of before
// and after the apply, so it is discarded, and asked for again: by then nothing is ahead.
func TestApplyEpoch_ASnapshotCollectedAcrossAnApplyIsDiscarded(t *testing.T) {
	loop, requester, asked := epochLoop(t)
	before := loop.w.ApplyState()
	require.False(t, before.GitAhead)

	observeForeignCommit(loop.w)
	loop.serviceAppliers()
	sent := requester.taken()
	require.Len(t, sent, 1)
	loop.publishApplyState()
	during := loop.w.ApplyState()
	assert.True(t, during.GitAhead, "an attempt is out")
	assert.Greater(t, during.Epoch, before.Epoch, "the send raised the epoch")

	report(sent[0], ApplySucceeded)
	loop.serviceAppliers()
	loop.publishApplyState()
	after := loop.w.ApplyState()
	require.False(t, after.GitAhead, "nothing is pending once the apply completed")
	assert.Greater(t, after.Epoch, during.Epoch, "the completion raised it again")

	started := before
	req := alphaSnapshot(&started)
	loop.handleResyncRequest(req)
	assert.True(t, discarded(t, req), "collected across the apply")
	loop.rerequestSnapshots()
	assert.Equal(t, []itypes.ResourceReference{itypes.NewResourceReference("alpha", "team-a")}, *asked)

	whileAhead := alphaSnapshot(&during)
	loop.handleResyncRequest(whileAhead)
	assert.True(t, discarded(t, whileAhead), "collected while Git was ahead")
}

// TestApplyEpoch_ASnapshotArrivingWhileGitIsAheadWaitsForTheApply: a snapshot that arrives while a
// ForeignCommit is pending is discarded, and asked for again only once the apply answered it.
func TestApplyEpoch_ASnapshotArrivingWhileGitIsAheadWaitsForTheApply(t *testing.T) {
	loop, requester, asked := epochLoop(t)
	observeForeignCommit(loop.w)

	req := alphaSnapshot(nil)
	loop.handleResyncRequest(req)
	assert.True(t, discarded(t, req))
	loop.rerequestSnapshots()
	assert.Empty(t, *asked, "Git is still ahead")

	loop.serviceAppliers()
	sent := requester.taken()
	require.Len(t, sent, 1)
	loop.rerequestSnapshots()
	assert.Empty(t, *asked, "the apply is out")

	report(sent[0], ApplySucceeded)
	loop.serviceAppliers()
	loop.rerequestSnapshots()
	assert.Len(t, *asked, 1, "asked for again once the apply completed")
}

// TestApplyEpoch_InitialSnapshotsAreExempt: the first snapshot of a collection is its baseline, and
// is never held for an apply: S2 asks for no apply before it is in Git, so holding it would wait on
// itself. A later one of the same collection is judged by F3.
func TestApplyEpoch_InitialSnapshotsAreExempt(t *testing.T) {
	loop, _, _ := epochLoop(t)
	observeForeignCommit(loop.w)

	initial := alphaSnapshot(&ApplyState{GitAhead: true})
	initial.Initial = true
	assert.Empty(t, loop.snapshotStale(initial), "the collection's first snapshot: exempt")
	assert.Equal(t, snapshotAheadAtStart, loop.snapshotStale(alphaSnapshot(&ApplyState{GitAhead: true})),
		"a later one: F3 applies")
}

// TestApplyEpoch_ABranchWithNoTriggerNeverWaits: nothing applies its commits.
func TestApplyEpoch_ABranchWithNoClaimNeverWaits(t *testing.T) {
	loop, _ := manualLoop(t, applierTestTarget("alpha", false))
	loop.followRecordedOperations()
	observeForeignCommit(loop.w)
	assert.Empty(t, loop.snapshotStale(alphaSnapshot(&ApplyState{GitAhead: true})))
	assert.False(t, loop.w.ApplyState().GitAhead)
}

// TestApplyEpoch_SnapshotsAreHeldNoLongerThanTheLimit: an apply that keeps failing holds a
// GitTarget's snapshots for snapshotHoldLimit at most, from the first one discarded; the next is used.
func TestApplyEpoch_SnapshotsAreHeldNoLongerThanTheLimit(t *testing.T) {
	loop, _, _ := epochLoop(t)
	now := time.Now()
	loop.w.clock = func() time.Time { return now }
	observeForeignCommit(loop.w)

	loop.handleResyncRequest(alphaSnapshot(nil))
	require.Contains(t, loop.snapshotHeldSince, "team-a/alpha")
	assert.Equal(t, snapshotAheadOnArrival, loop.snapshotStale(alphaSnapshot(nil)))

	now = now.Add(snapshotHoldLimit)
	assert.Empty(t, loop.snapshotStale(alphaSnapshot(nil)), "held for the limit: used anyway")
}

// An apply that folder-apply keeps failing does not make a snapshot one that is written over Git. One is asked for at the
// limit, for what no event told of, and the next one a whole limit later.
func TestApplyEpoch_WithFolderApplyTheLimitAsksAgainAndWritesNothingOverGit(t *testing.T) {
	c := newFakeCluster(t, "limit", map[string]values{"web": {"a": "a1"}, "app": {"a": "a1", "b": "b1"}})
	now := time.Now()
	c.worker.clock = func() time.Time { return now }
	c.forbidden["app"] = true
	c.pushes(map[string]values{"app": {"a": "a9", "b": "b1"}})
	c.look()
	c.answers(c.asked())
	c.snapshot()
	c.loop.endWake(0)
	require.False(t, c.snapshotAsked, "Git is ahead")

	now = now.Add(snapshotHoldLimit)
	c.loop.rerequestSnapshots()
	require.True(t, c.snapshotAsked)
	c.edits(alice, "web", values{"a": "a2"})
	c.undelivered = nil // the snapshot is the first to tell of it
	c.snapshot()
	assert.False(t, c.snapshotAsked, "not at once again")
	assert.Equal(t, now.Add(snapshotHoldLimit), c.loop.snapshotHoldDeadline())
	c.publishAny()
	app, _ := c.inGit("app")
	assert.Equal(t, values{"a": "a9", "b": "b1"}, app, "the push stays")
	web, _ := c.inGit("web")
	assert.Equal(t, values{"a": "a2"}, web, "and the edit is mirrored although the apply keeps failing")
}

// TestApplyEpoch_InitialSnapshotsWaitForTheWorkersResyncs: settled for every collection, as the watch
// side says, is not enough; the worker must not hold a resync of the GitTarget, queued or pending.
func TestApplyEpoch_InitialSnapshotsWaitForTheWorkersResyncs(t *testing.T) {
	loop, _ := manualLoop(t, applierTestTarget("alpha", true))
	applied := false
	loop.w.initialSnapshots = func(itypes.ResourceReference) bool { return applied }
	loop.followRecordedOperations()
	assert.False(t, loop.initialSnapshotsPublished(alphaRef), "the watch side has not settled them")

	applied = true
	loop.pendingWrites = []PendingWrite{
		{Kind: PendingWriteResync, GitTargetName: "alpha", GitTargetNamespace: "team-a"},
	}
	assert.False(t, loop.initialSnapshotsPublished(alphaRef), "a resync of it is not published yet")

	loop.pendingWrites = nil
	assert.True(t, loop.initialSnapshotsPublished(alphaRef))
}

// TestApplyEpoch_AHeldGitTargetIsAskedAgainAtTheLimit: while an apply keeps failing, a discarded
// snapshot is not asked for again until the hold reaches snapshotHoldLimit; the applier timer is set
// for that moment, and then the fresh snapshot is asked for although Git is still ahead.
func TestApplyEpoch_AHeldGitTargetIsAskedAgainAtTheLimit(t *testing.T) {
	loop, _, asked := epochLoop(t)
	now := time.Now()
	loop.w.clock = func() time.Time { return now }
	observeForeignCommit(loop.w)

	loop.handleResyncRequest(alphaSnapshot(nil))
	assert.Equal(t, now.Add(snapshotHoldLimit), loop.snapshotHoldDeadline())
	loop.rerequestSnapshots()
	assert.Empty(t, *asked, "Git is ahead, and the limit is not reached")

	now = now.Add(snapshotHoldLimit)
	assert.True(t, loop.heldForTheLimit("team-a/alpha"))
	loop.rerequestSnapshots()
	assert.Equal(t, []itypes.ResourceReference{itypes.NewResourceReference("alpha", "team-a")}, *asked)
	assert.True(t, loop.snapshotHoldDeadline().IsZero(), "nothing is waiting any more")
}

// TestApplyEpoch_AnEditLeftOutIsRecoveredAtTheLimit: an edit of a namespace the GitTarget no longer
// watches is left out of its write, and the fresh snapshot that stands in for it waits for an apply that
// keeps failing no longer than a discarded one does. A second edit left out does not extend the wait.
func TestApplyEpoch_AnEditLeftOutIsRecoveredAtTheLimit(t *testing.T) {
	loop, _, asked := epochLoop(t)
	now := time.Now()
	loop.w.clock = func() time.Time { return now }
	observeForeignCommit(loop.w)
	leaveOut := func() {
		edit := echoEvent("x", "x2")
		edit.GitTargetName, edit.GitTargetNamespace = "alpha", "team-a"
		write := PendingWrite{
			Events: []Event{edit},
			Targets: map[pendingTargetKey]ResolvedTargetMetadata{
				{Name: "alpha", Namespace: "team-a"}: {
					Name: "alpha", Namespace: "team-a", Namespaces: serializeNamespacePolicy(false, "billing"),
				},
			},
		}
		require.True(t, loop.leaveOutUnwatchedNamespaces(&write))
		require.Empty(t, write.Events)
	}

	leaveOut()
	limit := now.Add(snapshotHoldLimit)
	assert.Equal(t, limit, loop.snapshotHoldDeadline())
	now = now.Add(snapshotHoldLimit / 2)
	leaveOut()
	assert.Equal(t, limit, loop.snapshotHoldDeadline(), "the first edit started the wait")
	loop.rerequestSnapshots()
	assert.Empty(t, *asked, "Git is ahead, and the limit is not reached")

	now = limit
	loop.rerequestSnapshots()
	assert.Equal(t, []itypes.ResourceReference{alphaRef}, *asked)
}
