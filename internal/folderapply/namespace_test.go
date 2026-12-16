// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// A folder whose kustomization gets another namespace moves: its objects are created there and deleted where they
// were. A cluster-scoped object of it stays the one it was. kustomize does not know that a Ring has no namespace and
// names one on it, so it looks like an object that left the folder.
func TestScenario_AFolderThatGetsAnotherNamespaceMovesAndKeepsItsClusterScopedObjects(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "s-moves", true)
	second := fx.env.namespace(t, "s-moves-second")
	const crd = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: rings.moves.configbutler.ai}
spec:
  group: moves.configbutler.ai
  names: {kind: Ring, listKind: RingList, plural: rings, singular: ring}
  scope: Cluster
  versions:
    - {name: v1, served: true, storage: true, schema: {openAPIV3Schema: {type: object}}}
`
	folder := func(namespace string, resources ...string) map[string]string {
		return map[string]string{
			"apps/web/kustomization.yaml": kustomizationYAML(resources...) + "namespace: " + namespace + "\n",
			"apps/web/cm.yaml":            configMapYAML("web"),
			"apps/web/crd.yaml":           crd,
			"apps/web/ring.yaml": "apiVersion: moves.configbutler.ai/v1\nkind: Ring\nmetadata: {name: a}\n" +
				"---\napiVersion: moves.configbutler.ai/v1\nkind: Ring\nmetadata: {name: b}\n",
		}
	}
	ringUID := func(name string) string {
		t.Helper()
		obj := &metav1.PartialObjectMetadata{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "moves.configbutler.ai", Version: "v1", Kind: "Ring"})
		require.NoError(t, fx.env.client.Get(ctx, types.NamespacedName{Name: name}, obj))
		return string(obj.UID)
	}

	all := []string{"cm.yaml", "crd.yaml", "ring.yaml"}
	run := fx.run(folder(fx.ns, all...))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	var before, after corev1.ConfigMap
	require.NoError(t, fx.env.client.Get(ctx, types.NamespacedName{Namespace: fx.ns, Name: "web"}, &before))
	rings := []string{ringUID("a"), ringUID("b")}

	// The same again writes nothing: the Rings were read where they are, without the namespace kustomize gave them.
	run = fx.run(folder(fx.ns, all...))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Empty(t, run.Written)

	run = fx.run(folder(second, all...))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Equal(t, []string{string(before.UID)}, run.Deleted, "the ConfigMap where it was, and nothing else")
	require.NoError(t, fx.env.client.Get(ctx, types.NamespacedName{Namespace: second, Name: "web"}, &after))
	err := fx.env.client.Get(ctx, types.NamespacedName{Namespace: fx.ns, Name: "web"}, &before)
	require.True(t, apierrors.IsNotFound(err), "%v", err)
	kept := []string{ringUID("a"), ringUID("b")}
	require.Equal(t, rings, kept)

	// The Rings are still the folder's: they go when their file does.
	run = fx.run(folder(second, "cm.yaml", "crd.yaml"))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.ElementsMatch(t, rings, run.Deleted)
}
