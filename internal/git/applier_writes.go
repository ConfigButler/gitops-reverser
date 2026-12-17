// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"slices"

	"go.opentelemetry.io/otel/metric"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// Who wrote a version (docs/architecture.md, "Audit decides who wrote a version"). A write by the
// applier is never an edit, and is never mirrored: its content is from a commit, which Git holds
// already. Mirrored, it became a pending write planned from the live object, and a replay of that write
// onto a newer tip reverted the newer tip's change to the object.
//
// The applier is known exactly, or not at all. A write is the applier's when its audit fact was joined
// on the object's own identity, its uid and resourceVersion for an update and its uid for a create or a
// delete (a strong match: ObservedRequest.Strength), and names one of the usernames the applier writes
// as (ApplierWriters). A fact found any other way, by name, by version alone or by a collection's scope,
// names the commit's author, and the write is mirrored, as a write of an unknown author is. GitOps
// Reverser never reads managedFields to decide.
//
// One case needs more than that: an edit an apply writes over. The worker pushes nothing while an apply
// runs (apply_hold.go), so an edit made meanwhile is not in the commit it applies. When the applier then
// writes the object, the cluster no longer holds the edit. GitOps Reverser does not look at what the apply
// wrote: the order says it, an edit to an object followed in that object's watch by a write of the
// applier's. It asks the applier for a Repair, which applies the tip that holds the edit once the hold
// ends. The applier does the fixing.
//
// The order counts, not the moment it is seen. An apply can report its end before the watch delivered
// its writes. So an edit stays open until an apply of a commit that holds it has ended (attemptHolds),
// and the applier's write over an open edit asks for a Repair whenever it arrives, unless an apply that
// holds the edit is still out: it is then that apply's own write, or one it writes over in turn. A late
// write of the applier's costs at most one apply too many, never an edit.
//
// A second edit to the same object before the Repair lands does not lose the first. A person edits field a
// while an apply runs, the applier reverts a, and someone edits field b. That event carries the whole object,
// with the old a. Audit names the writer of all three versions right, and not which fields the second one
// changed: the versions say that, so Git gets b alone (object_versions.go). Given up is an object that is
// written whole, such as an encrypted one: there the old a goes to Git, and the Repair applies it. That loss
// is said: the log and apply_edits_possibly_lost_total name it (sayEditMayBeLost, and
// docs/facts/second-edit-before-a-repair.md).

// objectKey is an event's object without its API version: a preferred-version bump is still the same
// object. It names an object within one GitTarget, which watches one cluster; a key that spans
// GitTargets is a clusterObject.
func objectKey(id itypes.ResourceIdentifier) string {
	return id.Group + "/" + id.Resource + "/" + id.Namespace + "/" + id.Name
}

// clusterObject names an object in one source cluster: the key of what spans GitTargets, such as the
// edits the worker keeps open. Several GitTargets on one branch can watch several clusters, each
// holding an object of one name, and an edit of one is not an edit of the other. It is built from an
// event, never from the object alone.
type clusterObject struct {
	cluster string
	object  string
}

// clusterObjectOf is the clusterObject of a live event's object, in the cluster it was observed in.
func clusterObjectOf(event Event) clusterObject {
	return clusterObject{cluster: event.SourceCluster, object: objectKey(event.Identifier)}
}

// covers reports whether the applier applies the GitTarget an event is for.
func (state *applierState) covers(event Event) bool {
	return slices.ContainsFunc(state.targets, func(target branchTarget) bool {
		return target.ref.Name == event.GitTargetName && target.ref.Namespace == event.GitTargetNamespace
	})
}

// appliesIn reports whether the applier applies to a source cluster: the cluster of a GitTarget that
// names its claim. Its apply writes only there, so a write in another cluster is not its.
func (state *applierState) appliesIn(cluster string) bool {
	return slices.ContainsFunc(state.targets, func(target branchTarget) bool { return target.cluster == cluster })
}

// exactAuthor is the username of a live event's author when its audit fact was joined on the object's
// own identity, empty when it was not, or attribution named nobody.
func exactAuthor(event Event) string {
	if event.Attribution != AttributionResolved || len(event.Requests) == 0 {
		return ""
	}
	if event.Requests[len(event.Requests)-1].Strength() != StrengthStrong {
		return ""
	}
	return event.UserInfo.Username
}

// writersOf is the appliers on the branch that made a live event's write: those applying in its
// cluster that write as the username an exact join names. Not only the applier of the event's GitTarget:
// the revision an applier applies can hold an object of another applier's folder, and a Flux applier
// writes as every Kustomization does. A write to a GitTarget no applier on the branch applies has no
// writers: that GitTarget only mirrors the cluster, so it is mirrored whoever made it, another
// Kustomization's writes included.
func (l *branchWorkerEventLoop) writersOf(event Event) []*applierState {
	author := exactAuthor(event)
	if author == "" || !l.appliedTarget(event) {
		return nil
	}
	var writers []*applierState
	for _, ref := range l.sortedAppliers() {
		state := l.appliers[ref]
		// An applier that says what it wrote is not told by audit (applier_reports.go).
		if state.reports == nil && state.appliesIn(event.SourceCluster) && state.writers.Wrote(author) {
			writers = append(writers, state)
		}
	}
	return writers
}

// judgeAuthor reports whether a live event is a write of the applier's, which is not mirrored. Every
// other event is an edit: in a cluster an applier applies to, it is kept open until an apply of a
// commit that holds it has ended. The applier's write over an open edit asks that applier for a
// Repair, unless an apply of its that holds the edit is still out. It is called for each live event
// before it reaches the commit window.
func (l *branchWorkerEventLoop) judgeAuthor(event Event) bool {
	if len(l.appliers) == 0 {
		return false
	}
	return l.decideAuthor(event, l.writersOf(event))
}

// decideAuthor records a live event as the write of writers, or as an edit when there are none, and
// reports whether it is a write of an applier's.
func (l *branchWorkerEventLoop) decideAuthor(event Event, writers []*applierState) bool {
	key := clusterObjectOf(event)
	if len(writers) == 0 {
		l.sayEditMayBeLost(key, event)
		l.openEdit(key, event)
		return false
	}
	l.applierWrote(event, writers)
	return true
}

// applierWrote records a live event as a write of writers: it is not mirrored, and it asks them for a
// Repair when it wrote over an edit no apply of theirs holds yet.
func (l *branchWorkerEventLoop) applierWrote(event Event, writers []*applierState) {
	key := clusterObjectOf(event)
	edit, open := l.openEdits[key]
	seq := edit.seq
	switch {
	case !open:
		l.w.Log.V(1).Info("Not mirrored: the applier wrote it", "branch", l.w.Branch,
			"object", event.Identifier.String(), "author", event.UserInfo.Username)
	case slices.ContainsFunc(writers, func(state *applierState) bool { return state.inflight.holds(key, seq) }):
		// The cluster has the edit again: the next one is made on top of it.
		edit.overwritten = false
		l.openEdits[key] = edit
		l.w.Log.V(1).Info("Not mirrored: the applier wrote it, during an apply of a commit that holds the "+
			"object's last edit", "branch", l.w.Branch, "object", event.Identifier.String(),
			"author", event.UserInfo.Username)
	default:
		for _, state := range writers {
			state.repair = true
		}
		edit.overwritten = true
		l.openEdits[key] = edit
		l.w.Log.Info("The applier wrote over an edit that no apply it made holds yet; asking it to apply the "+
			"commit that holds the edit", "branch", l.w.Branch, "object", event.Identifier.String(),
			"author", event.UserInfo.Username, "appliers", len(writers))
	}
}

// openEdit is an edit no apply of a commit that holds it has ended for yet: its number, and the
// GitTarget whose folder holds its object.
type openEdit struct {
	seq    uint64
	target itypes.ResourceReference
	// author, auditID and version are the edit's own, for the log: who made it, the audit ID of the
	// request that did, empty when no fact matched, and the resourceVersion it made.
	author  string
	auditID string
	version string
	// overwritten says the applier wrote over the edit, and no write of an apply that holds it was seen
	// since: the cluster runs the older value.
	overwritten bool
	// deletion says the edit deleted the object.
	deletion bool
	// over is the overwritten edit this one took the place of, when this one was to be written by field, so nothing
	// was said of it. Never a deletion: that is said at once.
	over *openEdit
}

// sayEditMayBeLost logs and counts an update of an object whose last edit the applier wrote over, when no
// Repair put that edit back yet, and the update is written as the whole object: that carries the applier's
// value of whatever its author did not set again. An update that is written by field leaves the edit in Git
// (object_edit.go), unless the edit deleted the object: then the update brings the object back. It says
// "may": its author can have set the same value again, and nothing here compares the versions. A create or a
// delete carries no older value of an object that was there. It is called before the update takes the edit's
// place, so each overwrite counts once.
func (l *branchWorkerEventLoop) sayEditMayBeLost(key clusterObject, event Event) {
	lost := l.openEdits[key]
	if !lost.overwritten || lost.sameWrite(event) || event.Operation != string(itypes.OperationUpdate) ||
		(len(event.edits) > 0 && !lost.deletion) || !l.appliedTarget(event) {
		return
	}
	l.sayLost(lost, event)
}

// sayOverwrittenEditMayBeLost is sayEditMayBeLost for an event that was to be written by field and is written whole after
// all (bringWhatIsMissing), when an overwritten edit came before it.
func (l *branchWorkerEventLoop) sayOverwrittenEditMayBeLost(event Event) {
	key := clusterObjectOf(event)
	edit := l.openEdits[key]
	if edit.over == nil || !edit.sameWrite(event) {
		return
	}
	l.sayLost(*edit.over, event)
	edit.over = nil
	l.openEdits[key] = edit
}

func (l *branchWorkerEventLoop) sayLost(lost openEdit, event Event) {
	l.w.Log.Info("An edit may be lost: the applier wrote over it, and the object was edited again before a "+
		"Repair put it back", "branch", l.w.Branch, "object", event.Identifier.String(),
		"gitTarget", itypes.NewResourceReference(event.GitTargetName, event.GitTargetNamespace).String(),
		"lostAuthor", lost.author, "lostAuditID", lost.auditID, "lostResourceVersion", lost.version,
		"author", event.UserInfo.Username, "auditID", lastAuditID(event), "resourceVersion", event.ResourceVersion)
	if telemetry.EditsPossiblyLostTotal != nil {
		telemetry.EditsPossiblyLostTotal.Add(context.WithoutCancel(l.w.ctx), 1,
			metric.WithAttributes(l.w.gitBranchAttrs()...))
	}
}

// sameWrite reports whether event is the write the edit was recorded from, seen again: two GitTargets on the branch
// can watch one object, and the second stream can be behind the first.
func (e openEdit) sameWrite(event Event) bool {
	return e.version != "" && e.version == event.ResourceVersion
}

// lastAuditID is the audit ID of the request that made a live event's version, empty when no fact matched.
func lastAuditID(event Event) string {
	if len(event.Requests) == 0 {
		return ""
	}
	return event.Requests[len(event.Requests)-1].AuditID
}

// appliedTarget reports whether an applier on the branch applies the GitTarget an event is for.
func (l *branchWorkerEventLoop) appliedTarget(event Event) bool {
	return slices.ContainsFunc(l.sortedAppliers(), func(ref ApplierRef) bool { return l.appliers[ref].covers(event) })
}

// openEdit records event, an edit of an object of its GitTarget's folder, in a cluster an applier applies to, when an
// applier applies that folder. Its number replaces an earlier edit's: an apply that holds the earlier one
// does not hold this one. An edit of a GitTarget no applier applies is not recorded: no apply would ever
// close it (editsHeldBy), and the same object seen through such a GitTarget must not replace the edit
// an applier's GitTarget recorded.
func (l *branchWorkerEventLoop) openEdit(key clusterObject, event Event) {
	target := itypes.NewResourceReference(event.GitTargetName, event.GitTargetNamespace)
	if !slices.ContainsFunc(l.sortedAppliers(), func(ref ApplierRef) bool {
		state := l.appliers[ref]
		return state.appliesIn(key.cluster) && slices.ContainsFunc(state.targets, func(listed branchTarget) bool {
			return listed.ref == target
		})
	}) {
		return
	}
	if l.openEdits == nil {
		l.openEdits = map[clusterObject]openEdit{}
	}
	l.editSeq++
	var over *openEdit
	if before := l.openEdits[key]; before.overwritten && !before.deletion && !before.sameWrite(event) &&
		len(event.edits) > 0 {
		before.over = nil
		over = &before
	}
	l.openEdits[key] = openEdit{
		over: over,
		seq:  l.editSeq, target: target,
		author: event.UserInfo.Username, auditID: lastAuditID(event), version: event.ResourceVersion,
		deletion:    event.Operation == string(itypes.OperationDelete),
		overwritten: l.openEdits[key].overwritten && l.openEdits[key].sameWrite(event),
	}
}

// editsHeldBy is the open edits an attempt for state, sent for the tip just pushed, holds: those of the
// folders it applies that no longer wait in a commit window or a pending write. Every other one was
// pushed, so the tip holds it. An edit of another applier's folder is not held, whatever the tip
// holds: only an apply of the applier that writes the object closes it, and that applier's late
// write over it is still repaired.
func (l *branchWorkerEventLoop) editsHeldBy(state *applierState) map[clusterObject]uint64 {
	if len(l.openEdits) == 0 {
		return nil
	}
	unpublished := map[clusterObject]bool{}
	for _, window := range l.windows.all() {
		for _, event := range window.orderedEvents() {
			unpublished[clusterObjectOf(event)] = true
		}
	}
	for i := range l.pendingWrites {
		for _, event := range l.pendingWrites[i].Events {
			unpublished[clusterObjectOf(event)] = true
		}
	}
	holds := map[clusterObject]uint64{}
	for key, edit := range l.openEdits {
		covered := slices.ContainsFunc(state.targets, func(target branchTarget) bool {
			return target.ref == edit.target && target.cluster == key.cluster
		})
		if covered && !unpublished[key] {
			holds[key] = edit.seq
		}
	}
	return holds
}

// holds reports whether an attempt holds the edit seq of an object. A nil attempt holds nothing.
func (a *inflightAttempt) holds(key clusterObject, seq uint64) bool {
	return a != nil && a.edits[key] == seq && seq != 0
}

// closeEdits ends the edits an attempt held, once an apply of it ended: a later write of the applier's
// writes a commit that holds them. An edit made since keeps its object open.
func (l *branchWorkerEventLoop) closeEdits(attempt *inflightAttempt) {
	for key, seq := range attempt.edits {
		if l.openEdits[key].seq == seq {
			delete(l.openEdits, key)
		}
	}
}
