// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"sync"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// GitTarget.status.lastCommit: the newest commit this worker saw reach a GitTarget's folder
// (docs/design/last-commit.md). Each time the branch's tip moves, by this worker's push or somebody
// else's, the commits between the two tips are read from the checkout, and each GitTarget on the
// branch gets the newest of them that changed a file under its folder or one its builds read.
//
// Only while the worker runs. The first tip it observes is where it starts, and it never looks back
// past it: what changed a folder before is not looked up. The checkout is shallow, so of a push by
// somebody else it holds the last commit alone, and that one stands for everything the push changed.

// LastCommitReporter publishes the newest commit that reached a GitTarget's folder to the layer that owns
// GitTarget status. uid is the GitTarget the commit reached, so a successor of its name does not get it.
type LastCommitReporter func(target itypes.ResourceReference, uid k8stypes.UID, commit v1alpha3.LastCommit)

// maxFollowedCommits bounds the commits read for one move of the tip. A longer stretch is this worker's
// own after a long outage: the oldest one read stands for those before it.
const maxFollowedCommits = 500

// tipFollower holds the stretch of the branch's history that no GitTarget was told about yet: from the
// last tip reported to the last one observed. Observations are made on more than one goroutine (the
// first clone's, before the loop starts), hence the lock.
type tipFollower struct {
	mu       sync.Mutex
	known    bool
	from, to string
}

// observe takes one observation of the remote. The first is where following starts. While the remote
// does not carry the branch, that is its parent's tip, which the branch's first commit builds on, or
// nothing at all.
func (f *tipFollower) observe(observed RemoteObservation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if observed.Commit == "" || !f.known {
		at := observed.Commit
		if at == "" {
			at = observed.ParentCommit
		}
		f.known, f.from, f.to = true, at, at
		return
	}
	f.to = observed.Commit
}

// pending is the stretch not reported yet; ok is false when there is none.
func (f *tipFollower) pending() (incomingMove, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return incomingMove{from: f.from, to: f.to}, f.known && f.from != f.to
}

// reported says that the stretch up to commit was reported, or cannot be.
func (f *tipFollower) reported(commit string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.from = commit
}

// followedCommit is one commit of a stretch, and the paths it changed.
type followedCommit struct {
	commit v1alpha3.LastCommit
	paths  []string
}

// reportLastCommits tells every GitTarget that the commits the tip moved over reached. It runs at the
// end of a wake, after the wake's push and fetch were observed. A stretch that cannot be read is
// passed over: the folders it changed keep the commit they had.
func (l *branchWorkerEventLoop) reportLastCommits() {
	w := l.w
	move, ok := w.follower.pending()
	if !ok {
		return
	}
	defer w.follower.reported(move.to)
	if w.lastCommitReporter == nil || w.Client == nil {
		return
	}
	commits, err := w.commitsOver(move)
	if err == nil {
		err = w.reportCommitsTo(commits)
	}
	if err != nil {
		w.Log.Info("Cannot tell which GitTargets the branch's new commits reached; their status.lastCommit stays",
			"branch", w.Branch, "from", short(move.from), "to", short(move.to), "why", err.Error())
	}
}

// reportCommitsTo reports, to each GitTarget on the branch, the first of commits (newest first) that
// changed a file under its folder, or one its builds read.
func (w *BranchWorker) reportCommitsTo(commits []followedCommit) error {
	var targets v1alpha3.GitTargetList
	if err := w.Client.List(w.ctx, &targets); err != nil {
		return fmt.Errorf("list GitTargets: %w", err)
	}
	// The files a folder's builds read change only through a file that is one of them, so the graph of
	// the checkout answers for every commit of the stretch. Without it a folder is judged by its own files.
	view, err := w.currentView()
	if err != nil {
		w.Log.Info("Cannot read what the folders' builds read; a commit counts for a GitTarget only by the files "+
			"in its folder", "branch", w.Branch, "why", err.Error())
	}
	for i := range targets.Items {
		target := &targets.Items[i]
		if !target.DeletionTimestamp.IsZero() || !WritesThrough(target, w.GitBranch) {
			continue
		}
		folder, reads := sanitizePath(target.Spec.Path), map[string]bool{}
		if view != nil {
			for _, file := range view.graph.ReadScope(target.Namespace + "/" + target.Name).Items {
				reads[file] = true
			}
		}
		for _, c := range commits {
			if !reachesFolder(c.paths, folder, reads) {
				continue
			}
			w.lastCommitReporter(itypes.NewResourceReference(target.Name, target.Namespace), target.UID, c.commit)
			break
		}
	}
	return nil
}

// reachesFolder reports whether one of paths is under folder or among the files its builds read.
func reachesFolder(paths []string, folder string, reads map[string]bool) bool {
	for _, p := range paths {
		if pathWithin(p, folder) || reads[p] {
			return true
		}
	}
	return false
}

// commitsOver reads the commits of a move, newest first, each with the paths it changed. It follows
// first parents from the new tip until the old one. Where the checkout holds no parent, as below a
// commit fetched on its own, that commit is compared with the old tip instead.
func (w *BranchWorker) commitsOver(move incomingMove) ([]followedCommit, error) {
	w.repoMu.Lock()
	defer w.repoMu.Unlock()
	repo, err := gogit.PlainOpen(w.repoPath())
	if err != nil {
		return nil, err
	}
	commit, err := repo.CommitObject(plumbing.NewHash(move.to))
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", short(move.to), err)
	}
	var out []followedCommit
	for {
		parent := parentInCheckout(commit)
		last := parent == nil || parent.Hash.String() == move.from || len(out)+1 >= maxFollowedCommits
		var before *object.Tree
		switch {
		case !last:
			before, err = parent.Tree()
		case move.from != "":
			before, err = commitTree(repo, move.from)
		default:
			before = &object.Tree{} // the branch began here
		}
		if err != nil {
			return nil, err
		}
		paths, err := pathsChangedBy(before, commit)
		if err != nil {
			return nil, err
		}
		out = append(out, followedCommit{commit: lastCommitOf(commit), paths: paths})
		if last {
			return out, nil
		}
		commit = parent
	}
}

// parentInCheckout is the commit's first parent, nil when it has none or the checkout does not hold it.
func parentInCheckout(commit *object.Commit) *object.Commit {
	parent, err := commit.Parent(0)
	if err != nil {
		return nil
	}
	return parent
}

// pathsChangedBy is every path that differs between a tree and a commit's.
func pathsChangedBy(before *object.Tree, commit *object.Commit) ([]string, error) {
	after, err := commit.Tree()
	if err != nil {
		return nil, fmt.Errorf("read the tree of %s: %w", short(commit.Hash.String()), err)
	}
	diff, err := object.DiffTree(before, after)
	if err != nil {
		return nil, fmt.Errorf("diff the trees: %w", err)
	}
	var paths []string
	for _, c := range diff {
		paths = append(paths, distinctNames(c.From.Name, c.To.Name)...)
	}
	return paths, nil
}
