// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// The tests here are the Join sequences of docs/design/commit-window-grouping.md ("Several people,
// otherAuthors: Join"), one test per row, and the rows of spec.commit.window.concurrency "Serial". Under
// Join, another person's write joins a window only when it is related to it: by its change key, or by
// an object the window holds under a key that agrees. Every object of the fixture is a file of its own,
// so footprints are proven, except where a row says otherwise.

// newJoinSequence is a sequence fixture whose GitTarget lets related writes join (otherAuthors "Join").
func newJoinSequence(t *testing.T, slug string) *sequenceFixture {
	t.Helper()
	s := newSequenceFixture(t, slug)
	bumpGitTarget(s.echoFixture, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Commit = sharedCommit()
	})
	return s
}

// carryingAs is author's write of the ConfigMap name to value, carrying message in
// configbutler.ai/commit-message.
func (s *sequenceFixture) carryingAs(author, name, value, message string) {
	event := carrying(attributedEcho(name, value), message, MessageFromCommitMessage)
	event.UserInfo.Username = author
	event.Requests[0].Username = author
	s.writeWindow(event)
}

// windowOf is the open window author is in; there must be one.
func (s *sequenceFixture) windowOf(author string) *openWindow {
	s.t.Helper()
	for _, w := range s.loop.windows.all() {
		if w.participates(author) {
			return w
		}
	}
	s.t.Fatalf("%s is in no open window", author)
	return nil
}

// documentIn is the document of the ConfigMap object as the commit left it.
func (s *sequenceFixture) documentIn(commit seqCommit, object string) string {
	s.t.Helper()
	return gitIn(s.t, s.repoDir, "show", commit.sha+":"+echoFile(object)) + "\n"
}

// closeReasonOf is the close reason the window's record shows, "" while it is open.
func (s *sequenceFixture) closeReasonOf(w *openWindow) configv1alpha3.CommitWindowCloseReason {
	for _, update := range s.recorder.of(w.name) {
		if update.Kind == WindowClosed {
			return update.CloseReason
		}
	}
	return ""
}

// J1: a stranger's unrelated edit stays out of a named change, and so does their save.
func TestSequence_J1_AnUnrelatedEditStaysOutOfANamedChange(t *testing.T) {
	s := newJoinSequence(t, "seq-j1")

	s.writeAs("alice", "fix-db", "x", "x2")
	s.at(time.Second)
	s.writeAs("carol", "", "z", "z2")
	assert.Len(t, s.loop.windows.all(), 2, "carol opened a window of her own")
	s.at(2 * time.Second)
	carols := s.save("carol-save", "carol", "")
	s.at(3 * time.Second)
	alices := s.save("alice-save", "alice", "fix-db")
	s.at(4 * time.Second) // carol's save closes her window 2s after it attached, then alice's
	s.at(5 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, "carol", commits[0].author)
	assert.Equal(t, "save carol-save", commits[0].subject())
	assert.Equal(t, []string{echoFile("z")}, commits[0].files)
	assert.Empty(t, commits[0].trailer("Change"))
	assert.Equal(t, "alice", commits[1].author)
	assert.Equal(t, "save alice-save", commits[1].subject())
	assert.Equal(t, []string{echoFile("x")}, commits[1].files)
	assert.Equal(t, []string{"fix-db"}, commits[1].trailer("Change"))
	assert.Empty(t, commits[1].trailer("Co-authored-by"))
	assert.Equal(t, FinalizeCommitted, s.result(carols).Outcome)
	assert.Equal(t, FinalizeCommitted, s.result(alices).Outcome)
}

// J2: two named changes in different files collect side by side, and cut each other nowhere.
func TestSequence_J2_TwoNamedChangesCollectSideBySide(t *testing.T) {
	s := newJoinSequence(t, "seq-j2")

	for i := range 6 {
		s.at(time.Duration(i) * time.Second)
		if i%2 == 0 {
			s.writeAs("alice", "a", "x", fmt.Sprintf("x-%d", i))
		} else {
			s.writeAs("dave", "b", "z", fmt.Sprintf("z-%d", i))
		}
	}
	s.at(20 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
	assert.Equal(t, []string{echoFile("x")}, commits[0].files)
	assert.Equal(t, []string{"b"}, commits[1].trailer("Change"))
	assert.Equal(t, []string{echoFile("z")}, commits[1].files)
	assert.Equal(t, []configv1alpha3.CommitWindowCloseReason{
		configv1alpha3.CommitWindowCloseIdleTimeout, configv1alpha3.CommitWindowCloseIdleTimeout,
	}, closeReasonsOf(s.recorder))
}

// J3: a change key is one change, whoever writes it and whatever object they touch.
func TestSequence_J3_AKeyJoinsAcrossObjects(t *testing.T) {
	s := newJoinSequence(t, "seq-j3")

	s.writeAs("alice", "k", "x", "x2")
	s.at(time.Second)
	s.writeAs("bob", "k", "z", "z2")
	window := s.open()
	assert.Equal(t, []string{"bob"}, coAuthorsOf(window))
	s.at(2 * time.Second)
	save := s.save("alice-save", "alice", "k")
	s.at(4 * time.Second)

	commits := s.published()
	require.Len(t, commits, 1)
	assert.Equal(t, "alice", commits[0].author)
	assert.Equal(t, "save alice-save", commits[0].subject())
	assert.Equal(t, []string{echoFile("x"), echoFile("z")}, commits[0].files)
	assert.Equal(t, []string{"bob <bob@noreply.cluster.local>"}, commits[0].trailer("Co-authored-by"))
	assert.Equal(t, FinalizeCommitted, s.result(save).Outcome)
}

// J4: two people editing one object, neither with a key, share its window.
func TestSequence_J4_TheSameObjectJoins(t *testing.T) {
	s := newJoinSequence(t, "seq-j4")

	s.writeAs("alice", "", "x", "x2")
	s.at(time.Second)
	s.writeAs("bob", "", "x", "x3")
	s.open()
	s.at(6*time.Second - time.Millisecond)
	s.open()
	s.at(6 * time.Second)

	commits := s.published()
	require.Len(t, commits, 1)
	assert.Equal(t, "alice", commits[0].author)
	assert.Equal(t, []string{"bob <bob@noreply.cluster.local>"}, commits[0].trailer("Co-authored-by"))
}

// J5: one object under two different keys is two changes: in a folder that proves its files, the
// window that holds it closes first, with path_conflict.
func TestSequence_J5_DifferentKeysOnOneObjectNeverJoin(t *testing.T) {
	s := newJoinSequence(t, "seq-j5")

	s.writeAs("alice", "a", "x", "x2")
	alices := s.open()
	s.at(time.Second)
	s.writeAs("bob", "b", "x", "x3")
	assert.Equal(t, configv1alpha3.CommitWindowClosePathConflict, s.closeReasonOf(alices))
	assert.Equal(t, "bob", s.open().Author)
	assert.Empty(t, s.open().coAuthors)
	s.at(10 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, []string{"a"}, commits[0].trailer("Change"))
	assert.Equal(t, []string{"b"}, commits[1].trailer("Change"))
}

// J6: where writes cannot be proven apart (here a placement template, as a kustomize folder or a file
// of several objects), unrelated writes never join: the open window closes first, as under Separate.
func TestSequence_J6_AnUnprovenLayoutClosesAndNeverJoins(t *testing.T) {
	s := newJoinSequence(t, "seq-j6")
	bumpGitTarget(s.echoFixture, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Placement = &configv1alpha3.GitTargetPlacementSpec{Default: "{namespace}/{kind}/{name}.yaml"}
	})

	s.writeAs("alice", "", "x", "x2")
	alices := s.open()
	s.at(time.Second)
	s.writeAs("carol", "", "z", "z2")
	assert.Equal(t, configv1alpha3.CommitWindowCloseUnprovenFootprint, s.closeReasonOf(alices))
	assert.Equal(t, "carol", s.open().Author)
	assert.Empty(t, s.open().coAuthors, "uncertainty is no relationship")
	s.at(10 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, "alice", commits[0].author)
	assert.Equal(t, "carol", commits[1].author)
	assert.Empty(t, commits[1].trailer("Co-authored-by"))
}

// J7: a write that takes its author into another person's change closes the window they were in first.
func TestSequence_J7_JoiningAnotherWindowClosesYourOwn(t *testing.T) {
	s := newJoinSequence(t, "seq-j7")

	s.writeAs("bob", "", "y", "y1")
	bobs := s.windowOf("bob")
	s.at(time.Second)
	s.writeAs("alice", "k", "x", "x2")
	s.at(2 * time.Second)
	s.writeAs("bob", "k", "z", "z2")
	assert.Equal(t, configv1alpha3.CommitWindowCloseJoinedAnotherWindow, s.closeReasonOf(bobs))
	window := s.open()
	assert.Equal(t, "alice", window.Author)
	assert.Equal(t, []string{"bob"}, coAuthorsOf(window))
	s.at(10 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, "bob", commits[0].author)
	assert.Equal(t, []string{echoFile("y")}, commits[0].files)
	assert.Equal(t, "alice", commits[1].author)
	assert.Equal(t, []string{echoFile("x"), echoFile("z")}, commits[1].files)
}

// J8: a waiting save whose author joins a window that already carries a save is refused at once, as one
// registered after that save is, whichever came first: the write's message reserving the window, or the
// request it filed attaching to it. A keyed save is refused the same way when its author's write of the
// key joins the keyless window and names it. The window commits under the write's message.
func TestSequence_J8_ASaveOvertakenWhenItsAuthorJoinsIsRefusedAtOnce(t *testing.T) {
	for _, key := range []string{"", "a"} {
		for name, attachFirst := range map[string]bool{
			"the filed request has not attached yet": false,
			"the filed request attached first":       true,
		} {
			t.Run(fmt.Sprintf("key %q, %s", key, name), func(t *testing.T) {
				testOvertakenSaveOnJoin(t, key, attachFirst)
			})
		}
	}
}

func testOvertakenSaveOnJoin(t *testing.T, key string, attachFirst bool) {
	s := newJoinSequence(t, "seq-j8")

	bobs := s.save("bob-save", "bob", key)
	s.at(time.Second)
	s.carryingAs("alice", "x", "x2", seqMessage)
	require.Len(t, s.filer.filed, 1, "alice's write filed a save, which reserves the window")
	var alices *AttachCommitRequest
	if attachFirst {
		alices = s.arrive(s.filer.filed[0])
		require.NotNil(t, s.open().pendingCR, "alice's request attached")
	}
	assert.True(t, s.waiting(bobs))
	s.at(2 * time.Second)
	s.writeAs("bob", key, "x", "x3")
	assert.Equal(t, []string{"bob"}, coAuthorsOf(s.open()))
	assert.Equal(t, key, s.open().ChangeKey)
	assert.Equal(t, FinalizeSaveInProgress, s.result(bobs).Outcome, "refused at bob's write")
	if alices == nil {
		alices = s.arrive(s.filer.filed[0])
	}
	s.at(5 * time.Second)

	commits := s.published()
	require.Len(t, commits, 1)
	assert.Equal(t, seqMessage, commits[0].subject(), "the window commits under the write's message")
	assert.Equal(t, []string{"bob <bob@noreply.cluster.local>"}, commits[0].trailer("Co-authored-by"))
	assert.YAMLEq(t, echoDocument("x", "x3"), s.documentIn(commits[0], "x"), "bob's value, written last")
	assert.Equal(t, FinalizeCommitted, s.result(alices).Outcome)
}

// J9: an apply that reaches an object of someone's open change is split there: what came before is the
// applier's own commit, and what comes after follows them into the change.
func TestSequence_J9_AnApplyThatReachesAnOpenChangeSplitsThere(t *testing.T) {
	s := newJoinSequence(t, "seq-j9")

	s.writeAs("alice", "", "x", "x2")
	s.at(time.Second)
	s.writeAs("bob", "", "y", "y1")
	s.writeAs("bob", "", "w", "w1")
	bobs := s.windowOf("bob")
	s.writeAs("bob", "", "x", "x3")
	s.writeAs("bob", "", "q", "q3")
	assert.Equal(t, configv1alpha3.CommitWindowCloseJoinedAnotherWindow, s.closeReasonOf(bobs))
	s.at(10 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, "bob", commits[0].author)
	assert.ElementsMatch(t, []string{echoFile("y"), echoFile("w")}, commits[0].files)
	assert.Equal(t, "alice", commits[1].author)
	assert.ElementsMatch(t, []string{echoFile("x"), echoFile("q")}, commits[1].files)
	assert.Equal(t, []string{"bob <bob@noreply.cluster.local>"}, commits[1].trailer("Co-authored-by"))
}

// J10: a keyless write of an object another window holds moves its author there even from a shared
// window, which closes for everyone in it: the object decides before the window the author is in.
func TestSequence_J10_AMoveFromASharedWindowClosesItForEveryone(t *testing.T) {
	s := newJoinSequence(t, "seq-j10")

	s.writeAs("alice", "", "x", "x2")
	s.writeAs("bob", "", "x", "x3")
	shared := s.windowOf("alice")
	require.Equal(t, []string{"bob"}, coAuthorsOf(shared))
	s.at(time.Second)
	s.writeAs("carol", "", "y", "y1")
	s.at(2 * time.Second)
	s.writeAs("bob", "", "y", "y2")
	assert.Equal(t, configv1alpha3.CommitWindowCloseJoinedAnotherWindow, s.closeReasonOf(shared))
	carols := s.open()
	assert.Equal(t, "carol", carols.Author)
	assert.Equal(t, []string{"bob"}, coAuthorsOf(carols))
	s.at(10 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, "alice", commits[0].author)
	assert.Equal(t, []string{"bob <bob@noreply.cluster.local>"}, commits[0].trailer("Co-authored-by"))
	assert.Equal(t, "carol", commits[1].author)
	assert.Equal(t, []string{"bob <bob@noreply.cluster.local>"}, commits[1].trailer("Co-authored-by"))
}

// J11: a key decides before an object does. Bob's write names the key of Alice's window and writes the
// object Carol's window holds: it joins Alice's, and Carol's closes for the overlap.
func TestSequence_J11_TheKeyDecidesBeforeTheObject(t *testing.T) {
	s := newJoinSequence(t, "seq-j11")

	s.writeAs("alice", "k", "x", "x2")
	alices := s.windowOf("alice")
	s.writeAs("carol", "", "z", "z2")
	carols := s.windowOf("carol")
	s.at(time.Second)
	s.writeAs("bob", "k", "z", "z3")
	assert.Equal(t, configv1alpha3.CommitWindowClosePathConflict, s.closeReasonOf(carols))
	assert.Same(t, alices, s.open())
	assert.Equal(t, []string{"bob"}, coAuthorsOf(alices))
	s.at(10 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, "carol", commits[0].author)
	assert.Empty(t, commits[0].trailer("Co-authored-by"))
	assert.Equal(t, "alice", commits[1].author)
	assert.Equal(t, []string{echoFile("x"), echoFile("z")}, commits[1].files)
}

// J12: a join the destination refuses leaves its writer where they were. Bob's write of x carries
// another message than Alice's window saves: hers closes (message_changed), and the write joins Bob's
// own window, which keeps its earlier work.
func TestSequence_J12_ARefusedJoinKeepsTheWritersWindow(t *testing.T) {
	s := newJoinSequence(t, "seq-j12")

	s.carryingAs("alice", "x", "x2", "Alice's change")
	alices := s.windowOf("alice")
	s.carryingAs("bob", "y", "y1", "Bob's change")
	bobs := s.windowOf("bob")
	s.at(time.Second)
	s.carryingAs("bob", "x", "x3", "Bob's change")
	assert.Equal(t, configv1alpha3.CommitWindowCloseMessageChanged, s.closeReasonOf(alices))
	assert.Same(t, bobs, s.open(), "bob's window stays open, and takes the write")
	s.at(time.Minute + time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Equal(t, "Alice's change", commits[0].subject())
	assert.Equal(t, "bob", commits[1].author)
	assert.Equal(t, "Bob's change", commits[1].subject())
	assert.ElementsMatch(t, []string{echoFile("x"), echoFile("y")}, commits[1].files, "one commit of bob's work")
	assert.Empty(t, commits[1].trailer("Co-authored-by"))
}

// J13: a full window refuses a ninth person's join without moving them: it closes (author_limit), and
// their write goes to the window they were in.
func TestSequence_J13_AFullWindowKeepsTheNinthPersonWhereTheyWere(t *testing.T) {
	s := newJoinSequence(t, "seq-j13")

	for _, person := range people(maxWindowAuthors) {
		s.writeAs(person, "", "x", person)
	}
	full := s.windowOf("person-1")
	s.writeAs("person-9", "", "y", "y1")
	theirs := s.windowOf("person-9")
	s.at(time.Second)
	s.writeAs("person-9", "", "x", "x9")
	assert.Equal(t, configv1alpha3.CommitWindowCloseAuthorLimit, s.closeReasonOf(full))
	assert.Same(t, theirs, s.open())
	s.at(10 * time.Second)

	commits := s.published()
	require.Len(t, commits, 2)
	assert.Len(t, commits[0].trailer("Co-authored-by"), maxWindowAuthors-1)
	assert.Equal(t, "person-9", commits[1].author)
	assert.ElementsMatch(t, []string{echoFile("x"), echoFile("y")}, commits[1].files)
}

// J14: a refused join is not sent on to another window. Bob's write names the key of Alice's window, which
// saves another message, and writes the object Carol's window holds: Alice's refuses and closes, and the
// write goes to Bob's own window, not Carol's. Carol's closes for the overlap, and Bob's commits his
// earlier work with the incoming edit, under his message.
func TestSequence_J14_ARefusedJoinIsNotSentOnToAnotherWindow(t *testing.T) {
	s := newJoinSequence(t, "seq-j14")
	write := func(author, key, object, value, message string) {
		event := carrying(attributedEcho(object, value), message, MessageFromCommitMessage)
		event.UserInfo.Username = author
		event.Requests[0].Username = author
		event.ChangeKey = key
		s.writeWindow(event)
	}

	write("alice", "k", "x", "x2", "Alice's change")
	alices := s.windowOf("alice")
	s.writeAs("carol", "", "z", "z2")
	carols := s.windowOf("carol")
	write("bob", "", "q", "q3", "Bob's change")
	bobs := s.windowOf("bob")
	s.at(time.Second)
	write("bob", "k", "z", "z3", "Bob's change")

	assert.Equal(t, configv1alpha3.CommitWindowCloseMessageChanged, s.closeReasonOf(alices))
	assert.Equal(t, configv1alpha3.CommitWindowClosePathConflict, s.closeReasonOf(carols))
	assert.Same(t, bobs, s.open(), "bob stays where he was")
	assert.Equal(t, "k", bobs.ChangeKey, "his write names his window")
	assert.Empty(t, bobs.coAuthors)
	s.at(10 * time.Second)

	commits := s.published()
	require.Len(t, commits, 3)
	assert.Equal(t, "alice", commits[0].author)
	assert.Equal(t, "Alice's change", commits[0].subject())
	assert.Equal(t, []string{echoFile("x")}, commits[0].files)
	assert.Equal(t, "carol", commits[1].author)
	assert.YAMLEq(t, echoDocument("z", "z2"), s.documentIn(commits[1], "z"))
	assert.Equal(t, "bob", commits[2].author)
	assert.Equal(t, "Bob's change", commits[2].subject())
	assert.Empty(t, commits[2].trailer("Co-authored-by"))
	assert.ElementsMatch(t, []string{echoFile("q"), echoFile("z")}, commits[2].files,
		"his earlier work and the incoming edit")
	assert.YAMLEq(t, echoDocument("q", "q3"), s.documentIn(commits[2], "q"))
	assert.YAMLEq(t, echoDocument("z", "z3"), s.documentIn(commits[2], "z"))
}

// serialCommit is a GitTarget commit spec that collects one window at a time.
func serialCommit(otherAuthors configv1alpha3.OtherAuthorsPolicy) *configv1alpha3.GitTargetCommitSpec {
	return &configv1alpha3.GitTargetCommitSpec{Window: &configv1alpha3.CommitWindowSettings{
		Concurrency: configv1alpha3.WindowConcurrencySerial, OtherAuthors: otherAuthors,
	}}
}

// Serial keeps the order of the writes: Alice, then Bob, then Alice again, unrelated, are three commits
// in that order. Concurrent windows commit Bob's first, and both of Alice's writes together.
func TestSequence_SerialKeepsTheOrderOfTheWrites(t *testing.T) {
	run := func(t *testing.T, spec *configv1alpha3.GitTargetCommitSpec) []seqCommit {
		s := newSequenceFixture(t, "seq-serial")
		if spec != nil {
			bumpGitTarget(s.echoFixture, echoTarget, func(target *configv1alpha3.GitTarget) {
				target.Spec.Commit = spec
			})
		}
		s.writeAs("alice", "", "x", "x2")
		s.at(time.Second)
		s.writeAs("bob", "", "z", "z2")
		s.at(2 * time.Second)
		s.writeAs("alice", "", "q", "q3")
		for _, at := range []time.Duration{6 * time.Second, 7 * time.Second, 8 * time.Second, 12 * time.Second} {
			s.at(at) // each idle deadline in turn
		}
		return s.published()
	}

	t.Run("Serial", func(t *testing.T) {
		commits := run(t, serialCommit(""))
		require.Len(t, commits, 3)
		assert.Equal(t, []string{"alice", "bob", "alice"},
			[]string{commits[0].author, commits[1].author, commits[2].author})
		assert.Equal(t, []string{echoFile("x")}, commits[0].files)
	})
	t.Run("Concurrent", func(t *testing.T) {
		commits := run(t, nil)
		require.Len(t, commits, 2)
		assert.Equal(t, []string{"bob", "alice"}, []string{commits[0].author, commits[1].author})
		assert.ElementsMatch(t, []string{echoFile("x"), echoFile("q")}, commits[1].files)
	})
}

// Serial closes a window only for a write that needs another: one person's writes stay one window, and
// under Join a related write joins the window it is related to.
func TestSequence_SerialClosesOnlyForAnotherWindow(t *testing.T) {
	s := newSequenceFixture(t, "seq-serial-join")
	bumpGitTarget(s.echoFixture, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Commit = serialCommit(configv1alpha3.OtherAuthorsJoin)
	})

	s.writeAs("alice", "", "x", "x2")
	s.writeAs("alice", "", "z", "z2")
	s.writeAs("bob", "", "x", "x3")
	window := s.open()
	assert.Equal(t, []string{"bob"}, coAuthorsOf(window))
	s.writeAs("carol", "", "q", "q3")
	assert.Equal(t, configv1alpha3.CommitWindowCloseSerial, s.closeReasonOf(window))
	assert.Equal(t, "carol", s.open().Author)
}

// Serial orders one GitTarget's commits: a write of that target closes its open window, and leaves the
// window of another GitTarget on the branch open.
func TestSequence_SerialIsPerTarget(t *testing.T) {
	f := newAdmissionFixture(t, "seq-serial-targets", nil)
	bootstrapTeamB(f)
	bumpGitTarget(f, echoTarget, func(target *configv1alpha3.GitTarget) { target.Spec.Commit = serialCommit("") })

	f.writeAs("alice", "", "x", "x2")
	f.writeWindow(teamBEvent("bob", "b2"))
	require.ElementsMatch(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()),
		"another target's write closes nothing for a serial one")
	f.writeAs("carol", "", "z", "z2")
	assert.ElementsMatch(t, []string{"bob", "carol"}, authorsOf(f.loop.windows.all()),
		"a write of the serial target closed its own window, and only that")
}

// Under Join, every write reaches Git: whatever order people write in, and whoever's window each write
// joins or closes, once the windows are drained main holds the last value written to each object. The
// expectation is a plain map of the writes, independent of how windows are shared.
func TestSequence_JoinWritesConvergeOnTheLastValue(t *testing.T) {
	people := []string{"alice", "bob", "carol", "dave"}
	keys := []string{"", "", "a", "b"}
	objects := []string{"x", "z", "q", "y", "w"}
	for seed := range uint64(6) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			s := newJoinSequence(t, fmt.Sprintf("seq-join-converge-%d", seed))
			rng := rand.New(rand.NewPCG(seed, seed+1))
			last := map[string]string{}
			for step := range 60 {
				object := objects[rng.IntN(len(objects))]
				value := fmt.Sprintf("%s-%d", object, step)
				s.writeAs(people[rng.IntN(len(people))], keys[rng.IntN(len(keys))], object, value)
				last[object] = value
			}
			s.at(time.Minute)
			s.published()
			for object, value := range last {
				assert.YAMLEq(t, echoDocument(object, value), s.onMain(echoFile(object)), object)
			}
		})
	}
}

// Under Join, whatever order people write in, three things hold after every write: a person is in at
// most one open window, a change key names at most one, and an object is held by at most one. The
// window a write lands in is the one its author is in afterwards. They are what make a write's window a
// function of the write and the open windows.
func TestWindowSharing_JoinInvariantsHoldForAnyWrites(t *testing.T) {
	people := []string{"alice", "bob", "carol", "dave"}
	keys := []string{"", "", "a", "b"}
	objects := []string{"x", "z", "q", "y", "w"}
	for seed := range uint64(6) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			f := newSharingFixture(t, fmt.Sprintf("sharing-invariants-%d", seed))
			rng := rand.New(rand.NewPCG(seed, seed+1))
			for step := range 60 {
				author := people[rng.IntN(len(people))]
				key := keys[rng.IntN(len(keys))]
				object := objects[rng.IntN(len(objects))]
				f.writeAs(author, key, object, fmt.Sprintf("%s-%d", object, step))
				requireJoinInvariants(t, f, objects, author, object,
					fmt.Sprintf("step %d: %s wrote %s under %q; open: %v", step, author, object, key,
						keysOf(f.loop.windows.all())))
			}
		})
	}
}

// requireJoinInvariants checks the three Join invariants on f's open windows, and that author's write of
// object landed in the window author is now in. where describes the write for a failure.
func requireJoinInvariants(t *testing.T, f *echoFixture, objects []string, author, object, where string) {
	t.Helper()
	inWindow := map[string]int{}
	withKey := map[string]int{}
	holding := map[string]int{}
	for _, w := range f.loop.windows.all() {
		inWindow[w.Author]++
		for _, co := range w.coAuthors {
			inWindow[co.Username]++
		}
		if w.ChangeKey != "" {
			withKey[w.ChangeKey]++
		}
		for _, obj := range objects {
			if w.holds(attributedEcho(obj, "")) {
				holding[obj]++
			}
		}
	}
	for who, n := range inWindow {
		require.LessOrEqual(t, n, 1, "%s is in %d windows; %s", who, n, where)
	}
	for k, n := range withKey {
		require.LessOrEqual(t, n, 1, "key %s names %d windows; %s", k, n, where)
	}
	for obj, n := range holding {
		require.LessOrEqual(t, n, 1, "%s is held by %d windows; %s", obj, n, where)
	}
	own := f.loop.windows.ownWindow(Event{
		UserInfo: UserInfo{Username: author}, Attribution: AttributionResolved,
		GitTargetName: echoTarget, GitTargetNamespace: "default",
	})
	require.NotNil(t, own, where)
	require.True(t, own.holds(attributedEcho(object, "")), "the write is in its author's window; %s", where)
}
