// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"

	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The write gates are the two reasons a GitTarget may not be written at all: spec.suspend, and a
// render-fidelity gate that has not established render-vs-live for it. They are rules about the
// TARGET, and every path that decides a CommitRequest's outcome asks targetWriteRefusal before it
// reports one, so a save on a target that refuses writes fails with the reason instead of resolving
// Ready=True with nothing written. That holds whichever path ends the request and whatever its
// whenNothingToCommit says:
//
//   - a request no window reached (expireWaitingCommitRequests, before the empty commit it may make);
//   - that empty commit itself (buildEmptyCommitWrite);
//   - a window a request is attached to (finalizeWindow before it builds the write,
//     and gateBuiltWindow after, right before the commit). The render-fidelity gate is asked per
//     collection there: a collection of the window's events closed at either look stops the whole
//     window (windowWriteRefusal). The request is asked of the whole target (saveHeldBack): a
//     collection still pending, or an edit still held, fails only the request, and the window still
//     commits, as suspension fails only the request and the write still runs so the target's scan
//     stays fresh.
//
// A WindowMismatch is not asked: that request was refused by another author's window, which is
// what it reports. Neither is a request whose write is already decided. The gates are read when the
// write is decided (the window closes), which is normally when it is committed, as
// ResolvedTargetMetadata.Suspend already defined for suspension. A write decided before a gate
// closed is still committed and pushed, even when an unreachable remote delays its commit: reading
// the gates later would strand it in the worker, to resurface out of order when the gate opens.
//
// They are deliberately not the checkout's state (baseTrusted, checkoutApplied). That says whether
// the worker can commit on its checkout; these say whether the target may be written at all, and
// no reset or replay changes the answer.

var (
	// errTargetSuspended is a request's failure on a suspended GitTarget, which writes nothing.
	errTargetSuspended = errors.New("the GitTarget is suspended")
	// errRenderFidelityClosed is a request's failure while the GitTarget's render-vs-live check has
	// not passed. The gate holds the target's live writes until it opens, or drops them on a
	// divergence, so the save cannot know in time what it would have contained.
	errRenderFidelityClosed = errors.New(
		"the GitTarget's render fidelity is not established, so its writes are held back")
	// errNamespaceNotWatched is a request's failure when edits of its window are of a namespace the
	// GitTarget's WatchRules stopped watching while the window was open, so they are not written.
	errNamespaceNotWatched = errors.New(
		"the GitTarget's WatchRules no longer watch the namespace of these edits, so they are not written")
)

// targetWriteRefusal returns why a target may not be written, or nil when it may. suspended is
// the caller's reading of spec.suspend: the value captured with a planned write, or the live one
// for a request no write has planned.
func (w *BranchWorker) targetWriteRefusal(name, namespace string, suspended bool) error {
	if suspended {
		return errTargetSuspended
	}
	if !w.normalWritesAllowed(name, namespace) {
		return errRenderFidelityClosed
	}
	return nil
}

// requestWriteRefusal is targetWriteRefusal for a request no write has planned yet, reading
// spec.suspend from the live GitTarget. Only evidence refuses: a target that cannot be read is
// left to the path that writes, which fails on it, and a request that writes nothing (Resolve)
// keeps its answer.
func (w *BranchWorker) requestWriteRefusal(ctx context.Context, pcr *pendingCommitRequest) error {
	suspended := false
	if target, err := w.getGitTarget(ctx, pcr.gitTargetName, pcr.gitTargetNamespace); err == nil {
		suspended = target.Spec.Suspend
	}
	return w.targetWriteRefusal(pcr.gitTargetName, pcr.gitTargetNamespace, suspended)
}

// windowWriteRefusal returns why the render-fidelity gate refuses a window now, or nil. It is
// refused when a collection one of its events came from is closed: restarted, or a divergence found
// anywhere, since the event was admitted. A window of no events is judged on the whole target.
func (l *branchWorkerEventLoop) windowWriteRefusal(window *openWindow) error {
	target := itypes.NewResourceReference(window.GitTarget, window.GitTargetNamespace)
	events := window.orderedEvents()
	if len(events) == 0 {
		events = []Event{{}}
	}
	seen := make(map[itypes.CollectionKey]bool, 1)
	for _, event := range events {
		if seen[event.SourceCollection] {
			continue
		}
		seen[event.SourceCollection] = true
		if _, closed := l.w.collectionClosed(target, event.SourceCollection); closed {
			return errRenderFidelityClosed
		}
	}
	return nil
}

// leaveOutUnwatchedNamespaces takes the events the target's namespace policy does not admit out of a
// built write, and reports whether there were any. The policy is read when the write is built, and the
// events were admitted before: in between, a WatchRule can have been pointed at another namespace. The
// GitTarget's snapshots are asked for again, in case the rule is pointed back before its streams move.
func (l *branchWorkerEventLoop) leaveOutUnwatchedNamespaces(pendingWrite *PendingWrite) bool {
	target := pendingWrite.Target()
	kept := make([]Event, 0, len(pendingWrite.Events))
	for _, event := range pendingWrite.Events {
		if target.Namespaces.admits(event.Identifier.Namespace) {
			kept = append(kept, event)
			continue
		}
		l.recordWriteDropped(writeDropNamespaceNotWatched)
	}
	left := len(pendingWrite.Events) - len(kept)
	if left == 0 {
		return false
	}
	l.w.Log.Info("Not writing edits of a namespace the GitTarget's WatchRules no longer watch",
		"gitTarget", target.Namespace+"/"+target.Name, "events", left, "kept", len(kept),
		"watched", target.Namespaces.declaredNamespace())
	pendingWrite.Events, pendingWrite.ByteSize = kept, l.w.estimateEventsSize(kept)
	l.rerequestSnapshot(itypes.NewResourceReference(target.Name, target.Namespace))
	return true
}

// saveHeldBack returns why a save of a target cannot report success yet, or nil. A live edit waits
// for its own collection only, so a window can commit while another collection is pending; but a
// save says that it holds every edit its author made, and an edit of a pending collection may be
// held here, or not yet delivered by its stream. So a save waits for the whole target: every
// collection measured clean, and nothing held.
func (l *branchWorkerEventLoop) saveHeldBack(target itypes.ResourceReference) error {
	if _, closed := l.w.renderFidelityClosed(target.Name, target.Namespace); closed || l.held[target] != nil {
		return errRenderFidelityClosed
	}
	return nil
}
