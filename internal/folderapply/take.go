// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fluxcd/pkg/ssa"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// A field that left the folder stays in the cluster as long as another manager holds it: server-side
// apply removes only what the applier alone holds. Somebody sets a field with kubectl edit, it is
// mirrored, and a later commit drops it: kubectl would keep it there, and the next snapshot would write
// it back to Git. As kustomize-controller does, the applier takes over every field of the managers it
// does not respect, and the apply after it removes what the folder dropped.
//
// That is a write of its own, which changes who holds the fields and no value, so it is done only for an
// object where such a manager holds a field the folder does not set. It is planned, stored and reported
// as any write is.

// takenManagers are the managers whose fields the applier takes over, matched by prefix:
// kustomize-controller's, those extra names, and every other FolderApplier. An object another one
// applies is refused before this; one that may be written was handed over or let go.
func takenManagers(extra []string) []ssa.FieldManager {
	const apply, update = metav1.ManagedFieldsOperationApply, metav1.ManagedFieldsOperationUpdate
	out := []ssa.FieldManager{
		{Name: "kubectl", OperationType: apply},
		{Name: "kubectl", OperationType: update},
		{Name: "before-first-apply", OperationType: update},
		{Name: managerPrefix, OperationType: apply},
	}
	for _, name := range extra {
		out = append(out, ssa.FieldManager{Name: name, OperationType: apply},
			ssa.FieldManager{Name: name, OperationType: update})
	}
	return out
}

// leftover reports whether a manager of managers other than own holds a field, in managed, that obj
// does not set.
func leftover(obj *unstructured.Unstructured, managed []metav1.ManagedFieldsEntry, managers []ssa.FieldManager,
	own string) bool {
	for _, entry := range managed {
		if entry.Subresource != "" || entry.FieldsV1 == nil || !isOf(entry, managers) ||
			(entry.Manager == own && entry.Operation == metav1.ManagedFieldsOperationApply) {
			continue
		}
		held := &fieldpath.Set{}
		if err := held.FromJSON(bytes.NewReader(entry.FieldsV1.GetRawBytes())); err != nil {
			continue
		}
		found := false
		held.Leaves().Iterate(func(p fieldpath.Path) {
			_, set := protocol.FieldValue(obj.Object, p)
			found = found || !set
		})
		if found {
			return true
		}
	}
	return false
}

func isOf(entry metav1.ManagedFieldsEntry, managers []ssa.FieldManager) bool {
	for _, m := range managers {
		if entry.Operation == m.OperationType && strings.HasPrefix(entry.Manager, m.Name) {
			return true
		}
	}
	return false
}

// take is one object whose fields are about to be taken over.
type take struct {
	obj *unstructured.Unstructured
	// readVersion is the version the fields are taken over at, and patch what does it there.
	readVersion string
	patch       []byte
	expect      map[string]string
}

// takeFields takes the fields other managers hold over for every object of the stage that needs it. Each
// is read whole first: the values it has tell the version this makes from an edit, should its answer be
// lost. A recovery takes nothing over, since an edit made meanwhile must win.
func (r *run) takeFields(ctx context.Context, rec *recorder, stage []*unstructured.Unstructured) error {
	if !rec.force {
		return nil
	}
	managers := takenManagers(r.cfg.OverrideManagers)
	var candidates []*unstructured.Unstructured
	for _, obj := range stage {
		if rec.holdsLeftover(obj, managers) {
			candidates = append(candidates, obj)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	if err := each(candidates, r.cfg.Concurrency, func(obj *unstructured.Unstructured) error {
		if err := rec.reread(ctx, obj, rec.state(keyOf(obj))); err != nil {
			return fmt.Errorf("read %s: %w", refOf(obj), err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := rec.refuseAny(candidates); err != nil {
		return err
	}
	var takes []*take
	for _, obj := range candidates {
		t, needed, err := rec.planTake(obj, managers)
		if err != nil {
			return err
		}
		if needed {
			takes = append(takes, t)
		}
	}
	if err := r.storePlan(ctx); err != nil {
		return err
	}
	return each(takes, r.cfg.Concurrency, func(t *take) error { return rec.take(ctx, t) })
}

func (r *recorder) holdsLeftover(obj *unstructured.Unstructured, managers []ssa.FieldManager) bool {
	s := r.state(keyOf(obj))
	r.mu.Lock()
	defer r.mu.Unlock()
	managed := s.managed
	s.managed = nil // a stage's managedFields are not kept
	return leftover(obj, managed, managers, r.manager)
}

// planTake announces that the fields of an object read whole are about to be taken over; false when there is
// nothing to take any more. The object read is not kept.
func (r *recorder) planTake(obj *unstructured.Unstructured, managers []ssa.FieldManager) (*take, bool, error) {
	s := r.state(keyOf(obj))
	r.mu.Lock()
	defer r.mu.Unlock()
	live := s.live
	s.live = nil
	if live == nil {
		return nil, false, nil
	}
	patches, err := ssa.PatchReplaceFieldsManagers(live, managers, r.manager)
	if err != nil || len(patches) == 0 {
		return nil, false, err
	}
	// The precondition: with the version read in it, the patch is refused once anything wrote the object
	// since.
	body, err := json.Marshal([]any{
		patches[0], map[string]any{"op": "replace", "path": "/metadata/resourceVersion", "value": s.readVersion},
	})
	if err != nil {
		return nil, false, err
	}
	t := &take{obj: obj, readVersion: s.readVersion, patch: body, expect: valuesBefore(obj, live, r.key)}
	r.emit(protocol.Event{
		Event: protocol.EventPlan, Object: refOf(obj), UID: s.uid, ReadVersion: s.readVersion,
		Action: protocol.ActionTake, Expect: t.expect,
	})
	return t, true, nil
}

// take sends one take at the version read. When something wrote the object since, it is left for the next
// apply: the object's write goes on from the version there is now.
func (r *recorder) take(ctx context.Context, t *take) error {
	s := r.state(keyOf(t.obj))
	for attempt := 0; ; attempt++ {
		answer := &metav1.PartialObjectMetadata{}
		answer.SetGroupVersionKind(t.obj.GroupVersionKind())
		answer.SetNamespace(t.obj.GetNamespace())
		answer.SetName(t.obj.GetName())
		err := r.client.Patch(ctx, answer, client.RawPatch(types.JSONPatchType, t.patch), client.FieldOwner(r.manager))
		switch {
		case err == nil:
			return r.took(t, s, answer)
		case apierrors.IsConflict(err), apierrors.IsNotFound(err):
			return r.reread(ctx, t.obj, s)
		case !isAmbiguous(err):
			return fmt.Errorf("%s: take over the fields of other managers: %w", refOf(t.obj), err)
		}
		landed, rerr := r.landed(ctx, t.obj, s, t.readVersion)
		if rerr != nil || landed {
			r.emit(protocol.Event{Event: protocol.EventUnknown, Object: refOf(t.obj), ReadVersion: t.readVersion,
				Reason: err.Error(), Expect: t.expect})
			return fmt.Errorf("%s: write has no answer, and something wrote the object: %w", refOf(t.obj), err)
		}
		if attempt >= r.retries {
			return err
		}
	}
}

// took records the answer of a take: the version the object's own write is sent at.
func (r *recorder) took(t *take, s *objectState, answer *metav1.PartialObjectMetadata) error {
	if r.afterAnswer != nil {
		if err := r.afterAnswer("took", t.obj); err != nil {
			return err
		}
	}
	r.mu.Lock()
	s.seeMetadata(answer)
	r.mu.Unlock()
	if answer.GetResourceVersion() == t.readVersion {
		return nil
	}
	r.emit(protocol.Event{
		Event: protocol.EventTake, Object: refOf(t.obj), UID: string(answer.GetUID()),
		ReadVersion: t.readVersion, Version: answer.GetResourceVersion(),
	})
	return nil
}

// maxValuesBefore bounds how many values a take's plan names: it is stored for each object.
const maxValuesBefore = 4

// valuesBefore are values of live, the object as it is before an apply of obj, that tell it apart from what
// the apply makes of it: a take leaves the object as it is. Those obj changes come first, and one it keeps
// stands in when obj only adds fields, which no value of live can name. Nil when obj changes nothing: the
// values the apply leaves describe the take's version too then.
func valuesBefore(obj, live *unstructured.Unstructured, key []byte) map[string]string {
	var changed, kept []fieldpath.Path
	added := false
	// What names the object is in every version of it, and tells none from another.
	identity := fieldpath.MakePathOrDie("apiVersion")
	mapLeaves(nil, obj.Object, func(p fieldpath.Path, v any) {
		before, there := protocol.FieldValue(live.Object, p)
		switch {
		case v == nil || isOwnerAnnotation(p):
		case !there:
			added = true
		case protocol.Canonical(before) != protocol.Canonical(v):
			changed = append(changed, p)
		case len(p) > 1 && *p[0].FieldName != "metadata":
			kept = append(kept, p)
		}
	})
	switch {
	case len(changed) > maxValuesBefore:
		changed = changed[:maxValuesBefore]
	case len(changed) == 0 && !added:
		return nil
	case len(changed) == 0:
		changed = append(kept, identity)[:1]
	}
	return protocol.ExpectedAt(live, fieldpath.NewSet(changed...), key)
}

func isOwnerAnnotation(p fieldpath.Path) bool {
	return p.Equals(fieldpath.MakePathOrDie("metadata", "annotations", protocol.OwnerAnnotation))
}

// mapLeaves calls fn for every value of obj that is not a map, a list as one, in the order of their names.
func mapLeaves(at fieldpath.Path, obj map[string]any, fn func(p fieldpath.Path, v any)) {
	for _, name := range sortedKeys(obj) {
		p := append(at.Copy(), fieldpath.PathElement{FieldName: &name})
		if m, isMap := obj[name].(map[string]any); isMap {
			mapLeaves(p, m, fn)
			continue
		}
		fn(p, obj[name])
	}
}
