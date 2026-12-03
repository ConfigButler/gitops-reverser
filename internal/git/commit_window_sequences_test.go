// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// The tests here are the sequences of docs/design/commit-window-grouping.md ("Sequences"), one test per
// row, named after it. Each runs on the timers the row states: the GitTarget's defaults (idleTimeout 5s,
// maxDuration 1m) and a CommitRequest's defaults (attachTimeout 5s, maxDuration 2s from the attach, no
// idle close), on a clock the test steps. A row's outcome is asserted where a person would see it: the
// commits on main, with their messages, trailers and files; each request's outcome; and each window's
// record, with its close reason.

const (
	seqTargetIdle   = 5 * time.Second
	seqTargetMax    = time.Minute
	seqAttachWait   = 5 * time.Second
	seqRequestMax   = 2 * time.Second
	seqMessage      = "scale checkout to 6 for the peak (INC-4211)"
	seqOtherMessage = "fix: the checkout image (INC-4212)"
)

// sequenceFixture is a filing fixture on the GitTarget's default timers, with a clock the test steps
// and a recorder of every window decision.
type sequenceFixture struct {
	*echoFixture

	t        *testing.T
	filer    *recordingFiler
	clock    *testClock
	recorder *recordingRecorder
	// start is when the sequence starts, on the worker's clock; base is main before it.
	start time.Time
	base  string
}

func newSequenceFixture(t *testing.T, slug string) *sequenceFixture {
	t.Helper()
	f, filer := newFilingFixture(t, slug)
	f.loop.pushPending() // the folder's bootstrap commit, so main is where the sequence starts
	clock := useTestClock(f.worker)
	f.loop.defaultWindow = commitWindowDefaults{idleTimeout: seqTargetIdle, maxDuration: seqTargetMax}
	recorder := &recordingRecorder{}
	f.worker.windowRecorder = recorder
	return &sequenceFixture{
		echoFixture: f, t: t, filer: filer, clock: clock, recorder: recorder,
		start: clock.Now(), base: gitIn(t, f.repoDir, "rev-parse", "main"),
	}
}

// at steps the worker's clock to d after the start of the sequence, and delivers the wake of every
// timer the worker armed for a moment up to then, as its loop would.
func (s *sequenceFixture) at(d time.Duration) {
	s.t.Helper()
	now := s.start.Add(d)
	require.False(s.t, now.Before(s.clock.Now()), "the sequence's clock runs forward")
	s.clock.advance(now.Sub(s.clock.Now()))
	timerWake(s.loop)
}

// write is alice's keyless write of the ConfigMap name to value, carrying message (none when empty),
// as the watch hands it over.
func (s *sequenceFixture) write(message, name, value string) {
	event := attributedEcho(name, value)
	if message != "" {
		event.Message, event.MessageFrom = message, MessageFromCommitMessage
	}
	s.writeWindow(event)
}

// arrive registers the CommitRequest the operator created for filing, with the request defaults, as
// the controller sends it once its watch sees it.
func (s *sequenceFixture) arrive(filing SaveFiling) *AttachCommitRequest {
	req := &AttachCommitRequest{
		Namespace: "default", Name: filing.Window, UID: "uid-" + filing.Window,
		Author: filing.Author, Attribution: AttributionResolved,
		GitTargetName: filing.GitTargetName, GitTargetNamespace: filing.GitTargetNamespace,
		ChangeKey: filing.ChangeKey, Message: filing.Message, Window: filing.Window,
		Attach: configv1alpha3.AttachCurrentOrNext, AttachTimeout: seqAttachWait, MaxDuration: seqRequestMax,
	}
	serviceAttach(s.loop, req)
	return req
}

// result is how req ended; it must have.
func (s *sequenceFixture) result(req *AttachCommitRequest) FinalizeResult {
	s.t.Helper()
	result, ok := s.worker.LookupCommitRequestOutcome(req.Namespace, req.Name, req.UID)
	require.True(s.t, ok, "%s has ended", req.Name)
	require.NoError(s.t, result.Err, req.Name)
	return result
}

// open is the only open window; there must be one.
func (s *sequenceFixture) open() *openWindow {
	s.t.Helper()
	all := s.loop.windows.all()
	require.Len(s.t, all, 1, "one open window")
	return all[0]
}

// closed is the close reason and time each window's record shows, by window name.
func (s *sequenceFixture) closed(name string) (configv1alpha3.CommitWindowCloseReason, time.Time) {
	s.t.Helper()
	for _, update := range s.recorder.of(name) {
		if update.Kind == WindowClosed {
			return update.CloseReason, update.At
		}
	}
	s.t.Fatalf("window %s never closed", name)
	return "", time.Time{}
}

// seqCommit is a commit on main: its hash, its message, and the documents it changed.
type seqCommit struct {
	sha, message string
	files        []string
}

// subject is the first line of the commit's message.
func (c seqCommit) subject() string { return strings.SplitN(c.message, "\n", 2)[0] }

// trailer is every value of the commit's trailer key, in order.
func (c seqCommit) trailer(key string) []string {
	var values []string
	for _, line := range strings.Split(c.message, "\n") {
		if value, ok := strings.CutPrefix(line, key+": "); ok {
			values = append(values, value)
		}
	}
	return values
}

// published pushes what the worker holds, and returns the commits main gained since the start of the
// sequence, oldest first.
func (s *sequenceFixture) published() []seqCommit {
	s.t.Helper()
	s.loop.pushPending()
	var commits []seqCommit
	for _, sha := range splitLines(gitIn(s.t, s.repoDir, "rev-list", "--reverse", s.base+"..main")) {
		commit := seqCommit{sha: sha, message: gitIn(s.t, s.repoDir, "log", "-1", "--format=%B", sha)}
		for _, file := range splitLines(gitIn(s.t, s.repoDir, "diff-tree", "--no-commit-id", "--name-only", "-r",
			sha)) {
			if strings.HasPrefix(file, echoTarget+"/default/") {
				commit.files = append(commit.files, file)
			}
		}
		commits = append(commits, commit)
	}
	return commits
}

// S10: a save created from a write's message is timed as any CommitRequest. Filing it holds nothing:
// until its request attaches, the window runs on the GitTarget's timers. The attach replaces them with
// the request's, whose 2s run from the attach.
func TestSequence_S10_AFiledSaveIsTimedAsAnyCommitRequest(t *testing.T) {
	t.Run("a write with the same message within the request's maxDuration is in its commit", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s10-one")

		s.write(seqMessage, "x", "x2")
		window := s.open()
		require.Len(t, s.filer.filed, 1, "the write's message files a save")
		assert.Equal(t, window.name, s.filer.filed[0].Window, "for the window the write opened")
		assert.False(t, window.timers.noIdle, "filing holds nothing: the GitTarget's idle timeout runs")
		assert.Equal(t, seqTargetIdle, window.timers.idle)
		assert.Equal(t, s.start.Add(seqTargetMax), window.timers.maxAt, "and its maxDuration, from the open")
		assert.Equal(t, configv1alpha3.CommitWindowTimerSourceDefault, window.timerSources.IdleSource)
		assert.Equal(t, configv1alpha3.CommitWindowTimerSourceDefault, window.timerSources.MaxSource)

		s.at(time.Second)
		filed := s.arrive(s.filer.filed[0])
		require.NotNil(t, window.pendingCR, "the request attaches when it arrives")
		assert.Equal(t, filed.Name, window.pendingCR.Name)
		assert.True(t, window.timers.noIdle, "the request's timers replace the GitTarget's: no idle close")
		assert.Equal(t, s.start.Add(time.Second+seqRequestMax), window.timers.maxAt, "2s from the attach")
		assert.Equal(t, configv1alpha3.CommitWindowTimerSourceCommitRequest, window.timerSources.MaxSource)

		s.at(2 * time.Second)
		s.write(seqMessage, "z", "z2")
		assert.Same(t, window, s.open(), "a write with the same message joins the window")
		assert.Len(t, s.filer.filed, 1, "and files nothing more")

		s.at(2*time.Second + 999*time.Millisecond)
		assert.Same(t, window, s.open(), "open until 2s after the attach")
		s.at(3 * time.Second)
		assert.Empty(t, s.loop.windows.all(), "closed 2s after the attach")
		reason, closedAt := s.closed(window.name)
		assert.Equal(t, configv1alpha3.CommitWindowCloseMaxDuration, reason)
		assert.Equal(t, s.start.Add(3*time.Second), closedAt)

		commits := s.published()
		require.Len(t, commits, 1, "one window, one commit")
		assert.Equal(t, seqMessage, commits[0].subject())
		assert.Equal(t, []string{echoFile("x"), echoFile("z")}, commits[0].files)
		assert.Equal(t, []string{"default/" + filed.Name + " " + filed.UID}, commits[0].trailer("Commit-Request"))
		result := s.result(filed)
		assert.Equal(t, FinalizeCommitted, result.Outcome)
		assert.Equal(t, commits[0].sha, result.Commit)
		assert.Equal(t, s.start.Add(time.Second), result.Timing.AttachedAt)
		assert.False(t, result.FiledWindowClosed, "it attached to its window")
	})

	t.Run("a write with the same message after the request's maxDuration is a second commit", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s10-two")

		s.write(seqMessage, "x", "x2")
		first := s.open()
		s.at(time.Second)
		firstSave := s.arrive(s.filer.filed[0])
		s.at(3 * time.Second)
		assert.Empty(t, s.loop.windows.all(), "closed 2s after the attach")

		s.at(4 * time.Second)
		s.write(seqMessage, "z", "z2")
		second := s.open()
		assert.NotEqual(t, first.name, second.name, "the write opens the next window")
		require.Len(t, s.filer.filed, 2, "and files a save of its own")
		assert.Equal(t, second.name, s.filer.filed[1].Window)
		secondSave := s.arrive(s.filer.filed[1])
		s.at(4*time.Second + seqRequestMax)

		commits := s.published()
		require.Len(t, commits, 2, "two commits with the same message")
		for i, c := range commits {
			assert.Equal(t, seqMessage, c.subject(), "commit %d", i)
		}
		assert.Equal(t, []string{echoFile("x")}, commits[0].files)
		assert.Equal(t, []string{echoFile("z")}, commits[1].files)
		assert.Equal(t, commits[0].sha, s.result(firstSave).Commit)
		assert.Equal(t, commits[1].sha, s.result(secondSave).Commit)
	})
}

// S11: filing restarts no deadline. A message written just before the GitTarget's maxDuration runs out
// does not keep the window open for its request: the window closes at 1m under the write's message, and
// the request, when it arrives, takes that commit. A request that attaches before then runs its own 2s
// from the attach, past the GitTarget's 1m, as any request does (S7).
func TestSequence_S11_FilingRestartsNoDeadline(t *testing.T) {
	// keepWriting writes x every 4s from the start up to 56s, so the idle timeout never closes the window.
	keepWriting := func(s *sequenceFixture) *openWindow {
		s.write("", "x", "x0")
		window := s.open()
		for n := 1; n <= 14; n++ {
			s.at(time.Duration(n) * 4 * time.Second)
			s.write("", "x", "x"+string(rune('a'+n)))
		}
		require.Same(t, window, s.open(), "the writes kept one window open for 56s")
		s.at(59*time.Second + 900*time.Millisecond)
		s.write(seqMessage, "z", "z2")
		require.Same(t, window, s.open(), "the write with the message joins it")
		require.Len(t, s.filer.filed, 1)
		assert.Equal(t, s.start.Add(seqTargetMax), window.timers.maxAt, "its deadline did not move")
		return window
	}

	t.Run("the GitTarget's maxDuration closes the window before the request attaches", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s11-closed")
		window := keepWriting(s)

		s.at(seqTargetMax)
		assert.Empty(t, s.loop.windows.all(), "closed at the GitTarget's 1m")
		reason, closedAt := s.closed(window.name)
		assert.Equal(t, configv1alpha3.CommitWindowCloseMaxDuration, reason)
		assert.Equal(t, s.start.Add(seqTargetMax), closedAt)

		s.at(seqTargetMax + time.Second)
		filed := s.arrive(s.filer.filed[0])
		commits := s.published()
		require.Len(t, commits, 1)
		assert.Equal(t, seqMessage, commits[0].subject(), "the window commits under the write's message")
		assert.Equal(t, []string{echoFile("x"), echoFile("z")}, commits[0].files)
		assert.Empty(t, commits[0].trailer("Commit-Request"), "the commit was made before the request existed")
		result := s.result(filed)
		assert.Equal(t, FinalizeCommitted, result.Outcome, "the request takes that commit")
		assert.Equal(t, commits[0].sha, result.Commit)
		assert.True(t, result.FiledWindowClosed, "its window closed before it arrived")
		assert.Empty(t, result.WindowClosedEarly, "the window's own timer closed it")
	})

	t.Run("a request that attaches before 1m runs its 2s from the attach", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s11-attached")
		window := keepWriting(s)

		attachAt := 59*time.Second + 950*time.Millisecond
		s.at(attachAt)
		filed := s.arrive(s.filer.filed[0])
		require.NotNil(t, window.pendingCR)
		s.at(seqTargetMax + time.Second)
		assert.Same(t, window, s.open(), "open past the GitTarget's 1m: the request's timers replaced it")
		s.at(attachAt + seqRequestMax)
		assert.Empty(t, s.loop.windows.all())
		_, closedAt := s.closed(window.name)
		assert.Equal(t, s.start.Add(attachAt+seqRequestMax), closedAt)

		commits := s.published()
		require.Len(t, commits, 1)
		assert.Equal(t, seqMessage, commits[0].subject())
		assert.Equal(t, commits[0].sha, s.result(filed).Commit)
	})
}

// S12: with idleTimeout "0s" every write is a commit of its own, annotated or not. A folder applied with
// one message on every manifest is a commit per write, each under the message, and each with a request
// of its own: every window closes before its request can attach, and each request takes its window's
// commit.
func TestSequence_S12_AZeroIdleTimeoutCommitsEachAnnotatedWriteAlone(t *testing.T) {
	s := newSequenceFixture(t, "seq-s12")
	bumpGitTarget(s.echoFixture, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Commit = &configv1alpha3.GitTargetCommitSpec{Window: &configv1alpha3.CommitWindowSettings{
			IdleTimeout: &metav1.Duration{},
		}}
	})

	s.write(seqMessage, "x", "x2")
	assert.Empty(t, s.loop.windows.all(), "the write's window closed at once")
	s.write(seqMessage, "z", "z2")
	assert.Empty(t, s.loop.windows.all())
	require.Len(t, s.filer.filed, 2, "a save per window")
	require.NotEqual(t, s.filer.filed[0].Window, s.filer.filed[1].Window)
	for _, filing := range s.filer.filed {
		reason, _ := s.closed(filing.Window)
		assert.Equal(t, configv1alpha3.CommitWindowCloseIdleTimeout, reason, filing.Window)
	}

	first, second := s.arrive(s.filer.filed[0]), s.arrive(s.filer.filed[1])
	commits := s.published()
	require.Len(t, commits, 2, "a commit per write")
	assert.Equal(t, seqMessage, commits[0].subject())
	assert.Equal(t, seqMessage, commits[1].subject())
	assert.Equal(t, []string{echoFile("x")}, commits[0].files)
	assert.Equal(t, []string{echoFile("z")}, commits[1].files)
	for i, req := range []*AttachCommitRequest{first, second} {
		result := s.result(req)
		assert.Equal(t, FinalizeCommitted, result.Outcome, req.Name)
		assert.Equal(t, commits[i].sha, result.Commit, "each request takes its own window's commit")
		assert.Empty(t, commits[i].trailer("Commit-Request"), "made before the request existed")
		assert.True(t, result.FiledWindowClosed, req.Name)
	}
}
