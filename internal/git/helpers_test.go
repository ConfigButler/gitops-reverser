// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// initLocalRepo sets up a test workspace by cloning a remote.
// It handles:
// 1. Standard Cloning (defaults to 'main').
// 2. Empty Remote Repositories (fall back to Init + Add Remote).
// 3. Switching branches (handling "unborn" HEADs vs existing history).
// 4. Creating new branches based on Remote versions (if they exist) or local HEAD.
func initLocalRepo(
	tb testing.TB,
	localPath, remoteURL, checkoutBranch string,
) (*git.Repository, *git.Worktree) {
	tb.Helper()

	// --- 1. Clone or Init ---
	repo, err := git.PlainClone(localPath, &git.CloneOptions{
		URL: remoteURL,
	})

	// Handle the "Remote is empty" edge case
	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		repo, err = git.PlainInit(localPath, false)
		require.NoError(tb, err)

		_, err = repo.CreateRemote(&config.RemoteConfig{
			Name: "origin",
			URLs: []string{remoteURL},
		})
		require.NoError(tb, err)
	} else {
		// Any other error is a real failure
		require.NoError(tb, err)
	}

	// go-git v6 refuses to commit when an ambient commit.gpgSign is true and no signer is
	// registered, and a developer machine commonly sets it globally. Production pins the same
	// setting when it initialises a repository; do it here so tests are hermetic.
	require.NoError(tb, PinExplicitSigningPolicy(repo))

	worktree, err := repo.Worktree()
	require.NoError(tb, err)

	// EXIT 1: If no specific branch requested, we are done.
	if checkoutBranch == "" {
		return repo, worktree
	}

	// --- 2. Handle Empty/Unborn Repo ---
	// Check if the repo has ANY history. If 'HEAD' cannot be resolved, it's empty.
	_, err = repo.Head()
	if err != nil {
		// The repo is empty. We cannot "Checkout".
		// We must manually point the symbolic HEAD to the desired branch name.
		err = setHead(repo, checkoutBranch)
		require.NoError(tb, err)
		return repo, worktree
	}

	// --- 3. Handle Repo with History ---
	branchRefName := plumbing.NewBranchReferenceName(checkoutBranch)

	// Try A: Simple Checkout (Assuming local branch exists)
	err = worktree.Checkout(&git.CheckoutOptions{
		Branch: branchRefName,
		Force:  true,
	})

	// Try B: Local branch missing -> We must create it.
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		var startPointHash plumbing.Hash

		// Logic: Do we track an existing remote branch (origin/feature), or branch off HEAD (main)?
		remoteRefName := plumbing.NewRemoteReferenceName("origin", checkoutBranch)
		remoteRef, errRef := repo.Reference(remoteRefName, true)

		if errRef == nil {
			// Found on remote: We track origin/feature
			startPointHash = remoteRef.Hash()
		} else {
			// Not on remote: We branch off local HEAD (e.g. main)
			head, errHead := repo.Head()
			require.NoError(tb, errHead, "HEAD must exist if we passed step 2")
			startPointHash = head.Hash()
		}

		err = worktree.Checkout(&git.CheckoutOptions{
			Hash:   startPointHash,
			Branch: branchRefName,
			Create: true,
			Force:  true,
		})
	}

	require.NoError(tb, err)
	return repo, worktree
}

func commitFileChange(tb testing.TB, worktree *git.Worktree, repoFolder, file, content string) plumbing.Hash {
	tb.Helper()

	// Create file, and the folders it sits in
	require.NoError(tb, os.MkdirAll(filepath.Dir(filepath.Join(repoFolder, file)), 0o755))
	err := os.WriteFile(filepath.Join(repoFolder, file), []byte(content), 0600)
	require.NoError(tb, err)

	_, err = worktree.Add(file)
	require.NoError(tb, err)

	createdHash, err := worktree.Commit("Client commit", &git.CommitOptions{
		Author: &object.Signature{Name: "Client", Email: "client@example.com", When: time.Now()},
	})
	require.NoError(tb, err)
	return createdHash
}

// simulateClientCommitOnDisk simulates a client cloning, committing, and pushing to a remote using disk storage.
// It creates a fresh temporary workspace for every call to ensure isolation.
func simulateClientCommitOnDisk(tb testing.TB, remoteURL, branchShort, file, content string) plumbing.Hash {
	tb.Helper()

	// 1. Use a fresh directory for this "client"
	// This ensures no leftover state from previous simulations interferes
	clientPath := filepath.Join(tb.TempDir(), fmt.Sprintf("client-%s", branchShort))

	// 2. Reuse initLocalRepo
	// This handles:
	// - Cloning (getting 'main' by default)
	// - Handling empty repos (initing if needed)
	// - creating the new branch 'branchShort' based on 'main' (if 'branchShort' doesn't exist yet)
	repo, worktree := initLocalRepo(tb, clientPath, remoteURL, branchShort)

	// 3. Commit the change
	createdHash := commitFileChange(tb, worktree, clientPath, file, content)

	// 3. Push with Explicit RefSpec (won't push new branches without it)
	refSpecStr := fmt.Sprintf("refs/heads/%s:refs/heads/%s", branchShort, branchShort)
	err := repo.Push(&git.PushOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec(refSpecStr),
		},
	})
	require.NoError(tb, err)

	return createdHash
}

// createBareRepo initializes a bare repository at the given path.
func createBareRepo(tb testing.TB, path string) *git.Repository {
	tb.Helper()

	err := os.MkdirAll(path, 0750)
	require.NoError(tb, err)

	repo, err := git.PlainInit(path, true) // true = bare
	require.NoError(tb, err)
	require.NoError(tb, PinExplicitSigningPolicy(repo))

	setHeadToMain(repo)

	return repo
}

func newTestBranchWorker(
	remoteURL,
	providerName,
	branch string,
	extraObjects ...client.Object,
) (*BranchWorker, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := configv1alpha3.AddToScheme(scheme); err != nil {
		return nil, err
	}

	objects := make([]client.Object, 0, len(extraObjects)+1)
	objects = append(objects, extraObjects...)
	// The UID is what a worker's on-disk state is keyed by, so two test workers have to differ here
	// exactly as two GitProviders would in a cluster. The REMOTE is part of it, not only the name:
	// these fixtures each build their own fake client, so two of them routinely use one provider
	// name against different remotes, and a UID derived from the name alone would hand them the
	// same checkout — one fixture's files appearing in another's.
	digest := sha256.Sum256([]byte(remoteURL))
	providerUID := k8stypes.UID("uid-" + providerName + "-" + hex.EncodeToString(digest[:8]))
	objects = append(objects, &configv1alpha3.GitProvider{
		ObjectMeta: metav1.ObjectMeta{
			Name:      providerName,
			Namespace: "default",
			UID:       providerUID,
		},
		Spec: configv1alpha3.GitProviderSpec{
			URL: remoteURL,
		},
	})

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	worker := NewBranchWorker(
		k8sClient,
		logr.Discard(),
		providerName,
		"default",
		branch,
		RepoIdentity{ProviderUID: providerUID, URL: remoteURL},
		nil,
		BranchWorkerLimits{},
	)
	// The GitBranch's UID names the checkout, as it does for every worker the WorkerManager starts,
	// so it differs wherever the provider UID above does, and per branch too.
	branchDigest := sha256.Sum256([]byte(string(providerUID) + "\x00" + branch))
	worker.GitBranchUID = k8stypes.UID("uid-gitbranch-" + hex.EncodeToString(branchDigest[:8]))
	worker.ctx = context.Background()
	return worker, nil
}

// makeEvent builds a ConfigMap event by alice for commit planning tests.
func makeEvent(name string) Event {
	const target = "team-a"

	return Event{
		Operation: "UPDATE",
		Identifier: types.ResourceIdentifier{
			Group:     "",
			Version:   "v1",
			Resource:  "configmaps",
			Namespace: "default",
			Name:      name,
		},
		Object: &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]interface{}{
					"name":      name,
					"namespace": "default",
				},
				"data": map[string]interface{}{"v": "v1"},
			},
		},
		UserInfo:           UserInfo{Username: "alice"},
		Path:               "team-" + target,
		GitTargetName:      target,
		GitTargetNamespace: "default",
	}
}

// simulateSimpleMerge merges source content into destination, pushes the destination,
// and deletes the source branch ref locally and remotely.
func simulateSimpleMerge(tb testing.TB, repoURL, srcBranchShort, dstBranchShort string) plumbing.Hash {
	tb.Helper()

	tempDir := tb.TempDir()
	localPath := filepath.Join(tempDir, "local")
	sourceFilesDir := filepath.Join(tempDir, "source-files")

	// Clone the repository
	repo, err := git.PlainClone(localPath, &git.CloneOptions{
		URL: repoURL,
	})
	require.NoError(tb, err)
	require.NoError(tb, PinExplicitSigningPolicy(repo))

	worktree, err := repo.Worktree()
	require.NoError(tb, err)

	// Ensure local branch for source exists
	srcBranch := plumbing.NewBranchReferenceName(srcBranchShort)
	if _, err := repo.Reference(srcBranch, true); err != nil {
		err = worktree.Checkout(&git.CheckoutOptions{
			Branch: srcBranch,
			Create: true,
		})
		require.NoError(tb, err)
	}

	// Ensure local branch for destination exists
	dstBranch := plumbing.NewBranchReferenceName(dstBranchShort)
	if _, err := repo.Reference(dstBranch, true); err != nil {
		err = worktree.Checkout(&git.CheckoutOptions{
			Branch: dstBranch,
			Create: true,
		})
		require.NoError(tb, err)
	}

	// Checkout the source branch and copy its files
	err = worktree.Checkout(&git.CheckoutOptions{
		Branch: srcBranch,
	})
	require.NoError(tb, err)

	// Create temp directory for source files
	err = os.MkdirAll(sourceFilesDir, 0750)
	require.NoError(tb, err)

	// Copy source files to temp dir (excluding .git to avoid corruption)
	err = exec.Command("rsync", "-a", "--exclude=.git", localPath+"/", sourceFilesDir+"/").Run()
	require.NoError(tb, err)

	// Checkout the destination branch
	err = worktree.Checkout(&git.CheckoutOptions{
		Branch: dstBranch,
	})
	require.NoError(tb, err)

	// Copy source files over destination, overwriting conflicts (preserving .git)
	err = exec.Command("rsync", "-a", "--exclude=.git", sourceFilesDir+"/", localPath+"/").Run()
	require.NoError(tb, err)

	// Add all changes
	_, err = worktree.Add(".")
	require.NoError(tb, err)

	// Commit the merge
	_, err = worktree.Commit(
		fmt.Sprintf("Simple 'rebase' of branch '%s' into '%s'", srcBranchShort, dstBranchShort),
		&git.CommitOptions{
			Author: &object.Signature{
				Name:  "Client",
				Email: "client@example.com",
				When:  time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC),
			},
			AllowEmptyCommits: true,
		},
	)
	require.NoError(tb, err)

	// Push the updated destination branch
	err = repo.Push(&git.PushOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec(fmt.Sprintf("+%s:%s", dstBranch, dstBranch)),
			config.RefSpec(":" + srcBranch), // empty local source means delete
		},
	})
	require.NoError(tb, err)

	// Return the newly create commit hash
	head, err := repo.Head()
	require.NoError(tb, err)
	return head.Hash()
}

// Helper function to create test events.
func createTestEvent(tb testing.TB, name string) Event {
	tb.Helper()

	namespace := "default"
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
			},
		},
	}
	return Event{
		Object: obj,
		Identifier: types.ResourceIdentifier{
			Group:     "",
			Version:   "v1",
			Resource:  "pods",
			Namespace: namespace,
			Name:      name,
		},
		Operation: "CREATE",
		UserInfo: UserInfo{
			Username: "test-user",
		},
	}
}

// finalizeOpenWindow closes the open window and commits it, as the wake that closed it would, without
// pushing. It reports whether the window's write is still pending afterwards: false when the window was
// dropped before it was decided, or its commit failed for good.
func (l *branchWorkerEventLoop) finalizeOpenWindow() bool {
	before := len(l.pendingWrites)
	l.finalizeOpenWindowWithReason(windowFinalizeReasonUnspecified)
	if len(l.pendingWrites) == before {
		return false
	}
	// A window's write always carries events, and their backing array identifies it wherever the
	// write moves among the pending writes.
	events := l.pendingWrites[len(l.pendingWrites)-1].Events
	l.commitDecided()
	for i := range l.pendingWrites {
		if len(l.pendingWrites[i].Events) > 0 && &l.pendingWrites[i].Events[0] == &events[0] {
			return true
		}
	}
	return false
}

// resyncItem is the FIFO item of a resync queued without coalescing.
func resyncItem(req *ResyncRequest) WorkItem {
	return WorkItem{Resync: &resyncMarker{request: req}}
}

// takenResync is the request a marker runs, taken as the loop takes it.
func takenResync(w *BranchWorker, marker *resyncMarker) *ResyncRequest {
	request, _ := w.takePendingResync(marker)
	return request
}
