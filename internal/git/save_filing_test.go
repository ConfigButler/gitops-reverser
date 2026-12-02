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

// A key the write named wins over a derived one, and a second message in the window is not filed.
func TestSaveFiling_AnExplicitKeyAndOneMessagePerWindow(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-explicit-key")
	first := carrying(attributedEcho("x", "x2"), "first", MessageFromCommitMessage)
	first.ChangeKey = "checkout-limits"
	second := carrying(attributedEcho("z", "z2"), "second", MessageFromCommitMessage)
	second.ChangeKey = "checkout-limits"
	f.writeWindow(first)
	f.writeWindow(second)

	open := f.loop.windows.all()
	require.Len(t, open, 1)
	assert.Equal(t, "checkout-limits", open[0].ChangeKey)
	require.Len(t, filer.filed, 1, "the window's first message is its save")
	assert.Equal(t, "first", filer.filed[0].Message)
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
