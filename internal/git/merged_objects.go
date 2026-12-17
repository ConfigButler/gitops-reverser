// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// Merged objects. An edit put on a document that holds other values than the cluster makes an object that was never in
// the cluster in that form. Each side was fine, and the API server can still refuse the two together: a push sets
// minReplicas to 5, and an edit sets maxReplicas to 3. Nobody wrote that object, so nobody would look for it, and every
// later apply of the folder would fail on it.
//
// So the worker remembers each merged object until an apply of the commit that holds it ends. When the applier says the
// API server refused it, the worker puts the object back to the version the cluster runs, in a commit of its own: that
// version was accepted as a whole. What was pushed to the object goes with it, and the log and the commit name the
// fields. Only a refused object falls back. An apply that fails over another object, or before it wrote anything, says
// nothing about this one, and undoing a good push for it would be a loss.

// mergedObject is an object Git holds with an edit and other values than the cluster's beside it.
type mergedObject struct {
	identifier itypes.ResourceIdentifier
	kind       string
	// kept are the fields in which Git held another value than the cluster.
	kept []string
	// seq tells it from a later merge of the same object.
	seq uint64
	// fallingBack says a write that puts it back is decided and not published.
	fallingBack bool
}

// What became of a merged object, the outcome label of apply_merged_objects_total.
const (
	mergedWritten  = "written"
	mergedApplied  = "applied"
	mergedFellBack = "fell_back"
)

// notePublishedMerges records the merged objects of the writes a push just published, and forgets those that one of the
// writes made whole, or removed.
func (l *branchWorkerEventLoop) notePublishedMerges() {
	for i := range l.pendingWrites {
		write := &l.pendingWrites[i]
		if write.Kind == PendingWriteResync {
			l.notePublishedWhole(write)
			continue
		}
		for j, event := range write.Events {
			if j >= len(write.changedBy) || write.changedBy[j] {
				l.notePublishedMerge(event, write.keptFromGit[objectKey(event.Identifier)], write.CommitSHA.String())
			}
		}
	}
}

// notePublishedWhole forgets the merged objects that a write of whole objects wrote, or removed.
func (l *branchWorkerEventLoop) notePublishedWhole(write *PendingWrite) {
	for range write.fallBack {
		l.countMerged(mergedFellBack)
	}
	if write.resyncActions == nil {
		return
	}
	for _, upsert := range write.resyncActions.upserts {
		delete(l.mergedObjects, l.keyIn(write, upsert.Resource))
	}
	for _, deleted := range write.resyncActions.deletes {
		delete(l.mergedObjects, l.keyIn(write, deleted.resource))
	}
}

func (l *branchWorkerEventLoop) notePublishedMerge(event Event, kept []string, commit string) {
	key := versionKeyOf(event)
	if len(kept) == 0 || event.Object == nil || !l.appliedTarget(event) || l.follows(event) {
		delete(l.mergedObjects, key)
		return
	}
	if l.mergedObjects == nil {
		l.mergedObjects = map[versionKey]mergedObject{}
	}
	l.mergedSeq++
	l.mergedObjects[key] = mergedObject{
		identifier: event.Identifier, kind: event.Object.GetKind(), kept: kept, seq: l.mergedSeq,
	}
	l.w.Log.Info("Wrote an edit beside other values that Git holds; the cluster has not run the two together yet",
		"branch", l.w.Branch, "object", event.Identifier.String(), "commit", commit,
		"gitTarget", event.GitTargetNamespace+"/"+event.GitTargetName,
		"author", event.UserInfo.Username, "keptFromGit", kept)
	l.countMerged(mergedWritten)
}

// mergedHeldBy is the merged objects an attempt for state, sent for the tip just pushed, applies.
func (l *branchWorkerEventLoop) mergedHeldBy(state *applierState) map[versionKey]uint64 {
	holds := map[versionKey]uint64{}
	for key, merged := range l.mergedObjects {
		if slices.ContainsFunc(state.targets, func(target branchTarget) bool { return target.ref == key.target }) {
			holds[key] = merged.seq
		}
	}
	return holds
}

// settleMerged takes the end of an apply to the merged objects it held: one that was applied is like any other object
// from here on, and one that was refused falls back to the version the cluster runs.
func (l *branchWorkerEventLoop) settleMerged(state *applierState, attempt *inflightAttempt, res ApplyResult) {
	held := func(key versionKey) (mergedObject, bool) {
		merged, ok := l.mergedObjects[key]
		return merged, ok && merged.seq == attempt.merged[key] && !merged.fallingBack
	}
	switch res.Outcome {
	case ApplySucceeded:
		for key := range attempt.merged {
			if _, ok := held(key); ok {
				delete(l.mergedObjects, key)
				l.countMerged(mergedApplied)
			}
		}
	case ApplyFailed:
		byTarget := map[itypes.ResourceReference][]refusedMerge{}
		for key := range attempt.merged {
			merged, ok := held(key)
			if !ok {
				continue
			}
			if reason, refused := l.refusalOf(merged, attempt, res.Refused); refused {
				byTarget[key.target] = append(byTarget[key.target],
					refusedMerge{key: key, mergedObject: merged, reason: reason})
			}
		}
		for _, target := range slices.SortedFunc(maps.Keys(byTarget), func(a, b itypes.ResourceReference) int {
			return strings.Compare(a.String(), b.String())
		}) {
			l.fallBack(state, target, byTarget[target])
		}
	case ApplyRequested, ApplyRunning, ApplySettling, ApplyUnresolved, ApplyRequestFailed, ApplyRejected,
		ApplyDropped, ApplyStale:
	}
}

// refusedMerge is a merged object the API server refused.
type refusedMerge struct {
	mergedObject

	key    versionKey
	reason string
}

// refusalOf is why an object is among the refused ones, and whether it is. An applier that does not say the group of an
// object it names (Flux) may mean either of two merged objects that differ in nothing else: then it names none of them.
func (l *branchWorkerEventLoop) refusalOf(
	merged mergedObject, attempt *inflightAttempt, refused []RefusedObject,
) (string, bool) {
	i := slices.IndexFunc(refused, func(r RefusedObject) bool { return r.names(merged) })
	if i < 0 {
		return "", false
	}
	for key := range attempt.merged {
		if other, held := l.mergedObjects[key]; held && other.identifier.Group != merged.identifier.Group &&
			refused[i].names(other) {
			return "", false
		}
	}
	return refused[i].Reason, true
}

// names reports whether a refused object can be the merged one.
func (r RefusedObject) names(merged mergedObject) bool {
	return r.Kind == merged.kind && r.Name == merged.identifier.Name && r.Namespace == merged.identifier.Namespace &&
		(r.GroupUnknown || r.Group == merged.identifier.Group)
}

// fallBack decides a write that puts the refused objects of one GitTarget back to the version the cluster runs. The
// windows that hold edits of its folder are closed first, so each edit has its author's commit, and the write then
// takes away only what was pushed.
func (l *branchWorkerEventLoop) fallBack(state *applierState, target itypes.ResourceReference, refused []refusedMerge) {
	log := l.w.Log.WithValues("branch", l.w.Branch, "gitTarget", target.String(), "applier", state.ref.String())
	if state.foreign || l.w.inbox.foreignPending() {
		// Somebody pushed since the apply was sent, and it may be the correction. The apply it brings says whether the
		// object still does not fit.
		log.Info("An applier refused an object that holds an edit and a push together; a newer commit is applied first",
			"objects", len(refused))
		return
	}
	slices.SortFunc(
		refused,
		func(a, b refusedMerge) int { return strings.Compare(a.key.object.object, b.key.object.object) },
	)
	var desired []manifestanalyzer.DesiredResource
	var objects []mergedObject
	for _, merged := range refused {
		version, known := l.versions[merged.key]
		if !known {
			log.Info("An applier refused an object that holds an edit and a push together, and the cluster's version "+
				"of it is not known; Git keeps it as it is", "object", merged.identifier.String(), "reason", merged.reason)
			continue
		}
		live, err := version.decode()
		if err != nil {
			log.Error(
				err,
				"Cannot read the last version seen of a refused object",
				"object",
				merged.identifier.String(),
			)
			continue
		}
		desired = append(desired, manifestanalyzer.DesiredResource{
			Resource: version.identifier, Object: live, UID: version.uid,
		})
		objects = append(objects, merged.mergedObject)
	}
	if len(desired) == 0 {
		return
	}
	l.closeWindowsBeforeResync(target.Name, target.Namespace)
	req := &ResyncRequest{Desired: desired, GitTargetName: target.Name, GitTargetNamespace: target.Namespace}
	write, err := l.w.buildResyncPendingWrite(l.w.ctx, req, &ResyncStats{})
	if err != nil {
		log.Error(err, "Cannot put a refused object back to the cluster's version; Git keeps it as it is")
		return
	}
	if write.Target().Suspend {
		log.Info("An applier refused an object that holds an edit and a push together; the GitTarget is suspended, so "+
			"Git keeps it as it is", "objects", len(objects))
		return
	}
	// Decided already: these objects, and no sweep. A replay onto a newer tip writes them again.
	write.Desired, write.actionsDecided, write.resyncActions = nil, true, &resyncActions{upserts: desired}
	write.fallBack = objects
	write.CommitMessage = fallBackMessage(objects)
	for _, merged := range refused {
		if !slices.ContainsFunc(objects, func(o mergedObject) bool { return o.seq == merged.seq }) {
			continue
		}
		merged.fallingBack = true
		l.mergedObjects[merged.key] = merged.mergedObject
		log.Info("An applier refused an object that holds an edit and a push together; putting it back to the version "+
			"the cluster runs", "object", merged.identifier.String(), "droppedFromGit", merged.kept, "reason", merged.reason)
	}
	l.decide(*write)
	l.w.wakeApplier() // the wake that settled the apply may be past committing
}

// fallBackMessage is the commit message of a write that puts objects back: the one place in the history that says where
// the pushed values went.
func fallBackMessage(objects []mergedObject) string {
	names := make([]string, len(objects))
	lines := make([]string, len(objects))
	for i, merged := range objects {
		names[i] = merged.identifier.String()
		lines[i] = fmt.Sprintf("- %s: %s", merged.identifier.String(), strings.Join(merged.kept, ", "))
	}
	subject := "Put back " + names[0]
	if len(names) > 1 {
		subject = fmt.Sprintf("Put back %d objects", len(names))
	}
	return subject + " to the version in the cluster\n\n" +
		"The API server refused an edit and a push together. These fields of the push were dropped:\n\n" +
		strings.Join(lines, "\n")
}

// dropFallBackIfForeign drops the write at i that puts objects back, when the fetch before it found a commit somebody
// else pushed: that one may correct them. The objects are merged ones again, so an apply that still refuses one puts it
// back then.
func (l *branchWorkerEventLoop) dropFallBackIfForeign(i int, tipBefore string) bool {
	write := l.pendingWrites[i]
	if len(write.fallBack) == 0 || l.w.inbox.lastTip() == tipBefore || !l.w.inbox.foreignPending() {
		return false
	}
	l.fallBackNotMade(l.removeAt(i), errFallBackOvertaken)
	return true
}

// errFallBackOvertaken ends a write that puts objects back, when somebody pushed another version of one meanwhile.
var errFallBackOvertaken = errors.New("somebody pushed meanwhile, and that commit is applied first")

// fallBackNotMade settles a write that was to put objects back and will not be made. They are merged objects as before, so
// an apply that still refuses one puts it back then.
func (l *branchWorkerEventLoop) fallBackNotMade(write PendingWrite, cause error) {
	for key, merged := range l.mergedObjects {
		if slices.ContainsFunc(write.fallBack, func(o mergedObject) bool { return o.seq == merged.seq }) {
			merged.fallingBack = false
			l.mergedObjects[key] = merged
		}
	}
	l.w.Log.Info(
		"Not putting refused objects back yet",
		"branch",
		l.w.Branch,
		"gitTarget",
		write.GitTargetNamespace+"/"+write.GitTargetName,
		"objects",
		len(write.fallBack),
		"reason",
		cause.Error(),
	)
}

// checkFallBack fails a write that puts objects back with errFallBackOvertaken when the tree holds another version of one
// than the tree the write was first planned on: a replay after somebody pushed, which can be the correction.
func (wb *writeBatch) checkFallBack(write *PendingWrite) error {
	if len(write.fallBack) == 0 {
		return nil
	}
	held := map[string]string{}
	for _, upsert := range write.resyncActions.upserts {
		held[objectKey(upsert.Resource)] = wb.documentOf(upsert.Object)
	}
	if write.replacedByFallBack == nil {
		write.replacedByFallBack = held
		return nil
	}
	if !maps.Equal(held, write.replacedByFallBack) {
		return errFallBackOvertaken
	}
	return nil
}

// documentOf is what the folder holds of an object, as JSON: as its kustomization renders it, when one does. Empty when it
// holds none, or one that cannot be read.
func (wb *writeBatch) documentOf(object *unstructured.Unstructured) string {
	id, ok := manifestIdentity(object)
	if !ok {
		return ""
	}
	var held map[string]any
	if dm := wb.store.ByManifestIdentity[id]; dm != nil {
		at := wb.docLoc[dm]
		held = heldObject(wb.contentByPath[at.FilePath], at.DocumentIndex, dm)
	} else if generated := wb.store.GeneratedObjectsFor(object); len(generated) == 1 {
		held = generated[0].Rendered.Object
	}
	raw, err := json.Marshal(held)
	if err != nil || held == nil {
		return ""
	}
	return string(raw)
}

func (l *branchWorkerEventLoop) countMerged(outcome string) {
	if telemetry.ApplyMergedObjectsTotal != nil {
		telemetry.ApplyMergedObjectsTotal.Add(context.WithoutCancel(l.w.ctx), 1,
			metric.WithAttributes(l.w.gitBranchAttrs(attribute.String("outcome", outcome))...))
	}
}
