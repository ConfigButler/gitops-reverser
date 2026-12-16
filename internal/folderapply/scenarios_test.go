// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// An applier and the operator's judge over HTTP, against a real API server, with the failures the plan names
// injected.

func (fx *fixture) live(kind, name string) *unstructured.Unstructured {
	fx.t.Helper()
	gvk := schema.GroupVersionKind{Version: "v1", Kind: kind}
	if kind == "Deployment" {
		gvk = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: kind}
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	require.NoError(fx.t, fx.env.client.Get(context.Background(), client.ObjectKey{Namespace: fx.ns, Name: name}, u))
	return u
}

// edit changes a ConfigMap the way kubectl edit does: an Update under a manager of its own.
func (fx *fixture) edit(name string, change func(cm *unstructured.Unstructured)) string {
	fx.t.Helper()
	cm := fx.live("ConfigMap", name)
	change(cm)
	require.NoError(fx.t, fx.env.client.Update(context.Background(), cm, client.FieldOwner("kubectl-edit")))
	return cm.GetResourceVersion()
}

// setColor changes the field the folder sets on the settings ConfigMap.
func setColor(value string) func(*unstructured.Unstructured) {
	return func(cm *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(cm.Object, value, "data", "color")
	}
}

// touch adds a label the folder does not set.
func touch(value string) func(*unstructured.Unstructured) {
	return func(cm *unstructured.Unstructured) {
		labels := cm.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels["touched"] = value
		cm.SetLabels(labels)
	}
}

// greenFolder is webFolder with the settings ConfigMap changed to green: the commit that follows.
func greenFolder(ns string, replicas int, flags ...string) map[string]string {
	files := webFolder(ns, replicas, flags...)
	files["apps/web/settings.yaml"] = strings.Replace(files["apps/web/settings.yaml"], "blue", "green", 1)
	return files
}

// The answer lists every version the apply made, and no edit.
func TestScenario_TheAnswerListsTheAppliersWritesAndNoEdit(t *testing.T) {
	fx := newFixture(t, "s-applier-and-edit", true)
	o := newOperatorSide(t, fx)
	out := o.apply(fx, webFolder(fx.ns, 1, "alpha"))
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	for _, name := range []string{"settings", "flag-alpha"} {
		require.Equal(t, applier, o.verdict(name, fx.live("ConfigMap", name).GetResourceVersion()))
	}
	require.Equal(t, applier, o.verdict("web", fx.live("Deployment", "web").GetResourceVersion()))

	edited := fx.edit("settings", setColor("red"))
	require.Equal(t, edit, o.verdict("settings", edited))
	require.Equal(t, []string{"settings@" + edited}, o.edits())
}

// Somebody edits the object after the applier read it. The precondition makes the write a conflict, and it is
// sent again at the edit's version: the edit is an edit, and the write after it the applier's.
func TestScenario_AnEditBetweenTheReadAndTheWriteStaysAnEdit(t *testing.T) {
	fx := newFixture(t, "s-edit-before-write", true)
	f := &faults{}
	fx.withFaults(f)
	o := newOperatorSide(t, fx)
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

	var edited string
	f.add("configmaps", "settings", meanwhile(func() { edited = fx.editAs("somebody", "settings", touch("by-hand")) }))
	out := o.apply(fx, greenFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	live := fx.live("ConfigMap", "settings")
	require.Equal(t, "by-hand", live.GetLabels()["touched"], "the apply keeps the edit's label")
	require.Equal(t, edit, o.verdict("settings", edited))
	require.Equal(t, applier, o.verdict("settings", live.GetResourceVersion()))
}

// A write gets no answer. The applier reads the object: where it was read before, the write did not land, and is
// sent again. Anywhere else the run fails, and the answer does not list what was written: it counts as an edit, which
// holds what the commit holds when it was the applier's.
func TestScenario_AWriteWithoutAnAnswer(t *testing.T) {
	var fx *fixture
	byHand := func() { fx.edit("settings", touch("by-hand")) }
	for name, tc := range map[string]struct {
		act   func(http.RoundTripper, *http.Request) (*http.Response, error)
		cause protocol.Cause
		edits int
	}{
		"it never left": {act: neverLeaves},
		"it landed":     {act: landsWithoutAnswer(nil), cause: protocol.CauseNoAnswer, edits: 1},
		"it landed, and somebody edited after it": {act: landsWithoutAnswer(byHand), cause: protocol.CauseNoAnswer, edits: 2},
		"somebody's write landed in its place":    {act: neverLeavesWhile(byHand), cause: protocol.CauseNoAnswer, edits: 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx = newFixture(t, "s-no-answer", true)
			f := &faults{}
			fx.withFaults(f)
			o := newOperatorSide(t, fx)
			require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

			f.add("configmaps", "settings", tc.act)
			require.Equal(t, tc.cause, o.apply(fx, greenFolder(fx.ns, 1)).Cause)
			o.verdict("settings", fx.live("ConfigMap", "settings").GetResourceVersion())
			require.Len(t, o.edits(), tc.edits)

			out := o.apply(fx, greenFolder(fx.ns, 1))
			require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
			require.Equal(t, "green", fx.data("settings")["color"], "the next apply has it as the commit does")
		})
	}
}

// One write is refused in the middle of a folder. The run fails, the writes before it are
// listed, nothing is pruned, and the inventory still lists what the folder dropped.
func TestScenario_APartialFailurePrunesNothing(t *testing.T) {
	fx := newFixture(t, "s-partial", true)
	f := &faults{}
	fx.withFaults(f)
	o := newOperatorSide(t, fx)
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1, "alpha")).Phase)

	f.add("deployments", "web", forbidden)
	require.Equal(t, protocol.CauseWriteRefused, o.apply(fx, greenFolder(fx.ns, 2, "beta")).Cause)
	require.Equal(t, applier, o.verdict("settings", fx.live("ConfigMap", "settings").GetResourceVersion()))
	fx.live("ConfigMap", "flag-alpha") // not pruned
	st, err := fx.store.Load(context.Background())
	require.NoError(t, err)
	names := map[string]bool{}
	for _, e := range st.Inventory {
		names[e.Name] = true
	}
	require.True(t, names["flag-alpha"], "the superset keeps what the folder dropped: %+v", st.Inventory)
	require.True(t, names["flag-beta"])
	require.Empty(t, o.edits())
}

// The connection breaks off before the answer while the applier carries on. The run's record is the same answer.
func TestScenario_AnAnswerThatBreaksOffIsReadFromTheRunsRecord(t *testing.T) {
	fx := newFixture(t, "s-answer-cut", true)
	o := newOperatorSide(t, fx)
	o.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err == nil {
			_ = resp.Body.Close()
			resp.Body = http.NoBody
		}
		return resp, err
	})}
	out := o.apply(fx, webFolder(fx.ns, 1, "alpha"))
	require.True(t, o.broke)
	require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
	require.Len(t, out.Written, 3)
	o.verdict("web", fx.live("Deployment", "web").GetResourceVersion())
	require.Empty(t, o.edits())
}

// The applier dies after a write landed, and starts again. The run is Interrupted and its lists are gone with the
// process, so what it wrote counts as an edit, with the commit's own content. The next apply goes on.
func TestScenario_TheApplierDiesInARun(t *testing.T) {
	fx := newFixture(t, "s-applier-dies", true)
	o := newOperatorSide(t, fx)
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

	var once sync.Once
	fx.applier.fault = func(stage string) error {
		if stage != "answered" {
			return nil
		}
		once.Do(func() {
			o.server.Swap(nil) // the process is gone
			go func() {
				time.Sleep(200 * time.Millisecond)
				fx.restart(true)
				o.server.Swap(fx.applier)
			}()
		})
		return errKilled
	}
	out := o.apply(fx, greenFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseInterrupted, out.Phase, out.Reason)
	require.Equal(t, protocol.CauseInterrupted, out.Cause)
	settings := fx.live("ConfigMap", "settings")
	require.Equal(t, "green", fx.data("settings")["color"])
	require.Equal(t, edit, o.verdict("settings", settings.GetResourceVersion()))

	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, greenFolder(fx.ns, 1)).Phase)
	require.Len(t, o.edits(), 1)
}

// A delete whose object changed after the check is refused and checked again.
func TestScenario_ADeleteWhoseObjectChangedAfterTheCheckIsCheckedAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*unstructured.Unstructured)
		deleted int
	}{
		"it is still this one's": {change: touch("between-check-and-delete"), deleted: 1},
		"another took it": {change: func(cm *unstructured.Unstructured) {
			cm.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "test/other"})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "s-prune-precondition", true)
			f := &faults{}
			fx.withFaults(f)
			require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1, "alpha")).Phase)
			f.addDelete("flag-alpha", meanwhile(func() { fx.edit("flag-alpha", tc.change) }))
			run := fx.run(webFolder(fx.ns, 1))
			require.Equal(t, protocol.PhaseSucceeded, run.Phase, "%+v", run)
			require.Len(t, run.Deleted, tc.deleted)
		})
	}
}

// No value of a Secret reaches the answer, the run's record or the stored state.
func TestScenario_ASecretsValuesNeverReachTheAnswer(t *testing.T) {
	fx := newFixture(t, "s-secret", true)
	files := webFolder(fx.ns, 1)
	files["apps/web/kustomization.yaml"] += "  - secret.yaml\n"
	files["apps/web/secret.yaml"] = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\nstringData:\n  motto: marker-hidden-value\n"
	run := fx.run(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase)
	st, err := fx.store.Load(context.Background())
	require.NoError(t, err)
	raw, err := json.Marshal([]any{run, st, fx.applier.record})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "marker-hidden-value")
	require.NotContains(t, string(raw), base64.StdEncoding.EncodeToString([]byte("marker-hidden-value")))

	// Nor when the API server refuses it: the reason says which field, and leaves its message out.
	files["apps/web/secret.yaml"] = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\n  labels: {motto: marker/hidden/value}\n"
	run = fx.run(files)
	require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
	require.Contains(t, run.Reason, "metadata.labels")
	require.NotContains(t, run.Reason, "marker/hidden/value")
}

// Somebody deletes an object after the applier read it, and a finalizer holds it. The write conflicts, and the
// object is read again: it is terminating now, so the write is refused. Sent, it would be lost with the object.
func TestScenario_AnObjectDeletedBetweenTheReadAndTheWriteIsNotWritten(t *testing.T) {
	fx := newFixture(t, "s-deleted-before-write", true)
	f := &faults{}
	fx.withFaults(f)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	f.add("configmaps", "settings", meanwhile(func() {
		fx.edit("settings", func(cm *unstructured.Unstructured) { cm.SetFinalizers([]string{"example.com/hold"}) })
		require.NoError(t, fx.env.client.Delete(context.Background(), fx.live("ConfigMap", "settings")))
	}))
	run := fx.run(greenFolder(fx.ns, 1))
	require.Equal(t, protocol.CauseWriteRefused, run.Cause, "%+v", run)
	require.Contains(t, run.Reason, "terminating")
	require.Empty(t, run.Written)
	fx.edit("settings", func(cm *unstructured.Unstructured) { cm.SetFinalizers(nil) })
}

// An object that is gone by the time it is written is made again.
func TestScenario_AnObjectGoneBetweenTheReadAndTheWriteIsCreated(t *testing.T) {
	fx := newFixture(t, "s-gone-before-write", true)
	f := &faults{}
	fx.withFaults(f)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	f.add("configmaps", "settings", meanwhile(func() {
		require.NoError(t, fx.env.client.Delete(context.Background(), fx.live("ConfigMap", "settings")))
	}))
	run := fx.run(greenFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Equal(t, "green", fx.data("settings")["color"])
}

// An object recreated under the same name is not deleted.
func TestScenario_PruneKeepsAnObjectRecreatedUnderTheSameName(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "s-prune-recreated", true)
	require.Equal(
		t,
		protocol.PhaseSucceeded,
		fx.run(webFolder(fx.ns, 1, "alpha")).Phase,
	)
	old := fx.live("ConfigMap", "flag-alpha")
	require.NoError(t, fx.env.client.Delete(ctx, old))
	fresh := configMap(fx.ns, "flag-alpha", map[string]any{"mine": "yes"})
	require.NoError(t, fx.env.client.Create(ctx, fresh))

	run := fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase)
	require.Empty(t, run.Deleted)
	require.Equal(t, string(fresh.GetUID()), string(fx.live("ConfigMap", "flag-alpha").GetUID()))
}

// An object annotated prune disabled is not deleted.
func TestScenario_PruneKeepsAnObjectAnnotatedPruneDisabled(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "s-prune-annotated", true)
	require.Equal(
		t,
		protocol.PhaseSucceeded,
		fx.run(webFolder(fx.ns, 1, "alpha")).Phase,
	)
	fx.edit("flag-alpha", func(cm *unstructured.Unstructured) {
		cm.SetAnnotations(map[string]string{PruneDisabledAnnotation: "disabled"})
	})
	run := fx.run(webFolder(fx.ns, 1))
	require.Empty(t, run.Deleted)
	fx.live("ConfigMap", "flag-alpha")
	st, err := fx.store.Load(ctx)
	require.NoError(t, err)
	for _, e := range st.Inventory {
		require.NotEqual(t, "flag-alpha", e.Name, "dropped from the inventory")
	}
}

// A folder that is still in Git and builds no object has everything it applied deleted, as with Flux, by the checks
// of any prune: a Namespace stays, and so does an object that is another's by now. A request for a folder with nothing
// left to build has no file in it.
func TestScenario_AnEmptiedFolderIsPruned(t *testing.T) {
	for name, emptied := range map[string]map[string]string{
		"a kustomization without resources": {"apps/web/kustomization.yaml": "resources: []\n"},
		"only a README left":                {},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "s-prune-empty", true)
			files := withObject(webFolder(fx.ns, 1, "alpha", "beta", "gamma"),
				"apiVersion: v1\nkind: Namespace\nmetadata: {name: renamed-by-kustomize}\n")
			require.Equal(t, protocol.PhaseSucceeded, fx.run(files).Phase)
			fx.edit("flag-alpha", func(cm *unstructured.Unstructured) {
				cm.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "test/other"})
			})
			fx.edit("flag-beta", func(cm *unstructured.Unstructured) {
				annotations := cm.GetAnnotations()
				annotations[PruneDisabledAnnotation] = "disabled"
				cm.SetAnnotations(annotations)
			})

			run := fx.run(emptied)

			require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
			require.Len(t, run.Deleted, 3, "settings, web and flag-gamma")
			require.False(t, fx.exists("settings"))
			require.False(t, fx.exists("flag-gamma"))
			require.True(t, fx.exists("flag-alpha"), "another FolderApplier's")
			require.True(t, fx.exists("flag-beta"), "annotated so")
			ns := &unstructured.Unstructured{}
			ns.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"})
			require.NoError(t, fx.env.client.Get(context.Background(), client.ObjectKey{Name: fx.ns}, ns))
			require.Nil(t, ns.GetDeletionTimestamp())
			st, err := fx.store.Load(context.Background())
			require.NoError(t, err)
			require.Empty(t, st.Inventory)
		})
	}
}

// A folder that never held an object, such as that of a new GitTarget, is applied with nothing to do.
func TestScenario_AFolderThatNeverHeldAnObjectSucceeds(t *testing.T) {
	fx := newFixture(t, "s-never-applied", true)
	run := fx.run(map[string]string{})
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Empty(t, run.Written)
	require.Empty(t, run.Deleted)
}

// exists reports whether the namespace holds the named ConfigMap.
func (fx *fixture) exists(configMap string) bool {
	fx.t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	err := fx.env.client.Get(context.Background(), client.ObjectKey{Namespace: fx.ns, Name: configMap}, u)
	require.NoError(fx.t, client.IgnoreNotFound(err))
	return err == nil
}

// A Namespace that leaves the folder is left behind.
func TestScenario_ANamespaceThatLeavesTheFolderIsLeftBehind(t *testing.T) {
	ctx := context.Background()
	// kustomize's namespace: renames a Namespace object of the build to that namespace, so the
	// folder's Namespace is the fixture's own, which holds every object of the test: the case
	// prune must never delete.
	fx := newFixture(t, "s-prune-namespace", true)
	files := webFolder(fx.ns, 1)
	files["apps/web/kustomization.yaml"] += "  - namespace.yaml\n"
	files["apps/web/namespace.yaml"] = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: renamed-by-kustomize\n"
	require.Equal(t, protocol.PhaseSucceeded, fx.run(files).Phase)
	run := fx.run(webFolder(fx.ns, 1))
	require.Empty(t, run.Deleted)
	ns := &unstructured.Unstructured{}
	ns.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"})
	require.NoError(t, fx.env.client.Get(ctx, client.ObjectKey{Name: fx.ns}, ns))
	require.Nil(t, ns.GetDeletionTimestamp())
}

// killAt kills the applier the nth time it reaches stage.
func killAt(stage string, n int) func(string) error {
	seen := 0
	return func(s string) error {
		if s != stage {
			return nil
		}
		seen++
		if seen == n {
			return errKilled
		}
		return nil
	}
}

// The applier dies after it stored the superset of the old inventory and the new build, before any
// write. The next apply of the same commit still prunes what the folder dropped.
func TestScenario_ACrashAfterTheSupersetStillPrunesOnTheNextApply(t *testing.T) {
	fx := newFixture(t, "s-crash-superset", true)
	require.Equal(
		t,
		protocol.PhaseSucceeded,
		fx.run(webFolder(fx.ns, 1, "alpha")).Phase,
	)
	alpha := string(fx.live("ConfigMap", "flag-alpha").GetUID())
	fx.applier.fault = killAt("superset-stored", 1)
	_, err := fx.applier.Run(context.Background(), fx.request(webFolder(fx.ns, 1)), nil)
	require.ErrorIs(t, err, errKilled)

	fx.restart(true)
	run := fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase)
	require.Equal(t, []string{alpha}, run.Deleted)
}

// The applier dies between two deletes of a prune. The next apply finds the first one gone and
// deletes the second; the inventory ends as the folder.
func TestScenario_ACrashInTheMiddleOfAPruneIsFinishedByTheNextApply(t *testing.T) {
	fx := newFixture(t, "s-crash-prune", true)
	require.Equal(t, protocol.PhaseSucceeded,
		fx.run(webFolder(fx.ns, 1, "alpha", "beta")).Phase)
	fx.applier.fault = killAt("pruning", 2)
	_, err := fx.applier.Run(context.Background(), fx.request(webFolder(fx.ns, 1)), nil)
	require.ErrorIs(t, err, errKilled)
	require.Len(t, fx.applier.record.Deleted, 1, "one delete before the crash")

	fx.restart(true)
	run := fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase)
	require.Len(t, run.Deleted, 1, "the one that was left")
	st, err := fx.store.Load(context.Background())
	require.NoError(t, err)
	require.Len(t, st.Inventory, 2, "settings and web")
}

// A finalizer keeps a pruned object present. The prune is done when the delete is accepted. A
// commit that brings the object back while it is still terminating fails that apply: a write to a
// terminating object would be lost with it. Once the finalizer goes, the next apply creates it.
func TestScenario_AnObjectHeldByAFinalizerIsNotWrittenWhileItTerminates(t *testing.T) {
	fx := newFixture(t, "s-finalizer", true)
	ctx := context.Background()
	require.Equal(
		t,
		protocol.PhaseSucceeded,
		fx.run(webFolder(fx.ns, 1, "alpha")).Phase,
	)
	fx.edit("flag-alpha", func(cm *unstructured.Unstructured) { cm.SetFinalizers([]string{"example.com/hold"}) })

	pruned := fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, pruned.Phase)
	require.Len(t, pruned.Deleted, 1)
	require.NotNil(t, fx.live("ConfigMap", "flag-alpha").GetDeletionTimestamp(), "terminating, held")

	back := fx.run(webFolder(fx.ns, 1, "alpha"))
	require.Equal(t, protocol.PhaseFailed, back.Phase)
	require.Contains(t, back.Reason, "terminating")

	fx.edit("flag-alpha", func(cm *unstructured.Unstructured) { cm.SetFinalizers(nil) })
	require.Eventually(t, func() bool {
		cm := &unstructured.Unstructured{}
		cm.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
		return apierrors.IsNotFound(
			fx.env.client.Get(ctx, client.ObjectKey{Namespace: fx.ns, Name: "flag-alpha"}, cm),
		)
	}, 5*time.Second, 20*time.Millisecond)
	again := fx.run(webFolder(fx.ns, 1, "alpha"))
	require.Equal(t, protocol.PhaseSucceeded, again.Phase)
	require.Nil(t, fx.live("ConfigMap", "flag-alpha").GetDeletionTimestamp())
}

// A delete of a prune is refused. The run fails, and the inventory keeps the refused object and
// every one not tried yet, for the next apply, each once.
func TestScenario_ARefusedPruneKeepsWhatIsLeftOnce(t *testing.T) {
	fx := newFixture(t, "s-prune-refused", true)
	f := &faults{}
	fx.withFaults(f)
	require.Equal(t, protocol.PhaseSucceeded,
		fx.run(webFolder(fx.ns, 1, "alpha", "beta")).Phase)

	// Whichever is pruned first is refused; the other is not tried.
	f.addDelete("flag-alpha", forbidden)
	f.addDelete("flag-beta", forbidden)
	require.Equal(t, protocol.PhaseFailed, fx.run(webFolder(fx.ns, 1)).Phase)

	st, err := fx.store.Load(context.Background())
	require.NoError(t, err)
	names := map[string]int{}
	for _, e := range st.Inventory {
		names[e.Name]++
	}
	require.Equal(t, map[string]int{"settings": 1, "web": 1, "flag-alpha": 1, "flag-beta": 1}, names)
}

// An object created through the API belongs to nobody: the applier takes it and marks it as its own, and
// refuses one another FolderApplier marked.
func TestScenario_AnObjectOfNobodyIsTakenAndOneOfAnotherIsNot(t *testing.T) {
	fx := newFixture(t, "s-owner", true)
	require.NoError(t, fx.env.client.Create(context.Background(),
		configMap(fx.ns, "settings", map[string]any{"color": "red"})))
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	require.Equal(t, "test/web", fx.live("ConfigMap", "settings").GetAnnotations()[protocol.OwnerAnnotation])

	fx.edit("settings", func(cm *unstructured.Unstructured) {
		cm.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "test/other"})
	})
	run := fx.run(greenFolder(fx.ns, 2))
	require.Equal(t, protocol.CauseOwnedByAnother, run.Cause)
	require.Contains(t, run.Reason, "FolderApplier test/other applies it")
	require.Empty(t, run.Written)
}

// flakyStore fails the next Load, or every Save of a run that ended, while it is told to.
type flakyStore struct {
	*MemoryStore

	failNext   bool
	refuseEnds bool
}

func (s *flakyStore) Load(ctx context.Context) (State, error) {
	if s.failNext {
		s.failNext = false
		return State{}, errors.New("the state could not be read")
	}
	return s.MemoryStore.Load(ctx)
}

func (s *flakyStore) Save(ctx context.Context, st State) error {
	if s.refuseEnds && st.Operation.Phase != protocol.PhaseRunning {
		return errors.New("the state could not be stored")
	}
	return s.MemoryStore.Save(ctx, st)
}

// The applier cannot read its stored state when a run starts. No run starts, so the operator is told to ask
// again instead of waiting for a run describe will never name, and the state stays as it was: storing an
// outcome over state never read would erase the inventory, and with it what the next apply prunes.
func TestScenario_AStateThatCannotBeReadStartsNoRun(t *testing.T) {
	fx := newFixture(t, "s-state-unread", true)
	store := &flakyStore{MemoryStore: fx.store}
	fx.applier.store = store
	require.Equal(t, protocol.PhaseSucceeded,
		fx.run(webFolder(fx.ns, 1, "alpha")).Phase)
	before, err := store.Load(context.Background())
	require.NoError(t, err)
	require.Len(t, before.Inventory, 3)

	body, err := json.Marshal(fx.request(webFolder(fx.ns, 1)))
	require.NoError(t, err)
	store.failNext = true
	answer := httptest.NewRecorder()
	NewServer(fx.applier).ServeHTTP(answer, httptest.NewRequest(http.MethodPost, "/apply", bytes.NewReader(body)))
	require.Equal(t, http.StatusInternalServerError, answer.Code)
	require.Contains(t, answer.Body.String(), "load state")

	after, err := store.Load(context.Background())
	require.NoError(t, err)
	require.Equal(t, before, after)

	pruned := fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, pruned.Phase)
	require.Len(t, pruned.Deleted, 1, "the next apply still prunes what left")
}

// The end of a run cannot be stored. Describe answers the end the report said, not the Running the store
// still holds, which the operator would wait on for ever; the end is stored as soon as it can be, and never
// over a later run.
func TestScenario_AnEndThatCannotBeStoredIsAnsweredAndStoredLater(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, "s-end-unstored", true)
	store := &flakyStore{MemoryStore: fx.store, refuseEnds: true}
	fx.applier.store = store
	stored := func() *protocol.Operation {
		st, err := fx.store.Load(ctx)
		require.NoError(t, err)
		return st.Operation
	}
	described := func() *protocol.Operation {
		d, err := fx.applier.Describe(ctx)
		require.NoError(t, err)
		return d.Operation
	}

	require.Equal(t, protocol.PhaseSucceeded,
		fx.run(webFolder(fx.ns, 1, "alpha")).Phase)
	require.Equal(t, protocol.PhaseRunning, stored().Phase)
	require.Equal(t, protocol.PhaseSucceeded, described().Phase)
	require.Equal(t, protocol.PhaseRunning, stored().Phase, "the store still refuses it")

	// A run that starts meanwhile takes over, with what the one before it applied.
	run := fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase)
	require.Len(t, run.Deleted, 1)
	require.Equal(t, "run-2", described().ID)

	store.refuseEnds = false
	require.Equal(t, protocol.PhaseSucceeded, described().Phase)
	require.Equal(t, protocol.Operation{ID: "run-2", Commit: "c0002",
		Phase: protocol.PhaseSucceeded}, *stored(), "describe stored it")
}

// The process dies before the end of its last run could be stored: the next one calls that run Interrupted,
// and the operator asks again.
func TestScenario_AnEndNeverStoredIsInterruptedAfterARestart(t *testing.T) {
	fx := newFixture(t, "s-end-lost", true)
	fx.applier.store = &flakyStore{MemoryStore: fx.store, refuseEnds: true}
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	fx.restart(true)
	d, err := fx.applier.Describe(context.Background())
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseInterrupted, d.Operation.Phase)
}
