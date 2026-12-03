// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"

	v1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// A write that carries a commit message is a save (docs/design/change-carriers.md): the write, and the
// CommitRequest its author would have filed right after it. The worker decides which window the save
// is for and hands the save to a SaveFiler, which creates the CommitRequest on the control cluster.
// From there the ordinary CommitRequest machinery serves it, so the save has the status, outcome,
// trailers and timing of one a person filed: the window keeps its GitTarget's timers until the request
// attaches, and the request's own timers replace them from then on. A window that closes before its
// request attaches still commits under the message the write carried, and the request takes that
// window's outcome (followClosedWindow); a request that never arrives (its creation failed) leaves it
// with no Commit-Request trailer.

// SaveFiling is a save a write carried.
type SaveFiling struct {
	// GitTargetName and GitTargetNamespace are the GitTarget the window commits to. The CommitRequest
	// is created in its namespace.
	GitTargetName      string
	GitTargetNamespace string
	// GitTargetUID is the GitTarget's UID, as the window opened under it: the CommitRequest is owned
	// by it. Empty when the GitTarget could not be read.
	GitTargetUID string
	// Window is the window's CommitWindow record name; the CommitRequest is named after it.
	Window string
	// Author is the write's author: the save's.
	Author UserInfo
	// ChangeKey is the window's change key; empty for the author's keyless window.
	ChangeKey string
	// Message is the message the write carried, and MessageFrom where it came from.
	Message     string
	MessageFrom MessageSource
	// AuditID is the audit ID of the write that carried the message.
	AuditID string
}

// SaveFiler creates the CommitRequest of a save a write carried. FileSave must not block the worker.
type SaveFiler interface {
	FileSave(filing SaveFiling)
}

// changeKeyForMessage is the change key a write that carries a message, and names no key of its own,
// is saved under. A window the write may join that already holds the object is the change the message
// is about: `kubectl scale --record` writes the scale first and the annotation in a second request, and
// `kubectl annotate` of a change-cause follows the change it explains. That window's key is taken,
// keyless or not. Otherwise the write is keyless, and the message saves the window without a key it
// joins or opens: whatever its author has been writing without a key, as a commit takes what was
// staged.
func (s *commitWindows) changeKeyForMessage(e Event) string {
	for _, w := range s.windows {
		if w.admits(e) && w.holds(e) {
			return w.ChangeKey
		}
	}
	return ""
}

// keyMessageWrite gives a write that carries a message, and names no key, the key it is saved under
// (changeKeyForMessage), and reports whether it did: such a write is keyed again if the window it
// adopted closes for saving another message.
func (l *branchWorkerEventLoop) keyMessageWrite(event *Event) bool {
	if event.Message == "" || event.ChangeKey != "" || event.Attribution != AttributionResolved {
		return false
	}
	event.ChangeKey = l.windows.changeKeyForMessage(*event)
	return true
}

// closeBeforeJoining closes the window the write would join when it may not: when the window saves
// another message than the write carries, since a window has one message and each message commits the
// content written with it (message_changed), and when the write's author would be one person too many
// in a shared window (author_limit, window_sharing.go). A write keyed by keyMessageWrite is keyed
// again once the window that held its object is gone, whichever close took it: one here, or one
// admitWrite made before. Keyed again, it may land in another window it may not join, the author's
// keyless window say, which closes too: the check runs on every window the write would join, until it
// may join one, or none is left. It reports whether it closed one.
//
// admitWrite calls it after every proof, like every other close before a write.
func (l *branchWorkerEventLoop) closeBeforeJoining(event *Event, rekey bool) bool {
	if event.Attribution != AttributionResolved {
		return false
	}
	closed := false
	for {
		if rekey {
			// The window the write adopted may have closed for another reason, a path conflict say: the
			// message then saves the window without a key, unless another window holds the object.
			event.ChangeKey = l.windows.changeKeyForMessage(*event)
		}
		window := l.windows.forWrite(*event)
		if window == nil {
			return closed
		}
		// Each turn closes a window, so the loop ends.
		switch {
		case event.Message != "" && window.savesAnotherMessage(event.Message):
			l.closeBeforeWrite(window, *event, windowFinalizeReasonMessageChanged,
				"the write carries another commit message than the one the window saves")
		case window.fullFor(*event):
			l.closeBeforeWrite(window, *event, windowFinalizeReasonAuthorLimit,
				"the write's author would be one person more than a commit names")
		default:
			return closed
		}
		closed = true
	}
}

// savesAnotherMessage reports whether the window saves a message other than message: one a write
// carried, or one a request attached to it set. A request with no message saves under the generated
// one, which is another message too.
func (w *openWindow) savesAnotherMessage(message string) bool {
	switch {
	case w.carriedMessage != "":
		return w.carriedMessage != message
	case w.pendingCR != nil:
		return w.pendingMessage != message
	default:
		return false
	}
}

// awaitsFiledRequest reports whether a write's message filed a save for the window whose request has
// not attached yet. Such a window is that request's: no other request attaches to it
// (pendingCommitRequest.matchesWindow), and a request of the same author and key is refused
// (saveInProgress), as it would be were the filed request already attached.
func (w *openWindow) awaitsFiledRequest() bool { return w.carriedMessage != "" && w.pendingCR == nil }

// fileCarriedSave files the save a write in window carried, at most once per window: a later write
// with the same message is part of the same save.
func (l *branchWorkerEventLoop) fileCarriedSave(window *openWindow, event Event) {
	if event.Message == "" || event.Attribution != AttributionResolved {
		return
	}
	// admitWrite closed a window that saves another message before the write joined it, so a window
	// here saves this message already, or none.
	if window.carriedMessage != "" || window.pendingCR != nil {
		return
	}
	// The message rides the window from here: whatever closes it, even a write of another author
	// before the request attaches, it commits with the message its author wrote.
	window.carriedMessage = event.Message
	window.pendingMessage = event.Message
	l.windows.charge(window, attachCharge(event.Message))
	l.refuseOvertakenSaves(window)
	if l.w.saveFiler == nil {
		return
	}
	var auditID string
	if len(event.Requests) > 0 {
		auditID = event.Requests[0].AuditID
	}
	l.w.Log.Info("A write carried a commit message; filing its save",
		"window", window.seq, "branch", l.w.Branch, "author", event.UserInfo.Username,
		"changeKey", window.ChangeKey, "messageFrom", string(event.MessageFrom),
		"resource", event.Identifier.String(), "auditID", auditID)
	l.w.saveFiler.FileSave(SaveFiling{
		GitTargetName:      window.GitTarget,
		GitTargetNamespace: window.GitTargetNamespace,
		GitTargetUID:       window.gitTargetUID,
		Window:             window.name,
		Author:             event.UserInfo,
		ChangeKey:          window.ChangeKey,
		Message:            event.Message,
		MessageFrom:        event.MessageFrom,
		AuditID:            auditID,
	})
}

// refuseOvertakenSaves refuses, with SaveInProgress, every waiting request that would have attached to
// window, which a write's message just reserved for the save it filed. The write's own message wins
// (docs/design/change-carriers.md), so such a request can no longer have this window; left waiting, it
// would find no window of its own, end NoOpenWindow, and with whenNothingToCommit: CommitEmpty record
// its message in an empty commit beside the real edits. It is refused at once instead, as it would have
// been, naming the same save, had it been registered after the write.
func (l *branchWorkerEventLoop) refuseOvertakenSaves(window *openWindow) {
	now := l.w.now()
	filed := window.GitTargetNamespace + "/" + window.name
	for _, pcr := range l.pendingCRs {
		if pcr.boundWindow != "" || !pcr.waiting(now) || !pcr.wouldSave(window) {
			continue
		}
		l.w.Log.Info("CommitRequest refused: a write's commit message filed a save for the window it waited for",
			"request", pcr.id.Namespace+"/"+pcr.id.Name, "earlier", filed,
			"author", pcr.author.Username, "changeKey", pcr.changeKey)
		l.resolveCommitRequest(pcr.id, FinalizeResult{Outcome: FinalizeSaveInProgress})
	}
}

// maxFiledWindowsClosed bounds the windows remembered as closed before their filed request attached.
const maxFiledWindowsClosed = 256

// filedWindowClosed is a window a save was filed for that closed before its request attached: why it
// closed, and, once its write has ended, how.
type filedWindowClosed struct {
	reason windowFinalizeReason
	// earlier is the windows of the change that closed before this one: the save finished the change
	// when its window closed, and its request lists them whenever it arrives.
	earlier []WindowName
	// ended is the outcome the window's write ended with, as a request riding it would have been
	// resolved; nil while the write is pending.
	ended *FinalizeResult
}

// filedWindowsClosed is the windows a save was filed for that closed before their request attached,
// by name: the newest maxFiledWindowsClosed.
type filedWindowsClosed struct {
	windows map[string]*filedWindowClosed
	order   []string
}

// rememberFiledWindowClosed remembers a window that closes with a filed save its request has not
// reached yet.
func (l *branchWorkerEventLoop) rememberFiledWindowClosed(window *openWindow, reason windowFinalizeReason) {
	if !window.awaitsFiledRequest() || window.name == "" {
		return
	}
	closed := &l.filedClosed
	if closed.windows == nil {
		closed.windows = map[string]*filedWindowClosed{}
	}
	if len(closed.order) >= maxFiledWindowsClosed {
		delete(closed.windows, closed.order[0])
		closed.order = closed.order[1:]
	}
	entry := &filedWindowClosed{reason: reason}
	if window.ChangeKey != "" {
		change := changeOf(window)
		entry.earlier = l.changes.earlier(change, window.name)
		l.changes.finished(change)
	}
	closed.windows[window.name] = entry
	closed.order = append(closed.order, window.name)
}

// noteEnded keeps how the write of a remembered window ended.
func (c *filedWindowsClosed) noteEnded(ref *windowRef, result FinalizeResult) {
	if ref == nil {
		return
	}
	if closed := c.windows[ref.name]; closed != nil {
		closed.ended = &result
	}
}

// recordWindowEnded reports how the write of the window ref ended (BranchWorker.recordWindowEnded),
// and keeps it for a save filed for that window whose request has not arrived yet.
func (l *branchWorkerEventLoop) recordWindowEnded(
	ref *windowRef, outcome v1alpha3.CommitWindowOutcome, message string,
) {
	l.w.recordWindowEnded(ref, outcome, message)
	l.filedClosed.noteEnded(ref, windowEndResult(outcome, message, ""))
}

// windowEndResult is how a request riding a window's write would have been resolved, for the outcome
// the write ended with.
func windowEndResult(outcome v1alpha3.CommitWindowOutcome, message, commit string) FinalizeResult {
	switch outcome {
	case v1alpha3.CommitWindowOutcomeCommitted:
		return FinalizeResult{Outcome: FinalizeCommitted, Commit: commit}
	case v1alpha3.CommitWindowOutcomeNoChange:
		return FinalizeResult{Outcome: FinalizeAlreadyPresent}
	case v1alpha3.CommitWindowOutcomeDropped, v1alpha3.CommitWindowOutcomeRefused,
		v1alpha3.CommitWindowOutcomeInterrupted:
		return FinalizeResult{Err: fmt.Errorf("the window this save was filed for ended %s: %s", outcome, message)}
	default:
		return FinalizeResult{Err: fmt.Errorf("the window this save was filed for ended %s: %s", outcome, message)}
	}
}

// followClosedWindow settles a request a save was filed for, whose window closed before the request
// reached it. The window closed under the message its write carried, so the request takes the window's
// outcome, and never another window: it rides the window's write while that is pending, takes how the
// write ended once it has, and ends as NoOpenWindow when the worker no longer remembers the window.
// It reports whether the request's window had closed.
func (l *branchWorkerEventLoop) followClosedWindow(pcr *pendingCommitRequest) bool {
	if pcr.boundWindow == "" {
		return false
	}
	for _, w := range l.windows.all() {
		if w.name == pcr.boundWindow {
			return false
		}
	}
	closed := l.filedClosed.windows[pcr.boundWindow]
	pcr.window = pcr.boundWindow
	pcr.closedBeforeAttach = true
	// Its change finished when its window closed: it reports what closed before that, never what
	// closed since.
	pcr.finishedChange = true
	if closed != nil {
		pcr.earlierWindows = closed.earlier
	}
	if closed != nil && closed.reason.closedEarly() {
		pcr.closedEarlyBy = closed.reason
	}
	// Registered, and settled by the write from here on: it waits for nothing else.
	pcr.attached = true
	l.pendingCRs[pcr.id] = pcr
	if pendingWrite := l.pendingWriteOfWindow(pcr.boundWindow); pendingWrite != nil {
		id := pcr.id
		l.carryRequestOnWrite(pendingWrite, &id)
		l.w.setCommitRequestPhase(id, PhaseWaitingForPush)
		l.w.Log.Info("A filed save's window closed before its request attached; the request rides its write",
			"request", id.Namespace+"/"+id.Name, "window", pcr.boundWindow, "reason", string(closed.reasonOrEmpty()))
		return true
	}
	result := FinalizeResult{Outcome: FinalizeNoOpenWindow}
	if closed != nil && closed.ended != nil {
		result = *closed.ended
	}
	l.w.Log.Info("A filed save's window ended before its request attached; the request takes its outcome",
		"request", pcr.id.Namespace+"/"+pcr.id.Name, "window", pcr.boundWindow,
		"reason", string(closed.reasonOrEmpty()), "known", closed != nil && closed.ended != nil)
	l.resolveCommitRequest(pcr.id, result)
	return true
}

// reasonOrEmpty is why the window closed; empty for a window no longer remembered.
func (c *filedWindowClosed) reasonOrEmpty() windowFinalizeReason {
	if c == nil {
		return ""
	}
	return c.reason
}

// pendingWriteOfWindow is the pending write of the window named name that no request rides, or nil.
func (l *branchWorkerEventLoop) pendingWriteOfWindow(name string) *PendingWrite {
	for i := range l.pendingWrites {
		pendingWrite := &l.pendingWrites[i]
		if pendingWrite.window != nil && pendingWrite.window.name == name && pendingWrite.CommitRequest == nil {
			return pendingWrite
		}
	}
	return nil
}
