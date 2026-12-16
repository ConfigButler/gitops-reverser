// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// setData sets one key of a ConfigMap's data.
func setData(key, value string) func(*unstructured.Unstructured) {
	return func(cm *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(cm.Object, value, "data", key)
	}
}

// withData is the web folder with one more key in the settings ConfigMap: the commit that mirrors setData.
func withData(files map[string]string, key, value string) map[string]string {
	files["apps/web/settings.yaml"] += "  " + key + ": " + value + "\n"
	return files
}

func (fx *fixture) data(name string) map[string]any {
	fx.t.Helper()
	data, _, err := unstructured.NestedMap(fx.live("ConfigMap", name).Object, "data")
	require.NoError(fx.t, err)
	return data
}

// editAs changes a ConfigMap as another field manager does, with an Update.
func (fx *fixture) editAs(manager, name string, change func(cm *unstructured.Unstructured)) string {
	fx.t.Helper()
	cm := fx.live("ConfigMap", name)
	change(cm)
	require.NoError(fx.t, fx.env.client.Update(context.Background(), cm, client.FieldOwner(manager)))
	return cm.GetResourceVersion()
}

// Somebody adds a field with kubectl edit, it is mirrored, and a later commit drops it: the apply of that
// commit removes it. A field a controller set stays, and so does the rest. Every version the apply makes is
// the applier's.
func TestScenario_AFieldKubectlAddedAndGitDroppedIsRemoved(t *testing.T) {
	fx := newFixture(t, "t-dropped", true)
	o := newOperatorSide(t, fx)
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)
	fx.edit("settings", setData("size", "xl"))
	fx.editAs("some-controller", "settings", setData("checksum", "abc"))

	// The commit that mirrors the edit changes no value, and takes the field over, as every apply does.
	out := o.apply(fx, withData(webFolder(fx.ns, 1), "size", "xl"))
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	require.Len(t, out.Written, 1, "one takes the field over, and the apply after it changes nothing")

	out = o.apply(fx, greenFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	require.Len(t, out.Written, 1)
	require.Equal(t, map[string]any{"color": "green", "checksum": "abc"}, fx.data("settings"))
	live := fx.live("ConfigMap", "settings")
	for _, entry := range live.GetManagedFields() {
		require.NotContains(t, entry.Manager, "kubectl")
	}
	require.Equal(t, applier, o.verdict("settings", live.GetResourceVersion()))
	require.Len(t, o.edits(), 2, "the two edits, and neither of the two writes that took the field away")

	require.Empty(t, fx.run(greenFolder(fx.ns, 1)).Written, "and it costs nothing once it is done")
}

// What another manager holds stays when that manager is not one the applier overrides. Naming it with
// --override-manager has its fields taken over as kubectl's are.
func TestScenario_AFieldOfANamedManagerIsRemovedToo(t *testing.T) {
	fx := newFixture(t, "t-override", true)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	fx.editAs("team-ui/1.2", "settings", setData("size", "xl"))
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	require.Equal(t, map[string]any{"color": "blue", "size": "xl"}, fx.data("settings"))

	cfg, c, _ := fx.applier.settings()
	cfg.OverrideManagers = []string{"team-ui"}
	fx.applier.Update(cfg, c, c.RESTMapper())
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	require.Equal(t, map[string]any{"color": "blue"}, fx.data("settings"))
}

// replicas leaves the folder, to hand them to an autoscaler. What the scale subresource set stays: the
// applier does not take it over, though kubectl scale is kubectl's too.
func TestScenario_ReplicasSetThroughScaleStayOnceTheyLeaveTheFolder(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "t-scale", true)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 2)).Phase)
	clientset, err := kubernetes.NewForConfig(fx.env.config)
	require.NoError(t, err)
	_, err = clientset.AppsV1().Deployments(fx.ns).UpdateScale(ctx, "web", &autoscalingv1.Scale{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: fx.ns}, Spec: autoscalingv1.ScaleSpec{Replicas: 5},
	}, metav1.UpdateOptions{FieldManager: "kubectl-scale"})
	require.NoError(t, err)

	files := webFolder(fx.ns, 2)
	files["apps/web/deployment.yaml"] = strings.Replace(files["apps/web/deployment.yaml"], "  replicas: 2\n", "", 1)
	run := fx.run(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	replicas, _, err := unstructured.NestedInt64(fx.live("Deployment", "web").Object, "spec", "replicas")
	require.NoError(t, err)
	require.EqualValues(t, 5, replicas)
}

// An object kubectl created is taken whole at its first apply: what the folder does not hold is removed, the
// annotation kubectl apply left included, and the object keeps its uid.
func TestScenario_AnObjectKubectlAppliedIsTakenOver(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "t-adopt", true)
	made := configMap(fx.ns, "settings", map[string]any{"color": "blue", "old": "yes"})
	made.SetAnnotations(map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}"})
	require.NoError(t, fx.env.client.Create(ctx, made, client.FieldOwner("kubectl-client-side-apply")))

	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	live := fx.live("ConfigMap", "settings")
	require.Equal(t, made.GetUID(), live.GetUID())
	require.Equal(t, map[string]any{"color": "blue"}, fx.data("settings"))
	require.Equal(t, map[string]string{protocol.OwnerAnnotation: "test/web"}, live.GetAnnotations())
}

// takingOver is a fixture whose next apply takes the settings ConfigMap's fields over: kubectl added one, and the
// commit drops it.
func takingOver(t *testing.T, ns string) (*fixture, *faults, *operatorSide) {
	t.Helper()
	fx := newFixture(t, ns, true)
	f := &faults{}
	fx.withFaults(f)
	o := newOperatorSide(t, fx)
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)
	require.Equal(t, edit, o.verdict("settings", fx.edit("settings", setData("size", "xl"))))
	return fx, f, o
}

// Taking the fields over is a write like any other: one that never left is sent again, and one that landed
// without an answer fails the run, for the next apply to go on from.
func TestScenario_TakingFieldsOverWithoutAnAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		act   func(http.RoundTripper, *http.Request) (*http.Response, error)
		cause protocol.Cause
	}{
		"it never left": {act: neverLeaves},
		"it landed":     {act: landsWithoutAnswer(nil), cause: protocol.CauseNoAnswer},
	} {
		t.Run(name, func(t *testing.T) {
			fx, f, o := takingOver(t, "t-take-no-answer")
			f.add("configmaps", "settings", tc.act)
			require.Equal(t, tc.cause, o.apply(fx, greenFolder(fx.ns, 1)).Cause)
			require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, greenFolder(fx.ns, 1)).Phase)
			require.Equal(t, map[string]any{"color": "green"}, fx.data("settings"))
		})
	}
}

// Somebody edits the object between the read and the write that takes its fields over: that edit stays an edit,
// and the fields are taken over at its version.
func TestScenario_AnEditBeforeTheFieldsAreTakenOverIsStillAnEdit(t *testing.T) {
	fx, f, o := takingOver(t, "t-take-edited")
	var edited string
	f.add("configmaps", "settings", meanwhile(func() { edited = fx.editAs("somebody", "settings", touch("by-hand")) }))
	out := o.apply(fx, greenFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	require.Equal(t, edit, o.verdict("settings", edited))
	live := fx.live("ConfigMap", "settings")
	require.Equal(t, applier, o.verdict("settings", live.GetResourceVersion()))
	require.Equal(t, "by-hand", live.GetLabels()["touched"])
	require.Equal(t, map[string]any{"color": "green"}, fx.data("settings"))
}
