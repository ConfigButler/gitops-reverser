// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// The reason label of git_writes_dropped_total.
const (
	// writeDropNamespaceNotWatched is an edit of a namespace the GitTarget's WatchRules stopped watching
	// while it waited in a window (leaveOutUnwatchedNamespaces).
	writeDropNamespaceNotWatched = "namespace_not_watched"
)

// recordWriteDropped counts one live write left out of Git.
func (l *branchWorkerEventLoop) recordWriteDropped(reason string) {
	if telemetry.GitWritesDroppedTotal == nil {
		return
	}
	ctx := l.w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	telemetry.GitWritesDroppedTotal.Add(ctx, 1, metric.WithAttributes(
		l.w.gitBranchAttrs(attribute.String("reason", reason))...))
}
