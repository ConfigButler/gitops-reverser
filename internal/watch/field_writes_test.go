// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/managedfields/managedfieldstest"

	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

const fluxManager = git.FluxFieldManager

// trackedObject is a ConfigMap whose managedFields are kept by the API server's own code, not written
// by the test: what a write leaves behind is the thing under test.
type trackedObject struct {
	t       *testing.T
	manager managedfieldstest.TestFieldManager
	version int
}

func newTrackedObject(t *testing.T) *trackedObject {
	t.Helper()
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	return &trackedObject{
		t: t, manager: managedfieldstest.NewTestFieldManager(managedfields.NewDeducedTypeConverter(), gvk),
	}
}

func trackedContent(data, annotations map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "settings", "namespace": "shop", "annotations": annotations},
		"data":     data,
	}}
}

// apply is Flux's write: a forced server-side apply of the whole object.
func (o *trackedObject) apply(data, annotations map[string]any) *unstructured.Unstructured {
	o.t.Helper()
	require.NoError(o.t, o.manager.Apply(trackedContent(data, annotations), fluxManager, true))
	return o.observed()
}

// edit is a person's write, as kubectl's patch or edit makes one: it changes the live object.
func (o *trackedObject) edit(manager string, change func(*unstructured.Unstructured)) *unstructured.Unstructured {
	o.t.Helper()
	live, ok := o.manager.Live().(*unstructured.Unstructured)
	require.True(o.t, ok)
	change(live)
	require.NoError(o.t, o.manager.Update(live, manager))
	return o.observed()
}

// observed is the live object as the watch delivers it: at its own resourceVersion, its times to the
// second.
func (o *trackedObject) observed() *unstructured.Unstructured {
	o.t.Helper()
	raw, err := json.Marshal(o.manager.Live())
	require.NoError(o.t, err)
	u := &unstructured.Unstructured{}
	require.NoError(o.t, json.Unmarshal(raw, u))
	o.version++
	u.SetUID("settings-uid")
	u.SetResourceVersion(strconv.Itoa(o.version))
	return u
}

func removeNote(u *unstructured.Unstructured) {
	annotations := u.GetAnnotations()
	delete(annotations, "note")
	u.SetAnnotations(annotations)
}

func setData(key, value string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(u.Object, value, "data", key)
	}
}

// traced offers one version to the filter as the live path does, and returns what its write left.
func traced(f *desiredStateChangeFilter, u *unstructured.Unstructured) git.WriteTrace {
	update := string(types.OperationUpdate)
	event := targetWatchGitEvent(configmapsGVR, u, update)
	change, _ := f.check(u, &event, update)
	f.accept(change)
	return event.WriteTrace
}

// TestWriteTrace_NamesWhoMadeAVersion: what a write moves in managedFields names its manager, and a
// removal, which moves nothing, is told by that. Every write here is in the second of the one before it
// unless the test sleeps.
func TestWriteTrace_NamesWhoMadeAVersion(t *testing.T) {
	note := map[string]any{"note": "kept"}
	// start is an object Flux applied, and then applied again with another value.
	start := func(t *testing.T) (*trackedObject, *desiredStateChangeFilter) {
		object, filter := newTrackedObject(t), newDesiredStateChangeFilter()
		traced(filter, object.apply(map[string]any{"value": "v0"}, note))
		time.Sleep(time.Minute)
		return object, filter
	}
	cases := map[string]func(*testing.T, *trackedObject, *desiredStateChangeFilter) (git.WriteTrace, []string){
		"an apply moves the applier's entry": func(
			_ *testing.T, o *trackedObject, f *desiredStateChangeFilter,
		) (git.WriteTrace, []string) {
			return traced(f, o.apply(map[string]any{"value": "v1"}, note)), []string{fluxManager}
		},
		"a changed value moves the editor's": func(
			_ *testing.T, o *trackedObject, f *desiredStateChangeFilter,
		) (git.WriteTrace, []string) {
			return traced(f, o.edit("kubectl-edit", setData("value", "mine"))), []string{"kubectl-edit"}
		},
		"a removal right after the apply moves none": func(
			t *testing.T, o *trackedObject, f *desiredStateChangeFilter,
		) (git.WriteTrace, []string) {
			traced(f, o.apply(map[string]any{"value": "v1"}, note))
			removed := o.edit("kubectl-annotate", removeNote)
			managers, _ := lastFieldManagers(removed)
			assert.Equal(t, []string{fluxManager}, managers, "the version alone names the applier")
			return traced(f, removed), nil
		},
		"a removal by somebody who holds an entry moves none either": func(
			_ *testing.T, o *trackedObject, f *desiredStateChangeFilter,
		) (git.WriteTrace, []string) {
			traced(f, o.edit("kubectl-edit", setData("value", "mine")))
			traced(f, o.apply(map[string]any{"value": "v1", "other": "1"}, note))
			traced(f, o.edit("kubectl-edit", setData("extra", "1")))
			return traced(f, o.edit("kubectl-edit", removeNote)), nil
		},
		"an apply in the second of an edit is still the applier's": func(
			t *testing.T, o *trackedObject, f *desiredStateChangeFilter,
		) (git.WriteTrace, []string) {
			traced(f, o.edit("kubectl-edit", func(u *unstructured.Unstructured) {
				setData("value", "mine")(u)
				setData("extra", "1")(u)
			}))
			over := o.apply(map[string]any{"value": "v1"}, note)
			managers, _ := lastFieldManagers(over)
			assert.ElementsMatch(t, []string{"kubectl-edit", fluxManager}, managers, "the version alone is a tie")
			return traced(f, over), []string{fluxManager}
		},
		"an edit in the second of an apply is still the editor's": func(
			_ *testing.T, o *trackedObject, f *desiredStateChangeFilter,
		) (git.WriteTrace, []string) {
			traced(f, o.apply(map[string]any{"value": "v1"}, note))
			return traced(f, o.edit("kubectl-edit", setData("extra", "1"))), []string{"kubectl-edit"}
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				object, filter := start(t)
				trace, want := run(t, object, filter)
				assert.Equal(t, git.WriteTrace{Compared: true, Managers: want}, trace)
			})
		})
	}
}

// TestWriteTrace_SaysNothingWithoutTheVersionBefore: an object's first version, and one the watch
// delivers again, have none to compare with, and a comparison with a later one would name the wrong
// writer.
func TestWriteTrace_SaysNothingWithoutTheVersionBefore(t *testing.T) {
	object, filter := newTrackedObject(t), newDesiredStateChangeFilter()
	first := object.apply(map[string]any{"value": "v0"}, map[string]any{"note": "kept"})
	assert.Equal(t, git.WriteTrace{}, traced(filter, first), "the first version seen")

	removed := object.edit("kubectl-annotate", removeNote)
	assert.True(t, traced(filter, removed).Compared)
	assert.Equal(t, git.WriteTrace{}, traced(filter, first), "a version delivered again, after a later one")
	assert.True(t, traced(filter, removed).Compared, "the one after it compares again")

	opaque := object.edit("kubectl-annotate", setData("value", "v1"))
	opaque.SetResourceVersion("not-a-number")
	assert.Equal(t, git.WriteTrace{}, traced(filter, opaque), "versions that have no order")
}

// TestWriteTrace_ComparesWithTheSnapshot: a stream's first live event of an object has the version its
// replay snapshot held to compare with.
func TestWriteTrace_ComparesWithTheSnapshot(t *testing.T) {
	object, filter := newTrackedObject(t), newDesiredStateChangeFilter()
	var snapshot replaySnapshot
	snapshot.add(configmapsGVR, object.apply(map[string]any{"value": "v0"}, map[string]any{"note": "kept"}))
	filter.adopt(snapshot.baselines)

	assert.Equal(t, git.WriteTrace{Compared: true},
		traced(filter, object.edit("kubectl-annotate", removeNote)))
}

// TestWriteTrace_ReachesTheWorkerOnALiveEvent follows the comparison through a watch session. Flux moves
// its entry without changing what Git holds, which is dropped before the worker sees it, and somebody
// then removes a label. The dropped update counts as the version before: compared with the snapshot, the
// removal would be credited with Flux's move.
func TestWriteTrace_ReachesTheWorkerOnALiveEvent(t *testing.T) {
	bothReplayModes(t, func(t *testing.T, h *filterHarness) {
		version := func(rv, value string, appliedAt int64) *unstructured.Unstructured {
			u := filterObject("a", rv, value)
			at := metav1.Unix(appliedAt, 0)
			u.SetManagedFields([]metav1.ManagedFieldsEntry{{
				Manager: fluxManager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1", Time: &at,
			}})
			return u
		}
		stream := testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"})
		require.ErrorIs(t, h.session(stream, []*unstructured.Unstructured{version("10", "X", 100)}, "10", true,
			modified(version("11", "X", 200)),
			modified(version("12", "", 200)),
			modified(version("13", "Y", 300)),
		), errTargetWatchClosed)

		accepted := h.live.accepted()
		require.Len(t, accepted, 2)
		assert.Equal(t, git.WriteTrace{Compared: true}, accepted[0].WriteTrace, "the removal")
		assert.Equal(t, git.WriteTrace{Compared: true, Managers: []string{fluxManager}}, accepted[1].WriteTrace)
	})
}
