// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fluxcd/pkg/ssa"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// A field that left the folder stays in the cluster as long as another manager holds it: server-side
// apply removes only what the applier alone holds. Somebody sets a field with kubectl edit, it is
// mirrored, and a later commit drops it: kubectl would keep it there, and the next snapshot would write
// it back to Git. As kustomize-controller does, the applier takes over every field of the managers it
// does not respect, and the apply after it removes what the folder dropped.
//
// That is a write of its own, which changes who holds the fields and no value, so it is done only for an
// object where such a manager holds a field the folder does not set.

// takenManagers are the managers whose fields the applier takes over, matched by prefix:
// kustomize-controller's, those extra names, and every other FolderApplier. An object that names another
// one is refused before this, so that is one that was let go of, by removing its annotation.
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
		held.Leaves().Iterate(func(p fieldpath.Path) { found = found || !holdsField(obj.Object, p) })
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

// takeFields takes the fields other managers hold over, for an object of the stage that needs it, before the
// object's own write. Both are sent at the version last read. When somebody writes the object in between,
// the conflict has it read again, and looked at again.
func (r *recorder) takeFields(ctx context.Context, obj *unstructured.Unstructured, managers []ssa.FieldManager) error {
	if !leftover(obj, r.state(keyOf(obj)).managed, managers, r.manager) {
		return nil
	}
	err := r.send(ctx, obj, errUnknownWriter, func(at string) (client.Object, error) {
		answer := &metav1.PartialObjectMetadata{}
		answer.SetGroupVersionKind(obj.GroupVersionKind())
		answer.SetNamespace(obj.GetNamespace())
		answer.SetName(obj.GetName())
		live := &unstructured.Unstructured{Object: map[string]any{}}
		live.SetManagedFields(r.state(keyOf(obj)).managed)
		patches, err := ssa.PatchReplaceFieldsManagers(live, managers, r.manager)
		if err != nil || len(patches) == 0 {
			return nil, err
		}
		// With the version read in it, the patch is refused once anything wrote the object since.
		body, err := json.Marshal([]any{
			patches[0], map[string]any{"op": "replace", "path": "/metadata/resourceVersion", "value": at},
		})
		if err != nil {
			return nil, err
		}
		return answer, r.client.Patch(ctx, answer, client.RawPatch(types.JSONPatchType, body),
			client.FieldOwner(r.manager))
	})
	if err != nil {
		return fmt.Errorf("take over the fields of other managers: %w", err)
	}
	return nil
}
