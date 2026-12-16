// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// An apply writes the objects its commit changes, and no other, as Flux does.

// afterwards runs something once the API server answered the request, and before the applier hears of it.
func afterwards(do func()) func(http.RoundTripper, *http.Request) (*http.Response, error) {
	return func(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
		resp, err := rt.RoundTrip(req)
		do()
		return resp, err
	}
}

// Somebody edits an object after its dry run, and the commit does not change that object: the edit stays, and the
// answer does not list it.
func TestScenario_AnEditAfterTheDryRunStaysWhenTheCommitDoesNotChangeTheObject(t *testing.T) {
	fx := newFixture(t, "u-edit-stays", true)
	f := &faults{}
	fx.withFaults(f)
	o := newOperatorSide(t, fx)
	require.Equal(t, protocol.PhaseSucceeded, o.apply(fx, webFolder(fx.ns, 1)).Phase)

	var edited string
	f.addDryRun(afterwards(func() { edited = fx.edit("settings", setColor("red")) }))
	run := o.apply(fx, webFolder(fx.ns, 2))

	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 1, "the Deployment alone")
	require.Equal(t, "red", fx.color())
	require.Equal(t, edited, fx.live("ConfigMap", "settings").GetResourceVersion())
	require.Equal(t, edit, o.verdict("settings", edited))
}

// The same edit made before the dry run is written over: the object is read again, and then differs from the commit.
func TestScenario_AnEditBeforeTheDryRunIsComparedWithTheCommit(t *testing.T) {
	fx := newFixture(t, "u-edit-before", true)
	f := &faults{}
	fx.withFaults(f)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	f.addDryRun(meanwhile(func() { fx.editAs("somebody", "settings", setColor("red")) }))
	run := fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 1)
	require.Equal(t, "blue", fx.color())
}

// An object the last apply left unwritten is still the FolderApplier's: it is deleted once it leaves the folder.
func TestScenario_AnUnchangedObjectIsPrunedOnceItLeavesTheFolder(t *testing.T) {
	fx := newFixture(t, "u-prune", true)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1, "alpha")).Phase)
	uid := string(fx.live("ConfigMap", "flag-alpha").GetUID())
	run := fx.run(webFolder(fx.ns, 1, "alpha"))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Empty(t, run.Written)

	run = fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Equal(t, []string{uid}, run.Deleted)
	require.False(t, fx.exists("flag-alpha"))
}

func TestScenario_ACommitThatChangesOneObjectSendsOneWrite(t *testing.T) {
	fx := newFixture(t, "u-one-write", true)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1, "alpha", "beta")).Phase)
	requests := fx.counted(&faults{})
	run := fx.run(greenFolder(fx.ns, 1, "alpha", "beta"))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 1)
	require.Equal(t, 1, requests.writes)
	require.Equal(t, 4, requests.dryRuns)
}

// kubectl adds a field the folder does not have. The dry run shows no change, since kubectl holds the field, so it is
// the takeover that has the object written, and the field removed.
func TestScenario_AnObjectWhoseFieldsAreTakenOverIsWritten(t *testing.T) {
	fx, f, _ := takingOver(t, "u-taken-over")
	requests := fx.counted(f)
	run := fx.run(webFolder(fx.ns, 1))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Equal(t, 2, requests.writes, "one takes the field over, and one removes it")
	require.Len(t, run.Written, 2)
	require.Equal(t, map[string]any{"color": "blue"}, fx.data("settings"))
}

// The managedFields of two applies within one second carry the same time, so they do not tell whether the second one
// changes anything.
func TestScenario_TwoCommitsWithinOneSecondAreBothApplied(t *testing.T) {
	fx := newFixture(t, "u-one-second", true)
	appliedAt := func() time.Time {
		for _, entry := range fx.live("ConfigMap", "settings").GetManagedFields() {
			if entry.Manager == fieldManagerOf("test/web") {
				return entry.Time.Time
			}
		}
		return time.Time{}
	}
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	require.Eventually(t, func() bool {
		require.Len(t, fx.run(greenFolder(fx.ns, 1)).Written, 1)
		first := appliedAt()
		run := fx.run(webFolder(fx.ns, 1))
		require.Len(t, run.Written, 1, run.Reason)
		require.Equal(t, "blue", fx.color())
		return first.Equal(appliedAt())
	}, testWait, testPoll, "two applies within one second")
}

func TestDrifted_ComparesLabelsAnnotationsAndTheRestButMetadataAndStatus(t *testing.T) {
	metric := map[string]any{"type": "Resource", "resource": map[string]any{
		"name": "cpu", "target": map[string]any{"type": "Utilization", "averageUtilization": int64(80)}}}
	object := func(change func(*unstructured.Unstructured)) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler",
			"metadata": map[string]any{"name": "web", "resourceVersion": "1", "labels": map[string]any{"a": "b"}},
			"spec":     map[string]any{"maxReplicas": int64(3), "metrics": []any{metric}},
			"status":   map[string]any{"currentReplicas": int64(1)},
		}}
		if change != nil {
			change(u)
		}
		return u
	}
	live, err := object(nil).MarshalJSON()
	require.NoError(t, err)
	set := func(value any, path ...string) func(*unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(u.Object, value, path...))
		}
	}
	for name, tc := range map[string]struct {
		change func(*unstructured.Unstructured)
		drifts bool
	}{
		"nothing":            {},
		"a label":            {change: set("c", "metadata", "labels", "a"), drifts: true},
		"an annotation":      {change: set("c", "metadata", "annotations", "a"), drifts: true},
		"no annotations":     {change: func(u *unstructured.Unstructured) { u.SetAnnotations(map[string]string{}) }},
		"the spec":           {change: set(int64(4), "spec", "maxReplicas"), drifts: true},
		"a field it has not": {change: set(int64(1), "spec", "minReplicas"), drifts: true},
		"the version":        {change: set("2", "metadata", "resourceVersion")},
		"the status":         {change: set(int64(2), "status", "currentReplicas")},
		// kubernetes/kubernetes#118293
		"a metric the dry run doubled": {
			change: set([]any{metric, metric, map[string]any{"type": ""}}, "spec", "metrics"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.drifts, drifted(live, object(tc.change)))
		})
	}
	require.True(t, drifted(nil, object(nil)), "an object that does not exist")
}
