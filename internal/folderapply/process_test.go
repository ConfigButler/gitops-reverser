// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// process is the applier process over the shared control plane: its reconciler and the host it
// serves, as cmd/folder-apply wires them, without the authorizer.
type process struct {
	client     client.Client
	reconciler *Reconciler
	host       *Host
	url        string
}

func startProcess(t *testing.T) *process {
	t.Helper()
	s := startAPIServer(t)
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha3.AddToScheme(scheme))
	httpClient, err := rest.HTTPClientFor(s.config)
	require.NoError(t, err)
	mapper, err := apiutil.NewDynamicRESTMapper(s.config, httpClient)
	require.NoError(t, err)
	c, err := client.New(s.config, client.Options{Scheme: scheme, Mapper: mapper})
	require.NoError(t, err)
	host := &Host{}
	srv := httptest.NewServer(host)
	t.Cleanup(srv.Close)
	return &process{
		client: c, host: host, url: srv.URL,
		reconciler: &Reconciler{Client: c, REST: s.config, Scheme: scheme, Mapper: mapper, Host: host},
	}
}

func (p *process) reconcile(t *testing.T, key types.NamespacedName) {
	t.Helper()
	_, err := p.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
}

func (p *process) folderApplier(t *testing.T, ns string) types.NamespacedName {
	t.Helper()
	da := &v1alpha3.FolderApplier{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
		Spec: v1alpha3.FolderApplierSpec{
			Repository: "https://git.example/team.git", Branch: "main", Path: "apps",
		},
	}
	require.NoError(t, p.client.Create(context.Background(), da))
	return types.NamespacedName{Namespace: ns, Name: "web"}
}

func (p *process) get(t *testing.T, key types.NamespacedName) v1alpha3.FolderApplier {
	t.Helper()
	var da v1alpha3.FolderApplier
	require.NoError(t, p.client.Get(context.Background(), key, &da))
	return da
}

// call sends one call to the FolderApplier key names, and returns its answer.
func (p *process) call(
	t *testing.T, method string, key types.NamespacedName, rest string, body any,
) (*http.Response, []byte) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(context.Background(), method,
		p.url+protocol.PathPrefix+key.Namespace+"/"+key.Name+rest, reader)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp, out.Bytes()
}

// The applier process serves a FolderApplier once it reconciled it: describe answers what its spec
// says, an apply builds the request's files and applies them, and the FolderApplier's status records
// the operation and the inventory, with each object's uid.
func TestProcess_ServesAFolderApplierAndAppliesTheRequestsFiles(t *testing.T) {
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-apply")
	key := p.folderApplier(t, ns)

	resp, _ := p.call(t, http.MethodGet, key, "", nil)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, "not served before it is reconciled")

	p.reconcile(t, key)
	da := p.get(t, key)
	ready := meta.FindStatusCondition(da.Status.Conditions, ConditionReady)
	require.NotNil(t, ready)
	require.Equal(t, metav1.ConditionTrue, ready.Status)

	resp, body := p.call(t, http.MethodGet, key, "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var d protocol.Describe
	require.NoError(t, json.Unmarshal(body, &d))
	require.Equal(t, "apps", d.Path)

	key32, err := protocol.NewKey()
	require.NoError(t, err)
	req := protocol.Request{
		Protocol: protocol.Version, ID: "run-1", Repository: "https://git.example/team.git", Branch: "main",
		Commit: "c1", Mode: protocol.ModeApply, ExpectKey: key32,
		Files: map[string][]byte{
			"apps/settings.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n" +
				"  namespace: " + ns + "\ndata:\n  color: green\n"),
			"apps/.sops.yaml": []byte("creation_rules: []\n"),
			"other/ignored.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ignored\n" +
				"  namespace: " + ns + "\n"),
		},
	}
	resp, body = p.call(t, http.MethodPost, key, "/apply", req)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var end protocol.Event
	require.NoError(t, protocol.ReadEvents(bytes.NewReader(body), func(ev protocol.Event) {
		if ev.Event == protocol.EventEnd {
			end = ev
		}
	}))
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)

	var cm corev1.ConfigMap
	require.NoError(t, p.client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "settings"}, &cm))
	require.Equal(t, "green", cm.Data["color"])
	require.Error(t, p.client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "ignored"},
		&corev1.ConfigMap{}), "a file outside the folder is not applied")

	da = p.get(t, key)
	require.NotNil(t, da.Status.Operation)
	require.Equal(t, "run-1", da.Status.Operation.ID)
	require.Equal(t, string(protocol.PhaseSucceeded), da.Status.Operation.Phase)
	require.Len(t, da.Status.Inventory, 1)
	require.Equal(t, string(cm.UID), da.Status.Inventory[0].UID)
	require.NotNil(t, meta.FindStatusCondition(da.Status.Conditions, ConditionReady), "conditions kept")

	resp, _ = p.call(t, http.MethodGet, key, "/runs/run-1", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// A request for another branch is refused as an unknown path; a FolderApplier that is gone is no
// longer served.
func TestProcess_RefusesAnotherBranchAndStopsServingAGoneFolderApplier(t *testing.T) {
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-refuse")
	key := p.folderApplier(t, ns)
	p.reconcile(t, key)

	key32, err := protocol.NewKey()
	require.NoError(t, err)
	resp, _ := p.call(t, http.MethodPost, key, "/apply", protocol.Request{
		Protocol: protocol.Version, ID: "run-1", Repository: "https://git.example/team.git", Branch: "other",
		Commit: "c1", ExpectKey: key32,
	})
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	require.NoError(t, p.client.Delete(context.Background(), &v1alpha3.FolderApplier{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
	}))
	p.reconcile(t, key)
	resp, _ = p.call(t, http.MethodGet, key, "", nil)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// The process restarted while a run was going: the FolderApplier's status still calls it Running.
// Reconciled by the new process, it is Interrupted, and describe says so.
func TestProcess_ARunTheStoreCallsRunningIsInterruptedOnStart(t *testing.T) {
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-restart")
	key := p.folderApplier(t, ns)
	da := p.get(t, key)
	da.Status.Operation = &v1alpha3.FolderApplierOperation{ID: "run-1", Commit: "c1", Mode: "apply", Phase: "Running"}
	require.NoError(t, p.client.Status().Update(context.Background(), &da))

	p.reconcile(t, key)
	da = p.get(t, key)
	require.Equal(t, string(protocol.PhaseInterrupted), da.Status.Operation.Phase)
	resp, body := p.call(t, http.MethodGet, key, "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var d protocol.Describe
	require.NoError(t, json.Unmarshal(body, &d))
	require.Equal(t, protocol.PhaseInterrupted, d.Operation.Phase)
}

// A spec change reaches the next run: a longer timeout is the applier's from the next reconcile.
func TestProcess_ASpecChangeReachesTheServedApplier(t *testing.T) {
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-update")
	key := p.folderApplier(t, ns)
	p.reconcile(t, key)
	da := p.get(t, key)
	da.Spec.Timeout = &metav1.Duration{Duration: 10 * time.Minute}
	require.NoError(t, p.client.Update(context.Background(), &da))
	p.reconcile(t, key)
	require.Equal(t, 10*time.Minute, p.host.Applier(key).Timeout())
}

// twoAppliers is a process serving the FolderAppliers a and b of one namespace, each of its own folder and
// pruning, and apply, which has one of them apply a folder of ConfigMaps, all holding value, and returns the
// run's end and events.
func twoAppliers(t *testing.T, ns string) (*process, func(name, value string, takeOver bool,
	configMaps ...string) (protocol.Event, []protocol.Event)) {
	t.Helper()
	p := startProcess(t)
	for _, name := range []string{"a", "b"} {
		require.NoError(t, p.client.Create(context.Background(), &v1alpha3.FolderApplier{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: v1alpha3.FolderApplierSpec{
				Repository: testRepo, Branch: testBranch, Path: "apps/" + name, Prune: true,
			},
		}))
		p.reconcile(t, types.NamespacedName{Namespace: ns, Name: name})
	}
	runs := 0
	return p, func(name, value string, takeOver bool, configMaps ...string) (protocol.Event, []protocol.Event) {
		t.Helper()
		runs++
		key, err := protocol.NewKey()
		require.NoError(t, err)
		req := protocol.Request{
			Protocol: protocol.Version, ID: fmt.Sprintf("run-%d", runs), Repository: testRepo, Branch: testBranch,
			Commit: "c1", ExpectKey: key, TakeOver: takeOver, Files: map[string][]byte{},
		}
		for _, cm := range configMaps {
			req.Files["apps/"+name+"/"+cm+".yaml"] = fmt.Appendf(nil, "apiVersion: v1\nkind: ConfigMap\n"+
				"metadata:\n  name: %s\n  namespace: %s\ndata:\n  value: %s\n", cm, ns, value)
		}
		var events []protocol.Event
		var mu sync.Mutex
		end, err := p.host.Applier(types.NamespacedName{Namespace: ns, Name: name}).Run(context.Background(), req,
			func(ev protocol.Event) {
				mu.Lock()
				defer mu.Unlock()
				events = append(events, ev)
			})
		require.NoError(t, err)
		return end, events
	}
}

// An object belongs to the FolderApplier that applied it: another one whose folder holds it too fails before
// it writes anything, and names the owner. So neither overwrites the other, and a prune of one never deletes
// what the other applies.
func TestProcess_AnObjectOfAnotherFolderApplierIsRefused(t *testing.T) {
	ns := startAPIServer(t).namespace(t, "process-owner")
	p, apply := twoAppliers(t, ns)
	value := func(name string) string {
		var cm corev1.ConfigMap
		require.NoError(t, p.client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &cm))
		return cm.Data["value"] + " by " + cm.Annotations[protocol.OwnerAnnotation]
	}
	end, _ := apply("a", "a", false, "shared", "keeper")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	require.Equal(t, "a by "+ns+"/a", value("shared"))

	end, events := apply("b", "b", false, "shared", "keeper", "own")
	require.Equal(t, protocol.PhaseFailed, end.Phase)
	for _, name := range []string{"shared", "keeper"} {
		require.Contains(t, end.Reason, "v1/ConfigMap/"+ns+"/"+name+": applied by another: FolderApplier "+ns+"/a")
	}
	require.Empty(t, ofType(events, protocol.EventWrite), "nothing of the stage is written")
	require.Equal(t, "a by "+ns+"/a", value("shared"))

	// b never applied it: dropping it from b's folder deletes nothing of a's.
	end, events = apply("b", "b", false, "own")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	require.Empty(t, ofType(events, protocol.EventDelete))
	require.Equal(t, "a by "+ns+"/a", value("shared"))
}

// An object moves from one FolderApplier to another without being deleted: the new one takes it over, and
// the old one, whose folder drops it, leaves it.
func TestProcess_AFolderApplierTakesAnObjectOverWhenAsked(t *testing.T) {
	ctx := context.Background()
	ns := startAPIServer(t).namespace(t, "process-take-over")
	p, apply := twoAppliers(t, ns)
	get := func() corev1.ConfigMap {
		var cm corev1.ConfigMap
		require.NoError(t, p.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "moving"}, &cm))
		return cm
	}
	end, _ := apply("a", "a", false, "moving", "staying")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	before := get()

	end, _ = apply("b", "b", true, "moving")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	after := get()
	require.Equal(t, before.UID, after.UID, "the same object")
	require.Equal(t, "b", after.Data["value"])
	require.Equal(t, ns+"/b", after.Annotations[protocol.OwnerAnnotation])

	end, _ = apply("a", "a", false, "moving", "staying")
	require.Equal(t, protocol.PhaseFailed, end.Phase, "a does not take it back on its own")

	end, events := apply("a", "a", false, "staying")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	require.Empty(t, ofType(events, protocol.EventDelete))
	require.Equal(t, before.UID, get().UID)

	// b applies it now, so b prunes it.
	end, events = apply("b", "b", false, "another")
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	require.Len(t, ofType(events, protocol.EventDelete), 1)
}

// A FolderApplier deleted and created again under its name starts with nothing of the one before it: not the
// inventory of a run still going, nor of one whose end could not be stored.
func TestProcess_AFolderApplierCreatedAgainTakesNothingOver(t *testing.T) {
	ctx := context.Background()
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-again")
	key := p.folderApplier(t, ns)
	p.reconcile(t, key)
	before := p.host.Applier(key)
	p.reconcile(t, key)
	require.Same(t, before, p.host.Applier(key), "the same object keeps its applier")

	// Deleted and created again before the process reconciled either.
	da := p.get(t, key)
	require.NoError(t, p.client.Delete(ctx, &da))
	p.folderApplier(t, ns)
	ended := State{Operation: &protocol.Operation{ID: "run-1", Commit: "c1", Phase: protocol.PhaseSucceeded},
		Inventory: []InventoryEntry{{APIVersion: "v1", Kind: "ConfigMap", Namespace: ns, Name: "old", UID: "u"}}}
	before.saveEnd(ctx, ended)
	p.reconcile(t, key)
	require.NotSame(t, before, p.host.Applier(key))
	d, err := p.host.Applier(key).Describe(ctx)
	require.NoError(t, err)
	require.Nil(t, d.Operation)
	require.Empty(t, p.get(t, key).Status.Inventory)
}

// The store keeps a plan event's expected values and the inventory across a load.
func TestStatusStore_KeepsTheStateItSaves(t *testing.T) {
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-store")
	key := p.folderApplier(t, ns)
	store := StatusStore{Client: p.client, Key: key, UID: p.get(t, key).UID}
	ref := protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: ns, Name: "settings"}
	want := State{
		Inventory: []InventoryEntry{{APIVersion: "v1", Kind: "ConfigMap", Namespace: ns, Name: "settings", UID: "u1"}},
		Operation: &protocol.Operation{
			ID: "run-1", Commit: "c1", Mode: protocol.ModeApply, Phase: protocol.PhaseRunning,
		},
		Plan: []protocol.Event{{Event: protocol.EventPlan, Object: &ref, Action: protocol.ActionApply,
			ReadVersion: "10", Expect: map[string]string{"/f:data/f:color": `"green"`}}},
	}
	require.NoError(t, store.Save(context.Background(), want))
	got, err := store.Load(context.Background())
	require.NoError(t, err)
	require.Equal(t, want, got)
}
