// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// The newest report stands, for the GitTarget object it was made for, until that GitTarget is gone.
func TestReportLastCommit(t *testing.T) {
	m := &Manager{}
	ref := types.NewResourceReference("web", "shop")
	_, ok := m.LastCommitForGitTarget(ref, "uid-1")
	assert.False(t, ok)

	m.ReportLastCommit(ref, "uid-1", v1alpha3.LastCommit{Hash: "aaaa"})
	published := m.watchPlane()
	m.ReportLastCommit(ref, "uid-1", v1alpha3.LastCommit{Hash: "aaaa"})
	assert.Same(t, published, m.watchPlane(), "the same commit again is no news")
	m.ReportLastCommit(ref, "uid-1", v1alpha3.LastCommit{Hash: "bbbb"})

	commit, ok := m.LastCommitForGitTarget(ref, "uid-1")
	assert.True(t, ok)
	assert.Equal(t, "bbbb", commit.Hash)
	_, ok = m.LastCommitForGitTarget(ref, "uid-2")
	assert.False(t, ok, "a successor of its name")

	m.tearDownGitTarget(ref)
	_, ok = m.LastCommitForGitTarget(ref, "uid-1")
	assert.False(t, ok)
}
