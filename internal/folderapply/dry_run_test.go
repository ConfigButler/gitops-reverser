// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fluxcd/pkg/ssa"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// A stage is written only once the API server took a dry run of each of its objects, as with Flux.

// sent counts the requests of the fixture's applier that are no read, by what they are.
type sent struct {
	mu              sync.Mutex
	dryRuns, writes int
}

func (fx *fixture) counted(f *faults) *sent {
	s := &sent{}
	fx.config.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return f.wrap(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			s.mu.Lock()
			switch {
			case req.Method == http.MethodGet:
			case req.URL.Query().Get("dryRun") != "":
				s.dryRuns++
			default:
				s.writes++
			}
			s.mu.Unlock()
			return rt.RoundTrip(req)
		}))
	}
	fx.restart(true)
	return s
}

// The last object of the folder is refused, for any reason, and none of the good ones is written.
func TestScenario_OneBadObjectAmongGoodOnesWritesNothingOfItsStage(t *testing.T) {
	for name, bad := range map[string]string{
		"a number in a ConfigMap": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: zz}\ndata: {replicas: 2}\n",
		"a key that is no key":    "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: zz}\ndata: {\"no such key!\": x}\n",
		"a label that is none":    "apiVersion: v1\nkind: Secret\nmetadata: {name: zz, labels: {a: b/c/d}}\n",
		"an unknown kind":         "apiVersion: nobody.example.com/v1\nkind: Nothing\nmetadata: {name: zz}\n",
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "d-one-bad", true)
			requests := fx.counted(&faults{})
			good := webFolder(fx.ns, 1, "a", "b", "c", "d", "e", "f")

			run := fx.run(withObject(good, bad))

			require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
			require.Empty(t, run.Written, "a dry run is no write")
			require.Zero(t, requests.writes)
			require.False(t, fx.exists("settings"))

			run = fx.run(webFolder(fx.ns, 1, "a", "b", "c", "d", "e", "f"))
			require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
			require.Len(t, run.Written, 8)
		})
	}
}

// An object of a kind whose CustomResourceDefinition is in the same folder can only be checked once that is applied:
// the stages are checked one by one, and the one before the refused object is written.
func TestScenario_TheStageBeforeARefusedObjectIsWritten(t *testing.T) {
	fx := newFixture(t, "d-stages", true)
	const crd = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: buoys.dryrun.configbutler.ai}
spec:
  group: dryrun.configbutler.ai
  names: {kind: Buoy, listKind: BuoyList, plural: buoys, singular: buoy}
  scope: Namespaced
  versions:
    - name: v1
      served: true
      storage: true
      schema: {openAPIV3Schema: {type: object, properties: {depth: {type: integer}}}}
`
	with := func(depth string) map[string]string {
		return withObject(webFolder(fx.ns, 1), crd+"---\napiVersion: dryrun.configbutler.ai/v1\nkind: Buoy\n"+
			"metadata: {name: a}\ndepth: "+depth+"\n")
	}
	run := fx.run(with("deep"))
	require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
	require.Contains(t, run.Reason, "dryrun.configbutler.ai/v1/Buoy/"+fx.ns+"/a dry run failed")
	require.Len(t, run.Written, 1, "the CustomResourceDefinition")
	require.False(t, fx.exists("settings"))

	run = fx.run(with("7"))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 3)
}

// The fields kubectl holds are not taken over either when another object of the stage is refused.
func TestScenario_ARefusedStageTakesNoFieldsOver(t *testing.T) {
	fx, f, _ := takingOver(t, "d-take")
	requests := fx.counted(f)
	before := fx.live("ConfigMap", "settings")

	run := fx.run(numberInAConfigMap(fx.ns))

	require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
	require.Empty(t, run.Written)
	require.Zero(t, requests.writes)
	after := fx.live("ConfigMap", "settings")
	require.Equal(t, before.GetResourceVersion(), after.GetResourceVersion())
	require.Equal(t, before.GetManagedFields(), after.GetManagedFields())
}

// Somebody writes the object between the read and its dry run. It is read again, and what is true of it then counts.
func TestScenario_AnObjectThatChangesBeforeItsDryRunIsReadAgain(t *testing.T) {
	ownedBy := func(owner string) func(*unstructured.Unstructured) {
		return func(cm *unstructured.Unstructured) {
			cm.SetAnnotations(map[string]string{protocol.OwnerAnnotation: owner})
		}
	}
	for name, tc := range map[string]struct {
		act     func(do func()) func(http.RoundTripper, *http.Request) (*http.Response, error)
		change  func(*unstructured.Unstructured)
		cause   protocol.Cause
		written int
	}{
		"an edit": {act: meanwhile, change: touch("by-hand"), written: 1},
		"an edit, and the dry run's answer is lost": {act: neverLeavesWhile, change: touch("by-hand"), written: 1},
		"another FolderApplier's write":             {act: meanwhile, change: ownedBy("test/other"), cause: protocol.CauseOwnedByAnother},
		"it is to be left alone": {act: meanwhile, change: func(cm *unstructured.Unstructured) {
			annotations := cm.GetAnnotations()
			annotations[ReconcileAnnotation] = "disabled"
			cm.SetAnnotations(annotations)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "d-meanwhile", true)
			f := &faults{}
			fx.withFaults(f)
			require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
			f.addDryRun("configmaps", "settings", tc.act(func() { fx.editAs("somebody", "settings", tc.change) }))

			run := fx.run(greenFolder(fx.ns, 1))

			require.Equal(t, tc.cause, run.Cause, run.Reason)
			require.Len(t, run.Written, tc.written)
		})
	}
}

// An object that is to be left as it is gets no dry run: the API server would refuse this one.
func TestScenario_AnObjectThatIsLeftAloneGetsNoDryRun(t *testing.T) {
	fx := newFixture(t, "d-disabled", true)
	run := fx.run(withObject(webFolder(fx.ns, 1), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: zz\n"+
		"  annotations: {"+ReconcileAnnotation+": disabled}\ndata: {replicas: 2}\n"))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 2)
}

// Somebody sets the value of an env entry with kubectl, and a later commit makes it a reference, which is only valid
// without that value. An apply in between took the field over, and the commit is applied. Without one kubectl still
// holds the value at the dry run, and the commit is refused, until somebody makes the change with kubectl too. Flux does
// the same in both cases.
func TestScenario_ACommitThatDropsAFieldKubectlSetNeedsAnApplyInBetween(t *testing.T) {
	const value, reference = `{name: COLOR, value: "red"}`,
		`{name: COLOR, valueFrom: {configMapKeyRef: {name: settings, key: color}}}`
	for name, between := range map[string]bool{"an apply in between": true, "none in between": false} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "d-kubectl-field", true)
			withEnv := func(entry string) map[string]string {
				files := webFolder(fx.ns, 1)
				files["apps/web/deployment.yaml"] += "          env: [" + entry + "]\n"
				return files
			}
			byHand := func(entry map[string]any) {
				web := fx.live("Deployment", "web")
				containers, _, err := unstructured.NestedSlice(web.Object, "spec", "template", "spec", "containers")
				require.NoError(t, err)
				containers[0].(map[string]any)["env"] = []any{entry}
				require.NoError(t,
					unstructured.SetNestedSlice(web.Object, containers, "spec", "template", "spec", "containers"))
				require.NoError(t, fx.env.client.Update(t.Context(), web, client.FieldOwner("kubectl-edit")))
			}
			require.Equal(t, protocol.PhaseSucceeded, fx.run(withEnv(strings.Replace(value, "red", "blue", 1))).Phase)
			byHand(map[string]any{"name": "COLOR", "value": "red"})
			if between {
				require.Equal(t, protocol.PhaseSucceeded, fx.run(withEnv(value)).Phase)
			}

			run := fx.run(withEnv(reference))
			if between {
				require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
				return
			}
			require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
			require.Contains(t, run.Reason, "may not be specified when `value` is not empty")
			require.Empty(t, run.Written)

			byHand(map[string]any{"name": "COLOR", "valueFrom": map[string]any{
				"configMapKeyRef": map[string]any{"name": "settings", "key": "color"}}})
			run = fx.run(withEnv(reference))
			require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
		})
	}
}

// What an apply costs in requests, beside the library Flux applies with on the same folder: two for each object and
// one read for each kind and namespace. Flux reads each object by itself, and writes only those that changed. So a
// commit that changes every object costs a third less than Flux, and one that changes a single object the same.
func TestApply_SendsTwoRequestsForEachObjectAndOneRead(t *testing.T) {
	const objects = 75
	folder := func(ns, value string, changed int) map[string]string {
		var docs strings.Builder
		for i := range objects {
			v := "before"
			if i < changed {
				v = value
			}
			fmt.Fprintf(
				&docs,
				"---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: cm-%02d}\ndata: {value: %s}\n",
				i,
				v,
			)
		}
		return map[string]string{
			"apps/web/kustomization.yaml": kustomizationYAML("cms.yaml") + "namespace: " + ns + "\n",
			"apps/web/cms.yaml":           docs.String(),
		}
	}
	for _, tc := range []struct {
		changed, folderApply, flux int
	}{{changed: objects, folderApply: 151, flux: 225}, {changed: 1, folderApply: 151, flux: 151}} {
		t.Run(fmt.Sprintf("%d of %d changed", tc.changed, objects), func(t *testing.T) {
			fx := newFixture(t, "d-requests", true)
			var requests atomic.Int64
			fx.config.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
				return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					requests.Add(1)
					return rt.RoundTrip(req)
				})
			}
			fx.restart(true)
			require.Equal(t, protocol.PhaseSucceeded, fx.run(folder(fx.ns, "", 0)).Phase)
			requests.Store(0)
			run := fx.run(folder(fx.ns, "after", tc.changed))
			require.Len(t, run.Written, tc.changed)
			require.EqualValues(t, tc.folderApply, requests.Load())

			flux := newFixture(t, "d-requests-flux", true)
			flux.config.WrapTransport = fx.config.WrapTransport
			flux.restart(true)
			_, c, poller := flux.applier.settings()
			manager := ssa.NewResourceManager(c, poller, ssa.Owner{Field: "flux", Group: "kustomize.toolkit.fluxcd.io"})
			apply := func(value string, changed int) {
				built, err := buildFolder(t.Context(), toBytes(folder(flux.ns, value, changed)), "apps/web", "", nil)
				require.NoError(t, err)
				_, err = manager.ApplyAllStaged(t.Context(), built, ssa.DefaultApplyOptions())
				require.NoError(t, err)
			}
			apply("", 0)
			requests.Store(0)
			apply("after", tc.changed)
			require.EqualValues(t, tc.flux, requests.Load())
		})
	}
}
