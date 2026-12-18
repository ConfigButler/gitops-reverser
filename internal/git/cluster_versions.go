// SPDX-License-Identifier: Apache-2.0

package git

import (
	"cmp"
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// What the cluster has, and what Git has of it (docs/spec/merge-edits-by-field.md). In a folder that folder-apply
// applies, the branch worker keeps the versions of each object that the two are apart by (version_line.go). Two things
// are read from that:
//
//   - a commit writes what its author changed, so the fields that were edited and no other (fill);
//   - folder-apply merges a push on the version that Git and the cluster agree on, and takes every other difference for
//     an edit (applier_push.go).
//
// This file says which events, snapshots and commits move those versions.

// versionKey is one object as one GitTarget watches it. Two GitTargets can watch one object, each over a stream of its
// own, and one stream can be behind the other.
type versionKey struct {
	target itypes.ResourceReference
	object clusterObject
}

func versionKeyOf(event Event) versionKey {
	return versionKey{
		target: itypes.NewResourceReference(event.GitTargetName, event.GitTargetNamespace),
		object: clusterObjectOf(event),
	}
}

// followedObject is an object of a folder that folder-apply applies.
type followedObject struct {
	versionLine

	identifier       itypes.ResourceIdentifier
	apiVersion, kind string
}

// kubectlLastApplied is where kubectl keeps a copy of the object it applied. No push changes it, and it would double what is
// kept.
const kubectlLastApplied = "kubectl.kubernetes.io/last-applied-configuration"

// WholeObject is an object as the cluster has it, as JSON, without its status, its managedFields, what kubectl applied
// last, and the metadata fields of without. Nil when it cannot be written as JSON.
func WholeObject(u *unstructured.Unstructured, without ...string) []byte {
	object := maps.Clone(u.Object)
	delete(object, "status")
	if metadata, ok := object["metadata"].(map[string]any); ok {
		metadata = maps.Clone(metadata)
		delete(metadata, "managedFields")
		if annotations, ok := metadata["annotations"].(map[string]any); ok && annotations[kubectlLastApplied] != nil {
			annotations = maps.Clone(annotations)
			delete(annotations, kubectlLastApplied)
			metadata["annotations"] = annotations
		}
		for _, name := range without {
			delete(metadata, name)
		}
		object["metadata"] = metadata
	}
	raw, err := json.Marshal(object)
	if err != nil {
		return nil
	}
	return raw
}

// named is an object with nothing but its name.
func (o *followedObject) named() map[string]any {
	u := unstructured.Unstructured{Object: map[string]any{}}
	u.SetAPIVersion(o.apiVersion)
	u.SetKind(o.kind)
	u.SetName(o.identifier.Name)
	u.SetNamespace(o.identifier.Namespace)
	return namedAs(u.Object)
}

// known is a version of the object as a request tells folder-apply of it (protocol.Request.Known). One that Git does not
// have, or whose content is not kept, is there with its name, and with the uid of the object in the cluster, so that
// one that is deleted since is not made again.
func (o *followedObject) known(v *clusterVersion) (json.RawMessage, error) {
	object := o.knownAs(v)
	if object == nil {
		object = o.named()
	}
	if v = cmp.Or(v, o.live); v != nil {
		if err := unstructured.SetNestedField(object, v.uid, "metadata", "uid"); err != nil {
			return nil, err
		}
	}
	return json.Marshal(object)
}

// unfinished is the object as a request says that it has a part of a push that is not applied (protocol.Unfinished).
func (o *followedObject) unfinished() ([]protocol.Unfinished, error) {
	start, wanted := o.applied, o.wanted
	switch {
	case o.agreed == nil && o.kept != nil: // the push that took its file away is applied, and the object is there
		start, wanted = nil, o.keptFile
	case !o.ahead:
		return nil, nil
	}
	known, err := o.known(start)
	if err != nil {
		return nil, err
	}
	out := protocol.Unfinished{Known: known}
	if wanted != nil {
		out.Wanted, err = o.known(wanted)
	}
	return []protocol.Unfinished{out}, err
}

// declarationFor is how the lists and maps of a followed object merge.
func (l *branchWorkerEventLoop) declarationFor(key versionKey, o *followedObject) *fieldmerge.Declaration {
	if l.w.mergeDeclarations == nil {
		return nil
	}
	return l.w.mergeDeclarations(key.object.cluster, schema.FromAPIVersionAndKind(o.apiVersion, o.kind))
}

// follows reports whether folder-apply applies the GitTarget an event is for, in its cluster.
func (l *branchWorkerEventLoop) follows(event Event) bool { return l.reportingApplierOf(event) != nil }

// follow is the followed object of key, which it starts to follow when it was not.
func (l *branchWorkerEventLoop) follow(key versionKey, identifier itypes.ResourceIdentifier,
	apiVersion, kind string) *followedObject {
	o := l.followed[key]
	if o == nil {
		o = &followedObject{}
		if l.followed == nil {
			l.followed = map[versionKey]*followedObject{}
		}
		l.followed[key] = o
	}
	if o.identifier, o.kind = identifier, kind; o.apiVersion != apiVersion {
		o.apiVersion = apiVersion
	}
	o.declared = l.declarationFor(key, o)
	return o
}

// lineOf is the object an event is of, and the version the event shows; nil for the deletion of one that is not followed.
func (l *branchWorkerEventLoop) lineOf(event Event) (*followedObject, *clusterVersion) {
	key := versionKeyOf(event)
	if event.Operation == string(itypes.OperationDelete) || event.Object == nil {
		return l.followed[key], nil
	}
	o := l.follow(key, event.Identifier, event.Object.GetAPIVersion(), event.Object.GetKind())
	if l.w.contentWriter.isSensitiveIdentifier(event.Identifier) {
		if event.VersionOnly && o.live != nil {
			return o, o.live
		}
		return o, &clusterVersion{uid: event.UID, mark: event.ResourceVersion}
	}
	object := event.Whole
	if object == nil {
		object = WholeObject(event.Object)
	}
	return o, &clusterVersion{uid: event.UID, object: object}
}

// edited records the version an event shows that is no write of an applier's.
func (l *branchWorkerEventLoop) edited(event Event) {
	if o, v := l.lineOf(event); o != nil {
		o.see(v, event.ResourceVersion)
		l.forgetWhenGone(versionKeyOf(event))
	}
}

// applied records the version an event shows that an applier wrote. folder-apply says what Git and the cluster agree on
// then (takeAgreed). Where it does not, the applier wrote what Git has, over any edit.
func (l *branchWorkerEventLoop) applied(event Event) {
	key := versionKeyOf(event)
	o, v := l.lineOf(event)
	switch {
	case o == nil:
		return
	case v == nil:
		l.appliedDeletion(key, event.UID)
		return
	case o.covers(event.ResourceVersion):
		o.see(v, event.ResourceVersion)
	case o.written(v, event.ResourceVersion):
		l.sayWrittenOver(key, event)
	}
	if v.object == nil && o.waits() {
		l.writeLatest(key, o, event)
	}
	l.refill()
}

// appliedDeletion records that the applier deleted an object. Writes of it that are not in Git write nothing any more: they
// would bring back the file that somebody pushed away.
func (l *branchWorkerEventLoop) appliedDeletion(key versionKey, uid string) {
	if o := l.followed[key]; o != nil {
		o.deleted(uid)
		l.refill()
		l.forgetWhenGone(key)
	}
}

// takeAgreed takes what folder-apply says that Git and the cluster agree on since its run, of each object that the push
// changed (protocol.Run.Agreed). agreed are the versions they agreed on when it was asked, which it brings up to date.
func (l *branchWorkerEventLoop) takeAgreed(state *applierState, attempt *inflightAttempt, wrote AppliedWrites) {
	told := map[versionKey]bool{}
	for _, k := range wrote.Agreed {
		if key, followed := l.keyOfRef(state, k.Object); followed && l.agree(attempt, key, k) {
			told[key] = true
		}
	}
	for _, w := range wrote.Written {
		if key, followed := l.keyOfRef(state, w.Object); followed && !told[key] {
			delete(attempt.agreed, key) // written as Git has it: its event says what that is
		}
	}
	for key, o := range l.followed {
		for _, v := range []*clusterVersion{o.agreed, o.live, attempt.sent[key]} {
			if state.applies(key.target) && v != nil && slices.Contains(wrote.Deleted, v.uid) {
				o.deleted(v.uid)
				attempt.agreed[key] = nil
			}
		}
	}
	l.refill()
	for key := range told {
		l.askWhenStranded(key)
		l.forgetWhenGone(key)
	}
}

// agree takes what folder-apply says of one object, and reports whether it said enough.
func (l *branchWorkerEventLoop) agree(attempt *inflightAttempt, key versionKey, k protocol.Agreed) bool {
	o := l.follow(key, l.identifierOfRef(key, k.Object), k.Object.APIVersion, k.Object.Kind)
	var to, wanted *clusterVersion
	switch {
	case k.UID == "":
	case l.w.contentWriter.isSensitiveIdentifier(o.identifier):
		to = &clusterVersion{uid: k.UID, mark: k.Version}
	case k.Content == nil:
		return false // it can hold a decrypted value: the event of the write has to say what it is (applied)
	default:
		to = &clusterVersion{uid: k.UID, object: k.Content}
		if k.Wanted != nil {
			wanted = &clusterVersion{uid: k.UID, object: k.Wanted}
		}
	}
	from, asked := attempt.sent[key]
	if !asked {
		from = o.agreed
	}
	o.moved(from, to, wanted, k.Version)
	if attempt.agreed == nil {
		attempt.agreed = map[versionKey]*clusterVersion{}
	}
	attempt.agreed[key] = to
	return true
}

// forgetWhenGone forgets an object that neither side has. Not while a commit window has an event of it: that one is then
// known to write nothing.
func (l *branchWorkerEventLoop) forgetWhenGone(key versionKey) {
	if o := l.followed[key]; o != nil && o.empty() && !l.inWindow(key) {
		delete(l.followed, key)
	}
}

// sayWrittenOver logs and counts the edits that wait for an object the applier wrote as Git has it: it does so for a
// request that does not say what the push changed (applierState.movesObjects), and the few cases the spec lists.
func (l *branchWorkerEventLoop) sayWrittenOver(key versionKey, event Event) {
	for _, edit := range l.waitingEvents() {
		if versionKeyOf(edit) == key {
			l.sayLost(
				openEdit{author: edit.UserInfo.Username, auditID: lastAuditID(edit), version: edit.ResourceVersion},
				event,
			)
		}
	}
}

// writeLatest has the last write that waits for an encrypted object write it as the applier left it: the file cannot be
// merged, and the older version would undo the push.
func (l *branchWorkerEventLoop) writeLatest(key versionKey, o *followedObject, event Event) {
	for _, window := range l.windows.all() {
		for path, held := range window.pathToEvent {
			if versionKeyOf(held) == key && held.Object != nil {
				held.Object, held.ResourceVersion, held.sized = event.Object, event.ResourceVersion, false
				window.pathToEvent[path] = held
				return
			}
		}
	}
	for i := len(l.pendingWrites) - 1; i >= 0; i-- {
		write := &l.pendingWrites[i]
		for j := range write.Events {
			if held := &write.Events[j]; versionKeyOf(*held) == key && held.Object != nil {
				held.Object, held.ResourceVersion, held.sized = event.Object, event.ResourceVersion, false
				if n := o.cutOf(write.decision); n >= 0 {
					o.cuts[n].version, o.cuts[n].seen = o.live, o.seen
				}
				l.commitAgain()
				return
			}
		}
	}
}

// fill has the events of a write hold what it writes: of each object, what changed between the version that Git has once
// the writes before it are in, and the version that the write was cut at. An object that Git does not have or that was
// made again, and an encrypted one, is written whole. It reports whether that is something else than before. write is
// the number of a decided one, and one that no cut has for a window that is closing.
func (l *branchWorkerEventLoop) fill(events []Event, write uint64) bool {
	changed := false
	for i := range events {
		event := &events[i]
		o := l.followed[versionKeyOf(*event)]
		if o == nil {
			continue
		}
		was, is := o.of(write)
		old := *event
		event.overtaken = is.is(was)
		if is == nil {
			event.Operation, event.Object, event.edit = string(itypes.OperationDelete), nil, nil
		} else if object := is.desired(); object != nil {
			event.writes(was, is.uid, object, o.declared)
		}
		changed = changed || old.overtaken != event.overtaken || !event.overtaken && !event.writesLike(&old)
	}
	return changed
}

// writes has an event write after, the object uid as Git would hold it: what changed since was, or all of it when Git does
// not have that version of this object.
func (e *Event) writes(was *clusterVersion, uid string, after map[string]any, d *fieldmerge.Declaration) {
	if e.Operation == string(itypes.OperationDelete) {
		e.Operation = string(itypes.OperationUpdate) // a push brought the object back since
	}
	e.Object, e.edit, e.sized = &unstructured.Unstructured{Object: after}, nil, false
	before := was.desired()
	if before == nil || was.uid != uid || before["apiVersion"] != after["apiVersion"] {
		return
	}
	change := fieldmerge.Diff(before, after, d)
	e.edit = &objectEdit{after: e.Object, change: change}
	e.overtaken = change == nil
}

// writesLike reports whether two events write the same.
func (e *Event) writesLike(o *Event) bool {
	if e.Operation != o.Operation || (e.Object == nil) != (o.Object == nil) || (e.edit == nil) != (o.edit == nil) ||
		(e.edit != nil && !reflect.DeepEqual(e.edit.change, o.edit.change)) {
		return false
	}
	return e.Object == nil || equality.Semantic.DeepEqual(e.Object.Object, o.Object.Object)
}

// refill has every write that is not published hold what it writes now, after the versions it is made of moved.
func (l *branchWorkerEventLoop) refill() {
	again := false
	for i := range l.pendingWrites {
		write := &l.pendingWrites[i]
		if write.Kind == PendingWriteResync || write.Target().Suspend {
			continue
		}
		again = l.fill(write.Events, write.decision) && write.committedOnce || again
	}
	if again {
		l.commitAgain()
	}
}

// cut records of each object the version that a write decided now takes to Git, and reports whether there is any. A
// suspended GitTarget writes nothing.
func (l *branchWorkerEventLoop) cut(write *PendingWrite) bool {
	if len(l.followed) == 0 || write.putsBack || write.Target().Suspend {
		return false
	}
	some := false
	if req := write.origin.resync; req != nil {
		target := itypes.NewResourceReference(req.GitTargetName, req.GitTargetNamespace)
		for key, o := range l.followed {
			if key.target == target && req.Scope.Matches(o.identifier) && o.edited() {
				o.cut(write.decision)
				some = true
			}
		}
		return some
	}
	for _, event := range write.Events {
		if o := l.followed[versionKeyOf(event)]; o != nil && o.cutOf(write.decision) < 0 {
			o.cut(write.decision)
			some = true
		}
	}
	return some
}

// removed has the objects of a write that is not pending any more go on without it. The edits of a window that was
// refused stay out of Git, and what a snapshot was to write is part of the next write.
func (l *branchWorkerEventLoop) removed(write *PendingWrite) {
	some := false
	for key, o := range l.followed {
		if o.cutOf(write.decision) < 0 {
			continue
		}
		some = true
		if write.Kind == PendingWriteResync {
			o.dropped(write.decision)
		} else {
			o.refused(write.decision)
		}
		l.forgetWhenGone(key)
	}
	if some {
		l.refill()
	}
}

// editsOfSnapshot is the write that takes the place of a snapshot that is not written after all: the edits that no event
// told of, by an unknown author. Left to the next write of the object, they would be in somebody else's commit. Nil when
// there are none.
func (l *branchWorkerEventLoop) editsOfSnapshot(snapshot *PendingWrite) *PendingWrite {
	var events []Event
	cuts := map[versionKey]versionCut{}
	for key, o := range l.followed {
		i := o.cutOf(snapshot.decision)
		if i < 0 || o.cuts[i].version.desired() == nil {
			continue // a snapshot deletes nothing, and the content of an encrypted object is not kept
		}
		cut := o.cuts[i]
		cuts[key] = cut
		events = append(events, Event{Operation: string(itypes.OperationUpdate), Identifier: o.identifier,
			Object: &unstructured.Unstructured{Object: cut.version.desired()}, UID: cut.version.uid,
			ResourceVersion: cut.seen, GitTargetName: key.target.Name, GitTargetNamespace: key.target.Namespace,
			SourceCluster: key.object.cluster})
	}
	if len(events) == 0 {
		return nil
	}
	slices.SortFunc(events, func(a, b Event) int { return cmp.Compare(a.Identifier.String(), b.Identifier.String()) })
	write, err := l.w.buildGroupedPendingWrite(l.w.ctx, events)
	if err != nil || write.Target().Suspend {
		return nil
	}
	l.decisions++
	write.decision, write.refilled, write.decidedAt = l.decisions, true, l.w.now()
	write.charge = retainedCharge(write)
	for key := range cuts {
		o := l.followed[key]
		o.cuts[o.cutOf(snapshot.decision)].write = write.decision
	}
	return write
}

// askWhenStranded asks for a fresh snapshot of an object's GitTarget when the cluster has an edit that is in no commit
// and in no commit window. Such a difference is nobody's, so nothing else would bring it to Git.
func (l *branchWorkerEventLoop) askWhenStranded(key versionKey) {
	if l.stranded(key) {
		l.rerequestSnapshot(key.target)
	}
}

func (l *branchWorkerEventLoop) stranded(key versionKey) bool {
	o := l.followed[key]
	return o != nil && o.edited() && !l.inWindow(key)
}

// inWindow reports whether an open commit window has an event of an object.
func (l *branchWorkerEventLoop) inWindow(key versionKey) bool {
	for _, window := range l.windows.all() {
		for _, event := range window.pathToEvent {
			if versionKeyOf(event) == key {
				return true
			}
		}
	}
	return false
}

// reachedGit records that a write is in Git, or that Git held all of it already. An object that somebody made through the
// API is then adopted (noteCreated): before that, no apply would hold it.
func (l *branchWorkerEventLoop) reachedGit(write *PendingWrite) {
	for key, o := range l.followed {
		if o.cutOf(write.decision) < 0 {
			continue
		}
		was, is := o.of(write.decision)
		if write.Kind != PendingWriteResync && is != nil && (was == nil || was.uid != is.uid) {
			l.adopt(key.target.Name, key.target.Namespace, o.identifier.String())
		}
		o.landed(write.decision)
		l.askWhenStranded(key)
		l.forgetWhenGone(key)
	}
	if req := write.origin.resync; req != nil {
		l.noteBaseline(req)
	}
}

// noteFollowed records the versions a snapshot lists, and that the other objects of its scope are gone. It can hold
// what an apply that still runs wrote: the answer to that says so (versionLine.moved).
//
// A snapshot does not say who changed what. A change that no event told of is nobody's, and may not end up in the commit of
// whoever edits the object next. When the snapshot is written to Git itself, that commit holds it; otherwise it is an edit
// by an unknown author.
func (l *branchWorkerEventLoop) noteFollowed(req *ResyncRequest, written bool) {
	target := itypes.NewResourceReference(req.GitTargetName, req.GitTargetNamespace)
	cluster := l.clusterOf(target)
	listed := map[versionKey]bool{}
	for i, desired := range req.Desired {
		req.Desired[i].Whole = nil // kept below, and needed for nothing else
		event := Event{
			Operation: string(itypes.OperationUpdate), Identifier: desired.Resource, Object: desired.Object,
			Whole: desired.Whole, UID: desired.UID, ResourceVersion: desired.ResourceVersion,
			GitTargetName: req.GitTargetName, GitTargetNamespace: req.GitTargetNamespace, SourceCluster: cluster,
		}
		state := l.reportingApplierOf(event)
		if state == nil || desired.Object == nil {
			continue
		}
		listed[versionKeyOf(event)] = true
		if owner := req.Owners[desired.Resource]; !owner.IsZero() && !owner.is(state.ref) {
			delete(l.followed, versionKeyOf(event)) // another applier's: it is not mirrored here
		} else if !state.reports.deleted[event.UID] { // one that folder-apply deleted waits for its finalizers
			l.noteListed(state, event, written)
		}
	}
	for key, o := range l.followed {
		if key.target == target && !listed[key] && req.Scope.Matches(o.identifier) {
			if o.live != nil && !before(req.ResourceVersion, o.seen) {
				l.closeWindowsOf(key)
			}
			o.see(nil, req.ResourceVersion)
			l.forgetWhenGone(key)
		}
	}
}

// noteListed records an object as a snapshot lists it.
func (l *branchWorkerEventLoop) noteListed(state *applierState, event Event, written bool) {
	key := versionKeyOf(event)
	// What an apply wrote is expected already: its answer said it.
	o, v := l.lineOf(event)
	changed := !before(event.ResourceVersion, o.seen) && !o.live.is(v)
	if changed {
		l.closeWindowsOf(key)
	}
	if state.reports.lists(event) {
		l.applied(event)
	} else {
		l.edited(event)
	}
	if changed && !written && l.stranded(key) {
		l.mirrorEdit(event)
	}
}

// closeWindowsOf closes the open commit windows that have an event of an object.
func (l *branchWorkerEventLoop) closeWindowsOf(key versionKey) {
	for _, window := range l.windows.all() {
		for _, event := range window.pathToEvent {
			if versionKeyOf(event) == key {
				l.finalizeWindow(window, windowFinalizeReasonResyncBeforeApply)
				break
			}
		}
	}
}

// clusterOf is the source cluster a GitTarget an applier applies watches, empty for any other.
func (l *branchWorkerEventLoop) clusterOf(target itypes.ResourceReference) string {
	for _, state := range l.appliers {
		for _, listed := range state.targets {
			if listed.ref == target {
				return listed.cluster
			}
		}
	}
	return ""
}

// noteBaseline records that Git holds what a collection of a GitTarget held: from here on every edit in it is seen.
func (l *branchWorkerEventLoop) noteBaseline(req *ResyncRequest) {
	target := itypes.NewResourceReference(req.GitTargetName, req.GitTargetNamespace)
	if l.baselines == nil {
		l.baselines = map[itypes.ResourceReference]map[itypes.CollectionKey]bool{}
	}
	if l.baselines[target] == nil {
		l.baselines[target] = map[itypes.CollectionKey]bool{}
	}
	l.baselines[target][refusalBoundary(req.refusalCollection())] = true
}

// lacksBaseline reports whether a collection of a GitTarget that folder-apply applies had no snapshot in Git since the
// GitTarget named its claim. Nothing is known then of what Git and the cluster had in common.
func (l *branchWorkerEventLoop) lacksBaseline(target itypes.ResourceReference, collection itypes.CollectionKey) bool {
	state := l.applierOf(target.Name, target.Namespace)
	held := l.baselines[target]
	return state != nil && state.reports != nil && l.w.followedCollections != nil &&
		!held[refusalBoundary(collection)] && !held[itypes.CollectionKey{}]
}

// forgetFollowed forgets the objects of the GitTargets folder-apply does not apply any more.
func (l *branchWorkerEventLoop) forgetFollowed() {
	applied := func(target itypes.ResourceReference) bool {
		state := l.applierOf(target.Name, target.Namespace)
		return state != nil && state.reports != nil
	}
	for key := range l.followed {
		if !applied(key.target) {
			delete(l.followed, key)
		}
	}
	for target := range l.baselines {
		if !applied(target) {
			delete(l.baselines, target)
		}
	}
}
