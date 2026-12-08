// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

func TestRenderFidelityGate_RequiresEveryScopeToReport(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	deployment := fidelityScope("apps", "deployments")
	configMap := fidelityScope("", "configmaps")

	status, revisions := restartAll(gate, target, deployment, configMap)
	assert.Equal(t, RenderFidelityUnknown, status.State)
	assert.False(t, gate.AllowsWrites(target))

	status, applied := gate.RecordScopeClean(target, revisions[deployment], deployment)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityUnknown, status.State)
	assert.False(t, gate.AllowsWrites(target))

	status, applied = gate.RecordScopeClean(target, revisions[configMap], configMap)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityTrue, status.State)
	assert.True(t, gate.AllowsWrites(target))
}

func TestRenderFidelityGate_IgnoresStaleRevisionResult(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")

	_, first := restartAll(gate, target, scope)
	_, second := restartAll(gate, target, scope)
	require.NotEqual(t, first[scope], second[scope])
	_, applied := gate.RecordScopeClean(target, first[scope], scope)
	assert.False(t, applied)
	assert.Equal(t, RenderFidelityUnknown, gate.Status(target).State)

	status, applied := gate.RecordScopeClean(target, second[scope], scope)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityTrue, status.State)
}

func TestRenderFidelityGate_PerWriteDivergenceClosesTarget(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")
	_, revisions := restartAll(gate, target, scope)
	status, applied := gate.RecordScopeClean(target, revisions[scope], scope)
	require.True(t, applied)
	require.Equal(t, RenderFidelityTrue, status.State)

	status = gate.Fail(target, manifestanalyzer.RenderDivergence{Field: "data.region", Token: "${REGION}"})
	assert.Equal(t, RenderFidelityFalse, status.State)
	assert.Equal(t, "RenderDoesNotMatchLive", status.Reason)
	assert.False(t, gate.AllowsWrites(target))
}

func TestRenderFidelityGate_FullRestartReopensAfterGitRepair(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	deployment := fidelityScope("apps", "deployments")
	configMap := fidelityScope("", "configmaps")

	_, first := restartAll(gate, target, deployment, configMap)
	_, applied := gate.RecordScopeDivergence(target, first[deployment], deployment,
		manifestanalyzer.RenderDivergence{Field: "data.region", Token: "${REGION}"})
	require.True(t, applied)
	_, applied = gate.RecordScopeClean(target, first[configMap], configMap)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityFalse, gate.Status(target).State)

	status, second := restartAll(gate, target, deployment, configMap)
	assert.Equal(t, RenderFidelityUnknown, status.State)
	_, applied = gate.RecordScopeClean(target, second[deployment], deployment)
	require.True(t, applied)
	_, applied = gate.RecordScopeClean(target, second[configMap], configMap)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityTrue, gate.Status(target).State)
	assert.True(t, gate.AllowsWrites(target))
}

func TestRenderFidelityGate_PendingScopeCannotOpenLiveWindow(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")
	_, revisions := restartAll(gate, target, scope)
	worker := &BranchWorker{
		contentWriter:        newContentWriter(types.SensitiveResourcePolicy{}),
		renderFidelityGate:   gate,
		branchBufferMaxBytes: DefaultBranchBufferMaxBytes,
	}
	loop := newBranchWorkerEventLoop(worker, DefaultCommitWindow)
	event := Event{GitTargetName: target.Name, GitTargetNamespace: target.Namespace, Operation: "UPDATE"}

	loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
	assert.Nil(t, loop.windows.only(), "Unknown must block a new live window")

	_, applied := gate.RecordScopeClean(target, revisions[scope], scope)
	require.True(t, applied)
	loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
	assert.NotNil(t, loop.windows.only(), "every scope reporting clean reopens normal writes")
}

// restartAll is the whole-plan reconcile: every scope is restarted, which is what a forced
// recheck does and what every declaration did before the plan was diffed per collection.
func restartAll(
	gate *RenderFidelityGate,
	target types.ResourceReference,
	scopes ...types.CollectionKey,
) (RenderFidelityStatus, map[types.CollectionKey]uint64) {
	return gate.Reconcile(target, scopes, scopes)
}

func fidelityScope(group, resource string) types.CollectionKey {
	return types.CollectionKeyFor(
		schema.GroupVersionResource{Group: group, Version: "v1", Resource: resource}, "default")
}

// The scope set is keyed by collection, so a stream that reports its result after a served-version
// bump still lands on the scope its revision was issued for. Keying on the full GVR left the result
// matching nothing, and the target stayed Unknown — writes closed — until the next restart.
func TestRenderFidelityGate_ScopeIdentityIgnoresServedVersion(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.ResourceReference{Namespace: "default", Name: "app"}
	deployments := func(version string) types.CollectionKey {
		return types.CollectionKeyFor(
			schema.GroupVersionResource{Group: "apps", Version: version, Resource: "deployments"}, "team-a")
	}

	status, revisions := restartAll(gate, target, deployments("v1"))
	require.Equal(t, RenderFidelityUnknown, status.State)

	status, applied := gate.RecordScopeClean(target, revisions[deployments("v1")], deployments("v1beta1"))
	require.True(t, applied, "the same collection, observed at another served version, is the same scope")
	assert.Equal(t, RenderFidelityTrue, status.State)
}

// The point of a per-scope revision: a plan change that leaves a collection's stream running must not
// ask that collection to prove itself again. A target-wide epoch closed writes on every plan edit.
func TestRenderFidelityGate_KeptScopeKeepsItsResult(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	deployment := fidelityScope("apps", "deployments")
	configMap := fidelityScope("", "configmaps")

	_, revisions := restartAll(gate, target, deployment)
	_, applied := gate.RecordScopeClean(target, revisions[deployment], deployment)
	require.True(t, applied)
	require.True(t, gate.AllowsWrites(target))

	// A second collection joins the plan. Only it is restarted.
	status, next := gate.Reconcile(target,
		[]types.CollectionKey{deployment, configMap}, []types.CollectionKey{configMap})
	assert.Equal(t, RenderFidelityUnknown, status.State, "the new collection has not replayed yet")
	assert.Equal(t, revisions[deployment], next[deployment], "a kept collection keeps its revision")

	status, applied = gate.RecordScopeClean(target, next[configMap], configMap)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityTrue, status.State,
		"the kept collection's earlier result still counts, so one replay is enough")
}

// A target held open by a divergence stays held: adding a WatchRule is no evidence that the
// divergence was resolved.
func TestRenderFidelityGate_UnrelatedPlanChangeCannotClearADivergence(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	deployment := fidelityScope("apps", "deployments")
	configMap := fidelityScope("", "configmaps")

	_, revisions := restartAll(gate, target, deployment)
	_, applied := gate.RecordScopeDivergence(target, revisions[deployment], deployment,
		manifestanalyzer.RenderDivergence{Field: "data.region", Token: "${REGION}"})
	require.True(t, applied)

	status, next := gate.Reconcile(target,
		[]types.CollectionKey{deployment, configMap}, []types.CollectionKey{configMap})
	assert.Equal(t, RenderFidelityFalse, status.State)
	_, applied = gate.RecordScopeClean(target, next[configMap], configMap)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityFalse, gate.Status(target).State,
		"only a replay of the DIVERGENT collection may clear it")

	status, reopened := gate.Reconcile(target,
		[]types.CollectionKey{deployment, configMap}, []types.CollectionKey{deployment})
	assert.Equal(t, RenderFidelityUnknown, status.State)
	_, applied = gate.RecordScopeClean(target, reopened[deployment], deployment)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityTrue, gate.Status(target).State)
}

// A write-path divergence belongs to no scope, so no single scope's replay clears it. Only a
// complete fresh measurement of the target does.
func TestRenderFidelityGate_WriteDivergenceClearsOnlyOnAFullRestart(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	deployment := fidelityScope("apps", "deployments")
	configMap := fidelityScope("", "configmaps")
	scopes := []types.CollectionKey{deployment, configMap}

	_, revisions := restartAll(gate, target, scopes...)
	for _, scope := range scopes {
		_, applied := gate.RecordScopeClean(target, revisions[scope], scope)
		require.True(t, applied)
	}
	gate.Fail(target, manifestanalyzer.RenderDivergence{Field: "data.region", Token: "${REGION}"})
	require.False(t, gate.AllowsWrites(target))

	_, partial := gate.Reconcile(target, scopes, []types.CollectionKey{deployment})
	_, applied := gate.RecordScopeClean(target, partial[deployment], deployment)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityFalse, gate.Status(target).State,
		"restarting one collection is not a fresh measurement of the target")

	status, full := restartAll(gate, target, scopes...)
	assert.Equal(t, RenderFidelityUnknown, status.State, "the write divergence is cleared, not the pending scopes")
	for _, scope := range scopes {
		_, applied := gate.RecordScopeClean(target, full[scope], scope)
		require.True(t, applied)
	}
	assert.True(t, gate.AllowsWrites(target))
}

// A collection that left the plan is gone: its stream's tail cannot report into it, and its absence
// cannot hold the target Unknown.
func TestRenderFidelityGate_DroppedScopeStopsCounting(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	deployment := fidelityScope("apps", "deployments")
	configMap := fidelityScope("", "configmaps")

	_, revisions := restartAll(gate, target, deployment, configMap)
	_, applied := gate.RecordScopeClean(target, revisions[deployment], deployment)
	require.True(t, applied)
	require.Equal(t, RenderFidelityUnknown, gate.Status(target).State)

	status, _ := gate.Reconcile(target, []types.CollectionKey{deployment}, nil)
	assert.Equal(t, RenderFidelityTrue, status.State, "the pending collection left the plan with its stream")

	_, applied = gate.RecordScopeClean(target, revisions[configMap], configMap)
	assert.False(t, applied, "a dropped collection's tail reports into nothing")
}

// A plan that selects nothing restarts every scope only vacuously, which is the absence of a
// measurement rather than a fresh one. Clearing on it would readmit the writes that do not come
// from a watch — a CommitRequest — on the strength of nothing.
func TestRenderFidelityGate_AnEmptyPlanDoesNotClearAWriteDivergence(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")

	_, revisions := restartAll(gate, target, scope)
	_, applied := gate.RecordScopeClean(target, revisions[scope], scope)
	require.True(t, applied)
	gate.Fail(target, manifestanalyzer.RenderDivergence{Field: "data.region", Token: "${REGION}"})
	require.False(t, gate.AllowsWrites(target))

	status, _ := gate.Reconcile(target, nil, nil)

	assert.Equal(t, RenderFidelityFalse, status.State)
	assert.False(t, gate.AllowsWrites(target), "a plan that selects nothing measures nothing")
}

// TestRenderFidelityGate_PendingMessageNamesTheScope is the regression guard for the diagnostic
// gap that made Failure A cost three rounds of controller-log archaeology: the gate knew which
// scope it was waiting on and published a constant string that named nothing.
//
// The GitTarget condition carries this message verbatim, and a WatchRule's Ready inherits it, so
// this string is the whole diagnosis surface for a target that will not converge. It must name
// the scope AND the revision: the failure being diagnosed is a scope holding a revision no
// running stream will ever report under, and the revision is what separates that from an
// ordinary in-flight replay.
func TestRenderFidelityGate_PendingMessageNamesTheScope(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	deployment := fidelityScope("apps", "deployments")
	configMap := fidelityScope("", "configmaps")

	status, revisions := restartAll(gate, target, deployment, configMap)
	require.Equal(t, RenderFidelityUnknown, status.State)
	assert.Contains(t, status.Message, "2 of 2")
	assert.Contains(t, status.Message, deployment.String())
	assert.Contains(t, status.Message, configMap.String())

	status, applied := gate.RecordScopeClean(target, revisions[deployment], deployment)
	require.True(t, applied)
	require.Equal(t, RenderFidelityUnknown, status.State)
	// The one that reported must drop out of the message; the one still pending must stay,
	// carrying the revision it is waiting for a report at.
	assert.Contains(t, status.Message, "1 of 2")
	assert.NotContains(t, status.Message, deployment.String())
	assert.Contains(t, status.Message, configMap.String())
	assert.Contains(t, status.Message, fmt.Sprintf("revision %d", revisions[configMap]))
}

// TestRenderFidelityGate_PendingMessageIsBounded keeps an unbounded collection set from producing an
// unbounded condition message, while keeping the COUNT exact — a truncated list that also
// truncated the count would understate how far from converged the target is.
func TestRenderFidelityGate_PendingMessageIsBounded(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scopes := make([]types.CollectionKey, 0, pendingScopeSampleLimit+3)
	for i := range pendingScopeSampleLimit + 3 {
		scopes = append(scopes, fidelityScope("apps", fmt.Sprintf("kind%02d", i)))
	}

	status, _ := restartAll(gate, target, scopes...)
	require.Equal(t, RenderFidelityUnknown, status.State)
	assert.Contains(t, status.Message, fmt.Sprintf("%d of %d", len(scopes), len(scopes)))
	assert.Contains(t, status.Message, "and 3 more")
}

// TestRenderFidelityGate_PendingMessageNamesARefusedReport closes the last silent path in the
// roll-up. Refusing a report that carries a superseded revision is correct and must stay — a stale
// tail must never reopen writes — but a scope that is refusing reports and a scope that has simply
// not been replayed yet look identical from outside, and they have opposite repairs: one converges
// by waiting, the other never does.
func TestRenderFidelityGate_PendingMessageNamesARefusedReport(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")

	_, first := restartAll(gate, target, scope)
	// Restart it so the scope has a PREDECESSOR revision a tail could still be carrying; a first
	// incarnation has none, and revision 0 is the "no revision" sentinel the mark path ignores.
	_, revisions := restartAll(gate, target, scope)
	current := revisions[scope]
	require.Greater(t, current, first[scope])

	// A tail from the replaced stream, carrying a revision the plan has moved past.
	_, applied := gate.RecordScopeClean(target, first[scope], scope)
	require.False(t, applied, "a superseded revision must still be refused")

	status := gate.Status(target)
	require.Equal(t, RenderFidelityUnknown, status.State)
	assert.Contains(t, status.Message, fmt.Sprintf("waiting for revision %d", current))
	assert.Contains(t, status.Message, fmt.Sprintf("refused a report carrying revision %d", first[scope]))

	// The correct report still converges the target, and clears the scope from the message.
	status, applied = gate.RecordScopeClean(target, current, scope)
	require.True(t, applied)
	assert.Equal(t, RenderFidelityTrue, status.State)
}

// TestRenderFidelityGate_InvalidateClosesWritesUntilAFreshMeasurement is the replacement's half of
// the gate contract. Forgetting the target made it unregistered, and an unregistered target is
// treated as writable, so the gate opened the instant the repository changed — before anything had
// looked at the new one.
func TestRenderFidelityGate_InvalidateClosesWritesUntilAFreshMeasurement(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")

	_, revisions := restartAll(gate, target, scope)
	_, applied := gate.RecordScopeClean(target, revisions[scope], scope)
	require.True(t, applied)
	require.True(t, gate.AllowsWrites(target), "precondition: the target is proved clean")

	gate.Invalidate(target)

	assert.Equal(t, RenderFidelityUnknown, gate.Status(target).State)
	assert.False(t, gate.AllowsWrites(target),
		"what this target proved was proved about a repository it no longer writes to")

	// A pass that restarts every scope is the fresh measurement, and only its result reopens.
	_, after := restartAll(gate, target, scope)
	assert.False(t, gate.AllowsWrites(target), "the fresh scope is still waiting for a report")
	_, applied = gate.RecordScopeClean(target, after[scope], scope)
	require.True(t, applied)
	assert.True(t, gate.AllowsWrites(target))
}

// TestRenderFidelityGate_InvalidateAdvancesEveryScopeRevision closes the other half: a result
// computed against the OLD repository can still be in flight, and a reset counter would hand it
// the very number the new plan is issuing.
func TestRenderFidelityGate_InvalidateAdvancesEveryScopeRevision(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")

	_, before := restartAll(gate, target, scope)

	gate.Invalidate(target)
	_, after := restartAll(gate, target, scope)
	assert.Greater(t, after[scope], before[scope],
		"a revision the old repository's streams hold must never be issued again")

	_, applied := gate.RecordScopeClean(target, before[scope], scope)
	assert.False(t, applied, "a clean result about the old repository proves nothing about this one")
	assert.False(t, gate.AllowsWrites(target))
}

// TestRenderFidelityGate_InvalidateHoldsATargetWithNoScopes is the vacuous case, and it is the one
// an unregistered target got wrong: with no scopes to report, an empty plan reduces to True, so a
// target whose rules select nothing would have been writable against a repository nothing has
// looked at. A CommitRequest does not come from a watch.
func TestRenderFidelityGate_InvalidateHoldsATargetWithNoScopes(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")

	gate.Invalidate(target)

	assert.Equal(t, RenderFidelityUnknown, gate.Status(target).State)
	assert.False(t, gate.AllowsWrites(target))
	assert.Equal(t, "Rechecking", gate.Status(target).Reason)
}

// TestRenderFidelityGate_InvalidateDropsAWriteDivergence keeps the two recovery routes consistent:
// a divergence found in the old repository says nothing about the new one, and the complete fresh
// measurement this waits for is exactly what would have cleared it anyway.
func TestRenderFidelityGate_InvalidateDropsAWriteDivergence(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")

	_, revisions := restartAll(gate, target, scope)
	_, applied := gate.RecordScopeClean(target, revisions[scope], scope)
	require.True(t, applied)
	require.Equal(t, RenderFidelityFalse,
		gate.Fail(target, manifestanalyzer.RenderDivergence{Token: "x", Field: "spec.replicas"}).State)

	gate.Invalidate(target)
	assert.Equal(t, RenderFidelityUnknown, gate.Status(target).State,
		"the old repository's divergence is neither carried over nor reported as clean")

	_, after := restartAll(gate, target, scope)
	_, applied = gate.RecordScopeClean(target, after[scope], scope)
	require.True(t, applied)
	assert.True(t, gate.AllowsWrites(target))
}

// TestRenderFidelityGate_AnEmptyPlanCompletesAnInvalidation. A target whose rules select nothing
// is converged by every other rule in this file, and an invalidation it could never clear would
// hold it Rechecking for ever — on the fast reconcile loop, waiting for a report no stream will
// make. An empty plan is not a measurement, so it still does not clear a write DIVERGENCE; it is
// an applied plan, which is what an invalidation is waiting for.
func TestRenderFidelityGate_AnEmptyPlanCompletesAnInvalidation(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	scope := fidelityScope("apps", "deployments")

	_, revisions := restartAll(gate, target, scope)
	_, applied := gate.RecordScopeClean(target, revisions[scope], scope)
	require.True(t, applied)

	gate.Invalidate(target)
	require.False(t, gate.AllowsWrites(target))

	// The target's rules now select nothing, and that plan lands.
	status, _ := gate.Reconcile(target, nil, nil)

	assert.Equal(t, RenderFidelityTrue, status.State)
	assert.True(t, gate.AllowsWrites(target), "nothing to mirror is converged, before and after a replacement")
}

// TestRenderFidelityGate_AnEditWaitsOnlyForItsOwnCollection: a live edit waits for its own collection,
// not for another one that is still listing. A write that names no collection, or a collection the
// plan does not hold, is judged on the whole target.
func TestRenderFidelityGate_AnEditWaitsOnlyForItsOwnCollection(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	configMaps := fidelityScope("", "configmaps")
	secrets := fidelityScope("", "secrets")
	_, revisions := restartAll(gate, target, configMaps, secrets)
	_, applied := gate.RecordScopeClean(target, revisions[configMaps], configMaps)
	require.True(t, applied)

	status, closed := gate.ScopeStatus(target, configMaps)
	assert.False(t, closed, "the clean collection captures")
	assert.Equal(t, RenderFidelityUnknown, status.State, "the target as a whole is still measuring")
	_, closed = gate.ScopeStatus(target, secrets)
	assert.True(t, closed, "the listing collection waits")
	_, closed = gate.ScopeStatus(target, types.CollectionKey{})
	assert.True(t, closed, "a write of no collection waits for the whole target")
	_, closed = gate.ScopeStatus(target, fidelityScope("apps", "deployments"))
	assert.True(t, closed, "so does one of a collection the plan does not hold")

	_, applied = gate.RecordScopeClean(target, revisions[secrets], secrets)
	require.True(t, applied)
	_, closed = gate.ScopeStatus(target, types.CollectionKey{})
	assert.False(t, closed)
}

// TestRenderFidelityGate_ADivergenceClosesEveryCollection: a divergence anywhere says the folder no
// longer renders what the cluster runs, so it closes the clean collections too.
func TestRenderFidelityGate_ADivergenceClosesEveryCollection(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	configMaps := fidelityScope("", "configmaps")
	secrets := fidelityScope("", "secrets")
	_, revisions := restartAll(gate, target, configMaps, secrets)
	gate.RecordScopeClean(target, revisions[configMaps], configMaps)

	_, applied := gate.RecordScopeDivergence(target, revisions[secrets], secrets,
		manifestanalyzer.RenderDivergence{Field: "data.region", Token: "${REGION}"})
	require.True(t, applied)

	status, closed := gate.ScopeStatus(target, configMaps)
	assert.True(t, closed)
	assert.Equal(t, RenderFidelityFalse, status.State)
}

// TestRenderFidelityGate_RestartingADivergedCollectionDoesNotReopenTheOthers: restarting the diverged
// collection clears its result, and that alone must not reopen the clean ones: the divergence is
// known until the restarted collection has measured clean, and the whole target with it.
func TestRenderFidelityGate_RestartingADivergedCollectionDoesNotReopenTheOthers(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	configMaps := fidelityScope("", "configmaps")
	secrets := fidelityScope("", "secrets")
	_, revisions := restartAll(gate, target, configMaps, secrets)
	gate.RecordScopeClean(target, revisions[configMaps], configMaps)
	gate.RecordScopeDivergence(target, revisions[secrets], secrets,
		manifestanalyzer.RenderDivergence{Field: "data.region", Token: "${REGION}"})

	_, restarted := gate.Reconcile(target, []types.CollectionKey{configMaps, secrets}, []types.CollectionKey{secrets})
	_, closed := gate.ScopeStatus(target, configMaps)
	assert.True(t, closed, "the restart did not measure anything")

	_, applied := gate.RecordScopeClean(target, restarted[secrets], secrets)
	require.True(t, applied)
	_, closed = gate.ScopeStatus(target, configMaps)
	assert.False(t, closed, "the diverged collection measured clean")
}

// TestRenderFidelityGate_AWriteDivergenceStaysClosedUntilEveryCollectionMeasuresAgain: a divergence a
// live write found belongs to no collection. The full restart that clears it reopens nothing until
// every collection has reported clean again.
func TestRenderFidelityGate_AWriteDivergenceStaysClosedUntilEveryCollectionMeasuresAgain(t *testing.T) {
	gate := NewRenderFidelityGate()
	target := types.NewResourceReference("apps", "default")
	configMaps := fidelityScope("", "configmaps")
	secrets := fidelityScope("", "secrets")
	_, revisions := restartAll(gate, target, configMaps, secrets)
	gate.RecordScopeClean(target, revisions[configMaps], configMaps)
	gate.RecordScopeClean(target, revisions[secrets], secrets)
	gate.Fail(target, manifestanalyzer.RenderDivergence{Field: "data.region", Token: "${REGION}"})

	_, revisions = restartAll(gate, target, configMaps, secrets)
	gate.RecordScopeClean(target, revisions[configMaps], configMaps)
	_, closed := gate.ScopeStatus(target, configMaps)
	assert.True(t, closed, "one collection measured; the write's divergence could be in the other")

	gate.RecordScopeClean(target, revisions[secrets], secrets)
	_, closed = gate.ScopeStatus(target, configMaps)
	assert.False(t, closed)
}
