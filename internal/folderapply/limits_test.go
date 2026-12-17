// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// applyRequest is a request that applies one ConfigMap of ns, for a FolderApplier of p.folderApplier.
func applyRequest(t *testing.T, id, ns string) protocol.Request {
	t.Helper()
	return protocol.Request{
		Protocol: protocol.Version, ID: id, Repository: "https://git.example/team.git", Branch: "main", Commit: "c1",
		Path: "apps",
		Files: map[string][]byte{"apps/settings.yaml": []byte("apiVersion: v1\nkind: ConfigMap\n" +
			"metadata:\n  name: settings\n  namespace: " + ns + "\ndata:\n  run: " + id + "\n")},
	}
}

// post sends an apply request from a goroutine of its own, and returns the answer's status once its report has
// ended; 0 for none.
func (p *process) post(key types.NamespacedName, req protocol.Request) int {
	raw, err := json.Marshal(req)
	if err != nil {
		return 0
	}
	resp, err := http.Post(p.url+protocol.PathPrefix+key.Namespace+"/"+key.Name+"/apply", "application/json",
		bytes.NewReader(raw))
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// holdRun makes the next run of a wait once it recorded itself, until release.
func holdRun(a *Applier) (<-chan struct{}, func()) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.fault = func(stage string) error {
		if stage == "superset-stored" {
			once.Do(func() {
				close(started)
				<-release
			})
		}
		return nil
	}
	return started, func() { close(release) }
}

// With every place taken, a request for another FolderApplier is answered 429 and one for a FolderApplier
// that is applying 409; the running applies finish, and a place that is free again is given away.
func TestProcess_ARequestWithoutAPlaceIsRefusedAndTheRunningOnesFinish(t *testing.T) {
	p := startProcess(t)
	p.host.Concurrent = 2
	var keys []types.NamespacedName
	for i := range 3 {
		ns := startAPIServer(t).namespace(t, fmt.Sprintf("places-%d", i))
		key := p.folderApplier(t, ns)
		p.reconcile(t, key)
		keys = append(keys, key)
	}
	var releases []func()
	answers := make(chan int, 2)
	for _, key := range keys[:2] {
		started, release := holdRun(p.host.Applier(key))
		releases = append(releases, release)
		first := applyRequest(t, "first", key.Namespace)
		go func() {
			answers <- p.post(key, first)
		}()
		<-started
	}
	resp, body := p.call(t, http.MethodPost, keys[2], "/apply", applyRequest(t, "third", keys[2].Namespace))
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(body))
	resp, _ = p.call(t, http.MethodPost, keys[0], "/apply", applyRequest(t, "second", keys[0].Namespace))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	resp, _ = p.call(t, http.MethodGet, keys[2], "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "describe takes no place")

	for i, release := range releases {
		release()
		require.Equal(t, http.StatusOK, <-answers)
		require.Eventually(t, func() bool {
			resp, _ := p.call(t, http.MethodPost, keys[2], "/apply", applyRequest(t, fmt.Sprintf("again-%d", i),
				keys[2].Namespace))
			return resp.StatusCode == http.StatusOK
		}, testWait, testPoll)
	}
	for _, key := range keys {
		require.Equal(t, string(protocol.PhaseSucceeded), p.get(t, key).Status.Operation.Phase)
	}
}

// Only a caller RBAC lets in takes a place or has its request read, and one longer than the limit is refused
// with the limit named.
func TestServer_ReadsARequestOnlyForACallerThatMayAsk(t *testing.T) {
	var verbs []Verb
	allowed, places := false, 0
	s := NewServer(New(Config{Repository: testRepo, Branch: testBranch}, nil, nil, &MemoryStore{}))
	s.Authorize = func(_ *http.Request, verb Verb) bool {
		verbs = append(verbs, verb)
		return allowed
	}
	s.Place = func() (func(), bool) {
		places++
		return func() {}, true
	}
	post := func(body *bytes.Reader) *httptest.ResponseRecorder {
		answer := httptest.NewRecorder()
		s.ServeHTTP(answer, httptest.NewRequest(http.MethodPost, "/apply", body))
		return answer
	}
	body := bytes.NewReader([]byte(`{"id":"run-1"}`))
	require.Equal(t, http.StatusNotFound, post(body).Code)
	require.Equal(t, int64(body.Len()), body.Size(), "not a byte is read")
	require.Zero(t, places)
	require.Equal(t, []Verb{VerbApply}, verbs)

	allowed = true
	long := post(bytes.NewReader([]byte(`{"id":"` + strings.Repeat("x", protocol.MaxRequestBytes) + `"}`)))
	require.Equal(t, http.StatusBadRequest, long.Code)
	require.Contains(t, long.Body.String(), strconv.Itoa(protocol.MaxRequestBytes))
	require.Equal(t, http.StatusBadRequest, post(bytes.NewReader([]byte("no json"))).Code)

	// The files have a limit of their own, which is what a build may take.
	for _, field := range []string{"files", "before"} {
		large, err := json.Marshal(
			map[string]any{field: map[string][]byte{"a.yaml": make([]byte, protocol.MaxFileBytes+1)}},
		)
		require.NoError(t, err)
		answer := post(bytes.NewReader(large))
		require.Equal(t, http.StatusBadRequest, answer.Code, field)
		require.Contains(t, answer.Body.String(), strconv.Itoa(protocol.MaxFileBytes))
	}
}

// stalledCaller is a caller that reads the status and no more: while its answer is written, it looks whether the
// run still holds anything.
type stalledCaller struct {
	*httptest.ResponseRecorder

	onWrite func()
}

func (c *stalledCaller) Write([]byte) (int, error) {
	c.onWrite()
	return 0, os.ErrDeadlineExceeded
}

// A caller that does not read its answer holds neither the FolderApplier's turn nor a place.
func TestServer_ACallerThatStopsReadingHoldsNothing(t *testing.T) {
	fx := newFixture(t, "stalled-caller", true)
	body, err := json.Marshal(fx.request(webFolder(fx.ns, 1, "alpha", "beta")))
	require.NoError(t, err)
	places, free := 0, false
	server := NewServer(fx.applier)
	server.Place = func() (func(), bool) {
		places++
		return func() { places-- }, true
	}
	caller := &stalledCaller{ResponseRecorder: httptest.NewRecorder(), onWrite: func() {
		release, err := fx.applier.Reserve()
		require.NoError(t, err)
		release()
		free = places == 0
	}}
	server.ServeHTTP(caller, httptest.NewRequest(http.MethodPost, "/apply", bytes.NewReader(body)))
	require.True(t, free)
	d, err := fx.applier.Describe(context.Background())
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseSucceeded, d.Operation.Phase)
}

// slowBody is a request that stops arriving.
type slowBody struct{}

func (slowBody) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

// A request that takes too long to arrive is answered 408, which GitOps Reverser asks again after, and not the
// 400 of a request no retry helps.
func TestServer_ARequestThatStopsArrivingIsAnsweredATimeout(t *testing.T) {
	s := NewServer(New(Config{Repository: testRepo, Branch: testBranch}, nil, nil, &MemoryStore{}))
	answer := httptest.NewRecorder()
	s.ServeHTTP(answer, httptest.NewRequest(http.MethodPost, "/apply", slowBody{}))
	require.Equal(t, http.StatusRequestTimeout, answer.Code)
}

// A FolderApplier is deleted and created again under its name while a run of the old one is going. The new
// one does not write beside it: it answers 409 until that run has ended, and then applies.
func TestProcess_AFolderApplierCreatedAgainWaitsForTheRunBeforeIt(t *testing.T) {
	ctx := context.Background()
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-again-running")
	key := p.folderApplier(t, ns)
	p.reconcile(t, key)
	started, release := holdRun(p.host.Applier(key))
	ended, old := make(chan struct{}), applyRequest(t, "old", ns)
	go func() {
		defer close(ended)
		p.post(key, old)
	}()
	<-started
	da := p.get(t, key)
	require.NoError(t, p.client.Delete(ctx, &da))
	p.reconcile(t, key)
	p.folderApplier(t, ns)
	p.reconcile(t, key)
	resp, _ := p.call(t, http.MethodPost, key, "/apply", applyRequest(t, "new", ns))
	require.Equal(t, http.StatusConflict, resp.StatusCode)

	release()
	<-ended
	resp, _ = p.call(t, http.MethodPost, key, "/apply", applyRequest(t, "new", ns))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "new", p.get(t, key).Status.Operation.ID)
}

// The largest inventory a run is let start with is one the API server stores, beside the
// conditions and an operation that names objects of another.
func TestStatusStore_StoresTheLargestStateThatFits(t *testing.T) {
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "process-largest")
	key := p.folderApplier(t, ns)
	p.reconcile(t, key)
	entry := func(i int) InventoryEntry {
		return InventoryEntry{APIVersion: "v1", Kind: "ConfigMap", Namespace: ns, Name: fmt.Sprintf("%s-%04d",
			strings.Repeat("a-long-name", 4), i), UID: strings.Repeat("u", 36)}
	}
	st := State{Operation: &protocol.Operation{ID: "run-1", Commit: "c1", Phase: protocol.PhaseRunning}}
	for i := 0; fitsStatus(append(st.Inventory, entry(i))) == nil; i += 25 {
		for j := range 25 {
			st.Inventory = append(st.Inventory, entry(i+j))
		}
	}
	for fitsStatus(st.Inventory) != nil {
		st.Inventory = st.Inventory[:len(st.Inventory)-1]
	}
	require.Greater(t, len(st.Inventory), 2500)
	t.Logf("%d objects with names of %d characters", len(st.Inventory), len(st.Inventory[0].Name))
	store := StatusStore{Client: p.client, Key: key, UID: p.get(t, key).UID}
	require.NoError(t, store.Save(context.Background(), st))
	got, err := store.Load(context.Background())
	require.NoError(t, err)
	require.Equal(t, st, got)
}

// The runs are counted by FolderApplier, phase and cause, one a restart interrupted included, and a
// FolderApplier that is gone leaves no series.
func TestProcess_CountsItsRuns(t *testing.T) {
	ctx := context.Background()
	reg := prometheus.NewRegistry()
	metrics, err := NewMetrics(reg)
	require.NoError(t, err)
	p := startProcess(t)
	p.reconciler.Metrics = metrics
	ns := startAPIServer(t).namespace(t, "process-metrics")
	key := p.folderApplier(t, ns)
	da := p.get(t, key)
	da.Status.Operation = &v1alpha3.FolderApplierOperation{ID: "run-0", Commit: "c0", Phase: "Running"}
	require.NoError(t, p.client.Status().Update(ctx, &da))
	p.reconcile(t, key)

	p.call(t, http.MethodPost, key, "/apply", applyRequest(t, "run-1", ns))
	failing := applyRequest(t, "run-2", ns)
	failing.Files["apps/twice.yaml"] = failing.Files["apps/settings.yaml"]
	p.call(t, http.MethodPost, key, "/apply", failing)

	series := func(phase, cause string) string {
		return fmt.Sprintf("folder_apply_runs_total{applier_name=\"web\",applier_namespace=%q,cause=%q,phase=%q} 1\n",
			ns, cause, phase)
	}
	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(
		"# HELP folder_apply_runs_total Runs that ended, by FolderApplier, phase and the cause of one that did "+
			"not succeed.\n# TYPE folder_apply_runs_total counter\n"+
			series("Succeeded", "")+series("Failed", "BuildFailed")+series("Interrupted", "Interrupted")),
		"folder_apply_runs_total"))
	require.Equal(t, 2, testutil.CollectAndCount(metrics.duration), "how long the interrupted one took is not known")
	require.Equal(t, 1, testutil.CollectAndCount(metrics.objects))

	_, err = NewMetrics(reg)
	require.Error(t, err)
	da = p.get(t, key)
	require.NoError(t, p.client.Delete(ctx, &da))
	p.reconcile(t, key)
	require.Zero(t, testutil.CollectAndCount(metrics.runs))
	require.Zero(t, testutil.CollectAndCount(metrics.duration))
	require.Zero(t, testutil.CollectAndCount(metrics.objects))
}

// memoryChildEnv makes the test binary measure a folder-apply process's memory instead of testing
// (TestMain).
const memoryChildEnv = "FOLDERAPPLY_MEMORY_CHILD"

// As many of the largest requests as there are places, of the folder that takes the most memory to build, are
// applied at once in the memory the chart gives the process, over objects that are all in the cluster already. It is
// measured in a process of its own, whose resident memory is the one the kubelet counts.
func TestMemory_AsManyOfTheLargestRequestsAsThereArePlacesFitTheChartsLimit(t *testing.T) {
	for _, of := range []string{"folder", "push"} {
		t.Run(of, func(t *testing.T) { fitsTheChartsLimit(t, of) })
	}
}

func fitsTheChartsLimit(t *testing.T, of string) {
	t.Helper()
	raw, err := os.ReadFile("../../charts/gitops-reverser/values.yaml")
	require.NoError(t, err)
	var values struct {
		FolderApply struct {
			Concurrent int `json:"concurrent"`
			Resources  struct {
				Limits map[string]resource.Quantity `json:"limits"`
			} `json:"resources"`
		} `json:"folderApply"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))
	require.Equal(t, DefaultConcurrent, values.FolderApply.Concurrent)
	memory := values.FolderApply.Resources.Limits["memory"]

	child := exec.Command(os.Args[0])
	// What limitMemory of cmd/folder-apply sets.
	child.Env = append(os.Environ(), memoryChildEnv+"="+of, fmt.Sprintf("GOMEMLIMIT=%d", memory.Value()/5*4))
	out, err := child.CombinedOutput()
	require.NoError(t, err, string(out))
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	peak, err := strconv.ParseInt(lines[len(lines)-1], 10, 64)
	require.NoError(t, err, string(out))
	t.Logf("peak %d MiB of %d MiB", peak>>20, memory.Value()>>20)
	require.Less(t, peak, memory.Value())
}
