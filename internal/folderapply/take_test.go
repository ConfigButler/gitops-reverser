// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/judge"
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
func (fx *fixture) editAs(manager, name string, change func(cm *unstructured.Unstructured)) {
	fx.t.Helper()
	cm := fx.live("ConfigMap", name)
	change(cm)
	require.NoError(fx.t, fx.env.client.Update(context.Background(), cm, client.FieldOwner(manager)))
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
	require.Len(t, o.verdictsFor("settings", 3), 3)

	// The commit that mirrors the edit changes nothing in the cluster, and takes nothing over.
	out := o.apply(fx, withData(webFolder(fx.ns, 1), "size", "xl"))
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	require.Empty(t, ofType(fx.applier.record.Events, protocol.EventTake), "the folder holds what kubectl set")

	out = o.apply(fx, greenFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	require.Equal(t, map[string]any{"color": "green", "checksum": "abc"}, fx.data("settings"))
	for _, entry := range fx.live("ConfigMap", "settings").GetManagedFields() {
		require.NotContains(t, entry.Manager, "kubectl")
	}
	require.Equal(t, judge.AuthorApplier,
		o.verdict("settings", fx.live("ConfigMap", "settings").GetResourceVersion()).Author, o.describe())
	require.Len(t, o.edits(), 2, "the two edits and nothing of the apply's: %s", o.describe())

	// And it costs nothing once it is done.
	again := fx.run(protocol.ModeApply, greenFolder(fx.ns, 1))
	require.Empty(t, ofType(again, protocol.EventTake))
	require.Empty(t, ofType(again, protocol.EventWrite))
}

// What another manager holds stays when that manager is not one the applier overrides. Naming it with
// --override-manager has its fields taken over as kubectl's are.
func TestScenario_AFieldOfANamedManagerIsRemovedToo(t *testing.T) {
	fx := newFixture(t, "t-override", true)
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
	fx.editAs("team-ui/1.2", "settings", setData("size", "xl"))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
	require.Equal(t, map[string]any{"color": "blue", "size": "xl"}, fx.data("settings"))

	cfg, c, _ := fx.applier.settings()
	cfg.OverrideManagers = []string{"team-ui"}
	fx.applier.Update(cfg, c, c.RESTMapper())
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
	require.Equal(t, map[string]any{"color": "blue"}, fx.data("settings"))
}

// replicas leaves the folder, to hand them to an autoscaler. What the scale subresource set stays: the
// applier does not take it over, though kubectl scale is kubectl's too.
func TestScenario_ReplicasSetThroughScaleStayOnceTheyLeaveTheFolder(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "t-scale", true)
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 2))).Phase)
	clientset, err := kubernetes.NewForConfig(fx.env.config)
	require.NoError(t, err)
	_, err = clientset.AppsV1().Deployments(fx.ns).UpdateScale(ctx, "web", &autoscalingv1.Scale{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: fx.ns}, Spec: autoscalingv1.ScaleSpec{Replicas: 5},
	}, metav1.UpdateOptions{FieldManager: "kubectl-scale"})
	require.NoError(t, err)

	files := webFolder(fx.ns, 2)
	files["apps/web/deployment.yaml"] = strings.Replace(files["apps/web/deployment.yaml"], "  replicas: 2\n", "", 1)
	events := fx.run(protocol.ModeApply, files)
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase, endOf(t, events).Reason)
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

	require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
	live := fx.live("ConfigMap", "settings")
	require.Equal(t, made.GetUID(), live.GetUID())
	require.Equal(t, map[string]any{"color": "blue"}, fx.data("settings"))
	require.Equal(t, map[string]string{protocol.OwnerAnnotation: "test/web"}, live.GetAnnotations())
}

// Fields are never taken over in a recovery: an edit made while both were down must win.
func TestScenario_ARecoveryTakesNoFieldOver(t *testing.T) {
	fx := newFixture(t, "t-recover", true)
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
	fx.edit("settings", setData("size", "xl"))
	events := fx.run(protocol.ModeRecover, webFolder(fx.ns, 2))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase, endOf(t, events).Reason)
	require.Empty(t, ofType(events, protocol.EventTake))
	require.Equal(t, map[string]any{"color": "blue", "size": "xl"}, fx.data("settings"))
}

// takeOf is a fixture whose next apply takes the settings ConfigMap over: kubectl added a field, and the
// commit drops it and changes or adds another.
func takeOf(t *testing.T, ns string) (*fixture, *faults, *operatorSide) {
	t.Helper()
	fx := newFixture(t, ns, true)
	f := &faults{}
	fx.withFaults(f)
	o := newOperatorSide(t, fx)
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)
	fx.edit("settings", setData("size", "xl"))
	require.Len(t, o.verdictsFor("settings", 2), 2)
	return fx, f, o
}

// takenCommits are the commits a take comes before, by what tells its version from an edit.
func takenCommits(ns string) map[string]map[string]string {
	return map[string]map[string]string{
		"which changes a value": greenFolder(ns, 1),
		"which adds a field":    withData(webFolder(ns, 1), "mood", "calm"),
		"which only drops one":  webFolder(ns, 1),
	}
}

// The version a take makes holds the values the commit replaces. Were it mirrored as an edit, the commit would
// be reverted in Git: so it must be known as the applier's, also when its answer is lost.
func TestScenario_ATakeWhoseAnswerIsLostIsStillTheAppliers(t *testing.T) {
	for name := range takenCommits("") {
		t.Run(name, func(t *testing.T) {
			fx, f, o := takeOf(t, "t-take-lost")
			f.add("configmaps", "settings", landsWithoutAnswer(nil))
			out := o.apply(fx, takenCommits(fx.ns)[name])
			require.Equal(t, protocol.PhaseFailed, out.Phase, "something wrote the object, and nothing says what")
			require.Empty(t, out.Undecided)
			taken := o.verdict("settings", fx.live("ConfigMap", "settings").GetResourceVersion())
			require.Equal(t, judge.AuthorApplier, taken.Author, o.describe())
			require.Len(t, o.edits(), 1, "the edit before the apply: %s", o.describe())

			require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, takenCommits(fx.ns)[name]).Phase)
			require.NotContains(t, fx.data("settings"), "size")
			require.Len(t, o.edits(), 1, o.describe())
		})
	}
}

// The take never left, so it is sent again.
func TestScenario_ATakeThatNeverLeftIsSentAgain(t *testing.T) {
	fx, f, o := takeOf(t, "t-take-unsent")
	f.add("configmaps", "settings", neverLeaves)
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, greenFolder(fx.ns, 1)).Phase)
	require.NotContains(t, fx.data("settings"), "size")
	require.Len(t, o.edits(), 1, o.describe())
}

// Somebody writes the object between the read and the take. The take is refused and left for the next apply,
// and the object is written at the version there is now: the edit stays an edit, and nothing is lost of it.
func TestScenario_AnEditBeforeATakeIsStillAnEdit(t *testing.T) {
	fx, f, o := takeOf(t, "t-take-edited")
	var edited string
	f.add("configmaps", "settings", func(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
		edited = fx.edit("settings", touch("by-hand"))
		return rt.RoundTrip(req)
	})
	out := o.apply(fx, greenFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	require.Equal(t, judge.AuthorEdit, o.verdict("settings", edited).Author, o.describe())
	live := fx.live("ConfigMap", "settings")
	require.Equal(t, judge.AuthorApplier, o.verdict("settings", live.GetResourceVersion()).Author, o.describe())
	require.Equal(t, "by-hand", live.GetLabels()["touched"])
	require.Equal(t, "xl", fx.data("settings")["size"], "left for the next apply")

	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, greenFolder(fx.ns, 1)).Phase)
	require.NotContains(t, fx.data("settings"), "size")
}

// cutFirstReport breaks the first report after its first line, and lets every other answer through.
func cutFirstReport(rt http.RoundTripper) http.RoundTripper {
	cut := cutAfterFirstLine(rt)
	var once sync.Once
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		through := rt
		if req.Method == http.MethodPost {
			once.Do(func() { through = cut })
		}
		return through.RoundTrip(req)
	})
}

// The applier dies once the take landed, or once the object's own write landed after it. From the plan stored
// before each, the operator knows both versions as the applier's.
func TestScenario_TheApplierDiesAroundATake(t *testing.T) {
	for _, at := range []string{"took ConfigMap/settings", "answered ConfigMap/settings"} {
		for name := range takenCommits("") {
			t.Run(strings.Fields(at)[0]+", in a commit "+name, func(t *testing.T) {
				fx, _, o := takeOf(t, "t-take-dies")
				var once sync.Once
				fx.applier.fault = func(stage string) error {
					if stage != at {
						return nil
					}
					var err error
					once.Do(func() {
						o.server.Swap(nil) // the process is gone
						go func() {
							time.Sleep(200 * time.Millisecond)
							fx.restart(true)
							o.server.Swap(fx.applier)
						}()
						err = errKilled
					})
					return err
				}
				// The report's lines are lost with the process: only the stored plan tells.
				o.dispatcher.HTTP = &http.Client{Transport: cutFirstReport(http.DefaultTransport)}
				out := o.apply(fx, takenCommits(fx.ns)[name])
				require.Equal(t, protocol.PhaseInterrupted, out.Phase, out.Reason)
				require.Empty(t, out.Undecided)
				o.verdict("settings", fx.live("ConfigMap", "settings").GetResourceVersion())
				require.Len(t, o.edits(), 1, "only the edit before the apply: %s", o.describe())
			})
		}
	}
}

// A take of a Secret's fields puts no value in the report or the stored plan.
func TestScenario_ATakeNeverReportsASecretsValue(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "t-take-secret", true)
	secret := func(motto string) map[string]string {
		files := webFolder(fx.ns, 1)
		files["apps/web/kustomization.yaml"] += "  - secret.yaml\n"
		files["apps/web/secret.yaml"] = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\nstringData:\n  motto: " + motto
		return files
	}
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, secret("first"))).Phase)
	live := fx.live("Secret", "db")
	_ = unstructured.SetNestedField(live.Object, "bW9yZQ==", "data", "extra")
	require.NoError(t, fx.env.client.Update(ctx, live, client.FieldOwner("kubectl-edit")))

	events := fx.run(protocol.ModeApply, secret("second"))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase, endOf(t, events).Reason)
	took := false
	for _, ev := range ofType(events, protocol.EventPlan) {
		if ev.Action == protocol.ActionTake {
			took = true
			require.Len(t, ev.Expect, 1)
			require.True(t, strings.HasPrefix(ev.Expect["/f:data/f:motto"], "hmac-sha256:"), "%v", ev.Expect)
		}
	}
	require.True(t, took)
	require.NotContains(t, fx.live("Secret", "db").Object["data"], "extra")
}
