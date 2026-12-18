// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/fluxcd/pkg/ssa"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A field that left the folder stays in the cluster as long as another manager holds it: server-side
// apply removes only what the applier alone holds. Somebody sets a field with kubectl edit, it is
// mirrored, and a later commit drops it: kubectl would keep it there, and the next snapshot would write
// it back to Git. As kustomize-controller does, the applier takes over every field of the managers it
// does not respect, and the apply after it removes what the folder dropped.
//
// That is a write of its own, which changes who holds the fields and no value. It is done at every apply, for each
// object where such a manager holds any field, so once after each edit. The dry run comes before it, and a commit that
// is only valid without a field kubectl holds fails there: the sooner the fields are taken over, the rarer that is.
// The dry run cannot tell what the object's own write changes once the fields are the applier's, so that write always
// follows.

// takenManagers are the managers whose fields the applier takes over, matched by prefix:
// kustomize-controller's, those extra names, and every other FolderApplier. An object that names another
// one is refused before this, so that is one that was let go of, by removing its annotation. Its own fields are among
// them where it merged a push: server-side apply holds those for another manager's.
func takenManagers(extra []string) []ssa.FieldManager {
	const apply, update = metav1.ManagedFieldsOperationApply, metav1.ManagedFieldsOperationUpdate
	out := []ssa.FieldManager{
		{Name: "kubectl", OperationType: apply},
		{Name: "kubectl", OperationType: update},
		{Name: "before-first-apply", OperationType: update},
		{Name: managerPrefix, OperationType: apply},
		{Name: managerPrefix, OperationType: update}, // the merge of a push (applyChange)
	}
	for _, name := range extra {
		out = append(out, ssa.FieldManager{Name: name, OperationType: apply},
			ssa.FieldManager{Name: name, OperationType: update})
	}
	return out
}

// takeFields takes the fields other managers hold over, for an object where they hold any, before the
// object's own write, and reports whether it did. Both are sent at the version last read. When somebody writes the object in between,
// the conflict has it read again, and looked at again.
func (r *recorder) takeFields(ctx context.Context, obj *unstructured.Unstructured, managers []ssa.FieldManager) (bool,
	error) {
	took := false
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
		err = r.client.Patch(ctx, answer, client.RawPatch(types.JSONPatchType, body), client.FieldOwner(r.manager))
		took = err == nil
		return answer, err
	})
	if err != nil {
		return false, fmt.Errorf("take over the fields of other managers: %w", err)
	}
	return took, nil
}
