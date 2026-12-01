// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// A change is measured from the API server's own time for the earliest request a strong match linked
// to it: its object's first change in the window. A weak match's time may be another request's.
func TestWriteStart_TheEarliestStronglyLinkedRequest(t *testing.T) {
	watched := time.Date(2026, 12, 1, 10, 0, 9, 0, time.UTC)
	event := Event{WatchedAt: watched, Requests: []ObservedRequest{
		{Match: MatchNameOnly, StageTimestamp: "2026-12-01T10:00:01.000000Z"},
		{Match: MatchUIDVersion, StageTimestamp: "2026-12-01T10:00:05.500000Z"},
		{Match: MatchUIDVersion, StageTimestamp: "2026-12-01T10:00:03.250000Z"},
	}}

	start, from := writeStart(event)
	assert.Equal(t, writeStartAccepted, from)
	assert.Equal(t, time.Date(2026, 12, 1, 10, 0, 3, 250_000_000, time.UTC), start)
}

// Without a strongly linked request, which is every change with attribution off, a change is
// measured from when the watch stream took it; a producer no watch fed records nothing.
func TestWriteStart_WatchedWithoutAStrongMatch(t *testing.T) {
	watched := time.Date(2026, 12, 1, 10, 0, 9, 0, time.UTC)
	start, from := writeStart(Event{WatchedAt: watched, Requests: []ObservedRequest{
		{Match: MatchNameOnly, StageTimestamp: "2026-12-01T10:00:01.000000Z"},
		{Match: MatchAbsent},
	}})
	assert.Equal(t, writeStartWatched, from)
	assert.Equal(t, watched, start)

	_, from = writeStart(Event{})
	assert.Empty(t, from, "a resync's event was never watched")
}

// An object edited twice in one window is measured from its first edit.
func TestOpenWindow_AReplacingEventKeepsTheFirstWatchedAt(t *testing.T) {
	first := configMapTargetEvent("twice", "alice", "team-a")
	first.WatchedAt = time.Now().Add(-time.Minute)
	second := first
	second.WatchedAt = time.Now()

	window := newOpenWindow(first, newContentWriter(types.SensitiveResourcePolicy{}))
	window.add(first)
	stored, _, replaced := window.add(second)

	require.True(t, replaced)
	assert.Equal(t, first.WatchedAt, stored.WatchedAt)
}

// A pushed commit records, for each object it changed, how long that change took to reach the remote.
func TestWriteToPush_RecordsEachPushedChange(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, "team-a", "team-a")
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	event := configMapTargetEvent("timed", "alice", "team-a")
	event.WatchedAt = time.Now().Add(-3 * time.Second)
	loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
	req := attachReq("alice", time.Hour)
	serviceAttach(loop, req)
	forceDue(loop)
	loop.pushPending()

	match := map[string]string{"gittarget_name": "team-a", "start": writeStartWatched}
	count, ok := telemetry.CollectHistogramCount(reader, "gitopsreverser_git_write_to_push_duration_seconds", match)
	require.True(t, ok)
	assert.Equal(t, uint64(1), count)
	sum, _ := telemetry.CollectHistogramSum(reader, "gitopsreverser_git_write_to_push_duration_seconds", match)
	assert.GreaterOrEqual(t, sum, 3.0)
}

// A committed save carries when the worker attached it, closed its window, and resolved it after the
// push, in that order: the controller splits the save's time into stages from them.
func TestSaveTiming_ACommittedSaveCarriesItsStagesInOrder(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, "team-a", "team-a")
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	loop.handleQueueItem(WorkItem{Request: &WriteRequest{
		Events: []Event{configMapTargetEvent("saved", "alice", "team-a")},
	}})
	req := attachReq("alice", time.Hour)
	serviceAttach(loop, req)
	forceDue(loop)
	loop.pushPending()

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.Equal(t, FinalizeCommitted, res.Outcome)
	timing := res.Timing
	require.False(t, timing.AttachedAt.IsZero())
	assert.False(t, timing.ClosedAt.Before(timing.AttachedAt), "the window closed after the attach")
	assert.False(t, timing.ResolvedAt.Before(timing.ClosedAt), "the push came after the window closed")
}
