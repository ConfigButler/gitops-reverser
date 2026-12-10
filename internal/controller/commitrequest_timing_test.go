// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

func timedRequest(uid string) *configbutleraiv1alpha3.CommitRequest {
	return &configbutleraiv1alpha3.CommitRequest{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team-a", Name: "save", UID: types.UID(uid),
	}}
}

// A request is measured from the first step that saw it: later steps, and a second send of its
// attach, move nothing. A newer request of the same name starts afresh.
func TestRequestTimings_TheFirstSightAndTheFirstSendStick(t *testing.T) {
	var timings requestTimings
	p := commitRequestPath{}
	cr := timedRequest("uid-1")

	timings.see(p, cr)
	first, _ := timings.timings.Load(noteKey(p, types.NamespacedName{Namespace: "team-a", Name: "save"}))
	time.Sleep(time.Millisecond)
	timings.see(p, cr)
	timings.sending(p, cr)
	timings.sending(p, cr)

	timing, ok := timings.take(p, cr)
	require.True(t, ok)
	assert.Equal(t, first.(requestTiming).seen, timing.seen)
	assert.False(t, timing.sent.IsZero())
	_, ok = timings.take(p, cr)
	assert.False(t, ok, "a decided request is forgotten")

	timings.see(p, cr)
	newer := timedRequest("uid-2")
	timings.see(p, newer)
	_, ok = timings.take(p, cr)
	assert.False(t, ok, "the newer request of the same name replaced it")
}

// A committed save splits into five stages that add up to its whole time.
func TestCommitRequestStages_AddUpToTheWhole(t *testing.T) {
	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	timing := requestTiming{seen: seen, sent: seen.Add(1500 * time.Millisecond)}
	worker := git.CommitRequestTiming{
		AttachedAt: seen.Add(1600 * time.Millisecond),
		ClosedAt:   seen.Add(3600 * time.Millisecond),
		ResolvedAt: seen.Add(4 * time.Second),
	}
	decided := seen.Add(5 * time.Second)

	stages, ok := commitRequestStages(timing, worker, decided)
	require.True(t, ok)
	var total time.Duration
	names := make([]string, 0, len(stages))
	for _, stage := range stages {
		total += stage.took
		names = append(names, stage.name)
	}
	assert.Equal(t, []string{stageClaim, stageAttach, stageWindow, stagePublish, stageReport}, names)
	assert.Equal(t, 1500*time.Millisecond, stages[0].took)
	assert.Equal(t, 2*time.Second, stages[2].took)
	assert.Equal(t, decided.Sub(seen), total)
}

// A stage this process did not see whole splits nothing: an attach never sent from here (a restart in
// between), or a worker mark before the controller's.
func TestCommitRequestStages_AStageNotSeenWholeSplitsNothing(t *testing.T) {
	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	worker := git.CommitRequestTiming{
		AttachedAt: seen.Add(time.Second), ClosedAt: seen.Add(2 * time.Second), ResolvedAt: seen.Add(3 * time.Second),
	}
	_, ok := commitRequestStages(requestTiming{seen: seen}, worker, seen.Add(4*time.Second))
	assert.False(t, ok, "the attach was never sent from this process")

	late := requestTiming{seen: seen, sent: seen.Add(1500 * time.Millisecond)}
	_, ok = commitRequestStages(late, git.CommitRequestTiming{
		AttachedAt: seen.Add(time.Second), ClosedAt: seen.Add(2 * time.Second), ResolvedAt: seen.Add(3 * time.Second),
	}, seen.Add(4*time.Second))
	assert.False(t, ok, "attached before it was sent: another process saw the start")
}

// The whole time is recorded for every outcome; the stages only for a committed save.
func TestRecordCommitRequestTiming_StagesOnlyForACommittedSave(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	c := &commitRequestCore{timings: &requestTimings{}}
	p := commitRequestPath{}

	committed := timedRequest("uid-committed")
	c.timings.see(p, committed)
	c.timings.sending(p, committed)
	now := time.Now()
	c.recordCommitRequestTiming(context.Background(), p, committed, commitRequestOutcome{result: git.FinalizeResult{
		Outcome: git.FinalizeCommitted,
		Timing:  git.CommitRequestTiming{AttachedAt: now, ClosedAt: now, ResolvedAt: now},
	}})

	refused := timedRequest("uid-refused")
	refused.Name = "refused"
	c.timings.see(p, refused)
	c.recordCommitRequestTiming(context.Background(), p, refused, commitRequestOutcome{authorUnresolved: true})

	for outcome, want := range map[string]uint64{crOutcomeCommitted: 1, crOutcomeAuthorUnresolved: 1} {
		count, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_commit_request_duration_seconds",
			map[string]string{"outcome": outcome})
		assert.Equal(t, want, count, outcome)
	}
	for _, stage := range []string{stageClaim, stageAttach, stageWindow, stagePublish, stageReport} {
		count, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_commit_request_stage_duration_seconds",
			map[string]string{"stage": stage})
		assert.Equal(t, uint64(1), count, stage)
	}
}

// A request is timed once its outcome is written. A step whose status write failed records nothing,
// and the step that writes it is measured from when the request was first seen, not from its retry.
func TestRecordCommitRequestTiming_AFailedStatusWriteRecordsNothing(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	var down atomic.Bool
	down.Store(true)
	fns := interceptor.Funcs{
		SubResourceUpdate: func(
			ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption,
		) error {
			if down.Load() {
				return apierrors.NewInternalError(errors.New("status write is down"))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
	c := newCommitRequestClient(t, &fns, withInProgress(newCommitRequest("save-timed")))
	f := &fakeFinalizer{
		result:   git.FinalizeResult{Outcome: git.FinalizeCommitted, LastCommit: madeCommit("abc"), Branch: "main"},
		resolved: true,
	}
	r := &CommitRequestReconciler{Client: c, APIReader: c, Finalizer: f}
	request := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "save-timed"}}

	_, err = r.Reconcile(context.Background(), request)
	require.Error(t, err)
	count, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_commit_request_duration_seconds", nil)
	assert.Zero(t, count, "the outcome is not written yet")

	const retryAfter = 50 * time.Millisecond
	time.Sleep(retryAfter)
	down.Store(false)
	_, err = r.Reconcile(context.Background(), request)
	require.NoError(t, err)
	count, _ = telemetry.CollectHistogramCount(reader, "gitopsreverser_commit_request_duration_seconds", nil)
	assert.Equal(t, uint64(1), count)
	sum, _ := telemetry.CollectHistogramSum(reader, "gitopsreverser_commit_request_duration_seconds", nil)
	assert.GreaterOrEqual(t, sum, retryAfter.Seconds(), "measured from the first step, not the retry")
}

// A barrier records how long it held its request, by how it ended; a skipped one records nothing.
func TestRecordSaveBarrier_ByOutcome(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	start := time.Now().Add(-250 * time.Millisecond)
	recordSaveBarrier(context.Background(), barrierWaited, start)
	recordSaveBarrier(context.Background(), barrierTimedOut, start)
	recordSaveBarrier(context.Background(), barrierSkipped, start)

	for _, outcome := range []string{"waited", "timed_out"} {
		count, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_commit_request_barrier_duration_seconds",
			map[string]string{"outcome": outcome})
		assert.Equal(t, uint64(1), count, outcome)
	}
	total, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_commit_request_barrier_duration_seconds", nil)
	assert.Equal(t, uint64(2), total)
	sum, _ := telemetry.CollectHistogramSum(reader, "gitopsreverser_commit_request_barrier_duration_seconds",
		map[string]string{"outcome": "waited"})
	assert.GreaterOrEqual(t, sum, 0.25)
}
