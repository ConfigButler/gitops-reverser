// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/judge"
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

func handover(ns, name, from string) protocol.Handover {
	return protocol.Handover{
		Object: protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: ns, Name: name}, From: from,
	}
}

// An object moves from one FolderApplier to another without being deleted: the request hands it over, the
// new one applies it, no field of the old one stays behind, and the old one, whose folder drops it, leaves
// it. A request that names another owner than the object does hands nothing over.
func TestProcess_ARequestHandsAnObjectOver(t *testing.T) {
	ctx := context.Background()
	ns := startAPIServer(t).namespace(t, "process-hand-over")
	p, apply := twoAppliers(t, ns)
	get := func() corev1.ConfigMap {
		var cm corev1.ConfigMap
		require.NoError(t, p.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "moving"}, &cm))
		return cm
	}
	end, _ := apply("a", "a", nil, "moving", "staying")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	before := get()
	// a holds a label that b's folder does not.
	applyAs(t, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{
			"name": "moving", "namespace": ns, "labels": map[string]any{"from": "a"},
			"annotations": map[string]any{protocol.OwnerAnnotation: ns + "/a"},
		}, "data": map[string]any{"value": "a"},
	}}, fieldManagerOf(ns+"/a"))

	end, events := apply("b", "b", []protocol.Handover{handover(ns, "moving", ns+"/somebody")}, "moving")
	require.Equal(t, protocol.CauseOwnedByAnother, end.Cause, "it is not somebody's")
	require.Empty(t, ofType(events, protocol.EventWrite))
	require.Equal(t, []protocol.OwnedObject{
		{
			Object: protocol.ObjectRef{
				APIVersion: "v1",
				Kind:       "ConfigMap",
				Namespace:  ns,
				Name:       "moving",
			},
			Owner: ns + "/a",
		},
	}, end.OwnedByAnother)

	end, _ = apply("b", "b", []protocol.Handover{handover(ns, "moving", ns+"/a")}, "moving")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	after := get()
	require.Equal(t, before.UID, after.UID, "the same object")
	require.Equal(t, "b", after.Data["value"])
	require.Equal(t, ns+"/b", after.Annotations[protocol.OwnerAnnotation])
	require.Empty(t, after.Labels, "no field of the old one stays behind")
	for _, entry := range after.ManagedFields {
		require.Equal(t, fieldManagerOf(ns+"/b"), entry.Manager)
	}

	end, _ = apply("a", "a", nil, "moving", "staying")
	require.Equal(t, protocol.CauseOwnedByAnother, end.Cause, "a does not take it back on its own")
	end, events = apply("a", "a", nil, "staying")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	require.Empty(t, ofType(events, protocol.EventDelete))
	require.Equal(t, before.UID, get().UID)

	// b applies it now, so b prunes it.
	end, events = apply("b", "b", nil, "another")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	require.Len(t, ofType(events, protocol.EventDelete), 1)
}

// spec.takeOverFrom lets a FolderApplier take the objects of the ones it names, and of no other.
func TestProcess_ASpecNamesTheOwnersItTakesFrom(t *testing.T) {
	ctx := context.Background()
	ns := startAPIServer(t).namespace(t, "process-take-over-from")
	p, apply := twoAppliers(t, ns)
	end, _ := apply("a", "a", nil, "shared")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)

	key := types.NamespacedName{Namespace: ns, Name: "b"}
	for _, tc := range []struct {
		from  string
		cause protocol.Cause
	}{{from: "elsewhere/a", cause: protocol.CauseOwnedByAnother}, {from: ns + "/a"}} {
		da := p.get(t, key)
		da.Spec.TakeOverFrom = []string{tc.from}
		require.NoError(t, p.client.Update(ctx, &da))
		p.reconcile(t, key)
		end, _ = apply("b", "b", nil, "shared")
		require.Equal(t, tc.cause, end.Cause, end.Reason)
	}
	var cm corev1.ConfigMap
	require.NoError(t, p.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "shared"}, &cm))
	require.Equal(t, "b", cm.Data["value"])

	da := p.get(t, key)
	da.Spec.TakeOverFrom = []string{"no-namespace"}
	require.Error(t, p.client.Update(ctx, &da), "an owner is <namespace>/<name>")
}

// createMeanwhile makes the next write of a ConfigMap run create first, as if its object was made after it was
// read as absent.
func createMeanwhile(create func()) func(http.RoundTripper, *http.Request) (*http.Response, error) {
	return func(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
		create()
		return rt.RoundTrip(req)
	}
}

// Another FolderApplier creates the object between the read and the write. The create is sent without force,
// so the API server refuses it, and the object is the other's: also when it holds the very same values.
func TestScenario_AnObjectAnotherCreatesMeanwhileIsRefused(t *testing.T) {
	for _, color := range []string{"red", "blue"} {
		t.Run(color, func(t *testing.T) {
			fx := newFixture(t, "o-created-by-another", true)
			f := &faults{}
			fx.withFaults(f)
			f.add("configmaps", "settings", createMeanwhile(func() {
				other := configMap(fx.ns, "settings", map[string]any{"color": color})
				other.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "test/other"})
				applyAs(t, other, fieldManagerOf("test/other"))
			}))
			end := endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1)))
			require.Equal(t, protocol.CauseOwnedByAnother, end.Cause, end.Reason)
			require.Equal(t, "test/other", end.OwnedByAnother[0].Owner)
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
			f.add("configmaps", "settings", createMeanwhile(func() {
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
			require.Equal(t, judge.AuthorEdit, o.verdict("settings", made.GetResourceVersion()).Author, o.describe())
			require.Equal(t, judge.AuthorApplier, o.verdict("settings", live.GetResourceVersion()).Author, o.describe())
		})
	}
}

// The create is lost and somebody else's create lands in its place. Nothing says whose it is, so the run
// fails, the content decides that it is an edit, and the next apply takes the object at its version.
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
	require.Equal(t, judge.AuthorEdit, o.verdict("settings", made.GetResourceVersion()).Author, o.describe())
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
	end := endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha")))
	require.Equal(t, protocol.CauseWriteRefused, end.Cause, end.Reason)

	st, err := fx.store.Load(ctx)
	require.NoError(t, err)
	for _, e := range st.Inventory {
		if e.Name == "flag-alpha" {
			require.Empty(t, e.UID)
		}
	}
	events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase, endOf(t, events).Reason)
	require.Empty(t, ofType(events, protocol.EventDelete))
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
				endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase)
			fx.editAs("another-applier", "flag-alpha", mark)
			events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
			require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase)
			require.Empty(t, ofType(events, protocol.EventDelete))
			fx.live("ConfigMap", "flag-alpha")
		})
	}
}
