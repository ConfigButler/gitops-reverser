// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// The applier and the API server are rarely in one machine: each request pays the network's round
// trip. 75 ConfigMaps, every one changed, applied with kustomize-controller's client rate (50
// requests a second, a burst of 300) behind an added delay on every request. The time is from the
// request to the run's end, every write answered.
//
// It runs at 20ms by default; FOLDERAPPLY_LATENCIES (for example "5ms,20ms,50ms") sets others.
func TestLatency_LeanWritesSentSideBySideHideTheRoundTrip(t *testing.T) {
	latencies := []time.Duration{20 * time.Millisecond}
	if v := os.Getenv("FOLDERAPPLY_LATENCIES"); v != "" {
		latencies = nil
		for _, s := range strings.Split(v, ",") {
			d, err := time.ParseDuration(strings.TrimSpace(s))
			require.NoError(t, err)
			latencies = append(latencies, d)
		}
	}
	type way struct {
		name        string
		strategy    Strategy
		concurrency int
	}
	ways := []way{
		{"staged, 4 dry runs at once", StrategyStaged, 4},
		{"lean, one write at a time", StrategyLean, 1},
		{"lean, 4 writes at once", StrategyLean, 4},
		{"lean, 16 writes at once", StrategyLean, 16},
	}
	for _, latency := range latencies {
		t.Logf("75 changed ConfigMaps, %s added to every request:", latency)
		took := map[string]time.Duration{}
		for _, w := range ways {
			d, requests := applyUnderLatency(t, w.strategy, w.concurrency, latency)
			took[w.name] = d
			t.Logf("  %-28s %6d ms, %d requests", w.name, d.Milliseconds(), requests)
		}
		require.Less(t, took["lean, 4 writes at once"]*2, took["lean, one write at a time"],
			"four writes at once take under half the time of one at a time")
	}
}

// applyUnderLatency applies 75 ConfigMaps once to create them, then times one apply that changes
// every one, with latency added to each request of that apply.
func applyUnderLatency(t *testing.T, strategy Strategy, concurrency int, latency time.Duration) (time.Duration,
	int64) {
	t.Helper()
	ns := shared.namespace(t, "s-latency-"+string(strategy))
	files := func(value string) map[string][]byte {
		folder := sizedFolder(ns, 75, 16)
		folder["apps/web/configmaps.yaml"] = strings.ReplaceAll(folder["apps/web/configmaps.yaml"],
			strings.Repeat("x", 16), value)
		return toBytes(folder)
	}
	objects, err := buildFolder(files(strings.Repeat("a", 16)), "apps/web")
	require.NoError(t, err)
	for _, obj := range objects {
		applyAs(t, obj, DefaultFieldManager)
	}

	cfg := rest.CopyConfig(shared.config)
	cfg.QPS, cfg.Burst = 50, 300
	var requests atomic.Int64
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			time.Sleep(latency)
			return rt.RoundTrip(r)
		})
	}
	hc, err := rest.HTTPClientFor(cfg)
	require.NoError(t, err)
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, hc)
	require.NoError(t, err)
	c, err := client.New(cfg, client.Options{HTTPClient: hc, Mapper: mapper})
	require.NoError(t, err)
	// Discovery is once per process, not per apply.
	_, err = mapper.RESTMapping(objects[0].GroupVersionKind().GroupKind(), "v1")
	require.NoError(t, err)

	a := New(Config{Owner: "test/web", Repository: testRepo, Branch: testBranch, Path: "apps/web", Strategy: strategy,
		Concurrency: concurrency}, c, mapper, &MemoryStore{})
	key, err := protocol.NewKey()
	require.NoError(t, err)
	req := protocol.Request{Protocol: protocol.Version, ID: "latency", Repository: testRepo, Branch: testBranch,
		Commit: "c1", Mode: protocol.ModeApply, ExpectKey: key, Files: files(strings.Repeat("b", 16))}

	requests.Store(0)
	start := time.Now()
	end, err := a.Run(context.Background(), req, func(protocol.Event) {})
	took := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseSucceeded, end.Phase, end.Reason)
	return took, requests.Load()
}
