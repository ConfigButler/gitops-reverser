// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"

	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The write gates are the reasons a GitTarget may not be written at all: spec.suspend, and a
// WatchRule that stopped watching the namespace of edits waiting in a window. They are rules about the
// TARGET, and every path that decides a CommitRequest's outcome asks targetWriteRefusal before it
// reports one, so a save on a target that refuses writes fails with the reason instead of resolving
// Ready=True with nothing written. That holds whichever path ends the request and whatever its
// whenNothingToCommit says:
//
//   - a request no window reached (expireWaitingCommitRequests, before the empty commit it may make);
//   - that empty commit itself (buildEmptyCommitWrite);
//   - a window a request is attached to (gateBuiltWindow, right before the commit). Suspension fails
//     only the request, and the write still runs so the target's scan stays fresh.
//
// A WindowMismatch is not asked: that request was refused by another author's window, which is
// what it reports. Neither is a request whose write is already decided. Suspension is read when the
// write is decided (the window closes), which is normally when it is committed, as
// ResolvedTargetMetadata.Suspend defines. A write decided before the target was suspended is still
// committed and pushed, even when an unreachable remote delays its commit.
//
// They are deliberately not the checkout's state (baseTrusted, checkoutApplied). That says whether
// the worker can commit on its checkout; these say whether the target may be written at all, and
// no reset or replay changes the answer.

var (
	// errTargetSuspended is a request's failure on a suspended GitTarget, which writes nothing.
	errTargetSuspended = errors.New("the GitTarget is suspended")
	// errNamespaceNotWatched is a request's failure when edits of its window are of a namespace the
	// GitTarget's WatchRules stopped watching while the window was open, so they are not written.
	errNamespaceNotWatched = errors.New(
		"the GitTarget's WatchRules no longer watch the namespace of these edits, so they are not written")
)

// targetWriteRefusal returns why a target may not be written, or nil when it may. suspended is
// the caller's reading of spec.suspend: the value captured with a planned write, or the live one
// for a request no write has planned.
func targetWriteRefusal(suspended bool) error {
	if suspended {
		return errTargetSuspended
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
	return targetWriteRefusal(suspended)
}

// leaveOutUnwatchedNamespaces takes the events the target's namespace policy does not admit out of a
// built write, and reports whether there were any. The policy is read when the write is built, and the
// events were admitted before: in between, a WatchRule can have been pointed at another namespace. The
// GitTarget's snapshots are asked for again, in case the rule is pointed back before its streams move.
func (l *branchWorkerEventLoop) leaveOutUnwatchedNamespaces(pendingWrite *PendingWrite) bool {
	target := pendingWrite.Target()
	kept := make([]Event, 0, len(pendingWrite.Events))
	leftOut := map[versionKey]bool{}
	for _, event := range pendingWrite.Events {
		if target.Namespaces.admits(event.Identifier.Namespace) {
			kept = append(kept, event)
			continue
		}
		leftOut[versionKeyOf(event)] = true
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
	l.didNotReachGit(leftOut, l.decisions)
	l.rerequestSnapshot(itypes.NewResourceReference(target.Name, target.Namespace))
	return true
}
