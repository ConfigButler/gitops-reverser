// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// PruneDisabledAnnotation keeps an object from being pruned: set to "disabled", it is dropped from
// the inventory and left in the cluster.
const PruneDisabledAnnotation = "configbutler.ai/prune"

// Marks of another applier: an object carrying one is never pruned, whoever's inventory lists it.
const (
	fluxOwnerLabel    = "kustomize.toolkit.fluxcd.io/name"
	argoTrackingIDKey = "argocd.argoproj.io/tracking-id"
)

// prune deletes the objects of old that left the build, in reverse order, and returns the entries
// it kept in the inventory: those whose delete failed and will be tried again. Each object it
// will not delete is dropped from the inventory, and the log says why.
func (r *run) prune(ctx context.Context, rec *recorder, old []InventoryEntry,
	objects []*unstructured.Unstructured) ([]InventoryEntry, error) {
	inBuild := builtBy(rec, objects)
	old, kept := r.removedByPush(ctx, rec, r.withUnmarked(ctx, rec.push, old), inBuild)
	for i := len(old) - 1; i >= 0; i-- {
		e := old[i]
		if inBuild(e) {
			continue
		}
		if err := r.stage("pruning"); err != nil {
			return kept, err
		}
		retry, err := r.pruneOne(ctx, rec, e)
		if err != nil {
			// This one and every candidate not tried yet stay, for the next apply. An entry the build
			// holds is in the inventory already.
			for _, rest := range old[:i+1] {
				if !inBuild(rest) {
					kept = append(kept, rest)
				}
			}
			return kept, err
		}
		if retry {
			kept = append(kept, e)
		}
	}
	return kept, nil
}

// withUnmarked is old with the objects that the push took out of the folder and that name no FolderApplier: somebody made
// them through the Kubernetes API, Git had them, and no apply came between that and the push. old does not list them, or
// lists the object that had the name before. One that cannot be read now is left to the next push.
func (r *run) withUnmarked(ctx context.Context, p *push, old []InventoryEntry) []InventoryEntry {
	if p == nil {
		return old
	}
	old = slices.Clone(old)
	for key, c := range p.removed {
		if !c.gitHadIt() || slices.ContainsFunc(old, func(e InventoryEntry) bool { return e.UID == c.uid }) {
			continue
		}
		e := InventoryEntry{
			APIVersion: c.apiVersion,
			Kind:       key.kind,
			Namespace:  key.namespace,
			Name:       key.name,
			UID:        c.uid,
		}
		live := &metav1.PartialObjectMetadata{}
		live.SetGroupVersionKind(schema.FromAPIVersionAndKind(e.APIVersion, e.Kind))
		err := r.client.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: e.Name}, live)
		if err != nil || string(live.GetUID()) != c.uid || live.GetAnnotations()[protocol.OwnerAnnotation] != "" {
			continue
		}
		if i := slices.IndexFunc(old, func(e InventoryEntry) bool { return e.id() == key }); i >= 0 {
			old[i] = e
		} else {
			old = append(old, e)
		}
	}
	return old
}

// gitHadIt reports whether the request said what Git and the cluster agree on of an object that the push removed.
func (c *change) gitHadIt() bool { return c != nil && c.base != nil && !c.fromFile && c.uid != "" }

// claim names owner on an object that was read, when Git had it and no apply wrote a name on it yet.
func (c *change) claim(live *unstructured.Unstructured, owner string) {
	if c.gitHadIt() && live.GetAnnotations()[protocol.OwnerAnnotation] == "" {
		own(live, owner)
	}
}

// builtBy reports whether an inventory entry is an object of the build: by its name, or by the uid this run read or
// was answered for it.
//
// The name alone does not tell. kustomize puts its namespace on a custom resource it does not know to be
// cluster-scoped, and the API server leaves it out. Once the folder has another namespace, such an object is in the
// old inventory under another name, and pruning that one would delete what was just applied. Flux records the object
// as the API server answered it, which has the same effect.
func builtBy(rec *recorder, objects []*unstructured.Unstructured) func(InventoryEntry) bool {
	names, uids := map[objectKey]bool{}, map[string]bool{}
	for _, obj := range objects {
		names[keyOf(obj)] = true
		if uid := rec.state(keyOf(obj)).uid; uid != "" {
			uids[uid] = true
		}
	}
	return func(e InventoryEntry) bool { return names[e.id()] || uids[e.UID] }
}

// removedByPush leaves the objects in old that the request's push took out of the folder, and those that are built. What
// left in another way stays in the inventory while it is in the cluster, and is returned apart.
func (r *run) removedByPush(ctx context.Context, rec *recorder, old []InventoryEntry,
	inBuild func(InventoryEntry) bool) ([]InventoryEntry, []InventoryEntry) {
	var removed, kept []InventoryEntry
	for _, e := range old {
		if _, byPush := rec.push.removes(e); byPush || inBuild(e) {
			removed = append(removed, e)
		} else if gone, err := r.gone(ctx, e); err != nil || !gone {
			kept = append(kept, e)
		}
	}
	return removed, kept
}

// gone reports whether an object of the inventory is not in the cluster any more.
func (r *run) gone(ctx context.Context, e InventoryEntry) (bool, error) {
	live := &metav1.PartialObjectMetadata{}
	live.SetGroupVersionKind(schema.FromAPIVersionAndKind(e.APIVersion, e.Kind))
	err := r.client.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: e.Name}, live)
	return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
}

// pruneOne deletes one candidate if every check holds, and reports whether to keep it in the
// inventory for another try. An object that was edited since the version that Git had is kept.
func (r *run) pruneOne(ctx context.Context, rec *recorder, e InventoryEntry) (bool, error) {
	if left, reason := neverPruned(e); reason != "" {
		r.skipPrune(e, left, reason)
		return false, nil
	}
	c, _ := rec.push.removes(e)
	gv, _ := schema.ParseGroupVersion(e.APIVersion)
	if c != nil && c.base != nil {
		gv, _ = schema.ParseGroupVersion(c.apiVersion)
	}
	for range pruneAttempts {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(gv.WithKind(e.Kind))
		err := r.client.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: e.Name}, live)
		switch {
		case apierrors.IsNotFound(err):
			rec.push.gone(e, "")
			return false, nil
		case err != nil:
			return true, fmt.Errorf("%s: read before prune: %w", e.ref(), err)
		}
		c.claim(live, r.cfg.Owner)
		if left, reason := refusePrune(r.cfg.Owner, e, live); reason != "" {
			r.skipPrune(e, left, reason)
			return false, nil
		}
		if edited, err := r.keptForAnEdit(ctx, rec, e, c, live); edited || err != nil {
			return true, err
		}
		if done, err := r.deleteAt(ctx, rec, e, live); done || err != nil {
			return err != nil, err
		}
	}
	return true, fmt.Errorf("%s: %w", e.ref(), errPruneUnsettled)
}

// keptForAnEdit reports whether an object that the push removed is kept, since somebody edited it.
func (r *run) keptForAnEdit(ctx context.Context, rec *recorder, e InventoryEntry, c *change,
	live *unstructured.Unstructured) (bool, error) {
	if c == nil {
		return false, nil
	}
	edited, err := rec.push.edited(ctx, c, live)
	if err != nil {
		return false, fmt.Errorf("%s: compare before prune: %w", e.ref(), err)
	}
	if edited {
		r.logNotPruned(e, "edited since the version that Git had: not deleted") // counted once the run succeeds
		rec.push.kept = append(rec.push.kept, protocol.Kept{Object: *e.ref(), Reason: protocol.KeptNotDeleted})
		rec.push.gone(e, live.GetResourceVersion())
	}
	return edited, nil
}

// pruneAttempts bounds how often one candidate is read, checked and deleted again.
const pruneAttempts = 3

// deleteAt deletes the object at the uid and version it was checked at. It reports whether the
// candidate is done with; false with no error means: changed after the check, check it again.
func (r *run) deleteAt(
	ctx context.Context,
	rec *recorder,
	e InventoryEntry,
	live *unstructured.Unstructured,
) (bool, error) {
	uid, rv := types.UID(e.UID), live.GetResourceVersion()
	err := r.client.Delete(ctx, live,
		client.Preconditions{UID: &uid, ResourceVersion: &rv},
		client.PropagationPolicy(metav1.DeletePropagationBackground))
	switch {
	case err == nil:
		rec.push.gone(e, "")
		r.recordMu.Lock()
		defer r.recordMu.Unlock()
		r.out.Deleted = append(r.out.Deleted, e.UID)
		r.metrics.object(actionDeleted)
		return true, nil
	case apierrors.IsNotFound(err):
		rec.push.gone(e, "")
		return true, nil
	case apierrors.IsConflict(err), isAmbiguous(err):
		// Changed between the check and the delete, or the delete may have been accepted: the next
		// read tells.
		return false, nil
	default:
		if isSecret(live) || r.cfg.Decryption != nil { // the inventory does not say what was decrypted
			err = withhold(err)
		}
		r.metrics.left(notDeletedRefused)
		return false, fmt.Errorf("%s: delete: %w", e.ref(), err)
	}
}

// skipPrune counts and logs an object that left the folder for good and is not deleted.
func (r *run) skipPrune(e InventoryEntry, left notDeletedReason, reason string) {
	r.metrics.left(left)
	r.logNotPruned(e, reason)
}

func (r *run) logNotPruned(e InventoryEntry, reason string) {
	ctrl.Log.WithName("folder-apply").Info("not pruned", "folderApplier", r.cfg.Owner, "object", e.ref().String(),
		"reason", reason)
}

// neverPruned says why an entry is not deleted whatever the cluster holds, or "".
func neverPruned(e InventoryEntry) (notDeletedReason, string) {
	if e.UID == "" {
		return notDeletedOtherOwner, "never answered with a uid: not deleted"
	}
	gv, err := schema.ParseGroupVersion(e.APIVersion)
	if err != nil {
		return notDeletedProtected, fmt.Sprintf("apiVersion: %v", err)
	}
	if (gv.Group == "" && e.Kind == "Namespace") ||
		(gv.Group == "apiextensions.k8s.io" && e.Kind == "CustomResourceDefinition") {
		return notDeletedProtected, "a Namespace or a CustomResourceDefinition is never pruned: left behind"
	}
	return "", ""
}

var errPruneUnsettled = errors.New("the object kept changing between the check and the delete")

// refusePrune says why owner must not delete the live object, or "" when it may.
func refusePrune(owner string, e InventoryEntry, live *unstructured.Unstructured) (notDeletedReason,
	string) {
	switch {
	case string(live.GetUID()) != e.UID:
		return notDeletedOtherOwner, "recreated by someone else under the same name: not deleted"
	case live.GetDeletionTimestamp() != nil:
		return "", ""
	case live.GetAnnotations()[protocol.OwnerAnnotation] != owner:
		// Taken over, or let go by removing the annotation.
		return notDeletedOtherOwner, fmt.Sprintf("no longer this FolderApplier's (%s: %q): not deleted",
			protocol.OwnerAnnotation, live.GetAnnotations()[protocol.OwnerAnnotation])
	case live.GetAnnotations()[PruneDisabledAnnotation] == "disabled":
		return notDeletedProtected, "annotated " + PruneDisabledAnnotation + ": disabled"
	case reconcileDisabled(live):
		return notDeletedProtected, "annotated " + ReconcileAnnotation + ": disabled"
	case live.GetLabels()[fluxOwnerLabel] != "" || live.GetAnnotations()[argoTrackingIDKey] != "":
		return notDeletedOtherOwner, "carries another applier's marks: not deleted"
	}
	return "", ""
}
