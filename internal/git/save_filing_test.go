// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// A folder applied with one message is one change: the first write opens a window keyed by the
// message and files one save, held open for the request to attach; the next write with the same
// message joins that window and files nothing more.
func TestSaveFiling_OneMessageIsOneSave(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-one-message")
	message := "scale checkout to 6 for the peak (INC-4211)"
	f.writeWindow(carrying(attributedEcho("x", "x2"), message, MessageFromCommitMessage))
	before := f.loop.w.now()
	f.writeWindow(carrying(attributedEcho("z", "z2"), message, MessageFromCommitMessage))

	open := f.loop.windows.all()
	require.Len(t, open, 1, "one change, one window")
	window := open[0]
	assert.Equal(t, ChangeKeyFromMessage(message), window.ChangeKey)
	assert.True(t, strings.HasPrefix(window.ChangeKey, "msg-"))
	require.Len(t, filer.filed, 1, "one save per window")
	filing := filer.filed[0]
	assert.Equal(t, SaveFiling{
		GitTargetName: echoTarget, GitTargetNamespace: "default", GitTargetUID: window.gitTargetUID,
		Window: window.name, Author: UserInfo{Username: "alice"}, ChangeKey: window.ChangeKey,
		Message: message, MessageFrom: MessageFromCommitMessage, AuditID: "audit-x-x2",
	}, filing)
	assert.True(t, window.timers.noIdle, "held open for the request, whatever the GitTarget's idle timeout")
	assert.WithinDuration(t, before.Add(saveFilingHold), window.timers.maxAt, time.Second)
}

// A message without a key saves the author's window that already holds the object: kubectl scale
// --record writes the scale, then the annotation in a second request, and kubectl annotate of a
// change-cause follows the change it explains. Both are one commit.
func TestSaveFiling_AMessageAdoptsTheWindowHoldingItsObject(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-adopt")
	f.writeWindow(attributedEcho("x", "x2")) // the scale: no annotation
	command := "kubectl scale deploy/checkout --replicas=6 --record=true"
	f.writeWindow(carrying(attributedEcho("x", "x3"), command, MessageFromRecordedCommand))

	open := f.loop.windows.all()
	require.Len(t, open, 1, "the annotation's write joined the scale's window")
	assert.Empty(t, open[0].ChangeKey, "the author's keyless window is the change")
	require.Len(t, filer.filed, 1)
	assert.Empty(t, filer.filed[0].ChangeKey, "the save names the keyless window")
	assert.Equal(t, MessageFromRecordedCommand, filer.filed[0].MessageFrom)
}

// A message for an object no window of its author holds does not sweep the author's other writes
// in: it keys a window of its own.
func TestSaveFiling_AMessageForAnotherObjectKeysItsOwnWindow(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-own-window")
	f.writeWindow(attributedEcho("x", "x2"))
	f.writeWindow(carrying(attributedEcho("z", "z2"), "add z", MessageFromChangeCause))

	open := f.loop.windows.all()
	require.Len(t, open, 2)
	assert.Equal(t, []string{"", ChangeKeyFromMessage("add z")}, []string{open[0].ChangeKey, open[1].ChangeKey})
	require.Len(t, filer.filed, 1)
	assert.Equal(t, open[1].name, filer.filed[0].Window)
}

// A key the write named wins over a derived one. A window has one message: a write of the same key
// with another message closes the window first, so each message commits the content written with it.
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
	assert.Equal(t, ChangeKeyFromMessage("scale for the peak"), filer.filed[0].ChangeKey)
	assert.Equal(t, ChangeKeyFromMessage("scale back"), filer.filed[1].ChangeKey)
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

// The request the operator files for a recorded command commits it framed as housekeeping, with the
// change key in neither the subject nor anywhere but the trailer.
func TestSaveFiling_ARecordedCommandCommitsAsChore(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-chore")
	command := "kubectl set image deploy/checkout app=shop:1.4.2 --record=true"
	f.writeWindow(carrying(attributedEcho("x", "x2"), command, MessageFromRecordedCommand))
	require.Len(t, filer.filed, 1)
	filing := filer.filed[0]

	save := attachReq("alice", time.Hour)
	save.Attribution = AttributionResolved
	save.ChangeKey, save.Message, save.MessageFrom = filing.ChangeKey, filing.Message, filing.MessageFrom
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
	assert.True(t, strings.HasPrefix(message, "chore: "+command+"\n"), message)
	assert.Contains(t, message, "Change: "+filing.ChangeKey)
	assert.Contains(t, message, "Commit-Request: default/"+crName)
}

// A requestTemplate decides the framing itself, through .RequestMessageFrom.
func TestSaveFiling_ARequestTemplateReadsWhereTheMessageCameFrom(t *testing.T) {
	data := PendingWrite{
		Kind: PendingWriteCommit, CommitMessage: "kubectl scale deploy/x --replicas=2 --record=true",
		CommitMessageFrom: MessageFromRecordedCommand,
		CommitConfig: CommitConfig{Message: CommitMessageConfig{
			RequestTemplate: `{{if eq .RequestMessageFrom "recorded-command"}}ops: {{end}}{{.RequestMessage}}`,
		}},
	}
	message, resolution := data.framedRequestMessage()
	assert.Equal(t, messageResolutionRequestTemplate, resolution)
	assert.Equal(t, "ops: kubectl scale deploy/x --replicas=2 --record=true", message)

	data.CommitMessageFrom = MessageFromCommitMessage
	data.CommitMessage = "scale for the peak"
	message, _ = data.framedRequestMessage()
	assert.Equal(t, "scale for the peak", message)
}

// The message rides the window from the write that carried it: a write of another author that closes
// the window before the request attaches still commits it with that message. The request, bound to
// that window, never takes a later window of the same change: it ends at once, and says so.
func TestSaveFiling_ARequestBoundToAClosedWindowEndsAtOnce(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-bound")
	f.loop.singleWindow = true // another author's write closes the window
	f.writeWindow(carrying(attributedEcho("x", "x2"), "why", MessageFromCommitMessage))
	require.Len(t, filer.filed, 1)
	filing := filer.filed[0]
	bob := attributedEcho("z", "z2")
	bob.UserInfo.Username = "bob"
	f.writeWindow(bob)
	f.loop.endWake(0)
	f.loop.pushPending()
	assert.True(t, strings.HasPrefix(gitIn(t, f.worker.repoPath(), "log", "-1", "--skip=0", "--format=%B",
		"--", echoFile("x")), "why\n"), "the window committed its message without the request")

	// A later window of the same change opens before the request arrives.
	f.writeWindow(carrying(attributedEcho("x", "x3"), "why", MessageFromCommitMessage))

	save := attachReq("alice", time.Hour)
	save.Attribution = AttributionResolved
	save.ChangeKey, save.Message, save.MessageFrom = filing.ChangeKey, filing.Message, filing.MessageFrom
	save.Window = filing.Window
	serviceAttach(f.loop, save)
	result, ok := outcome(t, f.worker)
	require.True(t, ok, "resolved at once")
	assert.Equal(t, FinalizeNoOpenWindow, result.Outcome)
	assert.True(t, result.FiledWindowClosed)
	assert.Equal(t, WindowClosedEarlySingleWindow, result.WindowClosedEarly)
	for _, w := range f.loop.windows.all() {
		assert.Nil(t, w.pendingCR, "the later window is not the request's")
	}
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
