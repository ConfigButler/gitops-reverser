// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// The spike's speed question (docs/future/direct-applier-plan.md, step 2): 75 ConfigMaps, every one
// changed, applied by Flux and by the direct applier on equal terms: the same client rate as
// kustomize-controller's defaults (50 requests a second, a burst of 300), the same apply concurrency
// (4), and the same end, every changed object seen in a watch.
//
// Flux is measured from the moment its Kustomization is changed, with its source already fetched,
// so the time GitOps Reverser spends today on the source, the artifact, resume and suspend is not
// counted against it. It runs only against a real cluster with Flux:
//
//	DIRECTAPPLY_SPEED_CONTEXT=k3d-gitops-reverser-test-e2e \
//	  go test ./internal/directapply -run TestSpeed -v -count=1
//
// The Flux source is this repository on GitHub, at DIRECTAPPLY_SPEED_BRANCH (default
// spike/direct-applier), path test/fixtures/direct-applier-speed.
func TestSpeed_SeventyFiveChangedConfigMaps_DirectAgainstFlux(t *testing.T) {
	kubeContext := os.Getenv("DIRECTAPPLY_SPEED_CONTEXT")
	if kubeContext == "" {
		t.Skip("set DIRECTAPPLY_SPEED_CONTEXT to a kubeconfig context of a cluster with Flux")
	}
	branch := os.Getenv("DIRECTAPPLY_SPEED_BRANCH")
	if branch == "" {
		branch = "spike/direct-applier"
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
	require.NoError(t, err)
	cfg.QPS, cfg.Burst = 50, 300
	sp := newSpeedCluster(t, cfg)
	const rounds = 5

	direct := sp.measureDirect(t, rounds)
	flux := sp.measureFlux(t, rounds, branch)

	t.Logf("75 changed ConfigMaps, %d rounds each, every object seen in a watch:", rounds)
	t.Logf("  direct applier: %s", summary(direct))
	t.Logf("  Flux:           %s", summary(flux))
}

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
	return &speedCluster{cfg: cfg, client: c, dynamic: dyn, stamp: fmt.Sprintf("%d", time.Now().Unix()%100000)}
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

func speedFiles(t *testing.T, ns, value string) map[string]string {
	t.Helper()
	cms, err := os.ReadFile("../../test/fixtures/direct-applier-speed/configmaps.yaml")
	require.NoError(t, err)
	return map[string]string{
		"apps/web/kustomization.yaml": fmt.Sprintf(
			"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: %s\nresources:\n  - configmaps.yaml\n",
			ns),
		"apps/web/configmaps.yaml": strings.ReplaceAll(string(cms), "${value}", value),
	}
}

func (s *speedCluster) measureDirect(t *testing.T, rounds int) []time.Duration {
	t.Helper()
	ns := s.namespace(t, "speed-direct")
	values := s.watchValues(t, ns)
	hc, err := rest.HTTPClientFor(s.cfg)
	require.NoError(t, err)
	mapper, err := apiutil.NewDynamicRESTMapper(s.cfg, hc)
	require.NoError(t, err)
	c, err := client.New(s.cfg, client.Options{HTTPClient: hc, Mapper: mapper})
	require.NoError(t, err)
	a := New(Config{Repository: testRepo, Branch: testBranch, Path: "apps/web"}, c, mapper, &MemoryStore{})

	var out []time.Duration
	for round := 0; round <= rounds; round++ {
		value := fmt.Sprintf("direct-%d", round)
		req := protocol.Request{
			Protocol: protocol.Version, ID: value, Repository: testRepo, Branch: testBranch, Commit: value,
			Files: map[string][]byte{},
		}
		for p, content := range speedFiles(t, ns, value) {
			req.Files[p] = []byte(content)
		}
		writes := 0
		start := time.Now()
		end, err := a.Run(context.Background(), req, func(ev protocol.Event) {
			if ev.Event == protocol.EventWrite {
				writes++
			}
		})
		require.NoError(t, err)
		require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
		answered := time.Since(start)
		values.await(t, value, 75)
		took := time.Since(start)
		require.Equal(t, 75, writes)
		t.Logf("direct round %d: answered %s, seen %s", round, answered.Round(time.Millisecond), took.Round(time.Millisecond))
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

func (s *speedCluster) measureFlux(t *testing.T, rounds int, branch string) []time.Duration {
	t.Helper()
	ctx := context.Background()
	ns := s.namespace(t, "speed-flux")
	values := s.watchValues(t, ns)
	_, err := s.dynamic.Resource(gitRepositoryGVR).Namespace(ns).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "speed", "namespace": ns},
		"spec": map[string]any{
			"url": "https://github.com/ConfigButler/gitops-reverser", "interval": "1h",
			"ref": map[string]any{"branch": branch},
		},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = s.dynamic.Resource(kustomizationGVR).Namespace(ns).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "speed", "namespace": ns},
		"spec": map[string]any{
			"interval": "1h", "path": "./test/fixtures/direct-applier-speed", "prune": false,
			"targetNamespace": ns, "sourceRef": map[string]any{"kind": "GitRepository", "name": "speed"},
			"postBuild": map[string]any{"substitute": map[string]any{"value": "flux-0"}},
		},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	values.await(t, "flux-0", 75)

	var out []time.Duration
	for round := 1; round <= rounds; round++ {
		value := fmt.Sprintf("flux-%d", round)
		patch := fmt.Sprintf(`{"spec":{"postBuild":{"substitute":{"value":%q}}}}`, value)
		start := time.Now()
		_, err := s.dynamic.Resource(kustomizationGVR).Namespace(ns).Patch(ctx, "speed", types.MergePatchType,
			[]byte(patch), metav1.PatchOptions{})
		require.NoError(t, err)
		values.await(t, value, 75)
		took := time.Since(start)
		t.Logf("flux round %d: seen %s", round, took.Round(time.Millisecond))
		out = append(out, took)
	}
	return out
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
