// SPDX-License-Identifier: Apache-2.0

package git

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// The tests here pin keyed writes and keyed saves (docs/future/commit-window-use-cases.md, "Saving: a
// change key on every write"): the tables "Changes, windows and saves" and "Rules where changes meet".

// Only the exact shape chg-<key>.<n> carries a key. Every other Audit-ID, the server-made UUIDs and a
// client's own structured IDs included, is keyless, so a deployment where nobody sends chg- IDs groups
// as it always did.
func TestChangeKeyFromAuditID(t *testing.T) {
	long := strings.Repeat("a", ChangeKeyMaxLength)
	for _, tc := range []struct {
		auditID, want string
	}{
		{"chg-edit-1.1", "edit-1"},
		{"chg-a.b.c", "a"},
		{"chg-0.x", "0"},
		{"chg-" + long + ".1", long},
		{"chg-tab-7.2f1c6c6e-6b5e-4c8e-9f0a-1b2c3d4e5f60", "tab-7"},

		{"", ""},
		{"2f1c6c6e-6b5e-4c8e-9f0a-1b2c3d4e5f60", ""},
		{"trace-abc.1", ""},
		{"req.chg-edit.1", ""},
		{"chg-", ""},
		{"chg-.1", ""},
		{"chg-x", ""},
		{"chg-x.", ""},
		{"CHG-x.1", ""},
		{"chg-X.1", ""},
		{"chg-x_y.1", ""},
		{"chg--x.1", ""},
		{"chg-x-.1", ""},
		{"chg-" + long + "a.1", ""},
	} {
		assert.Equal(t, tc.want, ChangeKeyFromAuditID(tc.auditID), "%q", tc.auditID)
	}
}

// defaultChangeKeyFromAuditID is the pattern a GitTarget without spec.commit.changeKey.fromAuditID
// reads its keys with: ChangeKeyFromAuditID's rule, written as a pattern.
const defaultChangeKeyFromAuditID = `chg-([^.]+)\..+`

// The built-in pattern reads every case of ChangeKeyFromAuditID the way the built-in rule does, so a
// GitTarget that spells the default out keeps its behavior.
func TestChangeKeyMatcher_DefaultPatternIsTheBuiltInRule(t *testing.T) {
	spelled, err := CompileChangeKeyPattern(defaultChangeKeyFromAuditID)
	require.NoError(t, err)
	builtIn, err := CompileChangeKeyPattern("")
	require.NoError(t, err)
	long := strings.Repeat("a", ChangeKeyMaxLength)
	for _, id := range []string{
		"chg-edit-1.1", "chg-a.b.c", "chg-0.x", "chg-" + long + ".1", "chg-tab-7.2f1c6c6e-6b5e",
		"", "2f1c6c6e-6b5e-4c8e-9f0a-1b2c3d4e5f60", "trace-abc.1", "req.chg-edit.1", "chg-", "chg-.1",
		"chg-x", "chg-x.", "CHG-x.1", "chg-X.1", "chg-x_y.1", "chg--x.1", "chg-x-.1", "chg-" + long + "a.1",
	} {
		assert.Equal(t, ChangeKeyFromAuditID(id), spelled.KeyFrom(id), "%q", id)
		assert.Equal(t, ChangeKeyFromAuditID(id), builtIn.KeyFrom(id), "%q", id)
	}
	var none *ChangeKeyMatcher
	assert.Equal(t, "edit-1", none.KeyFrom("chg-edit-1.1"), "a nil matcher is the built-in rule")
}

// A custom pattern matches the whole ID, captures the key in its one group, and leaves a write
// keyless when the capture is not a change key.
func TestChangeKeyMatcher_CustomPattern(t *testing.T) {
	m, err := CompileChangeKeyPattern(`edit/([a-z0-9-]+)/.+`)
	require.NoError(t, err)
	assert.Equal(t, "checkout-limits", m.KeyFrom("edit/checkout-limits/2f1c6c6e"))
	assert.Empty(t, m.KeyFrom("x-edit/checkout-limits/2f1c"), "the whole ID must match")
	assert.Empty(t, m.KeyFrom("edit/checkout-limits/"), "the rest must not be empty")
	assert.Empty(t, m.KeyFrom("chg-checkout.1"), "the built-in shape is not read beside a custom one")

	named, err := CompileChangeKeyPattern(`(?:tab|win)-(?P<key>[^/]+)/\d+`)
	require.NoError(t, err)
	assert.Equal(t, "draft-7", named.KeyFrom("tab-draft-7/12"), "a named group is the key; (?:) groups do not count")
	assert.Empty(t, named.KeyFrom("tab-Draft_7/12"), "a capture that is not a DNS label leaves the write keyless")
}

func TestCompileChangeKeyPattern_Refusals(t *testing.T) {
	for pattern, want := range map[string]string{
		`edit/.+`:                "0 capture groups",
		`(edit)/([a-z]+)`:        "2 capture groups",
		`edit/([a-z]+`:           "missing closing )",
		`(a)\1`:                  "invalid escape",
		strings.Repeat("a", 513): "longer than 512",
	} {
		_, err := CompileChangeKeyPattern(pattern)
		require.Error(t, err, pattern)
		assert.Contains(t, err.Error(), want, pattern)
	}
}

// The schema of CommitRequest.spec.changeKey is the syntax the worker parses from an Audit-ID, so a
// request can name every key a write can carry, and no other.
func TestChangeKeyPattern_IsTheCRDRule(t *testing.T) {
	raw, err := os.ReadFile("../../config/crd/bases/configbutler.ai_commitrequests.yaml")
	require.NoError(t, err)
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(raw, &crd))
	field := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["changeKey"]
	assert.Equal(t, ChangeKeyPattern, field.Pattern)
	require.NotNil(t, field.MaxLength)
	assert.EqualValues(t, ChangeKeyMaxLength, *field.MaxLength)
}

// A save's message may not carry a Change trailer of its own: the commit ends with the real one.
func TestValidateLiteralCommitMessage_RefusesAChangeTrailer(t *testing.T) {
	for _, message := range []string{"fix: a\n\nChange: other", "fix: a\n\nchange : other"} {
		require.ErrorContains(t, ValidateLiteralCommitMessage(message), "Change", "%q", message)
	}
	require.NoError(t, ValidateLiteralCommitMessage("fix: a\n\nChanged: the replicas"))
}

// The Change trailer names the commit's change, beside the rest of its account, and a keyless commit
// has none.
func TestTrailers_NameTheChange(t *testing.T) {
	data := LiveCommitMessageData{
		ChangeKey:     "edit-1",
		CommitRequest: CommitRequestRef{Namespace: "default", Name: "save", UID: "u1"},
	}
	assert.Equal(t, "Change: edit-1\nCommit-Request: default/save u1", data.Trailers())
	data.ChangeKey = ""
	assert.Equal(t, "Commit-Request: default/save u1", data.Trailers())
}

// writeKeyed is a write of name by author, sent with the change key.
func (f *echoFixture) writeKeyed(author, key, name, value string) {
	event := echoEvent(name, value)
	event.UserInfo.Username = author
	event.ChangeKey = key
	f.loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
}

// keyedReq is a CurrentOrNext save named name, of author's change key, that waits and collects for an
// hour.
func keyedReq(name, author, key string) *AttachCommitRequest {
	return &AttachCommitRequest{
		Namespace: "default", Name: name, UID: "uid-" + name,
		Author: UserInfo{Username: author}, GitTargetName: crTarget, GitTargetNamespace: "default",
		ChangeKey: key, Message: "save " + name, Attach: configv1alpha3.AttachCurrentOrNext,
		AttachTimeout: time.Hour, MaxDuration: time.Hour,
	}
}

func keyedOutcome(t *testing.T, w *BranchWorker, name string) FinalizeResult {
	t.Helper()
	result, ok := w.LookupCommitRequestOutcome("default", name, "uid-"+name)
	require.True(t, ok, "%s is resolved", name)
	require.NoError(t, result.Err)
	return result
}

func keysOf(windows []*openWindow) []string {
	var keys []string
	for _, w := range windows {
		keys = append(keys, w.Author+"/"+w.ChangeKey)
	}
	return keys
}

// closeNow runs out window's timers and closes it.
func (f *echoFixture) closeNow(window *openWindow) {
	window.timers.maxAt = time.Now().Add(-time.Millisecond)
	f.loop.closeOrArmWindow()
	f.loop.endWake(0)
}

// One author with two changes open at once, on different objects: two windows, two saves that run side
// by side, and two commits, each with its own message and Change trailer.
func TestKeyedSaves_OneAuthorTwoChangesTwoCommits(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-two-changes", nil)

	f.writeKeyed("alice", "a", "x", "x2")
	f.writeKeyed("alice", "b", "z", "z2")
	f.writeKeyed("alice", "a", "x", "x3")
	require.Equal(t, []string{"alice/a", "alice/b"}, keysOf(f.loop.windows.all()))

	serviceAttach(f.loop, keyedReq("save-b", "alice", "b"))
	serviceAttach(f.loop, keyedReq("save-a", "alice", "a"))
	open := f.loop.windows.all()
	require.Len(t, open, 2, "two saves of one author with different keys both attach")
	require.NotNil(t, open[0].pendingCR)
	require.NotNil(t, open[1].pendingCR)
	assert.Equal(t, "save-a", open[0].pendingCR.Name)
	assert.Equal(t, "save-b", open[1].pendingCR.Name)

	f.closeNow(open[1])
	f.closeNow(open[0])
	f.loop.pushPending()

	assert.Equal(t, FinalizeCommitted, keyedOutcome(t, f.worker, "save-a").Outcome)
	assert.Equal(t, FinalizeCommitted, keyedOutcome(t, f.worker, "save-b").Outcome)
	messages := strings.Split(gitIn(t, f.repoDir, "log", "--reverse", "--format=%B%x00", "-2", "main"), "\x00")
	require.GreaterOrEqual(t, len(messages), 2)
	assert.Contains(t, messages[0], "save save-b")
	assert.Contains(t, messages[0], "Change: b")
	assert.NotContains(t, messages[0], "Change: a")
	assert.Contains(t, messages[1], "save save-a")
	assert.Contains(t, messages[1], "Change: a")
	assert.Equal(t, echoDocument("x", "x3"), f.onMain(echoFile("x")))
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")))
}

// A keyless write by the change's author to an object the change holds joins the change; a keyless
// write of another object joins the author's keyless window, as it always did.
func TestKeyedWrites_AKeylessWriteToAnObjectTheChangeHoldsJoinsIt(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-keyless-joins", nil)

	f.writeKeyed("alice", "a", "x", "x2")
	f.writeBy("alice", "x", "x3")
	open := f.loop.windows.all()
	require.Equal(t, []string{"alice/a"}, keysOf(open))
	assert.Len(t, open[0].pathOrder, 1)

	f.writeBy("alice", "z", "z2")
	assert.Equal(t, []string{"alice/a", "alice/"}, keysOf(f.loop.windows.all()))

	// Another author's keyless write of an object the change holds is a write of another author.
	f.writeBy("bob", "x", "x4")
	assert.Equal(t, []string{"alice/", "bob/"}, keysOf(f.loop.windows.all()))
}

// The author writing, under another key, an object a change of theirs holds closes that change's
// window first, with path_conflict, as another author's write does; a save of that change is told why.
func TestKeyedWrites_AnotherKeyOnAnObjectTheChangeHoldsClosesItFirst(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-path-conflict", nil)
	reader := captureInfo(f.worker)

	f.writeKeyed("alice", "a", "x", "x2")
	serviceAttach(f.loop, keyedReq("save-a", "alice", "a"))
	f.writeKeyed("alice", "b", "x", "x3")

	assert.Equal(t, []string{"alice/b"}, keysOf(f.loop.windows.all()))
	assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="path-conflict"`), 1)
	f.loop.pushPending()
	result := keyedOutcome(t, f.worker, "save-a")
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	assert.Equal(t, WindowClosedEarlyPathConflict, result.WindowClosedEarly)
}

// Matching is author plus key: one key used by two authors is two changes, and a save attaches only to
// its own author's.
func TestKeyedSaves_OneKeyUnderTwoAuthorsIsTwoChanges(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-two-authors", nil)

	f.writeKeyed("alice", "a", "x", "x2")
	serviceAttach(f.loop, keyedReq("bob-save", "bob", "a"))
	open := f.loop.windows.all()
	require.Equal(t, []string{"alice/a"}, keysOf(open))
	assert.Nil(t, open[0].pendingCR, "bob's save takes no window of alice's")

	f.writeKeyed("bob", "a", "z", "z2")
	open = f.loop.windows.all()
	require.Equal(t, []string{"alice/a", "bob/a"}, keysOf(open))
	require.NotNil(t, open[1].pendingCR)
	assert.Equal(t, "bob-save", open[1].pendingCR.Name)
	assert.Nil(t, open[0].pendingCR)
}

// A save names one change: a keyed save never takes the author's keyless window, nor a keyless save a
// keyed one. A keyed save that finds only the author's other windows ends NoOpenWindow: those windows
// stand in no other author's way.
func TestKeyedSaves_ASaveTakesOnlyTheWindowOfItsKey(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-own-key", nil)

	f.writeBy("alice", "x", "x2")
	f.writeKeyed("alice", "b", "z", "z2")
	serviceAttach(f.loop, keyedReq("save-a", "alice", "a"))
	for _, w := range f.loop.windows.all() {
		assert.Nil(t, w.pendingCR, "the save of key a takes neither window")
	}
	id := commitRequestID{Namespace: "default", Name: "save-a", UID: "uid-save-a"}
	f.loop.pendingCRs[id].attachDeadline = time.Now().Add(-time.Millisecond)
	f.loop.serviceCommitRequests()
	assert.Equal(t, FinalizeNoOpenWindow, keyedOutcome(t, f.worker, "save-a").Outcome)

	serviceAttach(f.loop, keyedReq("save-keyless", "alice", ""))
	open := f.loop.windows.all()
	require.Equal(t, []string{"alice/", "alice/b"}, keysOf(open))
	require.NotNil(t, open[0].pendingCR)
	assert.Equal(t, "save-keyless", open[0].pendingCR.Name)
	assert.Nil(t, open[1].pendingCR)
}

// One save at a time per author and key: a second save of the same key is refused while the first
// collects, and a save of another key is not.
func TestKeyedSaves_SaveInProgressIsPerKey(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-in-progress", nil)

	f.writeKeyed("alice", "a", "x", "x2")
	serviceAttach(f.loop, keyedReq("first", "alice", "a"))
	serviceAttach(f.loop, keyedReq("second", "alice", "a"))
	serviceAttach(f.loop, keyedReq("other", "alice", "b"))

	assert.Equal(t, FinalizeSaveInProgress, keyedOutcome(t, f.worker, "second").Outcome)
	_, resolved := f.worker.LookupCommitRequestOutcome("default", "other", "uid-other")
	assert.False(t, resolved, "a save of another key waits for its own window")
	assert.Contains(t, f.loop.pendingCRs, commitRequestID{Namespace: "default", Name: "other", UID: "uid-other"})
}

// A change split before its save: write(a), its window closes on its timer, write(a) opens a second
// window, and the save finishes that one. The save names only the second window and lists the first;
// the first committed without the save's message. Both windows record the key.
func TestKeyedSaves_ASplitChangeListsItsEarlierWindows(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-split", nil)
	recorder := &recordingRecorder{}
	f.worker.windowRecorder = recorder

	f.writeKeyed("alice", "a", "x", "x2")
	first := f.loop.windows.all()[0]
	f.closeNow(first)
	f.writeKeyed("alice", "a", "x", "x3")
	second := f.loop.windows.all()[0]
	require.NotEqual(t, first.name, second.name)

	serviceAttach(f.loop, keyedReq("save-a", "alice", "a"))
	f.closeNow(second)
	f.loop.pushPending()

	result := keyedOutcome(t, f.worker, "save-a")
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	require.NotNil(t, result.Window)
	assert.Equal(t, second.name, result.Window.Name)
	assert.Equal(t, []WindowName{{Name: first.name, Namespace: "default"}}, result.EarlierWindows)

	messages := strings.Split(gitIn(t, f.repoDir, "log", "--reverse", "--format=%B%x00", "-2", "main"), "\x00")
	require.GreaterOrEqual(t, len(messages), 2)
	assert.NotContains(t, messages[0], "save save-a", "the first window commits under the generated message")
	assert.Contains(t, messages[0], "Change: a")
	assert.Contains(t, messages[1], "save save-a")

	opened := 0
	for _, update := range recorder.updates {
		if update.Kind == WindowOpened {
			opened++
			assert.Equal(t, "a", update.ChangeKey)
		}
	}
	assert.Equal(t, 2, opened)

	// The save finished the change: the key written again starts a new change, with nothing earlier.
	f.writeKeyed("alice", "a", "x", "x4")
	serviceAttach(f.loop, keyedReq("save-again", "alice", "a"))
	f.closeNow(f.loop.windows.all()[0])
	f.loop.pushPending()
	assert.Empty(t, keyedOutcome(t, f.worker, "save-again").EarlierWindows)
}

// A save that finds every window of its key closed waits its attachTimeout, ends NoOpenWindow, and
// lists the closed windows of its key.
func TestKeyedSaves_ASaveAfterItsChangeClosedListsItsWindows(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-late-save", nil)

	f.writeKeyed("alice", "a", "x", "x2")
	window := f.loop.windows.all()[0]
	f.closeNow(window)
	serviceAttach(f.loop, keyedReq("late", "alice", "a"))
	id := commitRequestID{Namespace: "default", Name: "late", UID: "uid-late"}
	f.loop.pendingCRs[id].attachDeadline = time.Now().Add(-time.Millisecond)
	f.loop.serviceCommitRequests()

	result := keyedOutcome(t, f.worker, "late")
	assert.Equal(t, FinalizeNoOpenWindow, result.Outcome)
	assert.Nil(t, result.Window)
	assert.Equal(t, []WindowName{{Name: window.name, Namespace: "default"}}, result.EarlierWindows)
}

// The worker remembers a bounded number of windows per change, the newest, and a bounded number of
// changes, forgetting the one whose window closed longest ago.
func TestChangeHistory_IsBounded(t *testing.T) {
	var h changeHistory
	window := func(key string, n int) *openWindow {
		return &openWindow{Author: "alice", GitTarget: "t", GitTargetNamespace: "ns", ChangeKey: key,
			name: key + "-" + strings.Repeat("w", n)}
	}
	for n := 1; n <= maxEarlierWindowsPerChange+2; n++ {
		h.closed(window("a", n))
	}
	earlier := h.earlier(changeOf(window("a", 0)), "")
	require.Len(t, earlier, maxEarlierWindowsPerChange)
	assert.Equal(t, window("a", 3).name, earlier[0].Name, "the oldest two are dropped")

	h.closed(&openWindow{Author: "alice", name: "keyless"})
	for n := range maxRememberedChanges {
		h.closed(window("k"+strings.Repeat("x", n%40)+string(rune('a'+n/40)), 1))
	}
	assert.Len(t, h.changes, maxRememberedChanges)
	assert.Empty(t, h.earlier(changeOf(window("a", 0)), ""), "the change closed longest ago is forgotten")
}

// expireKeyed runs out the attach deadline of the waiting save name.
func (f *echoFixture) expireKeyed(name string) {
	id := commitRequestID{Namespace: "default", Name: name, UID: "uid-" + name}
	f.loop.pendingCRs[id].attachDeadline = time.Now().Add(-time.Millisecond)
	f.loop.serviceCommitRequests()
	f.loop.endWake(0)
}

// emptyKeyedReq is a keyed save that records its message in an empty commit when no window of its key
// reaches it.
func emptyKeyedReq(name, author, key string) *AttachCommitRequest {
	req := keyedReq(name, author, key)
	req.CommitEmpty = true
	return req
}

// An empty commit's save finishes its change where the empty commit is decided, as a window's save
// does where the window closes. While the empty commit waits for its push, a later window and save of
// the key are the next change: the later save takes none of the earlier windows, and the empty
// commit's save keeps the one it found.
func TestKeyedSaves_AnEmptyCommitsSaveFinishesItsChangeWhenDecided(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-empty-then-save", nil)

	f.writeKeyed("alice", "a", "x", "x2")
	first := f.loop.windows.all()[0]
	f.closeNow(first)
	serviceAttach(f.loop, emptyKeyedReq("empty", "alice", "a"))
	f.expireKeyed("empty")
	_, resolved := f.worker.LookupCommitRequestOutcome("default", "empty", "uid-empty")
	require.False(t, resolved, "the empty commit waits for its push")

	f.writeKeyed("alice", "a", "x", "x3")
	serviceAttach(f.loop, keyedReq("later", "alice", "a"))
	f.closeNow(f.loop.windows.all()[0])
	f.loop.pushPending()

	empty := keyedOutcome(t, f.worker, "empty")
	assert.Equal(t, FinalizeNoOpenWindow, empty.Outcome)
	assert.Equal(t, []WindowName{{Name: first.name, Namespace: "default"}}, empty.EarlierWindows)
	assert.Empty(t, keyedOutcome(t, f.worker, "later").EarlierWindows)
}

// A window of the key that closes without a save while the empty commit waits for its push is not the
// empty commit's save's: it stays the key's next change's, for the save that finishes that one.
func TestKeyedSaves_AWindowClosedAfterAnEmptyCommitIsDecidedIsTheNextChanges(t *testing.T) {
	f := newAdmissionFixture(t, "keyed-empty-then-window", nil)

	f.writeKeyed("alice", "a", "x", "x2")
	first := f.loop.windows.all()[0]
	f.closeNow(first)
	serviceAttach(f.loop, emptyKeyedReq("empty", "alice", "a"))
	f.expireKeyed("empty")

	f.writeKeyed("alice", "a", "x", "x3")
	second := f.loop.windows.all()[0]
	f.closeNow(second)
	f.loop.pushPending()

	empty := keyedOutcome(t, f.worker, "empty")
	assert.Equal(t, []WindowName{{Name: first.name, Namespace: "default"}}, empty.EarlierWindows)

	serviceAttach(f.loop, keyedReq("late", "alice", "a"))
	f.expireKeyed("late")
	assert.Equal(t, []WindowName{{Name: second.name, Namespace: "default"}},
		keyedOutcome(t, f.worker, "late").EarlierWindows)
}
