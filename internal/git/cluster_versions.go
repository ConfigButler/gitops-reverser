// SPDX-License-Identifier: Apache-2.0

package git

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utiljson "k8s.io/apimachinery/pkg/util/json"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/sanitize"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// What the cluster has, and what Git had of it too (docs/spec/merge-edits-by-field.md). In a folder that folder-apply
// applies, the branch worker keeps the last version of each object, and, while an edit of it waits for its commit, the
// last version that Git had as well. Two things are read from that:
//
//   - a commit writes what differs between the two, so the fields that were edited and no other;
//   - folder-apply merges a push on the version that Git had too, and takes every other difference for an edit
//     (applier_push.go).
//
// The applier's own write moves both: the version that Git had becomes the version written, with the edits that still
// wait set back. So neither the next commit nor the next push takes a pushed value for an edit, also after an apply
// that failed halfway.

// clusterVersion is one version of an object.
type clusterVersion struct {
	uid string
	// version is its resourceVersion, for the last one seen.
	version string
	// object is it as JSON. Nil for an object that is written encrypted: its content is not kept.
	object []byte
}

// followedObject is an object of a folder that folder-apply applies.
type followedObject struct {
	identifier       itypes.ResourceIdentifier
	apiVersion, kind string
	// live is the last version seen, whole (WholeObject), and nil for an object that is not there.
	live *clusterVersion
	// waits says that an edit is not in Git yet. git is then the last version that Git had too, as Git would hold it
	// (sanitize.Sanitize), and nil when Git does not have the object. Otherwise Git has live.
	waits bool
	git   *clusterVersion
	// edit numbers the last edit.
	edit uint64
}

// settledEdit is what a write takes to Git of one object.
type settledEdit struct {
	key versionKey
	// edit is the last edit it holds.
	edit    uint64
	uid     string
	deleted bool
	// after is the object as the write has it, and change what the write changes of it; nil for a whole object.
	after    map[string]any
	change   *fieldmerge.Change
	declared *fieldmerge.Declaration
	whole    bool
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

// isOf reports whether there is a version, and it is of the object uid.
func (v *clusterVersion) isOf(uid string) bool { return v != nil && v.uid == uid }

// decoded is a version as an object, and nil for one whose content is not kept.
func (v *clusterVersion) decoded() map[string]any {
	if v == nil || v.object == nil {
		return nil
	}
	object := map[string]any{}
	if utiljson.Unmarshal(v.object, &object) != nil {
		return nil
	}
	return object
}

// desired is a version as Git would hold it.
func (v *clusterVersion) desired() map[string]any {
	object := v.decoded()
	if object == nil {
		return nil
	}
	return sanitize.Sanitize(&unstructured.Unstructured{Object: object}).Object
}

// inGit is the last version that Git had too, as Git would hold it.
func (o *followedObject) inGit() *clusterVersion {
	if o.waits || o.live == nil {
		return o.git
	}
	v := &clusterVersion{uid: o.live.uid}
	if desired := o.live.desired(); desired != nil {
		v.object, _ = json.Marshal(desired)
	}
	return v
}

// setGit records that Git has version v too, and finds out whether an edit still waits.
func (o *followedObject) setGit(v *clusterVersion) {
	o.git, o.waits = v, true
	switch {
	case v == nil && o.live == nil:
		o.waits = false
	case v == nil || o.live == nil || v.uid != o.live.uid || v.object == nil:
	default:
		o.waits = !equality.Semantic.DeepEqual(v.decoded(), o.live.desired())
	}
	if !o.waits {
		o.git = nil
	}
}

// named is an object with nothing but its name.
func (o *followedObject) named() map[string]any {
	metadata := map[string]any{"name": o.identifier.Name}
	if o.identifier.Namespace != "" {
		metadata["namespace"] = o.identifier.Namespace
	}
	return map[string]any{"apiVersion": o.apiVersion, "kind": o.kind, "metadata": metadata}
}

// known is an object as a request tells folder-apply of it (protocol.Request.Known): the last version that Git had too,
// whole. What Git never holds is as the cluster has it, since no edit of that waits for Git.
func (o *followedObject) known(d *fieldmerge.Declaration) (json.RawMessage, error) {
	if !o.waits && o.live != nil && o.live.object != nil {
		return o.live.object, nil
	}
	object, v := o.named(), o.inGit()
	if git := v.decoded(); git != nil {
		object = git
		if o.live != nil && o.live.uid == v.uid {
			object = fieldmerge.Diff(git, o.live.desired(), d).Apply(git, o.live.decoded())
		}
		unstructured.RemoveNestedField(object, "metadata", "resourceVersion") // it is at no version
	}
	// Also of an object that Git does not have, so that one that is deleted since is not made again.
	if v = cmp.Or(v, o.live); v != nil {
		if err := unstructured.SetNestedField(object, v.uid, "metadata", "uid"); err != nil {
			return nil, err
		}
	}
	return json.Marshal(object)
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

// see records the version an event carries, and returns its object.
func (l *branchWorkerEventLoop) see(event Event) *followedObject {
	key := versionKeyOf(event)
	o := l.followed[key]
	if o == nil {
		o = &followedObject{identifier: event.Identifier, waits: true}
		if l.followed == nil {
			l.followed = map[versionKey]*followedObject{}
		}
		l.followed[key] = o
	}
	if event.Operation == string(itypes.OperationDelete) || event.Object == nil {
		o.live = nil
		return o
	}
	o.identifier, o.apiVersion, o.kind = event.Identifier, event.Object.GetAPIVersion(), event.Object.GetKind()
	o.live = &clusterVersion{uid: event.UID, version: event.ResourceVersion}
	if !l.w.contentWriter.isSensitiveIdentifier(event.Identifier) {
		if o.live.object = event.Whole; o.live.object == nil {
			o.live.object = WholeObject(event.Object)
		}
	}
	return o
}

// edited records an edit, which Git does not have yet. An event that only changed what Git never holds is none.
func (l *branchWorkerEventLoop) edited(event Event) {
	var had *clusterVersion
	if o := l.followed[versionKeyOf(event)]; o != nil {
		had = o.inGit()
	}
	o := l.see(event)
	if event.VersionOnly && !o.waits {
		return
	}
	if !event.VersionOnly {
		l.editNr++
		o.edit = l.editNr
	}
	l.setGit(versionKeyOf(event), had)
}

// setGit is followedObject.setGit, and forgets an object that neither side has.
func (l *branchWorkerEventLoop) setGit(key versionKey, v *clusterVersion) {
	o := l.followed[key]
	if o.setGit(v); !o.waits && o.live == nil {
		delete(l.followed, key)
	}
}

// applied records a write of the applier's. What it wrote is in Git, so only the edits before it still wait.
func (l *branchWorkerEventLoop) applied(event Event) {
	key := versionKeyOf(event)
	if event.Operation == string(itypes.OperationDelete) || event.Object == nil {
		l.appliedDeletion(key, event)
		return
	}
	o := l.followed[key]
	if o == nil || !o.waits || !o.live.isOf(event.UID) {
		l.appliedAnew(key, event)
		return
	}
	before, had := o.live.desired(), o.inGit()
	l.see(event)
	if before == nil { // encrypted: nobody can tell the edit from what was pushed
		o.git = &clusterVersion{uid: event.UID}
		l.writeLatest(key, event)
		return
	}
	declared, now := l.declarationOf(event), o.live.desired()
	pushed := fieldmerge.Diff(before, now, declared)
	if pushed == nil { // it only put its mark on the object
		l.setGit(key, had)
		return
	}
	l.takeOver(key, pushed, now)
	base := o.named()
	if had.isOf(event.UID) {
		base = had.decoded()
	}
	waiting := fieldmerge.Diff(base, before, declared)
	git, err := json.Marshal(waiting.Apply(base, now))
	if err != nil {
		return
	}
	l.setGit(key, &clusterVersion{uid: event.UID, object: git})
	if o := l.followed[key]; waiting != nil && !o.waits {
		l.sayWrittenOver(key, event)
	}
}

// appliedDeletion records that the applier deleted an object. Writes of it that are not in Git write nothing any more: they
// would bring back the file that somebody pushed away. folder-apply keeps an object with an edit that Git does not have,
// so these cancel each other out, but for the few cases the spec lists.
func (l *branchWorkerEventLoop) appliedDeletion(key versionKey, event Event) {
	if o := l.followed[key]; o != nil && o.waits && o.live != nil {
		l.sayWrittenOver(key, event)
	}
	delete(l.followed, key)
	for _, window := range l.windows.all() {
		for path, held := range window.pathToEvent {
			if versionKeyOf(held) == key {
				held.overtaken = true
				window.pathToEvent[path] = held
			}
		}
	}
	again := false
	for i := range l.pendingWrites {
		write := &l.pendingWrites[i]
		for j := range write.Events {
			if versionKeyOf(write.Events[j]) == key {
				write.Events[j].overtaken, again = true, true
			}
		}
		write.settles = slices.DeleteFunc(write.settles, func(e settledEdit) bool { return e.key == key })
	}
	if again {
		l.commitAgain()
	}
}

// appliedAnew records a write of the applier's to an object that no edit waits for, or that it made.
func (l *branchWorkerEventLoop) appliedAnew(key versionKey, event Event) {
	o := l.followed[key]
	again := (o != nil && o.live == nil) || l.onItsWay(key, nil)
	o = l.see(event)
	o.waits, o.git = false, nil
	if again {
		// Its deletion is still on its way to Git, and takes a file with it that was pushed since.
		l.editNr++
		o.edit = l.editNr
		l.rerequestSnapshot(key.target)
	}
}

// takeOver has the writes that were decided for an object, and are not published, hold what the applier changed of it
// since, beside what they change themselves: one that makes its file, or writes it whole, would leave that out.
func (l *branchWorkerEventLoop) takeOver(key versionKey, pushed *fieldmerge.Change, now map[string]any) {
	again := false
	for i := range l.pendingWrites {
		write := &l.pendingWrites[i]
		for j := range write.settles {
			e := &write.settles[j]
			if e.key != key {
				continue
			}
			again = again || e.whole || e.deleted
			if e.after != nil {
				e.after = e.beside(pushed, now)
				hold(write.Events, key, e.after)
			}
		}
	}
	if again {
		l.commitAgain()
	}
}

// beside is the object of a write with the applier's change in it, whose result is now, beside what the write changes.
func (e settledEdit) beside(pushed *fieldmerge.Change, now map[string]any) map[string]any {
	own := e.change
	if e.whole {
		own = fieldmerge.Diff(namedAs(e.after), e.after, e.declared)
	}
	return own.Apply(e.after, pushed.Apply(now, e.after))
}

// hold has the events of an object hold after.
func hold(events []Event, key versionKey, after map[string]any) {
	for i := range events {
		if event := &events[i]; event.Object != nil && versionKeyOf(*event) == key {
			event.Object = &unstructured.Unstructured{Object: after}
			for n := range event.edits {
				event.edits[n].after = event.Object
			}
		}
	}
}

// pushed records that Git has a push of an object too, also where an edit won from it: the edit that stayed is then the
// difference between the two. before and after are the object as Git had it before the push and has it now; before is nil
// for an object that Git did not have.
func (l *branchWorkerEventLoop) pushed(key versionKey, before, after map[string]any) {
	o := l.followed[key]
	if o == nil || o.live == nil || o.live.object == nil {
		return
	}
	declared, had := l.declarationFor(key, o), o.named()
	if git := o.inGit(); git != nil && git.uid == o.live.uid {
		had = git.decoded()
	}
	if before == nil {
		before = o.named()
	}
	git, err := json.Marshal(fieldmerge.Diff(before, after, declared).Apply(after, had))
	if err != nil {
		return
	}
	l.setGit(key, &clusterVersion{uid: o.live.uid, object: git})
	l.askWhenStranded(key, nil)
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
func (l *branchWorkerEventLoop) writeLatest(key versionKey, event Event) {
	latest := func(held Event) (Event, bool) {
		if held.Object == nil || versionKeyOf(held) != key {
			return held, false
		}
		held.Object, held.ResourceVersion, held.sized = event.Object, event.ResourceVersion, false
		return held, true
	}
	for _, window := range l.windows.all() {
		for path, held := range window.pathToEvent {
			if held, waits := latest(held); waits {
				window.pathToEvent[path] = held
				return
			}
		}
	}
	for i := len(l.pendingWrites) - 1; i >= 0; i-- {
		for j, held := range l.pendingWrites[i].Events {
			if held, waits := latest(held); waits {
				l.pendingWrites[i].Events[j] = held
				l.commitAgain()
				return
			}
		}
	}
}

// byField has a closing window write what its edits changed: for each object, the difference between the cluster and
// the version that Git will have once the writes decided before are in it. An object that Git does not have or that was
// made again, and an encrypted one, is written whole.
func (l *branchWorkerEventLoop) byField(events []Event) {
	for i := range events {
		event := &events[i]
		o := l.followed[versionKeyOf(*event)]
		if o == nil || event.Operation == string(itypes.OperationDelete) || event.Object == nil ||
			o.live == nil || o.live.object == nil || o.live.uid != event.UID {
			continue
		}
		after := &unstructured.Unstructured{Object: o.live.desired()}
		event.Object, event.sized = after, false
		base, uid := l.afterWrites(versionKeyOf(*event), o.inGit())
		if base == nil || uid != event.UID || base["apiVersion"] != after.Object["apiVersion"] {
			continue
		}
		declared := l.declarationOf(*event)
		event.edits = []objectEdit{{
			after: after, change: fieldmerge.Diff(base, after.Object, declared), declared: declared,
		}}
	}
}

// afterWrites is the version git of an object, and its uid, with the writes that were decided and are not published; nil
// when the object is then not in Git.
func (l *branchWorkerEventLoop) afterWrites(key versionKey, git *clusterVersion) (map[string]any, string) {
	object, uid := git.decoded(), ""
	if git != nil {
		uid = git.uid
	}
	for i := range l.pendingWrites {
		for _, e := range l.pendingWrites[i].settles {
			if e.key == key {
				object, uid = e.on(object), e.uid
			}
		}
	}
	return object, uid
}

// on is object with the write in it.
func (e settledEdit) on(object map[string]any) map[string]any {
	switch {
	case e.deleted:
		return nil
	case e.whole:
		return e.after
	case object == nil:
		// It was to change a file that a push had taken away and that was to come back. Somebody pushed a new one first,
		// and nobody knows what that has of the object in the cluster.
		return namedAs(e.after)
	}
	return e.change.Apply(e.after, object)
}

// onto is the version that Git has once the write is in, git being the one before it; nil when Git has none then.
func (e settledEdit) onto(git *clusterVersion) *clusterVersion {
	if e.deleted {
		return nil
	}
	v := &clusterVersion{uid: e.uid}
	if e.after != nil {
		var held map[string]any
		if git.isOf(e.uid) {
			held = git.decoded()
		}
		v.object, _ = json.Marshal(e.on(held))
	}
	return v
}

// namedAs is an object with nothing but what names it.
func namedAs(object map[string]any) map[string]any {
	u := unstructured.Unstructured{Object: object}
	o := followedObject{apiVersion: u.GetAPIVersion(), kind: u.GetKind()}
	o.identifier.Namespace, o.identifier.Name = u.GetNamespace(), u.GetName()
	return o.named()
}

// settledBy is what a write of events takes to Git. A suspended GitTarget writes nothing.
func (l *branchWorkerEventLoop) settledBy(write *PendingWrite) []settledEdit {
	if write.Target().Suspend {
		return nil
	}
	var out []settledEdit
	for _, event := range write.Events {
		if !l.follows(event) || event.overtaken {
			continue
		}
		e := settledEdit{key: versionKeyOf(event), uid: event.UID}
		if o := l.followed[e.key]; o != nil {
			e.edit = o.edit
		}
		switch {
		case event.Operation == string(itypes.OperationDelete) || event.Object == nil:
			e.deleted = true // also of an object that came and went before Git had it: somebody can push one since
		case l.w.contentWriter.isSensitiveIdentifier(event.Identifier):
			e.whole = true // its content is not kept
		case len(event.edits) > 0:
			e.after, e.change, e.declared = event.Object.Object, event.edits[0].change, event.edits[0].declared
		default:
			e.after, e.whole = event.Object.Object, true
		}
		out = append(out, e)
	}
	return out
}

// askWhenStranded asks for a fresh snapshot of an object's GitTarget when the cluster differs from Git and no edit is on
// its way to say so. Such a difference is nobody's: a push that an edit won from, after that edit was taken back, one to
// an object that a push before it had deleted, or the rest of an object whose file was to come back, when somebody pushed
// a new file of it first. done is a write that is in Git, nil for none.
func (l *branchWorkerEventLoop) askWhenStranded(key versionKey, done *PendingWrite) {
	if o := l.followed[key]; o != nil && o.waits && !l.onItsWay(key, done) {
		l.rerequestSnapshot(key.target)
	}
}

// onItsWay reports whether an edit of an object is in an open window or in a write that is not published. done is a
// write that does not count.
func (l *branchWorkerEventLoop) onItsWay(key versionKey, done *PendingWrite) bool {
	for i := range l.pendingWrites {
		write := &l.pendingWrites[i]
		if write != done && slices.ContainsFunc(write.settles, func(e settledEdit) bool { return e.key == key }) {
			return true
		}
	}
	for _, window := range l.windows.all() {
		for _, event := range window.pathToEvent {
			if versionKeyOf(event) == key && !event.overtaken {
				return true
			}
		}
	}
	return false
}

// settledBySnapshot is what the write of a snapshot takes to Git: the whole objects of its scope.
func (l *branchWorkerEventLoop) settledBySnapshot(req *ResyncRequest, write *PendingWrite) []settledEdit {
	if write.Target().Suspend {
		return nil
	}
	var out []settledEdit
	target := itypes.NewResourceReference(req.GitTargetName, req.GitTargetNamespace)
	for key, o := range l.followed {
		if key.target != target || !o.waits || !req.Scope.Matches(o.identifier) {
			continue
		}
		e := settledEdit{key: key, edit: o.edit, whole: true, deleted: o.live == nil}
		if o.live != nil {
			e.uid, e.after = o.live.uid, o.live.desired()
		}
		out = append(out, e)
	}
	return out
}

// changedNothing takes the write at i out of the pending writes: the tree holds all of it. Git does too, but for the
// objects that a write before it has an edit of: that one is not published yet, and says so once it is.
func (l *branchWorkerEventLoop) changedNothing(i int) {
	before := map[versionKey]bool{}
	for j := range l.pendingWrites[:i] {
		for _, e := range l.pendingWrites[j].settles {
			before[e.key] = true
		}
	}
	write := l.removeAt(i)
	write.settles = slices.DeleteFunc(write.settles, func(e settledEdit) bool { return before[e.key] })
	l.reachedGit(&write)
}

// reachedGit records that a write is in Git, or that Git held all of it already. An object that somebody made through the
// API is then adopted (noteCreated): before that, no apply would hold it.
func (l *branchWorkerEventLoop) reachedGit(write *PendingWrite) {
	for _, e := range write.settles {
		o := l.followed[e.key]
		if o == nil {
			continue
		}
		if write.Kind != PendingWriteResync && !e.deleted && o.waits && (o.git == nil || o.git.uid != e.uid) {
			l.adopt(e.key.target.Name, e.key.target.Namespace, o.identifier.String())
		}
		if !e.deleted && e.after == nil && e.edit == o.edit { // encrypted, and no edit came since
			o.waits, o.git = false, nil
			continue
		}
		l.setGit(e.key, e.onto(o.inGit()))
		l.askWhenStranded(e.key, write)
	}
	write.settles = nil
	if req := write.origin.resync; req != nil {
		l.noteBaseline(req)
	}
}

// noteFollowed records the versions a snapshot lists, and that the other objects of its scope are gone. A snapshot does
// not say who wrote an object: what the applier listed is its, and any other difference is an edit.
func (l *branchWorkerEventLoop) noteFollowed(req *ResyncRequest) {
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
			continue
		}
		l.noteListed(state, event)
	}
	for key, o := range l.followed {
		if key.target == target && !listed[key] && req.Scope.Matches(o.identifier) && o.live != nil {
			l.edited(Event{Operation: string(itypes.OperationDelete), Identifier: o.identifier,
				GitTargetName: target.Name, GitTargetNamespace: target.Namespace, SourceCluster: key.object.cluster})
		}
	}
}

// noteListed records an object as a snapshot lists it.
func (l *branchWorkerEventLoop) noteListed(state *applierState, event Event) {
	// Whatever its version, the events before it are not coming any more.
	delete(state.reports.followed, event.UID)
	if state.reports.lists(event) {
		l.applied(event)
		return
	}
	if o := l.followed[versionKeyOf(event)]; o != nil && o.live != nil {
		if o.live.version != "" && o.live.version == event.ResourceVersion {
			return
		}
		event.VersionOnly = o.live.uid == event.UID && o.live.object != nil &&
			equality.Semantic.DeepEqual(o.live.desired(), event.Object.Object)
	}
	l.edited(event)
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
