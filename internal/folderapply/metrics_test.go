// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// counts are the metrics of a fixture's runs since they were last read.
type counts struct {
	t       *testing.T
	reg     *prometheus.Registry
	metrics *Metrics
	objects map[string]float64
	steps   map[string]uint64
}

func (fx *fixture) counts() *counts {
	reg := prometheus.NewRegistry()
	metrics, err := NewMetrics(reg)
	require.NoError(fx.t, err)
	fx.applier.metrics = metrics.of(types.NamespacedName{Namespace: "test", Name: "web"})
	return &counts{t: fx.t, reg: reg, metrics: metrics}
}

// read returns how many objects were counted for each action, and how many runs reached each step.
func (c *counts) read() (map[string]float64, map[string]uint64) {
	c.t.Helper()
	families, err := c.reg.Gather()
	require.NoError(c.t, err)
	objects, steps := map[string]float64{}, map[string]uint64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			switch family.GetName() {
			case "folder_apply_objects_total":
				require.Equal(c.t, "test/web", labels["applier_namespace"]+"/"+labels["applier_name"])
				objects[labels["action"]] = m.GetCounter().GetValue()
			case "folder_apply_step_duration_seconds":
				require.Len(c.t, labels, 1)
				steps[labels["step"]] = m.GetHistogram().GetSampleCount()
			}
		}
	}
	return objects, steps
}

// requireSince compares what was counted since the last call.
func (c *counts) requireSince(objects map[string]float64, steps ...string) {
	c.t.Helper()
	nowObjects, nowSteps := c.read()
	gotObjects, gotSteps := map[string]float64{}, map[string]uint64{}
	for action, n := range nowObjects {
		if n != c.objects[action] {
			gotObjects[action] = n - c.objects[action]
		}
	}
	for step, n := range nowSteps {
		if n != c.steps[step] {
			gotSteps[step] = n - c.steps[step]
		}
	}
	c.objects, c.steps = nowObjects, nowSteps
	require.Equal(c.t, objects, gotObjects)
	slices.Sort(steps)
	require.Equal(c.t, steps, slices.Sorted(maps.Keys(gotSteps)))
	for step, n := range gotSteps {
		require.EqualValues(c.t, 1, n, "one observation of %s for the run", step)
	}
}

// Every object counts once per run, by what the run did with it.
func TestMetrics_CountEachObjectOfARunByWhatWasDoneWithIt(t *testing.T) {
	fx := newFixture(t, "m-objects", true)
	c := fx.counts()
	all := []string{"build", "read", "dry_run", "write", "prune"}

	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1, "alpha")).Phase)
	c.requireSince(map[string]float64{"created": 3}, all...)

	require.Equal(t, protocol.PhaseSucceeded, fx.run(greenFolder(fx.ns, 1, "alpha")).Phase)
	c.requireSince(map[string]float64{"updated": 1, "unchanged": 2}, all...)

	require.Equal(t, protocol.PhaseSucceeded, fx.run(greenFolder(fx.ns, 1)).Phase)
	c.requireSince(map[string]float64{"unchanged": 2, "deleted": 1}, all...)

	fx.edit("settings", setData("size", "xl"))
	run := fx.run(greenFolder(fx.ns, 1))
	require.Len(t, run.Written, 2, "a takeover, and the write after it")
	c.requireSince(map[string]float64{"updated": 1, "unchanged": 1}, all...)

	fx.disable("settings", true)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	c.requireSince(map[string]float64{"unchanged": 1}, all...)
}

// A run whose dry run is refused counts what the stages before it did, and the steps it reached.
func TestMetrics_OfARunThatFailsInItsDryRun(t *testing.T) {
	fx := newFixture(t, "m-dry-run-fails", true)
	c := fx.counts()
	fx.run(numberInAConfigMap(fx.ns))
	c.requireSince(map[string]float64{}, "build", "read", "dry_run")

	run := fx.run(withObject(webFolder(fx.ns, 1), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: another}\n"+
		"data: {replicas: 2}\n---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\n"+
		"metadata: {name: "+fx.ns+"}\nrules: []\n"))
	require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
	c.requireSince(map[string]float64{"created": 1}, "build", "read", "dry_run", "write", "wait")
}

// A write that is refused ends the run: the object counts when its fields were taken over before that, and not
// otherwise. Nothing is pruned.
func TestMetrics_OfARunThatFailsInAWrite(t *testing.T) {
	steps := []string{"build", "read", "dry_run", "write"}
	t.Run("the write of a new object", func(t *testing.T) {
		fx := newFixture(t, "m-write-fails", true)
		f := &faults{}
		fx.withFaults(f)
		c := fx.counts()
		f.add("configmaps", "settings", forbidden)
		require.Equal(t, protocol.CauseWriteRefused, fx.run(onlySettings(fx.ns)).Cause)
		c.requireSince(map[string]float64{}, steps...)
	})
	t.Run("the write after a takeover", func(t *testing.T) {
		fx, f, _ := takingOver(t, "m-write-after-take-fails")
		c := fx.counts()
		f.add("configmaps", "settings", func(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
			f.add("configmaps", "settings", forbidden)
			return rt.RoundTrip(req)
		})
		require.Equal(t, protocol.CauseWriteRefused, fx.run(onlySettings(fx.ns)).Cause)
		c.requireSince(map[string]float64{"updated": 1}, steps...)
	})
}

// onlySettings is a folder that holds the settings ConfigMap alone.
func onlySettings(ns string) map[string]string {
	files := greenFolder(ns, 1)
	files["apps/web/kustomization.yaml"] = "namespace: " + ns + "\nresources: [settings.yaml]\n"
	return files
}

// A run that cannot build reaches no other step.
func TestMetrics_OfARunThatDoesNotBuild(t *testing.T) {
	fx := newFixture(t, "m-build-fails", true)
	c := fx.counts()
	files := webFolder(fx.ns, 1)
	delete(files, "apps/web/settings.yaml")
	require.Equal(t, protocol.CauseBuildFailed, fx.run(files).Cause)
	c.requireSince(map[string]float64{}, "build")
}

// A FolderApplier that is gone leaves no series of its objects, and the time of the steps is everyone's.
func TestMetrics_ForgetsTheObjectsOfAFolderApplierThatIsGone(t *testing.T) {
	fx := newFixture(t, "m-forget", true)
	c := fx.counts()
	c.metrics.of(types.NamespacedName{Namespace: "test", Name: "other"}).object(actionCreated)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(webFolder(fx.ns, 1)).Phase)
	require.Equal(t, 2, testutil.CollectAndCount(c.metrics.objects))

	c.metrics.forget(types.NamespacedName{Namespace: "test", Name: "web"})
	require.Equal(t, 1, testutil.CollectAndCount(c.metrics.objects))
	require.Equal(t, 5, testutil.CollectAndCount(c.metrics.steps))
}

// Every object that left the folder and is still there is counted, by why.
func TestMetrics_CountTheObjectsThatLeftTheFolderAndWereNotDeleted(t *testing.T) {
	names := []string{"a-refused", "edited", "kept", "taken"} // the last one is deleted first
	folder := map[string]string{}
	for _, name := range names {
		folder[name] = configMapOf(name, "a: '1'")
	}
	p := inSync(t, folder)
	counts := p.counts()
	p.edits(folder["edited"], "2", "data", "a")
	p.edits(folder["kept"], "disabled", "metadata", "annotations", PruneDisabledAnnotation)
	p.edits(folder["taken"], "test/other", "metadata", "annotations", protocol.OwnerAnnotation)
	p.gitHasTheClusters("kept", folder["kept"])
	p.gitHasTheClusters("taken", folder["taken"])
	git := p.git

	p.faults.addDelete("a-refused", forbidden)
	require.Equal(t, protocol.CausePruneFailed, p.push(nil).Cause)
	left := func(reason notDeletedReason) float64 {
		return testutil.ToFloat64(counts.metrics.notDeleted.WithLabelValues("test", "web", string(reason)))
	}
	require.Equal(t, []float64{0, 1, 1, 1}, []float64{
		left(notDeletedEdited), left(notDeletedRefused), left(notDeletedProtected), left(notDeletedOtherOwner)},
		"the push is asked for again, which names the edited object again")

	p.git = git
	run := p.push(nil)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Equal(t, []float64{1, 1, 1, 1}, []float64{
		left(notDeletedEdited), left(notDeletedRefused), left(notDeletedProtected), left(notDeletedOtherOwner)})

	counts.metrics.forget(types.NamespacedName{Namespace: "test", Name: "web"})
	require.Zero(t, testutil.CollectAndCount(counts.metrics.notDeleted))
}
