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
func (s *apiServer) apply(
	t *testing.T,
	obj *unstructured.Unstructured,
	dryRun bool,
) (*unstructured.Unstructured, error) {
	t.Helper()
	opts := metav1.ApplyOptions{FieldManager: "applier", Force: true}
	if dryRun {
		opts.DryRun = []string{metav1.DryRunAll}
	}
	return s.dynamic.Resource(configMapsGVR).Namespace(obj.GetNamespace()).Apply(context.Background(),
		obj.GetName(), obj, opts)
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

	_, err := env.apply(t, configMap(ns, "web", map[string]any{"a": "1"}), false)
	require.NoError(t, err)
	read := &corev1.ConfigMap{}
	require.NoError(t, env.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, read))

	// A person's edit moves the object on.
	edited := read.DeepCopy()
	edited.Data["b"] = "person"
	require.NoError(t, env.client.Update(ctx, edited, client.FieldOwner("kubectl-edit")))

	stale := configMap(ns, "web", map[string]any{"a": "2"})
	stale.SetResourceVersion(read.ResourceVersion)
	_, err = env.apply(t, stale, false)
	require.True(t, apierrors.IsConflict(err), "an apply at a stale version is a conflict, got %v", err)

	current := configMap(ns, "web", map[string]any{"a": "2"})
	current.SetResourceVersion(edited.ResourceVersion)
	answer, err := env.apply(t, current, false)
	require.NoError(t, err)
	require.NotEqual(t, edited.ResourceVersion, answer.GetResourceVersion(), "the answer carries the new version")
}

// A dry-run apply answers with the version it was computed against, and stores nothing: the
// applier can take the version to precondition on from its dry run, with no extra read.
func TestServerSideApply_DryRunAnswersTheVersionItRead(t *testing.T) {
	env := startAPIServer(t)
	ctx := context.Background()
	ns := env.namespace(t, "dry-run")

	_, err := env.apply(t, configMap(ns, "web", map[string]any{"a": "1"}), false)
	require.NoError(t, err)
	live := &corev1.ConfigMap{}
	require.NoError(t, env.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, live))

	dry, err := env.apply(t, configMap(ns, "web", map[string]any{"a": "2"}), true)
	require.NoError(t, err)
	require.Equal(t, live.ResourceVersion, dry.GetResourceVersion())

	after := &corev1.ConfigMap{}
	require.NoError(t, env.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, after))
	require.Equal(t, live.ResourceVersion, after.ResourceVersion, "a dry run stores nothing")
	require.Equal(t, "1", after.Data["a"])
}

// An apply that changes nothing makes no version: its answer carries the version it was sent at,
// and the watch delivers nothing for it. The applier leaves such an answer out of its set.
func TestServerSideApply_UnchangedApplyMakesNoVersion(t *testing.T) {
	env := startAPIServer(t)
	ctx := context.Background()
	ns := env.namespace(t, "unchanged")

	first, err := env.apply(t, configMap(ns, "web", map[string]any{"a": "1"}), false)
	require.NoError(t, err)

	w, err := env.dynamic.Resource(configMapsGVR).Namespace(ns).Watch(ctx, metav1.ListOptions{
		ResourceVersion: first.GetResourceVersion(),
	})
	require.NoError(t, err)
	defer w.Stop()

	again := configMap(ns, "web", map[string]any{"a": "1"})
	again.SetResourceVersion(first.GetResourceVersion())
	answer, err := env.apply(t, again, false)
	require.NoError(t, err)
	require.Equal(t, first.GetResourceVersion(), answer.GetResourceVersion())

	// A marker write after it: the first event the watch delivers must be the marker's.
	_, err = env.apply(t, configMap(ns, "marker", map[string]any{"m": "1"}), false)
	require.NoError(t, err)
	ev := <-w.ResultChan()
	require.Equal(t, watch.Added, ev.Type)
	require.Equal(t, "marker", ev.Object.(*unstructured.Unstructured).GetName())
}
