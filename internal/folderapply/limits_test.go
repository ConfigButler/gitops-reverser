// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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
	key, err := protocol.NewKey()
	require.NoError(t, err)
	return protocol.Request{
		Protocol: protocol.Version, ID: id, Repository: "https://git.example/team.git", Branch: "main", Commit: "c1",
		ExpectKey: key, Files: map[string][]byte{"apps/settings.yaml": []byte("apiVersion: v1\nkind: ConfigMap\n" +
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
	allowed, places := map[Verb]bool{VerbDescribe: false, VerbApply: false, VerbPlan: false}, 0
	s := NewServer(New(Config{Repository: testRepo, Branch: testBranch}, nil, nil, &MemoryStore{}))
	s.Authorize = func(_ *http.Request, verb Verb) bool {
		verbs = append(verbs, verb)
		return allowed[verb]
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
	body := bytes.NewReader([]byte(`{"mode":"apply"}`))
	require.Equal(t, http.StatusNotFound, post(body).Code)
	require.Equal(t, int64(body.Len()), body.Size(), "not a byte is read")
	require.Zero(t, places)
	require.Equal(t, []Verb{VerbApply, VerbPlan}, verbs)

	// One that may only plan is let in, and refused once its request says it is to apply.
	allowed[VerbPlan] = true
	require.Equal(t, http.StatusNotFound, post(bytes.NewReader([]byte(`{"mode":"apply"}`))).Code)
	require.Equal(t, 1, places)

	allowed[VerbApply] = true
	long := post(bytes.NewReader([]byte(`{"id":"` + strings.Repeat("x", protocol.MaxRequestBytes) + `"}`)))
	require.Equal(t, http.StatusBadRequest, long.Code)
	require.Contains(t, long.Body.String(), strconv.Itoa(protocol.MaxRequestBytes))
	require.Equal(t, http.StatusBadRequest, post(bytes.NewReader([]byte("no json"))).Code)
}

// stalledCaller is a caller that takes the first line of its report and then reads no more: a write to it blocks
// until its deadline.
type stalledCaller struct {
	*httptest.ResponseRecorder

	writes   int
	deadline time.Time
}

func (c *stalledCaller) SetWriteDeadline(at time.Time) error {
	c.deadline = at
	return nil
}

func (c *stalledCaller) Write(b []byte) (int, error) {
	c.writes++
	if c.writes == 1 {
		return c.ResponseRecorder.Write(b)
	}
	if c.deadline.IsZero() || time.Until(c.deadline) > time.Minute {
		return 0, errors.New("this write would block for ever")
	}
	return 0, os.ErrDeadlineExceeded
}

// A caller stops reading its report. Each event is written under a deadline, and after the first that misses
// it no more are: the run goes on to its end, and gives its place back.
func TestServer_ACallerThatStopsReadingDoesNotHoldTheRun(t *testing.T) {
	fx := newFixture(t, "stalled-caller", true)
	body, err := json.Marshal(fx.request(protocol.ModeApply, webFolder(fx.ns, 1, "alpha", "beta")))
	require.NoError(t, err)
	caller := &stalledCaller{ResponseRecorder: httptest.NewRecorder()}
	NewServer(fx.applier).ServeHTTP(caller, httptest.NewRequest(http.MethodPost, "/apply", bytes.NewReader(body)))
	require.Equal(t, 2, caller.writes, "the one it read, and the one it did not")
	require.False(t, caller.deadline.IsZero())
	require.Less(t, time.Until(caller.deadline), time.Minute)
	d, err := fx.applier.Describe(context.Background())
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseSucceeded, d.Operation.Phase)
	release, err := fx.applier.Reserve()
	require.NoError(t, err)
	release()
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

// The largest inventory and plan a run is let start with are ones the API server stores, beside the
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
	log := planLog{}
	for _, e := range st.Inventory {
		// At its worst: every object was taken over first.
		log.add(protocol.Event{Event: protocol.EventTake, Object: e.ref(), UID: e.UID, Version: "1234567890"})
		log.add(protocol.Event{Event: protocol.EventPlan, Object: e.ref(), Action: protocol.ActionApply,
			ReadVersion: "1234567890"})
	}
	st.Plan = log.events()
	store := StatusStore{Client: p.client, Key: key, UID: p.get(t, key).UID}
	require.NoError(t, store.Save(context.Background(), st))
	got, err := store.Load(context.Background())
	require.NoError(t, err)
	require.Equal(t, st, got)
}

// The plan stored holds an object once: its last plan, after the take that made the version it was read at.
func TestPlanLog_KeepsTheLastPlanOfEachObject(t *testing.T) {
	ref := &protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Name: "settings"}
	plan := func(action protocol.Action, version string) protocol.Event {
		return protocol.Event{Event: protocol.EventPlan, Object: ref, Action: action, ReadVersion: version}
	}
	took := protocol.Event{Event: protocol.EventTake, Object: ref, UID: "u", ReadVersion: "1", Version: "2"}
	log := planLog{}
	log.add(protocol.Event{Event: protocol.EventPlan, Action: protocol.ActionSkip, Reason: "names no object"})
	log.add(plan(protocol.ActionTake, "1"))
	log.add(took)
	require.Equal(t, []protocol.Event{plan(protocol.ActionTake, "1")}, log.events())
	log.add(plan(protocol.ActionApply, "2"))
	require.Equal(t, []protocol.Event{took, plan(protocol.ActionApply, "2")}, log.events())
	log.add(plan(protocol.ActionApply, "5"))
	require.Equal(t, []protocol.Event{plan(protocol.ActionApply, "5")}, log.events(), "written by somebody since")
	require.Equal(t, 4, log.changes)
}

// The runs are counted by FolderApplier, mode, phase and cause, one a restart interrupted included, and a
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
	da.Status.Operation = &v1alpha3.FolderApplierOperation{ID: "run-0", Commit: "c0", Mode: "apply", Phase: "Running"}
	require.NoError(t, p.client.Status().Update(ctx, &da))
	p.reconcile(t, key)

	p.call(t, http.MethodPost, key, "/apply", applyRequest(t, "run-1", ns))
	failing := applyRequest(t, "run-2", ns)
	failing.Files["apps/twice.yaml"] = failing.Files["apps/settings.yaml"]
	p.call(t, http.MethodPost, key, "/apply", failing)
	planning := applyRequest(t, "run-3", ns)
	planning.Mode = protocol.ModePlan
	p.call(t, http.MethodPost, key, "/apply", planning)

	series := func(mode, phase, cause string) string {
		return fmt.Sprintf(
			"folder_apply_runs_total{applier_name=\"web\",applier_namespace=%q,cause=%q,mode=%q,phase=%q} 1\n",
			ns,
			cause,
			mode,
			phase,
		)
	}
	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(
		"# HELP folder_apply_runs_total Runs that ended, by FolderApplier, mode, phase and the cause of one that did "+
			"not succeed.\n# TYPE folder_apply_runs_total counter\n"+
			series("apply", "Succeeded", "")+series("apply", "Failed", "BuildFailed")+
			series("apply", "Interrupted", "Interrupted")+series("plan", "Succeeded", "")), "folder_apply_runs_total"))
	require.Equal(t, 3, testutil.CollectAndCount(metrics.duration), "how long the interrupted one took is not known")

	_, err = NewMetrics(reg)
	require.Error(t, err)
	da = p.get(t, key)
	require.NoError(t, p.client.Delete(ctx, &da))
	p.reconcile(t, key)
	require.Zero(t, testutil.CollectAndCount(metrics.runs))
	require.Zero(t, testutil.CollectAndCount(metrics.duration))
}

// memoryChildEnv makes the test binary measure a folder-apply process's memory instead of testing
// (TestMain).
const memoryChildEnv = "FOLDERAPPLY_MEMORY_CHILD"

// As many of the largest requests as there are places, of the folder that takes the most memory to build, are
// read and built at once in the memory the chart gives the process. It is measured in a process of its own,
// whose resident memory is the one the kubelet counts.
func TestMemory_AsManyOfTheLargestRequestsAsThereArePlacesFitTheChartsLimit(t *testing.T) {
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
	child.Env = append(os.Environ(), memoryChildEnv+"=1", fmt.Sprintf("GOMEMLIMIT=%d", memory.Value()/5*4))
	out, err := child.CombinedOutput()
	require.NoError(t, err, string(out))
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	peak, err := strconv.ParseInt(lines[len(lines)-1], 10, 64)
	require.NoError(t, err, string(out))
	t.Logf("peak %d MiB of %d MiB", peak>>20, memory.Value()>>20)
	require.Less(t, peak, memory.Value())
}

// measureMemory reads and builds as many of the largest requests as there are places, and prints the peak of
// this process's resident memory in bytes.
func measureMemory() error {
	files, size := map[string][]byte{}, 0
	for i := 0; size < protocol.MaxRequestBytes/4*3/10*9; i++ {
		doc := denseDeployment(i)
		files[fmt.Sprintf("apps/deployment-%05d.yaml", i)] = doc
		size += len(doc)
	}
	want := len(files)
	body, err := json.Marshal(protocol.Request{Files: files})
	if err != nil {
		return err
	}
	errs := make(chan error, DefaultConcurrent)
	var built sync.WaitGroup
	built.Add(DefaultConcurrent)
	for range DefaultConcurrent {
		go func() {
			req, _, err := readRequest(
				http.MaxBytesReader(nil, readCloser{bytes.NewReader(body)}, protocol.MaxRequestBytes),
			)
			if err != nil {
				errs <- err
				return
			}
			objects, err := buildFolder(req.Files, "apps")
			built.Done()
			built.Wait() // a run holds its objects while the others build
			if err == nil && len(objects) != want {
				err = fmt.Errorf("built %d objects of %d", len(objects), want)
			}
			errs <- err
		}()
	}
	for range DefaultConcurrent {
		if err := <-errs; err != nil {
			return err
		}
	}
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, usage.Maxrss<<10) // Linux counts it in KiB
	return err
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

// denseDeployment is a manifest of many small values: what takes the most memory for its size.
func denseDeployment(i int) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web-%d\n  namespace: team-a\nspec:\n"+
		"  selector:\n    matchLabels: {app: web-%d}\n  template:\n    metadata:\n      labels: {app: web-%d}\n"+
		"    spec:\n      containers:\n", i, i, i)
	for c := range 8 {
		fmt.Fprintf(&b, "        - name: c%d\n          image: nginx:%d\n          env:\n", c, i)
		for e := range 10 {
			fmt.Fprintf(&b, "            - name: E%d\n              value: \"v%d\"\n", e, e)
		}
	}
	return b.Bytes()
}
