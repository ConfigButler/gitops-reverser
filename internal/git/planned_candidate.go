// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// A candidate is what a window's writes would commit, planned over a tree that is not the
// checkout. The window pair tests (window_pair_test.go; docs/future/commit-window-use-cases.md,
// "How windows find overlap") plan two windows in both orders and compare what they leave behind,
// and plan one window over an incoming commit to see whether that commit changes it. Only tests
// call it today.
//
// A candidate is planned by the code a commit is planned by (planBatch) and passes the checks a
// commit passes (writeBatch.preconditions), so a candidate that differs from its commit is a bug in
// neither the candidate nor the commit but in this boundary. It never touches the checkout: the
// tree is copied into a scratch directory, planned there, and the directory removed.
//
// Not covered yet, and so outside what a candidate may claim: the bootstrap files a folder's first
// commit adds (staged outside the batch), and encrypted types (their bytes are new on every
// write, so two candidates never compare equal byte for byte).

// plannedTree is a repository's files at one revision: slash path to bytes.
type plannedTree map[string][]byte

// candidate is one window's writes planned over a tree.
type candidate struct {
	// tree is the tree the commit would leave.
	tree plannedTree
	// changed is every path the commit writes or removes, sorted.
	changed []string
	// reads is every file the plan read: the GitTarget's render scope, sorted.
	reads []string
	// changedBy says, per event and in order, whether that event changed the tree.
	changedBy []bool
}

// candidateOptions is the GitTarget configuration a candidate is planned under.
type candidateOptions struct {
	policy     *manifestanalyzer.PlacementPolicy
	namespaces namespacePolicy
	pruneMode  v1alpha3.PruneMode
}

// planCandidate plans events for the GitTarget at base over tree, in a scratch directory.
func (w *BranchWorker) planCandidate(
	ctx context.Context,
	tree plannedTree,
	base string,
	events []Event,
	opts candidateOptions,
) (candidate, error) {
	root, err := os.MkdirTemp("", "gitops-reverser-candidate-*")
	if err != nil {
		return candidate{}, err
	}
	defer func() { _ = os.RemoveAll(root) }()
	if err := materializeTree(root, tree); err != nil {
		return candidate{}, err
	}
	pruneMode := opts.pruneMode
	if pruneMode == "" {
		pruneMode = v1alpha3.PruneOnEvent
	}
	planned, err := w.planBatch(ctx, root, base, events, opts.policy, opts.namespaces, pruneMode, nil)
	if err != nil {
		return candidate{}, err
	}
	if err := planned.batch.preconditions(); err != nil {
		return candidate{}, err
	}

	out := candidate{tree: maps.Clone(tree), changedBy: planned.changedBy}
	renderBase := planned.scope.renderBase
	for _, rel := range sortedBufferKeys(planned.batch.buffers) {
		buf := planned.batch.buffers[rel]
		full := cleanSlash(path.Join(renderBase, rel))
		switch {
		case buf.deleted():
			delete(out.tree, full)
			out.changed = append(out.changed, full)
		case buf.dirty():
			out.tree[full] = buf.current
			out.changed = append(out.changed, full)
		}
	}
	scan := planned.scope.scan
	for _, f := range scan.YAMLFiles {
		out.reads = append(out.reads, cleanSlash(path.Join(renderBase, f.Path)))
	}
	for _, f := range scan.InputFiles {
		out.reads = append(out.reads, cleanSlash(path.Join(renderBase, f.Path)))
	}
	sort.Strings(out.reads)
	return out, nil
}

// materializeTree writes tree under root.
func materializeTree(root string, tree plannedTree) error {
	for rel, content := range tree {
		if escapesRoot(cleanSlash(rel)) || filepath.IsAbs(rel) {
			return fmt.Errorf("tree path %q escapes the tree", rel)
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(full, content, 0o600); err != nil {
			return err
		}
	}
	return nil
}
