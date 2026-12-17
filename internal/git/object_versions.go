// SPDX-License-Identifier: Apache-2.0

package git

import (
	"encoding/json"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The version before an edit: the last one the worker saw of each object, whoever wrote it. What an edit changed is
// the difference between the two, and both come from one watch.
//
// The applier's writes count too. An edit made after the applier wrote over an earlier one is compared with the object
// as the applier left it, so the older values it carries are no part of it. The objects of a snapshot count whether
// the snapshot is used or discarded: one that is discarded was taken while the applier was writing, and what it shows
// is not to be taken for a part of the next edit.
//
// It is kept only for a folder an applier applies, as JSON, which takes an eighth of the memory of the decoded
// object, and never for a type that is written encrypted: Git's version of it cannot be read.

// versionKey is one object as one GitTarget watches it. Two GitTargets can watch one object, each over a stream of its
// own, and one stream can be behind the other.
type versionKey struct {
	target itypes.ResourceReference
	object clusterObject
}

// objectVersion is the last version seen of an object.
type objectVersion struct {
	identifier itypes.ResourceIdentifier
	object     []byte
	uid        string
	// seq numbers it among the versions the loop saw.
	seq uint64
	// unwritten says an edit of the object did not reach Git, its write refused or failed, or its GitTarget suspended:
	// the next one is written as the whole object, which holds it. It is the loop's unwrittenSeq when that was found,
	// zero when nothing is missing.
	unwritten uint64
}

func versionKeyOf(event Event) versionKey {
	return versionKey{
		target: itypes.NewResourceReference(event.GitTargetName, event.GitTargetNamespace),
		object: clusterObjectOf(event),
	}
}

// decode is the version as an object.
func (v objectVersion) decode() (*unstructured.Unstructured, error) {
	object := map[string]any{}
	if err := utiljson.Unmarshal(v.object, &object); err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: object}, nil
}

// noteVersion records the version a live event carries, and gives an update what it changed. It is called for every
// event, in the order the watch delivered them, before anything decides whose it is.
func (l *branchWorkerEventLoop) noteVersion(event *Event) {
	event.edits = nil
	if !l.keepsVersions(*event) {
		return
	}
	key := versionKeyOf(*event)
	if event.Operation == string(itypes.OperationDelete) || event.Object == nil {
		delete(l.versions, key)
		return
	}
	before, known := l.versions[key]
	after, recorded := l.recordVersion(key, event.Identifier, event.Object, event.UID, before.unwritten)
	if !recorded || !known || before.unwritten != 0 || event.Operation != string(itypes.OperationUpdate) ||
		before.uid != event.UID {
		return
	}
	held, err := before.decode()
	if err != nil || held.GetAPIVersion() != event.Object.GetAPIVersion() {
		return
	}
	declared := l.declarationOf(*event)
	event.edits = []objectEdit{{
		after:  event.Object,
		change: fieldmerge.Diff(held.Object, event.Object.Object, declared), declared: declared,
		from: before.seq, to: after.seq,
		size: int64(len(after.object)),
	}}
}

// keepsVersions reports whether an event's object is written by field: an applier applies its folder, and its document
// is not encrypted. folder-apply merges a push itself, so what is kept for it is something else (cluster_versions.go).
func (l *branchWorkerEventLoop) keepsVersions(event Event) bool {
	return l.appliedTarget(event) && !l.follows(event) && !l.w.contentWriter.isSensitiveIdentifier(event.Identifier)
}

func (l *branchWorkerEventLoop) recordVersion(
	key versionKey,
	identifier itypes.ResourceIdentifier,
	object *unstructured.Unstructured,
	uid string,
	unwritten uint64,
) (objectVersion, bool) {
	raw, err := json.Marshal(object.Object)
	if err != nil {
		// Nothing to compare the next edit with: it is written whole.
		delete(l.versions, key)
		return objectVersion{}, false
	}
	if l.versions == nil {
		l.versions = map[versionKey]objectVersion{}
	}
	l.versionSeq++
	version := objectVersion{identifier: identifier, object: raw, uid: uid, seq: l.versionSeq, unwritten: unwritten}
	l.versions[key] = version
	return version, true
}

func (l *branchWorkerEventLoop) declarationOf(event Event) *fieldmerge.Declaration {
	if l.w.mergeDeclarations == nil {
		return nil
	}
	return l.w.mergeDeclarations(event.SourceCluster, event.Object.GroupVersionKind())
}

// bringWhatIsMissing has an event that is about to join a window written as the whole object when an edit of the object
// did not reach Git, which can have been found only since the event came. It then holds that edit, so nothing is missing
// any more, unless its own write fails in turn.
func (l *branchWorkerEventLoop) bringWhatIsMissing(event *Event) {
	key := versionKeyOf(*event)
	if version, known := l.versions[key]; known && version.unwritten != 0 {
		if len(event.edits) > 0 {
			l.sayOverwrittenEditMayBeLost(*event)
		}
		event.edits, version.unwritten = nil, 0
		l.versions[key] = version
	}
}

// noteSnapshot records the versions a snapshot lists, and forgets the objects of its scope that it does not, whatever
// becomes of the snapshot: the next event is compared with the object as the snapshot shows it. An edit that did not
// reach Git is still missing there until the snapshot's own write is made (snapshotWritten).
func (l *branchWorkerEventLoop) noteSnapshot(req *ResyncRequest) {
	target := itypes.NewResourceReference(req.GitTargetName, req.GitTargetNamespace)
	cluster := l.clusterOf(target)
	listed := map[versionKey]bool{}
	for _, desired := range req.Desired {
		event := Event{
			Identifier: desired.Resource, Object: desired.Object,
			GitTargetName: req.GitTargetName, GitTargetNamespace: req.GitTargetNamespace, SourceCluster: cluster,
		}
		if desired.Object == nil || !l.keepsVersions(event) {
			continue
		}
		key := versionKeyOf(event)
		listed[key] = true
		l.recordVersion(key, desired.Resource, desired.Object, desired.UID, l.versions[key].unwritten)
	}
	for key, version := range l.versions {
		if key.target == target && !listed[key] && req.Scope.Matches(version.identifier) {
			delete(l.versions, key)
		}
	}
}

// snapshotWritten records that a snapshot's write was made: it wrote whole objects, so what was missing when it was
// decided is in Git now. A suspended GitTarget writes nothing, so every object it showed can hold an edit that is missing.
func (l *branchWorkerEventLoop) snapshotWritten(write *PendingWrite) {
	objects := l.objectsOfWrite(write)
	if write.Target().Suspend {
		l.didNotReachGit(objects, write.decision)
		return
	}
	for key := range objects {
		if version, known := l.versions[key]; known && version.unwritten <= write.unwrittenSeq {
			version.unwritten = 0
			l.versions[key] = version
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

// forgetVersions forgets the objects of the GitTargets no applier applies any more. Their events are no longer
// recorded, so the versions would be old ones when an applier applies the folder again.
func (l *branchWorkerEventLoop) forgetVersions() {
	for key := range l.versions {
		if !l.appliedTarget(Event{GitTargetName: key.target.Name, GitTargetNamespace: key.target.Namespace}) {
			delete(l.versions, key)
		}
	}
	for key := range l.mergedObjects {
		if !l.appliedTarget(Event{GitTargetName: key.target.Name, GitTargetNamespace: key.target.Namespace}) {
			delete(l.mergedObjects, key)
		}
	}
}

// didNotReachGit has the next write of each object be the whole one, since an edit of it was not written: the writes
// decided after decision, the windows still open, and the next edit that comes. Without it that edit would never be
// written, because the next one changes other fields. A write decided before the edit owes it nothing, and neither does
// another GitTarget that holds the object.
func (l *branchWorkerEventLoop) didNotReachGit(objects map[versionKey]bool, decision uint64) {
	if len(objects) == 0 {
		return
	}
	l.unwrittenSeq++
	for i := range l.pendingWrites {
		if l.pendingWrites[i].decision > decision {
			writtenWhole(l.pendingWrites[i].Events, objects)
		}
	}
	for _, window := range l.windows.all() {
		for path, event := range window.pathToEvent {
			if len(event.edits) > 0 && objects[versionKeyOf(event)] {
				l.windows.charge(window, -editsCharge(&event))
				event.edits = nil
				window.pathToEvent[path] = event
			}
		}
	}
	for key := range objects {
		if version, known := l.versions[key]; known {
			version.unwritten = l.unwrittenSeq
			l.versions[key] = version
		}
	}
}

// objectsOfWrite is the objects a write is of.
func (l *branchWorkerEventLoop) objectsOfWrite(write *PendingWrite) map[versionKey]bool {
	objects := objectsOf(write.Events)
	for _, desired := range write.Desired {
		objects[l.keyIn(write, desired.Resource)] = true
	}
	return objects
}

// keyIn is an object as the GitTarget of a write holds it.
func (l *branchWorkerEventLoop) keyIn(write *PendingWrite, object itypes.ResourceIdentifier) versionKey {
	target := itypes.NewResourceReference(write.GitTargetName, write.GitTargetNamespace)
	return versionKey{target: target, object: clusterObject{cluster: l.clusterOf(target), object: objectKey(object)}}
}
