// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/judge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// The spike's scenarios: an applier and the operator's judge over HTTP, against a real API server,
// with the failures the plan names injected. Each asks one question: is every version judged the
// way it was written, and when it cannot be, does it fail toward not mirroring?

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

func TestScenario_TheAppliersWritesAreNotMirroredAndAnEditIs(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-applier-and-edit", true)
		o := newOperatorSide(t, fx)

		out := o.apply(fx, webFolder(fx.ns, 1, "alpha"))
		require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
		require.Empty(t, out.Undecided)
		for _, name := range []string{"settings", "flag-alpha"} {
			v := o.verdict(name, fx.live("ConfigMap", name).GetResourceVersion())
			require.Equal(t, judge.AuthorApplier, v.Author)
			require.Equal(t, judge.RuleInSet, v.Rule)
		}
		v := o.verdict("web", fx.live("Deployment", "web").GetResourceVersion())
		require.Equal(t, judge.AuthorApplier, v.Author)

		rv := fx.edit("settings", setColor("red"))
		v = o.verdict("settings", rv)
		require.Equal(t, judge.AuthorEdit, v.Author)
		require.Equal(t, judge.RuleNotInSet, v.Rule)
	})
}

// An edit lands after the dry run read the object and before the apply: the precondition makes the
// apply a conflict, the applier reads again and applies at the new version. The edit is an edit;
// the apply after it is the applier's.
func TestScenario_AnEditBetweenTheReadAndTheWriteStaysAnEdit(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-edit-before-write", true)
		o := newOperatorSide(t, fx)
		require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

		var editVersion string
		fx.applier.fault = func(stage string) error {
			if stage == "plan-stored" && editVersion == "" {
				editVersion = fx.edit("settings", touch("by-hand"))
			}
			return nil
		}
		out := o.apply(fx, greenFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)

		live := fx.live("ConfigMap", "settings")
		require.Equal(t, "by-hand", live.GetLabels()["touched"], "the apply keeps the edit's label")
		verdicts := o.verdictsFor("settings", 3)
		require.Equal(t, editVersion, verdicts[1].Version)
		require.Equal(t, judge.AuthorEdit, verdicts[1].Author, o.describe())
		require.Equal(t, live.GetResourceVersion(), verdicts[2].Version)
		require.Equal(t, judge.AuthorApplier, verdicts[2].Author, o.describe())
	})
}

// The API server stores the write and the answer is lost. The applier reads the object again, finds
// it moved, and reports the object unknown; the run fails. The operator reads the object and the
// content rule decides: the version carries what the dry run expected, so it is the applier's.
func TestScenario_AWriteWhoseAnswerIsLostIsDecidedByItsContent(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		for _, tc := range []struct {
			name, kind, object string
			next               map[string]string
		}{
			{name: "a ConfigMap", kind: "ConfigMap", object: "settings"},
			// The API server defaults fields of a Deployment the folder never sets: the content rule
			// compares the dry run's values, defaults included, never the folder's.
			{name: "a Deployment, defaulted by the API server", kind: "Deployment", object: "web"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fx := newFixtureWith(t, strategy, "s-lost-"+strings.ToLower(tc.kind), true)
				f := &faults{}
				fx.withFaults(f)
				o := newOperatorSide(t, fx)
				require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

				resource := "configmaps"
				if tc.kind == "Deployment" {
					resource = "deployments"
				}
				f.add(resource, tc.object, landsWithoutAnswer(nil))
				out := o.apply(fx, greenFolder(fx.ns, 3))
				require.Equal(t, protocol.PhaseFailed, out.Phase, "a write with no answer fails the run")
				require.Empty(t, out.Undecided)

				v := o.verdict(tc.object, fx.live(tc.kind, tc.object).GetResourceVersion())
				require.Equal(t, judge.AuthorApplier, v.Author, o.describe())
				require.Equal(t, judge.RuleContentMatch, v.Rule)
				require.Empty(t, o.edits(), o.describe())
			})
		}
	})
}

// The answer is lost, and someone writes the object right after the lost write landed. The content
// rule takes the first version carrying the expected values as the applier's, and the edit after
// it as an edit, whether the edit changes a field the folder sets or one it does not.
func TestScenario_AnEditRightAfterALostWriteIsStillAnEdit(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		for _, tc := range []struct {
			name, namespace string
			change          func(*unstructured.Unstructured)
		}{
			{name: "a field the folder sets", namespace: "s-lost-then-edit-set", change: setColor("red")},
			{name: "a field the folder does not set", namespace: "s-lost-then-edit-other",
				change: touch("by-hand")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fx := newFixtureWith(t, strategy, tc.namespace, true)
				f := &faults{}
				fx.withFaults(f)
				o := newOperatorSide(t, fx)
				require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

				var editVersion string
				f.add("configmaps", "settings", landsWithoutAnswer(func() {
					editVersion = fx.edit("settings", tc.change)
				}))
				out := o.apply(fx, greenFolder(fx.ns, 1))
				require.Equal(t, protocol.PhaseFailed, out.Phase)

				verdicts := o.verdictsFor("settings", 3)
				require.Equal(t, judge.AuthorApplier, verdicts[1].Author, o.describe())
				require.Equal(t, judge.RuleContentMatch, verdicts[1].Rule)
				require.Equal(t, editVersion, verdicts[2].Version)
				require.Equal(t, judge.AuthorEdit, verdicts[2].Author, o.describe())
				require.Equal(t, judge.RuleContentLater, verdicts[2].Rule)
			})
		}
	})
}

// The write never reaches the API server, and someone else's lands in its place. The applier reads
// the object, finds it moved, and cannot tell whose write it was: unknown. The content rule
// decides: the version lacks the commit's values, so it is an edit.
func TestScenario_SomeoneElsesWriteInPlaceOfALostOneIsAnEdit(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-other-write-lands", true)
		f := &faults{}
		fx.withFaults(f)
		o := newOperatorSide(t, fx)
		require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

		var editVersion string
		f.add("configmaps", "settings", neverLeavesWhile(func() {
			editVersion = fx.edit("settings", touch("by-hand"))
		}))
		out := o.apply(fx, greenFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseFailed, out.Phase)
		v := o.verdict("settings", editVersion)
		require.Equal(t, judge.AuthorEdit, v.Author, o.describe())
		require.Equal(t, judge.RuleContentDiffers, v.Rule)
	})
}

// The limit the plan accepts: the applier's write never lands, and someone else's lands in its
// place carrying exactly the commit's values. The content rule cannot tell the two apart and takes
// the edit for the applier's write. Only the edit's changes to fields the folder does not set are
// missed (here a label), until the object's next mirror; a pending Repair is kept either way.
func TestScenario_TheLimit_AnEditThatSetsExactlyTheCommitsValuesIsTakenForTheApplier(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-content-limit", true)
		f := &faults{}
		fx.withFaults(f)
		o := newOperatorSide(t, fx)
		require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

		var editVersion string
		f.add("configmaps", "settings", neverLeavesWhile(func() {
			editVersion = fx.edit("settings", func(cm *unstructured.Unstructured) {
				setColor("green")(cm)
				touch("by-hand")(cm)
			})
		}))
		out := o.apply(fx, greenFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseFailed, out.Phase)
		v := o.verdict("settings", editVersion)
		require.Equal(t, judge.AuthorApplier, v.Author, "the accepted limit: %s", o.describe())
		require.Equal(t, judge.RuleContentMatch, v.Rule)
	})
}

// The write fails before it reaches the API server. The applier reads the object, finds it where
// it was, and sends the write again: nothing is unknown.
func TestScenario_AWriteThatNeverLeftIsSentAgain(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-never-left", true)
		f := &faults{}
		fx.withFaults(f)
		o := newOperatorSide(t, fx)
		require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

		f.add("configmaps", "settings", neverLeaves)
		out := o.apply(fx, greenFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
		v := o.verdict("settings", fx.live("ConfigMap", "settings").GetResourceVersion())
		require.Equal(t, judge.RuleInSet, v.Rule)
	})
}

// One write is refused in the middle of a folder. The run fails, the writes before it are
// reported, nothing is pruned, and the inventory still lists what the folder dropped.
func TestScenario_APartialFailurePrunesNothing(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-partial", true)
		f := &faults{}
		fx.withFaults(f)
		o := newOperatorSide(t, fx)
		require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1, "alpha")).Phase)

		f.add("deployments", "web", refusedWith(403, metav1.StatusReasonForbidden))
		out := o.apply(fx, greenFolder(fx.ns, 2, "beta"))
		require.Equal(t, protocol.PhaseFailed, out.Phase)

		require.Equal(
			t,
			judge.AuthorApplier,
			o.verdict("settings", fx.live("ConfigMap", "settings").GetResourceVersion()).Author,
		)
		fx.live("ConfigMap", "flag-alpha") // not pruned
		st, err := fx.store.Load(context.Background())
		require.NoError(t, err)
		names := map[string]bool{}
		for _, e := range st.Inventory {
			names[e.Name] = true
		}
		require.True(t, names["flag-alpha"], "the superset keeps what the folder dropped: %+v", st.Inventory)
		require.True(t, names["flag-beta"])
		require.Empty(t, o.edits(), o.describe())
	})
}

// cutAfterFirstLine breaks every apply report after its first line, the way a dropped connection
// does, while the applier carries on.
func cutAfterFirstLine(rt http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := rt.RoundTrip(req)
		if err != nil || req.Method != http.MethodPost {
			return resp, err
		}
		resp.Body = &cutBody{r: bufio.NewReader(resp.Body), c: resp.Body}
		return resp, nil
	})
}

type cutBody struct {
	r    *bufio.Reader
	c    io.Closer
	done bool
}

func (b *cutBody) Read(p []byte) (int, error) {
	if b.done {
		_ = b.c.Close()
		return 0, errConnectionReset
	}
	line, err := b.r.ReadBytes('\n')
	b.done = true
	return copy(p, line), err
}

func (b *cutBody) Close() error { return b.c.Close() }

// The report breaks off after its first line while the applier carries on. The operator asks where
// the run stands, waits for it to end, and takes its record: every write is decided from it.
func TestScenario_AReportCutWhileTheApplierCarriesOnIsReadFromItsRecord(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-report-cut", true)
		o := newOperatorSide(t, fx)
		o.dispatcher.HTTP = &http.Client{Transport: cutAfterFirstLine(http.DefaultTransport)}

		out := o.apply(fx, webFolder(fx.ns, 1, "alpha"))
		require.True(t, out.Broken)
		require.Equal(t, protocol.PhaseSucceeded, out.Phase, out.Reason)
		require.Empty(t, out.Undecided)
		for _, name := range []string{"settings", "flag-alpha"} {
			v := o.verdict(name, fx.live("ConfigMap", name).GetResourceVersion())
			require.Equal(t, judge.RuleInSet, v.Rule, o.describe())
		}
		require.Equal(t, judge.RuleInSet, o.verdict("web", fx.live("Deployment", "web").GetResourceVersion()).Rule)
		require.Empty(t, o.edits(), o.describe())
	})
}

// The applier dies right after a write lands and before its answer is sent, and starts again. Its
// stored plan names every object it could have written; the operator decides the one it did write
// by content, and the ones it did not are untouched.
func TestScenario_TheApplierDiesAfterAWriteLandsAndIsDecidedFromItsStoredPlan(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-applier-dies", true)
		o := newOperatorSide(t, fx)
		require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

		var once sync.Once
		fx.applier.fault = func(stage string) error {
			if stage != "answered" {
				return nil
			}
			var err error
			once.Do(func() {
				o.server.Swap(nil) // the process is gone
				go func() {
					time.Sleep(300 * time.Millisecond)
					fx.restart(true)
					o.server.Swap(fx.applier)
				}()
				err = errKilled
			})
			return err
		}
		out := o.apply(fx, greenFolder(fx.ns, 3))
		require.True(t, out.Broken)
		require.Equal(t, protocol.PhaseInterrupted, out.Phase, out.Reason)
		require.Empty(t, out.Undecided)

		d, err := fx.applier.Describe(context.Background())
		require.NoError(t, err)
		require.Equal(t, protocol.PhaseInterrupted, d.Operation.Phase)

		// Staged, exactly one object was written: the first write of the stage. Lean sends the
		// stage's writes side by side, so the other may have landed too. Each one written is the
		// applier's, by content; nothing is an edit.
		settings, web := fx.live("ConfigMap", "settings"), fx.live("Deployment", "web")
		written := 0
		if settings.Object["data"].(map[string]any)["color"] == "green" {
			written++
			require.Equal(
				t,
				judge.RuleContentMatch,
				o.verdict("settings", settings.GetResourceVersion()).Rule,
				o.describe(),
			)
		}
		if replicas, _, _ := unstructured.NestedInt64(web.Object, "spec", "replicas"); replicas == 3 {
			written++
			require.Equal(t, judge.RuleContentMatch, o.verdict("web", web.GetResourceVersion()).Rule, o.describe())
		}
		if strategy == StrategyStaged {
			require.Equal(t, 1, written)
		} else {
			require.GreaterOrEqual(t, written, 1)
		}
		require.Empty(t, o.edits(), o.describe())
		require.False(t, o.judge.Holding())
	})
}

// The watch lags the report: every write's answer is in before its event. The set keeps each
// answer until its event arrives.
func TestScenario_TheWatchLaggingTheReportChangesNoVerdict(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-watch-lags", true)
		o := newOperatorSide(t, fx)
		o.holdWatch()
		out := o.apply(fx, webFolder(fx.ns, 1, "alpha"))
		require.Equal(t, protocol.PhaseSucceeded, out.Phase)
		o.deliverLate()
		for _, name := range []string{"settings", "flag-alpha"} {
			require.Equal(t, judge.RuleInSet, o.verdict(name, fx.live("ConfigMap", name).GetResourceVersion()).Rule)
		}
		require.Empty(t, o.edits(), o.describe())
	})
}

// Both processes died before any write of the next commit, and someone edited an object the commit
// changes while they were down. The recovery applies without force: the edited field is another
// manager's now, so it is left as the edit made it, and the rest of the commit is applied.
func TestScenario_RecoveryWithoutForceKeepsAnEditMadeWhileBothWereDown(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-recover", true)
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)

		fx.applier.fault = func(stage string) error {
			if stage == "plan-stored" {
				return errKilled
			}
			return nil
		}
		_, err := fx.applier.Run(context.Background(), fx.request(protocol.ModeApply, greenFolder(fx.ns, 2)),
			func(protocol.Event) {})
		require.ErrorIs(t, err, errKilled)

		fx.edit("settings", setColor("red")) // while both are down
		fx.restart(true)
		d, err := fx.applier.Describe(context.Background())
		require.NoError(t, err)
		require.Equal(t, protocol.PhaseInterrupted, d.Operation.Phase)

		events := fx.run(protocol.ModeRecover, greenFolder(fx.ns, 2))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase, "%+v", events)
		require.Equal(t, "red", fx.live("ConfigMap", "settings").Object["data"].(map[string]any)["color"],
			"the edit made while both were down is kept")
		replicas, _, _ := unstructured.NestedInt64(fx.live("Deployment", "web").Object, "spec", "replicas")
		require.EqualValues(t, 2, replicas, "the rest of the commit is applied")
	})
}

// An object recreated under the same name is not deleted.
func TestScenario_PruneKeepsAnObjectRecreatedUnderTheSameName(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		ctx := context.Background()
		fx := newFixtureWith(t, strategy, "s-prune-recreated", true)
		require.Equal(
			t,
			protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase,
		)
		old := fx.live("ConfigMap", "flag-alpha")
		require.NoError(t, fx.env.client.Delete(ctx, old))
		fresh := configMap(fx.ns, "flag-alpha", map[string]any{"mine": "yes"})
		require.NoError(t, fx.env.client.Create(ctx, fresh))

		events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase)
		require.Empty(t, ofType(events, protocol.EventDelete))
		require.Equal(t, string(fresh.GetUID()), string(fx.live("ConfigMap", "flag-alpha").GetUID()))
	})
}

// An object annotated prune disabled is not deleted.
func TestScenario_PruneKeepsAnObjectAnnotatedPruneDisabled(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		ctx := context.Background()
		fx := newFixtureWith(t, strategy, "s-prune-annotated", true)
		require.Equal(
			t,
			protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase,
		)
		fx.edit("flag-alpha", func(cm *unstructured.Unstructured) {
			cm.SetAnnotations(map[string]string{PruneDisabledAnnotation: "disabled"})
		})
		events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Empty(t, ofType(events, protocol.EventDelete))
		fx.live("ConfigMap", "flag-alpha")
		st, err := fx.store.Load(ctx)
		require.NoError(t, err)
		for _, e := range st.Inventory {
			require.NotEqual(t, "flag-alpha", e.Name, "dropped from the inventory")
		}
	})
}

// An emptied folder prunes nothing.
func TestScenario_AnEmptiedFolderPrunesNothing(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-prune-empty", true)
		require.Equal(
			t,
			protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase,
		)
		events := fx.run(protocol.ModeApply, map[string]string{
			"apps/web/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: []\n",
		})
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase)
		require.Empty(t, ofType(events, protocol.EventDelete))
		fx.live("ConfigMap", "flag-alpha")
	})
}

// A Namespace that leaves the folder is left behind.
func TestScenario_ANamespaceThatLeavesTheFolderIsLeftBehind(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		ctx := context.Background()
		// kustomize's namespace: renames a Namespace object of the build to that namespace, so the
		// folder's Namespace is the fixture's own, which holds every object of the test: the case
		// prune must never delete.
		fx := newFixtureWith(t, strategy, "s-prune-namespace", true)
		files := webFolder(fx.ns, 1)
		files["apps/web/kustomization.yaml"] += "  - namespace.yaml\n"
		files["apps/web/namespace.yaml"] = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: renamed-by-kustomize\n"
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, files)).Phase)
		events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Empty(t, ofType(events, protocol.EventDelete))
		skipped := false
		for _, ev := range ofType(events, protocol.EventPlan) {
			if ev.Action == protocol.ActionSkip && ev.Object != nil && ev.Object.Kind == "Namespace" {
				skipped = ev.Object.Name == fx.ns
			}
		}
		require.True(t, skipped, "%+v", events)
		ns := &unstructured.Unstructured{}
		ns.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"})
		require.NoError(t, fx.env.client.Get(ctx, client.ObjectKey{Name: fx.ns}, ns))
		require.Nil(t, ns.GetDeletionTimestamp())
	})
}

// A delete whose object changed after the check is refused and checked again.
func TestScenario_ADeleteWhoseObjectChangedAfterTheCheckIsCheckedAgain(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		ctx := context.Background()
		fx := newFixtureWith(t, strategy, "s-prune-precondition", true)
		require.Equal(
			t,
			protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase,
		)
		// The edit lands between the prune's check and its delete: the plan is stored right before
		// the delete, after the check read the object.
		pruning, changed := false, false
		fx.applier.fault = func(stage string) error {
			pruning = pruning || stage == "pruning"
			if stage == "plan-stored" && pruning && !changed {
				changed = true
				fx.edit("flag-alpha", touch("between-check-and-delete"))
			}
			return nil
		}
		events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase, "%+v", events)
		deletes := ofType(events, protocol.EventDelete)
		require.Len(t, deletes, 1)
		plans := 0
		for _, ev := range ofType(events, protocol.EventPlan) {
			if ev.Action == protocol.ActionPrune {
				plans++
			}
		}
		require.Equal(t, 2, plans, "the first delete is refused by its precondition, and the object checked again")
		err := fx.env.client.Get(
			ctx,
			client.ObjectKey{Namespace: fx.ns, Name: "flag-alpha"},
			fx.live("ConfigMap", "settings"),
		)
		require.True(t, apierrors.IsNotFound(err))
	})
}

// A Secret's values never reach the report: its expected values are hashes, and the content rule
// still decides by them.
func TestScenario_ASecretsValuesNeverReachTheReport(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-secret", true)
		files := webFolder(fx.ns, 1)
		files["apps/web/kustomization.yaml"] += "  - secret.yaml\n"
		files["apps/web/secret.yaml"] = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\nstringData:\n  motto: marker-hidden-value\n"
		events := fx.run(protocol.ModeApply, files)
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase)
		raw, err := json.Marshal(events)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "marker-hidden-value")
		require.NotContains(t, string(raw), base64.StdEncoding.EncodeToString([]byte("marker-hidden-value")),
			"nor its base64")

		secret := &unstructured.Unstructured{}
		secret.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Secret"})
		require.NoError(
			t,
			fx.env.client.Get(context.Background(), client.ObjectKey{Namespace: fx.ns, Name: "db"}, secret),
		)
		plans := ofType(events, protocol.EventPlan)
		if strategy == StrategyLean {
			// A lean apply sends no dry run: the expected values come from a plan of the same commit,
			// as the dispatcher asks for one after a crash.
			planned := fx.run(protocol.ModePlan, files)
			raw, err = json.Marshal(planned)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "marker-hidden-value")
			plans = ofType(planned, protocol.EventPlan)
		}
		checked := false
		for _, p := range plans {
			if p.Object.Kind == "Secret" {
				checked = true
				require.True(t, strings.HasPrefix(p.Expect["/f:data/f:motto"], "hmac-sha256:"), "%v", p.Expect)
				require.True(
					t,
					protocol.Matches(secret, p.Expect, fx.key),
					"the live Secret carries the expected hashes",
				)
				other, err := protocol.NewKey()
				require.NoError(t, err)
				require.False(
					t,
					protocol.Matches(secret, p.Expect, other),
					"without the request's key, no guess checks",
				)
			}
		}
		require.True(t, checked)

		// Nothing the applier keeps lets anyone check a guess: no value, no unkeyed hash, no key.
		st, err := fx.store.Load(context.Background())
		require.NoError(t, err)
		stored, err := json.Marshal(st)
		require.NoError(t, err)
		encoded := base64.StdEncoding.EncodeToString([]byte("marker-hidden-value"))
		unkeyed := sha256.Sum256([]byte(`"` + encoded + `"`))
		for what, text := range map[string]string{"the report": string(raw), "the stored state": string(stored)} {
			require.NotContains(t, text, "marker-hidden-value", what)
			require.NotContains(t, text, encoded, what)
			require.NotContains(t, text, hex.EncodeToString(unkeyed[:]), what)
			require.NotContains(t, text, base64.StdEncoding.EncodeToString(fx.key), what)
		}
	})
}

// editDeployment changes the web Deployment the way kubectl edit does.
func (fx *fixture) editDeployment(change func(d *unstructured.Unstructured)) string {
	fx.t.Helper()
	d := fx.live("Deployment", "web")
	change(d)
	require.NoError(fx.t, fx.env.client.Update(context.Background(), d, client.FieldOwner("kubectl-edit")))
	return d.GetResourceVersion()
}

func containers(d *unstructured.Unstructured) []any {
	list, _, _ := unstructured.NestedSlice(d.Object, "spec", "template", "spec", "containers")
	return list
}

func setContainers(d *unstructured.Unstructured, list []any) {
	_ = unstructured.SetNestedSlice(d.Object, list, "spec", "template", "spec", "containers")
}

func setImage(image string) func(*unstructured.Unstructured) {
	return func(d *unstructured.Unstructured) {
		list := containers(d)
		list[0].(map[string]any)["image"] = image
		setContainers(d, list)
	}
}

func addSidecar(d *unstructured.Unstructured) {
	setContainers(d, append(containers(d), map[string]any{"name": "sidecar", "image": "busybox:1.37"}))
}

func image(d *unstructured.Unstructured) string {
	return containers(d)[0].(map[string]any)["image"].(string)
}

// webWithImage is the web folder with the Deployment's image set.
func webWithImage(ns, img string, replicas int) map[string]string {
	files := webFolder(ns, replicas)
	files["apps/web/deployment.yaml"] = strings.Replace(files["apps/web/deployment.yaml"], "nginx:1.27", img, 1)
	return files
}

// Both died before the commit's writes, and someone set the container's image by hand while they
// were down: a field inside a list item. The recovery leaves the image as the edit made it, and
// applies the rest of the commit.
func TestScenario_RecoveryKeepsAnEditInsideAListItem(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-recover-list", true)
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
		fx.applier.fault = func(stage string) error {
			if stage == "plan-stored" {
				return errKilled
			}
			return nil
		}
		_, err := fx.applier.Run(
			context.Background(),
			fx.request(protocol.ModeApply, webWithImage(fx.ns, "nginx:1.28", 2)),
			func(protocol.Event) {},
		)
		require.ErrorIs(t, err, errKilled)

		fx.editDeployment(setImage("nginx:hotfix"))
		fx.restart(true)
		events := fx.run(protocol.ModeRecover, webWithImage(fx.ns, "nginx:1.28", 2))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase, "%+v", endOf(t, events))
		live := fx.live("Deployment", "web")
		require.Equal(t, "nginx:hotfix", image(live), "the edit made while both were down is kept")
		replicas, _, _ := unstructured.NestedInt64(live.Object, "spec", "replicas")
		require.EqualValues(t, 2, replicas, "the rest of the commit is applied")
	})
}

// The answer to a Deployment write is lost, and someone adds a sidecar right after the write
// landed: an item of a list the folder sets. The applier's write is still the applier's, and the
// sidecar is an edit.
func TestScenario_ASidecarAddedRightAfterALostWriteIsAnEdit(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-lost-sidecar", true)
		f := &faults{}
		fx.withFaults(f)
		o := newOperatorSide(t, fx)
		require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

		var sidecarVersion string
		f.add("deployments", "web", landsWithoutAnswer(func() {
			sidecarVersion = fx.editDeployment(addSidecar)
		}))
		out := o.apply(fx, webWithImage(fx.ns, "nginx:1.28", 1))
		require.Equal(t, protocol.PhaseFailed, out.Phase)

		verdicts := o.verdictsFor("web", 3)
		require.Equal(t, judge.AuthorApplier, verdicts[1].Author, o.describe())
		require.Equal(t, sidecarVersion, verdicts[2].Version)
		require.Equal(t, judge.AuthorEdit, verdicts[2].Author, o.describe())
	})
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
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-crash-superset", true)
		require.Equal(
			t,
			protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase,
		)
		fx.applier.fault = killAt("superset-stored", 1)
		_, err := fx.applier.Run(context.Background(), fx.request(protocol.ModeApply, webFolder(fx.ns, 1)),
			func(protocol.Event) {})
		require.ErrorIs(t, err, errKilled)

		fx.restart(true)
		events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase)
		deletes := ofType(events, protocol.EventDelete)
		require.Len(t, deletes, 1)
		require.Equal(t, "flag-alpha", deletes[0].Object.Name)
	})
}

// The applier dies between two deletes of a prune. The next apply finds the first one gone and
// deletes the second; the inventory ends as the folder.
func TestScenario_ACrashInTheMiddleOfAPruneIsFinishedByTheNextApply(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-crash-prune", true)
		require.Equal(t, protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha", "beta"))).Phase)
		fx.applier.fault = killAt("pruning", 2)
		var first []protocol.Event
		_, err := fx.applier.Run(context.Background(), fx.request(protocol.ModeApply, webFolder(fx.ns, 1)),
			func(ev protocol.Event) { first = append(first, ev) })
		require.ErrorIs(t, err, errKilled)
		require.Len(t, ofType(first, protocol.EventDelete), 1, "one delete before the crash")

		fx.restart(true)
		events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase)
		results := map[protocol.DeleteResult]int{protocol.DeleteAccepted: 0, protocol.DeleteGone: 0}
		for _, ev := range ofType(events, protocol.EventDelete) {
			results[ev.Result]++
		}
		require.Equal(t, map[protocol.DeleteResult]int{protocol.DeleteGone: 1, protocol.DeleteAccepted: 1}, results)
		st, err := fx.store.Load(context.Background())
		require.NoError(t, err)
		require.Len(t, st.Inventory, 2, "settings and web")
	})
}

// A finalizer keeps a pruned object present. The prune is done when the delete is accepted. A
// commit that brings the object back while it is still terminating fails that apply: a write to a
// terminating object would be lost with it. Once the finalizer goes, the next apply creates it.
func TestScenario_AnObjectHeldByAFinalizerIsNotWrittenWhileItTerminates(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-finalizer", true)
		ctx := context.Background()
		require.Equal(
			t,
			protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase,
		)
		fx.edit("flag-alpha", func(cm *unstructured.Unstructured) { cm.SetFinalizers([]string{"example.com/hold"}) })

		pruned := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, pruned).Phase)
		require.Equal(t, protocol.DeleteAccepted, ofType(pruned, protocol.EventDelete)[0].Result)
		require.NotNil(t, fx.live("ConfigMap", "flag-alpha").GetDeletionTimestamp(), "terminating, held")

		back := fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))
		require.Equal(t, protocol.PhaseFailed, endOf(t, back).Phase)
		require.Contains(t, endOf(t, back).Reason, "terminating")

		fx.edit("flag-alpha", func(cm *unstructured.Unstructured) { cm.SetFinalizers(nil) })
		require.Eventually(t, func() bool {
			cm := &unstructured.Unstructured{}
			cm.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
			return apierrors.IsNotFound(
				fx.env.client.Get(ctx, client.ObjectKey{Namespace: fx.ns, Name: "flag-alpha"}, cm),
			)
		}, 5*time.Second, 20*time.Millisecond)
		again := fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, again).Phase)
		require.Nil(t, fx.live("ConfigMap", "flag-alpha").GetDeletionTimestamp())
	})
}

// A delete of a prune is refused. The run fails, and the inventory keeps the refused object and
// every one not tried yet, for the next apply, each once.
func TestScenario_ARefusedPruneKeepsWhatIsLeftOnce(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-prune-refused", true)
		f := &faults{}
		fx.withFaults(f)
		require.Equal(t, protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha", "beta"))).Phase)

		// Whichever is pruned first is refused; the other is not tried.
		f.addDelete("configmaps", "flag-alpha", refusedWith(403, metav1.StatusReasonForbidden))
		f.addDelete("configmaps", "flag-beta", refusedWith(403, metav1.StatusReasonForbidden))
		require.Equal(t, protocol.PhaseFailed, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)

		st, err := fx.store.Load(context.Background())
		require.NoError(t, err)
		names := map[string]int{}
		for _, e := range st.Inventory {
			names[e.Name]++
		}
		require.Equal(t, map[string]int{"settings": 1, "web": 1, "flag-alpha": 1, "flag-beta": 1}, names)
	})
}

// Both died before a commit's writes, and someone set the container's image while they were down.
// The recovery drops the image from its write and sends the rest; then its answer is lost, or the
// applier dies once it lands. The write is judged by the fields it sent: the version it made carries
// the edit's image, and is still the applier's.
func TestScenario_ARecoveryWriteIsJudgedByTheFieldsItSent(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		for _, tc := range []struct {
			name string
			dies bool
		}{{name: "its answer lost"}, {name: "the applier dies once it lands", dies: true}} {
			t.Run(tc.name, func(t *testing.T) {
				fx := newFixtureWith(t, strategy, "s-recover-judged", true)
				f := &faults{}
				fx.withFaults(f)
				require.Equal(
					t,
					protocol.PhaseSucceeded,
					endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase,
				)
				commit := webWithImage(fx.ns, "nginx:1.29", 2)
				fx.applier.fault = killAt("plan-stored", 1)
				_, err := fx.applier.Run(context.Background(), fx.request(protocol.ModeApply, commit),
					func(protocol.Event) {})
				require.ErrorIs(t, err, errKilled)
				fx.editDeployment(setImage("nginx:hotfix")) // while both are down
				fx.restart(true)
				o := newOperatorSide(t, fx)

				if tc.dies {
					var once sync.Once
					fx.applier.fault = func(stage string) error {
						if stage != "answered Deployment/web" {
							return nil
						}
						var err error
						once.Do(func() {
							o.server.Swap(nil)
							go func() {
								time.Sleep(300 * time.Millisecond)
								fx.restart(true)
								o.server.Swap(fx.applier)
							}()
							err = errKilled
						})
						return err
					}
				} else {
					f.add("deployments", "web", passes) // conflicts on the image, which the write then drops
					f.add("deployments", "web", landsWithoutAnswer(nil))
				}
				out := o.applyMode(fx, protocol.ModeRecover, commit)
				require.NotEqual(t, protocol.PhaseSucceeded, out.Phase)
				require.Empty(t, out.Undecided)

				web := fx.live("Deployment", "web")
				require.Equal(t, "nginx:hotfix", image(web), "the edit made while both were down is kept")
				replicas, _, _ := unstructured.NestedInt64(web.Object, "spec", "replicas")
				require.EqualValues(t, 2, replicas, "the rest of the commit is applied")
				v := o.verdict("web", web.GetResourceVersion())
				require.Equal(t, judge.AuthorApplier, v.Author, o.describe())
				require.Equal(t, judge.RuleContentMatch, v.Rule)
				require.Empty(t, o.edits(), o.describe())
			})
		}
	})
}

// Someone edits an object after the applier read it, setting the commit's own value, and the
// applier's write conflicts, is sent again at the edit's version, lands, and the applier dies before
// its answer. The plan stored before the write sent again names the edit's version: the edit, there
// before the write, stays an edit though it carries the commit's value, and the write is the
// applier's.
func TestScenario_TheApplierDiesAfterAWriteSentAgainAtANewerVersion(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-dies-after-retry", true)
		o := newOperatorSide(t, fx)
		require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

		var editVersion string
		var once sync.Once
		fx.applier.fault = func(stage string) error {
			switch {
			case stage == "plan-stored" && editVersion == "":
				editVersion = fx.edit("settings", func(cm *unstructured.Unstructured) {
					setColor("green")(cm)
					touch("by-hand")(cm)
				})
			case stage == "answered ConfigMap/settings":
				var err error
				once.Do(func() {
					o.server.Swap(nil) // the process is gone
					go func() {
						time.Sleep(300 * time.Millisecond)
						fx.restart(true)
						o.server.Swap(fx.applier)
					}()
					err = errKilled
				})
				return err
			}
			return nil
		}
		out := o.apply(fx, greenFolder(fx.ns, 1))
		require.True(t, out.Broken)
		require.Empty(t, out.Undecided)

		live := fx.live("ConfigMap", "settings")
		require.NotEqual(t, editVersion, live.GetResourceVersion(), "the applier's write landed after the edit")
		edit := o.verdict("settings", editVersion)
		require.Equal(t, judge.AuthorEdit, edit.Author, o.describe())
		write := o.verdict("settings", live.GetResourceVersion())
		require.Equal(t, judge.AuthorApplier, write.Author, o.describe())
		require.Equal(t, judge.RuleContentMatch, write.Rule)
	})
}

// Recovery dry-runs the commit and stores its plan; then, before the write, someone sets the
// container's image. The write conflicts on the image, drops it, and is sent again, and its answer
// is lost. The write is judged by what it sent: without the image, so the version it made, which
// carries the edit's image, is still the applier's.
func TestScenario_AnEditAfterTheRecoveryPlannedIsLeftOutOfWhatItsWriteIsJudgedBy(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-recover-edit-late", true)
		f := &faults{}
		fx.withFaults(f)
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
		o := newOperatorSide(t, fx)

		var editVersion string
		fx.applier.fault = func(stage string) error {
			if stage == "plan-stored" && editVersion == "" {
				editVersion = fx.editDeployment(setImage("nginx:hotfix"))
			}
			return nil
		}
		f.add("deployments", "web", passes) // conflicts on the image, which the write then drops
		f.add("deployments", "web", landsWithoutAnswer(nil))
		out := o.applyMode(fx, protocol.ModeRecover, webWithImage(fx.ns, "nginx:1.29", 2))
		require.Equal(t, protocol.PhaseFailed, out.Phase, out.Reason)
		require.Empty(t, out.Undecided)

		web := fx.live("Deployment", "web")
		require.Equal(t, "nginx:hotfix", image(web), "the edit made after the plan is kept")
		replicas, _, _ := unstructured.NestedInt64(web.Object, "spec", "replicas")
		require.EqualValues(t, 2, replicas, "the rest of the commit is applied")
		require.Equal(t, judge.AuthorEdit, o.verdict("web", editVersion).Author, o.describe())
		v := o.verdict("web", web.GetResourceVersion())
		require.Equal(t, judge.AuthorApplier, v.Author, o.describe())
		require.Equal(t, judge.RuleContentMatch, v.Rule)
	})
}

// Someone deletes an object the commit changes after the applier read it, and a finalizer holds it.
// The write conflicts and the applier reads the object again: it is terminating now, so the write
// is refused, as one to an object read terminating at first is. Sent, it would land and be lost
// with the object.
func TestScenario_AnObjectDeletedBetweenTheReadAndTheWriteIsNotWritten(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-deleted-before-write", true)
		ctx := context.Background()
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)

		deleted := false
		fx.applier.fault = func(stage string) error {
			if stage == "plan-stored" && !deleted {
				deleted = true
				fx.edit("settings", func(cm *unstructured.Unstructured) {
					cm.SetFinalizers([]string{"example.com/hold"})
				})
				require.NoError(t, fx.env.client.Delete(ctx, fx.live("ConfigMap", "settings")))
			}
			return nil
		}
		events := fx.run(protocol.ModeApply, greenFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseFailed, endOf(t, events).Phase, "%+v", events)
		require.Contains(t, endOf(t, events).Reason, "terminating")
		for _, ev := range ofType(events, protocol.EventWrite) {
			require.NotEqual(t, "settings", ev.Object.Name, "no write lands on the terminating object")
		}
		fx.edit("settings", func(cm *unstructured.Unstructured) { cm.SetFinalizers(nil) })
	})
}

// An object created through the API belongs to nobody: the applier takes it and marks it as its own, and
// refuses one another FolderApplier marked, whichever way it sends the folder.
func TestScenario_AnObjectOfNobodyIsTakenAndOneOfAnotherIsNot(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-owner", true)
		require.NoError(t, fx.env.client.Create(context.Background(),
			configMap(fx.ns, "settings", map[string]any{"color": "red"})))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
		require.Equal(t, "test/web", fx.live("ConfigMap", "settings").GetAnnotations()[protocol.OwnerAnnotation])

		fx.edit("settings", func(cm *unstructured.Unstructured) {
			cm.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "test/other"})
		})
		for _, mode := range []protocol.Mode{protocol.ModePlan, protocol.ModeApply, protocol.ModeRecover} {
			events := fx.run(mode, greenFolder(fx.ns, 2))
			require.Equal(t, protocol.PhaseFailed, endOf(t, events).Phase, "%s", mode)
			require.Contains(t, endOf(t, events).Reason, "FolderApplier test/other applies it", "%s", mode)
			require.Empty(t, ofType(events, protocol.EventWrite), "%s", mode)
		}
	})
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
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		fx := newFixtureWith(t, strategy, "s-state-unread", true)
		store := &flakyStore{MemoryStore: fx.store}
		fx.applier.store = store
		require.Equal(t, protocol.PhaseSucceeded,
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase)
		before, err := store.Load(context.Background())
		require.NoError(t, err)
		require.Len(t, before.Inventory, 3)

		body, err := json.Marshal(fx.request(protocol.ModeApply, webFolder(fx.ns, 1)))
		require.NoError(t, err)
		store.failNext = true
		answer := httptest.NewRecorder()
		NewServer(fx.applier).ServeHTTP(answer, httptest.NewRequest(http.MethodPost, "/apply", bytes.NewReader(body)))
		require.Equal(t, http.StatusInternalServerError, answer.Code)
		require.Contains(t, answer.Body.String(), "load state")

		after, err := store.Load(context.Background())
		require.NoError(t, err)
		require.Equal(t, before, after)

		pruned := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, pruned).Phase)
		require.Len(t, ofType(pruned, protocol.EventDelete), 1, "the next apply still prunes what left")
	})
}

// The end of a run cannot be stored. Describe answers the end the report said, not the Running the store
// still holds, which the operator would wait on for ever; the end is stored as soon as it can be, and never
// over a later run.
func TestScenario_AnEndThatCannotBeStoredIsAnsweredAndStoredLater(t *testing.T) {
	eachStrategy(t, func(t *testing.T, strategy Strategy) {
		ctx := context.Background()
		fx := newFixtureWith(t, strategy, "s-end-unstored", true)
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
			endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1, "alpha"))).Phase)
		require.Equal(t, protocol.PhaseRunning, stored().Phase)
		require.Equal(t, protocol.PhaseSucceeded, described().Phase)
		require.Equal(t, protocol.PhaseRunning, stored().Phase, "the store still refuses it")

		// A run that starts meanwhile takes over, with what the one before it applied.
		events := fx.run(protocol.ModeApply, webFolder(fx.ns, 1))
		require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase)
		require.Len(t, ofType(events, protocol.EventDelete), 1)
		require.Equal(t, "run-2", described().ID)

		store.refuseEnds = false
		require.Equal(t, protocol.PhaseSucceeded, described().Phase)
		require.Equal(t, protocol.Operation{ID: "run-2", Commit: "c0002", Mode: protocol.ModeApply,
			Phase: protocol.PhaseSucceeded}, *stored(), "describe stored it")
	})
}

// The process dies before the end of its last run could be stored: the next one calls that run Interrupted,
// and the operator asks again.
func TestScenario_AnEndNeverStoredIsInterruptedAfterARestart(t *testing.T) {
	fx := newFixtureWith(t, StrategyLean, "s-end-lost", true)
	fx.applier.store = &flakyStore{MemoryStore: fx.store, refuseEnds: true}
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, fx.run(protocol.ModeApply, webFolder(fx.ns, 1))).Phase)
	fx.restart(true)
	d, err := fx.applier.Describe(context.Background())
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseInterrupted, d.Operation.Phase)
}
