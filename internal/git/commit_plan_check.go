// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"slices"
	"strings"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
)

// The check before a commit of a window that was open beside another: admission trusted the window's
// plan (window_touch.go), so the commit must change what that plan changes over the same tree. The
// plan is made again in memory over the view of the tree the commit is made on, once the checkout
// holds every write before it (planBeforeCommit), and the files the commit stages are compared with
// it. A difference is a bug in the plan admission relied on: the commit is refused, and the worker
// falls back to one window at a time (fallBackToSingleWindow).

// commitPlan is what a closing window's write is planned to change, over the tree its first commit is
// made on.
type commitPlan struct {
	// paths are the files the plan changes, slash from the tree root, sorted.
	paths []string
	// resets and commits name the checkout the plan was made on.
	resets, commits uint64
}

// String is the plan for a log line.
func (p *commitPlan) String() string {
	if p == nil {
		return "unplanned"
	}
	return "[" + strings.Join(p.paths, " ") + "]"
}

// planViolationError refuses a commit whose change differs from its window's plan.
type planViolationError struct {
	// unplanned are the files the commit changes that the plan does not; missing the files the plan
	// changes that the commit does not.
	unplanned, missing []string
	plan               *commitPlan
}

func (e *planViolationError) Error() string {
	var parts []string
	if len(e.unplanned) > 0 {
		parts = append(parts, "would change "+strings.Join(e.unplanned, ", "))
	}
	if len(e.missing) > 0 {
		parts = append(parts, "would leave "+strings.Join(e.missing, ", ")+" as it is")
	}
	return fmt.Sprintf("the commit %s, against its window's plan %s", strings.Join(parts, " and "), e.plan)
}

// planBeforeCommit plans the decided write at i again on the tree its first commit is made on, once
// the checkout holds every write before it: the windows a write's admission closed commit before it,
// and can move what it changes (a delete committed first turns its update into a create). The check
// before the commit is then of a plan of that very tree. A write the checkout does not hold the tree
// of yet is not planned, and its commit is not checked.
func (l *branchWorkerEventLoop) planBeforeCommit(i int) {
	pendingWrite := &l.pendingWrites[i]
	if !pendingWrite.planCheck || pendingWrite.committedOnce || len(pendingWrite.Events) == 0 {
		return
	}
	pendingWrite.plan = nil
	if !l.w.checkoutHolds(i) || l.w.rootParentStale() || l.w.worktreeDirty() {
		return
	}
	resets, commits := l.w.checkoutResets.Load(), l.w.checkoutCommits.Load()
	view, err := l.w.currentView()
	if err != nil {
		return
	}
	// The commit drops what was no change on the tree the write was decided on first, and so does its plan.
	l.w.decidedNoOpsStayNoOps(l.w.ctx, pendingWrite, func() (*treeView, error) { return view, nil })
	changes, err := l.w.plannedChanges(view, pendingWrite.Target(), pendingWrite.plannedEvents())
	if err != nil {
		// The commit plans the same way, and fails the same way.
		return
	}
	plan := &commitPlan{resets: resets, commits: commits}
	for _, c := range changes {
		plan.paths = append(plan.paths, c.Path)
	}
	slices.Sort(plan.paths)
	if l.mistakePlan != nil {
		l.mistakePlan(plan)
	}
	pendingWrite.plan = plan
}

// checkPlan refuses the commit about to be made from the staged changes when it changes other files
// than the write's plan. It checks a write's first commit only, against a plan of the tree the
// commit is made on (planBeforeCommit). A plan of another tree, after a reset, says nothing about
// this one, and the commit is not checked (CommitPlanCheckSkipped). It reports whether it checked the
// commit: the caller logs CommitPlanChecked once the commit is made.
func (w *BranchWorker) checkPlan(worktree *gogit.Worktree, pendingWrite *PendingWrite, first bool) (bool, error) {
	if !pendingWrite.planCheck || !first {
		return false, nil
	}
	plan := pendingWrite.plan
	if plan == nil || plan.resets != w.checkoutResets.Load() || plan.commits != w.checkoutCommits.Load() {
		w.Log.V(1).Info("Not checking a commit against its window's plan: the plan is of another tree",
			"branch", w.Branch, "plan", plan.String(), "decision", decisionCommitPlanCheckSkipped)
		return false, nil
	}
	staged, err := stagedPaths(worktree)
	if err != nil {
		return false, fmt.Errorf("read the staged changes: %w", err)
	}
	unplanned, missing := difference(staged, plan.paths), difference(plan.paths, staged)
	if len(unplanned) > 0 || len(missing) > 0 {
		return false, &planViolationError{unplanned: unplanned, missing: missing, plan: plan}
	}
	return true, nil
}

// difference is every path of a not in b; both sorted.
func difference(a, b []string) []string {
	var out []string
	for _, p := range a {
		if _, found := slices.BinarySearch(b, p); !found {
			out = append(out, p)
		}
	}
	return out
}

// logPlanChecked logs the commit checkPlan checked, once it is made. The tree and its parent's tree
// name the change that was checked across a rebuild of the commit onto the same parent, which makes a
// new commit of it and checks it no more: its actions were decided already. The tree alone is not
// enough: a later commit can return to the same tree from another parent, by a change nobody
// checked.
func (w *BranchWorker) logPlanChecked(
	repo *gogit.Repository,
	hash plumbing.Hash,
	pendingWrite *PendingWrite,
	checked bool,
) {
	if !checked {
		return
	}
	var tree, parentTree plumbing.Hash
	if commit, err := repo.CommitObject(hash); err == nil {
		tree = commit.TreeHash
		if parent, err := commit.Parent(0); err == nil {
			parentTree = parent.TreeHash
		}
	}
	w.Log.Info("Checked a commit against its window's plan", "branch", w.Branch,
		"commit", hash.String(), "tree", tree.String(), "parentTree", parentTree.String(),
		"plan", pendingWrite.plan.String(), "decision", decisionCommitPlanChecked)
}

// stagedPaths is every path the next commit changes: the index against HEAD, sorted.
func stagedPaths(worktree *gogit.Worktree) ([]string, error) {
	status, err := worktree.Status()
	if err != nil {
		return nil, err
	}
	var paths []string
	for p, s := range status {
		if s.Staging != gogit.Unmodified && s.Staging != gogit.Untracked {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return paths, nil
}
