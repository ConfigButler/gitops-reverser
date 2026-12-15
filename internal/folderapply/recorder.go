// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// recorder is the client fluxcd/pkg/ssa applies through. ssa applies a deep copy of each object and
// hands back only an action per object, so the API server's answers are taken here, one layer down:
//
//   - every Get remembers the version read, so the next write can be sent at it;
//   - every dry run sends a plan event, with the values the write is expected to leave;
//   - every write carries the version read as a precondition, and its answer becomes a write event.
//
// A write that lands is then the first version after the one read, and its (uid, resourceVersion)
// is exactly the applier's. A write whose answer is lost is resolved by reading again, and becomes
// an unknown event when that cannot tell.
//
// Create, Update, Delete and Apply are refused: ssa uses none of them for the options the applier
// sets, and a write that went around the recorder could not be told from an edit. Writes to a
// subresource go through SubResource, which ssa does not use either; it is not wrapped.
type recorder struct {
	client.Client

	emit func(protocol.Event)
	// force sends every write with ForceOwnership. False in recover mode: a field another manager
	// owns is then a conflict, and the write drops it instead of overwriting the edit.
	force bool
	// key keys the hashes of expected values: the request's.
	key []byte
	// retries bounds how often one write is sent again after a conflict or a lost answer.
	retries int
	// owner is the FolderApplier applying, and takeOver lets it write the objects another one applies
	// (protocol.OwnerAnnotation).
	owner    string
	takeOver bool
	// beforeWrite runs before every write: the run stores the plan announced so far there, so no
	// write lands that the stored plan does not announce.
	beforeWrite func() error
	// answered runs after a write of obj is answered and before its event is sent: a crash injected
	// there lands the write and loses its answer, as a process dying at that moment does.
	afterAnswer func(obj *unstructured.Unstructured) error

	mu      sync.Mutex
	objects map[objectKey]*objectState
	// dropped lists, per object, the fields a recover-mode write left to another manager.
	dropped map[objectKey][]string
}

type objectKey struct {
	group, kind, namespace, name string
}

func keyOf(obj client.Object) objectKey {
	gvk := obj.GetObjectKind().GroupVersionKind()
	return objectKey{group: gvk.Group, kind: gvk.Kind, namespace: obj.GetNamespace(), name: obj.GetName()}
}

func refOf(obj client.Object) *protocol.ObjectRef {
	gvk := obj.GetObjectKind().GroupVersionKind()
	return &protocol.ObjectRef{
		APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind,
		Namespace: obj.GetNamespace(), Name: obj.GetName(),
	}
}

type objectState struct {
	// readVersion is the version the next write is sent at: the last read, the last dry run's or
	// the last answer's. Empty when the object did not exist.
	readVersion string
	// uid is the object's uid as last read or answered; empty while it does not exist.
	uid string
	// live is the object as last read, for the plan's changed paths. Nil when only its metadata
	// was read: a lean read lists metadata alone.
	live *unstructured.Unstructured
	// owner is the FolderApplier the object named as applying it when last read; empty for none.
	owner string
	// terminating says the object was last read with a deletionTimestamp.
	terminating bool
	// dryRun says the object's plan came from a dry run, and carries expected values: a write sent
	// again is dry-run again, so its plan describes it.
	dryRun bool
}

// see records a read or an answer of the whole object. Call with the recorder's lock held.
func (s *objectState) see(obj *unstructured.Unstructured) {
	s.readVersion, s.uid, s.live = obj.GetResourceVersion(), string(obj.GetUID()), obj
	s.terminating = obj.GetDeletionTimestamp() != nil
	s.owner = obj.GetAnnotations()[protocol.OwnerAnnotation]
}

// seeMetadata records a read of the object's metadata alone. Call with the recorder's lock held.
func (s *objectState) seeMetadata(m *metav1.PartialObjectMetadata) {
	s.readVersion, s.uid, s.live = m.GetResourceVersion(), string(m.GetUID()), nil
	s.terminating = m.GetDeletionTimestamp() != nil
	s.owner = m.GetAnnotations()[protocol.OwnerAnnotation]
}

// absent records that the object does not exist. Call with the recorder's lock held.
func (s *objectState) absent() {
	s.readVersion, s.uid, s.live, s.terminating, s.owner = "", "", nil, false, ""
}

// writeRetries bounds how often one write is sent again.
const writeRetries = 3

func newRecorder(inner client.Client, emit func(protocol.Event), force bool, key []byte) *recorder {
	return &recorder{
		Client: inner, emit: emit, force: force, key: key, retries: writeRetries,
		objects: map[objectKey]*objectState{}, dropped: map[objectKey][]string{},
	}
}

func (r *recorder) state(key objectKey) *objectState {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.objects[key]
	if !ok {
		s = &objectState{}
		r.objects[key] = s
	}
	return s
}

// Get reads through, and remembers the version read.
func (r *recorder) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Client.Get(ctx, key, obj, opts...)
	u, isUnstructured := obj.(*unstructured.Unstructured)
	if !isUnstructured {
		return err
	}
	switch {
	case err == nil:
		s := r.state(keyOf(u))
		r.mu.Lock()
		s.see(u.DeepCopy())
		r.mu.Unlock()
	case apierrors.IsNotFound(err):
		s := r.state(objectKey{
			group: u.GroupVersionKind().Group, kind: u.GetKind(), namespace: key.Namespace, name: key.Name,
		})
		r.mu.Lock()
		s.absent()
		r.mu.Unlock()
	}
	return err
}

// Patch sends a dry run through and reports its plan, or sends a write at the version read and
// reports its answer.
func (r *recorder) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	po := &client.PatchOptions{}
	po.ApplyOptions(opts)
	u, isUnstructured := obj.(*unstructured.Unstructured)
	if !isUnstructured {
		return fmt.Errorf("folder-apply: patch of a typed object %T is not recorded", obj)
	}
	if len(po.DryRun) > 0 {
		return r.dryRun(ctx, u, patch, opts)
	}
	return r.write(ctx, u, patch, opts)
}

func (r *recorder) dryRun(ctx context.Context, u *unstructured.Unstructured, patch client.Patch,
	opts []client.PatchOption) error {
	if err := r.refuse(u); err != nil {
		return err
	}
	if err := r.dryRunAsSent(ctx, u, patch, opts); err != nil {
		return err
	}
	s := r.state(keyOf(u))
	r.mu.Lock()
	s.readVersion = u.GetResourceVersion()
	s.uid = string(u.GetUID())
	s.dryRun = true
	live := s.live
	r.mu.Unlock()

	ev := protocol.Event{
		Event: protocol.EventPlan, Object: refOf(u), UID: string(u.GetUID()),
		ReadVersion: u.GetResourceVersion(),
		Expect:      protocol.Expected(u, fieldManagerOf(opts), r.key),
	}
	switch {
	case u.GetResourceVersion() == "":
		ev.Action = protocol.ActionCreate
		ev.Paths = changedPaths(nil, u)
	default:
		ev.Paths = changedPaths(live, u)
		ev.Action = protocol.ActionUpdate
		if len(ev.Paths) == 0 {
			ev.Action = protocol.ActionUnchanged
		}
	}
	r.emit(ev)
	return nil
}

// dryRunAsSent sends a dry run as the write after it will be sent. In recover mode that is without
// force, and with every field another manager owns with another value dropped, as the write drops
// them: its expected values are then those of the fields the write sends.
func (r *recorder) dryRunAsSent(ctx context.Context, u *unstructured.Unstructured, patch client.Patch,
	opts []client.PatchOption) error {
	if r.force {
		return r.Client.Patch(ctx, u, patch, opts...)
	}
	opts = withoutForce(opts)
	s := r.state(keyOf(u))
	for attempt := 0; ; attempt++ {
		sent := u.DeepCopy()
		err := r.Client.Patch(ctx, sent, patch, opts...)
		if err == nil {
			u.Object = sent.Object
			return nil
		}
		if attempt >= r.retries || !isFieldConflict(err) {
			return err
		}
		removed, rerr := r.dropConflicts(ctx, u, s, fieldManagerOf(opts))
		if rerr != nil || !removed {
			return errors.Join(err, rerr)
		}
	}
}

func (r *recorder) write(ctx context.Context, u *unstructured.Unstructured, patch client.Patch,
	opts []client.PatchOption) error {
	if r.beforeWrite != nil {
		if err := r.beforeWrite(); err != nil {
			return err
		}
	}
	s := r.state(keyOf(u))
	w := &pendingWrite{sent: u, patch: patch, opts: opts}
	if !r.force {
		opts = withoutForce(opts)
	}
	apply := patch.Type() == types.ApplyPatchType || patch.Type() == types.ApplyYAMLPatchType
	for attempt := 0; ; attempt++ {
		// Before every send, the first and each after a read again: an object read since with a
		// deletionTimestamp is refused, as it is before the first.
		if err := r.refuse(u); err != nil {
			return err
		}
		r.mu.Lock()
		sent := s.readVersion
		r.mu.Unlock()
		if apply {
			// The precondition: the API server refuses the write if anything wrote the object after
			// the version read. A create has no version to send.
			u.SetResourceVersion(sent)
		}
		err := r.Client.Patch(ctx, u, patch, opts...)
		if err == nil {
			return r.answered(u, s, sent)
		}
		if attempt >= r.retries {
			return r.failed(ctx, w, u, s, sent, err)
		}
		if again, err := r.again(ctx, w, u, s, sent, apply, err); !again {
			return err
		}
	}
}

// again decides what follows a failed write: true to send it again, or false with the error that
// ends it. A write sent again changed, at a version read since or with fields dropped since, is
// planned again first.
func (r *recorder) again(ctx context.Context, w *pendingWrite, u *unstructured.Unstructured, s *objectState,
	sent string, apply bool, err error) (bool, error) {
	switch {
	case apply && !r.force && isFieldConflict(err):
		// Recover mode: a field another manager owns was edited after the last apply. Leave it to
		// that edit, and apply the rest.
		return r.sendWithoutConflicts(ctx, w, u, s, err)
	case apply && sent != "" && apierrors.IsConflict(err):
		// Written after the version read: read again, and send at the new version. The version in
		// between is not the applier's.
		if rerr := r.reread(ctx, u, s); rerr != nil {
			return false, errors.Join(err, rerr)
		}
		return r.sendChanged(ctx, w, u, s)
	case isAmbiguous(err):
		landed, rerr := r.landed(ctx, u, s, sent)
		if rerr != nil || landed {
			return false, r.unknown(ctx, w, sent, err)
		}
		// It did not land: send it again, as it was planned.
		return true, nil
	default:
		return false, err
	}
}

// sendWithoutConflicts drops the fields a recover-mode write conflicted on, and sends it again:
// true to send it, or false with the error that ends it when there is nothing to drop.
func (r *recorder) sendWithoutConflicts(ctx context.Context, w *pendingWrite, u *unstructured.Unstructured,
	s *objectState, conflict error) (bool, error) {
	removed, err := r.dropConflicts(ctx, u, s, fieldManagerOf(w.opts))
	if err != nil || !removed {
		return false, errors.Join(conflict, err)
	}
	return r.sendChanged(ctx, w, u, s)
}

// sendChanged plans a write again before it is sent changed: true to send it.
func (r *recorder) sendChanged(ctx context.Context, w *pendingWrite, u *unstructured.Unstructured,
	s *objectState) (bool, error) {
	if err := r.replan(ctx, w, u, s); err != nil {
		return false, err
	}
	return true, nil
}

// replan announces a write about to be sent again, changed, and stores the plan before it is sent.
// The stored plan must describe the write that lands: after a crash between its landing and its
// answer, the operator judges the object from the version the plan says it was sent at, and the
// values it says it leaves. A plan that still named the first version read would make the edit in
// between the applier's, and the write an edit.
//
// A run that dry-runs its writes dry-runs this one again, as it will be sent: in recover mode,
// without force and with every field another manager owns dropped, as the write drops them. A
// lean run announces the new version and no values, as its first plan did.
func (r *recorder) replan(ctx context.Context, w *pendingWrite, u *unstructured.Unstructured, s *objectState) error {
	r.mu.Lock()
	dryRun := s.dryRun
	r.mu.Unlock()
	var expect map[string]string
	var paths []string
	if dryRun {
		dry, err := r.dryRunWrite(ctx, w, u, s)
		if err != nil {
			return fmt.Errorf("%s: dry run before sending again: %w", refOf(u), err)
		}
		expect = protocol.Expected(dry, fieldManagerOf(w.opts), r.key)
		r.mu.Lock()
		paths = changedPaths(s.live, dry)
		r.mu.Unlock()
	}
	r.mu.Lock()
	ev := protocol.Event{
		Event: protocol.EventPlan, Object: refOf(u), UID: s.uid, ReadVersion: s.readVersion,
		Action: protocol.ActionApply, Paths: paths, Expect: expect,
	}
	r.mu.Unlock()
	switch {
	case ev.ReadVersion == "":
		ev.Action = protocol.ActionCreate
	case dryRun:
		ev.Action = protocol.ActionUpdate
	}
	r.emit(ev)
	if r.beforeWrite != nil {
		return r.beforeWrite()
	}
	return nil
}

// dryRunWrite dry-runs u as the write sends it, and returns the answer. In recover mode a field
// another manager owns with another value is dropped from u, as the write would drop it on its
// conflict.
func (r *recorder) dryRunWrite(ctx context.Context, w *pendingWrite, u *unstructured.Unstructured,
	s *objectState) (*unstructured.Unstructured, error) {
	opts := append(append([]client.PatchOption(nil), w.opts...), client.DryRunAll)
	if !r.force {
		opts = withoutForce(opts)
	}
	for attempt := 0; ; attempt++ {
		dry := u.DeepCopy()
		dry.SetResourceVersion("")
		err := r.Client.Patch(ctx, dry, w.patch, opts...)
		if err == nil {
			return dry, nil
		}
		if r.force || attempt >= r.retries || !isFieldConflict(err) {
			return nil, err
		}
		removed, rerr := r.dropConflicts(ctx, u, s, fieldManagerOf(opts))
		if rerr != nil || !removed {
			return nil, errors.Join(err, rerr)
		}
	}
}

// errTerminating refuses a write to an object that is being deleted: the API server takes it, and
// it is lost with the object when its finalizers are done. The apply fails, and the next attempt
// creates the object once it is gone.
var errTerminating = errors.New("terminating: written again once it is gone")

// errOwnedByAnother refuses a write to an object another FolderApplier applies: the two would overwrite each
// other for ever, and a prune of one would delete what the other still applies.
var errOwnedByAnother = errors.New("applied by another")

// refuse refuses u as the object was last read: with a deletionTimestamp, or applied by another
// FolderApplier while the request does not take over.
func (r *recorder) refuse(u *unstructured.Unstructured) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.objects[keyOf(u)]
	switch {
	case !ok:
		return nil
	case s.terminating:
		return fmt.Errorf("%s: %w", refOf(u), errTerminating)
	case s.owner != "" && s.owner != r.owner && !r.takeOver:
		return fmt.Errorf("%s: %w: FolderApplier %s applies it. Ask with takeOver, or remove its annotation %s",
			refOf(u), errOwnedByAnother, s.owner, protocol.OwnerAnnotation)
	}
	return nil
}

// refuseAny refuses every object of a stage that refuse does, at once: nothing of the stage is written, and
// the error names them all.
func (r *recorder) refuseAny(stage []*unstructured.Unstructured) error {
	errs := make([]error, 0, len(stage))
	for _, obj := range stage {
		errs = append(errs, r.refuse(obj))
	}
	return errors.Join(errs...)
}

// answered records a write's answer. An answer at the version it was sent at changed nothing, and
// makes no version: it is left out.
func (r *recorder) answered(u *unstructured.Unstructured, s *objectState, sent string) error {
	if r.afterAnswer != nil {
		if err := r.afterAnswer(u); err != nil {
			return err
		}
	}
	r.mu.Lock()
	before := s.live
	s.see(u.DeepCopy())
	r.mu.Unlock()
	if u.GetResourceVersion() == sent {
		return nil
	}
	ev := protocol.Event{
		Event: protocol.EventWrite, Object: refOf(u), UID: string(u.GetUID()),
		ReadVersion: sent, Version: u.GetResourceVersion(),
	}
	if before != nil || sent == "" {
		// A lean read has the metadata alone: what the write changed is not known.
		ev.Paths = changedPaths(before, u)
	}
	r.emit(ev)
	return nil
}

// failed ends a write that ran out of retries. A refusal stored nothing, so the object is known;
// an ambiguous failure may have stored the write, so it is unknown.
func (r *recorder) failed(ctx context.Context, w *pendingWrite, u *unstructured.Unstructured, s *objectState,
	sent string, err error) error {
	if !isAmbiguous(err) {
		return err
	}
	landed, rerr := r.landed(ctx, u, s, sent)
	if rerr != nil || landed {
		return r.unknown(ctx, w, sent, err)
	}
	return err
}

// pendingWrite is a write as it is sent, kept to dry-run it again if its answer is lost. sent is the
// object the write sends: in recover mode, the fields another manager owns are dropped from it.
type pendingWrite struct {
	sent  *unstructured.Unstructured
	patch client.Patch
	opts  []client.PatchOption
}

// unknown reports a write whose answer is lost and that something landed in place of. It carries
// the values the write leaves, from a dry run made now of the object exactly as it was sent: a run
// that sent no dry run before the write has no others. The object holds only the fields the write
// sent (in recover mode, the conflicts are already dropped), so the dry run is forced, only so that
// an edit since to one of them does not refuse it: the values are those the lost write left, unless
// an edit since changed a list the write sets: then they include the edit's items, and the lost
// write does not match them.
func (r *recorder) unknown(ctx context.Context, w *pendingWrite, sent string, err error) error {
	ev := protocol.Event{Event: protocol.EventUnknown, Object: refOf(w.sent), ReadVersion: sent, Reason: err.Error()}
	dry := w.sent.DeepCopy()
	dry.SetResourceVersion("")
	opts := append(append([]client.PatchOption(nil), w.opts...), client.DryRunAll, client.ForceOwnership)
	if derr := r.Client.Patch(ctx, dry, w.patch, opts...); derr == nil {
		ev.Expect = protocol.Expected(dry, fieldManagerOf(opts), r.key)
	}
	r.emit(ev)
	return fmt.Errorf("%s: write has no answer, and something wrote the object: %w", refOf(w.sent), err)
}

// landed reads the object again after a write whose answer was lost: if it is still at the version
// the write was sent at (or still absent, for a create), the write did not land.
func (r *recorder) landed(ctx context.Context, u *unstructured.Unstructured, s *objectState, sent string) (bool,
	error) {
	if err := r.reread(ctx, u, s); err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return s.readVersion != sent, nil
}

func (r *recorder) reread(ctx context.Context, u *unstructured.Unstructured, s *objectState) error {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(u.GroupVersionKind())
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(u), live)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case err == nil:
		s.see(live)
		return nil
	case apierrors.IsNotFound(err):
		s.absent()
		return nil
	default:
		return err
	}
}

// dropConflicts reads the object again and removes from u every field another manager owns with
// a value other than u's: the fields an apply without force conflicts on. Field paths name list
// items by key, so an edit inside an item (a container's image) is dropped and nothing else of the
// item. It reports whether it removed any.
func (r *recorder) dropConflicts(ctx context.Context, u *unstructured.Unstructured, s *objectState,
	manager string) (bool, error) {
	if err := r.reread(ctx, u, s); err != nil {
		return false, err
	}
	r.mu.Lock()
	live := s.live
	r.mu.Unlock()
	if live == nil {
		return false, nil
	}
	removed := false
	protocol.OthersLeaves(live, manager).Iterate(func(p fieldpath.Path) {
		want, ours := protocol.FieldValue(u.Object, p)
		if !ours {
			return
		}
		have, theirs := protocol.FieldValue(live.Object, p)
		if theirs && protocol.Canonical(have) == protocol.Canonical(want) {
			return
		}
		if protocol.RemoveField(u.Object, p) {
			removed = true
			r.mu.Lock()
			r.dropped[keyOf(u)] = append(r.dropped[keyOf(u)], protocol.FieldKey(p))
			r.mu.Unlock()
		}
	})
	return removed, nil
}

// fieldManagerOf is the field manager a write's options name.
func fieldManagerOf(opts []client.PatchOption) string {
	po := &client.PatchOptions{}
	po.ApplyOptions(opts)
	return po.FieldManager
}

// uidOf is the uid the recorder last saw for an object, empty if it never saw one.
func (r *recorder) uidOf(obj client.Object) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.objects[keyOf(obj)]; ok {
		return s.uid
	}
	return ""
}

// Create is refused: see recorder.
func (r *recorder) Create(context.Context, client.Object, ...client.CreateOption) error {
	return errors.New("folder-apply: an unrecorded create")
}

// Update is refused: see recorder.
func (r *recorder) Update(context.Context, client.Object, ...client.UpdateOption) error {
	return errors.New("folder-apply: an unrecorded update")
}

// Apply is refused: ssa sends its applies through Patch, which the recorder reads the answers of.
// If ssa moves to this method, every apply fails here instead of going around the recorder.
func (r *recorder) Apply(context.Context, runtime.ApplyConfiguration, ...client.ApplyOption) error {
	return errors.New("folder-apply: an unrecorded apply")
}

// Delete is refused: prune deletes through its own recorded path.
func (r *recorder) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return errors.New("folder-apply: an unrecorded delete")
}

func withoutForce(opts []client.PatchOption) []client.PatchOption {
	out := make([]client.PatchOption, 0, len(opts))
	for _, o := range opts {
		if o == client.ForceOwnership {
			continue
		}
		out = append(out, o)
	}
	return out
}

func isFieldConflict(err error) bool {
	var status apierrors.APIStatus
	if !apierrors.IsConflict(err) || !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}
	for _, c := range status.Status().Details.Causes {
		if c.Type == metav1.CauseTypeFieldManagerConflict {
			return true
		}
	}
	return false
}

// isAmbiguous reports whether a failed write may have been stored: anything but a clear answer
// from the API server. A transport error, a timeout or a 5xx that does not say what happened.
func isAmbiguous(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return true
	}
	code := status.Status().Code
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsInternalError(err) ||
		code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}
