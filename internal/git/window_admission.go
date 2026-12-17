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
// open beside it while neither depends on the other in the dependency graph (window_touch.go): a
// window closes for another write only when one of them reaches what the other touches. Otherwise the
// windows it cannot sit beside close first, oldest first, so their commits land before its own:
//
//   - every other window, with close reason single_window, once the worker fell back to one window;
//   - the windows that change what the write changes, with close reason path_conflict;
//   - the windows whose change reaches what the write touches, or that the write's change reaches,
//     with close reason reaches, the log naming the chain;
//   - the windows the graph cannot tell apart from the write, with close reason reach_unknown: a
//     reach that meets a gap, a GitTarget that cannot be read.
//
// Before a write is admitted beside others, every open window is planned again over the current view
// once the view has moved (WindowReplanned), its GitTarget's current spec included; windows that now
// depend on each other close first. Admission never closes a window for a spec change of its
// GitTarget: that change is an event of its own, and closes every window of the GitTarget opened
// under the old spec (target_change.go).
//
// The decisions have names in the log lines, and the reference model reads them: WindowOpened,
// WriteJoinedWindow, WindowNamed (a window took the change key of its first keyed write),
// WindowReplanned, WindowClosed (with its reason), TargetChanged (a window closed for a new spec of
// its GitTarget), CommitPlanChecked and CommitPlanCheckSkipped (a commit checked against its window's
// plan, with its hash, or not, its plan being of another tree), and SingleWindowFallback, which is
// about the worker rather than a window. They name diagnostics, not a journal.

const (
	decisionWindowOpened           = "WindowOpened"
	decisionWriteJoinedWindow      = "WriteJoinedWindow"
	decisionWindowNamed            = "WindowNamed"
	decisionWindowReplanned        = "WindowReplanned"
	decisionWindowClosed           = "WindowClosed"
	decisionTargetChanged          = "TargetChanged"
	decisionCommitPlanChecked      = "CommitPlanChecked"
	decisionCommitPlanCheckSkipped = "CommitPlanCheckSkipped"
	decisionSingleWindowFallback   = "SingleWindowFallback"
)

// admitWrite closes every open window the write cannot be admitted beside, and returns the window the
// write joins, or nil when it opens one, with what that window then touches: nil for a window that
// has no company. The window it would join is one of them when the write may not join it: another
// key, another message, or one person too many; and so is the window its author is in when the write
// takes them into another person's (closeBeforeJoining). A write that opens a window in a GitTarget
// that collects one window at a time closes that GitTarget's open window first (closeForSerial). The
// destination is decided once, here: a refused join is not looked up again.
func (l *branchWorkerEventLoop) admitWrite(event Event) (*openWindow, *touch) {
	destination, touched := l.admitBeside(event)
	if destination == nil {
		l.closeForSerial(event)
	}
	return destination, touched
}

// admitBeside is admitWrite before the GitTarget's concurrency: it closes every window the write
// cannot sit beside, and returns the window it joins and what that window then touches.
func (l *branchWorkerEventLoop) admitBeside(event Event) (*openWindow, *touch) {
	if len(l.windows.others(l.windows.forWrite(event))) == 0 {
		// No company: nothing to plan. A window that had company plans again with this write the next
		// time it has company.
		return l.closeBeforeJoining(event), nil
	}
	if l.singleWindow {
		for _, other := range l.windows.others(l.windows.forWrite(event)) {
			l.closeBeforeWrite(other, event, windowFinalizeReasonSingleWindow, "the worker holds one window at a time")
		}
		return l.closeBeforeJoining(event), nil
	}

	// Every plan first, while the checkout still holds every decided write: closing a window below
	// decides another, and a plan made after it would be of a tree the checkout does not hold. The
	// write is planned alone, for a window it opens, and with each window it may join.
	write := l.touchOf(event.GitTargetName, event.GitTargetNamespace, []Event{event})
	joined := map[*openWindow]*touch{}
	for _, candidate := range []*openWindow{l.windows.forWrite(event), l.windows.ownWindow(event)} {
		if candidate != nil && joined[candidate] == nil {
			joined[candidate] = l.touchOf(candidate.GitTarget, candidate.GitTargetNamespace,
				eventsWith(candidate, event, l.w.contentWriter))
		}
	}
	l.replanOpenWindows()
	l.closeDependentWindows()
	destination := l.closeBeforeJoining(event)

	touched := write
	if destination != nil {
		touched = joined[destination]
	}
	for _, other := range l.windows.others(destination) {
		if dep, ok := dependenceOf(other.touch, touched); ok {
			l.closeBeforeWrite(other, event, dep.reason, dep.why)
		}
	}
	return destination, touched
}

// eventsWith is the window's events once it holds event too: the window keeps one event per path,
// the latest, where the path was first written (openWindow.add).
func eventsWith(window *openWindow, event Event, writer eventContentWriter) []Event {
	key := windowPathKey(event, writer)
	events := make([]Event, 0, len(window.pathOrder)+1)
	replaced := false
	for _, k := range window.pathOrder {
		if k == key {
			events = append(events, foldEdits(window.pathToEvent[k], event))
			replaced = true
			continue
		}
		events = append(events, window.pathToEvent[k])
	}
	if !replaced {
		events = append(events, event)
	}
	return events
}

// replanOpenWindows plans every open window again whose touch is not of the current revision: the
// checkout, and its GitTarget's current spec.
func (l *branchWorkerEventLoop) replanOpenWindows() { l.replanWindows(l.windows.all()) }

// replanWindows plans each of windows again whose touch is not of its GitTarget's current revision.
func (l *branchWorkerEventLoop) replanWindows(windows []*openWindow) {
	for _, window := range windows {
		rev, ok := l.currentRevision(window.GitTarget, window.GitTargetNamespace)
		if window.touch != nil && ok && window.touch.revision == rev {
			continue
		}
		window.touch = l.touchOf(window.GitTarget, window.GitTargetNamespace, window.orderedEvents())
		window.hadCompany = true
		l.w.Log.Info("Commit window planned against a new revision",
			"window", window.seq,
			"branch", l.w.Branch,
			"revision", rev.String(),
			"touch", window.touch.String(),
			"decision", decisionWindowReplanned)
	}
}

// closeWindowsBeforeResync closes, oldest first, the open windows a resync of the GitTarget must land
// after, with resync_before_apply: every window of the GitTarget, whatever its author or change key,
// and every window of another GitTarget that depends on the resync (windowsIndependentOfResync).
// When the graph cannot say, that is every window of the branch.
func (l *branchWorkerEventLoop) closeWindowsBeforeResync(name, namespace string) {
	apart := l.windowsIndependentOfResync(name, namespace)
	if len(apart) > 0 {
		l.w.Log.Info("A resync leaves the windows of other GitTargets it does not reach open",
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

// windowsIndependentOfResync returns the open windows of other GitTargets that a resync of the
// GitTarget does not depend on, in either direction. A resync may change any file of its folder, and
// renders through what the folder's builds read outside it (folderTouch): a window that reaches
// those, or that the folder's change reaches, depends on it. Every window is planned against the
// current revision before any closes, as at admission. Nothing is kept apart while the worker holds
// one window at a time, or while the checkout is not the tree the resync is planned on.
func (l *branchWorkerEventLoop) windowsIndependentOfResync(name, namespace string) map[*openWindow]bool {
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
	md, err := l.w.resolveTargetMetadata(l.w.ctx, name, namespace)
	if err != nil {
		return nil
	}
	view, err := l.w.currentView()
	if err != nil {
		return nil
	}
	resync := folderTouch(view, md, rev, "a resync of the folder", true)
	l.replanWindows(others)
	apart := map[*openWindow]bool{}
	for _, window := range others {
		if _, dependent := dependenceOf(window.touch, resync); !dependent {
			apart[window] = true
		}
	}
	return apart
}

// closeDependentWindows closes, oldest first, every open window that depends on another open window,
// once more than one is open. The reason is the strongest of its dependences: path_conflict, then
// reaches, then reach_unknown.
func (l *branchWorkerEventLoop) closeDependentWindows() {
	open := l.windows.all()
	if len(open) <= 1 {
		return
	}
	involved := map[*openWindow]dependence{}
	for i, a := range open {
		for _, b := range open[i+1:] {
			if dep, ok := dependenceOf(a.touch, b.touch); ok {
				involved[a] = strongerDependence(involved[a], dep)
				involved[b] = strongerDependence(involved[b], dep)
			}
		}
	}
	for _, window := range open {
		dep, ok := involved[window]
		if !ok {
			continue
		}
		l.w.Log.Info("Commit window depends on another open window; finalizing it",
			"window", window.seq,
			"branch", l.w.Branch,
			"windowAuthor", window.Author,
			"touch", window.touch.String(),
			"reason", string(dep.reason),
			"why", dep.why)
		l.finalizeWindow(window, dep.reason)
	}
}

// strongerDependence is the dependence a window depending on several others closes with: the one
// that names the most precise cause, path_conflict, then reaches, then reach_unknown.
func strongerDependence(current, next dependence) dependence {
	for _, reason := range []windowFinalizeReason{
		windowFinalizeReasonPathConflict, windowFinalizeReasonReaches, windowFinalizeReasonReachUnknown,
	} {
		if current.reason == reason {
			return current
		}
		if next.reason == reason {
			return next
		}
	}
	return current
}

// closeBeforeWrite closes a window the write cannot be admitted beside.
func (l *branchWorkerEventLoop) closeBeforeWrite(
	window *openWindow, event Event, reason windowFinalizeReason, why string,
) {
	if !l.windows.isOpen(window) {
		return
	}
	// The identities and why make an unexpected split diagnosable: for a dependence, why names the
	// node both change, the chain from one change to what the other touches, or the gap.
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

// fallBackToSingleWindow is the answer to a commit refused for changing other files than its window's
// plan: the plan admission trusted is wrong somewhere, so the worker stops trusting it and holds one
// window at a time for the rest of its life, and a resync of the GitTarget brings Git back to the
// cluster whatever order the windows closed in. The windows admitted side by side close now, oldest
// first, all but the newest, as the next write of another author would close them.
func (l *branchWorkerEventLoop) fallBackToSingleWindow(pendingWrite PendingWrite, violation *planViolationError) {
	name, namespace := pendingWrite.windowTarget()
	l.singleWindow = true
	l.w.Log.Error(violation, "A commit would change other files than its window's plan; refused it, holding one "+
		"commit window at a time from now on, and asking for a resync of the GitTarget",
		"branch", l.w.Branch,
		"gitTarget", namespace+"/"+name,
		"unplanned", violation.unplanned,
		"missing", violation.missing,
		"decision", decisionSingleWindowFallback)
	open := l.windows.all()
	for _, window := range open[:max(len(open)-1, 0)] {
		l.finalizeWindow(window, windowFinalizeReasonPlanFallback)
	}
	if l.w.resyncRecheck != nil {
		l.w.resyncRecheck(itypes.NewResourceReference(name, namespace))
	}
}
