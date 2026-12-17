// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// A push in a folder that folder-apply applies (docs/spec/merge-edits-by-field.md). The order is: apply first, then
// push. folder-apply puts what somebody pushed in the objects as they are in the cluster, with the edits that wait here,
// and only then do those edits go to Git. So Git gets an edit and a push together once the API server accepted the two.
//
// Each request says what the push changed (protocol.Request.Before): the files as they were at the commit that was
// applied last. That commit stays the same until an apply succeeds, so a push is not lost when an apply fails, or when
// somebody pushes again. This worker's own pushes move it along, since the cluster has what they hold.

// appliedTree is the commit that the cluster was made of last, with what the applier took of it.
type appliedTree struct {
	commit string
	folder requestFolder
}

// asksFirst reports whether a push found in Git is to be applied by state before anything is pushed. It is not when it
// waits for its next try, so that a folder that cannot be applied holds nobody's edit back; when the whole folder has
// to be written (movesObjects), which would write over the edits that wait; and when the push took the folder away,
// which the worker makes again first.
func (l *branchWorkerEventLoop) asksFirst(state *applierState, now time.Time) bool {
	tip := l.w.inbox.lastTip()
	return state.reports != nil && state.foreign && state.inflight == nil && tip != "" && !l.stopping &&
		!now.Before(state.retryAt) && l.barrierHold(state) == "" && !state.movesObjects() &&
		(state.folder == nil || l.w.folderInCommit(tip, state.folder.path) == nil)
}

// pushWaits reports whether a push to Git waits for an apply: somebody pushed, and folder-apply is asked first. Or for
// the events of what the last apply wrote: until they are here, a write of a whole object would leave that out.
func (l *branchWorkerEventLoop) pushWaits(now time.Time) bool {
	return l.mayAskFirst() && l.w.inbox.foreignPending() ||
		slices.ContainsFunc(l.sortedAppliers(), func(ref ApplierRef) bool {
			state := l.appliers[ref]
			return l.asksFirst(state, now) || !l.stopping && state.reports.awaits(now)
		})
}

// mayAskFirst reports whether a commit that is found now can be one that folder-apply applies first.
func (l *branchWorkerEventLoop) mayAskFirst() bool {
	return !l.stopping && slices.ContainsFunc(l.sortedAppliers(), func(ref ApplierRef) bool {
		state := l.appliers[ref]
		return state.reports != nil && state.inflight == nil && l.barrierHold(state) == ""
	})
}

// errPushWaits ends a publication that found a commit somebody else pushed, which folder-apply applies first. The
// writes are on top of that commit already, and stay pending.
var errPushWaits = errors.New("somebody pushed meanwhile, and that commit is applied first")

// movesObjects reports whether the applier puts its objects somewhere else than at its last apply: another namespace,
// or another folder. Nothing that a push changed says so, and the whole folder has to be written.
func (s *applierState) movesObjects() bool {
	if s.reports == nil || s.reports.applied == nil || s.folder == nil {
		return false
	}
	was := s.reports.applied.folder
	return was.path != s.folder.path || was.targetNamespace != s.folder.targetNamespace
}

// requestFiles reads what a request to the applier carries, for commit: nil for an applier that does not build from
// the request. refusals are the refused edits it is asked to put back.
func (l *branchWorkerEventLoop) requestFiles(
	state *applierState, commit string, refusals map[refusalKey]unsentRefusal,
) *RequestFiles {
	if state.reports == nil {
		return nil
	}
	if state.folder == nil {
		return &RequestFiles{Err: errFolderNotPublished}
	}
	files, err := l.w.sourceFiles(commit, *state.folder)
	out := &RequestFiles{Path: state.folder.path, Ignore: state.folder.ignore,
		TargetNamespace: state.folder.targetNamespace, Files: files, Err: err}
	if err != nil || state.movesObjects() {
		return out
	}
	out.Before = filesChangedBy(l.filesBefore(state), files)
	out.Known, out.Err = l.knownObjects(state, commit)
	for key := range refusals {
		out.Reapply = append(out.Reapply, l.refusedObjects(key)...)
	}
	return out
}

// filesBefore are the files of the commit that was applied last, none when nothing is known of it: every object then
// counts as new to the cluster, and what the cluster has otherwise than Git had is kept all the same.
func (l *branchWorkerEventLoop) filesBefore(state *applierState) map[string][]byte {
	applied := state.reports.applied
	if applied == nil {
		return nil
	}
	files, err := l.w.sourceFiles(applied.commit, applied.folder)
	if err != nil {
		l.w.Log.Info("Cannot read the commit that was applied last; what left the folder since is not deleted",
			"branch", l.w.Branch, "applier", state.ref.String(), "commit", applied.commit, "error", err.Error())
		return nil
	}
	return files
}

// filesChangedBy are the files that differ between two lists, as before has them: nil for one that only after has.
func filesChangedBy(before, after map[string][]byte) map[string][]byte {
	changed := map[string][]byte{}
	for p, content := range before {
		if now, held := after[p]; !held || !bytes.Equal(now, content) {
			changed[p] = content
		}
	}
	for p := range after {
		if _, had := before[p]; !had {
			changed[p] = nil
		}
	}
	return changed
}

// knownObjects are the versions that Git had too of every object of the applier's folders that GitOps Reverser follows
// (protocol.Request.Known), and the names of those that commit holds and nobody saw in the cluster.
func (l *branchWorkerEventLoop) knownObjects(state *applierState, commit string) ([]json.RawMessage, error) {
	var out []json.RawMessage
	keys := make([]versionKey, 0, len(l.followed))
	for key := range l.followed {
		if state.applies(key.target) {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b versionKey) int {
		return cmp.Or(
			strings.Compare(a.object.object, b.object.object),
			strings.Compare(a.target.String(), b.target.String()),
		)
	})
	for _, key := range keys {
		o := l.followed[key]
		var declared *fieldmerge.Declaration
		if o.waits {
			declared = l.declarationFor(key, o)
		}
		known, err := o.known(declared)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", o.identifier.String(), err)
		}
		out = append(out, known)
	}
	objects := l.w.appliedObjects(state, commit)
	for _, target := range state.targets {
		collections := l.collectionsOf(target.ref)
		for _, object := range objects {
			id, known := l.identifierIn(target, object)
			key := versionKey{target: target.ref, object: clusterObject{target.cluster, objectKey(id)}}
			if !known || l.followed[key] != nil || !followsByName(collections, id) {
				continue
			}
			o := followedObject{identifier: id, apiVersion: object.GetAPIVersion(), kind: object.GetKind()}
			named, err := json.Marshal(o.named())
			if err != nil {
				return nil, err
			}
			out = append(out, named)
		}
	}
	return out, nil
}

// applies reports whether a GitTarget names the applier.
func (s *applierState) applies(target itypes.ResourceReference) bool {
	return slices.ContainsFunc(s.targets, func(listed branchTarget) bool { return listed.ref == target })
}

// appliedObjects are the objects that the applier makes of commit, as far as the tree says.
func (w *BranchWorker) appliedObjects(state *applierState, commit string) []*unstructured.Unstructured {
	applier, observed := w.observedApplierOf(state.ref.ApplierClaim)
	if !observed {
		return nil
	}
	g, err := w.graphOf(commit)
	if err != nil {
		return nil
	}
	return g.AppliedObjects(applier)
}

// identifierIn is an object's identifier in the cluster of a GitTarget, when that serves its kind.
func (l *branchWorkerEventLoop) identifierIn(target branchTarget, object *unstructured.Unstructured) (
	itypes.ResourceIdentifier, bool,
) {
	gvk := object.GroupVersionKind()
	lookup := l.w.mapperForCluster(target.cluster)
	if lookup == nil {
		return itypes.ResourceIdentifier{}, false
	}
	record, known := lookup.ByGVK(gvk)
	namespace := object.GetNamespace()
	if record.Identity.Scope == typeset.ScopeCluster {
		namespace = "" // kustomize can put one on a custom resource that has none
	}
	return itypes.NewResourceIdentifier(gvk.Group, gvk.Version, record.Identity.GVR.Resource, namespace,
		object.GetName()), known
}

// collectionsOf is what a GitTarget watches, nothing in a worker that is not told.
func (l *branchWorkerEventLoop) collectionsOf(target itypes.ResourceReference) []itypes.CollectionKey {
	if l.w.followedCollections == nil {
		return nil
	}
	return l.w.followedCollections(target)
}

// followsByName reports whether an object that nobody saw is followed once it is there. One that a label selector has
// to pick is not known to be: the labels it has in the cluster decide.
func followsByName(collections []itypes.CollectionKey, id itypes.ResourceIdentifier) bool {
	return slices.ContainsFunc(collections, func(c itypes.CollectionKey) bool {
		return c.LabelSelector == "" && c.Matches(id)
	})
}

// keyOfRef finds an object that folder-apply named, among those GitOps Reverser follows or could follow.
func (l *branchWorkerEventLoop) keyOfRef(state *applierState, ref protocol.ObjectRef) (versionKey, bool) {
	object := &unstructured.Unstructured{Object: map[string]any{}}
	object.SetAPIVersion(ref.APIVersion)
	object.SetKind(ref.Kind)
	object.SetNamespace(ref.Namespace)
	object.SetName(ref.Name)
	for _, target := range state.targets {
		id, known := l.identifierIn(target, object)
		key := versionKey{target: target.ref, object: clusterObject{target.cluster, objectKey(id)}}
		if known && (l.followed[key] != nil || followsByName(l.collectionsOf(target.ref), id)) {
			return key, true
		}
	}
	return versionKey{}, false
}

// followedOf are the objects that GitOps Reverser follows of what an apply wrote and deleted, by uid, with the version it
// wrote last.
func (l *branchWorkerEventLoop) followedOf(state *applierState, wrote AppliedWrites) map[string]string {
	followed := map[string]string{}
	for _, w := range wrote.Written {
		if _, ok := l.keyOfRef(state, w.Object); ok {
			followed[w.UID] = w.Version
		}
	}
	for _, o := range l.followed {
		if o.live != nil && slices.Contains(wrote.Deleted, o.live.uid) {
			followed[o.live.uid] = ""
		}
	}
	return followed
}

// refusedObjects are the objects of a refused collection with an edit that is neither in Git nor on its way: those that
// GitOps Reverser refused to write.
func (l *branchWorkerEventLoop) refusedObjects(refusal refusalKey) []protocol.ObjectRef {
	onTheirWay := map[versionKey]bool{}
	for _, event := range l.waitingEvents() {
		onTheirWay[versionKeyOf(event)] = true
	}
	var refs []protocol.ObjectRef
	for key, o := range l.followed {
		if key.target != refusal.target || !o.waits || onTheirWay[key] ||
			(refusal.collection != itypes.CollectionKey{} && !refusal.collection.Matches(o.identifier)) {
			continue
		}
		refs = append(refs, protocol.ObjectRef{APIVersion: o.apiVersion, Kind: o.kind,
			Namespace: o.identifier.Namespace, Name: o.identifier.Name})
	}
	slices.SortFunc(refs, func(a, b protocol.ObjectRef) int { return strings.Compare(a.String(), b.String()) })
	return refs
}

// waitingEvents are the edits in the open commit windows and in the writes that are not published, oldest first.
func (l *branchWorkerEventLoop) waitingEvents() []Event {
	var events []Event
	for i := range l.pendingWrites {
		events = append(events, l.pendingWrites[i].Events...)
	}
	for _, window := range l.windows.all() {
		events = append(events, window.orderedEvents()...)
	}
	return slices.DeleteFunc(events, func(event Event) bool { return event.overtaken })
}

// ownPushApplied moves the commit that was applied last along with a push of this worker's own: the cluster has what it
// holds. Not while somebody else's push before it still waits for an apply.
func (l *branchWorkerEventLoop) ownPushApplied(before string) {
	if l.w.inbox.foreignPending() {
		return
	}
	for _, state := range l.appliers {
		if state.reports != nil && state.reports.applied != nil && !state.foreign &&
			state.reports.applied.commit == before {
			state.reports.applied.commit = l.w.inbox.lastTip()
		}
	}
}

// noteConverged records that the applier applied tip already, for one whose last commit is not known. With the snapshots
// of its GitTargets in Git, that is what the cluster was made of.
func (l *branchWorkerEventLoop) noteConverged(state *applierState, tip string) {
	if state.reports != nil && state.reports.applied == nil && state.folder != nil && l.barrierHold(state) == "" {
		state.reports.applied = &appliedTree{commit: tip, folder: *state.folder}
	}
}

// passedBy moves the commit that was applied last along with moves of the remote that change nothing the applier
// applies.
func (s *applierState) passedBy(moves []incomingMove) {
	if s.reports == nil || s.reports.applied == nil || s.foreign {
		return
	}
	for _, m := range moves {
		if m.from == s.reports.applied.commit {
			s.reports.applied.commit = m.to
		}
	}
}

// What a push did not get, the what label of apply_push_dropped_total.
const (
	pushDroppedField   = "field"
	pushDroppedObject  = "object"
	pushDroppedRefused = "refused"
)

// settlePush takes the answer of an apply to Git: what it kept of the edits, and what it could not write. Each run of
// one push names what it kept again, so that is counted once the push succeeds.
func (l *branchWorkerEventLoop) settlePush(state *applierState, attempt *inflightAttempt, res ApplyResult) {
	if state.reports == nil || !res.Outcome.Operated() {
		return
	}
	succeeded := res.Outcome == ApplySucceeded
	var refused, deleted []protocol.Kept
	for _, kept := range res.Wrote.Kept {
		log := l.w.Log.WithValues("branch", l.w.Branch, "applier", state.ref.String(), "object", kept.Object.String(),
			"editedBy", l.editorsOf(state, kept.Object))
		switch {
		case kept.Reason == protocol.KeptRefused:
			log.Info("The API server refused a push and an edit of one object together; the push to it is taken back",
				"droppedFields", kept.Fields, "reason", errString(res.Err))
			l.countDropped(pushDroppedRefused)
			refused = append(refused, kept)
		case !succeeded:
		case kept.Reason == protocol.KeptFieldsEdited:
			log.Info("A push and an edit changed the same fields; the edit stays", "droppedFields", kept.Fields)
			l.countDropped(pushDroppedField)
		case kept.Reason == protocol.KeptDeleted, kept.Reason == protocol.KeptRecreated:
			log.Info("A push changed an object that somebody deleted; it stays as it is in the cluster",
				"reason", string(kept.Reason))
			l.countDropped(pushDroppedObject)
		case kept.Reason == protocol.KeptNotDeleted:
			log.Info("A push deleted an object that somebody edited; it is kept, and its file comes back")
			deleted = append(deleted, kept)
		}
	}
	l.putBack(state, attempt.tree, refused, pushTakenBack)
	l.putBack(state, attempt.tree, deleted, fileKept)
	if succeeded && attempt.tree != nil {
		l.notePushed(state, attempt.tree, res.Wrote.Kept)
		state.reports.applied = attempt.tree
	}
}

// notePushed records of each object that an edit kept from a push that Git has the push all the same (pushed).
func (l *branchWorkerEventLoop) notePushed(state *applierState, tree *appliedTree, kept []protocol.Kept) {
	var before, after map[string]*unstructured.Unstructured
	for _, k := range kept {
		key, followed := l.keyOfRef(state, k.Object)
		if k.Reason != protocol.KeptFieldsEdited || !followed {
			continue
		}
		if after == nil {
			before, after = l.gitObjects(state, state.reports.applied), l.gitObjects(state, tree)
		}
		if now := after[identityOf(k.Object)]; now != nil {
			var was map[string]any
			if object := before[identityOf(k.Object)]; object != nil {
				was = object.Object
			}
			l.pushed(key, was, now.Object)
		}
	}
}

// gitObjects are the objects that the applier makes of a tree, by identity; none of no tree.
func (l *branchWorkerEventLoop) gitObjects(
	state *applierState,
	tree *appliedTree,
) map[string]*unstructured.Unstructured {
	out := map[string]*unstructured.Unstructured{}
	if tree == nil {
		return out
	}
	for _, object := range l.w.appliedObjects(state, tree.commit) {
		out[depgraph.ObjectIdentity(object.GetAPIVersion(), object.GetKind(), object.GetNamespace(), object.GetName())] = object
	}
	return out
}

func identityOf(ref protocol.ObjectRef) string {
	return depgraph.ObjectIdentity(ref.APIVersion, ref.Kind, ref.Namespace, ref.Name)
}

// pushTakenBack is the message of a commit that takes a push to objects back: the one place in the history that says
// where the pushed values went.
func pushTakenBack(edited string, objects []protocol.Kept) string {
	lines := make([]string, len(objects))
	for i, kept := range objects {
		lines[i] = fmt.Sprintf("- %s: %s", kept.Object.String(), strings.Join(kept.Fields, ", "))
	}
	return fmt.Sprintf("Take back the push to %s\n\nThe API server refused it together with an edit%s. "+
		"These fields of the push were dropped:\n\n%s", namesOf(objects), edited, strings.Join(lines, "\n"))
}

// fileKept is the message of a commit that makes the files of objects again.
func fileKept(edited string, objects []protocol.Kept) string {
	return fmt.Sprintf(
		"Keep %s: it was edited while its deletion was applied\n\nThe edit%s follows in a commit of its "+
			"own. Delete the object again to have it gone.",
		namesOf(objects),
		edited,
	)
}

// namesOf names the one object, or says how many there are.
func namesOf(objects []protocol.Kept) string {
	if len(objects) == 1 {
		return objects[0].Object.String()
	}
	return fmt.Sprintf("%d objects", len(objects))
}

// editorsOf is who made the edits of an object that wait, comma-separated.
func (l *branchWorkerEventLoop) editorsOf(state *applierState, ref protocol.ObjectRef) string {
	key, followed := l.keyOfRef(state, ref)
	var names []string
	for _, event := range l.waitingEvents() {
		if name := event.UserInfo.Username; followed && versionKeyOf(event) == key && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

// putBack decides a write that puts objects back as Git had them before the push, ahead of every write that waits, so
// that the edits follow on top of it. One that Git did not have before is taken out again. An encrypted one is left to
// the commit of its edit, which writes it whole. tree is the commit that was applied.
func (l *branchWorkerEventLoop) putBack(state *applierState, tree *appliedTree, objects []protocol.Kept,
	message func(edited string, objects []protocol.Kept) string) {
	if len(objects) == 0 || state.reports.applied == nil {
		return
	}
	before, now := l.gitObjects(state, state.reports.applied), l.gitObjects(state, tree)
	for _, target := range state.targets {
		var kept []protocol.Kept
		var actions resyncActions
		var settles []settledEdit
		var editors []string
		for _, k := range objects {
			key, followed := l.keyOfRef(state, k.Object)
			if !followed || key.target != target.ref {
				continue
			}
			object, git := l.lastInGit(key, before[identityOf(k.Object)])
			if k.Reason == protocol.KeptNotDeleted && l.followed[key] != nil {
				// Git does not have it any more, until this write is in.
				settles = append(settles, git...)
				l.setGit(key, nil)
			}
			if l.putBackOne(&actions, key, object, now[identityOf(k.Object)]) {
				kept = append(kept, k)
				editors = append(editors, l.editorsOf(state, k.Object))
			}
		}
		if len(kept) > 0 {
			l.putBackIn(target.ref, &actions, settles, message(byWhom(editors), kept))
		}
	}
}

// byWhom is " by " and the editors, each once, and nothing when nobody is known.
func byWhom(editors []string) string {
	slices.Sort(editors)
	editors = slices.DeleteFunc(slices.Compact(editors), func(by string) bool { return by == "" })
	if len(editors) == 0 {
		return ""
	}
	return " by " + strings.Join(editors, ", ")
}

// putBackOne adds to actions what puts an object back: before, as Git had it, or taking out pushed, which Git did not
// have. It reports whether there is anything to do.
func (l *branchWorkerEventLoop) putBackOne(
	actions *resyncActions, key versionKey, before, pushed *unstructured.Unstructured,
) bool {
	id := l.identifierOf(key, before, pushed)
	switch {
	case l.w.contentWriter.isSensitiveIdentifier(id):
		return false
	case before.Object != nil:
		actions.upserts = append(actions.upserts, manifestanalyzer.DesiredResource{Resource: id, Object: before})
	case pushed != nil:
		identity, _ := manifestIdentity(pushed)
		actions.deletes = append(actions.deletes, resyncDelete{resource: id, identity: identity})
	default:
		return false
	}
	return true
}

// identifierOf is the identifier of a followed object, or of one that Git has or had, as before and pushed are.
func (l *branchWorkerEventLoop) identifierOf(key versionKey, before, pushed *unstructured.Unstructured,
) itypes.ResourceIdentifier {
	if o := l.followed[key]; o != nil {
		return o.identifier
	}
	object := before
	if object.Object == nil && pushed != nil {
		object = pushed
	}
	id, _ := l.identifierIn(branchTarget{ref: key.target, cluster: key.object.cluster}, object)
	return id
}

// lastInGit is an object as Git had it last together with the cluster, and what a write of it settles. before is it at
// the commit that was applied last, nil for none. A later push can be in the cluster too, when its apply failed on
// another object: then it is the version of the cluster.
func (l *branchWorkerEventLoop) lastInGit(key versionKey, before *unstructured.Unstructured) (
	*unstructured.Unstructured, []settledEdit,
) {
	object := &unstructured.Unstructured{}
	if before != nil {
		object = before.DeepCopy()
	}
	o := l.followed[key]
	if o == nil || o.inGit() == nil {
		return object, nil
	}
	git := o.inGit()
	had := git.decoded()
	if had != nil && before != nil && len(fieldmerge.Kept(object.Object, had, l.declarationFor(key, o))) > 0 {
		object = &unstructured.Unstructured{Object: git.decoded()}
	}
	return object, []settledEdit{{key: key, uid: git.uid, whole: true, after: had}}
}

// putBackIn decides a write of objects in the folder of one GitTarget, ahead of the writes that wait.
func (l *branchWorkerEventLoop) putBackIn(target itypes.ResourceReference,
	actions *resyncActions, settles []settledEdit, message string) {
	log := l.w.Log.WithValues("branch", l.w.Branch, "gitTarget", target.String(),
		"objects", len(actions.upserts)+len(actions.deletes))
	req := &ResyncRequest{GitTargetName: target.Name, GitTargetNamespace: target.Namespace}
	write, err := l.w.buildResyncPendingWrite(l.w.ctx, req, &ResyncStats{})
	if err != nil {
		log.Error(err, "Cannot put objects back as Git had them; Git keeps the push")
		return
	}
	if write.Target().Suspend {
		log.Info("Not putting objects back as Git had them: the GitTarget is suspended")
		return
	}
	// Decided already: these objects, and no sweep.
	write.actionsDecided, write.resyncActions = true, actions
	write.CommitMessage, write.putsBack, write.settles = message, true, settles
	l.decide(*write)
	if last := len(l.pendingWrites) - 1; last > 0 {
		ahead := l.pendingWrites[last]
		l.pendingWrites = slices.Insert(l.pendingWrites[:last:last], 0, ahead)
		l.commitAgain()
	}
	l.w.wakeApplier() // the wake that settled the apply may be past committing
}

// commitAgain has every pending write committed again, in order, on the tip of the remote.
func (l *branchWorkerEventLoop) commitAgain() {
	for i := range l.pendingWrites {
		l.pendingWrites[i].committedOnce = false
	}
	l.w.markCheckoutReset()
	l.w.invalidateBase("the pending writes are committed again")
}

// dropOvertaken drops the writes that are not published and that an apply of what somebody pushed makes out of date.
// The answer to it says anew which objects have to be put back, and a snapshot holds the versions before the push, so a
// fresh one is asked for.
func (l *branchWorkerEventLoop) dropOvertaken() {
	dropped := false
	for i := len(l.pendingWrites) - 1; i >= 0; i-- {
		switch write := &l.pendingWrites[i]; {
		case write.putsBack:
			l.removeAt(i)
		case write.origin.replaceable():
			l.discardDecided(i)
		default:
			continue
		}
		dropped = true
	}
	if dropped {
		l.commitAgain()
	}
}

func (l *branchWorkerEventLoop) countDropped(what string) {
	if telemetry.ApplyPushDroppedTotal != nil {
		telemetry.ApplyPushDroppedTotal.Add(context.WithoutCancel(l.w.ctx), 1,
			metric.WithAttributes(l.w.gitBranchAttrs(attribute.String("what", what))...))
	}
}
