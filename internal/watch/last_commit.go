// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// ReportLastCommit records the newest commit that reached a GitTarget's folder, and reconciles the
// GitTarget when it is news. It is installed on the WorkerManager (git.LastCommitReporter) at startup,
// and is the only writer of the lastCommits projection.
func (m *Manager) ReportLastCommit(gitDest types.ResourceReference, reached git.ReachedCommit) {
	stored := m.mutateWatchPlane(func(s *watchPlaneState) bool {
		if s.lastCommits[gitDest.Key()] == reached {
			return false
		}
		s.lastCommits[gitDest.Key()] = reached
		return true
	})
	if stored {
		m.enqueueGitTargetReconcile(gitDest)
	}
}

// LastCommitForGitTarget returns the newest commit seen to reach a GitTarget's folder since this process
// started, and false when none was. Whether it is about the objects there now is the caller's to compare.
func (m *Manager) LastCommitForGitTarget(gitDest types.ResourceReference) (git.ReachedCommit, bool) {
	reached, ok := m.watchPlane().lastCommits[gitDest.Key()]
	return reached, ok
}
