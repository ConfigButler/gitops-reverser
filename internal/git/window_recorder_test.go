// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// recordingRecorder keeps every window update it is handed.
type recordingRecorder struct {
	mu      sync.Mutex
	updates []WindowUpdate
}

func (r *recordingRecorder) RecordWindow(update WindowUpdate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, update)
}

// names are the windows recorded, in the order they opened.
func (r *recordingRecorder) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var names []string
	for _, u := range r.updates {
		if u.Kind == WindowOpened {
			names = append(names, u.Name)
		}
	}
	return names
}

// of are the updates of the window name, in order.
func (r *recordingRecorder) of(name string) []WindowUpdate {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []WindowUpdate
	for _, u := range r.updates {
		if u.Name == name {
			out = append(out, u)
		}
	}
	return out
}

// kinds are the kinds of the updates of the window name, in order.
func (r *recordingRecorder) kinds(name string) []WindowUpdateKind {
	var kinds []WindowUpdateKind
	for _, u := range r.of(name) {
		kinds = append(kinds, u.Kind)
	}
	return kinds
}

// ended is the outcome updates of the window name.
func (r *recordingRecorder) ended(name string) []WindowUpdate {
	var out []WindowUpdate
	for _, u := range r.of(name) {
		if u.Kind == WindowEnded {
			out = append(out, u)
		}
	}
	return out
}

// newRecordedLoop is a worker serving GitTarget team-a, its loop, and the recorder it hands windows
// to.
func newRecordedLoop(t *testing.T) (*BranchWorker, *branchWorkerEventLoop, *recordingRecorder) {
	t.Helper()
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, "team-a", "team-a")
	// The fake API server draws no UIDs: give the GitTarget one, which its windows carry.
	target, err := worker.getGitTarget(worker.ctx, "team-a", "default")
	require.NoError(t, err)
	target.UID = "team-a-uid"
	require.NoError(t, worker.Client.Update(worker.ctx, target))
	recorder := &recordingRecorder{}
	worker.windowRecorder = recorder
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	t.Cleanup(loop.stopTimers)
	return worker, loop, recorder
}

func checkoutHead(t *testing.T, worker *BranchWorker) string {
	t.Helper()
	repo, err := gogit.PlainOpen(worker.repoPath())
	require.NoError(t, err)
	ref, err := repo.Reference(plumbing.NewBranchReferenceName("main"), true)
	require.NoError(t, err)
	return ref.Hash().String()
}

// A window that commits is recorded from its opening write to its pushed commit: opened, each write
// that joined, its close and reason, and its outcome with the commit and the version it holds of
// each object.
func TestWindowRecorder_ACommittedWindowIsRecordedFromOpenToPush(t *testing.T) {
	worker, loop, recorder := newRecordedLoop(t)

	writeTo(loop, "first")
	writeTo(loop, "second")
	window := loop.windows.only()
	require.NotNil(t, window)
	assert.True(t, strings.HasPrefix(window.name, "team-a-"), "named after its GitTarget: %s", window.name)

	loop.finalizeOpenWindowWithReason(windowFinalizeReasonIdleTimeout)
	loop.pushPending()

	require.Equal(t, []string{window.name}, recorder.names())
	assert.Equal(t, []WindowUpdateKind{WindowOpened, WindowWrite, WindowClosed, WindowEnded},
		recorder.kinds(window.name))
	updates := recorder.of(window.name)

	opened := updates[0]
	assert.NotEmpty(t, opened.ID, "a window carries an ID drawn when it opened")
	for _, u := range updates {
		assert.Equal(t, opened.ID, u.ID, "every update of the window carries its ID, %s too", u.Kind)
	}
	assert.Equal(t, "default", opened.Namespace)
	assert.Equal(t, "team-a", opened.GitTarget)
	target, err := worker.getGitTarget(worker.ctx, "team-a", "default")
	require.NoError(t, err)
	assert.Equal(t, "team-a-uid", string(target.UID))
	assert.Equal(
		t,
		string(target.UID),
		opened.GitTargetUID,
		"a window carries the UID of the GitTarget it opened under",
	)
	assert.Equal(t, "main", opened.Branch)
	assert.Equal(t, "alice", opened.Author)
	require.NotNil(t, opened.Write)
	assert.Equal(t, "first", opened.Write.Key.Name)
	assert.Equal(t, "configmaps", opened.Write.Key.Resource)
	require.NotNil(t, opened.Timers)
	assert.Equal(t, configv1alpha3.CommitWindowTimerSourceDefault, opened.Timers.IdleSource,
		"the GitTarget declares no window, so the default is in force")
	assert.Equal(t, time.Hour, opened.Timers.Idle)
	assert.False(t, opened.Timers.ClosesAt.IsZero())

	assert.Equal(t, "second", updates[1].Write.Key.Name)
	assert.Equal(t, configv1alpha3.CommitWindowCloseIdleTimeout, updates[2].CloseReason)

	ended := updates[3]
	assert.Equal(t, configv1alpha3.CommitWindowOutcomeCommitted, ended.Outcome)
	assert.Equal(t, checkoutHead(t, worker), ended.Commit)
	assert.Len(t, ended.Retained, 2, "the commit holds both objects")
}

// A window whose writes already match Git ends NoChange, and commits nothing.
func TestWindowRecorder_AWindowThatChangesNothingEndsNoChange(t *testing.T) {
	_, loop, recorder := newRecordedLoop(t)

	writeTo(loop, "present")
	require.True(t, loop.finalizeOpenWindow())
	loop.pushPending()

	writeTo(loop, "present")
	require.False(t, loop.finalizeOpenWindow())

	names := recorder.names()
	require.Len(t, names, 2)
	first, second := recorder.ended(names[0]), recorder.ended(names[1])
	require.Len(t, first, 1)
	assert.Equal(t, configv1alpha3.CommitWindowOutcomeCommitted, first[0].Outcome)
	require.Len(t, second, 1)
	assert.Equal(t, configv1alpha3.CommitWindowOutcomeNoChange, second[0].Outcome)
	assert.Empty(t, second[0].Commit)
}

// A window the write gate refuses is dropped, and its record says why.
func TestWindowRecorder_AGatedWindowEndsDropped(t *testing.T) {
	worker, loop, recorder := newRecordedLoop(t)

	writeTo(loop, "blocked")
	gate := NewRenderFidelityGate()
	restartAll(gate, types.NewResourceReference("team-a", "default"), fidelityScope("", "configmaps"))
	worker.renderFidelityGate = gate
	require.False(t, loop.finalizeOpenWindow())

	names := recorder.names()
	require.Len(t, names, 1)
	ended := recorder.ended(names[0])
	require.Len(t, ended, 1)
	assert.Equal(t, configv1alpha3.CommitWindowOutcomeDropped, ended[0].Outcome)
	assert.NotEmpty(t, ended[0].Message)
}

// A save that attaches is recorded on its window with the timers it brought, and the request's
// outcome names that window.
func TestWindowRecorder_AnAttachedSaveAndItsWindowNameEachOther(t *testing.T) {
	worker, loop, recorder := newRecordedLoop(t)

	writeTo(loop, "saved")
	window := loop.windows.only()
	require.NotNil(t, window)
	req := attachReq("alice", 0)
	req.Message = "save"
	serviceAttach(loop, req)

	assert.Equal(t, []WindowUpdateKind{WindowOpened, WindowAttached, WindowClosed, WindowEnded},
		recorder.kinds(window.name))
	attached := recorder.of(window.name)[1]
	require.NotNil(t, attached.Request)
	assert.Equal(t, WindowRequestRecord{Namespace: "default", Name: crName, UID: "uid-" + crName}, *attached.Request)
	require.NotNil(t, attached.Timers)
	assert.Equal(t, configv1alpha3.CommitWindowTimerSourceCommitRequest, attached.Timers.IdleSource)
	assert.Equal(t, configv1alpha3.CommitWindowTimerSourceCommitRequest, attached.Timers.MaxSource)
	assert.True(t, attached.Timers.NoIdle, "a request that sets no idleTimeout has no idle close")

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.NoError(t, res.Err)
	require.NotNil(t, res.Window)
	assert.Equal(t, WindowName{Name: window.name, Namespace: "default"}, *res.Window)
	assert.Equal(t, res.CommitHash(), recorder.ended(window.name)[0].Commit)
}

// A save no window reached names none.
func TestWindowRecorder_ASaveNoWindowReachedNamesNone(t *testing.T) {
	worker, loop, recorder := newRecordedLoop(t)

	serviceAttach(loop, attachReq("alice", 0))

	res, ok := outcome(t, worker)
	require.True(t, ok)
	assert.Nil(t, res.Window)
	assert.Empty(t, recorder.names())
}

// A write that failed for good ends Refused when the path refused it, and Dropped otherwise.
func TestWindowRecorder_AFailedWriteEndsRefusedOrDropped(t *testing.T) {
	_, loop, recorder := newRecordedLoop(t)
	refused := &windowRef{name: "team-a-refus", namespace: "default", gitTarget: "team-a"}
	dropped := &windowRef{name: "team-a-dropd", namespace: "default", gitTarget: "team-a"}

	loop.settleFailedChange(PendingWrite{Kind: PendingWriteCommit, GitTargetName: "team-a",
		GitTargetNamespace: "default", window: refused},
		&manifestanalyzer.AcceptanceRefusedError{Issues: []manifestanalyzer.AcceptanceIssue{{Path: "x.yaml"}}})
	loop.settleFailedChange(PendingWrite{Kind: PendingWriteCommit, GitTargetName: "team-a",
		GitTargetNamespace: "default", window: dropped}, errors.New("disk full"))

	require.Len(t, recorder.ended(refused.name), 1)
	assert.Equal(t, configv1alpha3.CommitWindowOutcomeRefused, recorder.ended(refused.name)[0].Outcome)
	require.Len(t, recorder.ended(dropped.name), 1)
	assert.Equal(t, configv1alpha3.CommitWindowOutcomeDropped, recorder.ended(dropped.name)[0].Outcome)
	assert.Equal(t, "disk full", recorder.ended(dropped.name)[0].Message)
}

// A worker without a recorder records nothing and still commits.
func TestWindowRecorder_NoRecorderRecordsNothing(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, "team-a", "team-a")
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	writeTo(loop, "plain")
	require.True(t, loop.finalizeOpenWindow())
	loop.pushPending()
	assert.Empty(t, loop.pendingWrites)
}

// Every reason a window closes for has its record spelling: the metric label in PascalCase, each a
// value of the CRD's enum, and no two alike.
func TestWindowRecorder_EveryCloseReasonMaps(t *testing.T) {
	reasons := []windowFinalizeReason{
		windowFinalizeReasonIdleTimeout, windowFinalizeReasonMaxDuration, windowFinalizeReasonAttachNext,
		windowFinalizeReasonResyncBeforeApply, windowFinalizeReasonBufferLimit, windowFinalizeReasonShutdown,
		windowFinalizeReasonForeignCommit, windowFinalizeReasonApplyDue, windowFinalizeReasonPathConflict,
		windowFinalizeReasonPlanFallback, windowFinalizeReasonTargetChanged, windowFinalizeReasonReaches,
		windowFinalizeReasonReachUnknown, windowFinalizeReasonSingleWindow, windowFinalizeReasonMessageChanged,
		windowFinalizeReasonAuthorLimit, windowFinalizeReasonChangeKeyChanged, windowFinalizeReasonJoinedAnotherWindow,
		windowFinalizeReasonSerial,
	}
	enum := map[configv1alpha3.CommitWindowCloseReason]bool{
		configv1alpha3.CommitWindowCloseIdleTimeout: true, configv1alpha3.CommitWindowCloseMaxDuration: true,
		configv1alpha3.CommitWindowCloseAttachNext: true, configv1alpha3.CommitWindowClosePathConflict: true,
		configv1alpha3.CommitWindowCloseReaches: true, configv1alpha3.CommitWindowCloseReachUnknown: true,
		configv1alpha3.CommitWindowCloseTargetChanged: true,
		configv1alpha3.CommitWindowCloseSingleWindow:  true, configv1alpha3.CommitWindowClosePlanFallback: true,
		configv1alpha3.CommitWindowCloseBufferLimit: true, configv1alpha3.CommitWindowCloseResyncBeforeApply: true,
		configv1alpha3.CommitWindowCloseForeignCommit: true, configv1alpha3.CommitWindowCloseApplyDue: true,
		configv1alpha3.CommitWindowCloseShutdown: true, configv1alpha3.CommitWindowCloseMessageChanged: true,
		configv1alpha3.CommitWindowCloseAuthorLimit: true, configv1alpha3.CommitWindowCloseChangeKeyChanged: true,
		configv1alpha3.CommitWindowCloseJoinedAnotherWindow: true, configv1alpha3.CommitWindowCloseSerial: true,
	}
	seen := make(map[configv1alpha3.CommitWindowCloseReason]windowFinalizeReason, len(reasons))
	for _, reason := range reasons {
		got := reason.closeReason()
		require.True(t, enum[got], "%s maps to %q, not a value of the enum", reason, got)
		_, dup := seen[got]
		require.False(t, dup, "%s and %s both map to %s", reason, seen[got], got)
		seen[got] = reason
		var pascal strings.Builder
		for _, word := range strings.Split(reason.metricLabel(), "_") {
			pascal.WriteString(strings.ToUpper(word[:1]) + word[1:])
		}
		assert.Equal(t, pascal.String(), string(got), "the metric label of %s, in PascalCase", reason)
	}
	assert.Len(t, seen, len(enum), "every value of the enum is some reason's")
	assert.Empty(t, windowFinalizeReasonUnspecified.closeReason())
}

// A window's name keeps within the 253 characters a Kubernetes name may have, however long its
// GitTarget's name, and two windows opened in one millisecond still draw different names.
func TestNewWindowName_FitsAKubernetesNameAndIsUnique(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	name := newWindowName(strings.Repeat("a", 253), at)
	assert.LessOrEqual(t, len(name), 253)
	assert.Regexp(t, `^a+-[a-z0-9]+$`, name)

	seen := map[string]bool{}
	// A GitTarget opens a window per author at most; a few dozen in one millisecond is far beyond it.
	for range 50 {
		name := newWindowName("t", at)
		require.False(t, seen[name], "%s drawn twice in one millisecond", name)
		seen[name] = true
	}
	assert.Less(t, newWindowName("t", at), newWindowName("t", at.Add(time.Hour)),
		"names of one target sort by when their windows opened")
}
