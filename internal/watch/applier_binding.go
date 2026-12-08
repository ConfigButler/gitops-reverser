// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// ReportApplierBinding records whether the applier a GitTarget's claim holds applies its folder,
// as the branch's tree says. It is installed on the WorkerManager (git.BindingReporter) at
// startup, and is the only writer of the bindings projection. Like ReportLayoutResolved, every
// write and refresh of the folder calls it, and only a change a reader would see republishes and
// enqueues a reconcile: the commit a verdict was read from is not compared.
func (m *Manager) ReportApplierBinding(gitDest types.ResourceReference, report git.BindingReport) {
	changed := m.mutateWatchPlane(func(s *watchPlaneState) bool {
		prior, had := s.bindings[gitDest.Key()]
		if had && prior.Claim == report.Claim && prior.Verdict == report.Verdict && prior.Message == report.Message {
			return false
		}
		s.bindings[gitDest.Key()] = report
		return true
	})
	if changed {
		m.enqueueGitTargetReconcile(gitDest)
	}
}

// ApplierBindingForGitTarget returns the last binding verdict for a GitTarget, and whether one was
// reported.
func (m *Manager) ApplierBindingForGitTarget(gitDest types.ResourceReference) (git.BindingReport, bool) {
	report, ok := m.watchPlane().bindings[gitDest.Key()]
	return report, ok
}
