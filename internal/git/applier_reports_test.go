// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// applierUser is who the FolderApplier of the tests writes as.
const applierUser = "system:serviceaccount:deploy:applier"

// withFolderApplyClaim names a FolderApplyClaim on team-a, whose FolderApplier says what it wrote, as
// withClaim names a FluxClaim.
func (f *echoFixture) withFolderApplyClaim() *recordingRequester {
	f.t.Helper()
	var target configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, keyOf(echoTarget), &target))
	target.Spec.ApplierClaimRef = &configv1alpha3.ApplierClaimReference{
		Kind: configv1alpha3.ApplierClaimKindFolderApply, Name: echoTarget,
	}
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &target))
	createTestClaim(f.t, f.worker.Client, &target)
	return f.restartLoop()
}

// reportFixture is team-a's folder holding the ConfigMaps x and y, applied by a FolderApplier its
// FolderApplyClaim names.
func reportFixture(t *testing.T, slug string) (*echoFixture, *recordingRequester) {
	t.Helper()
	f := newEchoFixture(t, slug, configv1alpha3.PruneOnEvent, map[string]string{"x": "x1", "y": "y1"})
	return f, f.withFolderApplyClaim()
}

// reported is a live update of the ConfigMap name to value, by author, at version, of the object
// with uid.
func reported(name, value, author, uid, version string) Event {
	event := writtenBy(echoEvent(name, value), author)
	event.UID, event.ResourceVersion = uid, version
	return event
}

// answered ends an apply with the answer that it wrote these versions, each as uid and version.
func answered(f *echoFixture, req ApplyRequest, outcome ApplyOutcome, written ...protocol.Write) {
	req.Report(ApplyResult{ID: req.ID, Outcome: outcome, Wrote: AppliedWrites{Written: written}})
	f.loop.endWake(0)
}

// A version the answer lists is the applier's, and is not mirrored, whether its event comes before the answer or
// after it, and whoever audit names.
func TestAppliedWrites_AListedVersionIsNotMirrored(t *testing.T) {
	for name, before := range map[string]bool{"its event comes first": true, "the answer comes first": false} {
		t.Run(name, func(t *testing.T) {
			f, requester := reportFixture(t, "applied-writes")
			req := startApply(t, f, requester)
			write := reported("x", "x2", alice, "uid-x", "11")
			if before {
				f.writeWindow(write)
				assert.False(t, f.loop.windows.anyOpen(), "held while the apply runs")
			}
			answered(f, req, ApplySucceeded, protocol.Write{UID: "uid-x", Version: "11"})
			if !before {
				f.writeWindow(write)
			}
			assert.False(t, f.loop.windows.anyOpen())
			assert.Empty(t, f.echoApplier().reports.written, "a version is forgotten once its event came")

			f.writeWindow(reported("x", "x3", alice, "uid-x", "12"))
			f.publishAny()
			assert.Equal(t, echoDocument("x", "x3"), f.onMain(echoFile("x")), "the next one is an edit")
		})
	}
}

// Every version the answer does not list is an edit, and is mirrored when the apply ends, however it ended. Nothing is
// held after that.
func TestAppliedWrites_AnEditMadeDuringAnApplyIsMirroredOnceItEnds(t *testing.T) {
	for _, outcome := range []ApplyOutcome{ApplySucceeded, ApplyFailed, ApplyRequestFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			f, requester := reportFixture(t, "applied-edit-during")
			req := startApply(t, f, requester)
			f.writeWindow(reported("y", "y2", alice, "uid-y", "12"))
			assert.False(t, f.loop.windows.anyOpen(), "held while the apply runs")
			answered(f, req, outcome, protocol.Write{UID: "uid-x", Version: "11"})
			assert.Empty(t, f.echoApplier().reports.held)
			f.publishAny()
			assert.Equal(t, echoDocument("y", "y2"), f.onMain(echoFile("y")))
		})
	}
}

// No answer comes. What was held is mirrored when the hold's limit has passed, and an event that comes later at once. An
// answer that comes after all is still taken.
func TestAppliedWrites_WithoutAnAnswerWhatWasHeldIsMirroredAfterTheLimit(t *testing.T) {
	f, requester := reportFixture(t, "applied-no-answer")
	req := startApply(t, f, requester)
	f.writeWindow(reported("y", "y2", alice, "uid-y", "12"))
	require.WithinDuration(t, time.Now().Add(5*time.Minute), f.loop.hold.until, time.Minute)
	f.loop.hold.until = time.Now().Add(-time.Second)
	f.loop.endWake(0)
	f.publishAny()
	assert.Equal(t, echoDocument("y", "y2"), f.onMain(echoFile("y")))
	f.writeWindow(reported("y", "y3", alice, "uid-y", "13"))
	f.publishAny()
	assert.Equal(t, echoDocument("y", "y3"), f.onMain(echoFile("y")), "nothing is held any more")

	answered(f, req, ApplySucceeded, protocol.Write{UID: "uid-x", Version: "14"})
	f.writeWindow(reported("x", "x9", applierUser, "uid-x", "14"))
	assert.False(t, f.loop.windows.anyOpen())
}

// The applier wrote what Git holds and its answer is lost, so nothing lists the write. It counts as an edit, changes
// nothing in Git, and makes no commit.
func TestAppliedWrites_AnUnlistedWriteOfWhatGitHoldsMakesNoCommit(t *testing.T) {
	f, requester := reportFixture(t, "applied-unlisted")
	before := gitIn(t, f.repoDir, "rev-parse", "main")
	req := startApply(t, f, requester)
	f.writeWindow(reported("x", "x1", applierUser, "uid-x", "11"))
	answered(f, req, ApplyFailed)
	f.publishAny()
	assert.Equal(t, before, gitIn(t, f.repoDir, "rev-parse", "main"))
}

// Somebody edits y during an apply, and the apply writes the older value over it. Git gets the edit and not the older
// value, and a Repair asks for an apply of the commit that holds the edit.
func TestAppliedWrites_AnEditTheApplyRevertedIsRepaired(t *testing.T) {
	f, requester := reportFixture(t, "applied-repair")
	req := startApply(t, f, requester)
	f.writeWindow(reported("y", "edited", alice, "uid-y", "12"), reported("y", "y1", applierUser, "uid-y", "13"))
	answered(f, req, ApplySucceeded, protocol.Write{UID: "uid-y", Version: "13"})
	f.loop.endWake(0)
	f.publishAny()
	assert.Equal(t, echoDocument("y", "edited"), f.onMain(echoFile("y")))

	f.loop.endWake(0)
	sent := requester.taken()
	require.Len(t, sent, 1)
	assert.Equal(t, configv1alpha3.ApplyReasonRepair, sent[0].Reason)
	assert.Equal(t, gitIn(t, f.repoDir, "rev-parse", "main"), sent[0].Commit)
}

// What the applier pruned is not deleted from Git a second time, nor is a version a finalizer's removal makes.
func TestAppliedWrites_ADeletionTheAnswerListsIsNotMirrored(t *testing.T) {
	f, requester := reportFixture(t, "applied-delete")
	req := startApply(t, f, requester)
	req.Report(ApplyResult{ID: req.ID, Outcome: ApplySucceeded, Wrote: AppliedWrites{Deleted: []string{"uid-x"}}})
	f.loop.endWake(0)
	gone := reported("x", "x1", applierUser, "uid-x", "16")
	gone.Operation, gone.Object = "DELETE", nil
	f.writeWindow(reported("x", "x1", alice, "uid-x", "15"), gone)
	assert.False(t, f.loop.windows.anyOpen())
	assert.Empty(t, f.echoApplier().reports.deleted)
}

// A FolderApplyClaim no GitTarget names any more: the events held for it are judged as any other live event. (The apply
// it abandoned still holds the pushes, until the hold's limit.)
func TestAppliedWrites_EventsHeldForAnApplierNoLongerNamedAreMirrored(t *testing.T) {
	f, requester := reportFixture(t, "applied-applier-gone")
	startApply(t, f, requester)
	f.writeWindow(reported("y", "y2", alice, "uid-y", "12"))
	f.loop.syncAppliers(nil)
	assert.True(t, f.loop.windows.anyOpen())
}

// The operator stops cleanly during an apply: an edit it held is pushed before it exits.
func TestAppliedWrites_AnEditHeldWhenTheOperatorStopsIsPushed(t *testing.T) {
	f, requester := reportFixture(t, "applied-shutdown")
	startApply(t, f, requester)
	f.writeWindow(reported("y", "y2", alice, "uid-y", "12"))
	f.loop.handleShutdown()
	assert.Equal(t, echoDocument("y", "y2"), f.onMain(echoFile("y")))
}

// The operator restarted during an apply. The new one follows the operation its claim records, which holds the pushes,
// and holds no events: nothing will say what that run wrote.
func TestAppliedWrites_AnApplyOfAnEarlierProcessHoldsPushesAndNoEvents(t *testing.T) {
	f, _ := reportFixture(t, "applied-restart")
	var claim configv1alpha3.FolderApplyClaim
	require.NoError(t, f.worker.Client.Get(f.worker.ctx,
		client.ObjectKey{Namespace: "default", Name: echoTarget}, &claim))
	claim.Status.Operation = &configv1alpha3.ApplyOperation{
		Phase: configv1alpha3.ApplyOperationRunning, Reason: configv1alpha3.ApplyReasonForeignCommit,
		Commit: f.worker.inbox.lastTip(), Token: "T1",
	}
	require.NoError(t, f.worker.Client.Update(f.worker.ctx, &claim))

	followed := f.restartLoop().taken()
	require.Len(t, followed, 1)
	require.NotNil(t, followed[0].Recovered)
	assert.True(t, f.loop.holdsPushes(time.Now()))
	f.writeWindow(reported("y", "y2", alice, "uid-y", "11"))
	assert.True(t, f.loop.windows.anyOpen())
}

// A resync lists the object the applier wrote: its snapshot stands for the write's event, so nothing waits for that any
// more.
func TestAppliedWrites_ARelistStandsForTheEventsOfWhatItLists(t *testing.T) {
	f, requester := reportFixture(t, "applied-relist")
	req := startApply(t, f, requester)
	answered(f, req, ApplySucceeded, protocol.Write{UID: "uid-x", Version: "14"})
	listed := echoDesired("x", "x2")
	listed.UID, listed.ResourceVersion = "uid-x", "14"
	require.NoError(t, resyncOf(f, echoTarget, listed, echoDesired("y", "y1")).Err)
	assert.Empty(t, f.echoApplier().reports.written)
}
