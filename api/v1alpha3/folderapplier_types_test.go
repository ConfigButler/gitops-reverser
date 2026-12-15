// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fullFolderApplier is a FolderApplier with every field set: its status is the applier's store, so a
// copy that shared a slice or map with the original would let one run's record change another's.
func fullFolderApplier() *FolderApplier {
	ref := FolderApplierObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "team-a", Name: "settings"}
	return &FolderApplier{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team-a"},
		Spec: FolderApplierSpec{
			Repository: "https://git.example/team.git", Branch: "main", Path: "apps", ServiceAccountName: "deployer",
			Timeout: &metav1.Duration{Duration: time.Minute}, Prune: new(true),
			TakeOverFrom: []string{"team-a/old-web"},
		},
		Status: FolderApplierStatus{
			ObservedGeneration: 2,
			Conditions:         []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Serving"}},
			Operation: &FolderApplierOperation{ID: "run-1", Commit: "c1", Mode: "apply", Phase: "Succeeded",
				OwnedByAnother: []FolderApplierOwnedObject{{Object: ref, Owner: "team-a/other"}}},
			Inventory: []FolderApplierInventoryEntry{{FolderApplierObjectRef: ref, UID: "u1"}},
			Plan: []FolderApplierPlanEntry{{
				Object: ref, Action: "apply", ReadVersion: "10", Expect: map[string]string{"/f:data": `"x"`},
			}},
		},
	}
}

// A FolderApplier prunes unless it says not to.
func TestFolderApplier_PrunesUnlessItSaysNotTo(t *testing.T) {
	require.True(t, (&FolderApplier{}).Prunes())
	require.True(t, (&FolderApplier{Spec: FolderApplierSpec{Prune: new(true)}}).Prunes())
	require.False(t, (&FolderApplier{Spec: FolderApplierSpec{Prune: new(false)}}).Prunes())
}

func TestFolderApplier_DeepCopySharesNothingWithTheOriginal(t *testing.T) {
	original := fullFolderApplier()
	copied := original.DeepCopy()
	require.Equal(t, original, copied)

	copied.Spec.Timeout.Duration = time.Hour
	copied.Status.Operation.Phase = "Failed"
	copied.Status.Operation.OwnedByAnother[0].Owner = "team-a/another"
	*copied.Spec.Prune = false
	copied.Spec.TakeOverFrom[0] = "team-b/web"
	copied.Status.Inventory[0].UID = "u2"
	copied.Status.Plan[0].Expect["/f:data"] = `"y"`
	copied.Status.Conditions[0].Reason = "Other"
	require.Equal(t, fullFolderApplier(), original, "changing the copy changed the original")

	list := &FolderApplierList{Items: []FolderApplier{*original}}
	listCopy, ok := list.DeepCopyObject().(*FolderApplierList)
	require.True(t, ok)
	require.Equal(t, list, listCopy)
	objCopy, ok := original.DeepCopyObject().(*FolderApplier)
	require.True(t, ok)
	require.Equal(t, original, objCopy)
	var nilApplier *FolderApplier
	require.Nil(t, nilApplier.DeepCopy())
}
