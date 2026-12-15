// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// recorder sends every request of a run about the folder's objects, and reports it:
//
//   - every read remembers the version read, so the next write can be sent at it;
//   - every dry run sends a plan event, with the values a write is expected to leave;
//   - every write carries the version read as a precondition, and its answer becomes a write event.
//
// A write that lands is then the first version after the one read, and its (uid, resourceVersion)
// is exactly the applier's. A write whose answer is lost is resolved by reading again, and becomes
// an unknown event when that cannot tell.
type recorder struct {
	client client.Client
	// manager is the field manager every write carries.
	manager string
	emit    func(protocol.Event)
	// force sends every write with ForceOwnership. False in recover mode: a field another manager
	// owns is then a conflict, and the write drops it instead of overwriting the edit.
	force bool
	// key keys the hashes of expected values: the request's.
	key []byte
	// retries bounds how often one write is sent again after a conflict or a lost answer.
	retries int
	// owner is the FolderApplier applying. It writes an object another one applies
	// (protocol.OwnerAnnotation) only when that one is in takeOverFrom, or handed names it as the one the
	// object is taken from.
	owner        string
	takeOverFrom []string
	handed       map[objectKey]string
	// beforeWrite runs before a write is sent again changed: the run stores the plan announced so far
	// there, so no write lands that the stored plan does not announce.
	beforeWrite func() error
	// afterAnswer runs after a write of obj is answered, what naming it, and before its event is sent: a
	// crash injected there lands the write and loses its answer, as a process dying at that moment does.
	afterAnswer func(what string, obj *unstructured.Unstructured) error

	mu      sync.Mutex
	objects map[objectKey]*objectState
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
	// appliedUID is the uid an apply of the object was answered with. One that was only read is no object
	// of this FolderApplier's.
	appliedUID string
	// managed is who holds which field, as last read.
	managed []metav1.ManagedFieldsEntry
	// live is the object as last read. Nil when only its metadata was read, as before an apply.
	live *unstructured.Unstructured
	// owner is the FolderApplier the object named as applying it when last read; empty for none.
	owner string
	// terminating says the object was last read with a deletionTimestamp.
	terminating bool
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
	s.managed = m.GetManagedFields()
	s.terminating = m.GetDeletionTimestamp() != nil
	s.owner = m.GetAnnotations()[protocol.OwnerAnnotation]
}

// absent records that the object does not exist. Call with the recorder's lock held.
func (s *objectState) absent() {
	s.readVersion, s.uid, s.live, s.managed, s.terminating, s.owner = "", "", nil, nil, false, ""
}

// writeRetries bounds how often one write is sent again.
const writeRetries = 3

func newRecorder(c client.Client, manager string, emit func(protocol.Event), force bool, key []byte) *recorder {
	return &recorder{
		client: c, manager: manager, emit: emit, force: force, key: key, retries: writeRetries,
		objects: map[objectKey]*objectState{},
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

// patch sends u as a server-side apply, and reads the answer into it.
func (r *recorder) patch(ctx context.Context, u *unstructured.Unstructured, force, dryRun bool) error {
	opts := []client.PatchOption{client.FieldOwner(r.manager)}
	if force {
		opts = append(opts, client.ForceOwnership)
	}
	if dryRun {
		opts = append(opts, client.DryRunAll)
	}
	//nolint:staticcheck // client.Client.Apply takes typed apply configurations, and the folder holds any kind
	return r.client.Patch(ctx, u, client.Apply, opts...)
}

// plan dry-runs u as the mode's writes are sent, and reports what the write would change and leave.
func (r *recorder) plan(ctx context.Context, u *unstructured.Unstructured) error {
	s := r.state(keyOf(u))
	if err := r.reread(ctx, u, s); err != nil {
		return err
	}
	if err := r.refuse(u); err != nil {
		return err
	}
	if err := r.dryRunAsSent(ctx, u, s); err != nil {
		return err
	}
	r.mu.Lock()
	live := s.live
	r.mu.Unlock()
	ev := protocol.Event{
		Event: protocol.EventPlan, Object: refOf(u), UID: string(u.GetUID()), ReadVersion: u.GetResourceVersion(),
		Expect: protocol.Expected(u, r.manager, r.key), Paths: changedPaths(live, u), Action: protocol.ActionUpdate,
	}
	switch {
	case u.GetResourceVersion() == "":
		ev.Action = protocol.ActionCreate
	case len(ev.Paths) == 0:
		ev.Action = protocol.ActionUnchanged
	}
	r.emit(ev)
	return nil
}

// dryRunAsSent sends a dry run as the write after it will be sent. In recover mode that is without
// force, and with every field another manager owns with another value dropped, as the write drops
// them: its expected values are then those of the fields the write sends.
func (r *recorder) dryRunAsSent(ctx context.Context, u *unstructured.Unstructured, s *objectState) error {
	for attempt := 0; ; attempt++ {
		sent := u.DeepCopy()
		err := r.patch(ctx, sent, r.force, true)
		if err == nil {
			u.Object = sent.Object
			return nil
		}
		if r.force || attempt >= r.retries || !isFieldConflict(err) {
			return err
		}
		removed, rerr := r.dropConflicts(ctx, u, s)
		if rerr != nil || !removed {
			return errors.Join(err, rerr)
		}
	}
}

// write applies u at the version last read, and reports its answer. The run has read the object and
// stored its plan before.
func (r *recorder) write(ctx context.Context, u *unstructured.Unstructured) error {
	s := r.state(keyOf(u))
	for attempt := 0; ; attempt++ {
		// Before every send, the first and each after a read again: an object read since with a
		// deletionTimestamp is refused, as it is before the first.
		if err := r.refuse(u); err != nil {
			return err
		}
		r.mu.Lock()
		sent := s.readVersion
		r.mu.Unlock()
		// The precondition: the API server refuses the write if anything wrote the object after the
		// version read. A create has no version to send.
		u.SetResourceVersion(sent)
		answer := u.DeepCopy()
		// A create has none, and is sent without force: an object somebody made since the read is then a
		// conflict wherever it differs, and always when another FolderApplier made it, whose annotation
		// is held by a field manager of its own.
		err := r.patch(ctx, answer, r.force && sent != "", false)
		if err == nil {
			return r.answered(answer, s, sent)
		}
		if attempt >= r.retries {
			return r.failed(ctx, u, s, sent, err)
		}
		if again, err := r.again(ctx, u, s, sent, err); !again {
			return err
		}
	}
}

// again decides what follows a failed write: true to send it again, or false with the error that
// ends it. A write sent again changed, at a version read since or with fields dropped since, is
// planned again first.
func (r *recorder) again(ctx context.Context, u *unstructured.Unstructured, s *objectState, sent string,
	err error) (bool, error) {
	switch {
	case !r.force && isFieldConflict(err):
		// Recover mode: a field another manager owns was edited after the last apply. Leave it to
		// that edit, and apply the rest.
		removed, rerr := r.dropConflicts(ctx, u, s)
		if rerr != nil || !removed {
			return false, errors.Join(err, rerr)
		}
		return r.replan(u, s)
	case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
		// Written after the version read, or made after it was read as absent: read again, and send at
		// the new version. The version in between is not the applier's.
		if rerr := r.reread(ctx, u, s); rerr != nil {
			return false, errors.Join(err, rerr)
		}
		return r.replan(u, s)
	case isAmbiguous(err):
		landed, rerr := r.landed(ctx, u, s, sent)
		if rerr != nil || landed {
			return false, r.unknown(ctx, u, sent, err)
		}
		// It did not land: send it again, as it was planned.
		return true, nil
	default:
		return false, err
	}
}

// replan announces a write about to be sent again, changed, and stores the plan before it is sent:
// true to send it. The stored plan must describe the write that lands: after a crash between its
// landing and its answer, the operator judges the object from the version the plan says it was sent
// at. A plan that still named the first version read would make the edit in between the applier's,
// and the write an edit.
func (r *recorder) replan(u *unstructured.Unstructured, s *objectState) (bool, error) {
	r.mu.Lock()
	ev := planned(u, s)
	r.mu.Unlock()
	r.emit(ev)
	if r.beforeWrite != nil {
		if err := r.beforeWrite(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// errTerminating refuses a write to an object that is being deleted: the API server takes it, and
// it is lost with the object when its finalizers are done. The apply fails, and the next attempt
// creates the object once it is gone.
var errTerminating = errors.New("terminating: written again once it is gone")

// errOwnedByAnother refuses a write to an object another FolderApplier applies: the two would overwrite each
// other for ever, and a prune of one would delete what the other still applies.
var errOwnedByAnother = errors.New("applied by another")

// refuse refuses u as the object was last read: with a deletionTimestamp, or applied by another
// FolderApplier it may not be taken from.
func (r *recorder) refuse(u *unstructured.Unstructured) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := keyOf(u)
	s, ok := r.objects[key]
	switch {
	case !ok:
		return nil
	case s.terminating:
		return failed(protocol.CauseWriteRefused, fmt.Errorf("%s: %w", refOf(u), errTerminating))
	case s.owner == "" || s.owner == r.owner || s.owner == r.handed[key] || slices.Contains(r.takeOverFrom, s.owner):
		return nil
	}
	return &failure{
		cause: protocol.CauseOwnedByAnother,
		err: fmt.Errorf("%s: %w: FolderApplier %s applies it. Drop it from one of the two folders, or name that "+
			"FolderApplier in spec.takeOverFrom", refOf(u), errOwnedByAnother, s.owner),
		owned: []protocol.OwnedObject{{Object: *refOf(u), Owner: s.owner}},
	}
}

// refuseAny refuses every object of a stage that refuse does, at once: nothing of the stage is written, and
// the error names them all.
func (r *recorder) refuseAny(stage []*unstructured.Unstructured) error {
	errs := make([]error, 0, len(stage))
	var owned []protocol.OwnedObject
	for _, obj := range stage {
		err := r.refuse(obj)
		var f *failure
		if errors.As(err, &f) {
			owned = append(owned, f.owned...)
		}
		errs = append(errs, err)
	}
	err := errors.Join(errs...)
	if len(owned) > 0 {
		return &failure{cause: protocol.CauseOwnedByAnother, err: err, owned: owned}
	}
	return err
}

// answered records a write's answer. An answer at the version it was sent at changed nothing, and
// makes no version: it is left out.
func (r *recorder) answered(u *unstructured.Unstructured, s *objectState, sent string) error {
	if r.afterAnswer != nil {
		if err := r.afterAnswer("answered", u); err != nil {
			return err
		}
	}
	r.mu.Lock()
	s.see(u)
	s.live, s.appliedUID = nil, s.uid // a folder's answers are not kept
	r.mu.Unlock()
	if u.GetResourceVersion() == sent {
		return nil
	}
	r.emit(protocol.Event{
		Event: protocol.EventWrite, Object: refOf(u), UID: string(u.GetUID()),
		ReadVersion: sent, Version: u.GetResourceVersion(),
	})
	return nil
}

// failed ends a write that ran out of retries. A refusal stored nothing, so the object is known;
// an ambiguous failure may have stored the write, so it is unknown.
func (r *recorder) failed(ctx context.Context, u *unstructured.Unstructured, s *objectState, sent string,
	err error) error {
	if !isAmbiguous(err) {
		return err
	}
	landed, rerr := r.landed(ctx, u, s, sent)
	if rerr != nil || landed {
		return r.unknown(ctx, u, sent, err)
	}
	return err
}

// unknown reports a write of u whose answer is lost and that something landed in place of. It carries
// the values the write leaves, from a dry run made now of the object exactly as it was sent: an apply
// sends no dry run before its writes. The object holds only the fields the write sent (in recover mode,
// the conflicts are already dropped), so the dry run is forced, only so that an edit since to one of
// them does not refuse it: the values are those the lost write left, unless an edit since changed a
// list the write sets: then they include the edit's items, and the lost write does not match them.
func (r *recorder) unknown(ctx context.Context, u *unstructured.Unstructured, sent string, err error) error {
	ev := protocol.Event{Event: protocol.EventUnknown, Object: refOf(u), ReadVersion: sent, Reason: err.Error()}
	dry := u.DeepCopy()
	dry.SetResourceVersion("")
	if derr := r.patch(ctx, dry, true, true); derr == nil {
		ev.Expect = protocol.Expected(dry, r.manager, r.key)
	}
	r.emit(ev)
	return fmt.Errorf("%s: write has no answer, and something wrote the object: %w", refOf(u), err)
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
	err := r.client.Get(ctx, client.ObjectKeyFromObject(u), live)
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
func (r *recorder) dropConflicts(ctx context.Context, u *unstructured.Unstructured, s *objectState) (bool, error) {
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
	protocol.OthersLeaves(live, r.manager).Iterate(func(p fieldpath.Path) {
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
		}
	})
	return removed, nil
}

// appliedUID is the uid an apply of the object was answered with, empty for one that was not.
func (r *recorder) appliedUID(obj client.Object) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.objects[keyOf(obj)]; ok {
		return s.appliedUID
	}
	return ""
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
