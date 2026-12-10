// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// queuedSaveFixture has alice and bob each with an open window, and bob's save on the queue, behind his
// write, where the loop has not handled it yet.
func queuedSaveFixture(t *testing.T, slug string) (*echoFixture, *recordingRequester, *recordingRecorder) {
	t.Helper()
	f := newAdmissionFixture(t, slug, map[string]string{"x": "x1", "y": "y1"})
	requester := f.withClaim()
	recorder := &recordingRecorder{}
	f.worker.windowRecorder = recorder
	f.writeKeyed("alice", "ka", "x", "x2")
	f.writeKeyed("bob", "kb", "y", "y2")
	require.Len(t, f.loop.windows.all(), 2)
	bob := keyedReq("bob", "bob", "kb")
	bob.GitTargetName, bob.MaxDuration = echoTarget, 0
	f.worker.EnqueueAttach(bob)
	return f, requester, recorder
}

// handleQueued handles every item on the queue, each in a wake of its own.
func (f *echoFixture) handleQueued() {
	f.t.Helper()
	for len(f.worker.eventQueue) > 0 {
		f.loop.handleQueueItem(<-f.worker.eventQueue)
		f.worker.releaseInflightItem()
		f.loop.endWake(0)
	}
}

// An apply that comes due while a save is on the queue, behind its writes, leaves the save's window
// open: the save gets its commit, under its message, and the apply is sent after it.
func TestQueuedSave_AnApplyThatComesDueWaitsForIt(t *testing.T) {
	f, requester, recorder := queuedSaveFixture(t, "queued-save-apply")
	f.echoApplier().foreign = true
	f.loop.endWake(0)

	assert.Equal(t, []string{"alice/ka", "bob/kb"}, keysOf(f.loop.windows.all()), "no window is closed")
	assert.Empty(t, requester.taken())

	f.handleQueued()
	assert.Equal(t, FinalizeCommitted, keyedOutcome(t, f.worker, "bob").Outcome)
	assert.Contains(t, gitIn(t, f.repoDir, "log", "--format=%s", "main"), "save bob")
	f.loop.endWake(0)
	assert.Len(t, requester.taken(), 1, "the apply follows the save")
	assert.Equal(t, []configv1alpha3.CommitWindowCloseReason{
		configv1alpha3.CommitWindowCloseMaxDuration, configv1alpha3.CommitWindowCloseApplyDue,
	}, closeReasonsOf(recorder), "bob's window closed for his save, and alice's, which has none, for the apply")
}

// A push a Git host reports while a save is on the queue keeps until the save has reached its window,
// which is then the save's to close.
func TestQueuedSave_APushHintIsKeptForIt(t *testing.T) {
	f, _, _ := queuedSaveFixture(t, "queued-save-hint")
	f.loop.pushHinted, f.loop.hintFailed = true, "not inspected"
	f.loop.closeWindowForPushHint()

	assert.Len(t, f.loop.windows.all(), 2)
	assert.True(t, f.loop.pushHinted, "kept for the wake that handles the save")

	f.handleQueued()
	assert.False(t, f.loop.pushHinted)
	assert.Equal(t, FinalizeCommitted, keyedOutcome(t, f.worker, "bob").Outcome)
}
