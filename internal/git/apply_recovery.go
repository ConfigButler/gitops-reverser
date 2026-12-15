// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"time"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// Restart recovery (docs/design/apply-trigger.md, "Restart recovery"). The worker's attempts live
// in memory, and the applier claim's status.operation is their durable record: the worker writes it
// before an apply can start (ApplyRequest.Record). So a process that starts reads it back, before
// its first live event is mirrored:
//
//   - An operation that has not completed is followed to its end, by its recorded tokens, exactly as
//     if this process had sent it: the apply may still be running, or
//     the Kustomization may have been left resumed, and the follow suspends it again.
//   - repairPending is restored.
//
// The applier claim's reconciler records an apply somebody else started (`flux resume`) the same way, as
// an operation with no request token. The worker follows such a record whenever it lists one, not
// only on start.
//
// The first observation of the branch is still a baseline that leaves a CatchUp pending: a
// recovered operation decides nothing about which reasons are pending, and asks the applier for
// nothing.

// followRecordedOperations reads the applier claims' recorded status on every pass, and follows what it
// finds. Every pass, and not only while the branch has appliers: a GitTarget naming an applier claim for
// the first time is seen here, and gets its first apply (syncAppliers). The listing is cached. A
// listing that fails is tried again on the applier timer (listRetryAt), as takeReasons' is.
func (l *branchWorkerEventLoop) followRecordedOperations() {
	w := l.w
	if w.applyRequester == nil {
		return
	}
	targets, err := w.appliersOnBranch(w.ctx)
	if err != nil {
		w.Log.Error(err, "Cannot read the applier claims' recorded operations; retrying", "branch", w.Branch)
		l.listRetryAt = time.Now().Add(applierRetryInterval)
		l.resetApplierTimer(applierRetryInterval)
		return
	}
	l.listRetryAt = time.Time{}
	l.syncAppliers(targets)
	for _, ref := range l.sortedAppliers() {
		l.followRecordedFor(l.appliers[ref])
	}
}

// followRecordedFor follows what one applier's applier claim records: anything in flight, and the
// pending repair, the first time this process lists it; afterwards only an apply started elsewhere.
func (l *branchWorkerEventLoop) followRecordedFor(state *applierState) {
	recorded, repairPending := recordedStatus(state)
	inFlight := recorded != nil && !recorded.Phase.Completed() && state.inflight == nil
	if !state.recovered {
		state.recovered = true
		state.repair = state.repair || repairPending
		if inFlight {
			l.followRecorded(state, recorded)
		}
		return
	}
	if inFlight && recorded.Token == "" && recorded.SuspendToken != state.followedSuspend {
		l.followRecorded(state, recorded)
	}
}

// recordedStatus is the operation and repairPending recorded on an applier's applier claim, as listed with
// any GitTarget naming it: they all name the same applier claim.
func recordedStatus(state *applierState) (*v1alpha3.ApplyOperation, bool) {
	for _, target := range state.targets {
		return target.recorded, target.repairPending
	}
	return nil, false
}

// followRecorded hands the requester an attempt that follows a recorded operation instead of asking
// for one. The attempt carries no pending reason and holds no edit, so whatever it ends with, nothing
// is given back and nothing is closed.
func (l *branchWorkerEventLoop) followRecorded(state *applierState, recorded *v1alpha3.ApplyOperation) {
	w := l.w
	l.nextApplyID++
	w.raiseApplyEpoch()
	abandoned, abandon := context.WithCancel(w.ctx)
	attempt := &inflightAttempt{
		id: l.nextApplyID, abandon: abandon, recovered: true,
		previous: state.operation, previousID: state.operationID,
	}
	state.inflight, state.lastTurn = attempt, attempt.id
	state.followedSuspend = recorded.SuspendToken
	state.operation, state.operationID = recorded.DeepCopy(), attempt.id

	targets := make([]ApplyTarget, 0, len(state.targets))
	for _, target := range state.targets {
		targets = append(targets, ApplyTarget{Ref: target.ref, UID: target.uid, Reason: recorded.Reason})
	}
	// Nothing is pushed while it runs, as for an apply this worker asked for (apply_hold.go).
	l.startHold([]uint64{attempt.id}, recorded.Commit, time.Now())
	l.resumeReport(state, recorded)
	w.Log.Info("Following an apply recorded on the applier claim",
		"branch", w.Branch, "applier", state.ref.String(), "phase", string(recorded.Phase),
		"reason", string(recorded.Reason), "commit", recorded.Commit, "startedElsewhere", recorded.Token == "")
	w.applyRequester.RequestApply(ApplyRequest{
		ID:        attempt.id,
		Branch:    w.branchKey(),
		Provider:  w.provider(),
		GitBranch: w.GitBranch,
		Applier:   state.ref,
		Reason:    recorded.Reason,
		Commit:    recorded.Commit,
		Token:     recorded.Token,
		Targets:   targets,
		Recovered: recorded.DeepCopy(),
		Report:    w.reportApplyResult,
		Abandoned: abandoned.Done(),
		Reports:   state.applyReports(),
		Files:     l.requestFiles(state, recorded.Commit),
	})
}

// resumeReport makes the judge of an applier that reports its writes hold every object of its
// folders from now on, for a recorded operation an earlier process asked for: the run may have
// written, or still be writing, and its writes are the applier's, never edits. Called on the loop
// before the next live event is judged, so none of the run's writes is judged before its record
// is read. The requester follows the run by its record (judge.Dispatcher.FollowResumed). An
// operation started elsewhere, with no token, has no record to follow.
func (l *branchWorkerEventLoop) resumeReport(state *applierState, recorded *v1alpha3.ApplyOperation) {
	if state.reports == nil || recorded.Token == "" {
		return
	}
	if err := state.reports.dispatcher.Resume(recorded.Token); err != nil {
		l.w.Log.Error(err, "Cannot follow the report of a recorded apply; its writes are judged as edits",
			"branch", l.w.Branch, "applier", state.ref.String())
	}
}
