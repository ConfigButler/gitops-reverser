// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// currentTargetChange is the TargetChange the reconcile would send for the fixture's GitTarget name now.
func currentTargetChange(f *echoFixture, name string) *TargetChange {
	f.t.Helper()
	var target configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, keyOf(name), &target))
	return targetChangeOf(&target)
}

// A spec change closes a window alone as surely as one beside others: before it was an event, it was
// checked only when a write was admitted beside another window, so a lone window kept collecting
// across the change and its save was never told. The spec the window opened under closes nothing, a
// window opened under the new spec stays open, and a GitTarget created again under its old name is
// another spec.
func TestTargetChange_ClosesTheWindowsOpenedUnderAnotherSpec(t *testing.T) {
	f := newAdmissionFixture(t, "target-change-alone", nil)
	reader := captureInfo(f.worker)
	f.writeBy("alice", "x", "x2")
	require.Equal(t, []string{"alice"}, authorsOf(f.loop.windows.all()))

	same := currentTargetChange(f, echoTarget)
	f.loop.handleQueueItem(WorkItem{TargetChange: same})
	assert.Equal(t, []string{"alice"}, authorsOf(f.loop.windows.all()), "the spec it opened under closes nothing")

	bumpGitTarget(f, echoTarget, func(*configv1alpha3.GitTarget) {})
	assert.Empty(t, f.loop.windows.all(), "alice's window closes, though no other window is open")
	assert.Len(t, reader.matching(`"windowAuthor"="alice"`+
		` "gitTarget"="default/`+echoTarget+`" "windowGeneration"=`), 1)
	assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="target-changed" `+
		`"windowAuthor"="alice"`), 1)

	f.writeBy("bob", "z", "z2")
	current := currentTargetChange(f, echoTarget)
	f.loop.handleQueueItem(WorkItem{TargetChange: current})
	assert.Equal(t, []string{"bob"}, authorsOf(f.loop.windows.all()), "bob's window opened under the new spec")

	recreated := *current
	recreated.Target.UID = "another-uid"
	f.loop.handleQueueItem(WorkItem{TargetChange: &recreated})
	assert.Empty(t, f.loop.windows.all(), "a GitTarget created again is another spec")
}

// A spec change closes only its own GitTarget's windows.
func TestTargetChange_LeavesOtherGitTargetsWindowsOpen(t *testing.T) {
	f := newAdmissionFixture(t, "target-change-others", nil)
	bootstrapTeamB(f)
	f.writeBy("alice", "x", "x2")
	f.writeWindow(teamBEvent("bob", "b2"))
	require.Equal(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()))

	bumpGitTarget(f, "team-b", func(target *configv1alpha3.GitTarget) { target.Spec.Path = "team-b-moved" })
	assert.Equal(t, []string{"alice"}, authorsOf(f.loop.windows.all()))
}

// The reconcile sends its GitTarget's spec on every pass; the worker queues each spec once, and one the
// queue dropped is queued by the next pass.
func TestNoteGitTargetSpec_QueuesEachSpecOnce(t *testing.T) {
	w := newMetricsTestWorker()
	ref := itypes.NewResourceReference("app", "team")
	ref.UID = "uid-1"
	queued := func() []*TargetChange {
		var out []*TargetChange
		for len(w.eventQueue) > 0 {
			out = append(out, (<-w.eventQueue).TargetChange)
			w.releaseInflightItem()
		}
		return out
	}

	assert.True(t, w.NoteGitTargetSpec(ref, 1), "the first spec is queued")
	assert.False(t, w.NoteGitTargetSpec(ref, 1), "the same spec is not queued again")
	assert.Equal(t, []*TargetChange{{Target: ref, Generation: 1}}, queued())

	full := w.eventQueue
	w.eventQueue = make(chan WorkItem)
	assert.False(t, w.NoteGitTargetSpec(ref, 2), "a full queue drops the change")
	w.eventQueue = full
	assert.True(t, w.NoteGitTargetSpec(ref, 2), "and the next pass queues it")

	recreated := ref
	recreated.UID = "uid-2"
	assert.True(t, w.NoteGitTargetSpec(recreated, 1), "a GitTarget created again is another spec")
	assert.Equal(t, []*TargetChange{{Target: ref, Generation: 2}, {Target: recreated, Generation: 1}}, queued())
	assert.Equal(t, int64(0), w.inflightItems.Load())
}
