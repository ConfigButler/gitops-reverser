// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// The tests here pin window_sharing.go: spec.commit.window.otherAuthors "Join" takes the person out of a
// window's key, so people who write in one GitTarget share its windows, keyed or not.

// newSharingFixture is newAdmissionFixture with its GitTarget's writers sharing windows.
func newSharingFixture(t *testing.T, slug string) *echoFixture {
	t.Helper()
	f := newAdmissionFixture(t, slug, nil)
	bumpGitTarget(f, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Commit = sharedCommit()
	})
	return f
}

// sharedCommit is a GitTarget commit spec whose writers share windows.
func sharedCommit() *configv1alpha3.GitTargetCommitSpec {
	return &configv1alpha3.GitTargetCommitSpec{
		Window: &configv1alpha3.CommitWindowSettings{OtherAuthors: configv1alpha3.OtherAuthorsJoin},
	}
}

// writeAs is author's write of the ConfigMap name to value under key, attributed to them, as the watch
// hands it over: the request it was linked to names them too.
func (f *echoFixture) writeAs(author, key, name, value string) {
	event := attributedEcho(name, value)
	event.UserInfo.Username = author
	event.ChangeKey = key
	event.Requests[0].Username = author
	f.writeWindow(event)
}

// sharedReq is name's save of key by author, attributed to them, that waits and collects for an hour.
func sharedReq(name, author, key string) *AttachCommitRequest {
	req := keyedReq(name, author, key)
	req.Attribution = AttributionResolved
	return req
}

func coAuthorsOf(w *openWindow) []string {
	var names []string
	for _, user := range w.coAuthors {
		names = append(names, user.Username)
	}
	return names
}

// lastCommit is the author line and message of the worker's last commit, before it is pushed.
func (f *echoFixture) lastCommit() (string, string) {
	f.t.Helper()
	out := gitIn(f.t, f.worker.repoPath(), "log", "-1", "--format=%an <%ae>%n%B")
	authorLine, message, _ := strings.Cut(out, "\n")
	return authorLine, message
}

// Two people editing one ConfigMap, neither with a key, get one window and one commit: the first
// writer is its author, the other a co-author, and the object holds the last write.
func TestWindowSharing_TwoPeopleEditingOneObjectShareAWindow(t *testing.T) {
	f := newSharingFixture(t, "sharing-one-object")

	f.writeAs("alice", "", "x", "x2")
	f.writeAs("bob", "", "x", "x3")
	f.writeAs("alice", "", "x", "x4")
	f.writeAs("bob", "", "z", "z2")

	window := f.loop.windows.only()
	require.NotNil(t, window, "one window for both")
	assert.True(t, window.shared)
	assert.Equal(t, "alice", window.Author, "the first writer")
	assert.Equal(t, []string{"bob"}, coAuthorsOf(window), "each other person once")

	f.closeNow(window)
	authorLine, message := f.lastCommit()
	assert.Equal(t, "alice <alice@noreply.cluster.local>", authorLine)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(message),
		"Audit-Unattributed-Count: 0\nCo-authored-by: bob <bob@noreply.cluster.local>"),
		"the co-author ends the trailer block\n%s", message)
	f.loop.pushPending()
	assert.Equal(t, echoDocument("x", "x4"), f.onMain(echoFile("x")))
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")))
}

// Without the setting, nothing changes: a write of another person to an object a window holds closes
// that window first, and each commit has one author.
func TestWindowSharing_PerAuthorKeepsAWindowPerPerson(t *testing.T) {
	f := newAdmissionFixture(t, "sharing-per-author", nil)

	f.writeAs("alice", "", "x", "x2")
	f.writeAs("bob", "", "x", "x3")

	window := f.loop.windows.only()
	require.NotNil(t, window)
	assert.False(t, window.shared)
	assert.Equal(t, "bob", window.Author, "alice's window closed for bob's write (path_conflict)")
	assert.Empty(t, window.coAuthors)
	closed := f.loop.pendingWrites[len(f.loop.pendingWrites)-1]
	assert.Equal(t, "alice", closed.Author())
	assert.Empty(t, closed.CoAuthors)
}

// A shared target has one open window. Writes of its key join it whoever writes them, a keyless write
// joins it whatever object it touches, and a write of another key closes it for everyone
// (ChangeKeyChanged): its writer authors the next window.
func TestWindowSharing_AKeyIsOneChangeWhoeverWritesIt(t *testing.T) {
	f := newSharingFixture(t, "sharing-keyed")
	recorder := &recordingRecorder{}
	f.worker.windowRecorder = recorder

	f.writeAs("alice", "checkout-limits", "x", "x2")
	f.writeAs("bob", "checkout-limits", "z", "z2")
	f.writeAs("carol", "", "w", "w3")
	window := f.loop.windows.only()
	require.NotNil(t, window, "carol's keyless write joined the shared window")
	assert.Equal(t, "checkout-limits", window.ChangeKey)
	assert.Equal(t, []string{"bob", "carol"}, coAuthorsOf(window), "in the order of their first write")

	f.writeAs("dave", "rollout", "q", "q3")
	assert.Equal(t, []string{"dave/rollout"}, keysOf(f.loop.windows.all()), "another key starts the next window")
	assert.Empty(t, coAuthorsOf(f.loop.windows.only()))
	var closed []configv1alpha3.CommitWindowCloseReason
	for _, update := range recorder.of(window.name) {
		if update.Kind == WindowClosed {
			closed = append(closed, update.CloseReason)
		}
	}
	assert.Equal(t, []configv1alpha3.CommitWindowCloseReason{configv1alpha3.CommitWindowCloseChangeKeyChanged}, closed)
	pendingWrite := f.loop.pendingWrites[len(f.loop.pendingWrites)-1]
	assert.Equal(t, "alice", pendingWrite.Author(), "the closed window keeps its author")
	assert.Equal(t, "checkout-limits", pendingWrite.ChangeKey)
}

// Only a resolved author shares: a write nobody was named for has no one to credit, and keeps a window
// of its own.
func TestWindowSharing_AnUnresolvedWriteKeepsAWindowOfItsOwn(t *testing.T) {
	f := newSharingFixture(t, "sharing-unresolved")

	f.writeAs("alice", "", "x", "x2")
	unresolved := echoEvent("z", "z2")
	unresolved.UserInfo.Username = ""
	unresolved.Attribution = AttributionUnresolved
	f.writeWindow(unresolved)

	open := f.loop.windows.all()
	require.Len(t, open, 2)
	assert.True(t, open[0].shared)
	assert.False(t, open[1].shared, "an unresolved window never shares")
	assert.Empty(t, open[0].coAuthors)
}

// Anyone who wrote in the window may save it: the save's message is the commit's, the author stays
// the first writer, and the saver is credited only as the co-author they already were.
func TestWindowSharing_ACoAuthorSavesTheSharedWindow(t *testing.T) {
	f := newSharingFixture(t, "sharing-co-author-saves")

	f.writeAs("alice", "", "x", "x2")
	f.writeAs("bob", "", "z", "z2")
	serviceAttach(f.loop, sharedReq("save-bob", "bob", ""))
	window := f.loop.windows.only()
	require.NotNil(t, window.pendingCR, "bob's save attached")

	f.closeNow(window)
	f.loop.pushPending()
	assert.Equal(t, FinalizeCommitted, keyedOutcome(t, f.worker, "save-bob").Outcome)
	out := gitIn(t, f.repoDir, "log", "-1", "--format=%an%n%B", "main")
	assert.True(t, strings.HasPrefix(out, "alice\nsave save-bob\n"), out)
	assert.Equal(t, 1, strings.Count(out, "Co-authored-by:"), out)
	assert.Contains(t, out, "Co-authored-by: bob <bob@noreply.cluster.local>")
}

// A save from someone who wrote nothing in the window would put their message on other people's
// commit: it does not attach, and ends WindowMismatch, as a save of another person's window does.
func TestWindowSharing_ASaveFromSomeoneWhoWroteNothingIsRefused(t *testing.T) {
	f := newSharingFixture(t, "sharing-non-participant")

	f.writeAs("alice", "", "x", "x2")
	serviceAttach(f.loop, sharedReq("save-carol", "carol", ""))
	window := f.loop.windows.only()
	require.NotNil(t, window)
	assert.Nil(t, window.pendingCR, "carol wrote nothing in it")

	f.loop.pendingCRs[commitRequestID{Namespace: "default", Name: "save-carol", UID: "uid-save-carol"}].
		attachDeadline = time.Now().Add(-time.Millisecond)
	f.loop.endWake(0)
	assert.Equal(t, FinalizeWindowMismatch, keyedOutcome(t, f.worker, "save-carol").Outcome)
}

// A save made before its author's first write waits; the write makes them a co-author, and the save
// attaches at once, before anything can close the window.
func TestWindowSharing_AWaitingSaveAttachesWhenItsAuthorJoins(t *testing.T) {
	f := newSharingFixture(t, "sharing-waiting-save")

	f.writeAs("alice", "", "x", "x2")
	serviceAttach(f.loop, sharedReq("save-carol", "carol", ""))
	require.Nil(t, f.loop.windows.only().pendingCR)

	f.writeAs("carol", "", "z", "z2")
	window := f.loop.windows.only()
	require.NotNil(t, window.pendingCR)
	assert.Equal(t, "save-carol", window.pendingCR.Name)
	assert.Equal(t, []string{"carol"}, coAuthorsOf(window))
}

// The window carries one message: while one participant's save holds it, another's is refused, as a
// person's second save of their own change is.
func TestWindowSharing_ASecondSaveOfTheSharedWindowIsSaveInProgress(t *testing.T) {
	f := newSharingFixture(t, "sharing-second-save")

	f.writeAs("alice", "checkout-limits", "x", "x2")
	f.writeAs("bob", "checkout-limits", "z", "z2")
	serviceAttach(f.loop, sharedReq("save-alice", "alice", "checkout-limits"))
	serviceAttach(f.loop, sharedReq("save-bob", "bob", "checkout-limits"))

	assert.Equal(t, "save-alice", f.loop.windows.only().pendingCR.Name)
	assert.Equal(t, FinalizeSaveInProgress, keyedOutcome(t, f.worker, "save-bob").Outcome)
}

// attach: Next from a participant closes the shared window of the change under what it holds, and
// attaches to the next window of the key, which is the change again.
func TestWindowSharing_AttachNextClosesTheSharedWindowOfItsChange(t *testing.T) {
	f := newSharingFixture(t, "sharing-attach-next")

	f.writeAs("alice", "checkout-limits", "x", "x2")
	f.writeAs("bob", "checkout-limits", "z", "z2")
	next := sharedReq("save-bob", "bob", "checkout-limits")
	next.Attach = configv1alpha3.AttachNext
	serviceAttach(f.loop, next)
	assert.Empty(t, f.loop.windows.all(), "bob's Next closed the window he wrote in")

	f.writeAs("bob", "checkout-limits", "x", "x3")
	window := f.loop.windows.only()
	require.NotNil(t, window.pendingCR)
	assert.Equal(t, "save-bob", window.pendingCR.Name)
	assert.Equal(t, "bob", window.Author, "the next window's first writer")
}

// A message carried on a write saves the shared window the write joins, with everyone's writes in it:
// a co-author's annotation is the change's message.
func TestWindowSharing_AMessageOnACoAuthorsWriteSavesTheSharedWindow(t *testing.T) {
	f, filer := newFilingFixture(t, "sharing-message")
	bumpGitTarget(f, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Commit = sharedCommit()
	})

	f.writeAs("alice", "", "x", "x2")
	annotated := carrying(attributedEcho("z", "z2"), "add z for the peak", MessageFromCommitMessage)
	annotated.UserInfo.Username = "bob"
	f.writeWindow(annotated)

	window := f.loop.windows.only()
	require.NotNil(t, window, "bob's annotated write joined alice's window")
	require.Len(t, filer.filed, 1)
	assert.Equal(t, window.name, filer.filed[0].Window)
	assert.Equal(t, "bob", filer.filed[0].Author.Username)
	assert.Empty(t, filer.filed[0].ChangeKey)
}

// The setting is taken when a window opens. Changing it is a new spec of the GitTarget, which closes
// the windows opened under the old one, so no window ever mixes the two.
func TestWindowSharing_ChangingTheSettingClosesTheOpenWindows(t *testing.T) {
	f := newSharingFixture(t, "sharing-flip")

	f.writeAs("alice", "", "x", "x2")
	f.writeAs("bob", "", "z", "z2")
	require.True(t, f.loop.windows.only().shared)

	bumpGitTarget(f, echoTarget, func(target *configv1alpha3.GitTarget) {
		target.Spec.Commit.Window.OtherAuthors = configv1alpha3.OtherAuthorsSeparate
	})
	assert.Empty(t, f.loop.windows.all())
	closed := f.loop.pendingWrites[len(f.loop.pendingWrites)-1]
	assert.Equal(t, []UserInfo{{Username: "bob"}}, closed.CoAuthors,
		"the closed window keeps the credit it collected")

	f.writeAs("alice", "", "x", "x3")
	f.writeAs("bob", "", "q", "q3")
	open := f.loop.windows.all()
	require.Len(t, open, 2, "a window per person again")
	assert.False(t, open[0].shared)
}

// The co-authors are appended after the rendered message, whatever the template prints: in its last
// trailer block when it ends with one, as a block of their own otherwise. The message is kept byte for
// byte before them.
func TestWithCoAuthors(t *testing.T) {
	bob := UserInfo{Username: "bob"}
	carol := UserInfo{Username: "carol", DisplayName: "Carol Jones", Email: "carol@example.com"}
	for _, tc := range []struct {
		name, message, want string
		coAuthors           []UserInfo
	}{
		{"no co-authors leaves the message alone", "fix\n", "fix\n", nil},
		{"a subject alone gets a block of its own", "fix the limits\n", "fix the limits\n\n" +
			"Co-authored-by: bob <bob@noreply.cluster.local>\n", []UserInfo{bob}},
		{"a trailer block is joined", "fix\n\nChange: checkout\nAudit-Strong-Count: 1\n",
			"fix\n\nChange: checkout\nAudit-Strong-Count: 1\n" +
				"Co-authored-by: bob <bob@noreply.cluster.local>\n" +
				"Co-authored-by: Carol Jones <carol@example.com>\n", []UserInfo{bob, carol}},
		{"a last paragraph of prose is not a trailer block", "fix\n\nsee: the ticket\nand more\n",
			"fix\n\nsee: the ticket\nand more\n\nCo-authored-by: bob <bob@noreply.cluster.local>\n",
			[]UserInfo{bob}},
		{"a folded trailer value stays in the block", "fix\n\nReviewed-by: Alice\n <alice@example.com>\n",
			"fix\n\nReviewed-by: Alice\n <alice@example.com>\nCo-authored-by: bob <bob@noreply.cluster.local>\n",
			[]UserInfo{bob}},
		{"several blank lines still separate the trailer block", "fix\n\n\nSigned-off-by: Alice <alice@example.com>\n",
			"fix\n\n\nSigned-off-by: Alice <alice@example.com>\nCo-authored-by: bob <bob@noreply.cluster.local>\n",
			[]UserInfo{bob}},
		{"a line of spaces is a blank line", "fix\n \t\nSigned-off-by: Alice <alice@example.com>\n",
			"fix\n \t\nSigned-off-by: Alice <alice@example.com>\nCo-authored-by: bob <bob@noreply.cluster.local>\n",
			[]UserInfo{bob}},
		{"a trailer may space its separator", "fix\n\nReviewed-by : Alice\nAudit-Strong-Count:\t1\n",
			"fix\n\nReviewed-by : Alice\nAudit-Strong-Count:\t1\nCo-authored-by: bob <bob@noreply.cluster.local>\n",
			[]UserInfo{bob}},
		{"a key with a space in it is prose", "fix\n\nReviewed by: Alice\n",
			"fix\n\nReviewed by: Alice\n\nCo-authored-by: bob <bob@noreply.cluster.local>\n", []UserInfo{bob}},
		{"a block cannot open with a folded line", "fix\n\n indented\nChange: x\n",
			"fix\n\n indented\nChange: x\n\nCo-authored-by: bob <bob@noreply.cluster.local>\n",
			[]UserInfo{bob}},
		{"a one-paragraph message that looks like a trailer is a subject", "Fix: limits",
			"Fix: limits\n\nCo-authored-by: bob <bob@noreply.cluster.local>", []UserInfo{bob}},
		{"an empty message is the lines alone", "", "Co-authored-by: bob <bob@noreply.cluster.local>",
			[]UserInfo{bob}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, withCoAuthors(tc.message, tc.coAuthors))
		})
	}
}

// A template that prints no trailers still credits the co-authors: the operator appends them after it.
func TestWindowSharing_ATemplateCannotLeaveTheCoAuthorsOut(t *testing.T) {
	config := ResolveCommitConfig(nil)
	config.Message.LiveTemplate = "{{.Author}} changed {{.Count}}"
	write := PendingWrite{
		Kind:         PendingWriteCommit,
		Events:       []Event{makeEvent("api")},
		WindowAuthor: UserInfo{Username: "alice"},
		CoAuthors:    []UserInfo{{Username: "bob"}},
		CommitConfig: config,
	}
	message, _, _, err := write.commitMetadata()
	require.NoError(t, err)
	assert.Equal(t, "alice changed 1\n\nCo-authored-by: bob <bob@noreply.cluster.local>", message)
}

// expire runs out the attach deadline of the waiting request name, and lets it resolve.
func (f *echoFixture) expire(name string) {
	f.loop.pendingCRs[commitRequestID{Namespace: "default", Name: name, UID: "uid-" + name}].
		attachDeadline = time.Now().Add(-time.Millisecond)
	f.loop.endWake(0)
}

// A save of a shared change whose window closed before it arrived finishes the shared change, when its
// author wrote in it: it lists the window. A save of someone who wrote nothing leaves the change to its
// participants.
func TestWindowSharing_ASaveThatReachesNoWindowFinishesTheSharedChange(t *testing.T) {
	f := newSharingFixture(t, "sharing-no-window")

	f.writeAs("alice", "checkout-limits", "x", "x2")
	f.writeAs("bob", "checkout-limits", "z", "z2")
	window := f.loop.windows.only()
	closedName := WindowName{Name: window.name, Namespace: "default"}
	f.closeNow(window)

	serviceAttach(f.loop, sharedReq("save-carol", "carol", "checkout-limits"))
	f.expire("save-carol")
	assert.Empty(t, keyedOutcome(t, f.worker, "save-carol").EarlierWindows, "carol wrote nothing in it")

	serviceAttach(f.loop, sharedReq("save-bob", "bob", "checkout-limits"))
	f.expire("save-bob")
	result := keyedOutcome(t, f.worker, "save-bob")
	assert.Equal(t, FinalizeNoOpenWindow, result.Outcome)
	assert.Equal(t, []WindowName{closedName}, result.EarlierWindows, "bob's save finished the shared change")
}

// Each message closes the window that saves the one before it, keyed or not: the author has one window,
// so a write with another message never joins it, and nothing is left to choose between. A keyed write
// into the keyless window of another message closes it for the message, and a keyless write into the
// keyed one does too, and opens a keyless window.
func TestSaveFiling_EachMessageClosesTheWindowBeforeIt(t *testing.T) {
	f, filer := newFilingFixture(t, "filing-message-closes-before")
	recorder := &recordingRecorder{}
	f.worker.windowRecorder = recorder

	f.writeWindow(carrying(attributedEcho("z", "z2"), "keyless reason", MessageFromCommitMessage))
	keyed := carrying(attributedEcho("x", "x2"), "keyed reason", MessageFromCommitMessage)
	keyed.ChangeKey = "checkout-limits"
	f.writeWindow(keyed)
	require.Equal(t, "checkout-limits", f.loop.windows.only().ChangeKey, "the keyed write opened the next window")
	f.writeWindow(carrying(attributedEcho("x", "x3"), "third reason", MessageFromChangeCause))

	window := f.loop.windows.only()
	require.NotNil(t, window, "one window at a time")
	assert.Equal(t, "third reason", window.carriedMessage)
	assert.Empty(t, window.ChangeKey, "a keyless write opens a keyless window")
	require.Len(t, filer.filed, 3, "one save per message")
	var reasons []configv1alpha3.CommitWindowCloseReason
	for _, update := range recorder.updates {
		if update.Kind == WindowClosed {
			reasons = append(reasons, update.CloseReason)
		}
	}
	assert.Equal(t, []configv1alpha3.CommitWindowCloseReason{
		configv1alpha3.CommitWindowCloseMessageChanged, configv1alpha3.CommitWindowCloseMessageChanged,
	}, reasons)
}

// What a change remembers of the people in its closed shared windows goes with those windows: a key
// reused by ever new people does not grow it.
func TestChangeHistory_ParticipantsAreForgottenWithTheirWindows(t *testing.T) {
	var history changeHistory
	for i := range 3 * maxEarlierWindowsPerChange {
		window := &openWindow{
			name: "w" + strconv.Itoa(i), GitTarget: echoTarget, GitTargetNamespace: "default",
			ChangeKey: "checkout-limits", shared: true, Author: "author-" + strconv.Itoa(i),
		}
		for j := range maxWindowAuthors - 1 {
			window.coAuthors = append(window.coAuthors,
				UserInfo{Username: "co-" + strconv.Itoa(i) + "-" + strconv.Itoa(j)})
		}
		history.closed(window)
	}

	require.Len(t, history.changes, 1)
	var remembered int
	for _, entry := range history.changes {
		require.Len(t, entry.windows, maxEarlierWindowsPerChange)
		for _, window := range entry.windows {
			remembered += len(window.participants)
		}
	}
	assert.Equal(t, maxEarlierWindowsPerChange*maxWindowAuthors, remembered)

	save := func(author string) *pendingCommitRequest {
		return &pendingCommitRequest{
			author: UserInfo{Username: author}, attribution: AttributionResolved,
			gitTargetName: echoTarget, gitTargetNamespace: "default", changeKey: "checkout-limits",
		}
	}
	last := strconv.Itoa(3*maxEarlierWindowsPerChange - 1)
	assert.True(t, history.sharedChangeOf(save("author-"+last)))
	assert.True(t, history.sharedChangeOf(save("co-"+last+"-0")))
	assert.False(t, history.sharedChangeOf(save("author-0")), "forgotten with its window")
}

// people is n writers' names: person-1 to person-n.
func people(n int) []string {
	var names []string
	for i := 1; i <= n; i++ {
		names = append(names, "person-"+strconv.Itoa(i))
	}
	return names
}

// A commit names at most eight people. The ninth person's write closes the full window first, with
// AuthorLimit, and opens the next window of the same key with them as its author. The split is one
// moment in the queue: until it, the eight keep writing in the full window; after it, every write of
// the key, theirs too, goes to the next one.
func TestWindowSharing_ANinthPersonStartsTheNextWindow(t *testing.T) {
	f := newSharingFixture(t, "sharing-author-limit")
	reader := captureInfo(f.worker)
	eight := people(maxWindowAuthors)

	for _, person := range eight {
		f.writeAs(person, "checkout-limits", "x", person)
	}
	f.writeAs(eight[3], "checkout-limits", "z", "z2") // a participant writes on
	full := f.loop.windows.only()
	require.NotNil(t, full)
	assert.Len(t, full.coAuthors, maxWindowAuthors-1)

	f.writeAs("person-9", "checkout-limits", "x", "x9")
	next := f.loop.windows.only()
	require.NotNil(t, next)
	assert.NotSame(t, full, next, "the full window closed")
	assert.Equal(t, "person-9", next.Author)
	assert.Equal(t, "checkout-limits", next.ChangeKey, "the same change")
	assert.Empty(t, next.coAuthors)
	assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="author-limit"`), 1)

	closed := f.loop.pendingWrites[len(f.loop.pendingWrites)-1]
	assert.Equal(t, "person-1", closed.Author())
	assert.Len(t, closed.CoAuthors, maxWindowAuthors-1, "the closed commit names all eight")

	// From the split on, every write of the key goes to the next window, the first eight's too: the
	// closed one takes nothing more.
	pending := len(f.loop.pendingWrites)
	f.writeAs("person-1", "checkout-limits", "z", "z3")
	assert.Same(t, next, f.loop.windows.only(), "person-1 joined the next window")
	assert.Equal(t, []string{"person-1"}, coAuthorsOf(next))
	assert.Len(t, f.loop.pendingWrites, pending, "nothing else closed")
}

// A save attached to a window an AuthorLimit closed is told why its window closed early.
func TestWindowSharing_ASaveOfAFullWindowIsToldItClosedEarly(t *testing.T) {
	f := newSharingFixture(t, "sharing-author-limit-save")
	for _, person := range people(maxWindowAuthors) {
		f.writeAs(person, "", "x", person)
	}
	serviceAttach(f.loop, sharedReq("save-1", "person-1", ""))
	f.writeAs("person-9", "", "z", "z9")
	f.loop.pushPending()

	result := keyedOutcome(t, f.worker, "save-1")
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	assert.Equal(t, WindowClosedEarlyAuthorLimit, result.WindowClosedEarly)
}

// A window pays for what it keeps of the people who write in it: each request record's username, and
// the identity of its author and of each co-author.
func TestWindowSharing_WhoWroteIsCharged(t *testing.T) {
	plain := []ObservedRequest{{AuditID: "a"}}
	named := []ObservedRequest{{AuditID: "a", Username: strings.Repeat("u", 10_000)}}
	assert.Equal(t, int64(10_000), observedRequestsCharge(named)-observedRequestsCharge(plain))

	f := newSharingFixture(t, "sharing-charged")
	f.writeAs("alice", "", "x", "x2")
	window := f.loop.windows.only()
	before := window.bytes
	long := strings.Repeat("b", 10_000)
	f.writeAs(long, "", "x", "x3") // replaces alice's event of x: what is left of alice is her identity
	stored := window.pathToEvent[windowPathKey(attributedEcho("x", "x3"), window.writer)]
	replaced := attributedEcho("x", "x2")
	replaced.Requests[0].Username = "alice"
	identities := userInfoCharge(UserInfo{Username: "alice"}) + userInfoCharge(UserInfo{Username: long})
	assert.Equal(t, identities, identitiesCharge(window.authorInfo, window.coAuthors))
	assert.Equal(t, eventRetainedCharge(&stored)-eventRetainedCharge(&replaced)+identities, window.bytes-before)
	assert.Equal(t, f.loop.windows.bytes(), window.bytes)

	f.closeNow(window)
	closed := f.loop.pendingWrites[len(f.loop.pendingWrites)-1]
	assert.Equal(t, retainedCharge(&PendingWrite{ByteSize: closed.ByteSize, CommitMessage: closed.CommitMessage,
		Events: closed.Events})+identities, closed.charge, "the decided write keeps paying for them")
}
