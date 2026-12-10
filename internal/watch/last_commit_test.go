// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// The newest report stands until the GitTarget is gone.
func TestReportLastCommit(t *testing.T) {
	m := &Manager{}
	ref := types.NewResourceReference("web", "shop")
	_, ok := m.LastCommitForGitTarget(ref)
	assert.False(t, ok)

	reached := git.ReachedCommit{GitTarget: "uid-1", Commit: v1alpha3.LastCommit{Hash: "aaaa"}}
	m.ReportLastCommit(ref, reached)
	published := m.watchPlane()
	m.ReportLastCommit(ref, reached)
	assert.Same(t, published, m.watchPlane(), "the same commit again is no news")
	reached.Commit.Hash = "bbbb"
	m.ReportLastCommit(ref, reached)

	got, ok := m.LastCommitForGitTarget(ref)
	assert.True(t, ok)
	assert.Equal(t, reached, got)

	m.tearDownGitTarget(ref)
	_, ok = m.LastCommitForGitTarget(ref)
	assert.False(t, ok)
}
