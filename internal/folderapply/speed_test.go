// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// How fast an apply is (docs/future/folder-apply-plan.md, "Speed"): 75 ConfigMaps, every one
// changed and then a single one, applied by Flux and by folder-apply on equal terms: the same client rate as
// kustomize-controller's defaults (50 requests a second, a burst of 300), the same apply concurrency
// (4), and the same end, every changed object seen in a watch.
//
// Flux is measured from the moment its Kustomization is changed, with its source already fetched,
// so the time GitOps Reverser spends today on the source, the artifact, resume and suspend is not
// counted against it. It runs only against a real cluster with Flux:
//
//	FOLDERAPPLY_SPEED_CONTEXT=k3d-gitops-reverser-test-e2e \
//	  go test ./internal/folderapply -run TestSpeed -v -count=1
//
// The Flux source is this repository on GitHub, at FOLDERAPPLY_SPEED_BRANCH (default
// main), path test/fixtures/folder-apply-speed.
func TestSpeed_SeventyFiveConfigMaps_FolderApplyAgainstFlux(t *testing.T) {
	kubeContext := os.Getenv("FOLDERAPPLY_SPEED_CONTEXT")
	if kubeContext == "" {
		t.Skip("set FOLDERAPPLY_SPEED_CONTEXT to a kubeconfig context of a cluster with Flux")
	}
	branch := os.Getenv("FOLDERAPPLY_SPEED_BRANCH")
	if branch == "" {
		branch = "main"
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
	require.NoError(t, err)
	cfg.QPS, cfg.Burst = 50, 300
	sp := newSpeedCluster(t, cfg)
	const rounds = 5

	for _, changed := range []int{speedObjects, 1} {
		own := sp.measureFolderApply(t, rounds, changed)
		flux := sp.measureFlux(t, rounds, changed, branch)

		t.Logf("%d of 75 ConfigMaps changed, %d rounds each, every changed object seen in a watch:", changed, rounds)
		t.Logf("  folder-apply: %s", summary(own))
		t.Logf("  Flux:         %s", summary(flux))
	}
}

// speedObjects is how many ConfigMaps the fixture has.
const speedObjects = 75

// speedIdle is the pause between two rounds: long enough for a client at 50 requests a second to
// refill a burst of 300.
const speedIdle = 6 * time.Second

type speedCluster struct {
	cfg     *rest.Config
	client  client.Client
	dynamic dynamic.Interface
	stamp   string
}

func newSpeedCluster(t *testing.T, cfg *rest.Config) *speedCluster {
	t.Helper()
	c, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	return &speedCluster{cfg: cfg, client: c, dynamic: dyn, stamp: strconv.FormatInt(time.Now().Unix()%100000, 10)}
}

func (s *speedCluster) namespace(t *testing.T, prefix string) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-" + s.stamp}}
	require.NoError(t, s.client.Create(context.Background(), ns))
	t.Cleanup(func() { _ = s.client.Delete(context.Background(), ns) })
	return ns.Name
}

// seen counts, per value, the ConfigMaps of a namespace a watch delivered carrying it.
type seen struct {
	mu      sync.Mutex
	byValue map[string]map[string]bool
	changed chan struct{}
}

func (s *speedCluster) watchValues(t *testing.T, ns string) *seen {
	t.Helper()
	out := &seen{byValue: map[string]map[string]bool{}, changed: make(chan struct{}, 1)}
	ctx := context.Background()
	list, err := s.dynamic.Resource(configMapsGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	w, err := s.dynamic.Resource(configMapsGVR).Namespace(ns).Watch(ctx, metav1.ListOptions{
		ResourceVersion: list.GetResourceVersion(),
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	go func() {
		for ev := range w.ResultChan() {
			u, ok := ev.Object.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			value, _, _ := unstructured.NestedString(u.Object, "data", "value")
			out.mu.Lock()
			if out.byValue[value] == nil {
				out.byValue[value] = map[string]bool{}
			}
			out.byValue[value][u.GetName()] = true
			out.mu.Unlock()
			select {
			case out.changed <- struct{}{}:
			default:
			}
		}
	}()
	return out
}

func (s *seen) await(t *testing.T, value string, n int) {
	t.Helper()
	deadline := time.After(3 * time.Minute)
	for {
		s.mu.Lock()
		got := len(s.byValue[value])
		s.mu.Unlock()
		if got >= n {
			return
		}
		select {
		case <-s.changed:
		case <-deadline:
			t.Fatalf("saw %d of %d ConfigMaps at %q", got, n, value)
		}
	}
}

// speedFiles is the fixture with value in the first changed ConfigMaps, and the same in every round in the others.
func speedFiles(t *testing.T, ns, value string, changed int) map[string]string {
	t.Helper()
	cms, err := os.ReadFile("../../test/fixtures/folder-apply-speed/configmaps.yaml")
	require.NoError(t, err)
	kustomization := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
		"namespace: " + ns + "\nresources:\n  - configmaps.yaml\n"
	return map[string]string{
		"apps/web/kustomization.yaml": kustomization,
		"apps/web/configmaps.yaml": strings.ReplaceAll(
			strings.Replace(string(cms), "${value}", value, changed),
			"${value}",
			"same",
		),
	}
}

func (s *speedCluster) measureFolderApply(t *testing.T, rounds, changed int) []time.Duration {
	t.Helper()
	ns := s.namespace(t, fmt.Sprintf("speed-folder-apply-%d", changed))
	values := s.watchValues(t, ns)
	cfg := rest.CopyConfig(s.cfg)
	var requests atomic.Int64
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			return rt.RoundTrip(r)
		})
	}
	hc, err := rest.HTTPClientFor(cfg)
	require.NoError(t, err)
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, hc)
	require.NoError(t, err)
	c, err := client.New(cfg, client.Options{HTTPClient: hc, Mapper: mapper})
	require.NoError(t, err)
	a := New(
		Config{Owner: "test/web", Repository: testRepo, Branch: testBranch, Path: "apps/web"},
		c,
		mapper,
		&MemoryStore{},
	)

	var out []time.Duration
	for round := 0; round <= rounds; round++ {
		value := fmt.Sprintf("folder-apply-%d", round)
		if round > 0 {
			// Idle, as between two real applies: a client's burst refills at its rate.
			time.Sleep(speedIdle)
		}
		req := protocol.Request{
			Protocol: protocol.Version, ID: value, Repository: testRepo, Branch: testBranch, Commit: value,
			Path: "apps/web", Files: map[string][]byte{},
		}
		for p, content := range speedFiles(t, ns, value, changed) {
			req.Files[p] = []byte(content)
		}
		before := requests.Load()
		server := s.configMapRequests(t)
		start := time.Now()
		run, err := a.Run(context.Background(), req, nil)
		require.NoError(t, err)
		require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
		answered := time.Since(start)
		values.await(t, value, changed)
		took := time.Since(start)
		if round > 0 {
			require.Len(t, run.Written, changed)
		}
		t.Logf("folder-apply round %d: answered %s, seen %s, %d requests (%s)", round,
			answered.Round(time.Millisecond), took.Round(time.Millisecond), requests.Load()-before,
			delta(server, s.configMapRequests(t)))
		if round > 0 { // round 0 creates
			out = append(out, took)
		}
	}
	return out
}

var (
	gitRepositoryGVR = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1",
		Resource: "gitrepositories"}
	kustomizationGVR = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1",
		Resource: "kustomizations"}
)

func (s *speedCluster) measureFlux(t *testing.T, rounds, changed int, branch string) []time.Duration {
	t.Helper()
	ctx := context.Background()
	ns := s.namespace(t, fmt.Sprintf("speed-flux-%d", changed))
	values := s.watchValues(t, ns)
	_, err := s.dynamic.Resource(gitRepositoryGVR).
		Namespace(ns).
		Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
			"metadata": map[string]any{"name": "speed", "namespace": ns},
			"spec": map[string]any{
				"url": "https://github.com/ConfigButler/gitops-reverser", "interval": "1h",
				"ref": map[string]any{"branch": branch},
			},
		}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = s.dynamic.Resource(kustomizationGVR).
		Namespace(ns).
		Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
			"metadata": map[string]any{"name": "speed", "namespace": ns},
			"spec": map[string]any{
				"interval": "1h", "path": "./test/fixtures/folder-apply-speed", "prune": false,
				"targetNamespace": ns, "sourceRef": map[string]any{"kind": "GitRepository", "name": "speed"},
				"postBuild": map[string]any{"substitute": map[string]any{"value": "flux-0"}},
			},
		}}, metav1.CreateOptions{})
	require.NoError(t, err)
	values.await(t, "flux-0", 75)

	var out []time.Duration
	for round := 1; round <= rounds; round++ {
		if round > 1 {
			time.Sleep(speedIdle)
		}
		value := fmt.Sprintf("flux-%d", round)
		patch := fmt.Sprintf(`{"spec":{"postBuild":{"substitute":{"value":%q}}}}`, value)
		if changed == 1 {
			patch = fmt.Sprintf(`{"spec":{"patches":[{"target":{"kind":"ConfigMap","name":"speed-00"},"patch":%q}]}}`,
				fmt.Sprintf(`[{"op":"replace","path":"/data/value","value":%q}]`, value))
		}
		server := s.configMapRequests(t)
		start := time.Now()
		_, err := s.dynamic.Resource(kustomizationGVR).Namespace(ns).Patch(ctx, "speed", types.MergePatchType,
			[]byte(patch), metav1.PatchOptions{})
		require.NoError(t, err)
		values.await(t, value, changed)
		took := time.Since(start)
		time.Sleep(time.Second) // let the reconcile finish its last requests
		t.Logf(
			"flux round %d: seen %s (%s)",
			round,
			took.Round(time.Millisecond),
			delta(server, s.configMapRequests(t)),
		)
		out = append(out, took)
	}
	return out
}

// configMapRequests sums the API server's own count of requests on ConfigMaps, by verb and dry
// run: it counts every client, so it is read around a round with nothing else writing ConfigMaps.
func (s *speedCluster) configMapRequests(t *testing.T) map[string]int {
	t.Helper()
	cs, err := kubernetes.NewForConfig(s.cfg)
	require.NoError(t, err)
	raw, err := cs.Discovery().RESTClient().Get().AbsPath("/metrics").DoRaw(context.Background())
	require.NoError(t, err)
	out := map[string]int{}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "apiserver_request_total{") || !strings.Contains(line, `resource="configmaps"`) ||
			!strings.Contains(line, `scope="resource"`) {
			continue
		}
		verb := between(line, `verb="`, `"`)
		if between(line, `dry_run="`, `"`) != "" {
			verb += " (dry run)"
		}
		n, _ := strconv.ParseFloat(line[strings.LastIndexByte(line, ' ')+1:], 64)
		out[verb] += int(n)
	}
	return out
}

func between(s, open, closing string) string {
	i := strings.Index(s, open)
	if i < 0 {
		return ""
	}
	rest := s[i+len(open):]
	if j := strings.Index(rest, closing); j >= 0 {
		return rest[:j]
	}
	return rest
}

func delta(before, after map[string]int) string {
	var parts []string
	for verb, n := range after {
		if d := n - before[verb]; d > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", verb, d))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

func summary(ds []time.Duration) string {
	if len(ds) == 0 {
		return "no rounds"
	}
	sorted := append([]time.Duration(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var total time.Duration
	for _, d := range ds {
		total += d
	}
	return fmt.Sprintf("median %s, min %s, max %s, mean %s", sorted[len(sorted)/2].Round(time.Millisecond),
		sorted[0].Round(time.Millisecond), sorted[len(sorted)-1].Round(time.Millisecond),
		(total / time.Duration(len(ds))).Round(time.Millisecond))
}
