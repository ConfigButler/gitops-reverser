// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr/funcr"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// writesDropped reads git_writes_dropped_total for one reason.
func writesDropped(t *testing.T, reader *sdkmetric.ManualReader, reason string) int64 {
	t.Helper()
	got, _ := telemetry.CollectInt64Sum(reader, "gitopsreverser_git_writes_dropped_total",
		map[string]string{"reason": reason})
	return got
}

// infoLines collects the worker's Info-level log lines.
type infoLines struct {
	mu    sync.Mutex
	lines []string
}

func captureInfo(w *BranchWorker) *infoLines {
	captured := &infoLines{}
	w.Log = funcr.New(func(prefix, args string) {
		captured.mu.Lock()
		defer captured.mu.Unlock()
		captured.lines = append(captured.lines, prefix+" "+args)
	}, funcr.Options{Verbosity: 0})
	return captured
}

func (c *infoLines) matching(substring string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, line := range c.lines {
		if strings.Contains(line, substring) {
			out = append(out, line)
		}
	}
	return out
}
