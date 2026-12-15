// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fullDirectApplier is a DirectApplier with every field set: its status is the applier's store, so a
// copy that shared a slice or map with the original would let one run's record change another's.
func fullDirectApplier() *DirectApplier {
	ref := DirectApplierObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "team-a", Name: "settings"}
	return &DirectApplier{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team-a"},
		Spec: DirectApplierSpec{
			Repository: "https://git.example/team.git", Branch: "main", Path: "apps", ServiceAccountName: "deployer",
			Timeout: &metav1.Duration{Duration: time.Minute}, Prune: true,
		},
		Status: DirectApplierStatus{
			ObservedGeneration: 2,
			Conditions:         []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Serving"}},
			Operation:          &DirectApplierOperation{ID: "run-1", Commit: "c1", Mode: "apply", Phase: "Succeeded"},
			Inventory:          []DirectApplierInventoryEntry{{DirectApplierObjectRef: ref, UID: "u1"}},
			Plan: []DirectApplierPlanEntry{{
				Object: ref, Action: "apply", ReadVersion: "10", Expect: map[string]string{"/f:data": `"x"`},
			}},
		},
	}
}

func TestDirectApplier_DeepCopySharesNothingWithTheOriginal(t *testing.T) {
	original := fullDirectApplier()
	copied := original.DeepCopy()
	require.Equal(t, original, copied)

	copied.Spec.Timeout.Duration = time.Hour
	copied.Status.Operation.Phase = "Failed"
	copied.Status.Inventory[0].UID = "u2"
	copied.Status.Plan[0].Expect["/f:data"] = `"y"`
	copied.Status.Conditions[0].Reason = "Other"
	require.Equal(t, fullDirectApplier(), original, "changing the copy changed the original")

	list := &DirectApplierList{Items: []DirectApplier{*original}}
	listCopy, ok := list.DeepCopyObject().(*DirectApplierList)
	require.True(t, ok)
	require.Equal(t, list, listCopy)
	objCopy, ok := original.DeepCopyObject().(*DirectApplier)
	require.True(t, ok)
	require.Equal(t, original, objCopy)
	var nilApplier *DirectApplier
	require.Nil(t, nilApplier.DeepCopy())
}

func TestDirectClaimAuth_DeepCopyKeepsTheTokenChoice(t *testing.T) {
	auth := DirectClaimAuth{ServiceAccountToken: &DirectClaimServiceAccountToken{}}
	copied := auth.DeepCopy()
	require.NotNil(t, copied.ServiceAccountToken)
	require.Nil(t, copied.HMAC)
}
