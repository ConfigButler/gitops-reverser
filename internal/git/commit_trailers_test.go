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

// withoutTrailers is message without the trailer block commitTrailers ends it with: what a template
// or a save put before it. Tests that check a save's words reach the commit compare this part.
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
		if !ok || (key != trailerAuditID && key != trailerAuditIDOmitted && key != trailerCommitRequest) {
			return false
		}
	}
	return block != ""
}

func TestCommitTrailers_ListEachRequestOnceInResourceOrderThenTheSave(t *testing.T) {
	block := commitTrailers([]ResourceRef{
		{Name: "a", AuditIDs: []string{"chg-1.1", "chg-1.3"}},
		{Name: "b", AuditIDs: []string{"chg-1.2", "chg-1.1"}}, // chg-1.1 touched both
		{Name: "c"}, // a write attribution did not name
	}, CommitRequestRef{Namespace: "team-a", Name: "save-7f3a", UID: "3c9e"})

	assert.Equal(t, "Audit-ID: chg-1.1\nAudit-ID: chg-1.3\nAudit-ID: chg-1.2\n"+
		"Commit-Request: team-a/save-7f3a 3c9e", block)
}

func TestCommitTrailers_EmptyWhenThereIsNothingToSay(t *testing.T) {
	assert.Empty(t, commitTrailers([]ResourceRef{{Name: "a"}}, CommitRequestRef{}))
}

func TestCommitTrailers_CapTheAuditIDLinesAndCountTheRest(t *testing.T) {
	ids := make([]string, maxAuditIDTrailers+7)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	block := commitTrailers([]ResourceRef{{AuditIDs: ids}}, CommitRequestRef{})

	lines := strings.Split(block, "\n")
	require.Len(t, lines, maxAuditIDTrailers+1)
	assert.Equal(t, "Audit-ID: id-0", lines[0])
	assert.Equal(t, "Audit-ID-Omitted: 7", lines[maxAuditIDTrailers])
}

func TestCommitTrailers_AnIDWithALineBreakIsLeftOut(t *testing.T) {
	block := commitTrailers([]ResourceRef{{AuditIDs: []string{"ok", "forged\nCommit-Request: x/y z"}}},
		CommitRequestRef{})
	assert.Equal(t, "Audit-ID: ok", block)
}

func TestWithTrailers_KeepsTheMessageBytesAndAddsOneBlankLine(t *testing.T) {
	assert.Equal(t, "fix: a\n\nAudit-ID: x", withTrailers("fix: a", "Audit-ID: x"))
	assert.Equal(t, "fix: a\n\nAudit-ID: x", withTrailers("fix: a\n", "Audit-ID: x"))
	assert.Equal(t, "fix: a", withTrailers("fix: a", ""))
}

func TestOpenWindow_ACoalescedWriteKeepsTheAuditIDsOfTheWritesItReplaced(t *testing.T) {
	window := newOpenWindow(
		configMapTargetEvent("a", "alice", crTarget),
		newContentWriter(types.SensitiveResourcePolicy{}),
	)
	for _, id := range []string{"first", "second", "first"} {
		event := configMapTargetEvent("a", "alice", crTarget)
		event.AuditIDs = []string{id}
		window.add(event)
	}

	events := window.orderedEvents()
	require.Len(t, events, 1, "one object, one retained event")
	assert.Equal(t, []string{"first", "second"}, events[0].AuditIDs)
}

// The worker end to end: two writes of one object and one of another, then a save. The commit's
// message is the save's, word for word, followed by every write it carries and the save itself.
func TestTrailers_ASaveCommitNamesItsWritesAndItself(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, crTarget, crTarget)
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	for _, write := range []struct{ name, id string }{{"a", "chg.1"}, {"b", "chg.2"}, {"a", "chg.3"}} {
		event := configMapTargetEvent(write.name, "alice", crTarget)
		event.AuditIDs = []string{write.id}
		loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
		loop.endWake(0)
	}
	serviceAttach(loop, saveNow("feat: two settings"))

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.Equal(t, FinalizeCommitted, res.Outcome)
	assert.Equal(t, "feat: two settings\n\n"+
		"Audit-ID: chg.1\nAudit-ID: chg.3\nAudit-ID: chg.2\n"+
		"Commit-Request: default/save uid-save", commitMessage(t, worker, res.Commit))
}

// Without a save, the default liveTemplate ends with the same block, after its resource list.
func TestTrailers_TheDefaultLiveTemplateEndsWithTheBlock(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, crTarget, crTarget)
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	event := configMapTargetEvent("a", "alice", crTarget)
	event.AuditIDs = []string{"chg.9"}
	loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
	loop.endWake(0)
	closeOnlyWindow(t, loop)

	hash, message := headCommit(t, worker)
	require.NotEmpty(t, hash)
	assert.Equal(t, "chore: sync 1 resource\n\n- [CREATE] v1/configmaps/default/a\n\nAudit-ID: chg.9", message)
}

// A custom template decides for itself: without .Trailers it has none; .Resources[].AuditIDs and
// .CommitRequest are there for a template that wants its own form.
func TestTrailers_ACustomTemplateDecidesWhereTheyGo(t *testing.T) {
	data := buildLiveCommitMessageData("alice", crTarget, "why", []Event{
		{Operation: "UPDATE", AuditIDs: []string{"chg.1"}},
	})
	data.CommitRequest = CommitRequestRef{Namespace: "default", Name: "save", UID: "uid-save"}

	for template, want := range map[string]string{
		"{{.RequestMessage}}": "why",
		"{{.RequestMessage}} ({{range .Resources}}{{range .AuditIDs}}{{.}}{{end}}{{end}}, {{.CommitRequest.Name}})": "why (chg.1, save)",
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

// savedWrite is requestWrite for a save that carries one write with an audit ID.
func savedWrite(message string, config CommitConfig) PendingWrite {
	write := requestWrite(message, config)
	write.Events[0].AuditIDs = []string{"chg.1"}
	write.CommitRequest = &commitRequestID{Namespace: "default", Name: "save", UID: "uid-save"}
	return write
}

const savedTrailers = "\n\nAudit-ID: chg.1\nCommit-Request: default/save uid-save"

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
