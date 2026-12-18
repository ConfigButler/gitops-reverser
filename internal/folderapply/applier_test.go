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
// plane.
type fixture struct {
	t       *testing.T
	env     *apiServer
	ns      string
	store   *MemoryStore
	applier *Applier
	config  *rest.Config
	runs    int
}

func newFixture(t *testing.T, ns string, prune bool) *fixture {
	t.Helper()
	env := startAPIServer(t)
	f := &fixture{
		t: t, env: env, ns: env.namespace(t, ns), store: &MemoryStore{}, config: rest.CopyConfig(env.config),
	}
	f.restart(prune)
	return f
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
	openAPI, err := openAPIOf(f.config)
	require.NoError(f.t, err)
	f.applier = New(Config{Owner: "test/web", Repository: testRepo, Branch: testBranch, Path: "apps/web", Prune: prune,
		WaitTimeout: 20 * time.Second, OpenAPI: openAPI}, c, mapper, f.store)
	require.NoError(f.t, f.applier.Start(context.Background()))
}

func (f *fixture) request(files map[string]string) protocol.Request {
	f.runs++
	req := protocol.Request{
		Protocol: protocol.Version, ID: fmt.Sprintf("run-%d", f.runs), Repository: testRepo, Branch: testBranch,
		Commit: fmt.Sprintf("c%04d", f.runs), Path: "apps/web", Reason: "Test",
		Files: map[string][]byte{},
	}
	for p, content := range files {
		req.Files[p] = []byte(content)
	}
	return req
}

// run applies files, and returns how that ended.
func (f *fixture) run(files map[string]string) protocol.Run {
	f.t.Helper()
	run, err := f.applier.Run(context.Background(), f.request(files), nil)
	require.NoError(f.t, err)
	return run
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

	events := f.run(webFolder(f.ns, 2, "beta"))
	require.Equal(t, protocol.PhaseSucceeded, events.Phase, events.Reason)

	writes := events.Written
	require.Len(t, writes, 3)
	for _, wr := range writes {
		require.Eventually(t, func() bool { return w.has(wr.Version, wr.UID) }, testWait, testPoll,
			"the watch delivers %s", wr.Version)
	}

	// The same commit again makes no version.
	again := f.run(webFolder(f.ns, 2, "beta"))
	require.Equal(t, protocol.PhaseSucceeded, again.Phase)
	require.Empty(t, again.Written)

	// One field changes: one version.
	changed := f.run(webFolder(f.ns, 3, "beta"))
	require.Equal(t, protocol.PhaseSucceeded, changed.Phase)
	writes = changed.Written
	require.Len(t, writes, 1)
	require.Equal(t, string(f.live("Deployment", "web").GetUID()), writes[0].UID)
	require.Eventually(t, func() bool { return w.has(writes[0].Version, writes[0].UID) }, testWait, testPoll)
}

func TestApply_PruneDeletesWhatLeftTheFolderAndKeepsTheRest(t *testing.T) {
	f := newFixture(t, "prune", true)
	ctx := context.Background()

	first := f.run(webFolder(f.ns, 1, "alpha", "beta"))
	require.Equal(t, protocol.PhaseSucceeded, first.Phase)
	st, err := f.store.Load(ctx)
	require.NoError(t, err)
	require.Len(t, st.Inventory, 4)
	for _, e := range st.Inventory {
		require.NotEmpty(t, e.UID, "every entry has its uid once the apply answered: %+v", e)
	}

	beta := f.live("ConfigMap", "flag-beta")
	second := f.run(webFolder(f.ns, 1, "alpha"))
	require.Equal(t, protocol.PhaseSucceeded, second.Phase, second.Reason)
	require.Equal(t, []string{string(beta.GetUID())}, second.Deleted)

	st, err = f.store.Load(ctx)
	require.NoError(t, err)
	require.Len(t, st.Inventory, 3)
	gone := &unstructured.Unstructured{}
	gone.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	err = f.env.client.Get(ctx, client.ObjectKey{Namespace: f.ns, Name: "flag-beta"}, gone)
	require.Error(t, err)
}
