// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// recordingFiler remembers each save the worker filed.
type recordingFiler struct{ filed []SaveFiling }

func (r *recordingFiler) FileSave(filing SaveFiling) { r.filed = append(r.filed, filing) }

// attributedEcho is alice's write of the ConfigMap name, attributed to her by a request.
func attributedEcho(name, value string) Event {
	event := echoEvent(name, value)
	event.Attribution = AttributionResolved
	event.Requests = []ObservedRequest{{AuditID: "audit-" + name + "-" + value, Match: MatchUIDVersion}}
	return event
}

// carrying is event, carrying message from where.
func carrying(event Event, message string, from MessageSource) Event {
	event.Message, event.MessageFrom = message, from
	return event
}

func newFilingFixture(t *testing.T, slug string) (*echoFixture, *recordingFiler) {
	t.Helper()
	f := newAdmissionFixture(t, slug, nil)
	filer := &recordingFiler{}
	f.worker.saveFiler = filer
	return f, filer
}

// A folder applied with one message is one change: the first write opens its author's window without
// a key and files one save; the next write with the same message joins that window and files nothing
// more. No key is made up for the message. Filing changes no timer: the window runs on its GitTarget's
// timers until the request attaches, as it would for a request a person filed.
func TestSaveFiling_OneMessageIsOneSave(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-one-message")
	message := "scale checkout to 6 for the peak (INC-4211)"
	f.writeWindow(carrying(attributedEcho("x", "x2"), message, MessageFromCommitMessage))
	f.writeWindow(carrying(attributedEcho("z", "z2"), message, MessageFromCommitMessage))

	open := f.loop.windows.all()
	require.Len(t, open, 1, "one change, one window")
	window := open[0]
	assert.Empty(t, window.ChangeKey, "a message names no change of its own")
	require.Len(t, filer.filed, 1, "one save per window")
	filing := filer.filed[0]
	assert.Equal(t, SaveFiling{
		GitTargetName: echoTarget, GitTargetNamespace: "default", GitTargetUID: window.gitTargetUID,
		Window: window.name, Author: UserInfo{Username: "alice"}, ChangeKey: window.ChangeKey,
		Message: message, MessageFrom: MessageFromCommitMessage, AuditID: "audit-x-x2",
	}, filing)
	assert.False(t, window.timers.noIdle, "no hold: the GitTarget's idle timeout still runs")
	assert.NotEqual(t, configv1alpha3.CommitWindowTimerSourceCommitRequest, window.timerSources.IdleSource,
		"the window keeps its GitTarget's timers until the request attaches")
	assert.NotEqual(t, configv1alpha3.CommitWindowTimerSourceCommitRequest, window.timerSources.MaxSource)
}

// A message without a key saves the author's one open window, whatever its key: the window is the
// change, so the filed save names its key, and the commit carries the message with that change's
// trailer. Nothing is chosen by the object the write touches: the other object joins the change too.
func TestSaveFiling_AMessageWithoutAKeySavesTheKeyedWindowItJoins(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-keyed-window")
	keyed := attributedEcho("x", "x2")
	keyed.ChangeKey = "checkout-limits"
	f.writeWindow(keyed)
	f.writeWindow(carrying(attributedEcho("z", "z2"), "why", MessageFromCommitMessage))

	window := f.loop.windows.only()
	require.NotNil(t, window, "one window: the keyless write joined the keyed one")
	assert.Equal(t, "checkout-limits", window.ChangeKey)
	assert.True(t, window.holds(attributedEcho("z", "z2")))
	require.Len(t, filer.filed, 1)
	assert.Equal(t, "checkout-limits", filer.filed[0].ChangeKey, "the save names the window's change")
	assert.Equal(t, window.name, filer.filed[0].Window)

	save := filedRequest(filer.filed[0])
	serviceAttach(f.loop, save)
	f.closeNow(window)
	f.loop.pushPending()
	message := gitIn(t, f.repoDir, "log", "-1", "--format=%B", "main")
	assert.True(t, strings.HasPrefix(message, "why\n"), message)
	assert.Contains(t, message, "\nChange: checkout-limits\n")
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(echoFile("x")))
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")))
}

// A message without a key saves the author's open window, which holds the change it explains: kubectl
// scale --record writes the scale, then the annotation in a second request, and kubectl annotate of a
// change-cause follows the change it explains. Both are one commit.
func TestSaveFiling_AMessageSavesTheWindowOfTheChangeItExplains(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-adopt")
	f.writeWindow(attributedEcho("x", "x2")) // the scale: no annotation
	command := "kubectl scale deploy/checkout --replicas=6 --record=true"
	f.writeWindow(carrying(attributedEcho("x", "x3"), command, MessageFromChangeCause))

	open := f.loop.windows.all()
	require.Len(t, open, 1, "the annotation's write joined the scale's window")
	assert.Empty(t, open[0].ChangeKey, "the author's keyless window is the change")
	require.Len(t, filer.filed, 1)
	assert.Empty(t, filer.filed[0].ChangeKey, "the save names the keyless window")
	assert.Equal(t, MessageFromChangeCause, filer.filed[0].MessageFrom)
}

// A message for an object no window holds saves its author's window without a key, with everything
// they wrote in it: as git commit takes what was staged. A key is how a person keeps one change apart
// from their other writes.
func TestSaveFiling_AMessageSavesTheAuthorsKeylessWindow(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-keyless-window")
	f.writeWindow(attributedEcho("x", "x2"))
	f.writeWindow(carrying(attributedEcho("z", "z2"), "add z", MessageFromChangeCause))

	window := f.loop.windows.only()
	assert.Empty(t, window.ChangeKey)
	assert.True(t, window.holds(attributedEcho("x", "x2")) && window.holds(attributedEcho("z", "z2")),
		"the earlier write is part of the save")
	require.Len(t, filer.filed, 1)
	assert.Equal(t, window.name, filer.filed[0].Window)
	assert.Empty(t, filer.filed[0].ChangeKey)
}

// A window has one message: a write of the same key with another message closes the window first, so each message commits the content written with it.
func TestSaveFiling_AnotherMessageClosesTheWindowFirst(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-explicit-key")
	first := carrying(attributedEcho("x", "x2"), "first", MessageFromCommitMessage)
	first.ChangeKey = "checkout-limits"
	second := carrying(attributedEcho("x", "x3"), "second", MessageFromCommitMessage)
	second.ChangeKey = "checkout-limits"
	f.writeWindow(first)
	firstWindow := f.loop.windows.all()[0].name
	f.writeWindow(second)

	open := f.loop.windows.all()
	require.Len(t, open, 1, "the first message's window closed before the second write joined anything")
	assert.Equal(t, "checkout-limits", open[0].ChangeKey)
	assert.NotEqual(t, firstWindow, open[0].name)
	require.Len(t, filer.filed, 2, "one save per message")
	assert.Equal(t, []string{"first", "second"}, []string{filer.filed[0].Message, filer.filed[1].Message})

	f.loop.endWake(0)
	f.loop.pushPending()
	message := gitIn(t, f.worker.repoPath(), "log", "-1", "--format=%B")
	assert.True(t, strings.HasPrefix(message, "first\n"),
		"the first message's commit is the first write's\n%s", message)
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(echoFile("x")), "and holds the first content, not the second")
}

// Two quick edits of one object with different messages, and no key, are two commits: the second
// message must not adopt the window that holds the object under the first.
func TestSaveFiling_TwoMessagesOnOneObjectAreTwoCommits(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-two-messages")
	f.writeWindow(carrying(attributedEcho("x", "x2"), "scale for the peak", MessageFromChangeCause))
	f.writeWindow(carrying(attributedEcho("x", "x3"), "scale back", MessageFromChangeCause))

	require.Len(t, filer.filed, 2)
	assert.Equal(t, []string{"", ""}, []string{filer.filed[0].ChangeKey, filer.filed[1].ChangeKey})
	open := f.loop.windows.all()
	require.Len(t, open, 1)
	assert.Equal(t, "scale back", open[0].carriedMessage)

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	log := gitIn(t, f.worker.repoPath(), "log", "-2", "--format=%s")
	assert.Equal(t, "scale back\nscale for the peak", strings.TrimSpace(log))
	assert.Equal(t, echoDocument("x", "x3"), f.onMain(echoFile("x")))
}

// A person's save without a message is another message too: a write that carries one closes that
// window first, and the person's request is told why.
func TestSaveFiling_AMessageClosesAPersonsWindowFirst(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-persons-window")
	f.writeWindow(attributedEcho("x", "x2"))
	save := attachReq("alice", time.Hour)
	save.Attribution = AttributionResolved
	serviceAttach(f.loop, save)
	require.NotNil(t, f.loop.windows.all()[0].pendingCR)

	f.writeWindow(carrying(attributedEcho("x", "x3"), "why", MessageFromCommitMessage))
	f.loop.endWake(0)
	f.loop.pushPending()
	result, ok := outcome(t, f.worker)
	require.True(t, ok)
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	assert.Equal(t, WindowClosedEarlyMessageChanged, result.WindowClosedEarly)
	require.Len(t, filer.filed, 1)
}

// A write nobody was found for files nothing: a save needs its author.
func TestSaveFiling_AnUnattributedWriteFilesNothing(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-unattributed")
	f.writeWindow(carrying(echoEvent("x", "x2"), "why", MessageFromCommitMessage))
	assert.Empty(t, filer.filed)
}

// The request the operator files commits its message as written, a command line kubectl's --record
// put in change-cause included, with the change key in the trailer and nowhere else.
func TestSaveFiling_AFiledMessageCommitsAsWritten(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-as-written")
	command := "kubectl set image deploy/checkout app=shop:1.4.2 --record=true"
	f.writeWindow(carrying(attributedEcho("x", "x2"), command, MessageFromChangeCause))
	require.Len(t, filer.filed, 1)
	filing := filer.filed[0]

	save := attachReq("alice", time.Hour)
	save.Attribution = AttributionResolved
	save.ChangeKey, save.Message = filing.ChangeKey, filing.Message
	save.Window = filing.Window
	serviceAttach(f.loop, save)
	require.NotNil(t, f.loop.windows.all()[0].pendingCR, "the filed request attached to its window")

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	result, ok := outcome(t, f.worker)
	require.True(t, ok)
	require.NoError(t, result.Err)
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	message := gitIn(t, f.worker.repoPath(), "log", "-1", "--format=%B")
	assert.True(t, strings.HasPrefix(message, command+"\n"), message)
	assert.NotContains(t, message, "Change:", "a message names no change: the commit has no key to name")
	assert.Contains(t, message, "Commit-Request: default/"+crName)
}

// filedRequest is the CommitRequest the operator files for filing, named after its window.
func filedRequest(filing SaveFiling) *AttachCommitRequest {
	save := attachReq("alice", time.Hour)
	save.Name, save.UID = filing.Window, "uid-"+filing.Window
	save.Attribution = AttributionResolved
	save.ChangeKey, save.Message, save.Window = filing.ChangeKey, filing.Message, filing.Window
	return save
}

func filedOutcome(t *testing.T, w *BranchWorker, save *AttachCommitRequest) (FinalizeResult, bool) {
	t.Helper()
	return w.LookupCommitRequestOutcome(save.Namespace, save.Name, save.UID)
}

// The message rides the window from the write that carried it: a write of another author that closes
// the window before the request attaches still commits it with that message. The request, bound to
// that window, never takes a later window of the same change: it takes the outcome of its own.
func TestSaveFiling_ARequestBoundToAPushedWindowTakesItsCommit(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-bound")
	f.loop.singleWindow = true // another author's write closes the window
	f.writeWindow(carrying(attributedEcho("x", "x2"), "why", MessageFromCommitMessage))
	require.Len(t, filer.filed, 1)
	bob := attributedEcho("z", "z2")
	bob.UserInfo.Username = "bob"
	f.writeWindow(bob)
	f.loop.endWake(0)
	f.loop.pushPending()
	commit := strings.TrimSpace(gitIn(t, f.worker.repoPath(), "log", "-1", "--format=%H", "--", echoFile("x")))
	assert.True(t, strings.HasPrefix(gitIn(t, f.worker.repoPath(), "log", "-1", "--format=%B", commit), "why\n"),
		"the window committed its message without the request")

	// A later window of the same change opens before the request arrives.
	f.writeWindow(carrying(attributedEcho("x", "x3"), "why", MessageFromCommitMessage))

	save := filedRequest(filer.filed[0])
	serviceAttach(f.loop, save)
	result, ok := filedOutcome(t, f.worker, save)
	require.True(t, ok, "resolved at once")
	require.NoError(t, result.Err)
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	assert.Equal(t, commit, result.Commit, "the commit of its own window, not a later one")
	assert.True(t, result.FiledWindowClosed)
	assert.Equal(t, WindowClosedEarlySingleWindow, result.WindowClosedEarly)
	require.NotNil(t, result.Window)
	assert.Equal(t, save.Window, result.Window.Name)
	for _, w := range f.loop.windows.all() {
		assert.Nil(t, w.pendingCR, "the later window is not the request's")
	}
}

// A window closed before its request arrived, whose commit has not reached the remote yet: the request
// waits for that push, and is told nothing about a commit until the remote has it.
func TestSaveFiling_ARequestBoundToAWindowAwaitingItsPushWaitsForIt(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-bound-pending")
	f.writeWindow(carrying(attributedEcho("x", "x2"), "why", MessageFromCommitMessage))
	require.Len(t, filer.filed, 1)
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0) // committed locally; holdPushes keeps it from the remote

	save := filedRequest(filer.filed[0])
	serviceAttach(f.loop, save)
	_, resolved := filedOutcome(t, f.worker, save)
	require.False(t, resolved, "the window's write has not been pushed")
	assert.Equal(t, PhaseWaitingForPush, f.worker.LookupCommitRequestPhase(save.Namespace, save.Name, save.UID))

	f.loop.pushPending()
	result, ok := filedOutcome(t, f.worker, save)
	require.True(t, ok)
	require.NoError(t, result.Err)
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	assert.Equal(t, strings.TrimSpace(gitIn(t, f.repoDir, "rev-parse", "main")), result.Commit)
	assert.True(t, result.FiledWindowClosed)
}

// A window closed before its request arrived whose write was dropped: the request fails with why,
// and never reports a commit that was not made.
func TestSaveFiling_ARequestBoundToADroppedWindowFails(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-bound-dropped")
	f.writeWindow(carrying(attributedEcho("x", "x2"), "why", MessageFromCommitMessage))
	require.Len(t, filer.filed, 1)
	// Render fidelity closes after the write was admitted: the window's write is dropped at close.
	gate := NewRenderFidelityGate()
	scope := ResyncScopeFor(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, "default")
	gate.Reconcile(itypes.NewResourceReference(echoTarget, "default"),
		[]itypes.CollectionKey{scope.Collection}, []itypes.CollectionKey{scope.Collection})
	f.worker.renderFidelityGate = gate
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)

	save := filedRequest(filer.filed[0])
	serviceAttach(f.loop, save)
	result, ok := filedOutcome(t, f.worker, save)
	require.True(t, ok)
	require.Error(t, result.Err)
	assert.Contains(t, result.Err.Error(), "Dropped")
	assert.Empty(t, result.Commit)
}

// A window closed before its request arrived whose write changed nothing: AlreadyPresent, as for a
// request that had attached.
func TestSaveFiling_ARequestBoundToAWindowWithNoChangeIsAlreadyPresent(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-bound-nochange")
	f.writeWindow(carrying(attributedEcho("x", "x1"), "why", MessageFromCommitMessage)) // main holds x1
	require.Len(t, filer.filed, 1)
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)

	save := filedRequest(filer.filed[0])
	serviceAttach(f.loop, save)
	result, ok := filedOutcome(t, f.worker, save)
	require.True(t, ok)
	require.NoError(t, result.Err)
	assert.Equal(t, FinalizeAlreadyPresent, result.Outcome)
}

// A request bound to a window this worker never knew, as after a restart, ends at once: it says the
// window closed before it, and claims nothing about what the window committed.
func TestSaveFiling_ARequestBoundToAnUnknownWindowEndsAtOnce(t *testing.T) {
	f, _ := newFilingFixture(t, "filing-bound-unknown")
	save := filedRequest(SaveFiling{Window: "team-a-gone", Message: "why"})
	serviceAttach(f.loop, save)
	result, ok := filedOutcome(t, f.worker, save)
	require.True(t, ok)
	assert.Equal(t, FinalizeNoOpenWindow, result.Outcome)
	assert.True(t, result.FiledWindowClosed)
	assert.Empty(t, result.Commit)
}

// A person's save of the same change, made while the request a write's message filed is still being
// created, is refused: the window is that save's, and its message is the one the write carried,
// whichever request reaches the worker first.
func TestSaveFiling_AManualSaveCannotTakeAFiledWindow(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-manual-race")
	write := carrying(attributedEcho("x", "x2"), "the annotation's message", MessageFromCommitMessage)
	write.ChangeKey = "checkout-limits"
	f.writeWindow(write)
	require.Len(t, filer.filed, 1)

	manual := attachReq("alice", time.Hour)
	manual.Attribution = AttributionResolved
	manual.ChangeKey, manual.Message = "checkout-limits", "the person's message"
	serviceAttach(f.loop, manual)
	result, ok := outcome(t, f.worker)
	require.True(t, ok)
	assert.Equal(t, FinalizeSaveInProgress, result.Outcome)
	window := f.loop.windows.only()
	require.NotNil(t, window)
	assert.Nil(t, window.pendingCR)
	assert.Equal(t, "the annotation's message", window.pendingMessage)

	save := filedRequest(filer.filed[0])
	serviceAttach(f.loop, save)
	require.NotNil(t, window.pendingCR, "the filed request attaches")
	assert.Equal(t, save.Name, window.pendingCR.Name)
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	filed, ok := filedOutcome(t, f.worker, save)
	require.True(t, ok)
	assert.Equal(t, FinalizeCommitted, filed.Outcome)
	assert.True(t, strings.HasPrefix(gitIn(t, f.worker.repoPath(), "log", "-1", "--format=%B"),
		"the annotation's message\n"))
}

// A person's save already waiting for its change when a write's message opens that change's window and
// files a save for it: the write's own message wins, so the person's save can no longer have the window.
// It is refused at once with SaveInProgress, as it would be had it been made after the write, and the
// log names the save that took its place. Left waiting, it found no window of its own, ran out its
// attachTimeout and ended NoOpenWindow; with whenNothingToCommit: CommitEmpty it then recorded its
// message in an empty commit beside the commit of the real edits, a history that claims a change that
// never happened under that message.
func TestSaveFiling_AWriteMessageRefusesTheWaitingSaveItOvertakes(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-overtaken")
	clock := useTestClock(f.worker)
	reader := captureInfo(f.worker)
	manual := attachReq("alice", 5*time.Second)
	manual.Attribution = AttributionResolved
	manual.ChangeKey, manual.Message = "checkout-limits", "the person's message"
	manual.CommitEmpty = true
	serviceAttach(f.loop, manual)
	_, resolved := outcome(t, f.worker)
	require.False(t, resolved, "precondition: the person's save waits for a window")

	write := carrying(attributedEcho("x", "x2"), "the annotation's message", MessageFromCommitMessage)
	write.ChangeKey = "checkout-limits"
	f.writeWindow(write)
	require.Len(t, filer.filed, 1)
	window := f.loop.windows.only()
	require.NotNil(t, window)

	result, resolved := outcome(t, f.worker)
	require.True(t, resolved, "refused at the write, not left to run out its attachTimeout")
	assert.Equal(t, FinalizeSaveInProgress, result.Outcome)
	assert.Nil(t, result.Window, "it attached to no window")
	assert.Empty(t, result.EarlierWindows, "it finished no change")
	assert.NotContains(t, f.loop.pendingCRs, manual.id(), "nothing of it is left to expire")
	assert.Len(t, reader.matching(`"msg"="CommitRequest refused: a write's commit message filed a save for `+
		`the window it waited for" "request"="default/save" "earlier"="default/`+window.name+`"`), 1,
		"the log names the save that took the window")
	assert.Nil(t, window.pendingCR)
	assert.True(t, window.awaitsFiledRequest(), "the window stays reserved for the save the write filed")

	clock.advance(10 * time.Second) // past the person's attachTimeout: nothing of theirs comes due
	timerWake(f.loop)
	save := filedRequest(filer.filed[0])
	serviceAttach(f.loop, save)
	require.NotNil(t, window.pendingCR, "the filed request attaches")
	assert.Equal(t, save.Name, window.pendingCR.Name)
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()

	filed, ok := filedOutcome(t, f.worker, save)
	require.True(t, ok)
	require.NoError(t, filed.Err)
	assert.Equal(t, FinalizeCommitted, filed.Outcome)
	assert.True(t, strings.HasPrefix(gitIn(t, f.repoDir, "log", "-1", "--format=%B", "main"),
		"the annotation's message\n"), "the edits commit under the write's message")
	assert.NotContains(t, gitIn(t, f.repoDir, "log", "--format=%B", "main"), "the person's message",
		"and no empty commit records the refused save's message")
}

// A write's message refuses only the waiting saves that would have taken its window: another author's
// save, and the same author's save of another change, keep waiting for windows of their own.
func TestSaveFiling_AWriteMessageLeavesSavesOfOtherWindowsWaiting(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-overtaken-others")
	bobs := keyedReq("bob-save", "bob", "checkout-limits")
	bobs.Attribution = AttributionResolved
	otherKey := keyedReq("other-key", "alice", "pricing")
	otherKey.Attribution = AttributionResolved
	serviceAttach(f.loop, bobs)
	serviceAttach(f.loop, otherKey)

	write := carrying(attributedEcho("x", "x2"), "the annotation's message", MessageFromCommitMessage)
	write.ChangeKey = "checkout-limits"
	f.writeWindow(write)
	require.Len(t, filer.filed, 1)

	for _, req := range []*AttachCommitRequest{bobs, otherKey} {
		_, resolved := f.worker.LookupCommitRequestOutcome(req.Namespace, req.Name, req.UID)
		assert.False(t, resolved, "%s still waits", req.Name)
		assert.Contains(t, f.loop.pendingCRs, req.id(), req.Name)
	}
	assert.Nil(t, f.loop.windows.only().pendingCR)
}

// Another message closes only its own window. The close comes after the write's proof, like every
// close before a write: closing it first left the checkout without the decided write, so the write's
// footprint was unknown, and another author's window beside it closed as unproven.
func TestSaveFiling_AnotherMessageLeavesAnotherAuthorsWindowOpen(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-beside-bob")
	f.writeWindow(carrying(attributedEcho("x", "x2"), "first", MessageFromCommitMessage))
	bob := attributedEcho("z", "z2")
	bob.UserInfo.Username = "bob"
	f.writeWindow(bob)
	require.Equal(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()), "side by side")

	f.writeWindow(carrying(attributedEcho("x", "x3"), "second", MessageFromCommitMessage))
	open := f.loop.windows.all()
	require.Equal(t, []string{"bob", "alice"}, authorsOf(open), "bob's window stays open")
	assert.Equal(t, "second", open[1].carriedMessage)
	require.Len(t, filer.filed, 2)
}

// A person's request for the Next window closes the window a write's message filed a save for, whether
// the filed request has attached yet or not: the reservation decides who may attach, not what Next
// closes. The window commits the write's message, and the filed request takes that window's outcome.
func TestSaveFiling_NextClosesAFiledWindow(t *testing.T) {
	for name, attachFirst := range map[string]bool{"before the filed request": false, "after it": true} {
		t.Run(name, func(t *testing.T) {
			f, filer := newFilingFixture(t, "filing-next")
			write := carrying(attributedEcho("x", "x2"), "the annotation's message", MessageFromCommitMessage)
			write.ChangeKey = "checkout-limits"
			f.writeWindow(write)
			require.Len(t, filer.filed, 1)
			filed := f.loop.windows.only()
			save := filedRequest(filer.filed[0])
			if attachFirst {
				serviceAttach(f.loop, save)
				require.NotNil(t, filed.pendingCR)
			}

			next := attachReq("alice", time.Hour)
			next.Attribution = AttributionResolved
			next.ChangeKey, next.Message = "checkout-limits", "the next change"
			next.Attach = configv1alpha3.AttachNext
			serviceAttach(f.loop, next)
			assert.Empty(t, f.loop.windows.all(), "Next closed the filed window")
			_, refused := outcome(t, f.worker)
			assert.False(t, refused, "Next waits for the next window")

			if !attachFirst {
				serviceAttach(f.loop, save)
			}
			f.loop.endWake(0)
			f.loop.pushPending()
			result, ok := filedOutcome(t, f.worker, save)
			require.True(t, ok)
			require.NoError(t, result.Err)
			assert.Equal(t, FinalizeCommitted, result.Outcome)
			assert.True(t, strings.HasPrefix(gitIn(t, f.worker.repoPath(), "log", "-1", "--format=%B"),
				"the annotation's message\n"))
		})
	}
}

// Two windows of one key that both close before their filed requests arrive: each save finished the
// change when its window closed. The first request lists only what closed before its own window, never
// the second window, and the second lists nothing, since the first save finished the change before it.
func TestSaveFiling_ALateRequestReportsTheHistoryOfItsOwnClose(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-late-history")
	split := attributedEcho("z", "z2")
	split.ChangeKey = "checkout-limits"
	f.writeWindow(split)
	splitWindow := f.loop.windows.only().name
	f.closeNow(f.loop.windows.only()) // the change splits: no save finished it

	first := carrying(attributedEcho("x", "x2"), "first", MessageFromCommitMessage)
	first.ChangeKey = "checkout-limits"
	f.writeWindow(first)
	second := carrying(attributedEcho("x", "x3"), "second", MessageFromCommitMessage)
	second.ChangeKey = "checkout-limits"
	f.writeWindow(second) // closes the first's window: another message
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	require.Len(t, filer.filed, 2)

	firstSave, secondSave := filedRequest(filer.filed[0]), filedRequest(filer.filed[1])
	secondSave.UID = "uid-second"
	serviceAttach(f.loop, firstSave)
	serviceAttach(f.loop, secondSave)
	f.loop.pushPending()

	firstResult, ok := filedOutcome(t, f.worker, firstSave)
	require.True(t, ok)
	assert.Equal(t, []WindowName{{Name: splitWindow, Namespace: "default"}}, firstResult.EarlierWindows)
	secondResult, ok := filedOutcome(t, f.worker, secondSave)
	require.True(t, ok)
	assert.Empty(t, secondResult.EarlierWindows, "the first save finished the change before the second window")
	assert.Empty(t, f.loop.changes.changes, "nothing of the change is left for a later request")
}
