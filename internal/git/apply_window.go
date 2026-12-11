// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"maps"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The apply window is the time an apply GitOps Reverser asked for is running. An API edit that
// lands in it, to a field the applier applies, is reverted by that apply: Flux or Argo CD applies
// the commit it was asked for, which does not hold the edit yet. Mirroring that write would commit
// the revert as the applier's, and the edit would survive only in history.
//
// The repository's rule for an object both sides changed is that the API value wins. Applied to
// the window: a write by the applier's own field manager, during an attempt, to an object the API
// side edited after that attempt was sent, is the apply arriving late with no intent behind it. It
// is withheld. Git keeps the edit, and the cluster runs the reverted value until an apply puts it
// back, so the withheld write leaves a Repair pending for its applier (applier_claim.go).
//
// The applier's write to an object nobody edited is the apply itself, landing: its content is the
// commit's, which Git already holds. It is not mirrored either (docs/design/applier-echoes.md, F1).
// Mirrored, it became a pending write planned from the live object, and a replay of that write onto
// a newer tip reverted the newer tip's change to the object.
//
// What the rule must never do is withhold an API edit, which would lose it outright. So it acts
// only on proof that the applier made the write, and the proof is what the write changed in
// managedFields against the version before it (Event.WriteTrace): an apply moves the applier's entry,
// and nobody else's. A write that only removes fields moves no entry at all, its author's included
// (structured-merge-diff, merge/update.go), so a removal is an edit, whoever wrote the object last.
//
// The version before is not always known: a first event, an event the watch delivers again. Then the
// version itself is all there is, and its latest entries are read as who wrote it. That is weaker.
// After a removal, they are of the write before it. So they count as the applier's only when its
// managers are alone on them, and they are as new as the edit, or, with no edit recorded, as the
// earliest send of the windows still open or carried: a late apply moves the applier's entry
// forward, and an undo (`kubectl label cm/x tmp-` after `tmp=1`) leaves an earlier apply's. A removal
// after the apply itself landed cannot be told from that landing. When the second-resolution times
// tie with another manager, the write could be either's, and it is mirrored; the collision is logged
// and counted as ambiguous so it is still seen. A DELETE carries no managedFields of its deleter and
// is never withheld.
//
// Two clocks meet in that weaker reading; the comparison of two versions needs neither. A send is the
// operator's time, a managedFields entry the source API server's, to the second. An entry is compared
// with an edit's, the same server's clock, wherever the window recorded an edit of the object, so a
// late apply over an edit and an undo of one are told apart whatever the skew. Only an object nobody
// edited in the window is judged against the send, and only to tell the apply landing from an undo of
// an edit published before it. A server clock behind the operator's dates the apply before the send:
// it is mirrored as an edit, which costs a commit of what Git holds, never an edit. A server clock
// ahead by more than the time between the earlier apply and the send dates that undo after the send:
// it is not mirrored, and the next apply reverts it. A skew under a second shifts neither across the
// send's second, and no grace is added: one would withhold such an undo when the earlier apply was
// that close to the send.

// FluxFieldManager is the field manager kustomize-controller applies with (operation Apply). It is
// fixed in Flux, not configurable (allFluxManagers in external-sources/flux/flux-operator
// cmd/cli/migrate_owner.go, and docs/facts/expansion-provenance-markers.md).
const FluxFieldManager = "kustomize-controller"

// ArgoCDFieldManager is the field manager Argo CD's application controller applies with, for a
// client-side and a server-side apply alike (ArgoCDSSAManager in external-sources/argo-cd
// common/common.go, passed to every ApplyResource by gitops-engine's sync_context.go).
const ArgoCDFieldManager = "argocd-controller"

// ArgoCDDefaultFieldManager is the manager of Argo CD's writes that name none: a sync with
// Replace=true creates and replaces through kubectl's create and replace options without a field
// manager (gitops-engine resource_ops.go), so the API server takes it from the user agent, which
// client-go defaults to the binary's name, /usr/local/bin/argocd-application-controller.
const ArgoCDDefaultFieldManager = "argocd-application-controller"

// fieldManagers are the managers an applier of this kind writes with: a write by one of them alone
// is the applier's apply.
func (a ApplierRef) fieldManagers() []string {
	if a.Kind == v1alpha3.ApplierKindApplication {
		return []string{ArgoCDFieldManager, ArgoCDDefaultFieldManager}
	}
	return []string{FluxFieldManager}
}

// writtenBy reports whether any of the managers is one of the applier's, and whether all are.
func (a ApplierRef) writtenBy(managers []string) (bool, bool) {
	own := a.fieldManagers()
	some, all := false, len(managers) > 0
	for _, manager := range managers {
		if slices.Contains(own, manager) {
			some = true
		} else {
			all = false
		}
	}
	return some, all
}

// wrote reports whether a live event is a write of the applier's, whether it is the applier's alone,
// and whether that is proven: read from what the write moved in managedFields, against the version
// before it. Managers of both sides moving is no one write, so a version between the two was missed,
// and that, as not knowing the version before, leaves the latest entries to go by (apply_window.go).
func (a ApplierRef) wrote(event Event) (bool, bool, bool) {
	if trace := event.WriteTrace; trace.Compared {
		if some, all := a.writtenBy(trace.Managers); some == all {
			return some, all, true
		}
	}
	some, all := a.writtenBy(event.LastFieldManagers)
	return some, all, false
}

// undoes reports whether a write with only the applier's entries newest, written at, is the undo of a
// recorded edit and not the applier's write over it: its entry is older than the edit, and nothing
// proves the write is the applier's.
func undoes(proven bool, written, editedAt time.Time) bool {
	return !proven && written.Before(editedAt)
}

// applyWindowGrace keeps a window open after the applier reported the apply finished. Its writes
// reach the worker through the watch, which can trail the status the dispatcher read.
const applyWindowGrace = 10 * time.Second

// Apply-window collision outcomes, the outcome label of apply_window_collisions_total.
const (
	collisionWithheld  = "withheld"
	collisionAmbiguous = "ambiguous"
)

// Applier echo outcomes, the outcome label of apply_echoes_total.
const (
	// echoNotMirrored is the applier's own write in its apply window, to an object nobody edited.
	echoNotMirrored = "not_mirrored"
	// echoLate is a write by the applier's managers alone with no window open: an echo that arrived
	// after the grace, or an apply nobody asked for. It is mirrored as an edit (C3).
	echoLate = "late"
)

// applyWindow is one applier's open apply window: from sending an attempt until its operation
// completed, plus applyWindowGrace, and never before the window it replaced would have closed. An
// Unresolved operation holds it open.
type applyWindow struct {
	attempt uint64
	commit  string
	sentAt  time.Time
	// closesAt is zero while the attempt is out.
	closesAt time.Time
	// edited holds the objects the API side wrote since the attempt was sent, in the clusters the
	// applier applies to, with the time of the latest such write's managedFields entries (zero when
	// the event carried none).
	edited map[clusterObject]time.Time
	// carried holds the objects the window before this one had seen edited, when that window was
	// still open as this attempt was sent, and carriedUntil is when its grace would have ended;
	// carriedWaits are its barriers still waiting for the watch. The earlier apply's writes can arrive
	// until both have passed (openApplyWindow). carriedSentAt is the earliest send of the windows
	// carried, zero when none is.
	carried       map[clusterObject]time.Time
	carriedUntil  time.Time
	carriedWaits  []*applyBarrierWait
	carriedSentAt time.Time
	// echoes counts the applier's writes the window kept out of Git: the apply landing, object by
	// object. reported is set once that count was logged (reportApplyWindows).
	echoes   int
	reported bool
	// barrier is what the window waits for once its operation completed: the watch delivering every
	// write the GitTargets' source clusters held by then (apply_barrier.go). Nil when it waits for
	// none, or once it was met.
	barrier *applyBarrierWait
}

// earliestSend is the lower bound of the applier's own writes at now: the earliest send of this
// window and of the windows it still carries. A delayed echo of the attempt before, arriving after
// this one was sent and inside that one's grace, is still that apply.
func (a *applyWindow) earliestSend(now time.Time) time.Time {
	if !a.carriedSentAt.IsZero() && a.carrying(now) {
		return a.carriedSentAt
	}
	return a.sentAt
}

// carrying reports whether the windows this one carries could still see their applies' writes arrive
// at now: until their grace has passed, and while one of their barriers still waits for the watch.
func (a *applyWindow) carrying(now time.Time) bool {
	return now.Before(a.carriedUntil) || a.carriedWaitHolds(now)
}

// carriedWaitHolds reports whether a barrier carried from the window before still waits at now.
func (a *applyWindow) carriedWaitHolds(now time.Time) bool {
	return slices.ContainsFunc(a.carriedWaits, func(wait *applyBarrierWait) bool { return wait.holds(now) })
}

// open reports whether the window is open at now: until its grace has passed, which settling the
// window extends to the grace it carries, and for as long as it, or a window it carries, still waits
// for the watch (barrier).
func (a *applyWindow) open(now time.Time) bool {
	return a != nil &&
		(a.closesAt.IsZero() || now.Before(a.closesAt) || a.barrier.holds(now) || a.carriedWaitHolds(now))
}

// closesBy is when the window closes at the latest: zero while the attempt is out, and past the grace
// while a barrier waits for the watch.
func (a *applyWindow) closesBy() time.Time {
	if a.closesAt.IsZero() {
		return a.closesAt
	}
	by := latest(a.closesAt, a.carriedUntil)
	if a.barrier != nil {
		by = latest(by, a.barrier.until)
	}
	for _, wait := range a.carriedWaits {
		by = latest(by, wait.until)
	}
	return by
}

// pendingWaits are the barriers that hold the window: its own and the ones it carries.
func (a *applyWindow) pendingWaits() []*applyBarrierWait {
	waits := slices.Clone(a.carriedWaits)
	if a.barrier != nil {
		waits = append(waits, a.barrier)
	}
	return waits
}

// objectKey is an event's object without its API version: a preferred-version bump during the
// window is still the same object. It names an object within one GitTarget, which watches one
// cluster; a key that spans GitTargets is a clusterObject.
func objectKey(id itypes.ResourceIdentifier) string {
	return id.Group + "/" + id.Resource + "/" + id.Namespace + "/" + id.Name
}

// clusterObject names an object in one source cluster: the key of what spans GitTargets, such as the
// edits an apply window records of every GitTarget. Several GitTargets on one branch can watch
// several clusters, each holding an object of one name, and an edit of one is not an edit of the
// other. It is built from an event, or from a cluster and an objectKey, never from the object alone.
type clusterObject struct {
	cluster string
	object  string
}

// clusterObjectOf is the clusterObject of a live event's object, in the cluster it was observed in.
func clusterObjectOf(event Event) clusterObject {
	return clusterObject{cluster: event.SourceCluster, object: objectKey(event.Identifier)}
}

// editedSince reports whether the API side wrote an object since the attempt was sent, or, until
// the window before it would have closed, since that one was, and when it last did. An edit carried
// from the window before guards only against an applier write made before this attempt was sent:
// one attempt is out at a time, so the earlier apply wrote before then, and a write since is this
// attempt's apply of a commit that holds every edit published before it (S1).
func (a *applyWindow) editedSince(key clusterObject, now, written time.Time) (time.Time, bool) {
	at, edited := a.edited[key]
	if carriedAt, carried := a.carried[key]; carried && a.carrying(now) &&
		written.Before(a.sentAt.Truncate(time.Second)) {
		return latest(at, carriedAt), true
	}
	return at, edited
}

// recordEdit records an API-side write of an object at at, keeping the latest.
func (a *applyWindow) recordEdit(key clusterObject, at time.Time) {
	a.edited[key] = latest(a.edited[key], at)
}

// openApplyWindow starts an applier's window as its attempt is sent. The window before it can still
// be open: an attempt may follow one that completed within its grace, or whose barrier still waits for
// the watch, and that apply's writes are still arriving. Its edits are carried until its grace ends
// and its barriers are met, so a late write of the earlier apply over one of them is still withheld.
// Replacing the window lost them, and the revert was mirrored. Its barriers are carried as they are,
// not as their limits: one that is met stops holding the new window.
func (state *applierState) openApplyWindow(attempt uint64, commit string, now time.Time) {
	next := &applyWindow{attempt: attempt, commit: commit, sentAt: now, edited: map[clusterObject]time.Time{}}
	if before := state.window; before.open(now) {
		next.carried = maps.Clone(before.edited)
		if before.carrying(now) {
			maps.Copy(next.carried, before.carried)
		}
		next.carriedUntil = latest(before.closesAt, before.carriedUntil)
		for _, wait := range before.pendingWaits() {
			if wait.holds(now) {
				next.carriedWaits = append(next.carriedWaits, wait)
			}
		}
		next.carriedSentAt = before.earliestSend(now)
	}
	state.window = next
}

// settleApplyWindow ends an attempt's part in its applier's window: once an operation completed,
// succeeded or not, its window stays open for applyWindowGrace; any other attempt asked for no
// apply, so its window stays open only while the one before it would have.
func (state *applierState) settleApplyWindow(attempt uint64, operated bool, now time.Time) {
	window := state.window
	if window == nil || window.attempt != attempt {
		return
	}
	switch {
	case operated:
		window.closesAt = latest(now.Add(applyWindowGrace), window.carriedUntil)
	case window.carrying(now):
		window.closesAt = window.carriedUntil
	default:
		state.window = nil
	}
}

// covers reports whether the applier applies the GitTarget an event is for.
func (state *applierState) covers(event Event) bool {
	return slices.ContainsFunc(state.targets, func(target branchTarget) bool {
		return target.ref.Name == event.GitTargetName && target.ref.Namespace == event.GitTargetNamespace
	})
}

// appliesIn reports whether the applier applies to a source cluster: the cluster of a GitTarget that
// names its claim. Its apply writes only there, so an edit or a write in another cluster is not its
// to judge.
func (state *applierState) appliesIn(cluster string) bool {
	return slices.ContainsFunc(state.targets, func(target branchTarget) bool { return target.cluster == cluster })
}

// withholdLateApply reports whether a live event is the applier's own write in its apply window,
// and must not be mirrored: the apply itself landing on an object nobody edited (F1), or the apply
// arriving late over a newer API edit (withheld, with a Repair pending). Every other event is
// recorded as an API-side edit in the windows of the appliers that cover it, and in the edits the
// attempts of a flush in progress will hold once they are sent (recordFlushEdit). An event recorded
// either way is kept as its object's last accepted version, what a withheld apply is compared with
// (withheld_fields.go). It is called for each live event before it reaches the commit window.
func (l *branchWorkerEventLoop) withholdLateApply(event Event) bool {
	if len(l.appliers) == 0 {
		return false
	}
	now := time.Now()
	recorded := false
	for _, ref := range l.sortedAppliers() {
		withheld, judged := l.judgeLive(l.appliers[ref], event, now)
		if withheld {
			return true
		}
		recorded = recorded || judged
	}
	// Decided after the flush mark, so not in the commit the flush's attempts apply: their windows
	// hold it from the start (S1).
	l.recordFlushEdit(event)
	if recorded || l.flushing {
		l.keepAccepted(event)
	}
	return false
}

// judgeLive judges one live event against one applier: against its open apply window, whether it
// covers the event's GitTarget or not, or, with no window open, as an echo of an apply nobody asked
// for. It reports whether the event is not to be mirrored, and whether a window recorded it.
func (l *branchWorkerEventLoop) judgeLive(applier *applierState, event Event, now time.Time) (bool, bool) {
	covers := applier.covers(event)
	switch {
	case applier.window.open(now) && covers:
		return l.judgeInWindow(applier, event, now), true
	case applier.window.open(now):
		return l.judgeBeyondTargets(applier, event, now)
	case covers && event.Operation != string(itypes.OperationDelete):
		if _, alone, _ := applier.ref.wrote(event); alone {
			// No apply this worker asked for is landing: an echo after the grace, or an apply
			// somebody else started. It is mirrored as an edit, and counted (C3).
			l.recordApplyEcho(echoLate)
		}
	}
	return false, false
}

// judgeInWindow judges one live event against the open apply window of an applier that covers it,
// recording it as an edit unless it is the applier's own write, and reports whether it is not to
// be mirrored.
func (l *branchWorkerEventLoop) judgeInWindow(applier *applierState, event Event, now time.Time) bool {
	window := applier.window
	key := clusterObjectOf(event)
	byApplier, byApplierAlone, proven := applier.ref.wrote(event)
	written := event.LastFieldManagedAt
	editedAt, editedSince := window.editedSince(key, now, written)
	switch {
	case !byApplier || event.Operation == string(itypes.OperationDelete):
		// A removal has no entry of its own, so written is of the write before it. That is early
		// enough: the applier's write over the removal comes after both.
		window.recordEdit(key, written)
	case !byApplierAlone:
		// It may be the API edit itself, written in the same second: mirroring it is the
		// choice that cannot lose an edit. It counts as one, too, even as the first write in the
		// window, so the applier's write alone after it is still seen as late. It collides only
		// with an edit made before it.
		if editedSince {
			l.recordApplyWindowCollision(applier, window, event, collisionAmbiguous)
		}
		window.recordEdit(key, written)
	case !proven && !editedSince && written.Before(window.earliestSend(now).Truncate(time.Second)):
		// Older than every send still open: an earlier apply's entry, left newest by an update
		// that removed every field the editor owned. It is an edit, the undo of one. With an edit
		// recorded, the undo is told by the edit's time instead (below), one server clock against
		// itself: against the send, a server clock behind the operator's dated the apply over the
		// edit before the send, and its revert was mirrored.
		window.recordEdit(key, written)
	case !editedSince:
		// The apply itself, on an object nobody edited since the attempt: its content is the
		// commit's, which Git already holds. Not mirrored. Neither is one proven to be the
		// applier's from before the send, an apply nobody asked for that arrives late: it holds
		// what Git held, and this attempt applies a commit that holds every edit before it.
		window.echoes++
		l.recordApplyEcho(echoNotMirrored)
		return true
	case undoes(proven, written, editedAt):
		// The applier's entry is older than the edit, so the applier did not write this: an API
		// update that removed every field its manager owned took that entry with it, and left
		// the applier's from an earlier apply as the newest. It is an edit, the undo of one.
		window.recordEdit(key, written)
	default:
		// The applier's write alone, at or after the edit. In the same second it is still the
		// apply over the edit: events arrive in resourceVersion order, so the edit, recorded
		// already, was written first, and mirroring this would revert it in Git and on the
		// cluster. Not proven, an undo in that same second is lost (C4 in
		// docs/design/applier-echoes.md).
		// An edit still held for render fidelity is repaired once it reaches Git. The fields it
		// reverted are recorded, so the next event of the object does not carry them into Git.
		l.recordApplyWindowCollision(applier, window, event, collisionWithheld)
		l.recordWithheld(event)
		if !l.repairOnRelease(applier.ref, event) {
			applier.repair = true
		}
		return true
	}
	return false
}

// judgeBeyondTargets judges a live event of a GitTarget the applier does not apply against its open
// apply window, and reports whether it is not to be mirrored, and whether the window recorded it.
// The revision the applier applies may hold the object all the same: one pushed after the flush
// checked the tip it was sent for, before the applier reconciled, can move the object into what it
// applies. So the window records every edit, of any GitTarget, and the applier's write alone over
// one it recorded is the apply arriving late, withheld as in judgeInWindow. Any other write of the
// applier's managers is left to the windows of the appliers that cover the object: alone over an
// object nobody edited, it is an apply landing, theirs or this one's, and writes what Git holds.
//
// A Flux applier's manager is every Kustomization's, so the write may be another applier's, one
// covering the object and applying on its own interval: the Repair goes to it as well.
//
// Only the events of a cluster the applier applies to are its to judge: its apply writes nowhere
// else, and an object of the same name in another cluster is another object.
func (l *branchWorkerEventLoop) judgeBeyondTargets(applier *applierState, event Event, now time.Time) (bool, bool) {
	if !applier.appliesIn(event.SourceCluster) {
		return false, false
	}
	window := applier.window
	key := clusterObjectOf(event)
	byApplier, byApplierAlone, proven := applier.ref.wrote(event)
	written := event.LastFieldManagedAt
	editedAt, editedSince := window.editedSince(key, now, written)
	switch {
	case !byApplier || event.Operation == string(itypes.OperationDelete):
		window.recordEdit(key, written)
	case !byApplierAlone:
		if editedSince {
			l.recordApplyWindowCollision(applier, window, event, collisionAmbiguous)
		}
		window.recordEdit(key, written)
	case !editedSince:
		return false, false
	case undoes(proven, written, editedAt):
		window.recordEdit(key, written)
	default:
		l.recordApplyWindowCollision(applier, window, event, collisionWithheld)
		l.recordWithheld(event)
		for _, ref := range l.sortedAppliers() {
			state := l.appliers[ref]
			if (state == applier || state.covers(event)) && !l.repairOnRelease(ref, event) {
				state.repair = true
			}
		}
		return true, true
	}
	return false, true
}

// recordApplyEcho counts one write of an applier's own that the apply window judged, by outcome.
func (l *branchWorkerEventLoop) recordApplyEcho(outcome string) {
	if telemetry.ApplyEchoesTotal == nil {
		return
	}
	telemetry.ApplyEchoesTotal.Add(context.WithoutCancel(l.w.ctx), 1,
		metric.WithAttributes(l.w.gitBranchAttrs(attribute.String("outcome", outcome))...))
}

// reportApplyWindow logs, once, how many of the applier's writes its window kept out of Git: what it
// saw of the apply landing. It runs when the window is about to be replaced, or is found closed.
func (l *branchWorkerEventLoop) reportApplyWindow(state *applierState) {
	window := state.window
	if window == nil || window.reported {
		return
	}
	window.reported = true
	l.w.Log.Info("Observed the applier's apply", "branch", l.w.Branch, "applier", state.ref.String(),
		"commit", window.commit, "objects", window.echoes)
}

// reportApplyWindows reports every window that has closed, and returns when the earliest one still
// open closes, zero when none will.
func (l *branchWorkerEventLoop) reportApplyWindows(now time.Time) time.Time {
	var next time.Time
	for _, ref := range l.sortedAppliers() {
		state := l.appliers[ref]
		window := state.window
		switch {
		case window == nil || window.reported:
		case !window.open(now):
			l.barrierTimedOut(state)
			l.reportApplyWindow(state)
		case !window.closesAt.IsZero() && (next.IsZero() || window.closesBy().Before(next)):
			next = window.closesBy()
		}
	}
	return next
}

// recordApplyWindowCollision logs and counts one write by an applier, inside its apply window, to
// an object the API side edited since the attempt was sent.
func (l *branchWorkerEventLoop) recordApplyWindowCollision(
	applier *applierState, window *applyWindow, event Event, outcome string,
) {
	w := l.w
	log := w.Log.WithValues("branch", w.Branch, "applier", applier.ref.String(),
		"gitTarget", event.GitTargetNamespace+"/"+event.GitTargetName, "object", event.Identifier.String(),
		"requestedCommit", window.commit, "sentAgo", time.Since(window.sentAt).Round(time.Millisecond).String(),
		"fieldManagers", event.LastFieldManagers)
	if outcome == collisionWithheld {
		log.Info("Withheld an apply that reverted a newer API edit: the applier applied the commit it was " +
			"asked for over an edit made after the request, so Git keeps the API's value and the next " +
			"apply puts it back on the cluster")
	} else {
		log.Info("Mirrored a write that may be an apply reverting a newer API edit: the applier and " +
			"another field manager wrote the object in the same second, the version before it is not " +
			"known, and only a proven late apply is withheld. If it was the apply, the revert is in Git as the applier's commit")
	}
	if telemetry.ApplyWindowCollisionsTotal == nil {
		return
	}
	telemetry.ApplyWindowCollisionsTotal.Add(context.WithoutCancel(w.ctx), 1,
		metric.WithAttributes(w.gitBranchAttrs(attribute.String("outcome", outcome))...))
}
