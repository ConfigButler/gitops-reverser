// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// What folder-apply leaves in the cluster where Flux deletes it (cmd/folder-apply/README.md, "What a Flux user should
// know"). Two more have a test elsewhere: TestScenario_AnEmptiedFolderPrunesNothing, and
// TestScenario_ANamespaceThatLeavesTheFolderIsLeftBehind. What spec.ignore adds to is in internal/depgraph,
// TestSourceFiles_KeepOutWhatFluxLeavesOutByDefaultWithAnIgnoreToo.

// Deleting a FolderApplier leaves every object it applied. Flux deletes the objects of a Kustomization that prunes.
func TestProcess_DeletingAFolderApplierLeavesItsObjects(t *testing.T) {
	ctx := context.Background()
	s := startAPIServer(t)
	ns := s.namespace(t, "process-deleted")
	p, apply := remoteApplier(t, ns, inCluster("self"))
	require.NoError(t, p.client.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "self"},
		Data:       map[string][]byte{"value": kubeConfigOf(t, s.config, nil)}}))
	key := types.NamespacedName{Namespace: ns, Name: "web"}
	files := map[string]string{
		"apps/kustomization.yaml": kustomizationYAML("cm.yaml") + "namespace: " + ns + "\n",
		"apps/cm.yaml":            configMapYAML("kept"),
	}
	run := apply(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)

	da := p.get(t, key)
	require.True(t, da.Prunes())
	require.NoError(t, p.client.Delete(ctx, &da))
	p.reconcile(t, key)
	require.Nil(t, p.host.Applier(key), "it is gone at once: no finalizer holds it")
	var kept corev1.ConfigMap
	require.NoError(t, s.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "kept"}, &kept))
	require.Nil(t, kept.DeletionTimestamp)
}

// A CustomResourceDefinition that leaves the folder stays, and every object of its kind with it. The custom resource
// beside it is pruned as any object is.
func TestScenario_ACustomResourceDefinitionThatLeavesTheFolderIsLeftBehind(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "s-prune-crd", true)
	crdYAML := `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: anchors.prune.configbutler.ai}
spec:
  group: prune.configbutler.ai
  names: {kind: Anchor, listKind: AnchorList, plural: anchors, singular: anchor}
  scope: Namespaced
  versions:
    - {name: v1, served: true, storage: true, schema: {openAPIV3Schema: {type: object}}}
`
	files := webFolder(fx.ns, 1)
	files["apps/web/kustomization.yaml"] += "  - crd.yaml\n  - anchor.yaml\n"
	files["apps/web/crd.yaml"] = crdYAML
	files["apps/web/anchor.yaml"] = "apiVersion: prune.configbutler.ai/v1\nkind: Anchor\nmetadata: {name: a}\n"
	run := fx.run(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)

	run = fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Deleted, 1, "the Anchor alone")
	crd := &metav1.PartialObjectMetadata{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	require.NoError(t, fx.env.client.Get(ctx, types.NamespacedName{Name: "anchors.prune.configbutler.ai"}, crd))
	require.Nil(t, crd.DeletionTimestamp)
}
