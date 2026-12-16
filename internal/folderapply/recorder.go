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
	// retries bounds how often one write is sent again after a conflict or a lost answer.
	retries int
	// owner is the FolderApplier applying. It writes an object another one applies
	// (protocol.OwnerAnnotation) only when that one is in takeOverFrom.
	owner        string
	takeOverFrom []string
	// confidential reports whether an object can hold a decrypted value: what the API server says of it is then kept
	// out of the error (withhold).
	confidential func(client.Object) bool
	// afterAnswer runs after a write is answered, and before it is recorded: a crash injected there lands the
	// write and loses its answer, as a process dying at that moment does.
	afterAnswer func() error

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
	// owner is the FolderApplier the object names as applying it; empty for none.
	owner string
	// terminating says the object has a deletionTimestamp.
	terminating bool
	// disabled says the object is annotated ReconcileAnnotation: disabled.
	disabled bool
	// appliedUID is the uid a write that left the object this FolderApplier's was answered with. One that
	// was only read is none of its.
	appliedUID string
}

func stateOfObject(obj client.Object) objectState {
	return objectState{
		version: obj.GetResourceVersion(), uid: string(obj.GetUID()), managed: obj.GetManagedFields(),
		owner: obj.GetAnnotations()[protocol.OwnerAnnotation], terminating: obj.GetDeletionTimestamp() != nil,
		disabled: reconcileDisabled(obj),
	}
}

// ReconcileAnnotation set to "disabled" leaves an object as it is: an apply neither writes nor prunes it. As in
// Flux, it counts on the object in the cluster and on the one in Git.
const ReconcileAnnotation = "configbutler.ai/reconcile"

func reconcileDisabled(obj client.Object) bool {
	return obj.GetAnnotations()[ReconcileAnnotation] == "disabled"
}

// leavesAlone reports an object no write is sent for.
func (r *recorder) leavesAlone(u *unstructured.Unstructured) bool {
	return reconcileDisabled(u) || r.state(keyOf(u)).disabled
}

// writeRetries bounds how often one write is sent again.
const writeRetries = 3

func newRecorder(c client.Client, manager string, wrote func(protocol.Write)) *recorder {
	return &recorder{
		client: c, manager: manager, wrote: wrote, retries: writeRetries, objects: map[objectKey]*objectState{},
		confidential: isSecret,
	}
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
	if known, ok := r.objects[key]; ok && s.appliedUID == "" {
		s.appliedUID = known.appliedUID
	}
	r.objects[key] = &s
}

// write applies u at the version last read.
func (r *recorder) write(ctx context.Context, u *unstructured.Unstructured) error {
	return r.send(ctx, u, func(at string) (client.Object, error) {
		answer := u.DeepCopy()
		answer.SetResourceVersion(at)
		opts := []client.PatchOption{client.FieldOwner(r.manager)}
		if at != "" {
			// A create is sent without force: an object somebody made since the read is then a conflict
			// wherever it differs, and always when another FolderApplier made it, whose annotation is held
			// by a field manager of its own.
			opts = append(opts, client.ForceOwnership)
		}
		//nolint:staticcheck // client.Client.Apply takes typed apply configurations, and the folder holds any kind
		return answer, r.client.Patch(ctx, answer, client.Apply, opts...)
	})
}

// send makes one write of u, at the version last read; a do that answers nothing
// found nothing to write. It sends the write again after a conflict, at the version there is then, and after
// an answer that was lost, when the object is still at the version the write was sent at. An object that
// moved on since is left as it is, and the run fails: what wrote it is not known.
func (r *recorder) send(ctx context.Context, u *unstructured.Unstructured,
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
		if r.confidential(u) {
			err = withhold(err)
		}
		conflict := isConflict(err, at)
		if !conflict && !isAmbiguous(err) {
			return err
		}
		if rerr := r.read(ctx, u); rerr != nil {
			return errors.Join(err, rerr)
		}
		if !conflict && r.state(keyOf(u)).version != at {
			return fmt.Errorf("%s: write has no answer, and something wrote the object: %w", refOf(u), err)
		}
		if attempt >= r.retries {
			return err
		}
	}
}

// answered records a write's answer. An answer at the version it was sent at changed nothing, and makes no
// version. No answer at all is a write that was not needed.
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
	s.managed = nil // a folder's managedFields are not kept
	if s.owner == r.owner {
		s.appliedUID = string(answer.GetUID())
	}
	r.see(keyOf(u), s)
	if s.version != at {
		r.wrote(protocol.Write{UID: string(answer.GetUID()), Version: s.version})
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
// FolderApplier it may not be taken from.
func (r *recorder) refuse(u *unstructured.Unstructured) error {
	s := r.state(keyOf(u))
	switch {
	case r.leavesAlone(u):
		return nil
	case s.terminating:
		return failed(protocol.CauseWriteRefused, fmt.Errorf("%s: %w", refOf(u), errTerminating))
	case s.owner == "" || s.owner == r.owner || slices.Contains(r.takeOverFrom, s.owner):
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

// read reads an object's metadata, which is all a write needs.
func (r *recorder) read(ctx context.Context, obj *unstructured.Unstructured) error {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(obj.GroupVersionKind())
	err := r.client.Get(ctx, client.ObjectKeyFromObject(obj), m)
	switch {
	case apierrors.IsNotFound(err):
		r.see(keyOf(obj), objectState{})
		return nil
	case err != nil:
		return fmt.Errorf("read %s: %w", refOf(obj), err)
	}
	r.see(keyOf(obj), stateOfObject(m))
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
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return true
	}
	code := status.Status().Code
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsInternalError(err) ||
		code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}
