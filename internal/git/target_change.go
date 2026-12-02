// SPDX-License-Identifier: Apache-2.0

package git

import (
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// A GitTarget's spec change is an event on its branch worker's FIFO, like a write. The GitTarget
// reconcile sends one for every spec it has not sent before (NoteGitTargetSpec), before any of its
// gates can return, and the loop closes every open window of that GitTarget that opened under another
// spec, with target_changed, whether or not another window is open beside it. Writes queued before
// the change still join the closing window; writes after it open a window of their own.
//
// The change ends collection, nothing more. The closed window is committed like any other: under
// the GitTarget's configuration when its commit is planned, the new one, with its refusal and
// suspension rules. Nothing snapshots the configuration a window opened under, except its timers.
// Admission never asks about a GitTarget's generation: a write is admitted on overlap alone
// (window_admission.go).

// TargetChange tells a branch worker which spec of a GitTarget it serves is current.
type TargetChange struct {
	// Target is the GitTarget, with its UID: a GitTarget deleted and created again under the same
	// name is another GitTarget, and closes the old one's windows too.
	Target itypes.ResourceReference
	// Generation is the GitTarget's metadata.generation.
	Generation int64
}

// targetSpec names one spec of a GitTarget: the one a worker was last sent, or the one a window
// opened under.
type targetSpec struct {
	uid        string
	generation int64
}

// NoteGitTargetSpec queues a TargetChange for the GitTarget's spec when it is not the one last
// queued, and reports whether it queued one. The GitTarget reconcile calls it on every pass, so a
// change dropped on a full queue or a stopping worker is sent again by the next pass. The first spec a
// worker is sent is queued too: a window cannot be open before it, so it closes nothing.
func (w *BranchWorker) NoteGitTargetSpec(target itypes.ResourceReference, generation int64) bool {
	key := target.Namespace + "/" + target.Name
	spec := targetSpec{uid: target.UID, generation: generation}

	w.pendingResyncsMu.Lock()
	defer w.pendingResyncsMu.Unlock()
	if sent, ok := w.sentTargetSpecs[key]; ok && sent == spec {
		return false
	}
	if w.stoppingLocked() {
		w.recordQueueRefusal(queueRefusalTargetChange)
		return false
	}
	w.inflightItems.Add(1)
	// A target change closes windows, so a resync of the GitTarget queued before it must not take a
	// newer snapshot past it: see EnqueueAttach.
	w.markResyncTailForTargetLocked(target.Namespace, target.Name)
	select {
	case w.eventQueue <- WorkItem{TargetChange: &TargetChange{Target: target, Generation: generation}}:
		if w.sentTargetSpecs == nil {
			w.sentTargetSpecs = map[string]targetSpec{}
		}
		w.sentTargetSpecs[key] = spec
		return true
	default:
		w.releaseInflightItem()
		w.recordQueueRefusal(queueRefusalTargetChange)
		w.Log.V(1).Info("Event queue full, GitTarget spec change dropped; the next reconcile sends it again",
			"branch", w.Branch, "gitTarget", key, "generation", generation)
		return false
	}
}

// handleTargetChange closes, oldest first, every open window of the GitTarget that opened under
// another spec of it: an older generation, another UID, or a GitTarget that could not be read.
func (l *branchWorkerEventLoop) handleTargetChange(change *TargetChange) {
	for _, window := range l.windows.all() {
		if window.GitTarget != change.Target.Name || window.GitTargetNamespace != change.Target.Namespace {
			continue
		}
		if window.gitTargetUID == change.Target.UID && window.gitTargetGeneration >= change.Generation {
			continue
		}
		l.w.Log.Info("The window's GitTarget has a new spec; finalizing it",
			"window", window.seq,
			"branch", l.w.Branch,
			"windowAuthor", window.Author,
			"gitTarget", change.Target.Namespace+"/"+change.Target.Name,
			"windowGeneration", window.gitTargetGeneration,
			"generation", change.Generation,
			"decision", decisionTargetChanged)
		l.finalizeWindow(window, windowFinalizeReasonTargetChanged)
	}
}
