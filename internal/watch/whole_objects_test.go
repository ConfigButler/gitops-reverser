// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// followedObject is a StorageClass as the cluster returns it: Git never holds its reclaimPolicy.
func followedObject(version, reclaim string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion":    "storage.k8s.io/v1",
		"kind":          "StorageClass",
		"reclaimPolicy": reclaim,
		"metadata": map[string]any{
			"name":            "fast",
			"uid":             "uid-fast",
			"resourceVersion": version,
			"generation":      int64(3),
			"managedFields":   []any{map[string]any{"manager": "kubectl"}},
			"annotations":     map[string]any{"kubectl.kubernetes.io/last-applied-configuration": "{}", "team": "a"},
		},
		"status": map[string]any{"seen": version},
	}}
}

// A push is merged into what the cluster had, also where Git never holds it. So the worker is told of such a change, as
// a version and not as an edit, and only when folder-apply applies the folder.
func TestDesiredStateChangeFilter_AChangeOfWhatGitNeverHoldsIsAVersion(t *testing.T) {
	update := string(types.OperationUpdate)
	offered := func(f *desiredStateChangeFilter, u *unstructured.Unstructured, whole bool) (git.Event, bool) {
		event := targetWatchGitEvent(configmapsGVR, u, update)
		if whole {
			event.Whole = git.WholeObject(u)
		}
		change, unchanged := f.check(u, &event, update)
		if !unchanged {
			f.accept(change)
		}
		return event, !unchanged
	}
	for name, whole := range map[string]bool{"folder-apply applies the folder": true, "nobody applies it, or Flux": false} {
		t.Run(name, func(t *testing.T) {
			f := newDesiredStateChangeFilter()
			first, routed := offered(f, followedObject("1", "Delete"), whole)
			require.True(t, routed)
			assert.False(t, first.VersionOnly)

			_, routed = offered(f, followedObject("2", "Delete"), whole)
			assert.False(t, routed, "only the status and the version changed")

			changed, routed := offered(f, followedObject("3", "Retain"), whole)
			assert.Equal(t, whole, routed)
			assert.Equal(t, whole, changed.VersionOnly)

			edited := followedObject("4", "Retain")
			edited.SetLabels(map[string]string{"team": "b"})
			event, routed := offered(f, edited, whole)
			assert.True(t, routed)
			assert.False(t, event.VersionOnly, "Git holds the labels")
		})
	}
}

func TestWholeObject_LeavesOutWhatNoPushChanges(t *testing.T) {
	u := followedObject("7", "Delete")
	before := u.DeepCopy()
	assert.JSONEq(t, `{"apiVersion":"storage.k8s.io/v1","kind":"StorageClass","reclaimPolicy":"Delete","metadata":{
		"name":"fast","uid":"uid-fast","resourceVersion":"7","generation":3,"annotations":{"team":"a"}}}`,
		string(git.WholeObject(u)))
	assert.Equal(t, before, u, "the object itself is not changed")
}

// A snapshot carries the whole objects when the worker needs them, and its baselines say so.
func TestReplaySnapshot_CarriesWholeObjectsWhenTheyAreFollowed(t *testing.T) {
	list := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*followedObject("1", "Delete")}}
	without := snapshotFromList(configmapsGVR, list, false)
	assert.Nil(t, without.desired[0].Whole)
	assert.Empty(t, without.baselines[k8stypes.UID("uid-fast")].whole)
	with := snapshotFromList(configmapsGVR, list, true)
	assert.Contains(t, string(with.desired[0].Whole), "reclaimPolicy")
	assert.NotEmpty(t, with.baselines[k8stypes.UID("uid-fast")].whole)
}

func TestFollowsWholeObjects_OnlyForAFolderApplyClaim(t *testing.T) {
	s := scheme.Scheme
	require.NoError(t, v1alpha3.AddToScheme(s))
	target := func(name string, ref *v1alpha3.ApplierClaimReference) *v1alpha3.GitTarget {
		return &v1alpha3.GitTarget{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name},
			Spec: v1alpha3.GitTargetSpec{ApplierClaimRef: ref}}
	}
	m := &Manager{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(
		target("plain", nil),
		target("flux", &v1alpha3.ApplierClaimReference{Kind: v1alpha3.ApplierClaimKindFlux, Name: "c"}),
		target("folder", &v1alpha3.ApplierClaimReference{Kind: v1alpha3.ApplierClaimKindFolderApply, Name: "c"}),
	).Build()}
	for name, want := range map[string]bool{"plain": false, "flux": false, "folder": true, "gone": false} {
		assert.Equal(
			t,
			want,
			m.followsWholeObjects(context.Background(), types.NewResourceReference(name, "team-a")),
			name,
		)
	}
}
