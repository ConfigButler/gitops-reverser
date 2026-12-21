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
// to be written (writesWhole), which would write over the edits that wait; and when the push took the folder away,
// which the worker makes again first.
func (l *branchWorkerEventLoop) asksFirst(state *applierState, now time.Time) bool {
	tip := l.w.inbox.lastTip()
	return state.reports != nil && state.foreign && state.inflight == nil && tip != "" && !l.stopping &&
		!now.Before(state.retryAt) && l.barrierHold(state) == "" && !state.writesWhole() &&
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

// writesWhole reports whether the next request has the whole folder written, as Git has it: nothing says what a push
// changed. The edits that wait are pushed first, so that what is written holds them.
func (s *applierState) writesWhole() bool {
	return s.movesObjects() || s.beforeNotBuilt
}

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
	if err != nil || state.writesWhole() {
		return out
	}
	out.Before = filesChangedBy(l.filesBefore(state), files)
	out.Err = l.knownObjects(state, commit, out)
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

// knownObjects says of every object of the applier's folders that GitOps Reverser follows what Git and the cluster agree
// on (protocol.Request.Known), and what they agreed on at the commit that was applied last where that is another version
// (Unfinished). An object that commit holds and nobody saw in the cluster is there with its name.
func (l *branchWorkerEventLoop) knownObjects(state *applierState, commit string, out *RequestFiles) error {
	for _, key := range l.followedBy(state) {
		o := l.followed[key]
		known, err := o.known(o.common())
		if err != nil {
			return fmt.Errorf("%s: %w", o.identifier.String(), err)
		}
		out.Known = append(out.Known, known)
		if state.reports.applied == nil {
			continue
		}
		unfinished, err := o.unfinished()
		if err != nil {
			return fmt.Errorf("%s: %w", o.identifier.String(), err)
		}
		out.Unfinished = append(out.Unfinished, unfinished...)
	}
	return l.knownUnseen(state, commit, out)
}

// knownUnseen adds the objects of a commit that GitOps Reverser follows and nobody saw in the cluster.
func (l *branchWorkerEventLoop) knownUnseen(state *applierState, commit string, out *RequestFiles) error {
	objects := l.w.appliedObjects(state, commit)
	for _, target := range state.targets {
		collections := l.collectionsOf(target.ref)
		for _, object := range objects {
			id, known := l.identifierIn(target, object)
			key := versionKey{target: target.ref, object: clusterObject{target.cluster, objectKey(id)}}
			if !known || l.followed[key] != nil || !followsByName(collections, id) {
				continue
			}
			named, err := json.Marshal((&followedObject{
				identifier: id, apiVersion: object.GetAPIVersion(), kind: object.GetKind(),
			}).named())
			if err != nil {
				return err
			}
			out.Known = append(out.Known, named)
		}
	}
	return nil
}

// followedBy are the followed objects of the applier's folders, in order.
func (l *branchWorkerEventLoop) followedBy(state *applierState) []versionKey {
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
	return keys
}

// agreedNow is what Git and the cluster agree on of each object of the applier's folders.
func (l *branchWorkerEventLoop) agreedNow(state *applierState) map[versionKey]*clusterVersion {
	agreed := map[versionKey]*clusterVersion{}
	if state.reports != nil {
		for _, key := range l.followedBy(state) {
			agreed[key] = l.followed[key].common()
		}
	}
	return agreed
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
	object := objectOfRef(ref)
	for _, target := range state.targets {
		id, known := l.identifierIn(target, object)
		key := versionKey{target: target.ref, object: clusterObject{target.cluster, objectKey(id)}}
		if known && (l.followed[key] != nil || followsByName(l.collectionsOf(target.ref), id)) {
			return key, true
		}
	}
	return versionKey{}, false
}

// objectOfRef is an object with nothing but what names it.
func objectOfRef(ref protocol.ObjectRef) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: map[string]any{}}
	object.SetAPIVersion(ref.APIVersion)
	object.SetKind(ref.Kind)
	object.SetNamespace(ref.Namespace)
	object.SetName(ref.Name)
	return object
}

// identifierOfRef is the identifier of an object that keyOfRef found.
func (l *branchWorkerEventLoop) identifierOfRef(key versionKey, ref protocol.ObjectRef) itypes.ResourceIdentifier {
	if o := l.followed[key]; o != nil {
		return o.identifier
	}
	id, _ := l.identifierIn(branchTarget{ref: key.target, cluster: key.object.cluster}, objectOfRef(ref))
	return id
}

// awaitedOf are the encrypted objects that an apply wrote a push to beside an edit that waits (reportedWrites.awaited).
func (l *branchWorkerEventLoop) awaitedOf(state *applierState, wrote AppliedWrites) map[string]string {
	awaited := map[string]string{}
	for _, w := range wrote.Written {
		key, followed := l.keyOfRef(state, w.Object)
		if o := l.followed[key]; followed && o != nil && o.waits() &&
			l.w.contentWriter.isSensitiveIdentifier(o.identifier) {
			awaited[w.UID] = w.Version
		}
	}
	return awaited
}

// refusedObjects are the objects of a refused collection with an edit that is neither in Git nor on its way: those that
// GitOps Reverser refused to write.
func (l *branchWorkerEventLoop) refusedObjects(refusal refusalKey) []protocol.ObjectRef {
	var refs []protocol.ObjectRef
	for key, o := range l.followed {
		if key.target != refusal.target || !l.stranded(key) || len(o.cuts) > 0 ||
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
			l.appliedLast(state, &appliedTree{commit: l.w.inbox.lastTip(), folder: state.reports.applied.folder}, nil)
		}
	}
}

// noteConverged records that the applier applied tip already, for one whose last commit is not known. With the snapshots
// of its GitTargets in Git, that is what the cluster was made of. Before that it records nothing and reports false: the
// converge then stays pending until the barrier lets go. Answered without a record, it would leave the next push to be
// compared with no commit, and a push compared with nothing can only add fields.
func (l *branchWorkerEventLoop) noteConverged(state *applierState, tip string) bool {
	if state.reports == nil || state.reports.applied != nil || state.folder == nil {
		return true
	}
	if l.barrierHold(state) != "" {
		return false
	}
	l.appliedLast(state, &appliedTree{commit: tip, folder: *state.folder}, nil)
	return true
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
	switch {
	case succeeded:
		state.beforeNotBuilt = false
	case res.Cause == string(protocol.CauseBeforeNotBuilt):
		state.beforeNotBuilt = true
	}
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
	l.putBack(state, attempt, refused, pushTakenBack)
	l.putBack(state, attempt, deleted, fileKept)
	if succeeded && attempt.tree != nil {
		l.appliedLast(state, attempt.tree, attempt.agreed)
	}
}

// appliedLast records that a commit is applied, with what Git and the cluster agree on of each object there: agreed, and
// what they agree on now for an object that is not in it.
func (l *branchWorkerEventLoop) appliedLast(
	state *applierState, tree *appliedTree, agreed map[versionKey]*clusterVersion,
) {
	state.reports.applied = tree
	for _, key := range l.followedBy(state) {
		o := l.followed[key]
		v, known := agreed[key]
		if !known {
			v = o.agreed
		}
		o.appliedAt(v)
		l.forgetWhenGone(key)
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
// the commit of its edit, which writes it whole.
func (l *branchWorkerEventLoop) putBack(state *applierState, attempt *inflightAttempt, objects []protocol.Kept,
	message func(edited string, objects []protocol.Kept) string) {
	if len(objects) == 0 || state.reports.applied == nil {
		return
	}
	before, now := l.gitObjects(state, state.reports.applied), l.gitObjects(state, attempt.tree)
	for _, target := range state.targets {
		var kept []protocol.Kept
		var actions resyncActions
		back := map[versionKey]*clusterVersion{}
		var editors []string
		for _, k := range objects {
			key, followed := l.keyOfRef(state, k.Object)
			if !followed || key.target != target.ref {
				continue
			}
			object := l.lastInGit(key, before[identityOf(k.Object)], attempt.sent[key])
			if l.putBackOne(&actions, key, object, now[identityOf(k.Object)]) {
				kept = append(kept, k)
				editors = append(editors, l.editorsOf(state, k.Object))
				if k.Reason == protocol.KeptNotDeleted {
					back[key] = attempt.sent[key] // Git does not have it until this write is in
					l.rememberFile(key, back[key], object)
				}
			}
		}
		if len(kept) > 0 {
			l.putBackIn(target.ref, &actions, back, message(byWhom(editors), kept))
		}
	}
}

// rememberFile remembers the file of an object that is to come back, and that had the version (versionLine.keptFile).
func (l *branchWorkerEventLoop) rememberFile(key versionKey, version *clusterVersion, file *unstructured.Unstructured) {
	o := l.followed[key]
	if o == nil || version == nil {
		return
	}
	if raw, err := file.MarshalJSON(); err == nil {
		o.keptFile = &clusterVersion{uid: version.uid, object: raw}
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

// lastInGit is an object as Git had it before the push, empty when it did not: before, as the commit that was applied
// last has it, with what Git and the cluster agreed on since. version is what they agreed on when the push was applied.
func (l *branchWorkerEventLoop) lastInGit(
	key versionKey, before *unstructured.Unstructured, version *clusterVersion,
) *unstructured.Unstructured {
	o, had := l.followed[key], version.desired()
	switch {
	case before == nil && o != nil && o.keptFile != nil:
		return &unstructured.Unstructured{Object: o.keptFile.decoded()}
	case before == nil:
		return &unstructured.Unstructured{Object: had}
	case o == nil || had == nil || !o.ahead || o.applied == nil:
		return before.DeepCopy()
	}
	since := fieldmerge.Diff(o.applied.desired(), had, o.declared)
	return &unstructured.Unstructured{Object: since.Apply(had, before.Object)}
}

// putBackIn decides a write of objects in the folder of one GitTarget, ahead of the writes that wait. back are the
// versions it brings back to Git.
func (l *branchWorkerEventLoop) putBackIn(target itypes.ResourceReference,
	actions *resyncActions, back map[versionKey]*clusterVersion, message string) {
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
	write.CommitMessage, write.putsBack = message, true
	l.decide(*write)
	for key, version := range back {
		if o := l.followed[key]; o != nil {
			o.cutFirst(l.decisions, version)
		}
	}
	if last := len(l.pendingWrites) - 1; last > 0 {
		ahead := l.pendingWrites[last]
		l.pendingWrites = slices.Insert(l.pendingWrites[:last:last], 0, ahead)
		l.commitAgain()
		l.refill()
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
