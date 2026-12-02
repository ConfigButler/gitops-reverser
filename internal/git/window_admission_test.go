// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The tests here pin docs/design/concurrent-author-windows.md: a window per author while their
// footprints are proven not to overlap, and serial everywhere else.

// newAdmissionFixture is an echo fixture whose folder the worker has bootstrapped with a commit of its
// own, so writes there can be proven, and whose windows stay open for an hour unless something closes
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
	require.NotNil(t, open[0].footprint)
	assert.Equal(t, []string{echoFile("x")}, open[0].footprint.paths)
	assert.Equal(t, []string{echoFile("z")}, open[1].footprint.paths)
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
	shared := echoDocument("s1", "a") + "---\n" + echoDocument("s2", "b")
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
			name:  "another author writes a file that cannot be proven apart",
			files: map[string]string{echoTarget + "/default/configmaps/shared.yaml": shared},
			other: func(f *echoFixture) { f.writeBy("carol", "s1", "c") },
			want:  WindowClosedEarlyUnprovenFootprint,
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
		windowFinalizeReasonPathConflict, windowFinalizeReasonFootprintFallback, windowFinalizeReasonTargetChanged,
		windowFinalizeReasonUnprovenFootprint, windowFinalizeReasonSingleWindow,
	} {
		if reason.closedEarly() {
			early = append(early, reason.metricLabel())
		}
	}
	assert.ElementsMatch(t, []string{
		WindowClosedEarlyPathConflict, WindowClosedEarlyUnprovenFootprint, WindowClosedEarlyTargetChanged,
		WindowClosedEarlySingleWindow, WindowClosedEarlyFootprintFallback,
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

func TestWindowAdmission_AWriteThatCannotBeProvenStaysSerial(t *testing.T) {
	shared := echoDocument("s1", "a") + "---\n" + echoDocument("s2", "b")
	f := newAdmissionFixture(t, "admission-unproven",
		map[string]string{echoTarget + "/default/configmaps/shared.yaml": shared})

	f.writeBy("alice", "x", "x2")
	f.writeBy("bob", "s1", "c")

	open := f.loop.windows.all()
	require.Equal(t, []string{"bob"}, authorsOf(open), "a document in a shared file closes every other window")
	require.NotNil(t, open[0].footprint)
	assert.False(t, open[0].footprint.known())
	assert.Equal(t, "alice", f.loop.pendingWrites[len(f.loop.pendingWrites)-1].Author())

	// And an unknown window closes before a write is admitted beside it.
	f.writeBy("carol", "z", "z2")
	assert.Equal(t, []string{"carol"}, authorsOf(f.loop.windows.all()))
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

// TestWindowAdmission_ADocumentAtItsOwnPathIsProvenWhereItLives pins an existing object outside the
// built-in path: alone in its file, that file is its footprint, and its author keeps a window beside
// another's.
func TestWindowAdmission_ADocumentAtItsOwnPathIsProvenWhereItLives(t *testing.T) {
	custom := echoTarget + "/custom/named.yaml"
	f := newAdmissionFixture(t, "admission-custom-path", map[string]string{custom: echoDocument("named", "v1")})
	f.writeBy("alice", "named", "v2")
	f.writeBy("bob", "z", "z2")

	require.Equal(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()))
	assert.Equal(t, []string{custom}, f.loop.windows.all()[0].footprint.paths)
	f.publishAny()
	assert.Equal(t, echoDocument("named", "v2"), f.onMain(custom))
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")))
}

// TestWindowAdmission_ThePushCooldownKeepsWindowsSideBySide pins the commit of a decided write ahead of
// its push: while the cooldown holds the push, the checkout already holds the write, so a later write
// is still proven and opens beside the windows left open.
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
	assert.Equal(t, []string{echoFile("x")}, open[0].footprint.paths)
	assert.Equal(t, []string{teamBFile()}, open[1].footprint.paths)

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

// TestWindowAdmission_AFootprintBugIsRefusedOnTheRealPath drives a footprint bug through the loop: two
// windows open side by side, the index is corrupted so x is proven at z's path, and alice's window
// closes on its timer. Her commit is checked before it is made, refused, and undone; her save fails,
// the worker falls back, and a resync is asked for.
func TestWindowAdmission_AFootprintBugIsRefusedOnTheRealPath(t *testing.T) {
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

	ix := f.loop.footprints[itypes.NewResourceReference(echoTarget, "default")]
	require.NotNil(t, ix)
	for dm, ref := range ix.docLoc {
		if strings.HasSuffix(ref.FilePath, "configmaps/x.yaml") {
			ref.FilePath = strings.TrimSuffix(ref.FilePath, "x.yaml") + "z.yaml"
			ix.docLoc[dm] = ref
		}
	}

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

// TestWindowAdmission_ACommitThatAddsOrDeletesAFileOutsideItsFootprintIsRefused: the check reads
// every staged change, a file added or deleted as much as one modified.
func TestWindowAdmission_ACommitThatAddsOrDeletesAFileOutsideItsFootprintIsRefused(t *testing.T) {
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
			rev, ok := f.loop.currentRevision(echoTarget, "default")
			require.True(t, ok)
			pendingWrite.footprint = &footprint{paths: []string{echoFile("z")}, revision: rev}

			err = f.worker.commitPendingWrites([]PendingWrite{*pendingWrite})
			var violation *footprintViolationError
			require.ErrorAs(t, err, &violation)
			assert.Equal(t, []string{tc.outside}, violation.outside)
		})
	}
}

// TestFootprint_UnknownReasons pins every reason a write's footprint is unknown, and so serial, as
// proveEvents says it.
func TestFootprint_UnknownReasons(t *testing.T) {
	kustomization := func(body string) string {
		return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" + body
	}
	deleted := echoEvent("gone", "g")
	deleted.Operation = string(itypes.OperationDelete)
	created := echoEvent("fresh", "f1")
	created.Operation = string(itypes.OperationCreate)
	patch := deploymentScalePatch("api", 3)
	patch.GitTargetName, patch.GitTargetNamespace = echoTarget, "default"
	secret := echoEvent("s", "s1")
	secret.Identifier.Resource = "secrets"
	secret.Object.SetKind("Secret")

	for name, tc := range map[string]struct {
		files     map[string]string
		placement *configv1alpha3.GitTargetPlacementSpec
		event     Event
		why       string
		// everywhere says the cause reaches outside the folder; every other is inside it.
		everywhere bool
	}{
		"a field patch":     {event: patch, why: "a field patch"},
		"an encrypted type": {event: secret, why: "an encrypted type"},
		"a generated object": {
			files: map[string]string{echoTarget + "/kustomization.yaml": kustomization(
				"configMapGenerator:\n- name: fresh\n  literals:\n  - a=b\n  options:\n    disableNameSuffixHash: true\n")},
			event: created, why: "an object a configMapGenerator renders",
		},
		"useKustomize": {
			placement: &configv1alpha3.GitTargetPlacementSpec{UseKustomize: true},
			event:     created, why: "placement.useKustomize is on",
		},
		"placement.default": {
			placement: &configv1alpha3.GitTargetPlacementSpec{Default: "{namespace}/all.yaml"},
			event:     created, why: "placement.default is set",
		},
		"a read outside spec.path": {
			files: map[string]string{
				echoTarget + "/kustomization.yaml": kustomization("resources:\n- ../shared\n"),
				"shared/kustomization.yaml":        kustomization("resources:\n- cm.yaml\n"),
				"shared/cm.yaml":                   echoDocument("shared", "s"),
			},
			event: created, why: "the folder reads files outside spec.path", everywhere: true,
		},
		"a generator input outside spec.path": {
			files: map[string]string{
				echoTarget + "/kustomization.yaml": kustomization(
					"configMapGenerator:\n- name: g\n  files:\n  - ../shared/data.txt\n"),
				"shared/data.txt": "data\n",
			},
			event: created, why: "the folder reads files outside spec.path", everywhere: true,
		},
		"a folder that feeds a generator": {
			files: map[string]string{
				echoTarget + "/kustomization.yaml": kustomization("configMapGenerator:\n- name: g\n  files:\n  - data.txt\n"),
				echoTarget + "/data.txt":           "data\n",
			},
			event: created, why: "the folder feeds a configMapGenerator",
		},
		"an unsupported kustomization": {
			files: map[string]string{echoTarget + "/kustomization.yaml": kustomization(
				"secretGenerator:\n- name: s\n  literals:\n  - a=b\n")},
			event: created, why: "the folder holds a kustomization the writer does not model",
		},
		"a delete of an object no document holds": {
			files: map[string]string{
				echoTarget + "/kust/kustomization.yaml": kustomization("resources:\n- k.yaml\n"),
				echoTarget + "/kust/k.yaml":             echoDocument("k", "k1"),
			},
			event: deleted, why: "a delete of an object no document holds, in a folder with a kustomization",
		},
		"a new document at a taken path": {
			files: map[string]string{echoFile("fresh"): "note: not a manifest\n"},
			event: created, why: "a new document at a path that is taken",
		},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{
				echoTarget + "/README.md":                  "readme\n",
				echoTarget + "/" + gitTargetIgnoreFileName: "\n",
			}
			maps.Copy(files, tc.files)
			f := newEchoFixtureWith(t, "footprint-"+strings.ReplaceAll(name, " ", "-"),
				configv1alpha3.PruneOnEvent, map[string]string{"x": "x1"}, files)
			if tc.placement != nil {
				var target configv1alpha3.GitTarget
				require.NoError(t, f.worker.Client.Get(f.worker.ctx, keyOf(echoTarget), &target))
				target.Spec.Placement = tc.placement
				require.NoError(t, f.worker.Client.Update(f.worker.ctx, &target))
			}
			got := f.loop.proveEvents(echoTarget, "default", []Event{tc.event})
			assert.False(t, got.known())
			assert.Equal(t, tc.why, got.unknown)
			assert.Equal(t, tc.everywhere, got.everywhere)
			if !tc.everywhere {
				assert.Equal(t, echoTarget, got.folder, "an unknown inside the folder names it")
			}
		})
	}
}

func TestWindowAdmission_ACommitOutsideItsFootprintIsRefusedAndTheWorkerFallsBack(t *testing.T) {
	f := newAdmissionFixture(t, "admission-violation", nil)
	var asked []itypes.ResourceReference
	f.worker.resyncRecheck = func(target itypes.ResourceReference) { asked = append(asked, target) }
	head := gitIn(t, f.worker.repoPath(), "rev-parse", "HEAD")

	pendingWrite, err := f.worker.buildGroupedPendingWrite(f.worker.ctx, []Event{echoEvent("x", "x9")})
	require.NoError(t, err)
	rev, ok := f.loop.currentRevision(echoTarget, "default")
	require.True(t, ok)
	// A proof that names the wrong file, as a footprint bug would.
	pendingWrite.footprint = &footprint{paths: []string{echoFile("z")}, revision: rev}
	id := commitRequestID{Namespace: "default", Name: crName, UID: "uid-" + crName}
	pendingWrite.CommitRequest = &id

	err = f.worker.commitPendingWrites([]PendingWrite{*pendingWrite})
	var violation *footprintViolationError
	require.ErrorAs(t, err, &violation)
	assert.Equal(t, []string{echoFile("x")}, violation.outside)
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
	assert.Contains(t, res.Err.Error(), echoFile("x"), "the save says which path broke the footprint")
}

// TestWindowAdmission_AFallbackLeavesOneWindowOpen pins the fallback closing the windows the wrong
// rules admitted side by side: every one but the newest, oldest first, with footprint_fallback.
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
	violation := &footprintViolationError{outside: []string{echoFile("w")}, footprint: footprint{}}
	f.loop.settleFailed(len(f.loop.pendingWrites)-1, fmt.Errorf("%w: %w", errWriteFailed, violation))

	require.True(t, f.loop.singleWindow)
	assert.Equal(t, []string{"carol"}, authorsOf(f.loop.windows.all()), "at most one window stays open")
	require.Len(t, f.loop.pendingWrites, decided+2, "alice's and bob's windows are decided")
	assert.Equal(t, "alice", f.loop.pendingWrites[decided].Author(), "oldest first")
	assert.Equal(t, "bob", f.loop.pendingWrites[decided+1].Author())
	assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="footprint-fallback"`), 2)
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
	violation := &footprintViolationError{outside: []string{echoFile("w")}, footprint: footprint{}}
	f.loop.settleFailed(len(f.loop.pendingWrites)-1, fmt.Errorf("%w: %w", errWriteFailed, violation))
	f.loop.publishLoopState(0)

	assert.Equal(t, int64(1), gauge(telemetry.GaugeGitCommitWindowsOpen))
	assert.Equal(t, int64(1), gauge(telemetry.GaugeGitCommitWindowsSingle), "the fallback lasts")
}

func TestFootprint_OverlapUnionAndOutside(t *testing.T) {
	a := footprint{paths: []string{"a/1", "a/2"}}
	b := footprint{paths: []string{"b/1"}}
	everywhere := unknownEverywhere("why", footprintRevision{})
	inA := unknownIn("a", "why", footprintRevision{})
	inB := unknownIn("b", "why", footprintRevision{})
	inAB := unknownIn("ab", "why", footprintRevision{})
	inSub := unknownIn("a/sub", "why", footprintRevision{})
	inRoot := unknownIn("", "why", footprintRevision{})

	assert.False(t, a.overlaps(b))
	assert.True(t, a.overlaps(footprint{paths: []string{"a/2"}}))
	assert.True(t, a.overlaps(everywhere), "unknown everywhere overlaps everything")
	assert.True(t, everywhere.overlaps(footprint{}))
	assert.True(t, everywhere.overlaps(inB))
	assert.True(t, inA.overlaps(a), "unknown in a folder overlaps what is inside it")
	assert.True(t, a.overlaps(inA))
	assert.False(t, inA.overlaps(b), "and nothing outside it")
	assert.False(t, inA.overlaps(footprint{}))
	assert.False(t, inA.overlaps(inB), "sibling folders do not overlap")
	assert.False(t, inA.overlaps(inAB), "a folder is not a prefix of a sibling's name")
	assert.True(t, inA.overlaps(inSub), "nested folders do")
	assert.True(t, inSub.overlaps(inA))
	assert.True(t, inRoot.overlaps(b), "the root folder holds every path")
	assert.True(t, inRoot.overlaps(inB))

	assert.Equal(t, []string{"a/1", "a/2", "b/1"}, a.union(b).paths)
	assert.False(t, a.union(inA).known())
	assert.Equal(t, inA, a.union(inA))
	assert.Equal(t, inA, inA.union(a))
	assert.True(t, inA.union(everywhere).everywhere, "the wider unknown wins")
	assert.True(t, everywhere.union(inA).everywhere)

	assert.Equal(t, []string{"a/3"}, a.outside([]string{"a/1", "a/3"}))
	assert.Equal(t, []string{"b/1", "ab/1"}, inA.outside([]string{"a/1", "a/x/y", "b/1", "ab/1"}))
	assert.True(t, inA.checkable())
	assert.True(t, a.checkable())
	assert.False(t, everywhere.checkable(), "a footprint that reaches everywhere allows any commit")

	assert.Equal(t, "[a/1 a/2]", a.String())
	assert.Equal(t, "unknown everywhere: why", everywhere.String())
	assert.Equal(t, "unknown in a/: why", inA.String())
	assert.Equal(t, "unknown in /: why", inRoot.String())
	assert.Equal(t, "unproven", footprintString(nil))
}

// TestWindowAdmission_AGitTargetChangeClosesItsWindows pins the generation in a footprint's revision:
// a window proven under an older spec of its GitTarget closes before the next write is admitted
// beside it, with target_changed, whatever the new spec proves. With the generation left out, the
// index of the old spec was reused, and the windows stayed open side by side.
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
		"the open windows were proven under the old spec, and close before carol's write")
	for _, author := range []string{"alice", "bob"} {
		assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="target-changed" `+
			`"windowAuthor"="`+author+`"`), 1, author)
	}
	f.loop.pushPending()
	result, ok := outcome(t, f.worker)
	require.True(t, ok)
	assert.Equal(t, WindowClosedEarlyTargetChanged, result.WindowClosedEarly)
}

// TestWindowAdmission_APathChangeClosesOnlyThatTargetsWindows: team-b moves to another folder while
// alice's window in the echo target and bob's in team-b are open. The next write closes bob's window,
// proven of the old folder, and leaves alice's open.
func TestWindowAdmission_APathChangeClosesOnlyThatTargetsWindows(t *testing.T) {
	f := newAdmissionFixture(t, "admission-path-change", nil)
	reader := captureInfo(f.worker)
	bootstrapTeamB(f)
	f.writeBy("alice", "x", "x2")
	f.writeWindow(teamBEvent("bob", "b2"))
	require.Equal(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()))

	bumpGitTarget(f, "team-b", func(target *configv1alpha3.GitTarget) { target.Spec.Path = "team-b-moved" })
	f.writeBy("alice", "x", "x3")

	assert.Equal(t, []string{"alice"}, authorsOf(f.loop.windows.all()), "only team-b's window closes")
	assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="target-changed" `+
		`"windowAuthor"="bob"`), 1)
	assert.Empty(t, reader.matching(`"reason"="target-changed" "windowAuthor"="alice"`))
}

// TestWindowAdmission_AResetProvesTheOpenWindowsAgain pins the resets in a footprint's revision. A push
// from outside makes carol's held write a no-op and moves z's document in with x's; the replay onto
// it resets the checkout and commits nothing, so only the reset says the tree changed. The next write
// proves alice's and bob's windows again, finds both in one file, and closes them. With the resets left
// out, the index of the tree before the reset was reused, and both stayed open on one file.
func TestWindowAdmission_AResetProvesTheOpenWindowsAgain(t *testing.T) {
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
	// Proven on the tree carol's commit made, so only the reset below can make these proofs stale.
	f.writeBy("alice", "x", "x3")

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
	assert.Equal(t, []string{"dave"}, authorsOf(f.loop.windows.all()),
		"proven again on the tree the reset brought, alice's and bob's windows share a file")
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
