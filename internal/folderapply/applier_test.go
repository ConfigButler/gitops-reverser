// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

const (
	testRepo   = "https://git.example.com/team/platform.git"
	testBranch = "main"
)

// fixture is one applier for one folder, applying into its own namespace of the shared control
// plane, with the events of every run kept.
type fixture struct {
	t        *testing.T
	strategy Strategy
	env      *apiServer
	ns       string
	store    *MemoryStore
	applier  *Applier
	config   *rest.Config
	runs     int
	// key is the ExpectKey of the last request.
	key []byte
}

func newFixture(t *testing.T, ns string, prune bool) *fixture {
	t.Helper()
	return newFixtureWith(t, StrategyStaged, ns, prune)
}

// newFixtureWith is a fixture whose applier sends folders by strategy.
func newFixtureWith(t *testing.T, strategy Strategy, ns string, prune bool) *fixture {
	t.Helper()
	env := startAPIServer(t)
	f := &fixture{
		t: t, strategy: strategy, env: env, ns: env.namespace(t, ns+"-"+string(strategy)), store: &MemoryStore{},
		config: rest.CopyConfig(env.config),
	}
	f.restart(prune)
	return f
}

// eachStrategy runs a scenario once per way of sending a folder: each must hold for both.
func eachStrategy(t *testing.T, scenario func(t *testing.T, strategy Strategy)) {
	t.Helper()
	for _, strategy := range []Strategy{StrategyStaged, StrategyLean} {
		t.Run(string(strategy), func(t *testing.T) { scenario(t, strategy) })
	}
}

// restart makes a new Applier over the same stored state, the way a restarted process starts, and
// with the fixture's current rest config, which a test may have wrapped with faults.
func (f *fixture) restart(prune bool) {
	f.t.Helper()
	hc, err := rest.HTTPClientFor(f.config)
	require.NoError(f.t, err)
	mapper, err := apiutil.NewDynamicRESTMapper(f.config, hc)
	require.NoError(f.t, err)
	c, err := client.New(f.config, client.Options{HTTPClient: hc, Mapper: mapper})
	require.NoError(f.t, err)
	f.applier = New(Config{Owner: "test/web", Repository: testRepo, Branch: testBranch, Path: "apps/web", Prune: prune,
		WaitTimeout: 20 * time.Second, Strategy: f.strategy}, c, mapper, f.store)
	require.NoError(f.t, f.applier.Start(context.Background()))
}

func (f *fixture) request(mode protocol.Mode, files map[string]string) protocol.Request {
	f.runs++
	key, err := protocol.NewKey()
	require.NoError(f.t, err)
	f.key = key
	req := protocol.Request{
		Protocol: protocol.Version, ID: fmt.Sprintf("run-%d", f.runs), Repository: testRepo, Branch: testBranch,
		Commit: fmt.Sprintf("c%04d", f.runs), Reason: "Test", Mode: mode, ExpectKey: key, Files: map[string][]byte{},
	}
	for p, content := range files {
		req.Files[p] = []byte(content)
	}
	return req
}

// run applies files and returns every event, the end included.
func (f *fixture) run(mode protocol.Mode, files map[string]string) []protocol.Event {
	f.t.Helper()
	var (
		mu     sync.Mutex
		events []protocol.Event
	)
	_, err := f.applier.Run(context.Background(), f.request(mode, files), func(ev protocol.Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev)
	})
	require.NoError(f.t, err)
	return events
}

func ofType(events []protocol.Event, t protocol.EventType) []protocol.Event {
	var out []protocol.Event
	for _, ev := range events {
		if ev.Event == t {
			out = append(out, ev)
		}
	}
	return out
}

func endOf(t *testing.T, events []protocol.Event) protocol.Event {
	t.Helper()
	require.NotEmpty(t, events)
	end := events[len(events)-1]
	require.Equal(t, protocol.EventEnd, end.Event, "the last event is the end")
	return end
}

// webFolder is a kustomize folder of a Deployment and two ConfigMaps in ns.
func webFolder(ns string, replicas int, flags ...string) map[string]string {
	files := map[string]string{
		"apps/web/kustomization.yaml": fmt.Sprintf(`apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: %s
resources:
  - deployment.yaml
  - settings.yaml
`, ns),
		"apps/web/deployment.yaml": fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: %d
  selector:
    matchLabels: {app: web}
  template:
    metadata:
      labels: {app: web}
    spec:
      containers:
        - name: web
          image: nginx:1.27
`, replicas),
		"apps/web/settings.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
data:
  color: blue
`,
	}
	for _, flag := range flags {
		files["apps/web/kustomization.yaml"] += "  - flag-" + flag + ".yaml\n"
		files["apps/web/flag-"+flag+".yaml"] = fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: flag-%s
data:
  enabled: "true"
`, flag)
	}
	return files
}

// watched collects the (uid, resourceVersion) of every event the watch delivers for one namespace.
type watched struct {
	mu       sync.Mutex
	versions map[string]string // resourceVersion -> uid
}

func watchNamespace(t *testing.T, env *apiServer, ns string, gvrs ...schema.GroupVersionResource) *watched {
	t.Helper()
	out := &watched{versions: map[string]string{}}
	for _, gvr := range gvrs {
		w, err := env.dynamic.Resource(gvr).Namespace(ns).Watch(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		t.Cleanup(w.Stop)
		go func() {
			for ev := range w.ResultChan() {
				u, ok := ev.Object.(*unstructured.Unstructured)
				if !ok {
					continue
				}
				out.mu.Lock()
				out.versions[u.GetResourceVersion()] = string(u.GetUID())
				out.mu.Unlock()
			}
		}()
	}
	return out
}

func (w *watched) has(rv, uid string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	got, ok := w.versions[rv]
	return ok && got == uid
}

var deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

func TestApply_EveryWriteIsReportedWithTheVersionTheWatchDelivers(t *testing.T) {
	f := newFixture(t, "every-write", false)
	w := watchNamespace(t, f.env, f.ns, configMapsGVR, deploymentsGVR)

	events := f.run(protocol.ModeApply, webFolder(f.ns, 2, "beta"))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase, "%+v", events)

	plans, writes := ofType(events, protocol.EventPlan), ofType(events, protocol.EventWrite)
	require.Len(t, plans, 3)
	for _, p := range plans {
		require.Equal(t, protocol.ActionCreate, p.Action, p.Object.String())
		require.NotEmpty(t, p.Expect)
	}
	require.Len(t, writes, 3)
	for _, wr := range writes {
		require.Empty(t, wr.ReadVersion, "a create is sent at no version")
		require.Eventually(t, func() bool { return w.has(wr.Version, wr.UID) }, 5*time.Second, 20*time.Millisecond,
			"the watch delivers %s at %s", wr.Object, wr.Version)
	}

	// The same commit again: every dry run finds nothing to change, and nothing is written.
	again := f.run(protocol.ModeApply, webFolder(f.ns, 2, "beta"))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, again).Phase)
	for _, p := range ofType(again, protocol.EventPlan) {
		require.Equal(t, protocol.ActionUnchanged, p.Action, "%s: %v", p.Object, p.Paths)
	}
	require.Empty(t, ofType(again, protocol.EventWrite))

	// One field changes: one write, sent at the version read, and the plan names the field.
	changed := f.run(protocol.ModeApply, webFolder(f.ns, 3, "beta"))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, changed).Phase)
	writes = ofType(changed, protocol.EventWrite)
	require.Len(t, writes, 1)
	require.Equal(t, "Deployment", writes[0].Object.Kind)
	require.NotEmpty(t, writes[0].ReadVersion)
	for _, p := range ofType(changed, protocol.EventPlan) {
		if p.Object.Kind == "Deployment" {
			require.Equal(t, protocol.ActionUpdate, p.Action)
			require.Contains(t, p.Paths, "/spec/replicas")
			require.Equal(t, writes[0].ReadVersion, p.ReadVersion, "the write is sent at the version the dry run read")
		}
	}
	require.Eventually(t, func() bool { return w.has(writes[0].Version, writes[0].UID) }, 5*time.Second,
		20*time.Millisecond)
}

func TestApply_PruneDeletesWhatLeftTheFolderAndKeepsTheRest(t *testing.T) {
	f := newFixture(t, "prune", true)
	ctx := context.Background()

	first := f.run(protocol.ModeApply, webFolder(f.ns, 1, "alpha", "beta"))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, first).Phase)
	st, err := f.store.Load(ctx)
	require.NoError(t, err)
	require.Len(t, st.Inventory, 4)
	for _, e := range st.Inventory {
		require.NotEmpty(t, e.UID, "every entry has its uid once the apply answered: %+v", e)
	}

	second := f.run(protocol.ModeApply, webFolder(f.ns, 1, "alpha"))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, second).Phase, "%+v", second)
	deletes := ofType(second, protocol.EventDelete)
	require.Len(t, deletes, 1)
	require.Equal(t, "flag-beta", deletes[0].Object.Name)
	require.Equal(t, protocol.DeleteAccepted, deletes[0].Result)

	st, err = f.store.Load(ctx)
	require.NoError(t, err)
	require.Len(t, st.Inventory, 3)
	gone := &unstructured.Unstructured{}
	gone.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	err = f.env.client.Get(ctx, client.ObjectKey{Namespace: f.ns, Name: "flag-beta"}, gone)
	require.Error(t, err)
}

func TestApply_PlanModeWritesNothing(t *testing.T) {
	f := newFixture(t, "plan-mode", true)
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, f.run(protocol.ModeApply, webFolder(f.ns, 1, "alpha"))).Phase)

	plan := f.run(protocol.ModePlan, webFolder(f.ns, 4, "gamma"))
	require.Equal(t, protocol.PhaseSucceeded, endOf(t, plan).Phase, "%+v", plan)
	require.Empty(t, ofType(plan, protocol.EventWrite))
	require.Empty(t, ofType(plan, protocol.EventDelete))
	actions := map[string]protocol.Action{}
	for _, p := range ofType(plan, protocol.EventPlan) {
		actions[p.Object.Name] = p.Action
	}
	require.Equal(t, map[string]protocol.Action{
		"web": protocol.ActionUpdate, "settings": protocol.ActionUnchanged,
		"flag-gamma": protocol.ActionCreate, "flag-alpha": protocol.ActionPrune,
	}, actions)

	cm := &unstructured.Unstructured{}
	cm.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	require.NoError(
		t,
		f.env.client.Get(context.Background(), client.ObjectKey{Namespace: f.ns, Name: "flag-alpha"}, cm),
	)
}
