// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin what step 1 of docs/design/commit-trailers-and-watched-saves.md builds on: once a
// save reaches the branch queue in order with its writes, the queue's order alone decides what the
// save holds. A save that ends its window at once (maxDuration "0s") takes exactly its author's
// writes queued before it, and none queued after it. Nothing here is new behavior; what step 1
// changes is that a save filed after its writes also ARRIVES after them, which today's separate
// CommitRequest path does not promise.

// saveNow is a save that attaches to its author's open window and ends it at once: the shape a
// client uses when it saves after writing.
func saveNow(author, message string) *AttachCommitRequest {
	req := attachReq(author, 0)
	req.Message = message
	return req
}

// queueWrite queues one write of a ConfigMap by author, as the watch delivers it.
func queueWrite(loop *branchWorkerEventLoop, name, author string) {
	loop.handleQueueItem(WorkItem{Request: &WriteRequest{
		Events: []Event{configMapTargetEvent(name, author, crTarget)},
	}})
	loop.endWake(0)
}

// committedFiles is the set of ConfigMap files the commit changed, relative to the repository root.
// The folder's bootstrap files, which the first commit to a folder adds, are left out.
func committedFiles(t *testing.T, worker *BranchWorker, hash string) []string {
	t.Helper()
	repo, err := gogit.PlainOpen(worker.repoPath())
	require.NoError(t, err)
	commit, err := repo.CommitObject(plumbing.NewHash(hash))
	require.NoError(t, err)
	stats, err := commit.Stats()
	require.NoError(t, err)
	files := make([]string, 0, len(stats))
	for _, stat := range stats {
		if strings.HasPrefix(stat.Name, crTarget+"/default/configmaps/") {
			files = append(files, stat.Name)
		}
	}
	return files
}

func configMapFile(name string) string { return crTarget + "/default/configmaps/" + name + ".yaml" }

// closeOnlyWindow runs out the one open window's maxDuration, so it commits now.
func closeOnlyWindow(t *testing.T, loop *branchWorkerEventLoop) {
	t.Helper()
	open := loop.windows.all()
	require.Len(t, open, 1)
	open[0].timers.maxAt = time.Now().Add(-time.Millisecond)
	loop.closeOrArmWindow()
	loop.endWake(0)
}

// headCommit is the commit the branch points at.
func headCommit(t *testing.T, worker *BranchWorker) (string, string) {
	t.Helper()
	repo, err := gogit.PlainOpen(worker.repoPath())
	require.NoError(t, err)
	ref, err := repo.Reference(plumbing.NewBranchReferenceName("main"), true)
	require.NoError(t, err)
	commit, err := repo.CommitObject(ref.Hash())
	require.NoError(t, err)
	return ref.Hash().String(), commit.Message
}

// TestSaveOrder_ASaveAfterItsWritesEndsTheChange: write, write, save, write. The save's commit holds
// the two writes queued before it and carries its message; the write queued after it opens a window
// of its own.
func TestSaveOrder_ASaveAfterItsWritesEndsTheChange(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, crTarget, crTarget)
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	queueWrite(loop, "first", "alice")
	queueWrite(loop, "second", "alice")
	serviceAttach(loop, saveNow("alice", "save: the first two"))
	queueWrite(loop, "after", "alice")

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.NoError(t, res.Err)
	require.Equal(t, FinalizeCommitted, res.Outcome)
	files := committedFiles(t, worker, res.Commit)
	assert.ElementsMatch(t, []string{configMapFile("first"), configMapFile("second")}, files,
		"the save holds exactly the writes queued before it")

	open := loop.windows.all()
	require.Len(t, open, 1, "the write queued after the save opened a window of its own")
	assert.Nil(t, open[0].pendingCR, "and no save is attached to it")
}

// TestSaveOrder_AWriteQueuedAfterItsSaveMissesIt is the failure A2 guards against. The person wrote
// "late" before saving, but its event reached the queue after the save: the save's commit holds only
// "early", and "late" commits on its own, with the generated message. Same author, same files, same
// save; only the queue order differs from the test above.
func TestSaveOrder_AWriteQueuedAfterItsSaveMissesIt(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, crTarget, crTarget)
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	const message = "save: early and late"
	queueWrite(loop, "early", "alice")
	serviceAttach(loop, saveNow("alice", message))
	queueWrite(loop, "late", "alice") // written before the save, queued after it

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.Equal(t, FinalizeCommitted, res.Outcome)
	assert.ElementsMatch(t, []string{configMapFile("early")}, committedFiles(t, worker, res.Commit),
		"a save holds what is queued before it, not what its author meant")

	closeOnlyWindow(t, loop)
	hash, headMessage := headCommit(t, worker)
	assert.NotEqual(t, res.Commit, hash, "the late write is a commit of its own")
	assert.ElementsMatch(t, []string{configMapFile("late")}, committedFiles(t, worker, hash))
	assert.NotContains(t, headMessage, message, "without the save's message")
}

// TestSaveOrder_AnotherAuthorsWriteBeforeTheSaveStaysOut: Alice writes, Bob writes a file of his
// own, Alice saves. Concurrent windows keep Bob's write in his window, so Alice's save holds only
// hers, and Bob's window stays open for him. A first commit puts the folder's bootstrap files in
// Git: until they are, no write can be proven independent, and the windows stay serial.
func TestSaveOrder_AnotherAuthorsWriteBeforeTheSaveStaysOut(t *testing.T) {
	worker, _, _ := setupCommitPushSplitWorker(t)
	createPlainGitTarget(t, worker, crTarget, crTarget)
	loop := newBranchWorkerEventLoop(worker, time.Hour)
	defer loop.stopTimers()

	queueWrite(loop, "seed", "carol")
	closeOnlyWindow(t, loop)

	queueWrite(loop, "alices", "alice")
	queueWrite(loop, "bobs", "bob")
	require.Len(t, loop.windows.all(), 2, "proven-independent files: one window per author")
	serviceAttach(loop, saveNow("alice", "save: alice's change"))

	res, ok := outcome(t, worker)
	require.True(t, ok)
	require.Equal(t, FinalizeCommitted, res.Outcome)
	assert.ElementsMatch(t, []string{configMapFile("alices")}, committedFiles(t, worker, res.Commit))

	open := loop.windows.all()
	require.Len(t, open, 1)
	assert.Equal(t, "bob", open[0].Author, "Bob's window is untouched by Alice's save")
}
