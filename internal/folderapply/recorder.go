// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// recorder sends every write of a run about the folder's objects, and records the version each made. Every
// write carries the version read before it as a precondition, so the owner that was checked is still the
// owner when the write lands.
type recorder struct {
	client client.Client
	// manager is the field manager every write carries.
	manager string
	// wrote records a write that made a version.
	wrote func(protocol.Write)
	// did counts what was done with an object, once for each.
	did func(action)
	// retries bounds how often one write is sent again after a conflict or a lost answer.
	retries int
	// owner is the FolderApplier applying. It writes no object that names another one
	// (protocol.OwnerAnnotation).
	owner string
	// confidential reports whether an object can hold a decrypted value: what the API server says of it is then kept
	// out of the error (withhold).
	confidential func(client.Object) bool
	// afterAnswer runs after a write is answered, and before it is recorded: a crash injected there lands the
	// write and loses its answer, as a process dying at that moment does.
	afterAnswer func() error

	// push is what the request's push changed; nil when the request does not say, and every object is written as the
	// folder has it.
	push *push

	// manifests is what is sent of each object of the folder, as JSON (pack).
	manifests map[*unstructured.Unstructured][]byte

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

// objectState is an object as last read or answered; the zero value is one that does not exist.
type objectState struct {
	// version is the resourceVersion the next write is sent at.
	version string
	// uid is the object's uid.
	uid string
	// managed is who holds which field.
	managed []metav1.ManagedFieldsEntry
	// live is the object as it was read, until its dry run is compared with it (drifted). It is kept as JSON, which
	// takes a fraction of the memory the decoded object does: a run holds one for each object of a stage.
	live []byte
	// owner is the FolderApplier the object names as applying it; empty for none.
	owner string
	// terminating says the object has a deletionTimestamp.
	terminating bool
	// disabled says the object is annotated ReconcileAnnotation: disabled.
	disabled bool
	// appliedUID is the uid of an object that is this FolderApplier's: the one a write was answered with, or that of
	// an object that needed no write (keep). One that was only read is none of its.
	appliedUID string
	// joined says that the write that was to create the object found one that somebody made since it was read. The API
	// server puts the two together when no field differs, and answers as for an object that was created.
	joined bool
	// made is whether the writes of this run created the object or updated it; empty when none made a version.
	made action
}

func stateOfObject(obj client.Object) objectState {
	return objectState{
		version: obj.GetResourceVersion(), uid: string(obj.GetUID()), managed: obj.GetManagedFields(),
		owner: obj.GetAnnotations()[protocol.OwnerAnnotation], terminating: obj.GetDeletionTimestamp() != nil,
		disabled: reconcileDisabled(obj),
	}
}

// stateOfRead is the state of an object that was read, with what its dry run is compared with. It strips u.
func stateOfRead(u *unstructured.Unstructured) (objectState, error) {
	s := stateOfObject(u)
	unstructured.RemoveNestedField(u.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(u.Object, "status")
	live, err := u.MarshalJSON()
	if err != nil {
		return objectState{}, fmt.Errorf("read %s: %w", refOf(u), err)
	}
	s.live = live
	return s, nil
}

// ReconcileAnnotation set to "disabled" leaves an object as it is: an apply neither writes nor prunes it. As in
// Flux, it counts on the object in the cluster and on the one in Git.
const ReconcileAnnotation = "configbutler.ai/reconcile"

func reconcileDisabled(obj client.Object) bool {
	return obj.GetAnnotations()[ReconcileAnnotation] == "disabled"
}

// leavesAlone reports an object no write is sent for: somebody said so, or it is not there any more as the push knew it.
func (r *recorder) leavesAlone(u *unstructured.Unstructured) bool {
	s := r.state(keyOf(u))
	left, _ := r.push.changeTo(keyOf(u)).leaves(s, r.owner)
	return left || reconcileDisabled(u) || s.disabled
}

// writeRetries bounds how often one write is sent again.
const writeRetries = 3

func newRecorder(c client.Client, manager string, wrote func(protocol.Write)) *recorder {
	return &recorder{
		client: c, manager: manager, wrote: wrote, retries: writeRetries, objects: map[objectKey]*objectState{},
		confidential: isSecret, did: func(action) {},
	}
}

// pack returns each object as JSON, and leaves the object its apiVersion, kind and metadata: all a run looks at until
// it sends it. Decoded, the objects of a large folder take ten times the memory, and a run holds them to its end.
func pack(objects []*unstructured.Unstructured) (map[*unstructured.Unstructured][]byte, error) {
	manifests := make(map[*unstructured.Unstructured][]byte, len(objects))
	for _, obj := range objects {
		manifest, err := obj.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", refOf(obj), err)
		}
		manifests[obj] = manifest
		obj.Object = map[string]any{
			"apiVersion": obj.GetAPIVersion(), "kind": obj.GetKind(), "metadata": obj.Object["metadata"],
		}
	}
	return manifests, nil
}

// state is what is known of an object.
func (r *recorder) state(key objectKey) objectState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.objects[key]; ok {
		return *s
	}
	return objectState{}
}

// see records an object as read or answered.
func (r *recorder) see(key objectKey, s objectState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if known, ok := r.objects[key]; ok {
		s.appliedUID = cmp.Or(s.appliedUID, known.appliedUID)
		s.made = cmp.Or(known.made, s.made) // the first one: an object that was created and then updated is new
	}
	r.objects[key] = &s
}

// write applies u at the version last read.
func (r *recorder) write(ctx context.Context, u *unstructured.Unstructured) error {
	return r.send(ctx, u, errUnknownWriter, func(at string) (client.Object, error) { return r.apply(ctx, u, at) })
}

// dryRun asks the API server whether it would take the write of u, at the version last read, by the rules of the
// real one, and reports whether that write would change anything. It answers no write, so none is recorded; and since
// nothing can have landed, an object that moved on is only asked about again.
func (r *recorder) dryRun(ctx context.Context, u *unstructured.Unstructured) (bool, error) {
	changes := false
	err := r.send(ctx, u, nil, func(at string) (client.Object, error) {
		answer, err := r.apply(ctx, u, at, client.DryRunAll)
		if made, ok := answer.(*unstructured.Unstructured); ok && err == nil {
			changes = drifted(r.state(keyOf(u)).live, made)
		}
		return nil, err
	})
	if r.push.changeTo(keyOf(u)) == nil { // a merge is made again for the write
		s := r.state(keyOf(u))
		s.live = nil
		r.see(keyOf(u), s)
	}
	return changes, err
}

// keep records that u needs no write any more. It is this FolderApplier's, also when none was sent, so its uid is kept:
// without it, it would not be pruned once it leaves the folder.
func (r *recorder) keep(u *unstructured.Unstructured) {
	s := r.state(keyOf(u))
	s.live, s.managed = nil, nil
	if s.owner == r.owner && !r.leavesAlone(u) {
		s.appliedUID = s.uid
	}
	r.see(keyOf(u), s)
}

// apply sends u at the version at, "" for an object that does not exist: what the push changed of it, or the whole of
// it as a server-side apply. It answers nothing when there is nothing to send.
func (r *recorder) apply(ctx context.Context, u *unstructured.Unstructured, at string,
	opts ...client.PatchOption) (client.Object, error) {
	if c := r.push.changeTo(keyOf(u)); c != nil && at != "" {
		return r.applyChange(ctx, u, c, opts...)
	}
	answer := &unstructured.Unstructured{}
	if err := answer.UnmarshalJSON(r.manifests[u]); err != nil {
		return nil, err
	}
	answer.SetResourceVersion(at)
	opts = append(opts, client.FieldOwner(r.manager))
	if at != "" {
		// A create is sent without force: an object somebody made since the read is then a conflict
		// wherever it differs, and always when another FolderApplier made it, whose annotation is held
		// by a field manager of its own.
		opts = append(opts, client.ForceOwnership)
	}
	//nolint:staticcheck // client.Client.Apply takes typed apply configurations, and the folder holds any kind
	return answer, r.client.Patch(ctx, answer, client.Apply, opts...)
}

// errUnknownWriter ends a write that got no clear answer and whose object moved on since: it landed, or somebody
// else's did.
var errUnknownWriter = errors.New("write has no answer, and something wrote the object")

// send makes one write of u, at the version last read; a do that answers nothing made none. It sends the write again
// after a conflict, at the version there is then, and after an answer that was lost, when the object is still at the
// version the write was sent at. An object that moved on since is left as it is, and the run fails with moved; a nil
// moved sends again there too.
func (r *recorder) send(ctx context.Context, u *unstructured.Unstructured, moved error,
	do func(at string) (client.Object, error)) error {
	for attempt := 0; ; attempt++ {
		// Before every send, the first and each after a read again: the object can have changed since.
		if r.leavesAlone(u) {
			return nil
		}
		if err := r.refuse(u); err != nil {
			return err
		}
		at := r.state(keyOf(u)).version
		answer, err := do(at)
		if err == nil {
			return r.answered(u, answer, at)
		}
		var final *failure
		if errors.As(err, &final) { // it says itself why the run ends: nothing was sent
			return err
		}
		if r.confidential(u) {
			err = withhold(err)
		}
		if !isConflict(err, at) && !isAmbiguous(err) {
			return err
		}
		if end := r.readAgain(ctx, u, at, err, moved); end != nil {
			return end
		}
		if attempt >= r.retries {
			return err
		}
	}
}

// readAgain reads u after its write at the version at failed with err, for the write to be sent again. It errs when it
// cannot be: the read failed, or the object moved on without a conflict that says the write did not land (send).
func (r *recorder) readAgain(ctx context.Context, u *unstructured.Unstructured, at string, err, moved error) error {
	if rerr := r.read(ctx, u); rerr != nil {
		if isUnanswered(rerr) {
			return failed(protocol.CauseNoAnswer, errors.Join(err, rerr))
		}
		return errors.Join(err, rerr)
	}
	if moved != nil && !isConflict(err, at) && r.state(keyOf(u)).version != at {
		return failed(protocol.CauseNoAnswer, fmt.Errorf("%s: %w: %w", refOf(u), moved, err))
	}
	return nil
}

// answered records a write's answer. An answer at the version it was sent at changed nothing, and makes no
// version. No answer at all is fields that needed no taking over, or a dry run.
func (r *recorder) answered(u *unstructured.Unstructured, answer client.Object, at string) error {
	if answer == nil {
		return nil
	}
	if r.afterAnswer != nil {
		if err := r.afterAnswer(); err != nil {
			return err
		}
	}
	s := stateOfObject(answer)
	if whole, ok := answer.(*unstructured.Unstructured); ok && r.push.changeTo(keyOf(u)) != nil {
		read, err := stateOfRead(whole)
		if err != nil {
			return err
		}
		s.live = read.live // for what is agreed on (agree)
	}
	s.joined = at == "" && slices.ContainsFunc(s.managed, func(e metav1.ManagedFieldsEntry) bool {
		return e.Manager != r.manager
	})
	s.managed = nil // a folder's managedFields are not kept
	if s.owner == r.owner {
		s.appliedUID = string(answer.GetUID())
	}
	switch {
	case s.version == at:
	case at == "":
		s.made = actionCreated
	default:
		s.made = actionUpdated
	}
	r.see(keyOf(u), s)
	if s.version != at {
		ref := *refOf(u)
		ref.Namespace = answer.GetNamespace() // none for a custom resource that kustomize gave one by mistake
		r.wrote(protocol.Write{Object: ref, UID: string(answer.GetUID()), Version: s.version})
	}
	return nil
}

// errTerminating refuses a write to an object that is being deleted: the API server takes it, and
// it is lost with the object when its finalizers are done. The apply fails, and the next attempt
// creates the object once it is gone.
var errTerminating = errors.New("terminating: written again once it is gone")

// errOwnedByAnother refuses a write to an object another FolderApplier applies: the two would overwrite each
// other for ever, and a prune of one would delete what the other still applies.
var errOwnedByAnother = errors.New("applied by another")

// refuse refuses u as the object was last read: with a deletionTimestamp, or applied by another
// FolderApplier.
func (r *recorder) refuse(u *unstructured.Unstructured) error {
	s := r.state(keyOf(u))
	switch {
	case r.leavesAlone(u):
		return nil
	case s.terminating:
		return failed(protocol.CauseWriteRefused, fmt.Errorf("%s: %w", refOf(u), errTerminating))
	case s.owner == "" || s.owner == r.owner:
		return nil
	}
	return &failure{
		cause: protocol.CauseOwnedByAnother,
		err: fmt.Errorf("%s: %w: FolderApplier %s applies it. Drop it from one of the two folders. To have that "+
			"FolderApplier let go of it, remove its annotation %s with kubectl",
			refOf(u), errOwnedByAnother, s.owner, protocol.OwnerAnnotation),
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

// read reads a whole object, for its dry run to be compared with.
func (r *recorder) read(ctx context.Context, obj *unstructured.Unstructured) error {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(obj.GroupVersionKind())
	err := r.client.Get(ctx, client.ObjectKeyFromObject(obj), live)
	switch {
	case apierrors.IsNotFound(err):
		r.see(keyOf(obj), objectState{})
		return nil
	case err != nil:
		return fmt.Errorf("read %s: %w", refOf(obj), err)
	}
	s, err := stateOfRead(live)
	if err != nil {
		return err
	}
	r.see(keyOf(obj), s)
	return nil
}

// isConflict reports whether a write sent at a version failed since the object is at another: changed, made or
// deleted since it was read.
func isConflict(err error, at string) bool {
	return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || (at != "" && apierrors.IsNotFound(err))
}

// isAmbiguous reports whether a failed write may have been stored: anything but a clear answer
// from the API server. A transport error, a timeout or a 5xx that does not say what happened.
func isAmbiguous(err error) bool {
	return isUnanswered(err) || apierrors.IsInternalError(err)
}

// isUnanswered reports whether the API server gave no answer: a connection that broke, a timeout, or a gateway that
// could not reach it. Trying again later can help. A 500 is an answer: the API server sends one for an object it
// cannot read as its type, such as a number in a ConfigMap. So is a kind it does not serve, which the client finds
// out before it sends anything.
func isUnanswered(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return !meta.IsNoMatchError(err)
	}
	code := status.Status().Code
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
		code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}
