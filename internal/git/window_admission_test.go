// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The tests here pin docs/design/concurrent-author-windows.md: a window per author while neither
// window's change reaches what the other touches in the dependency graph (window_touch.go), and
// serial everywhere else.

// newAdmissionFixture is an echo fixture whose folder the worker has bootstrapped with a commit of its
// own, so a write there adds no bootstrap file, and whose windows stay open for an hour unless something closes
// them. Pushes are held.
func newAdmissionFixture(t *testing.T, slug string, files map[string]string) *echoFixture {
	t.Helper()
	f := newEchoFixtureWith(t, slug, configv1alpha3.PruneOnEvent,
		map[string]string{"x": "x1", "z": "z1", "q": "q1"}, files)
	holdPushes(f.loop)
	f.writeWindow(echoEvent("q", "q2")) // the zero window commits at once, with the bootstrap files
	require.Empty(t, f.loop.windows.all())
	f.loop.defaultWindow = commitWindowDefaults{idleTimeout: time.Hour, maxDuration: time.Hour}
	return f
}

func (f *echoFixture) writeBy(author, name, value string) {
	event := echoEvent(name, value)
	event.UserInfo.Username = author
	f.loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
}

func authorsOf(windows []*openWindow) []string {
	var authors []string
	for _, w := range windows {
		authors = append(authors, w.Author)
	}
	return authors
}

func TestWindowAdmission_AuthorsOfDisjointFilesKeepAWindowEach(t *testing.T) {
	f := newAdmissionFixture(t, "admission-disjoint", nil)

	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	f.writeBy("alice", "x", "x3")

	open := f.loop.windows.all()
	require.Equal(t, []string{"alice", "bob"}, authorsOf(open), "oldest first")
	require.NotNil(t, open[0].touch)
	assert.Equal(t, []string{echoFile("x")}, open[0].touch.paths)
	assert.Equal(t, []string{echoFile("z")}, open[1].touch.paths)
	assert.Less(t, open[0].seq, open[1].seq)

	// Bob's window closes first; commits land in close order.
	open[1].timers.maxAt = time.Now().Add(-time.Millisecond)
	f.loop.closeOrArmWindow()
	f.loop.endWake(0)
	require.Equal(t, []string{"alice"}, authorsOf(f.loop.windows.all()))
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()

	assert.Equal(
		t,
		[]string{"bob", "alice"},
		splitLines(gitIn(t, f.repoDir, "log", "--reverse", "--format=%an", "-2", "main")),
	)
	assert.Equal(t, echoDocument("x", "x3"), f.onMain(echoFile("x")))
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")))
}

func TestWindowAdmission_AWriteToAFileAnotherWindowHoldsClosesThatWindowFirst(t *testing.T) {
	f := newAdmissionFixture(t, "admission-conflict", nil)
	reader := captureInfo(f.worker)

	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	f.writeBy("carol", "x", "x3")

	assert.Equal(t, []string{"bob", "carol"}, authorsOf(f.loop.windows.all()))
	require.Len(t, f.loop.pendingWrites, 2, "the bootstrap write, and alice's window")
	assert.Equal(t, "alice", f.loop.pendingWrites[1].Author(), "decided before carol's write opened a window")
	assert.Len(
		t,
		reader.matching(`"msg"="Finalizing open commit window" "reason"="path-conflict" "windowAuthor"="alice"`),
		1,
	)
}

// A request whose window a write outside it closes early is told why on its result, by the close
// reason git_commit_windows_total counts that window under; one whose window closes on its own timer is
// told nothing, since it was not cut short.
func TestWindowAdmission_ARequestWhoseWindowAnotherWriteClosedIsToldWhy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		// before runs before alice's window opens.
		before func(*echoFixture)
		// other is the write outside alice's window.
		other func(*echoFixture)
		// closeOnItsOwn runs out alice's window's timer after the other write.
		closeOnItsOwn bool
		want          string
	}{
		{
			name:  "another author writes a file the window holds",
			other: func(f *echoFixture) { f.writeBy("carol", "x", "x3") },
			want:  WindowClosedEarlyPathConflict,
		},
		{
			// Behind the decided writes, a write touches its whole folder, the window's file with it.
			name: "another author writes while the checkout must be brought back",
			other: func(f *echoFixture) {
				f.worker.markWorktreeDirty("a test")
				f.writeBy("carol", "z", "z2")
			},
			want: WindowClosedEarlyReachUnknown,
		},
		{
			// Alone: a spec change closes a window whether or not another is open beside it. Carol's,
			// opened under the new spec, stays open.
			name: "the window's GitTarget changes",
			other: func(f *echoFixture) {
				bumpGitTarget(f, echoTarget, func(*configv1alpha3.GitTarget) {})
				f.writeBy("carol", "q", "q3")
			},
			want: WindowClosedEarlyTargetChanged,
		},
		{
			name:   "another author writes while the worker holds one window",
			before: func(f *echoFixture) { f.loop.singleWindow = true },
			other:  func(f *echoFixture) { f.writeBy("carol", "z", "z2") },
			want:   WindowClosedEarlySingleWindow,
		},
		{
			name:          "another author writes a file of their own",
			other:         func(f *echoFixture) { f.writeBy("carol", "z", "z2") },
			closeOnItsOwn: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t, "admission-closed-early", tc.files)
			if tc.before != nil {
				tc.before(f)
			}
			f.writeBy("alice", "x", "x2")
			serviceAttach(f.loop, attachReq("alice", time.Hour))
			alice := f.loop.windows.all()
			require.Len(t, alice, 1)
			require.NotNil(t, alice[0].pendingCR, "the request is attached to alice's window")

			tc.other(f)
			if tc.closeOnItsOwn {
				require.Len(t, f.loop.windows.all(), 2, "disjoint windows stay open side by side")
				alice[0].timers.maxAt = time.Now().Add(-time.Millisecond)
				f.loop.closeOrArmWindow()
				f.loop.endWake(0)
			}
			assert.Equal(t, []string{"carol"}, authorsOf(f.loop.windows.all()), "alice's window is closed")
			f.loop.pushPending()

			result, ok := outcome(t, f.worker)
			require.True(t, ok, "the request is resolved once its commit is pushed")
			require.NoError(t, result.Err)
			assert.Equal(t, FinalizeCommitted, result.Outcome)
			assert.Equal(t, tc.want, result.WindowClosedEarly)
		})
	}
}

// The reasons a request is told its window closed early are the values FinalizeResult.WindowClosedEarly
// documents, each under its close_reason label.
func TestWindowFinalizeReason_ClosedEarly(t *testing.T) {
	var early []string
	for _, reason := range []windowFinalizeReason{
		windowFinalizeReasonUnspecified, windowFinalizeReasonIdleTimeout, windowFinalizeReasonMaxDuration,
		windowFinalizeReasonAttachNext, windowFinalizeReasonResyncBeforeApply, windowFinalizeReasonBufferLimit,
		windowFinalizeReasonShutdown, windowFinalizeReasonForeignCommit, windowFinalizeReasonApplyDue,
		windowFinalizeReasonPathConflict, windowFinalizeReasonPlanFallback, windowFinalizeReasonTargetChanged,
		windowFinalizeReasonReaches, windowFinalizeReasonReachUnknown, windowFinalizeReasonSingleWindow,
	} {
		if reason.closedEarly() {
			early = append(early, reason.metricLabel())
		}
	}
	assert.ElementsMatch(t, []string{
		WindowClosedEarlyPathConflict, WindowClosedEarlyReaches, WindowClosedEarlyReachUnknown,
		WindowClosedEarlyTargetChanged, WindowClosedEarlySingleWindow, WindowClosedEarlyPlanFallback,
	}, early)
}

// bootstrapTeamB adds GitTarget team-b to the fixture's branch and commits its first write at once, so
// its folder is bootstrapped and later writes there are live ones.
func bootstrapTeamB(f *echoFixture) {
	createGitTargetWithPruneMode(f.t, f.worker, "team-b", "team-b", configv1alpha3.PruneOnEvent)
	window := f.loop.defaultWindow
	f.loop.defaultWindow = commitWindowDefaults{}
	f.writeWindow(teamBEvent("carol", "b1"))
	f.loop.defaultWindow = window
}

// bumpGitTarget changes the spec of the fixture's GitTarget name, raises its generation as the API
// server would, and hands the loop the TargetChange the GitTarget reconcile then sends.
func bumpGitTarget(f *echoFixture, name string, change func(*configv1alpha3.GitTarget)) {
	f.t.Helper()
	var target configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, keyOf(name), &target))
	change(&target)
	target.Generation++
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &target))
	f.loop.handleQueueItem(WorkItem{TargetChange: targetChangeOf(&target)})
}

// targetChangeOf is the TargetChange the GitTarget reconcile sends for target's current spec.
func targetChangeOf(target *configv1alpha3.GitTarget) *TargetChange {
	ref := itypes.NewResourceReference(target.Name, target.Namespace)
	ref.UID = string(target.UID)
	return &TargetChange{Target: ref, Generation: target.Generation}
}

// teamBEvent is an update by author of a ConfigMap of GitTarget team-b.
func teamBEvent(author, value string) Event {
	event := configMapTargetEvent("b", author, "team-b")
	event.Operation = string(itypes.OperationUpdate)
	event.Object.Object["data"] = map[string]interface{}{"key": value}
	return event
}

// G1: two documents of one file keep a window each, beside a window of a file of its own, and the
// file ends with both edits.
func TestWindowAdmission_TwoDocumentsOfOneFileKeepAWindowEach(t *testing.T) {
	shared := echoDocument("s1", "a") + "---\n" + echoDocument("s2", "b")
	sharedFile := echoTarget + "/default/configmaps/shared.yaml"
	f := newAdmissionFixture(t, "admission-one-file", map[string]string{sharedFile: shared})

	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "s1", "c")
	f.writeBy("carol", "s2", "d")

	open := f.loop.windows.all()
	require.Equal(t, []string{"alice", "bob", "carol"}, authorsOf(open), "no window closed")
	assert.Equal(t, []string{sharedFile}, open[1].touch.paths)
	assert.Equal(t, []string{sharedFile}, open[2].touch.paths)

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	assert.False(t, f.loop.singleWindow, "every commit matched its plan")
	assert.Equal(t, echoDocument("s1", "c")+"---\n"+echoDocument("s2", "d"), f.onMain(sharedFile))
}

func TestWindowAdmission_AWorkerThatFellBackHoldsOneWindow(t *testing.T) {
	f := newAdmissionFixture(t, "admission-single", nil)
	f.loop.singleWindow = true

	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")

	assert.Equal(t, []string{"bob"}, authorsOf(f.loop.windows.all()))
}

func TestWindowAdmission_ClosingOneWindowArmsTheTimerForTheOthers(t *testing.T) {
	f := newAdmissionFixture(t, "admission-rearm", nil)
	clock := useTestClock(f.worker)

	f.writeBy("alice", "x", "x2")
	clock.advance(time.Minute)
	f.writeBy("bob", "z", "z2")
	open := f.loop.windows.all()
	require.Len(t, open, 2)
	aliceAt, _ := open[0].closeAt()
	bobAt, _ := open[1].closeAt()
	require.Equal(t, aliceAt, f.loop.commitTimerAt, "armed for the earliest deadline")

	f.loop.finalizeWindow(open[0], windowFinalizeReasonAttachNext)

	require.NotNil(t, f.loop.commitTimer, "bob's window still has a deadline to keep")
	assert.Equal(t, bobAt, f.loop.commitTimerAt)
}

// TestWindowAdmission_ADocumentAtItsOwnPathIsPlannedWhereItLives pins an existing object outside the
// built-in path: its plan changes the file that holds it, and its author keeps a window beside
// another's.
func TestWindowAdmission_ADocumentAtItsOwnPathIsPlannedWhereItLives(t *testing.T) {
	custom := echoTarget + "/custom/named.yaml"
	f := newAdmissionFixture(t, "admission-custom-path", map[string]string{custom: echoDocument("named", "v1")})
	f.writeBy("alice", "named", "v2")
	f.writeBy("bob", "z", "z2")

	require.Equal(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()))
	assert.Equal(t, []string{custom}, f.loop.windows.all()[0].touch.paths)
	f.publishAny()
	assert.Equal(t, echoDocument("named", "v2"), f.onMain(custom))
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")))
}

// TestWindowAdmission_ThePushCooldownKeepsWindowsSideBySide pins the commit of a decided write ahead of
// its push: while the cooldown holds the push, the checkout already holds the write, so a later write
// is still planned and opens beside the windows left open.
func TestWindowAdmission_ThePushCooldownKeepsWindowsSideBySide(t *testing.T) {
	f := newAdmissionFixture(t, "admission-cooldown", nil)
	f.loop.cooldownHoldsSaves = false
	f.loop.pushPending()
	f.loop.lastPushAt = time.Now()
	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	f.loop.finalizeWindow(f.loop.windows.all()[0], windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	require.Len(t, f.loop.pendingWrites, 1)
	require.NotNil(t, f.loop.pushTimer, "the cooldown holds alice's push")
	require.True(t, f.loop.checkoutCurrent(), "and her write is committed already")

	f.writeBy("carol", "q", "q3")
	f.writeBy("bob", "z", "z3")
	assert.Equal(t, []string{"bob", "carol"}, authorsOf(f.loop.windows.all()))

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(echoFile("x")))
	assert.Equal(t, echoDocument("z", "z3"), f.onMain(echoFile("z")))
	assert.Equal(t, echoDocument("q", "q3"), f.onMain(echoFile("q")))
}

// TestWindowAdmission_AFailedPushKeepsItsWritesBesideTheOpenWindows pins an outage with windows open:
// the write the failed push carried stays committed and pending, the other windows go on collecting,
// and the retry publishes all of it without another edit.
func TestWindowAdmission_AFailedPushKeepsItsWritesBesideTheOpenWindows(t *testing.T) {
	f := newAdmissionFixture(t, "admission-outage", nil)
	f.loop.cooldownHoldsSaves = false
	f.loop.pushPending()
	restore := failPushes(t, f.worker)
	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	f.loop.lastPushAt = time.Time{}
	f.loop.finalizeWindow(f.loop.windows.all()[0], windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	require.True(t, f.loop.retry.pending())
	require.Len(t, f.loop.pendingWrites, 1)

	f.writeBy("carol", "q", "q3")
	f.writeBy("bob", "z", "z3")
	assert.Equal(t, []string{"bob", "carol"}, authorsOf(f.loop.windows.all()))
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	require.Len(t, f.loop.pendingWrites, 3)
	assert.Equal(t, 3, f.loop.materializedPrefix(), "each is committed locally")
	assert.Equal(t, echoDocument("x", "x1"), f.onMain(echoFile("x")), "and none is published")

	restore()
	f.loop.retry.due = time.Now().Add(-time.Second)
	fireRetry(f.loop)
	assert.Empty(t, f.loop.pendingWrites)
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(echoFile("x")))
	assert.Equal(t, echoDocument("z", "z3"), f.onMain(echoFile("z")))
	assert.Equal(t, echoDocument("q", "q3"), f.onMain(echoFile("q")))
}

func TestWindowAdmission_ShutdownClosesEveryWindowOldestFirst(t *testing.T) {
	f := newAdmissionFixture(t, "admission-shutdown", nil)
	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	require.Len(t, f.loop.windows.all(), 2)
	before := len(splitLines(gitIn(t, f.repoDir, "log", "--format=%H", "main")))

	f.loop.handleShutdown()

	assert.Empty(t, f.loop.windows.all())
	assert.Equal(t, []string{"alice", "bob"},
		splitLines(gitIn(t, f.repoDir, "log", "--reverse", "--format=%an", "-2", "main")),
		"one commit per window, in the order the windows opened")
	assert.Len(t, splitLines(gitIn(t, f.repoDir, "log", "--format=%H", "main")), before+3,
		"the bootstrap write held behind the cooldown, then the two windows")
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(echoFile("x")))
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")))
}

// TestWindowAdmission_ShutdownDecidesTheWritesAlreadyQueued pins the writes the worker accepted and
// had not handled when the shutdown began: Enqueue told the watch they were taken, so the last push
// carries them, each in its author's window, and the items the loop does not decide at shutdown are
// still drained.
func TestWindowAdmission_ShutdownDecidesTheWritesAlreadyQueued(t *testing.T) {
	f := newAdmissionFixture(t, "admission-shutdown-queued", nil)
	f.loop.pushPending()
	f.writeBy("alice", "x", "x2")
	queued := func(author, name, value string) Event {
		event := echoEvent(name, value)
		event.UserInfo.Username = author
		return event
	}
	require.True(t, f.worker.Enqueue(queued("alice", "x", "x3")))
	f.worker.EnqueueAttach(
		&AttachCommitRequest{Namespace: "default", Name: "save", Author: UserInfo{Username: "carol"}},
	)
	require.True(t, f.worker.Enqueue(queued("bob", "z", "z2")))

	f.loop.handleShutdown()

	assert.Empty(t, f.worker.eventQueue)
	assert.Equal(t, int64(0), f.worker.inflightItems.Load(), "every queued item is released")
	assert.Equal(t, echoDocument("x", "x3"), f.onMain(echoFile("x")), "alice's queued write is published")
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")), "bob's queued write is published")
	assert.Equal(t, []string{"alice", "bob"},
		splitLines(gitIn(t, f.repoDir, "log", "--reverse", "--format=%an", "-2", "main")),
		"each in its author's window")
}

// TestWindowAdmission_WindowsOfTwoGitTargetsStayOpenSideBySide is G3: a write of another GitTarget on
// the branch is no reason by itself to close a window. Alice in the echo target and bob in team-b
// share no file, so each keeps a window, and each commits within its own folder.
func TestWindowAdmission_WindowsOfTwoGitTargetsStayOpenSideBySide(t *testing.T) {
	f := newAdmissionFixture(t, "admission-other-target", nil)
	bootstrapTeamB(f)
	require.Empty(t, f.loop.windows.all())

	f.writeBy("alice", "x", "x2")
	f.writeWindow(teamBEvent("bob", "b2"))
	f.writeBy("alice", "x", "x3")
	f.writeWindow(teamBEvent("bob", "b3"))

	open := f.loop.windows.all()
	require.Equal(t, []string{"alice", "bob"}, authorsOf(open))
	assert.Equal(t, []string{echoTarget, "team-b"}, []string{open[0].GitTarget, open[1].GitTarget})
	assert.Equal(t, []string{echoFile("x")}, open[0].touch.paths)
	assert.Equal(t, []string{teamBFile()}, open[1].touch.paths)

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	log := splitLines(gitIn(t, f.repoDir, "log", "--reverse", "--format=%an", "-2", "main"))
	assert.Equal(t, []string{"alice", "bob"}, log, "one commit per window, oldest first")
	assert.Equal(t, []string{echoFile("x")}, changedFiles(t, f.repoDir, "main~1"), "alice's commit stays in her folder")
	assert.Equal(t, []string{teamBFile()}, changedFiles(t, f.repoDir, "main"), "bob's in his")
	assert.Equal(t, echoDocument("x", "x3"), f.onMain(echoFile("x")))
}

// teamBFile is the file of teamBEvent's ConfigMap.
func teamBFile() string { return "team-b/default/configmaps/b.yaml" }

// changedFiles is every file the commit rev changes against its parent.
func changedFiles(t *testing.T, repo, rev string) []string {
	t.Helper()
	return splitLines(gitIn(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", rev))
}

// TestWindowAdmission_APlanBugIsRefusedOnTheRealPath drives a plan bug through the loop: two windows
// open side by side, alice's plan names z's file instead of x's, and her window closes on its timer.
// Her commit is checked before it is made, refused, and undone; her save fails, the worker falls back,
// and a resync is asked for.
func TestWindowAdmission_APlanBugIsRefusedOnTheRealPath(t *testing.T) {
	f := newAdmissionFixture(t, "admission-violation-path", nil)
	var asked []itypes.ResourceReference
	f.worker.resyncRecheck = func(target itypes.ResourceReference) { asked = append(asked, target) }
	f.writeBy("alice", "x", "x2")
	serviceAttach(f.loop, attachReq("alice", time.Hour))
	f.writeBy("bob", "q", "q3")
	open := f.loop.windows.all()
	require.Len(t, open, 2)
	require.NotNil(t, open[0].pendingCR, "alice's save rides her window")
	head := gitIn(t, f.worker.repoPath(), "rev-parse", "HEAD")
	f.loop.mistakePlan = func(plan *commitPlan) { plan.paths = []string{echoFile("z")} }

	open[0].timers.maxAt = time.Now().Add(-time.Millisecond)
	f.loop.closeOrArmWindow()
	f.loop.endWake(0)

	assert.Equal(t, head, gitIn(t, f.worker.repoPath(), "rev-parse", "HEAD"), "nothing was committed")
	assert.Empty(t, gitIn(t, f.worker.repoPath(), "status", "--porcelain"), "and the worktree was undone")
	assert.True(t, f.loop.singleWindow)
	assert.Equal(t, []itypes.ResourceReference{itypes.NewResourceReference(echoTarget, "default")}, asked)
	res, resolved := outcome(t, f.worker)
	require.True(t, resolved)
	require.Error(t, res.Err)
	assert.Contains(t, res.Err.Error(), echoFile("x"))
}

// TestWindowAdmission_ACommitThatAddsOrDeletesAFileOutsideItsPlanIsRefused: the check reads every
// staged change, a file added or deleted as much as one modified, and names the planned file the
// commit leaves alone.
func TestWindowAdmission_ACommitThatAddsOrDeletesAFileOutsideItsPlanIsRefused(t *testing.T) {
	deleted := echoEvent("x", "x1")
	deleted.Operation = string(itypes.OperationDelete)
	created := echoEvent("w", "w1")
	created.Operation = string(itypes.OperationCreate)
	for name, tc := range map[string]struct {
		event   Event
		outside string
	}{
		"a file added":   {event: created, outside: echoFile("w")},
		"a file deleted": {event: deleted, outside: echoFile("x")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t, "admission-violation-"+strings.ReplaceAll(name, " ", "-"), nil)
			pendingWrite, err := f.worker.buildGroupedPendingWrite(f.worker.ctx, []Event{tc.event})
			require.NoError(t, err)
			pendingWrite.planCheck = true
			pendingWrite.plan = wrongPlan(f, echoFile("z"))

			err = f.worker.commitPendingWrites([]PendingWrite{*pendingWrite})
			var violation *planViolationError
			require.ErrorAs(t, err, &violation)
			assert.Equal(t, []string{tc.outside}, violation.unplanned)
			assert.Equal(t, []string{echoFile("z")}, violation.missing)
		})
	}
}

// wrongPlan is a plan of the checkout as it is that names paths, as a plan bug would.
func wrongPlan(f *echoFixture, paths ...string) *commitPlan {
	return &commitPlan{paths: paths, resets: f.worker.checkoutResets.Load(), commits: f.worker.checkoutCommits.Load()}
}

// A plan is made for each layout the footprint rules could not prove, and names exactly what the
// commit changes: the commit passes its check.
func TestWindowTouch_PlansWhatTheCommitChanges(t *testing.T) {
	kustomization := func(body string) string {
		return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" + body
	}
	created := echoEvent("fresh", "f1")
	created.Operation = string(itypes.OperationCreate)
	for name, tc := range map[string]struct {
		files     map[string]string
		placement *configv1alpha3.GitTargetPlacementSpec
		event     Event
	}{
		"a document under a kustomization": {
			files: map[string]string{echoTarget + "/kustomization.yaml": kustomization(
				"resources:\n- default/configmaps/x.yaml\n")},
			event: echoEvent("x", "x2"),
		},
		"a create under a kustomization": {
			files: map[string]string{echoTarget + "/kust/kustomization.yaml": kustomization("resources:\n- k.yaml\n"),
				echoTarget + "/kust/k.yaml": echoDocument("k", "k1")},
			event: created,
		},
		"a document in a file with others": {
			files: map[string]string{echoFile("x"): echoDocument("x", "x1") + "---\n" + echoDocument("v", "v1")},
			event: echoEvent("x", "x2"),
		},
		"placement.default": {
			placement: &configv1alpha3.GitTargetPlacementSpec{Default: "{namespace}/all.yaml"},
			event:     created,
		},
		"a read outside spec.path": {
			files: map[string]string{
				echoTarget + "/kustomization.yaml": kustomization("resources:\n- ../shared\n- default/configmaps/x.yaml\n"),
				"shared/kustomization.yaml":        kustomization("resources:\n- cm.yaml\n"),
				"shared/cm.yaml":                   echoDocument("shared", "s"),
			},
			event: echoEvent("x", "x2"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t, "touch-"+strings.ReplaceAll(name, " ", "-"), tc.files)
			if tc.placement != nil {
				bumpGitTarget(
					f,
					echoTarget,
					func(target *configv1alpha3.GitTarget) { target.Spec.Placement = tc.placement },
				)
			}
			got := f.loop.touchOf(echoTarget, "default", []Event{tc.event})
			require.Empty(t, got.coarse, "planned")
			require.NotEmpty(t, got.paths)

			pendingWrite, err := f.worker.buildGroupedPendingWrite(f.worker.ctx, []Event{tc.event})
			require.NoError(t, err)
			pendingWrite.planCheck = true
			pendingWrite.plan = wrongPlan(f, got.paths...)
			require.NoError(
				t,
				f.worker.commitPendingWrites([]PendingWrite{*pendingWrite}),
				"the commit matches the plan",
			)
			assert.Equal(t, got.paths, changedFiles(t, f.worker.repoPath(), "HEAD"))
		})
	}
}

func TestWindowAdmission_ACommitOutsideItsPlanIsRefusedAndTheWorkerFallsBack(t *testing.T) {
	f := newAdmissionFixture(t, "admission-violation", nil)
	var asked []itypes.ResourceReference
	f.worker.resyncRecheck = func(target itypes.ResourceReference) { asked = append(asked, target) }
	head := gitIn(t, f.worker.repoPath(), "rev-parse", "HEAD")

	pendingWrite, err := f.worker.buildGroupedPendingWrite(f.worker.ctx, []Event{echoEvent("x", "x9")})
	require.NoError(t, err)
	// A plan that names the wrong file, as a plan bug would.
	pendingWrite.planCheck = true
	pendingWrite.plan = wrongPlan(f, echoFile("z"))
	id := commitRequestID{Namespace: "default", Name: crName, UID: "uid-" + crName}
	pendingWrite.CommitRequest = &id

	err = f.worker.commitPendingWrites([]PendingWrite{*pendingWrite})
	var violation *planViolationError
	require.ErrorAs(t, err, &violation)
	assert.Equal(t, []string{echoFile("x")}, violation.unplanned)
	require.ErrorIs(t, err, errWriteFailed, "terminal for the write")
	assert.Equal(t, head, gitIn(t, f.worker.repoPath(), "rev-parse", "HEAD"), "nothing was committed")
	assert.Empty(t, gitIn(t, f.worker.repoPath(), "status", "--porcelain"), "and the worktree was undone")

	f.loop.pendingWrites = []PendingWrite{*pendingWrite}
	f.loop.settleFailed(0, err)

	assert.True(t, f.loop.singleWindow, "one window at a time for the rest of the worker's life")
	assert.Equal(t, []itypes.ResourceReference{itypes.NewResourceReference(echoTarget, "default")}, asked,
		"a resync brings Git back to the cluster")
	res, resolved := outcome(t, f.worker)
	require.True(t, resolved)
	require.Error(t, res.Err)
	assert.Contains(t, res.Err.Error(), echoFile("x"), "the save says which path broke the plan")
}

// TestWindowAdmission_AFallbackLeavesOneWindowOpen pins the fallback closing the windows the wrong
// plans admitted side by side: every one but the newest, oldest first, with plan_fallback.
func TestWindowAdmission_AFallbackLeavesOneWindowOpen(t *testing.T) {
	f := newAdmissionFixture(t, "admission-fallback-closes", nil)
	reader := captureInfo(f.worker)
	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	f.writeBy("carol", "q", "q3")
	require.Len(t, f.loop.windows.all(), 3)
	decided := len(f.loop.pendingWrites)

	refused, err := f.worker.buildGroupedPendingWrite(f.worker.ctx, []Event{echoEvent("w", "w1")})
	require.NoError(t, err)
	f.loop.pendingWrites = append(f.loop.pendingWrites, *refused)
	violation := &planViolationError{unplanned: []string{echoFile("w")}}
	f.loop.settleFailed(len(f.loop.pendingWrites)-1, fmt.Errorf("%w: %w", errWriteFailed, violation))

	require.True(t, f.loop.singleWindow)
	assert.Equal(t, []string{"carol"}, authorsOf(f.loop.windows.all()), "at most one window stays open")
	require.Len(t, f.loop.pendingWrites, decided+2, "alice's and bob's windows are decided")
	assert.Equal(t, "alice", f.loop.pendingWrites[decided].Author(), "oldest first")
	assert.Equal(t, "bob", f.loop.pendingWrites[decided+1].Author())
	assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="plan-fallback"`), 2)
}

// TestWindowAdmission_TheGaugesShowConcurrencyAndAFallback pins what an operator sees of concurrent
// windows: how many are open side by side, and that a worker has fallen back to one at a time.
func TestWindowAdmission_TheGaugesShowConcurrencyAndAFallback(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	f := newAdmissionFixture(t, "admission-gauges", nil)
	manager := &WorkerManager{Log: logr.Discard(), workers: map[BranchKey]*BranchWorker{{Branch: "main"}: f.worker}}
	manager.setPublicationGaugeSources()
	t.Cleanup(func() {
		for _, name := range publicationGauges {
			telemetry.SetGaugeSource(name, nil)
		}
	})
	gauge := func(name string) int64 {
		t.Helper()
		value, ok := telemetry.CollectInt64Sum(reader, "gitopsreverser_"+name, map[string]string{
			"gitbranch_namespace": f.worker.GitBranch.Namespace,
			"gitbranch_name":      f.worker.GitBranch.Name,
		})
		require.True(t, ok, name)
		return value
	}

	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	assert.Equal(t, int64(2), gauge(telemetry.GaugeGitCommitWindowsOpen))
	assert.Zero(t, gauge(telemetry.GaugeGitCommitWindowsSingle))

	refused, err := f.worker.buildGroupedPendingWrite(f.worker.ctx, []Event{echoEvent("w", "w1")})
	require.NoError(t, err)
	f.loop.pendingWrites = append(f.loop.pendingWrites, *refused)
	violation := &planViolationError{unplanned: []string{echoFile("w")}}
	f.loop.settleFailed(len(f.loop.pendingWrites)-1, fmt.Errorf("%w: %w", errWriteFailed, violation))
	f.loop.publishLoopState(0)

	assert.Equal(t, int64(1), gauge(telemetry.GaugeGitCommitWindowsOpen))
	assert.Equal(t, int64(1), gauge(telemetry.GaugeGitCommitWindowsSingle), "the fallback lasts")
}

// The reason two touches depend on each other: a node both change, a reach into what the other
// touches, a gap, or a touch that depends on everything; and none for touches apart.
func TestDependenceOf_Reasons(t *testing.T) {
	set := func(nodes ...string) map[string]struct{} {
		out := map[string]struct{}{}
		for _, n := range nodes {
			out[n] = struct{}{}
		}
		return out
	}
	planned := func(touched, reaches []string) *touch {
		return &touch{touched: set(touched...), reaches: set(append(touched, reaches...)...)}
	}
	base := planned([]string{"doc:base/d.yaml#Deployment.apps/web"}, []string{"rendered:overlay|Deployment.apps|p|web"})
	overlay := planned(
		[]string{"doc:overlay/p.yaml#Deployment.apps/web", "rendered:overlay|Deployment.apps|p|web"},
		nil,
	)
	other := planned([]string{"doc:other/c.yaml#ConfigMap/o/c"}, nil)
	gapped := planned([]string{"doc:remote/c.yaml#ConfigMap/r/c"}, nil)
	gapped.gaps = []depgraph.Gap{{Node: "build:remote", Reason: "a remote base"}}

	dep, ok := dependenceOf(base, overlay)
	require.True(t, ok)
	assert.Equal(t, windowFinalizeReasonReaches, dep.reason)
	dep, ok = dependenceOf(overlay, overlay)
	require.True(t, ok)
	assert.Equal(t, windowFinalizeReasonPathConflict, dep.reason)
	dep, ok = dependenceOf(other, gapped)
	require.True(t, ok)
	assert.Equal(t, windowFinalizeReasonReachUnknown, dep.reason)
	assert.Contains(t, dep.why, "a remote base")
	dep, ok = dependenceOf(everythingTouch("the GitTarget cannot be read", viewRevision{}), other)
	require.True(t, ok)
	assert.Equal(t, windowFinalizeReasonReachUnknown, dep.reason)
	_, ok = dependenceOf(base, other)
	assert.False(t, ok, "touches apart")

	assert.Equal(t, "unplanned", (*touch)(nil).String())
	assert.Equal(t, "everything: why", everythingTouch("why", viewRevision{}).String())
	assert.Equal(t, "[a/x.yaml]", (&touch{paths: []string{"a/x.yaml"}}).String())
}

// TestWindowAdmission_AGitTargetChangeClosesItsWindows: a spec change closes every window of the
// GitTarget opened under the old spec, side by side or not, with target_changed, and carol's write
// after it opens a window of its own under the new spec.
func TestWindowAdmission_AGitTargetChangeClosesItsWindows(t *testing.T) {
	f := newAdmissionFixture(t, "admission-generation", nil)
	reader := captureInfo(f.worker)
	f.writeBy("alice", "x", "x2")
	serviceAttach(f.loop, attachReq("alice", time.Hour))
	f.writeBy("bob", "z", "z2")
	require.Equal(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()))

	bumpGitTarget(f, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Placement = &configv1alpha3.GitTargetPlacementSpec{Default: "all.yaml"}
	})
	f.writeBy("carol", "q", "q3")

	assert.Equal(t, []string{"carol"}, authorsOf(f.loop.windows.all()),
		"the open windows were planned under the old spec, and close before carol's write")
	for _, author := range []string{"alice", "bob"} {
		assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="target-changed" `+
			`"windowAuthor"="`+author+`"`), 1, author)
	}
	f.loop.pushPending()
	result, ok := outcome(t, f.worker)
	require.True(t, ok)
	assert.Equal(t, WindowClosedEarlyTargetChanged, result.WindowClosedEarly)
}

// TestWindowAdmission_AResetPlansTheOpenWindowsAgain pins the resets in a touch's revision. A push
// from outside makes carol's held write a no-op and moves z's document in with x's; the replay onto
// it resets the checkout and commits nothing, so only the reset says the tree changed. The next write
// plans alice's and bob's windows again: both now edit one file, a document each, and stay open. With
// the resets left out, bob's touch would still name the file z left.
func TestWindowAdmission_AResetPlansTheOpenWindowsAgain(t *testing.T) {
	f := newAdmissionFixture(t, "admission-reset", nil)
	f.loop.pushPending() // the bootstrap write; the cooldown holds every push after it
	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	f.writeBy("carol", "q", "q3")
	open := f.loop.windows.all()
	require.Equal(t, []string{"alice", "bob", "carol"}, authorsOf(open))
	f.loop.finalizeWindow(open[2], windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	require.Len(t, f.loop.pendingWrites, 1, "precondition: the cooldown holds carol's commit")
	// Planned on the tree carol's commit made, so only the reset below can make these plans stale.
	f.writeBy("alice", "x", "x3")
	require.Equal(t, []string{echoFile("z")}, open[1].touch.paths, "precondition: bob's plan of the tree before")

	gitIn(t, f.clone, "pull", "--quiet", "--ff-only", "origin", "main")
	write := func(path, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(f.clone, path), []byte(content), 0o600))
	}
	write(echoFile("q"), echoDocument("q", "q3"))
	write(echoFile("x"), echoDocument("x", "x1")+"---\n"+echoDocument("z", "z1"))
	gitIn(t, f.clone, "rm", "--quiet", echoFile("z"))
	gitIn(t, f.clone, "add", "-A")
	gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: q3, and z in with x")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	resets, commits := f.worker.checkoutResets.Load(), f.worker.checkoutCommits.Load()
	f.loop.pushPending()
	require.Empty(t, f.loop.pendingWrites)
	require.Greater(t, f.worker.checkoutResets.Load(), resets, "precondition: the replay reset the checkout")
	require.Equal(t, commits, f.worker.checkoutCommits.Load(), "precondition: and committed nothing")

	f.writeBy("dave", "q", "q4")
	assert.Equal(t, []string{"alice", "bob", "dave"}, authorsOf(f.loop.windows.all()),
		"two documents of one file stay side by side")
	assert.Equal(
		t,
		[]string{echoFile("x")},
		open[1].touch.paths,
		"bob's window was planned on the tree the reset brought",
	)
}

// TestWindowAdmission_AWindowAnAttachClosedTakesNoRequest pins the guard in
// attachWaitingCommitRequests: an attach closes every window that is due, so a window later in the
// pass may be gone, and a request that would have attached to it keeps waiting for the next. The
// state is built by hand: a request waits only while its author has no window to take, so the model
// never meets a second window with a request waiting for it in the pass.
func TestWindowAdmission_AWindowAnAttachClosedTakesNoRequest(t *testing.T) {
	f := newAdmissionFixture(t, "admission-attach-closed", nil)
	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "z", "z2")
	open := f.loop.windows.all()
	require.Equal(t, []string{"alice", "bob"}, authorsOf(open))
	open[1].timers.maxAt = f.worker.now().Add(-time.Second) // bob's window is due, its timer not delivered

	waiting := func(author string, seq uint64) *pendingCommitRequest {
		return &pendingCommitRequest{
			id:     commitRequestID{Namespace: "default", Name: "save-" + author, UID: "uid-" + author},
			author: UserInfo{Username: author}, gitTargetName: echoTarget, gitTargetNamespace: "default", seq: seq,
			message: "feat: " + author, maxDuration: time.Hour, attachDeadline: f.worker.now().Add(time.Minute),
		}
	}
	alice, bob := waiting("alice", 1), waiting("bob", 2)
	f.loop.pendingCRs = map[commitRequestID]*pendingCommitRequest{alice.id: alice, bob.id: bob}

	f.loop.attachWaitingCommitRequests()

	assert.True(t, alice.attached, "alice's request takes her window")
	assert.Equal(t, []string{"alice"}, authorsOf(f.loop.windows.all()), "and the attach closed bob's, which was due")
	assert.False(t, bob.attached, "bob's request takes no window that is gone: it waits for his next")
}

// TestWindowAdmission_ANewRevisionClosesWindowsThatNowDependOnEachOther pins the close after a replan.
// Alice deletes x and bob deletes z, each a file of its own, so their windows are planned apart. A push
// from outside moves z's document in with x's, and the replay onto it resets the checkout. Dave's
// write plans both windows again on the new tree: each delete now changes which documents x's file
// holds, so both change it, and both close, oldest first, with path_conflict, before dave's opens.
func TestWindowAdmission_ANewRevisionClosesWindowsThatNowDependOnEachOther(t *testing.T) {
	f := newAdmissionFixture(t, "admission-replan-closes", nil)
	reader := captureInfo(f.worker)
	deleteBy := func(author, name string) {
		event := echoEvent(name, name+"1")
		event.Operation = string(itypes.OperationDelete)
		event.UserInfo.Username = author
		f.loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
	}
	f.loop.pushPending() // the bootstrap write; the cooldown holds every push after it
	deleteBy("alice", "x")
	deleteBy("bob", "z")
	f.writeBy("carol", "q", "q3")
	open := f.loop.windows.all()
	require.Equal(t, []string{"alice", "bob", "carol"}, authorsOf(open), "precondition: two deletes apart")
	f.loop.finalizeWindow(open[2], windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	require.Len(t, f.loop.pendingWrites, 1, "precondition: the cooldown holds carol's commit")

	gitIn(t, f.clone, "pull", "--quiet", "--ff-only", "origin", "main")
	write := func(path, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(f.clone, path), []byte(content), 0o600))
	}
	write(echoFile("q"), echoDocument("q", "q3"))
	write(echoFile("x"), echoDocument("x", "x1")+"---\n"+echoDocument("z", "z1"))
	gitIn(t, f.clone, "rm", "--quiet", echoFile("z"))
	gitIn(t, f.clone, "add", "-A")
	gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: q3, and z in with x")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	resets := f.worker.checkoutResets.Load()
	f.loop.pushPending()
	require.Greater(t, f.worker.checkoutResets.Load(), resets, "precondition: the replay reset the checkout")

	f.writeBy("dave", "w", "w2")
	assert.Equal(t, []string{"dave"}, authorsOf(f.loop.windows.all()))
	merged := `"why"="both change file:` + echoFile("x") + `"`
	for _, author := range []string{"alice", "bob"} {
		var closes []string
		for _, line := range reader.matching(`"msg"="Commit window depends on another open window; finalizing it"`) {
			if strings.Contains(line, `"windowAuthor"="`+author+`"`) &&
				strings.Contains(line, `"reason"="path-conflict"`) {
				closes = append(closes, line)
			}
		}
		require.Len(t, closes, 1, author)
		assert.Contains(t, closes[0], merged, "the close names the file both change")
	}
}
