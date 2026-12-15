// SPDX-License-Identifier: Apache-2.0

package git

import (
	"slices"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/judge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// An applier that reports its writes (docs/future/folder-apply-plan.md, "Telling the applier's
// writes from edits"): a FolderApplyClaim's FolderApplier streams, for each apply, the (uid,
// resourceVersion) of every write it makes. Its writes are then told from edits by that report, not
// by audit. A live event of an object it applies goes to the applier's judge instead of
// judgeAuthor's audit check, and waits there while the judge cannot decide it yet: during an apply,
// every object of the folders the applier applies is held until the apply reports its write or ends.
// Nothing is pushed while an apply runs (apply_hold.go), so an edit held meanwhile is mirrored no
// later than it would be anyway.
//
// The judge never decides a held version an edit by default: a write whose answer was lost, or a
// report that broke off, is decided by the applier's record or by content. A version it cannot decide
// stays held, and is neither mirrored nor taken as the applier's.

// ApplyReports is where an applier that reports its writes sends its report, for one applier on one
// branch. The requester feeds Dispatcher the report of each apply it asks for, and reads the objects
// the judge cannot decide from the report alone through a LiveReader it builds over the applier's
// cluster, naming each object's resource with ResourceOf.
type ApplyReports struct {
	// Dispatcher follows the applier's runs and judges each version the worker hands its judge. Its
	// Live and endpoint are the requester's to set.
	Dispatcher *judge.Dispatcher
	// ResourceOf names the resource of an object the worker has seen a version of; false for one it
	// has not.
	ResourceOf func(ref protocol.ObjectRef) (schema.GroupVersionResource, bool)
}

// reportJudge is the judge of one applier that reports its writes, and the live events it holds.
type reportJudge struct {
	judge      *judge.Judge
	dispatcher *judge.Dispatcher

	// mu guards what the judge's goroutines write: verdicts, which the loop takes, and resources and
	// kinds, which the requester reads.
	mu       sync.Mutex
	verdicts []judge.Verdict
	// resources names each object's resource, kinds each resource's kind, from the events seen.
	resources map[judgedObject]schema.GroupVersionResource
	kinds     map[schema.GroupResource]string
	wake      func()

	// waiting are the live events handed to the judge whose verdict has not been taken, by object and
	// version, in the order they came. The loop's alone.
	waiting map[judgedVersion][]Event
}

// judgedObject is an object as the judge keys it: group, kind, namespace and name.
type judgedObject struct {
	group, kind, namespace, name string
}

// judgedVersion is one version of an object, or its deletion.
type judgedVersion struct {
	object  judgedObject
	version string
	deleted bool
}

func judgedObjectOf(ref protocol.ObjectRef) judgedObject {
	group := ""
	if i := strings.IndexByte(ref.APIVersion, '/'); i >= 0 {
		group = ref.APIVersion[:i]
	}
	return judgedObject{group: group, kind: ref.Kind, namespace: ref.Namespace, name: ref.Name}
}

// newReportJudge makes the judge of one applier; wake wakes the loop when a verdict is waiting.
func newReportJudge(wake func()) *reportJudge {
	r := &reportJudge{
		resources: map[judgedObject]schema.GroupVersionResource{},
		kinds:     map[schema.GroupResource]string{},
		waiting:   map[judgedVersion][]Event{},
		wake:      wake,
	}
	r.judge = judge.New(r.verdict)
	r.dispatcher = &judge.Dispatcher{Judge: r.judge}
	return r
}

// verdict takes one verdict from the judge, on whatever goroutine reached it. It does not block.
func (r *reportJudge) verdict(v judge.Verdict) {
	r.mu.Lock()
	r.verdicts = append(r.verdicts, v)
	r.mu.Unlock()
	r.wake()
}

// takeVerdicts returns the verdicts reached since the last call, in order.
func (r *reportJudge) takeVerdicts() []judge.Verdict {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.verdicts
	r.verdicts = nil
	return out
}

// reports is what an apply request carries for this applier.
func (r *reportJudge) reports() *ApplyReports {
	return &ApplyReports{Dispatcher: r.dispatcher, ResourceOf: r.resourceOf}
}

func (r *reportJudge) resourceOf(ref protocol.ObjectRef) (schema.GroupVersionResource, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gvr, ok := r.resources[judgedObjectOf(ref)]
	return gvr, ok
}

// judgedEvent is a live event as the judge takes it: the object, with the version and uid the
// event observed, and whether it is a deletion. ok is false for an event whose kind is not known: a
// deletion that carries no object, of a resource no earlier event showed the kind of.
func (r *reportJudge) judgedEvent(event Event) (*unstructured.Unstructured, judgedVersion, bool) {
	id := event.Identifier
	gr := schema.GroupResource{Group: id.Group, Resource: id.Resource}
	r.mu.Lock()
	defer r.mu.Unlock()
	obj := &unstructured.Unstructured{}
	switch {
	case event.Object != nil && event.Object.GetKind() != "":
		obj = event.Object.DeepCopy()
		r.kinds[gr] = obj.GetKind()
	case r.kinds[gr] != "":
		obj.SetAPIVersion(schema.GroupVersion{Group: id.Group, Version: id.Version}.String())
		obj.SetKind(r.kinds[gr])
		obj.SetNamespace(id.Namespace)
		obj.SetName(id.Name)
	default:
		return nil, judgedVersion{}, false
	}
	obj.SetResourceVersion(event.ResourceVersion)
	if event.UID != "" {
		obj.SetUID(k8stypes.UID(event.UID))
	}
	object := judgedObjectOf(protocol.ObjectRef{
		APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName(),
	})
	r.resources[object] = schema.GroupVersionResource{Group: id.Group, Version: id.Version, Resource: id.Resource}
	deleted := event.Operation == string(itypes.OperationDelete)
	return obj, judgedVersion{object: object, version: event.ResourceVersion, deleted: deleted}, true
}

// hold hands a live event to the judge, and keeps it until its verdict is taken. It reports false
// for an event the judge cannot take (judgedEvent).
func (r *reportJudge) hold(event Event) bool {
	obj, key, ok := r.judgedEvent(event)
	if !ok {
		return false
	}
	r.waiting[key] = append(r.waiting[key], event)
	t := watch.Modified
	switch {
	case key.deleted:
		t = watch.Deleted
	case event.Operation == string(itypes.OperationCreate):
		t = watch.Added
	}
	r.judge.Observe(t, obj)
	return true
}

// release takes the event a verdict is about off the waiting list. ok is false for a verdict on a
// version no event waits for.
func (r *reportJudge) release(v judge.Verdict) (Event, bool) {
	key := judgedVersion{object: judgedObjectOf(v.Object), version: v.Version, deleted: v.Deleted}
	events := r.waiting[key]
	if len(events) == 0 {
		return Event{}, false
	}
	event := events[0]
	if len(events) == 1 {
		delete(r.waiting, key)
	} else {
		r.waiting[key] = events[1:]
	}
	return event, true
}

// drain takes every event still waiting, in no particular order: the applier is gone, and nothing
// will decide them by its report.
func (r *reportJudge) drain() []Event {
	var out []Event
	for key, events := range r.waiting {
		out = append(out, events...)
		delete(r.waiting, key)
	}
	return out
}

// ReportsWrites reports whether an applier of kind tells its writes in a report. Its writes are told
// from edits by that report, not by audit, so it needs no audit route and no username to write as.
func ReportsWrites(kind string) bool {
	return kind == v1alpha3.ApplierKindFolderApplier
}

// reportJudgeFor is the judge of the applier that reports its writes and applies the GitTarget a live
// event is for, in its cluster; nil when there is none.
func (l *branchWorkerEventLoop) reportJudgeFor(event Event) *applierState {
	for _, ref := range l.sortedAppliers() {
		state := l.appliers[ref]
		if state.reports != nil && state.covers(event) && state.appliesIn(event.SourceCluster) {
			return state
		}
	}
	return nil
}

// holdForReport hands a live event to the judge of an applier that reports its writes, and reports
// whether it did: the event then waits for its verdict (takeVerdicts), and does not reach the commit
// window now.
func (l *branchWorkerEventLoop) holdForReport(event Event) bool {
	state := l.reportJudgeFor(event)
	if state == nil {
		return false
	}
	return state.reports.hold(event)
}

// takeVerdicts takes the verdicts the appliers' judges reached, and carries on with each event they
// are about: the applier's write is not mirrored, and asks for a Repair when it wrote over an open
// edit; an edit reaches the commit window, as it would have when it came.
func (l *branchWorkerEventLoop) takeVerdicts() {
	for _, ref := range l.sortedAppliers() {
		state := l.appliers[ref]
		if state.reports == nil {
			continue
		}
		for _, v := range state.reports.takeVerdicts() {
			event, ok := state.reports.release(v)
			if !ok {
				continue
			}
			if v.Author == judge.AuthorApplier {
				l.w.Log.V(1).Info("Judged by the applier's report", "branch", l.w.Branch,
					"object", event.Identifier.String(), "version", v.Version, "rule", string(v.Rule))
				l.applierWrote(event, []*applierState{state})
				continue
			}
			l.mirrorDecided(event)
		}
	}
}

// releaseReports carries on with every event an applier's judge still holds, for an applier no
// GitTarget names any more: each is judged as any other live event.
func (l *branchWorkerEventLoop) releaseReports(state *applierState) {
	if state.reports == nil {
		return
	}
	for _, event := range state.reports.drain() {
		l.mirrorDecided(event)
	}
}

// mirrorDecided mirrors a live event once it is known to be an edit: it is recorded as one, and
// reaches the commit window.
func (l *branchWorkerEventLoop) mirrorDecided(event Event) {
	if l.decideAuthor(event, l.writersOf(event)) {
		return
	}
	if event.Operation == string(itypes.OperationCreate) {
		l.noteCreated(event)
	}
	l.w.liveEdits.Add(1)
	l.appendLiveEvent(event)
}

// relist tells the judge a resync's snapshot was taken: it is judged as a snapshot, so the
// versions the judge kept for events the snapshot stands in for are dropped (judge.Relist). A
// per-type snapshot also drops what the judge kept of an object of its type and namespace that it
// does not list; a whole-GitTarget one drops only what it lists, since the judge names objects by
// kind and the snapshot covers whatever the GitTarget watches.
func (r *reportJudge) relist(req *ResyncRequest) {
	listed := map[string]bool{}
	for _, desired := range req.Desired {
		if desired.UID != "" {
			listed[desired.UID] = true
		}
	}
	var inScope func(group, kind, namespace string) bool
	if req.Scope != nil {
		collection := req.Scope.Collection
		r.mu.Lock()
		kind := r.kinds[schema.GroupResource{Group: collection.Group, Resource: collection.Resource}]
		r.mu.Unlock()
		if kind != "" {
			inScope = func(group, k, namespace string) bool {
				return group == collection.Group && k == kind &&
					(collection.Namespace == "" || namespace == collection.Namespace)
			}
		}
	}
	r.judge.Relist(inScope, listed)
}

// relistReports tells the judge of each applier that reports its writes and applies the resync's
// GitTarget that its snapshot was taken. Called only for a snapshot the worker decides: one taken
// across an apply is discarded before (apply_epoch.go), so every write of the applier's it lists
// landed before it was taken.
func (l *branchWorkerEventLoop) relistReports(req *ResyncRequest) {
	for _, ref := range l.sortedAppliers() {
		state := l.appliers[ref]
		if state.reports == nil || !slices.ContainsFunc(state.targets, func(target branchTarget) bool {
			return target.ref.Name == req.GitTargetName && target.ref.Namespace == req.GitTargetNamespace
		}) {
			continue
		}
		state.reports.relist(req)
	}
}
