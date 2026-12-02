// SPDX-License-Identifier: Apache-2.0

package git

import "time"

// A write that carries a commit message is a save (docs/design/change-carriers.md): the write, and the
// CommitRequest its author would have filed right after it. The worker decides which window the save
// is for, holds that window open, and hands the save to a SaveFiler, which creates the CommitRequest
// on the control cluster. From there the ordinary CommitRequest machinery serves it, so the save has
// the status, outcome and trailers of one a person filed.

// saveFilingHold is how long a window a save was filed for stays open, whatever its own timers say,
// for the CommitRequest to attach: a CommitRequest's default attachTimeout. The attach replaces the
// window's timers with the request's own; a request that never arrives (its creation failed) leaves
// the window to close here, committed under the generated message.
const saveFilingHold = 5 * time.Second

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
// is saved under. A window of its author that already holds the object is the change the message is
// about: `kubectl scale --record` writes the scale first and the annotation in a second request, and
// `kubectl annotate` of a change-cause follows the change it explains. That window's key is taken,
// keyless or not. Otherwise the message keys a window of its own, so writes with the same sentence are
// one change and the author's other writes stay out.
func (s *commitWindows) changeKeyForMessage(e Event) string {
	for _, w := range s.windows {
		if w.sameAuthor(e) && w.holds(e) {
			return w.ChangeKey
		}
	}
	return ChangeKeyFromMessage(e.Message)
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

// closeForAnotherMessage closes the window the write would join when it saves another message: a
// window has one message, so the second message's content must not commit under the first's message,
// nor the first's under the second's (message_changed). A write keyed by keyMessageWrite is keyed
// again, since the window that held its object is gone. It reports whether it closed one.
//
// admitWrite calls it after every proof, like every other close before a write.
func (l *branchWorkerEventLoop) closeForAnotherMessage(event *Event, rekey bool) bool {
	if event.Message == "" || event.Attribution != AttributionResolved {
		return false
	}
	window := l.windows.forWrite(*event)
	if window == nil || !window.savesAnotherMessage(event.Message) {
		return false
	}
	l.closeBeforeWrite(window, *event, windowFinalizeReasonMessageChanged,
		"the write carries another commit message than the one the window saves")
	if rekey {
		event.ChangeKey = l.windows.changeKeyForMessage(*event)
	}
	return true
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
	window.pendingMessage, window.pendingMessageFrom = event.Message, event.MessageFrom
	l.windows.charge(window, attachCharge(event.Message))
	if l.w.saveFiler == nil {
		return
	}
	// Held open for the request to attach: its own timers take over when it does.
	now := l.w.now()
	window.timers = windowTimers{noIdle: true, maxAt: now.Add(saveFilingHold)}
	window.lastWriteAt = now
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

// maxFiledWindowsClosed bounds the windows remembered as closed before their filed request attached.
const maxFiledWindowsClosed = 256

// filedWindowsClosed is the windows a save was filed for that closed before their request attached,
// by name, with why: the newest maxFiledWindowsClosed.
type filedWindowsClosed struct {
	reasons map[string]windowFinalizeReason
	order   []string
}

// rememberFiledWindowClosed remembers a window that closes with a filed save its request has not
// reached yet.
func (l *branchWorkerEventLoop) rememberFiledWindowClosed(window *openWindow, reason windowFinalizeReason) {
	if window.carriedMessage == "" || window.pendingCR != nil || window.name == "" {
		return
	}
	closed := &l.filedClosed
	if closed.reasons == nil {
		closed.reasons = map[string]windowFinalizeReason{}
	}
	if len(closed.order) >= maxFiledWindowsClosed {
		delete(closed.reasons, closed.order[0])
		closed.order = closed.order[1:]
	}
	closed.reasons[window.name] = reason
	closed.order = append(closed.order, window.name)
}

// resolveFiledForClosedWindow resolves a request bound to a window that is no longer open, at once:
// it may attach to no other. Its window committed the message without it, under the generated
// trailers, and the request says so, with why the window closed.
func (l *branchWorkerEventLoop) resolveFiledForClosedWindow(pcr *pendingCommitRequest) bool {
	if pcr.boundWindow == "" {
		return false
	}
	for _, w := range l.windows.all() {
		if w.name == pcr.boundWindow {
			return false
		}
	}
	reason := l.filedClosed.reasons[pcr.boundWindow]
	result := FinalizeResult{
		Branch: l.w.Branch, Outcome: FinalizeNoOpenWindow, FiledWindowClosed: true,
		Window: &WindowName{Name: pcr.boundWindow, Namespace: pcr.gitTargetNamespace},
	}
	if reason != "" {
		result.WindowClosedEarly = reason.metricLabel()
	}
	l.w.recordCommitRequestOutcome(pcr.id, result)
	l.w.Log.Info("A filed save's window closed before its request attached; the window committed its message "+
		"without it", "request", pcr.id.Namespace+"/"+pcr.id.Name, "window", pcr.boundWindow, "reason", string(reason))
	return true
}
