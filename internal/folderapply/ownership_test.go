// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Each FolderApplier is a field manager of its own, also when its name is too long for one.
func TestFieldManagerOf_IsTheFolderAppliersOwn(t *testing.T) {
	require.Equal(t, "folder-apply/team-a/web", fieldManagerOf("team-a/web"))
	long := "team-a/" + strings.Repeat("a", 250)
	a, b := fieldManagerOf(long+"-1"), fieldManagerOf(long+"-2")
	require.Len(t, a, maxManagerBytes)
	require.True(t, strings.HasPrefix(a, managerPrefix))
	require.NotEqual(t, a, b)
	require.Equal(t, a, fieldManagerOf(long+"-1"))

	env := startAPIServer(t)
	cm := configMap(env.namespace(t, "long-manager"), "settings", map[string]any{"color": "blue"})
	applyAs(t, cm, a)
}

// movingFrom is two FolderAppliers, a and b, with the ConfigMap "moving" applied by a, and what reads it.
func movingFrom(t *testing.T, ns string) (*process, func(name, value string, configMaps ...string) protocol.Run,
	func() corev1.ConfigMap) {
	t.Helper()
	p, apply := twoAppliers(t, ns)
	run := apply("a", "a", "moving", "staying")
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	return p, apply, func() corev1.ConfigMap {
		var cm corev1.ConfigMap
		require.NoError(t, p.client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "moving"}, &cm))
		return cm
	}
}

// An object moves to another folder in two commits and is never deleted. The first adds it to the new folder,
// whose FolderApplier names the old one in spec.takeOverFrom; the second removes it from the old one, whose
// prune leaves it alone.
func TestProcess_AMoveInTwoCommitsKeepsTheObject(t *testing.T) {
	ctx := context.Background()
	ns := startAPIServer(t).namespace(t, "process-move-in-two")
	p, apply, moving := movingFrom(t, ns)
	before := moving()
	// a holds a label that b's folder does not.
	applyAs(t, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{
			"name": "moving", "namespace": ns, "labels": map[string]any{"from": "a"},
			"annotations": map[string]any{protocol.OwnerAnnotation: ns + "/a"},
		}, "data": map[string]any{"value": "a"},
	}}, fieldManagerOf(ns+"/a"))

	key := types.NamespacedName{Namespace: ns, Name: "b"}
	da := p.get(t, key)
	da.Spec.TakeOverFrom = []string{ns + "/a"}
	require.NoError(t, p.client.Update(ctx, &da))
	p.reconcile(t, key)
	run := apply("b", "b", "moving")
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	after := moving()
	require.Equal(t, ns+"/b", after.Annotations[protocol.OwnerAnnotation])
	require.Empty(t, after.Labels, "no field of the old one stays behind")
	for _, entry := range after.ManagedFields {
		require.Equal(t, fieldManagerOf(ns+"/b"), entry.Manager)
	}

	run = apply("a", "a", "moving", "staying")
	require.Equal(t, protocol.CauseOwnedByAnother, run.Cause, "a does not take it back on its own")

	run = apply("a", "a", "staying")
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Empty(t, run.Deleted)
	require.Equal(t, before.UID, moving().UID, "the same object throughout")
}

// A move in one commit deletes the object and creates it again: the new folder is refused until the old one's
// prune deleted it, and its next apply succeeds.
func TestProcess_AMoveInOneCommitEndsWithTheObjectInTheNewFolder(t *testing.T) {
	ns := startAPIServer(t).namespace(t, "process-move-in-one")
	_, apply, moving := movingFrom(t, ns)
	before := moving()

	run := apply("b", "b", "moving")
	require.Equal(t, protocol.CauseOwnedByAnother, run.Cause, run.Reason)
	require.Empty(t, run.Written)
	run = apply("a", "a", "staying")
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	run = apply("b", "b", "moving")
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	after := moving()
	require.Equal(t, ns+"/b", after.Annotations[protocol.OwnerAnnotation])
	require.NotEqual(t, before.UID, after.UID)
}

// spec.takeOverFrom lets a FolderApplier take the objects of the ones it names, and of no other.
func TestProcess_ASpecNamesTheOwnersItTakesFrom(t *testing.T) {
	ctx := context.Background()
	ns := startAPIServer(t).namespace(t, "process-take-over-from")
	p, apply := twoAppliers(t, ns)
	run := apply("a", "a", "shared")
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)

	key := types.NamespacedName{Namespace: ns, Name: "b"}
	for _, tc := range []struct {
		from  string
		cause protocol.Cause
	}{{from: "elsewhere/a", cause: protocol.CauseOwnedByAnother}, {from: ns + "/a"}} {
		da := p.get(t, key)
		da.Spec.TakeOverFrom = []string{tc.from}
		require.NoError(t, p.client.Update(ctx, &da))
		p.reconcile(t, key)
		run = apply("b", "b", "shared")
		require.Equal(t, tc.cause, run.Cause, run.Reason)
	}
	var cm corev1.ConfigMap
	require.NoError(t, p.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "shared"}, &cm))
	require.Equal(t, "b", cm.Data["value"])

	da := p.get(t, key)
	da.Spec.TakeOverFrom = []string{"no-namespace"}
	require.Error(t, p.client.Update(ctx, &da), "an owner is <namespace>/<name>")
}

// Another FolderApplier creates the object between the read and the write. The create is sent without force,
// so the API server refuses it, and the object is the other's: also when it holds the very same values.
func TestScenario_AnObjectAnotherCreatesMeanwhileIsRefused(t *testing.T) {
	for _, color := range []string{"red", "blue"} {
		t.Run(color, func(t *testing.T) {
			fx := newFixture(t, "o-created-by-another", true)
			f := &faults{}
			fx.withFaults(f)
			f.add("configmaps", "settings", meanwhile(func() {
				other := configMap(fx.ns, "settings", map[string]any{"color": color})
				other.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "test/other"})
				applyAs(t, other, fieldManagerOf("test/other"))
			}))
			run := fx.run(webFolder(fx.ns, 1))
			require.Equal(t, protocol.CauseOwnedByAnother, run.Cause, run.Reason)
			require.Equal(t, "test/other", run.OwnedByAnother[0].Owner)
			live := fx.live("ConfigMap", "settings")
			require.Equal(t, "test/other", live.GetAnnotations()[protocol.OwnerAnnotation])
			require.Equal(t, color, fx.data("settings")["color"])
		})
	}
}

// A person creates the object between the read and the write. It is nobody's, so it is taken, at the version
// they made, which stays their edit; also when the first create never left and is sent again.
func TestScenario_AnObjectAPersonCreatesMeanwhileIsTakenAtItsVersion(t *testing.T) {
	for _, lostFirst := range []bool{false, true} {
		name := "the create is refused"
		if lostFirst {
			name = "the create is lost, and refused when sent again"
		}
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "o-created-by-a-person", true)
			f := &faults{}
			fx.withFaults(f)
			o := newOperatorSide(t, fx)
			if lostFirst {
				f.add("configmaps", "settings", neverLeaves)
			}
			var made *unstructured.Unstructured
			f.add("configmaps", "settings", meanwhile(func() {
				made = configMap(fx.ns, "settings", map[string]any{"color": "red", "size": "xl"})
				require.NoError(
					t,
					fx.env.client.Create(context.Background(), made, client.FieldOwner("kubectl-create")),
				)
			}))
			out := o.apply(fx, webFolder(fx.ns, 1))
			require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
			live := fx.live("ConfigMap", "settings")
			require.Equal(t, made.GetUID(), live.GetUID())
			require.Equal(t, "blue", fx.data("settings")["color"])
			require.Equal(t, "test/web", live.GetAnnotations()[protocol.OwnerAnnotation])
			require.Equal(t, edit, o.verdict("settings", made.GetResourceVersion()))
			require.Equal(t, applier, o.verdict("settings", live.GetResourceVersion()))
		})
	}
}

// The create is lost and somebody else's create lands in its place. Nothing says whose it is, so the run
// fails, no report names it, and the next apply takes the object at its version.
func TestScenario_AnObjectCreatedInPlaceOfALostCreateIsAnEdit(t *testing.T) {
	fx := newFixture(t, "o-create-lost", true)
	f := &faults{}
	fx.withFaults(f)
	o := newOperatorSide(t, fx)
	made := configMap(fx.ns, "settings", map[string]any{"color": "red"})
	f.add("configmaps", "settings", neverLeavesWhile(func() {
		require.NoError(t, fx.env.client.Create(context.Background(), made, client.FieldOwner("kubectl-create")))
	}))
	out := o.apply(fx, webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseFailed, out.Phase)
	require.Equal(t, edit, o.verdict("settings", made.GetResourceVersion()))
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)
	require.Equal(t, "blue", fx.data("settings")["color"])
}

// An object that was read and then refused is none of this FolderApplier's: the inventory holds no uid for
// it, so no prune ever considers it. One that was applied has its uid from the answer.
func TestScenario_OnlyAnAnsweredWriteGivesAnObjectItsUID(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "o-uid", true)
	f := &faults{}
	fx.withFaults(f)
	require.NoError(t, fx.env.client.Create(ctx, configMap(fx.ns, "flag-alpha", map[string]any{"mine": "yes"})))
	f.add("configmaps", "flag-alpha", forbidden)
	run := fx.run(webFolder(fx.ns, 1, "alpha"))
	require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)

	st, err := fx.store.Load(ctx)
	require.NoError(t, err)
	for _, e := range st.Inventory {
		if e.Name == "flag-alpha" {
			require.Empty(t, e.UID)
		}
	}
	run = fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Empty(t, run.Deleted)
	require.Equal(t, "yes", fx.data("flag-alpha")["mine"])
}

// A prune leaves an object that Flux or Argo CD marks as its own.
func TestScenario_APruneLeavesAnObjectOfFluxOrArgoCD(t *testing.T) {
	for name, mark := range map[string]func(*unstructured.Unstructured){
		"Flux": func(cm *unstructured.Unstructured) {
			cm.SetLabels(map[string]string{"kustomize.toolkit.fluxcd.io/name": "apps"})
		},
		"Argo CD": func(cm *unstructured.Unstructured) {
			annotations := cm.GetAnnotations()
			annotations["argocd.argoproj.io/tracking-id"] = "apps:/ConfigMap:x/y"
			cm.SetAnnotations(annotations)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "o-prune-mark", true)
			require.Equal(t, protocol.PhaseSucceeded,
				fx.run(webFolder(fx.ns, 1, "alpha")).Phase)
			fx.editAs("another-applier", "flag-alpha", mark)
			run := fx.run(webFolder(fx.ns, 1))
			require.Equal(t, protocol.PhaseSucceeded, run.Phase)
			require.Empty(t, run.Deleted)
			fx.live("ConfigMap", "flag-alpha")
		})
	}
}
