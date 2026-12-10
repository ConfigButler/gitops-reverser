// SPDX-License-Identifier: Apache-2.0

package watch

import (
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// reachedCommit is the newest commit seen to reach a GitTarget's folder, and the GitTarget object it
// reached: one recreated under the same name starts with none.
type reachedCommit struct {
	uid    k8stypes.UID
	commit v1alpha3.LastCommit
}

// ReportLastCommit records the newest commit that reached a GitTarget's folder, and reconciles the
// GitTarget when it is news. It is installed on the WorkerManager (git.LastCommitReporter) at startup,
// and is the only writer of the lastCommits projection.
func (m *Manager) ReportLastCommit(
	gitDest types.ResourceReference, uid k8stypes.UID, commit v1alpha3.LastCommit,
) {
	stored := m.mutateWatchPlane(func(s *watchPlaneState) bool {
		if prior, had := s.lastCommits[gitDest.Key()]; had && prior.uid == uid && prior.commit.Hash == commit.Hash {
			return false
		}
		s.lastCommits[gitDest.Key()] = reachedCommit{uid: uid, commit: commit}
		return true
	})
	if stored {
		m.enqueueGitTargetReconcile(gitDest)
	}
}

// LastCommitForGitTarget returns the newest commit seen to reach the folder of the GitTarget uid names
// since this process started, and false when none was: what its status says then stands.
func (m *Manager) LastCommitForGitTarget(
	gitDest types.ResourceReference, uid k8stypes.UID,
) (v1alpha3.LastCommit, bool) {
	reached, ok := m.watchPlane().lastCommits[gitDest.Key()]
	if !ok || reached.uid != uid {
		return v1alpha3.LastCommit{}, false
	}
	return reached.commit, true
}
