// SPDX-License-Identifier: Apache-2.0

package git

import (
	"slices"
	"strconv"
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
	seqTargetIdle = 5 * time.Second
	seqTargetMax  = time.Minute
	seqAttachWait = 5 * time.Second
	seqRequestMax = 2 * time.Second
	seqMessage    = "scale checkout to 6 for the peak (INC-4211)"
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

// annotated is alice's keyless write of the ConfigMap name to value, carrying seqMessage in
// configbutler.ai/commit-message, as the watch hands it over.
func (s *sequenceFixture) annotated(name, value string) {
	event := attributedEcho(name, value)
	event.Message, event.MessageFrom = seqMessage, MessageFromCommitMessage
	s.writeWindow(event)
}

// request is name, author's CommitRequest of key with the request defaults: CurrentOrNext, a 5s
// attachTimeout, a 2s maxDuration and no idle close. Its message is "save <name>".
func (s *sequenceFixture) request(name, author, key string) *AttachCommitRequest {
	return &AttachCommitRequest{
		Namespace: "default", Name: name, UID: "uid-" + name,
		Author: UserInfo{Username: author}, Attribution: AttributionResolved,
		GitTargetName: echoTarget, GitTargetNamespace: "default",
		ChangeKey: key, Message: "save " + name, Attach: configv1alpha3.AttachCurrentOrNext,
		AttachTimeout: seqAttachWait, MaxDuration: seqRequestMax,
	}
}

// save registers name, author's CommitRequest of key with the request defaults, as the controller sends
// it.
func (s *sequenceFixture) save(name, author, key string) *AttachCommitRequest {
	req := s.request(name, author, key)
	serviceAttach(s.loop, req)
	return req
}

// waiting reports whether req is registered, and has neither attached nor ended.
func (s *sequenceFixture) waiting(req *AttachCommitRequest) bool {
	_, ended := s.worker.LookupCommitRequestOutcome(req.Namespace, req.Name, req.UID)
	pcr, registered := s.loop.pendingCRs[req.id()]
	return registered && !ended && !pcr.attached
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

// seqCommit is a commit on main: its hash, author, message, the documents of the target's namespace it
// changed, and every path it changed.
type seqCommit struct {
	sha, author, message string
	files                []string
	allFiles             []string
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
		commit := seqCommit{sha: sha, author: gitIn(s.t, s.repoDir, "log", "-1", "--format=%an", sha),
			message: gitIn(s.t, s.repoDir, "log", "-1", "--format=%B", sha)}
		for _, file := range splitLines(gitIn(s.t, s.repoDir, "diff-tree", "--no-commit-id", "--name-only", "-r",
			sha)) {
			commit.allFiles = append(commit.allFiles, file)
			if strings.HasPrefix(file, echoTarget+"/default/") {
				commit.files = append(commit.files, file)
			}
		}
		commits = append(commits, commit)
	}
	return commits
}

// keepWriting keeps author's window open until until: a write of x every 4s from the start, within the
// GitTarget's 5s idle timeout.
func (s *sequenceFixture) keepWriting(author string, until time.Duration) {
	for n := 0; time.Duration(n)*4*time.Second <= until; n++ {
		s.at(time.Duration(n) * 4 * time.Second)
		s.writeAs(author, "", "x", "x"+strconv.Itoa(n))
	}
}

// S1: a key names the window it lands in, and does not keep its author's other writes out. A keyed
// write, then an unrelated keyless write, then a save of the key: one commit of both, under the save's
// message, closed by the save's 2s.
func TestSequence_S1_AKeylessWriteJoinsTheNamedChange(t *testing.T) {
	s := newSequenceFixture(t, "seq-s1")

	s.writeAs("alice", "a", "x", "x2")
	window := s.open()
	s.at(time.Second)
	s.writeAs("alice", "", "z", "z2")
	assert.Same(t, window, s.open(), "the keyless write joins the window of key a")
	s.at(2 * time.Second)
	save := s.save("save-a", "alice", "a")
	require.NotNil(t, window.pendingCR, "the save attaches at once")
	s.at(4*time.Second - time.Millisecond)
	assert.Same(t, window, s.open())
	s.at(4 * time.Second)
	assert.Empty(t, s.loop.windows.all(), "closed 2s after the attach")

	commits := s.published()
	require.Len(t, commits, 1)
	assert.Equal(t, "save save-a", commits[0].subject())
	assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
	assert.Equal(t, []string{echoFile("x"), echoFile("z")}, commits[0].files)
	result := s.result(save)
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	assert.Equal(t, commits[0].sha, result.CommitHash())
	assert.Empty(t, result.EarlierWindows)
}

// S2: kubectl apply sends a folder's writes in file order, keyless and keyed mixed when only some
// manifests carry the change-key annotation. Whatever the order, the apply is one window, named at its
// first keyed write, and one commit; it closes 5s after the last write.
func TestSequence_S2_AnApplyOfMixedWritesIsOneNamedWindowInAnyOrder(t *testing.T) {
	for name, keys := range map[string][]string{
		"keyless first": {"", "", "a"},
		"keyed between": {"", "a", ""},
		"keyed first":   {"a", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSequenceFixture(t, "seq-s2")
			objects := []string{"x", "z", "q"}
			for i, key := range keys {
				s.at(time.Duration(i) * 100 * time.Millisecond)
				s.writeAs("alice", key, objects[i], objects[i]+"7")
			}
			window := s.open()
			assert.Equal(t, "a", window.ChangeKey)

			var recorded []string
			for _, update := range s.recorder.of(window.name) {
				if update.Kind == WindowOpened || update.ChangeKey != "" {
					recorded = append(recorded, string(update.Kind)+" "+update.ChangeKey)
				}
			}
			first := slices.Index(keys, "a")
			if first == 0 {
				assert.Equal(t, []string{"Opened a"}, recorded, "opened under its key")
			} else {
				assert.Equal(t, []string{"Opened ", "Write a"}, recorded, "named by the write that carried the key")
			}

			s.at(200*time.Millisecond + seqTargetIdle - time.Millisecond)
			assert.Same(t, window, s.open())
			s.at(200*time.Millisecond + seqTargetIdle)
			reason, _ := s.closed(window.name)
			assert.Equal(t, configv1alpha3.CommitWindowCloseIdleTimeout, reason)
			commits := s.published()
			require.Len(t, commits, 1, "one apply, one commit")
			assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
			assert.ElementsMatch(t, []string{echoFile("x"), echoFile("z"), echoFile("q")}, commits[0].files)
		})
	}
}

// S3: a write of another key closes the author's window first (ChangeKeyChanged), which commits under
// the generated message. The save of the first key, made after that, waits for a window of its key and
// ends NoOpenWindow 5s after it was registered, listing the window that closed. With CommitEmpty its
// message is then recorded in an empty commit, after the change's commit.
func TestSequence_S3_AnotherKeyClosesTheWindowAndALateSaveFindsNone(t *testing.T) {
	for _, commitEmpty := range []bool{false, true} {
		t.Run("CommitEmpty="+strconv.FormatBool(commitEmpty), func(t *testing.T) {
			s := newSequenceFixture(t, "seq-s3")

			s.writeAs("alice", "a", "x", "x2")
			a := s.open()
			s.at(time.Second)
			s.writeAs("alice", "b", "z", "z2")
			b := s.open()
			require.NotEqual(t, a.name, b.name)
			reason, closedAt := s.closed(a.name)
			assert.Equal(t, configv1alpha3.CommitWindowCloseChangeKeyChanged, reason)
			assert.Equal(t, s.start.Add(time.Second), closedAt, "at b's write, not on a's idle timer")

			s.at(2 * time.Second)
			req := s.request("save-a", "alice", "a")
			req.CommitEmpty = commitEmpty
			serviceAttach(s.loop, req)
			assert.Nil(t, b.pendingCR, "a save of key a takes no window of key b")
			s.at(7*time.Second - time.Millisecond)
			assert.True(t, s.waiting(req), "it waits its attachTimeout for a window of a")
			s.at(7 * time.Second)

			commits := s.published()
			result := s.result(req)
			assert.Equal(t, FinalizeNoOpenWindow, result.Outcome, "her own window under b is no mismatch")
			assert.Equal(t, []WindowName{{Name: a.name, Namespace: "default"}}, result.EarlierWindows,
				"it lists the window of a that closed")
			assert.Nil(t, result.Window, "it attached to none")
			require.GreaterOrEqual(t, len(commits), 2)
			assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
			assert.Equal(t, []string{echoFile("x")}, commits[0].files)
			assert.NotEqual(t, "save save-a", commits[0].subject(), "a's commit has the generated message")
			assert.Equal(t, []string{"b"}, commits[1].trailer("Change"))
			assert.Equal(t, []string{echoFile("z")}, commits[1].files)
			if !commitEmpty {
				assert.Len(t, commits, 2)
				return
			}
			require.Len(t, commits, 3)
			assert.Equal(t, "save save-a", commits[2].subject(), "the message is recorded after a's commit")
			assert.Empty(t, commits[2].allFiles, "in an empty commit")
			assert.Equal(t, []string{"a"}, commits[2].trailer("Change"))
			assert.Equal(t, commits[2].sha, result.CommitHash())
		})
	}
}

// S4: a save without a key saves its author's open window, whatever its key, and finishes that window's
// change: it lists the change's earlier windows.
func TestSequence_S4_AKeylessSaveFinishesTheOpenChange(t *testing.T) {
	s := newSequenceFixture(t, "seq-s4")

	s.writeAs("alice", "a", "x", "x2")
	earlier := s.open()
	s.at(seqTargetIdle)
	require.Empty(t, s.loop.windows.all(), "the change split on its idle timer")
	s.at(6 * time.Second)
	s.writeAs("alice", "a", "z", "z2")
	window := s.open()
	s.at(7 * time.Second)
	save := s.save("save", "alice", "")
	require.NotNil(t, window.pendingCR, "the keyless save takes the window of key a")
	s.at(9 * time.Second)
	assert.Empty(t, s.loop.windows.all(), "closed 2s after the attach")

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, "save save", commits[1].subject())
	assert.Equal(t, []string{"a"}, commits[1].trailer("Change"))
	result := s.result(save)
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	assert.Equal(t, window.name, result.Window.Name)
	assert.Equal(t, []WindowName{{Name: earlier.name, Namespace: "default"}}, result.EarlierWindows,
		"it finished change a, earlier window included")
	assert.Empty(t, s.loop.changes.changes, "nothing of change a is left for a later save")
}

// S5: a save of a key, filed while its author's window has no key, attaches when a write names the
// window with that key, with the keyless writes before it. It does so only within its attachTimeout.
func TestSequence_S5_ASaveWaitsForTheWriteThatNamesTheWindow(t *testing.T) {
	t.Run("named within the attachTimeout", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s5")

		s.writeAs("alice", "", "x", "x2")
		window := s.open()
		s.at(time.Second)
		save := s.save("save-a", "alice", "a")
		assert.True(t, s.waiting(save), "a keyless window is not the window of key a yet")
		s.at(2 * time.Second)
		s.writeAs("alice", "a", "z", "z2")
		assert.Same(t, window, s.open(), "the keyed write named the window")
		require.NotNil(t, window.pendingCR, "and the save attached at that write")
		assert.Equal(t, save.Name, window.pendingCR.Name)
		s.at(4 * time.Second)

		commits := s.published()
		require.Len(t, commits, 1)
		assert.Equal(t, "save save-a", commits[0].subject())
		assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
		assert.Equal(t, []string{echoFile("x"), echoFile("z")}, commits[0].files)
		result := s.result(save)
		assert.Equal(t, s.start.Add(2*time.Second), result.Timing.AttachedAt)
	})

	t.Run("named after the attachTimeout", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s5-late")

		s.writeAs("alice", "", "x", "x2")
		window := s.open()
		s.at(time.Second)
		save := s.save("save-a", "alice", "a")
		s.at(4 * time.Second)
		s.writeAs("alice", "", "x", "x3")
		s.at(6 * time.Second)
		assert.Equal(t, FinalizeNoOpenWindow, s.result(save).Outcome, "it ran out at 6s")
		s.at(6*time.Second + 500*time.Millisecond)
		s.writeAs("alice", "a", "z", "z2")
		assert.Same(t, window, s.open())
		assert.Equal(t, "a", window.ChangeKey)
		assert.Nil(t, window.pendingCR, "the late write names the window, which no save takes")
		s.at(6*time.Second + 500*time.Millisecond + seqTargetIdle)

		commits := s.published()
		require.Len(t, commits, 1)
		assert.NotEqual(t, "save save-a", commits[0].subject(), "the generated message")
		assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
	})
}

// S6: a write's message files a save for the window it opens; a later write that names the window keeps
// it with that save, which commits under the write's message with the window's Change trailer. A person's
// save of that key, waiting when the window takes it, is refused: the filed save holds the window.
func TestSequence_S6_AFiledSaveKeepsItsWindowWhenAWriteNamesIt(t *testing.T) {
	s := newSequenceFixture(t, "seq-s6")

	s.annotated("x", "x2")
	window := s.open()
	require.Len(t, s.filer.filed, 1)
	assert.Empty(t, s.filer.filed[0].ChangeKey, "filed before the window had a key")
	s.at(500 * time.Millisecond)
	person := s.save("person", "alice", "a")
	require.True(t, s.waiting(person), "precondition: the person's save waits for a window of a")

	s.at(time.Second)
	s.writeAs("alice", "a", "z", "z2")
	assert.Same(t, window, s.open(), "the keyed write named the window")
	assert.Equal(t, "a", window.ChangeKey)
	assert.True(t, window.awaitsFiledRequest(), "it stays the filed save's")
	assert.Equal(t, FinalizeSaveInProgress, s.result(person).Outcome,
		"the person's save of a would have taken it, and is refused")

	s.at(2 * time.Second)
	filed := s.arrive(s.filer.filed[0])
	require.NotNil(t, window.pendingCR)
	assert.Equal(t, filed.Name, window.pendingCR.Name)
	s.at(4 * time.Second)

	commits := s.published()
	require.Len(t, commits, 1)
	assert.Equal(t, seqMessage, commits[0].subject(), "the write's message")
	assert.Equal(t, []string{"a"}, commits[0].trailer("Change"), "and the key the window took")
	assert.Equal(t, []string{"default/" + filed.Name + " " + filed.UID}, commits[0].trailer("Commit-Request"))
	assert.Equal(t, []string{echoFile("x"), echoFile("z")}, commits[0].files)
	assert.Equal(t, FinalizeCommitted, s.result(filed).Outcome)
}

// S7: in a shared target (otherAuthors "Join"), a non-participant's Next closes nothing, so it cannot cut
// other people's commit. Bob's first write, of the object Alice's window holds, then joins it, earlier
// work included, and his save attaches to it. His save's timers replace the target's from the attach: a window Alice opened
// 59s earlier closes at 61s, past the target's 1m.
func TestSequence_S7_ANonParticipantsNextClosesNothingInAJoinedWindow(t *testing.T) {
	s := newSequenceFixture(t, "seq-s7")
	bumpGitTarget(s.echoFixture, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Commit = sharedCommit()
	})

	s.keepWriting("alice", 56*time.Second)
	window := s.open()
	s.at(58 * time.Second)
	next := s.request("bob-next", "bob", "")
	next.Attach = configv1alpha3.AttachNext
	serviceAttach(s.loop, next)
	assert.Same(t, window, s.open(), "bob's Next closed nothing")
	assert.True(t, s.waiting(next))

	s.at(59 * time.Second)
	s.writeAs("bob", "", "x", "x-bob")
	assert.Same(t, window, s.open(), "bob's write of x joined alice's window")
	require.NotNil(t, window.pendingCR, "and his save attached to it")
	assert.Equal(t, next.Name, window.pendingCR.Name)
	s.at(seqTargetMax + time.Second - time.Millisecond)
	assert.Same(t, window, s.open(), "open past the target's 1m")
	s.at(seqTargetMax + time.Second)
	_, closedAt := s.closed(window.name)
	assert.Equal(t, s.start.Add(61*time.Second), closedAt)

	commits := s.published()
	require.Len(t, commits, 1)
	assert.Equal(t, "alice", commits[0].author, "the first writer authors the commit")
	assert.Equal(t, "save bob-next", commits[0].subject())
	assert.Equal(t, []string{"bob <bob@noreply.cluster.local>"}, commits[0].trailer("Co-authored-by"))
	assert.Equal(t, []string{echoFile("x")}, commits[0].files, "with alice's earlier work")
}

// S8: in a shared target, a waiting save holds no window. Bob's save, made before he wrote anything,
// waits; Alice's save attaches to the window she is in; Bob's ends WindowMismatch 5s after it was
// registered, since a window he was not in was open.
func TestSequence_S8_AWaitingSaveOfANonParticipantBlocksNobody(t *testing.T) {
	s := newSequenceFixture(t, "seq-s8")
	bumpGitTarget(s.echoFixture, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Commit = sharedCommit()
	})

	s.writeAs("alice", "", "x", "x2")
	window := s.open()
	s.at(time.Second)
	bobs := s.save("bob-save", "bob", "")
	assert.True(t, s.waiting(bobs), "bob wrote nothing in the window")
	s.at(2 * time.Second)
	alices := s.save("alice-save", "alice", "")
	require.NotNil(t, window.pendingCR, "alice's save is not held up by bob's")
	assert.Equal(t, alices.Name, window.pendingCR.Name)
	s.at(4 * time.Second)
	assert.Empty(t, s.loop.windows.all())
	s.at(6*time.Second - time.Millisecond)
	assert.True(t, s.waiting(bobs))
	s.at(6 * time.Second)

	commits := s.published()
	require.Len(t, commits, 1)
	assert.Equal(t, "save alice-save", commits[0].subject())
	assert.Empty(t, commits[0].trailer("Co-authored-by"))
	assert.Equal(t, FinalizeCommitted, s.result(alices).Outcome)
	assert.Equal(t, FinalizeWindowMismatch, s.result(bobs).Outcome)
}

// S9: two tabs of one person, keys a and b. When their deliveries overlap (write a, write b, save a, save
// b), b's write closes a's window under the generated message; save a waits for another window of a and
// ends NoOpenWindow, listing that window; save b, of another key, does not take turns with it, attaches
// to b's window and commits under its message. When each save follows its own write, both commits get
// their messages.
func TestSequence_S9_TwoTabsOfOnePerson(t *testing.T) {
	t.Run("deliveries overlap", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s9-overlap")

		s.writeAs("alice", "a", "x", "x2")
		a := s.open()
		s.at(100 * time.Millisecond)
		s.writeAs("alice", "b", "z", "z2")
		b := s.open()
		s.at(200 * time.Millisecond)
		saveA := s.save("save-a", "alice", "a")
		s.at(300 * time.Millisecond)
		saveB := s.save("save-b", "alice", "b")
		assert.True(t, s.waiting(saveA))
		require.NotNil(t, b.pendingCR, "save b attaches: saves of different keys do not take turns")
		assert.Equal(t, saveB.Name, b.pendingCR.Name)
		s.at(5*time.Second + 200*time.Millisecond)

		commits := s.published()
		require.Len(t, commits, 2)
		assert.NotEqual(t, "save save-a", commits[0].subject(), "a's window commits under the generated message")
		assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
		assert.Equal(t, "save save-b", commits[1].subject())
		assert.Equal(t, []string{"b"}, commits[1].trailer("Change"))
		resultA := s.result(saveA)
		assert.Equal(t, FinalizeNoOpenWindow, resultA.Outcome)
		assert.Equal(t, []WindowName{{Name: a.name, Namespace: "default"}}, resultA.EarlierWindows)
		assert.Equal(t, FinalizeCommitted, s.result(saveB).Outcome)
	})

	t.Run("each save follows its write", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s9-ordered")

		s.writeAs("alice", "a", "x", "x2")
		saveA := s.save("save-a", "alice", "a")
		s.at(100 * time.Millisecond)
		s.writeAs("alice", "b", "z", "z2")
		saveB := s.save("save-b", "alice", "b")
		s.at(3 * time.Second)

		commits := s.published()
		require.Len(t, commits, 2)
		assert.Equal(t, "save save-a", commits[0].subject())
		assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
		assert.Equal(t, "save save-b", commits[1].subject())
		assert.Equal(t, []string{"b"}, commits[1].trailer("Change"))
		resultA := s.result(saveA)
		assert.Equal(t, FinalizeCommitted, resultA.Outcome)
		assert.Equal(t, WindowClosedEarlyChangeKeyChanged, resultA.WindowClosedEarly,
			"a's save is told b's write cut its window short")
		assert.Equal(t, FinalizeCommitted, s.result(saveB).Outcome)
	})
}

// S10: a save created from a write's message is timed as any CommitRequest. Filing it holds nothing:
// until its request attaches, the window runs on the GitTarget's timers. The attach replaces them with
// the request's, whose 2s run from the attach.
func TestSequence_S10_AFiledSaveIsTimedAsAnyCommitRequest(t *testing.T) {
	t.Run("a write with the same message within the request's maxDuration is in its commit", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s10-one")

		s.annotated("x", "x2")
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
		s.annotated("z", "z2")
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
		assert.Equal(t, commits[0].sha, result.CommitHash())
		assert.Equal(t, s.start.Add(time.Second), result.Timing.AttachedAt)
		assert.False(t, result.FiledWindowClosed, "it attached to its window")
	})

	t.Run("a write with the same message after the request's maxDuration is a second commit", func(t *testing.T) {
		s := newSequenceFixture(t, "seq-s10-two")

		s.annotated("x", "x2")
		first := s.open()
		s.at(time.Second)
		firstSave := s.arrive(s.filer.filed[0])
		s.at(3 * time.Second)
		assert.Empty(t, s.loop.windows.all(), "closed 2s after the attach")

		s.at(4 * time.Second)
		s.annotated("z", "z2")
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
		assert.Equal(t, commits[0].sha, s.result(firstSave).CommitHash())
		assert.Equal(t, commits[1].sha, s.result(secondSave).CommitHash())
	})
}

// S11: filing restarts no deadline. A message written just before the GitTarget's maxDuration runs out
// does not keep the window open for its request: the window closes at 1m under the write's message, and
// the request, when it arrives, takes that commit. A request that attaches before then runs its own 2s
// from the attach, past the GitTarget's 1m, as any request does (S7).
func TestSequence_S11_FilingRestartsNoDeadline(t *testing.T) {
	// keepWriting keeps the window open for 56s, then writes z with a message at 59.9s.
	keepWriting := func(s *sequenceFixture) *openWindow {
		s.keepWriting("alice", 56*time.Second)
		window := s.open()
		require.Equal(t, s.start, window.openedAt, "the writes kept one window open for 56s")
		s.at(59*time.Second + 900*time.Millisecond)
		s.annotated("z", "z2")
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
		assert.Equal(t, commits[0].sha, result.CommitHash())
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
		assert.Equal(t, commits[0].sha, s.result(filed).CommitHash())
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

	s.annotated("x", "x2")
	assert.Empty(t, s.loop.windows.all(), "the write's window closed at once")
	s.annotated("z", "z2")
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
		assert.Equal(t, commits[i].sha, result.CommitHash(), "each request takes its own window's commit")
		assert.Empty(t, commits[i].trailer("Commit-Request"), "made before the request existed")
		assert.True(t, result.FiledWindowClosed, req.Name)
	}
}
