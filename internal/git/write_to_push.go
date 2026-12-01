// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// The start label of git_write_to_push_duration_seconds: what a change is measured from.
const (
	// writeStartAccepted is the API server's stage timestamp of the request a strong match linked.
	writeStartAccepted = "accepted"
	// writeStartWatched is when the watch stream took the event.
	writeStartWatched = "watched"
)

// recordWritesToPush observes, for every object the just-pushed commits changed, how long its write
// took to reach the remote (telemetry.GitWriteToPushDurationSeconds). It reads the pending writes as
// they stand after the push, as publishCommitsForPush does: a write a replay rebuilt to nothing, or
// refused, put nothing on the remote.
func (w *BranchWorker) recordWritesToPush(ctx context.Context, pendingWrites []PendingWrite) {
	if telemetry.GitWriteToPushDurationSeconds == nil {
		return
	}
	pushed := w.now()
	for _, pendingWrite := range pendingWrites {
		if !pendingWrite.createdCommit() || pendingWrite.replayRefusal != nil {
			continue
		}
		for i, event := range pendingWrite.Events {
			if len(pendingWrite.changedBy) == len(pendingWrite.Events) && !pendingWrite.changedBy[i] {
				continue
			}
			start, from := writeStart(event)
			if from == "" {
				continue
			}
			telemetry.GitWriteToPushDurationSeconds.Record(ctx, max(pushed.Sub(start), 0).Seconds(),
				metric.WithAttributes(
					attribute.String("gittarget_namespace", event.GitTargetNamespace),
					attribute.String("gittarget_name", event.GitTargetName),
					attribute.String("start", from),
				))
		}
	}
}

// writeStart is what an event's change is measured from, and its start label: the earliest stage
// timestamp among the requests a strong match linked to it, which is its object's first change in the
// window; or else when the watch stream took it. from is empty for an event no watch delivered.
func writeStart(event Event) (time.Time, string) {
	var accepted time.Time
	for _, record := range event.Requests {
		if record.Strength() != StrengthStrong || record.StageTimestamp == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, record.StageTimestamp)
		if err != nil {
			continue
		}
		if accepted.IsZero() || at.Before(accepted) {
			accepted = at
		}
	}
	if !accepted.IsZero() {
		return accepted, writeStartAccepted
	}
	if !event.WatchedAt.IsZero() {
		return event.WatchedAt, writeStartWatched
	}
	return time.Time{}, ""
}
