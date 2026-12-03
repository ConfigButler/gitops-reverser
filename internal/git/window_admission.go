// SPDX-License-Identifier: Apache-2.0

package git

import (
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// This file is how a live write is admitted to the open commit windows: which windows it joins,
// opens beside, or closes first. See docs/design/concurrent-author-windows.md.
//
// A write joins the open window its author is in, or, where writers share windows, another person's
// window it is related to by its change key or an object (window_sharing.go), or opens one; a write of
// another change key than that window's closes it first. Windows of other people and GitTargets stay
// open beside it while no footprint overlaps (footprint.go): a window closes for another write only when
// the two may change one file. Otherwise the windows it cannot sit beside close first, oldest first, so
// their commits land before its own:
//
//   - every other window, with close reason single_window, once the worker fell back to one window;
//   - a window whose footprint, or the write's, cannot be proven and reaches the other's files, with
//     close reason unproven_footprint;
//   - the windows whose proven footprint shares a file with the write's, with close reason
//     path_conflict.
//
// Before a write is admitted beside others, every open window is proven against the current revision
// (FootprintReproved), its GitTarget's current spec included; windows whose new proofs overlap close
// first, with path_conflict when they share a proven path and unproven_footprint when a proof is
// unknown. Admission never closes a window for a spec change of its GitTarget: that change is an event
// of its own, and closes every window of the GitTarget opened under the old spec (target_change.go).
//
// The decisions have names in the log lines, and the reference model reads them: WindowOpened,
// WriteJoinedWindow, WindowNamed (a window took the change key of its first keyed write),
// FootprintReproved, WindowClosed (with its reason), TargetChanged (a window closed for a new spec of
// its GitTarget), FootprintChecked and FootprintCheckSkipped (a commit checked
// against its window's footprint, with its hash, or not, its proof being of another tree), and
// SingleWindowFallback, which is about the worker rather than a window. They name diagnostics, not a
// journal.

const (
	decisionWindowOpened          = "WindowOpened"
	decisionWriteJoinedWindow     = "WriteJoinedWindow"
	decisionWindowNamed           = "WindowNamed"
	decisionFootprintReproved     = "FootprintReproved"
	decisionWindowClosed          = "WindowClosed"
	decisionTargetChanged         = "TargetChanged"
	decisionFootprintChecked      = "FootprintChecked"
	decisionFootprintCheckSkipped = "FootprintCheckSkipped"
	decisionSingleWindowFallback  = "SingleWindowFallback"
)

// admitWrite closes every open window the write cannot be admitted beside, and returns the window the
// write joins, or nil when it opens one, with the footprint that window then takes: nil for a window
// that has never had company. The window it would join is one of them when the write may not join it:
// another key, another message, or one person too many; and so is the window its author is in when the
// write takes them into another person's (closeBeforeJoining). A write that opens a window in a
// GitTarget that collects one window at a time closes that GitTarget's open window first
// (closeForSerial). The destination is decided once, here: a refused join is not looked up again.
func (l *branchWorkerEventLoop) admitWrite(event Event) (*openWindow, *footprint) {
	destination, proven := l.admitBeside(event)
	if destination == nil {
		l.closeForSerial(event)
	}
	return destination, proven
}

// admitBeside is admitWrite before the GitTarget's concurrency: it closes every window the write
// cannot sit beside, and returns the window it joins and that window's footprint.
func (l *branchWorkerEventLoop) admitBeside(event Event) (*openWindow, *footprint) {
	if len(l.windows.others(l.windows.forWrite(event))) == 0 {
		destination := l.closeBeforeJoining(event)
		return destination, l.extendedFootprint(destination, event)
	}
	if l.singleWindow {
		for _, other := range l.windows.others(l.windows.forWrite(event)) {
			l.closeBeforeWrite(other, event, windowFinalizeReasonSingleWindow, "the worker holds one window at a time")
		}
		destination := l.closeBeforeJoining(event)
		return destination, l.extendedFootprint(destination, event)
	}

	// Every proof first, while the checkout still holds every decided write: closing a window below
	// decides another. Closing the window of another message before the proof made the write's
	// footprint unknown, and closed every other author's window as unproven.
	write := l.proveEvents(event.GitTargetName, event.GitTargetNamespace, []Event{event})
	l.reproveOpenWindows()
	l.closeConflictingWindows()
	destination := l.closeBeforeJoining(event)

	for _, other := range l.windows.others(destination) {
		if reason, overlap := overlapCloseReason(*other.footprint, write); overlap {
			l.closeBeforeWrite(other, event, reason,
				"the write's footprint "+write.String()+" overlaps the window's "+other.footprint.String())
		}
	}
	if destination == nil {
		return nil, &write
	}
	joined := destination.footprint.union(write)
	return destination, &joined
}

// extendedFootprint is the footprint own takes with the write, while no other window is open: a
// window once proven keeps covering every write it collects, so its commit can be checked. A window
// never proven, and a new one, stay unproven.
func (l *branchWorkerEventLoop) extendedFootprint(own *openWindow, event Event) *footprint {
	if own == nil || own.footprint == nil {
		return nil
	}
	write := l.proveEvents(event.GitTargetName, event.GitTargetNamespace, []Event{event})
	if own.footprint.revision != write.revision {
		l.reprove(own, write.revision)
	}
	joined := own.footprint.union(write)
	return &joined
}

// reproveOpenWindows proves every open window again whose footprint is not proven against its
// GitTarget's current revision: the checkout, and the GitTarget's current spec.
func (l *branchWorkerEventLoop) reproveOpenWindows() { l.reproveWindows(l.windows.all()) }

// reproveWindows proves each of windows again whose footprint is not proven against its GitTarget's
// current revision.
func (l *branchWorkerEventLoop) reproveWindows(windows []*openWindow) {
	for _, window := range windows {
		rev, ok := l.currentRevision(window.GitTarget, window.GitTargetNamespace)
		if window.footprint != nil && ok && window.footprint.revision == rev {
			continue
		}
		l.reprove(window, rev)
	}
}

// closeWindowsBeforeResync closes, oldest first, the open windows a resync of the GitTarget must land
// after, with resync_before_apply: every window of the GitTarget, whatever its author or change key,
// and every window of another GitTarget the proofs cannot keep apart from the resync's whole folder
// (windowsApartFromResync). When nothing can be proven, that is every window of the branch.
func (l *branchWorkerEventLoop) closeWindowsBeforeResync(name, namespace string) {
	apart := l.windowsApartFromResync(name, namespace)
	if len(apart) > 0 {
		l.w.Log.Info("A resync leaves the windows of other GitTargets its folder is proven apart from open",
			"branch", l.w.Branch,
			"gitTarget", namespace+"/"+name,
			"openBeside", len(apart))
	}
	for _, window := range l.windows.all() {
		if !apart[window] {
			l.finalizeWindow(window, windowFinalizeReasonResyncBeforeApply)
		}
	}
}

// windowsApartFromResync returns the open windows of other GitTargets that a resync of the GitTarget
// cannot reach, in either direction. A resync may change any file of its folder, so it is the
// folder's unknown footprint; it reaches a window that may change a file of the folder, and a window
// that reads one, which an overlay over the folder does: its footprint is unknown everywhere. A
// resync whose folder reads files outside spec.path, or whose GitTarget cannot be resolved or
// scanned, reaches everything. Every proof is made, against the current revision, before any window
// closes, as at admission. Nothing is kept apart while the worker holds one window at a time, or
// while the checkout is not the tree the resync is planned on: no proof is current then.
func (l *branchWorkerEventLoop) windowsApartFromResync(name, namespace string) map[*openWindow]bool {
	var others []*openWindow
	for _, window := range l.windows.all() {
		if window.GitTarget != name || window.GitTargetNamespace != namespace {
			others = append(others, window)
		}
	}
	if len(others) == 0 || l.singleWindow || !l.checkoutCurrent() || l.w.worktreeDirty() {
		return nil
	}
	rev, ok := l.currentRevision(name, namespace)
	if !ok {
		return nil
	}
	ix := l.footprintIndexFor(itypes.NewResourceReference(name, namespace), rev, nil)
	if ix.everywhere {
		return nil
	}
	resync := unknownIn(ix.base, "a resync of the folder", rev)
	l.reproveWindows(others)
	apart := map[*openWindow]bool{}
	for _, window := range others {
		if window.footprint != nil && !resync.overlaps(*window.footprint) {
			apart[window] = true
		}
	}
	return apart
}

// reprove proves window's footprint again, from every write it holds.
func (l *branchWorkerEventLoop) reprove(window *openWindow, rev footprintRevision) {
	proven := l.proveWindow(window)
	window.footprint = &proven
	l.w.Log.Info("Commit window footprint proven against a new revision",
		"window", window.seq,
		"branch", l.w.Branch,
		"revision", rev.String(),
		"footprint", proven.String(),
		"decision", decisionFootprintReproved)
}

// closeConflictingWindows closes, oldest first, every open window whose footprint overlaps another
// open window's, once more than one is open. A window that shares a proven path with another closes
// with path_conflict; one that overlaps only because a footprint is no longer proven closes with
// unproven_footprint.
func (l *branchWorkerEventLoop) closeConflictingWindows() {
	open := l.windows.all()
	if len(open) <= 1 {
		return
	}
	involved := map[*openWindow]windowFinalizeReason{}
	for i, a := range open {
		for _, b := range open[i+1:] {
			if reason, overlap := overlapCloseReason(*a.footprint, *b.footprint); overlap {
				involved[a] = strongerOverlapReason(involved[a], reason)
				involved[b] = strongerOverlapReason(involved[b], reason)
			}
		}
	}
	for _, window := range open {
		reason, ok := involved[window]
		if !ok {
			continue
		}
		l.w.Log.Info("Commit window footprint overlaps another open window's; finalizing it",
			"window", window.seq,
			"branch", l.w.Branch,
			"windowAuthor", window.Author,
			"footprint", window.footprint.String(),
			"reason", string(reason))
		l.finalizeWindow(window, reason)
	}
}

// overlapCloseReason says whether two footprints overlap, and the close reason that gives: path_conflict
// when both are proven and share a path, unproven_footprint when either is unknown.
func overlapCloseReason(a, b footprint) (windowFinalizeReason, bool) {
	if !a.overlaps(b) {
		return "", false
	}
	if a.known() && b.known() {
		return windowFinalizeReasonPathConflict, true
	}
	return windowFinalizeReasonUnprovenFootprint, true
}

// strongerOverlapReason is the reason a window overlapping several others closes with: path_conflict
// once any of them shares a proven path with it.
func strongerOverlapReason(current, next windowFinalizeReason) windowFinalizeReason {
	if current == windowFinalizeReasonPathConflict {
		return current
	}
	return next
}

// closeBeforeWrite closes a window the write cannot be admitted beside.
func (l *branchWorkerEventLoop) closeBeforeWrite(
	window *openWindow, event Event, reason windowFinalizeReason, why string,
) {
	if !l.windows.isOpen(window) {
		return
	}
	// The identities and why make an unexpected split diagnosable. The common cause used to be an
	// incoming event whose author is empty (an unattributed update, e.g. a /status change that
	// carries no audit fact) arriving against a non-empty window author.
	l.w.Log.Info("A write cannot be admitted beside an open commit window; finalizing it first",
		"window", window.seq,
		"branch", l.w.Branch,
		"reason", string(reason),
		"why", why,
		"windowAuthor", window.Author,
		"eventAuthor", event.UserInfo.Username,
		"operation", event.Operation,
		"resource", event.Identifier.String(),
		"eventTarget", event.GitTargetNamespace+"/"+event.GitTargetName)
	l.finalizeWindow(window, reason)
}

// fallBackToSingleWindow is the answer to a commit refused for changing a file outside its window's
// footprint: the footprint rules are wrong somewhere, so the worker stops trusting them and holds one
// window at a time for the rest of its life, and a resync of the GitTarget brings Git back to the
// cluster whatever order the windows closed in. The windows those rules admitted side by side close
// now, oldest first, all but the newest, as the next write of another author would close them.
func (l *branchWorkerEventLoop) fallBackToSingleWindow(pendingWrite PendingWrite, violation *footprintViolationError) {
	name, namespace := pendingWrite.windowTarget()
	l.singleWindow = true
	l.w.Log.Error(violation, "A commit would change files outside its window's footprint; refused it, holding one "+
		"commit window at a time from now on, and asking for a resync of the GitTarget",
		"branch", l.w.Branch,
		"gitTarget", namespace+"/"+name,
		"outside", violation.outside,
		"footprint", violation.footprint.String(),
		"decision", decisionSingleWindowFallback)
	open := l.windows.all()
	for _, window := range open[:max(len(open)-1, 0)] {
		l.finalizeWindow(window, windowFinalizeReasonFootprintFallback)
	}
	if l.w.resyncRecheck != nil {
		l.w.resyncRecheck(itypes.NewResourceReference(name, namespace))
	}
}
