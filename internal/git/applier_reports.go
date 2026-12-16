// SPDX-License-Identifier: Apache-2.0

package git

import (
	"slices"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// An applier that says what it wrote (docs/future/folder-apply-plan.md, "Telling the applier's writes from
// edits"): the answer of a FolderApplier lists the (uid, resourceVersion) of every write an apply made. Its
// writes are then told from edits by that list. Audit names who made an edit, and is required as for any
// applier (audit_required.go).
//
// The answer comes when the apply has ended, and the watch can be faster. So while an apply runs, the live
// events of the folders it applies are held, and decided once the answer is in: one that is listed is the
// applier's, and every other one is an edit. Nothing is pushed while an apply runs (apply_hold.go), so an
// edit that is held is mirrored no later than it would be anyway. Nothing is held after that.

// AppliedWrites is what an apply wrote, as the applier says: the versions it made, and the uids of the objects
// it deleted.
type AppliedWrites struct {
	Written []protocol.Write
	Deleted []string
}

// reportedWrites is what one applier said it wrote, and the live events held while it applies. The loop's alone.
type reportedWrites struct {
	// holding says an apply runs, and held are the events that came meanwhile, in order.
	holding bool
	held    []Event
	// written are the listed versions whose event has not arrived, by uid and resourceVersion.
	written map[string]map[string]bool
	// deleted are the listed deletions whose event has not arrived, by uid. Every version of such an object is
	// the applier's: a finalizer that is removed makes another one.
	deleted map[string]bool
}

// add takes what an apply wrote.
func (r *reportedWrites) add(wrote AppliedWrites) {
	if r.written == nil {
		r.written, r.deleted = map[string]map[string]bool{}, map[string]bool{}
	}
	for _, w := range wrote.Written {
		if r.written[w.UID] == nil {
			r.written[w.UID] = map[string]bool{}
		}
		r.written[w.UID][w.Version] = true
	}
	for _, uid := range wrote.Deleted {
		r.deleted[uid] = true
	}
}

// wrote reports whether an event is of a write the applier listed, which it then forgets.
func (r *reportedWrites) wrote(event Event) bool {
	uid := event.UID
	gone := event.Operation == string(itypes.OperationDelete)
	listed := r.deleted[uid] || r.written[uid][event.ResourceVersion]
	switch {
	case gone: // the last event of the object
		delete(r.deleted, uid)
		delete(r.written, uid)
	case listed && !r.deleted[uid]:
		delete(r.written[uid], event.ResourceVersion)
		if len(r.written[uid]) == 0 {
			delete(r.written, uid)
		}
	}
	return listed
}

// ReportsWrites reports whether an applier of kind says what it wrote. Its writes are told from edits by that,
// so nobody has to be named that it writes as.
func ReportsWrites(kind string) bool {
	return kind == v1alpha3.ApplierKindFolderApplier
}

// reportingApplierOf is the applier that says what it wrote and applies the GitTarget a live event is for, in its
// cluster; nil when there is none.
func (l *branchWorkerEventLoop) reportingApplierOf(event Event) *applierState {
	for _, ref := range l.sortedAppliers() {
		state := l.appliers[ref]
		if state.reports != nil && state.covers(event) && state.appliesIn(event.SourceCluster) {
			return state
		}
	}
	return nil
}

// holdsEvents reports whether the live events of the applier's folders are held, since an apply runs.
func (s *applierState) holdsEvents() bool { return s.reports != nil && s.reports.holding }

// takeReported takes a live event that is no edit, or may not be one: it is held while an apply runs, and dropped
// when the applier listed it. It reports whether it took the event.
func (l *branchWorkerEventLoop) takeReported(event Event) bool {
	state := l.reportingApplierOf(event)
	switch {
	case state == nil:
		return false
	case state.holdsEvents():
		state.reports.held = append(state.reports.held, event)
		return true
	case state.reports.wrote(event):
		l.applierWrote(event, []*applierState{state})
		return true
	}
	return false
}

// takeAnswer takes what an apply that ended wrote, and decides the events held meanwhile.
func (l *branchWorkerEventLoop) takeAnswer(state *applierState, res ApplyResult) {
	if state.reports != nil {
		state.reports.add(res.Wrote)
		l.decideHeld(state)
	}
}

// decideHeld ends the hold of an applier's events, and decides each, in the order they came: the applier's
// write is not mirrored, and asks for a Repair when it wrote over an open edit; an edit reaches the commit
// window, as it would have when it came.
func (l *branchWorkerEventLoop) decideHeld(state *applierState) {
	if !state.holdsEvents() {
		return
	}
	held := state.reports.held
	state.reports.holding, state.reports.held = false, nil
	if len(held) > 0 || len(l.savesWaiting) > 0 {
		l.w.wakeApplier() // what is decided here is carried on with from the start of a wake
	}
	for _, event := range held {
		switch {
		case state.reports.wrote(event):
			l.applierWrote(event, []*applierState{state})
		case !l.decideAuthor(event, l.writersOf(event)):
			l.mirrorEdit(event)
		}
	}
	l.registerWaitingSaves()
}

// mirrorEdit has a live event that is known to be an edit reach the commit window.
func (l *branchWorkerEventLoop) mirrorEdit(event Event) {
	if event.Operation == string(itypes.OperationCreate) {
		l.noteCreated(event)
	}
	l.w.liveEdits.Add(1)
	l.appendLiveEvent(event)
}

// relistReports forgets what the appliers of a resync's GitTarget said they wrote of the objects its snapshot
// lists: the snapshot stands for their events. Called only for a snapshot the worker decides: one taken across an
// apply is discarded before (apply_epoch.go). An object that is gone keeps its entry, which no later version can
// match.
func (l *branchWorkerEventLoop) relistReports(req *ResyncRequest) {
	for _, state := range l.appliers {
		if state.reports == nil || !slices.ContainsFunc(state.targets, func(target branchTarget) bool {
			return target.ref.Name == req.GitTargetName && target.ref.Namespace == req.GitTargetNamespace
		}) {
			continue
		}
		for _, desired := range req.Desired {
			delete(state.reports.written, desired.UID)
		}
	}
}
