// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// commitNamed is a commit of hash as a result carries it, and nil for an empty hash: no commit was made.
func commitNamed(hash string) *v1alpha3.LastCommit {
	if hash == "" {
		return nil
	}
	return &v1alpha3.LastCommit{Hash: hash}
}

// A status carries the first line of a message, and no more of it than its schema allows.
func TestCommitSubject(t *testing.T) {
	long := strings.Repeat("é", maxCommitSubject)
	for name, tc := range map[string]struct{ message, want string }{
		"one line":               {"save: one", "save: one"},
		"a body and trailers":    {"save: one\n\nbody\n\nCommit-Request: a/b", "save: one"},
		"windows line endings":   {"save: one\r\n\r\nbody", "save: one"},
		"blank lines before it":  {"\n\nsave: one\n", "save: one"},
		"empty":                  {"", ""},
		"as long as it may be":   {long, long},
		"cut between characters": {long + "é", long},
		"not UTF-8":              {"caf\xe9 au lait", "caf� au lait"},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tc.want, commitSubject(tc.message)) })
	}
}

// A commit request reports the commit as the remote holds it, read from the commit itself. The author is
// the one Git names, with the committer's date.
func TestAttach_TheResultDescribesTheCommitOnTheRemote(t *testing.T) {
	worker, serverRepo, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, "team-a", "team-a")
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	loop.handleQueueItem(WorkItem{Request: &WriteRequest{
		Events: []Event{configMapTargetEvent("held", "alice", "team-a")},
	}})
	req := attachReq("alice", 0)
	req.Message = "save: one"
	serviceAttach(loop, req)

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.NotNil(t, res.LastCommit)
	ref, err := serverRepo.Reference(plumbing.NewBranchReferenceName("main"), true)
	require.NoError(t, err)
	commit, err := serverRepo.CommitObject(ref.Hash())
	require.NoError(t, err)

	assert.Equal(t, ref.Hash().String(), res.LastCommit.Hash)
	assert.Equal(t, "save: one", res.LastCommit.Message.Subject)
	assert.Equal(
		t,
		v1alpha3.LastCommitAuthor{Name: "alice", Email: "alice@noreply.cluster.local"},
		res.LastCommit.Author,
	)
	assert.Equal(t, commit.Author.Email, res.LastCommit.Author.Email)
	assert.WithinDuration(t, commit.Committer.When, res.LastCommit.CommittedAt.Time, time.Second)
}
