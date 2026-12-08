// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

// The Go runtime collects garbage by heap growth, not by the container's memory limit: without a
// soft limit, a peak such as a branch worker building the dependency graph of a large repository
// can reach the limit and be killed while the memory it keeps would fit. The deployment passes the
// container's memory limit through the downward API, and the manager sets Go's soft limit below it.

const (
	// memoryLimitEnv names the container's memory limit in bytes.
	memoryLimitEnv = "GITOPS_REVERSER_MEMORY_LIMIT"
	// memoryLimitShare is the share of the container's limit the Go heap is kept under: the rest is
	// for what the runtime does not count, such as goroutine stacks and memory not yet returned.
	memoryLimitShare = 0.9
)

// memoryLimit is the soft memory limit the manager sets, in bytes, and why: 0 when it sets none,
// because GOMEMLIMIT already set one or no container limit is known.
func memoryLimit(getenv func(string) string) (int64, string) {
	if getenv("GOMEMLIMIT") != "" {
		return 0, "GOMEMLIMIT is set"
	}
	raw := strings.TrimSpace(getenv(memoryLimitEnv))
	if raw == "" {
		return 0, memoryLimitEnv + " is not set"
	}
	limit, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || limit <= 0 {
		return 0, memoryLimitEnv + " is not a number of bytes: " + raw
	}
	return int64(float64(limit) * memoryLimitShare), "90% of the container's memory limit"
}

// applyMemoryLimit sets Go's soft memory limit from the container's limit, and logs what it did.
func applyMemoryLimit() {
	limit, why := memoryLimit(os.Getenv)
	if limit > 0 {
		debug.SetMemoryLimit(limit)
	}
	setupLog.Info("Go memory limit", "bytes", debug.SetMemoryLimit(-1), "set", limit > 0, "reason", why)
}
