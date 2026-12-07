// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// Every write and refresh of a folder reports its binding, so only a verdict a reader would see
// differently republishes: a later commit alone wakes no reconcile.
func TestReportApplierBinding_RepublishesOnlyAChangedVerdict(t *testing.T) {
	m := &Manager{Log: logr.Discard()}
	events := make(chan event.GenericEvent, 4)
	m.gitPathEventsCh = events
	target := types.NewResourceReference("web", "team-a")
	applied := git.BindingReport{Claim: "FluxClaim/web", Verdict: depgraph.FolderApplied, Message: "applies apps/web",
		Commit: "9f3c1ab"}

	m.ReportApplierBinding(target, applied)
	require.Len(t, events, 1)
	later := applied
	later.Commit = "44de91c"
	m.ReportApplierBinding(target, later)
	assert.Len(t, events, 1, "a later commit with the same verdict is not a change")

	notApplied := later
	notApplied.Verdict = depgraph.FolderNotApplied
	m.ReportApplierBinding(target, notApplied)
	assert.Len(t, events, 2)
	got, ok := m.ApplierBindingForGitTarget(target)
	require.True(t, ok)
	assert.Equal(t, depgraph.FolderNotApplied, got.Verdict)
}
