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

// keyMessageWrite gives a write that carries a message, and names no key, the key it is saved under.
func (l *branchWorkerEventLoop) keyMessageWrite(event *Event) {
	if event.Message == "" || event.ChangeKey != "" || event.Attribution != AttributionResolved {
		return
	}
	event.ChangeKey = l.windows.changeKeyForMessage(*event)
}

// fileCarriedSave files the save a write in window carried, at most once per window: a later write
// with the same message is part of the same save, and one with another message is not saved with it.
// A window a person's CommitRequest already saves is theirs: the carried message gives way to it.
func (l *branchWorkerEventLoop) fileCarriedSave(window *openWindow, event Event) {
	if event.Message == "" || event.Attribution != AttributionResolved {
		return
	}
	switch {
	case window.carriedMessage == event.Message:
		return
	case window.carriedMessage != "":
		l.w.Log.Info("A write carried another message than its window's save; it is not saved with it",
			"window", window.seq, "branch", l.w.Branch, "changeKey", window.ChangeKey,
			"resource", event.Identifier.String(), "messageFrom", string(event.MessageFrom))
		return
	case window.pendingCR != nil:
		l.w.Log.Info("A write carried a message for a window a CommitRequest already saves; the request's "+
			"message is kept", "window", window.seq, "branch", l.w.Branch,
			"request", window.pendingCR.Namespace+"/"+window.pendingCR.Name,
			"resource", event.Identifier.String())
		return
	}
	window.carriedMessage = event.Message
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
