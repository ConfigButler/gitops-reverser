// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// The stages of commit_request_stage_duration_seconds, in order (telemetry.CommitRequestStageDurationSeconds).
const (
	stageClaim   = "claim"
	stageAttach  = "attach"
	stageWindow  = "window"
	stagePublish = "publish"
	stageReport  = "report"
)

// requestTimings holds, per request, when this process first saw it and first sent its attach, until
// its outcome is decided: commit_request_duration_seconds is measured from the first, and its claim
// stage ends at the second. The reconciler, or the source-cluster server, holds one for every core it
// builds, as it holds barrierNotes: a core is built per step, and the step that decides is rarely the
// one that first saw the request. It is in memory: a restart forgets it, and the request is then
// measured from the step after the restart. A nil one holds nothing.
type requestTimings struct {
	timings sync.Map // inFlightKey -> requestTiming
}

type requestTiming struct {
	uid types.UID
	// seen is when this process first took a step for the request.
	seen time.Time
	// sent is when its attach was first sent to a branch worker; zero until then.
	sent time.Time
}

// see records that a step for cr runs now, unless one for the same request ran before.
func (t *requestTimings) see(p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest) {
	if t == nil {
		return
	}
	key := noteKey(p, client.ObjectKeyFromObject(cr))
	if value, ok := t.timings.Load(key); ok {
		if timing, _ := value.(requestTiming); timing.uid == cr.UID {
			return
		}
	}
	t.timings.Store(key, requestTiming{uid: cr.UID, seen: time.Now()})
}

// sending records that cr's attach is sent now, unless it was sent before.
func (t *requestTimings) sending(p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest) {
	if t == nil {
		return
	}
	key := noteKey(p, client.ObjectKeyFromObject(cr))
	value, ok := t.timings.Load(key)
	if !ok {
		return
	}
	timing, _ := value.(requestTiming)
	if timing.uid != cr.UID || !timing.sent.IsZero() {
		return
	}
	timing.sent = time.Now()
	t.timings.CompareAndSwap(key, value, timing)
}

// take returns cr's timing and forgets it: its outcome is being decided.
func (t *requestTimings) take(p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest) (requestTiming, bool) {
	if t == nil {
		return requestTiming{}, false
	}
	key := noteKey(p, client.ObjectKeyFromObject(cr))
	value, ok := t.timings.Load(key)
	if !ok {
		return requestTiming{}, false
	}
	timing, _ := value.(requestTiming)
	if timing.uid != cr.UID {
		return requestTiming{}, false
	}
	t.timings.CompareAndDelete(key, value)
	return timing, true
}

// forget drops the timing of the request at key on path p, which is gone or finished.
func (t *requestTimings) forget(p commitRequestPath, key types.NamespacedName) {
	if t == nil {
		return
	}
	t.timings.Delete(noteKey(p, key))
}

// recordCommitRequestTiming observes how long cr took, from when it was first seen to its outcome
// decided now, and, for a committed save the worker reports the stages of, how long each stage took.
func (c *commitRequestCore) recordCommitRequestTiming(
	ctx context.Context, p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest, o commitRequestOutcome,
) {
	timing, ok := c.timings.take(p, cr)
	if !ok {
		return
	}
	now := time.Now()
	outcome := o.metricOutcome()
	if telemetry.CommitRequestDurationSeconds != nil {
		telemetry.CommitRequestDurationSeconds.Record(ctx, now.Sub(timing.seen).Seconds(),
			metric.WithAttributes(attribute.String("outcome", outcome)))
	}
	if outcome != crOutcomeCommitted || telemetry.CommitRequestStageDurationSeconds == nil {
		return
	}
	stages, ok := commitRequestStages(timing, o.result.Timing, now)
	if !ok {
		return
	}
	for _, stage := range stages {
		telemetry.CommitRequestStageDurationSeconds.Record(ctx, stage.took.Seconds(),
			metric.WithAttributes(attribute.String("stage", stage.name)))
	}
}

// requestStage is one stage of a committed save and how long it took.
type requestStage struct {
	name string
	took time.Duration
}

// commitRequestStages splits a committed save from when it was seen to decided into its stages. ok is
// false when a stage's end was not seen, or comes before its start: a request served across a
// restart, whose earlier stages another process saw.
func commitRequestStages(
	timing requestTiming, worker git.CommitRequestTiming, decided time.Time,
) ([]requestStage, bool) {
	marks := []time.Time{timing.seen, timing.sent, worker.AttachedAt, worker.ClosedAt, worker.ResolvedAt, decided}
	names := []string{stageClaim, stageAttach, stageWindow, stagePublish, stageReport}
	stages := make([]requestStage, 0, len(names))
	for i, name := range names {
		start, end := marks[i], marks[i+1]
		if start.IsZero() || end.IsZero() || end.Before(start) {
			return nil, false
		}
		stages = append(stages, requestStage{name: name, took: end.Sub(start)})
	}
	return stages, true
}
