// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The facts about the API server the applier's classification rests on, pinned by execution. If
// one of them stops holding, the (uid, resourceVersion) set is no longer exact and the plan stops.

// apply sends a server-side apply as the applier does, and returns the answer.
func (s *apiServer) apply(t *testing.T, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	t.Helper()
	return s.dynamic.Resource(configMapsGVR).Namespace(obj.GetNamespace()).Apply(context.Background(),
		obj.GetName(), obj, metav1.ApplyOptions{FieldManager: "applier", Force: true})
}

func configMap(namespace, name string, data map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"namespace": namespace, "name": name},
		"data":     data,
	}}
}

// A server-side apply that carries a resourceVersion is refused with a conflict when the live
// object has moved past it, and accepted when it has not. This is what lets the applier claim
// exactly the first version after the one it read.
func TestServerSideApply_ResourceVersionIsAPrecondition(t *testing.T) {
	env := startAPIServer(t)
	ctx := context.Background()
	ns := env.namespace(t, "precondition")

	_, err := env.apply(t, configMap(ns, "web", map[string]any{"a": "1"}))
	require.NoError(t, err)
	read := &corev1.ConfigMap{}
	require.NoError(t, env.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, read))

	// A person's edit moves the object on.
	edited := read.DeepCopy()
	edited.Data["b"] = "person"
	require.NoError(t, env.client.Update(ctx, edited, client.FieldOwner("kubectl-edit")))

	stale := configMap(ns, "web", map[string]any{"a": "2"})
	stale.SetResourceVersion(read.ResourceVersion)
	_, err = env.apply(t, stale)
	require.True(t, apierrors.IsConflict(err), "an apply at a stale version is a conflict, got %v", err)

	current := configMap(ns, "web", map[string]any{"a": "2"})
	current.SetResourceVersion(edited.ResourceVersion)
	answer, err := env.apply(t, current)
	require.NoError(t, err)
	require.NotEqual(t, edited.ResourceVersion, answer.GetResourceVersion(), "the answer carries the new version")
}

// An apply that changes nothing makes no version: its answer carries the version it was sent at,
// and the watch delivers nothing for it. The applier leaves such an answer out of its set.
func TestServerSideApply_UnchangedApplyMakesNoVersion(t *testing.T) {
	env := startAPIServer(t)
	ctx := context.Background()
	ns := env.namespace(t, "unchanged")

	first, err := env.apply(t, configMap(ns, "web", map[string]any{"a": "1"}))
	require.NoError(t, err)

	w, err := env.dynamic.Resource(configMapsGVR).Namespace(ns).Watch(ctx, metav1.ListOptions{
		ResourceVersion: first.GetResourceVersion(),
	})
	require.NoError(t, err)
	defer w.Stop()

	again := configMap(ns, "web", map[string]any{"a": "1"})
	again.SetResourceVersion(first.GetResourceVersion())
	answer, err := env.apply(t, again)
	require.NoError(t, err)
	require.Equal(t, first.GetResourceVersion(), answer.GetResourceVersion())

	// A marker write after it: the first event the watch delivers must be the marker's.
	_, err = env.apply(t, configMap(ns, "marker", map[string]any{"m": "1"}))
	require.NoError(t, err)
	ev := <-w.ResultChan()
	require.Equal(t, watch.Added, ev.Type)
	require.Equal(t, "marker", ev.Object.(*unstructured.Unstructured).GetName())
}

// Alice sets a to a2, the applier writes a1 over it, and Bob patches b. Bob's request names b alone, and the version it
// makes is the whole object, with the applier's a1: nothing in it tells that Bob did not choose a1. A Repair of the
// commit that holds Alice's edit and not Bob's then writes over b, and keeps only what the commit does not name. So
// waiting for the Repair before Bob's edit is read loses his edit of b instead of hers of a
// (docs/facts/second-edit-before-a-repair.md).
func TestSecondEdit_TheVersionHoldsTheApplierValueAndARepairWritesOverIt(t *testing.T) {
	env := startAPIServer(t)
	ns := env.namespace(t, "second-edit")
	patch := func(body string) *unstructured.Unstructured {
		t.Helper()
		made, err := env.dynamic.Resource(configMapsGVR).Namespace(ns).Patch(context.Background(), "web",
			types.MergePatchType, []byte(body), metav1.PatchOptions{FieldManager: "kubectl-edit"})
		require.NoError(t, err)
		return made
	}
	data := func(obj *unstructured.Unstructured) map[string]string {
		t.Helper()
		values, _, err := unstructured.NestedStringMap(obj.Object, "data")
		require.NoError(t, err)
		return values
	}
	applied := configMap(ns, "web", map[string]any{"a": "a1", "b": "b1"})
	_, err := env.apply(t, applied)
	require.NoError(t, err)

	require.Equal(t, map[string]string{"a": "a2", "b": "b1"}, data(patch(`{"data":{"a":"a2"}}`)))
	_, err = env.apply(t, applied)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"a": "a1", "b": "b2", "c": "new"},
		data(patch(`{"data":{"b":"b2","c":"new"}}`)), "Bob's version holds the applier's a1")

	repaired, err := env.apply(t, configMap(ns, "web", map[string]any{"a": "a2", "b": "b1"}))
	require.NoError(t, err)
	require.Equal(t, map[string]string{"a": "a2", "b": "b1", "c": "new"}, data(repaired),
		"the Repair puts a back, writes over b, and keeps the field the commit does not name")
}

// A 409 does not bring the overwritten value back. Bob read the object before the applier wrote over Alice's a2, so his
// update is refused. The version he has to read again is the applier's, and his next update succeeds with a1 in it.
func TestSecondEdit_AConflictMakesTheSecondWriterReadTheApplierValue(t *testing.T) {
	env := startAPIServer(t)
	ctx := context.Background()
	ns := env.namespace(t, "second-edit-conflict")
	key := types.NamespacedName{Namespace: ns, Name: "web"}
	applied := configMap(ns, "web", map[string]any{"a": "a1", "b": "b1"})
	_, err := env.apply(t, applied)
	require.NoError(t, err)

	object := &corev1.ConfigMap{}
	require.NoError(t, env.client.Get(ctx, key, object))
	object.Data["a"] = "a2"
	require.NoError(t, env.client.Update(ctx, object), "Alice's save succeeds")
	bobs := object.DeepCopy()
	_, err = env.apply(t, applied)
	require.NoError(t, err, "the applier names no version, so nothing refuses it")

	bobs.Data["b"] = "b2"
	require.True(t, apierrors.IsConflict(env.client.Update(ctx, bobs)), "Bob's version is older than the applier's")
	require.NoError(t, env.client.Get(ctx, key, bobs))
	bobs.Data["b"] = "b2"
	require.NoError(t, env.client.Update(ctx, bobs))
	require.Equal(t, map[string]string{"a": "a1", "b": "b2"}, bobs.Data)
}
