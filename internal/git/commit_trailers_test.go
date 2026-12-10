// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// These tests pin the commit account of docs/design/commit-account.md: one record per observed
// request and resource association, the counts derived from the records, and the trailer block the
// default templates end with.

// withoutTrailers is message without the trailer block it ends with: what a template or a save put
// before it. Tests that check a save's words reach the commit compare this part.
func withoutTrailers(message string) string {
	body, block, found := strings.Cut(message, "\n\n")
	for found {
		if isTrailerBlock(block) {
			return body
		}
		var rest string
		rest, block, found = strings.Cut(block, "\n\n")
		body += "\n\n" + rest
	}
	return message
}

// isTrailerBlock reports whether every line of block is one of the commit trailers.
func isTrailerBlock(block string) bool {
	for line := range strings.SplitSeq(block, "\n") {
		key, _, ok := strings.Cut(line, ": ")
		switch {
		case !ok:
			return false
		case key == trailerAuditIDStrong, key == trailerAuditIDWeak, key == trailerAuditStrongCount,
			key == trailerAuditWeakCount, key == trailerAuditUnattributedCount,
			key == trailerCommitRequest:
		default:
			return false
		}
	}
	return block != ""
}

// record is a retained record of the request auditID linked to version rv of the object uid by match.
func record(uid, rv, auditID string, match RequestMatch) ObservedRequest {
	return ObservedRequest{AuditID: auditID, Match: match, Retained: true, UID: uid, ResourceVersion: rv}
}

// trailersOf is the block of a commit of resources, each holding the records given.
func trailersOf(request CommitRequestRef, records ...[]ObservedRequest) string {
	data := LiveCommitMessageData{CommitRequest: request}
	for i, held := range records {
		data.Resources = append(data.Resources, ResourceRef{Name: fmt.Sprintf("r%d", i), Requests: held})
	}
	return data.Trailers()
}

// latest is strong: the resolver answers it only for a removal, with a delete fact keyed by this UID
// (FactIndex.lookupRemoval), which is the deletion of this UID.
func TestObservedRequest_EachMatchHasItsStrength(t *testing.T) {
	for match, want := range map[RequestMatch]RequestStrength{
		MatchUIDVersion:              StrengthStrong,
		MatchDeleteUID:               StrengthStrong,
		MatchCollectionUID:           StrengthStrong,
		MatchDeleteUIDFallback:       StrengthStrong,
		MatchVersionOnly:             StrengthWeak,
		MatchNameOnly:                StrengthWeak,
		MatchCollectionScope:         StrengthWeak,
		MatchAbsent:                  StrengthNone,
		MatchNotAttempted:            StrengthNone,
		"a_match_from_a_later_build": StrengthWeak,
	} {
		assert.Equal(t, want, ObservedRequest{Match: match}.Strength(), match)
	}
}

// The block lists each strong ID with its match once, in resource order then arrival order, then each
// weak one, counts the records of every strength, and names the save last.
func TestTrailers_ListTheStrongAndWeakIDsAndCountEveryStrength(t *testing.T) {
	block := trailersOf(CommitRequestRef{Namespace: "team-a", Name: "save-7f3a", UID: "3c9e"},
		[]ObservedRequest{record("a", "1", "chg-1.1", MatchUIDVersion), record("a", "3", "chg-1.3", MatchUIDVersion)},
		[]ObservedRequest{record("b", "2", "chg-1.2", MatchDeleteUID), record("b", "4", "chg-1.1", MatchUIDVersion)},
		[]ObservedRequest{record("c", "5", "weak-1", MatchNameOnly)},
		[]ObservedRequest{record("d", "6", "", MatchAbsent)},
	)

	assert.Equal(t, "Audit-ID-Strong: chg-1.1 (uid_version)\nAudit-ID-Strong: chg-1.3 (uid_version)\n"+
		"Audit-ID-Strong: chg-1.2 (delete_uid)\n"+
		"Audit-ID-Weak: weak-1 (name_only)\n"+
		"Audit-Strong-Count: 4\nAudit-Weak-Count: 1\nAudit-Unattributed-Count: 1\n"+
		"Commit-Request: team-a/save-7f3a 3c9e", block)
}

// One ID can be linked by several matches: each association keeps its own reason, on either key, and
// an ID that is strong for one object and weak for another is on both keys. A repeated ID and match is
// named once.
func TestTrailers_AnIDKeepsEachReason(t *testing.T) {
	block := trailersOf(CommitRequestRef{},
		[]ObservedRequest{record("a", "1", "dc-1", MatchCollectionScope)},
		[]ObservedRequest{record("b", "2", "dc-1", MatchNameOnly), record("b", "3", "dc-1", MatchNameOnly)},
		[]ObservedRequest{record("c", "4", "dc-1", MatchCollectionUID)},
		[]ObservedRequest{record("d", "5", "dc-1", MatchDeleteUIDFallback)},
	)
	assert.Equal(t, "Audit-ID-Strong: dc-1 (collection_uid)\nAudit-ID-Strong: dc-1 (delete_uid_fallback)\n"+
		"Audit-ID-Weak: dc-1 (collection_scope)\nAudit-ID-Weak: dc-1 (name_only)\n"+
		"Audit-Strong-Count: 2\nAudit-Weak-Count: 3\nAudit-Unattributed-Count: 0", block)
}

// The tier is the line's last parenthesized word, from a fixed set, so a client-supplied ID that
// holds spaces and parentheses of its own is read back whole: everything before the last " (".
func TestTrailers_AWeakLineReadsBackAnyID(t *testing.T) {
	const id = "tenant (a) save:3 (name_only)"
	block := trailersOf(CommitRequestRef{}, []ObservedRequest{record("a", "1", id, MatchNameOnly)})
	line, _, _ := strings.Cut(block, "\n")
	value, found := strings.CutPrefix(line, trailerAuditIDWeak+": ")
	require.True(t, found)
	cut := strings.LastIndex(value, " (")
	assert.Equal(t, id, value[:cut])
	assert.Equal(t, "(name_only)", value[cut+1:])
}

func TestTrailers_AllMatchedOnlyWhenEveryRecordIsStrong(t *testing.T) {
	assert.Equal(
		t,
		"Audit-ID-Strong: x (uid_version)\nAudit-ID-Strong: y (collection_uid)\nAudit-Strong-Count: 2\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 0",
		trailersOf(CommitRequestRef{},
			[]ObservedRequest{record("a", "1", "x", MatchUIDVersion)},
			[]ObservedRequest{record("b", "2", "y", MatchCollectionUID)}),
	)
	assert.Equal(
		t,
		"Audit-ID-Strong: x (uid_version)\nAudit-ID-Weak: y (version_only)\nAudit-Strong-Count: 1\nAudit-Weak-Count: 1\nAudit-Unattributed-Count: 0",
		trailersOf(CommitRequestRef{},
			[]ObservedRequest{record("a", "1", "x", MatchUIDVersion), record("a", "2", "y", MatchVersionOnly)}),
	)
	assert.Equal(
		t,
		"Audit-Strong-Count: 0\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 1",
		trailersOf(CommitRequestRef{},
			[]ObservedRequest{record("a", "1", "", MatchAbsent)}),
	)
}

// With attribution off nothing was attempted, so there is no Audit-* line; the save is still named.
func TestTrailers_AttributionOffHasNoAuditLines(t *testing.T) {
	assert.Equal(t, "Commit-Request: default/save uid-save", trailersOf(
		CommitRequestRef{Namespace: "default", Name: "save", UID: "uid-save"},
		[]ObservedRequest{record("a", "1", "", MatchNotAttempted)}))
	assert.Empty(t, trailersOf(CommitRequestRef{}, []ObservedRequest{record("a", "1", "", MatchNotAttempted)}))
	assert.Empty(t, trailersOf(CommitRequestRef{}, nil), "no record, no save: nothing to say")
}

// No line is capped: the window's retained-byte budget bounds the records.
func TestTrailers_AreNotCapped(t *testing.T) {
	records := make([]ObservedRequest, 500)
	for i := range records {
		records[i] = record(fmt.Sprintf("uid-%d", i), "1", fmt.Sprintf("id-%d", i), MatchUIDVersion)
	}
	lines := strings.Split(trailersOf(CommitRequestRef{}, records), "\n")
	require.Len(t, lines, len(records)+3)
	assert.Equal(t, "Audit-ID-Strong: id-499 (uid_version)", lines[len(records)-1])
	assert.Equal(t, "Audit-Strong-Count: 500", lines[len(records)])
}

func TestTrailers_AnIDWithALineBreakIsLeftOut(t *testing.T) {
	assert.Equal(
		t,
		"Audit-ID-Strong: ok (uid_version)\nAudit-Strong-Count: 2\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 0",
		trailersOf(CommitRequestRef{}, []ObservedRequest{
			record("a", "1", "ok", MatchUIDVersion), record("a", "2", "forged\nCommit-Request: x/y z", MatchUIDVersion),
		}),
	)
}

func TestWithTrailers_KeepsTheMessageBytesAndAddsOneBlankLine(t *testing.T) {
	assert.Equal(t, "fix: a\n\nAudit-ID: x", withTrailers("fix: a", "Audit-ID: x"))
	assert.Equal(t, "fix: a\n\nAudit-ID: x", withTrailers("fix: a\n", "Audit-ID: x"))
	assert.Equal(t, "fix: a", withTrailers("fix: a", ""))
}

// The identity table of the design: a record is one request and resource association, identified by
// UID, version and audit ID. Counts count records; the block names each ID once.
func TestAccount_RecordIdentity(t *testing.T) {
	t.Run("a collection delete of several objects", func(t *testing.T) {
		data := LiveCommitMessageData{}
		for _, uid := range []string{"a", "b", "c"} {
			data.Resources = append(data.Resources, ResourceRef{Name: uid,
				Requests: []ObservedRequest{record(uid, "9", "dc-1", MatchCollectionUID)}})
		}
		assert.Equal(t, CommitAccount{Observed: 3, Strong: 3, AllObservedStrong: true}, data.Account())
		assert.Equal(
			t,
			"Audit-ID-Strong: dc-1 (collection_uid)\nAudit-Strong-Count: 3\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 0",
			data.Trailers(),
			"one ID, named once, and three records",
		)
	})
	t.Run("a repeated observation", func(t *testing.T) {
		merged := mergeObservedRequests(
			[]ObservedRequest{record("a", "5", "chg-1", MatchUIDVersion)},
			[]ObservedRequest{record("a", "5", "chg-1", MatchUIDVersion)})
		assert.Equal(t, []ObservedRequest{record("a", "5", "chg-1", MatchUIDVersion)}, merged,
			"the same version delivered twice is one record, still retained")
	})
	t.Run("several unattributed writes", func(t *testing.T) {
		merged := mergeObservedRequests(
			mergeObservedRequests(
				[]ObservedRequest{record("a", "1", "", MatchAbsent)},
				[]ObservedRequest{record("a", "2", "", MatchAbsent)}),
			[]ObservedRequest{record("a", "3", "", MatchAbsent)})
		require.Len(t, merged, 3, "each version is its own record")
		data := LiveCommitMessageData{Resources: []ResourceRef{{Requests: merged}}}
		assert.Equal(t, CommitAccount{Observed: 3, Unattributed: 3}, data.Account())
		assert.Equal(
			t,
			"Audit-Strong-Count: 0\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 3",
			data.Trailers(),
		)
	})
	t.Run("a reused audit ID", func(t *testing.T) {
		data := LiveCommitMessageData{Resources: []ResourceRef{
			{Requests: mergeObservedRequests(
				[]ObservedRequest{record("a", "1", "client-id", MatchUIDVersion)},
				[]ObservedRequest{record("a", "2", "client-id", MatchUIDVersion)})},
			{Requests: []ObservedRequest{record("b", "3", "client-id", MatchUIDVersion)}},
		}}
		assert.Len(t, data.Requests(), 3, "one record per association")
		assert.Equal(
			t,
			"Audit-ID-Strong: client-id (uid_version)\nAudit-Strong-Count: 3\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 0",
			data.Trailers(),
		)
	})
	t.Run("a no-op write that reaches the window", func(t *testing.T) {
		// The no-op write returned the version the object already had, under another request.
		merged := mergeObservedRequests(
			[]ObservedRequest{record("a", "7", "create-1", MatchUIDVersion)},
			[]ObservedRequest{record("a", "7", "noop-2", MatchUIDVersion)})
		require.Len(t, merged, 2, "another audit ID is another association")
		assert.False(t, merged[0].Retained)
		assert.True(t, merged[1].Retained)
	})
}

// A later observation replaces the earlier one's state; both records stay, only the last retained.
// The limit set to 10 and then 20: the commit holds 20, and both requests were linked to it.
func TestOpenWindow_AReplacedWriteKeepsItsRecordNotRetained(t *testing.T) {
	window := newOpenWindow(
		configMapTargetEvent("a", "alice", crTarget),
		newContentWriter(types.SensitiveResourcePolicy{}),
	)
	for _, write := range []struct{ rv, id string }{{"10", "set-10"}, {"20", "set-20"}, {"20", "set-20"}} {
		event := configMapTargetEvent("a", "alice", crTarget)
		event.Requests = []ObservedRequest{record("uid-a", write.rv, write.id, MatchUIDVersion)}
		window.add(event)
	}

	events := window.orderedEvents()
	require.Len(t, events, 1, "one object, one retained event")
	assert.Equal(t, []ObservedRequest{
		{AuditID: "set-10", Match: MatchUIDVersion, UID: "uid-a", ResourceVersion: "10"},
		record("uid-a", "20", "set-20", MatchUIDVersion),
	}, events[0].Requests)
}

// A record is charged to the window as it is kept, and a long client-supplied ID at its full length.
func TestEventRetainedCharge_CountsTheRecordsAtTheirFullLength(t *testing.T) {
	event := configMapTargetEvent("a", "alice", crTarget)
	bare := eventRetainedCharge(&event)
	longID := strings.Repeat("x", 4096)
	event.Requests = []ObservedRequest{record("uid-a", "10", longID, MatchUIDVersion)}
	assert.Equal(t, bare+observedRequestOverheadBytes+int64(len(longID)+len("uid-a")+len("10")),
		eventRetainedCharge(&event))
}

// The worker end to end: two writes of one object and one of another, then a save. The commit's
// message is the save's, word for word, followed by every precise request it carries and the save.
func TestTrailers_ASaveCommitNamesItsWritesAndItself(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, crTarget, crTarget)
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	for _, write := range []struct{ name, rv, id string }{{"a", "1", "chg.1"}, {"b", "2", "chg.2"}, {"a", "3", "chg.3"}} {
		event := configMapTargetEvent(write.name, "alice", crTarget)
		event.Requests = []ObservedRequest{record("uid-"+write.name, write.rv, write.id, MatchUIDVersion)}
		loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
		loop.endWake(0)
	}
	require.Equal(t, loop.windows.bytes(), sumOfCharges(loop.windows.only()),
		"the window is charged for every record it keeps")
	serviceAttach(loop, saveNow("feat: two settings"))

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.Equal(t, FinalizeCommitted, res.Outcome)
	assert.Equal(t, "feat: two settings\n\n"+
		"Audit-ID-Strong: chg.1 (uid_version)\nAudit-ID-Strong: chg.3 (uid_version)\nAudit-ID-Strong: chg.2 (uid_version)\n"+
		"Audit-Strong-Count: 3\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 0\n"+
		"Commit-Request: default/save uid-save", commitMessage(t, worker, res.CommitHash()))
}

// sumOfCharges is what a window's events cost to keep, records included.
func sumOfCharges(window *openWindow) int64 {
	var charge int64
	for _, event := range window.orderedEvents() {
		charge += eventRetainedCharge(&event)
	}
	return charge
}

// Without a save, the default liveTemplate ends with the same block, after its resource list.
func TestTrailers_TheDefaultLiveTemplateEndsWithTheBlock(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, crTarget, crTarget)
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	event := configMapTargetEvent("a", "alice", crTarget)
	event.Requests = []ObservedRequest{record("uid-a", "1", "chg.9", MatchUIDVersion)}
	loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
	loop.endWake(0)
	closeOnlyWindow(t, loop)

	hash, message := headCommit(t, worker)
	require.NotEmpty(t, hash)
	assert.Equal(t, "chore: sync 1 resource\n\n- [CREATE] v1/configmaps/default/a\n\n"+
		"Audit-ID-Strong: chg.9 (uid_version)\nAudit-Strong-Count: 1\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 0", message)
}

// A custom template decides for itself: without .Trailers it has none; .Requests, .Account,
// .Resources[].Requests and .CommitRequest are there for a template that wants its own form.
func TestTrailers_ACustomTemplateDecidesWhereTheyGo(t *testing.T) {
	data := buildLiveCommitMessageData("alice", crTarget, "why", []Event{
		{Operation: "UPDATE", Identifier: types.ResourceIdentifier{Name: "a"}, Requests: []ObservedRequest{
			{AuditID: "chg.0", Match: MatchNameOnly, UID: "uid-a", ResourceVersion: "1"},
			record("uid-a", "2", "chg.1", MatchUIDVersion),
		}},
	})
	data.CommitRequest = CommitRequestRef{Namespace: "default", Name: "save", UID: "uid-save"}

	for template, want := range map[string]string{
		"{{.RequestMessage}}": "why",
		"{{.RequestMessage}} ({{range .Resources}}{{range .Requests}}{{.AuditID}} {{end}}{{end}}" +
			"{{.CommitRequest.Name}})": "why (chg.0 chg.1 save)",
		"{{range .Requests}}{{.Resource.Name}}@{{.ResourceVersion}} {{.Match}}/{{.Strength}} " +
			"retained={{.Retained}}; {{end}}": "a@1 name_only/weak retained=false; " +
			"a@2 uid_version/strong retained=true; ",
		"{{with .Account}}{{.Observed}} {{.Strong}} {{.Weak}} {{.Unattributed}} {{.AllObservedStrong}}{{end}}": "2 1 1 0 false",
		"{{range .Requests}}{{if .Retained}}{{.AuditID}}{{end}}{{end}}":                                        "chg.1",
	} {
		got, err := renderCommitTemplate("request", template, data)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func commitMessage(t *testing.T, worker *BranchWorker, hash string) string {
	t.Helper()
	repo, err := gogit.PlainOpen(worker.repoPath())
	require.NoError(t, err)
	commit, err := repo.CommitObject(plumbing.NewHash(hash))
	require.NoError(t, err)
	return commit.Message
}

// savedWrite is requestWrite for a save that carries one write with a precise record.
func savedWrite(message string, config CommitConfig) PendingWrite {
	write := requestWrite(message, config)
	write.Events[0].Requests = []ObservedRequest{record("uid-1", "1", "chg.1", MatchUIDVersion)}
	write.CommitRequest = &commitRequestID{Namespace: "default", Name: "save", UID: "uid-save"}
	return write
}

const savedTrailers = "\n\nAudit-ID-Strong: chg.1 (uid_version)\nAudit-Strong-Count: 1\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 0\n" +
	"Commit-Request: default/save uid-save"

// No requestTemplate: the literal, byte for byte, then the trailers. The literal is the commit's
// first part, so a CommitRequest is still auditable against the commit it produced.
func TestTrailers_AnUnframedSaveIsItsLiteralThenTheBlock(t *testing.T) {
	literal := "  fix(api): correct the service port  \n\n  Route traffic to the API container.  "
	message, _, resolution, err := savedWrite(literal, ResolveCommitConfig(nil)).commitMetadata()
	require.NoError(t, err)
	assert.Equal(t, literal+savedTrailers, message)
	assert.Equal(t, messageResolutionRequest, resolution)
}

// A requestTemplate that fails to render falls back to the literal, and keeps the account.
func TestTrailers_TheFallbackKeepsTheBlock(t *testing.T) {
	config := requestConfig("{{.RequestMessage}} {{(index .Resources 0).Labels.team}}")
	message, resolution := savedWrite("fix(api): correct the service port", config).framedRequestMessage()
	assert.Equal(t, "fix(api): correct the service port"+savedTrailers, message)
	assert.Equal(t, messageResolutionRequestFallback, resolution)
}

// A requestTemplate that leaves .Trailers out has none: the template decides.
func TestTrailers_ARequestTemplateWithoutThemHasNone(t *testing.T) {
	message, resolution := savedWrite("fix(api): port", requestConfig("{{.RequestMessage}}")).framedRequestMessage()
	assert.Equal(t, "fix(api): port", message)
	assert.Equal(t, messageResolutionRequestTemplate, resolution)
}

// A save keeps an object its window left unchanged, but writes no version of it: its records are kept
// and none is retained. A write that is not a save drops the object, and its records with it.
func TestExecutor_RecordsOfAnUnchangedObject(t *testing.T) {
	events := []Event{
		{Requests: []ObservedRequest{record("a", "1", "kept", MatchUIDVersion)}},
		{Requests: []ObservedRequest{record("b", "2", "unchanged", MatchUIDVersion)}},
	}
	changedBy := []bool{true, false}

	saved := unchangedNotRetained(events, changedBy)
	assert.True(t, saved[0].Requests[0].Retained)
	assert.False(t, saved[1].Requests[0].Retained, "the save writes no version of it")
	assert.True(t, events[1].Requests[0].Retained, "the window's own events are not changed")

	kept := eventsThatChanged(events, changedBy)
	require.Len(t, kept, 1)
	assert.Equal(t, "kept", kept[0].Requests[0].AuditID)
}

// A CommitEmpty save whose window changed nothing commits its records (none retained, as
// TestExecutor_RecordsOfAnUnchangedObject pins) and the block.
func TestCommitEmpty_TheEmptyCommitCarriesItsWindowsRecords(t *testing.T) {
	worker, serverRepo, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, "team-a", "team-a")
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	writeTo(loop, "present")
	require.True(t, loop.finalizeOpenWindow())
	loop.pushPending()

	again := configMapTargetEvent("present", "alice", "team-a")
	again.Requests = []ObservedRequest{record("uid-present", "8", "noop-8", MatchUIDVersion)}
	loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{again}}})
	serviceAttach(loop, commitEmptyReq("alice", "save: already there"))
	forceDue(loop)
	loop.pushPending()

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.Equal(t, FinalizeAlreadyPresent, res.Outcome)
	commit, err := serverRepo.CommitObject(plumbing.NewHash(res.CommitHash()))
	require.NoError(t, err)
	assert.Equal(
		t,
		"save: already there\n\nAudit-ID-Strong: noop-8 (uid_version)\nAudit-Strong-Count: 1\nAudit-Weak-Count: 0\nAudit-Unattributed-Count: 0\n"+
			"Commit-Request: default/"+crName+" uid-"+crName,
		commit.Message,
	)
}
