// SPDX-License-Identifier: Apache-2.0

package git

import (
	"slices"
	"time"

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

// AppliedWrites is what an apply did, as the applier says: the versions it made, the uids of the objects it deleted,
// the objects where an edit won from the push, and what Git and the cluster agree on since.
type AppliedWrites struct {
	Written []protocol.Write
	Deleted []string
	Kept    []protocol.Kept
	Agreed  []protocol.Agreed
}

// reportedWrites is what one applier said it wrote, and the live events held while it applies. The loop's alone.
type reportedWrites struct {
	// holding says an apply runs, and held are the events and snapshots that came meanwhile, in order.
	holding bool
	held    []heldEvent
	// written are the listed versions whose event has not arrived, by uid and resourceVersion.
	written map[string]map[string]bool
	// deleted are the listed deletions whose event has not arrived, by uid. Every version of such an object is
	// the applier's: a finalizer that is removed makes another one.
	deleted map[string]bool
	// applied is the commit the cluster was made of last, nil when no apply succeeded (applier_push.go).
	applied *appliedTree
	// awaited are the encrypted objects the last apply wrote a push to beside an edit that waits, by uid, with the
	// version it wrote: the commit of the edit has to write that one (writeLatest). awaitUntil is how long it waits.
	awaited    map[string]string
	awaitUntil time.Time
}

// heldEvent is a live event that is held while an apply runs, or a snapshot that came between such events. It is not
// looked at before them: it holds what several people edited, and the events say whose each edit is.
type heldEvent struct {
	Event

	snapshot *ResyncRequest
}

// awaitWrites is how long a push waits for the event of an encrypted object. An event can wait for its audit fact, and
// one that was lost with its watch never comes.
const awaitWrites = 10 * time.Second

// awaits reports whether the event of an encrypted object has not come that the next commit has to write.
func (r *reportedWrites) awaits(now time.Time) bool {
	if r == nil || !now.Before(r.awaitUntil) {
		return false
	}
	for uid, version := range r.awaited {
		if r.written[uid][version] {
			return true
		}
	}
	return false
}

// lists reports whether the applier listed the version an event carries.
func (r *reportedWrites) lists(event Event) bool {
	return r.deleted[event.UID] || r.written[event.UID][event.ResourceVersion]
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
	listed := r.lists(event)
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
		state.reports.held = append(state.reports.held, heldEvent{Event: event})
		return true
	case state.reports.wrote(event):
		l.notMirrored(event)
		return true
	}
	return false
}

// notMirrored records a live event as the applier's write.
func (l *branchWorkerEventLoop) notMirrored(event Event) {
	l.w.Log.V(1).Info("Not mirrored: the applier wrote it", "branch", l.w.Branch,
		"object", event.Identifier.String(), "author", event.UserInfo.Username)
	l.applied(event)
}

// takeAnswer takes what an apply that ended wrote, and decides the events held meanwhile.
func (l *branchWorkerEventLoop) takeAnswer(state *applierState, res ApplyResult) {
	if state.reports != nil {
		state.reports.add(res.Wrote)
		l.takeAgreed(state, state.inflight, res.Wrote)
		state.reports.awaited = l.awaitedOf(state, res.Wrote)
		state.reports.awaitUntil = time.Now().Add(awaitWrites)
		l.decideHeld(state)
	}
}

// decideHeld ends the hold of an applier's events, and decides each, in the order they came: the applier's
// write is not mirrored, and an edit reaches the commit window, as it would have when it came.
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
		case event.snapshot != nil:
			l.noteFollowed(event.snapshot, false)
		case state.reports.wrote(event.Event):
			l.notMirrored(event.Event)
		case !l.notAnEdit(event.Event):
			l.mirrorEdit(event.Event)
		}
	}
	l.registerWaitingSaves()
}

// notAnEdit records and drops an event of a folder that folder-apply applies that is no edit: another applier on the
// branch wrote it, or it only changed what Git never holds.
func (l *branchWorkerEventLoop) notAnEdit(event Event) bool {
	switch {
	case len(l.writersOf(event)) > 0:
		l.notMirrored(event)
	case event.VersionOnly:
		l.edited(event)
	default:
		return false
	}
	return true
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
