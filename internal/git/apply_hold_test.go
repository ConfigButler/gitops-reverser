// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// startTeamARound makes a push to team-a's folder, which asks the Kustomization applying it for an
// apply: a round of one, and the hold that comes with it.
func startTeamARound(t *testing.T, f *teamsFixture) {
	t.Helper()
	f.pushFile(teamFile("team-a", "z"), echoDocument("z", "z-outside"))
	f.hint()
	require.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-a": configv1alpha3.ApplyReasonForeignCommit},
		appliersAsked(f.requester.taken()))
	require.NotNil(t, f.loop.hold, "the round holds the pushes")
}

// commitEdit makes one live edit and closes its window, so it is committed into the checkout, and
// tries to push it: the fixture's cooldown would otherwise keep it back.
func commitEdit(f *teamsFixture, event Event) {
	f.write(event)
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	f.loop.pushPending()
}

// TestHold_AnEditMadeWhileAnApplyRunsIsPushedOnceItEnds: an edit made while Flux applies is
// committed, and waits for the apply to end before it is pushed. So the commit Flux applies cannot
// move to one of GitOps Reverser's while it runs.
func TestHold_AnEditMadeWhileAnApplyRunsIsPushedOnceItEnds(t *testing.T) {
	f := newTeamsFixture(t, "hold-edit-waits", separateTeams...)
	startTeamARound(t, f)

	commitEdit(f, teamEvent("team-b", "bob", "b1", "b11"))
	assert.Equal(t, echoDocument("b1", "b10"), f.onMain(teamFile("team-b", "b1")),
		"nothing is pushed while the apply runs")
	assert.NotEmpty(t, f.loop.pendingWrites, "the edit is held in the checkout")

	f.endApplies(ApplySucceeded)
	f.loop.pushPending()
	assert.Nil(t, f.loop.hold, "the round ended")
	assert.Equal(t, echoDocument("b1", "b11"), f.onMain(teamFile("team-b", "b1")), "the held edit is pushed")
}

// TestHold_AFailedApplyEndsTheHoldToo: the hold waits for the apply's end, not for its success.
func TestHold_AFailedApplyEndsTheHoldToo(t *testing.T) {
	f := newTeamsFixture(t, "hold-failed-apply", separateTeams...)
	startTeamARound(t, f)
	commitEdit(f, teamEvent("team-b", "bob", "b1", "b11"))

	f.endApplies(ApplyFailed)
	f.loop.pushPending()
	assert.Nil(t, f.loop.hold)
	assert.Equal(t, echoDocument("b1", "b11"), f.onMain(teamFile("team-b", "b1")))
}

// TestHold_AStuckApplyHoldsThePushesForFiveMinutesAtMost: an apply that does not end holds the
// branch's pushes only until the hold's limit. Its attempt stays out, so its applier is asked for
// nothing more until it ends.
func TestHold_AStuckApplyHoldsThePushesForFiveMinutesAtMost(t *testing.T) {
	f := newTeamsFixture(t, "hold-limit", separateTeams...)
	startTeamARound(t, f)
	assert.Equal(t, applyHoldLimit, f.loop.hold.until.Sub(f.loop.hold.startedAt))
	commitEdit(f, teamEvent("team-b", "bob", "b1", "b11"))

	f.loop.hold.until = time.Now().Add(-time.Second)
	f.loop.endWake(0)
	f.loop.pushPending()
	assert.Nil(t, f.loop.hold, "the hold ended at its limit")
	assert.Equal(t, echoDocument("b1", "b11"), f.onMain(teamFile("team-b", "b1")), "the pushes resumed")
	for ref, state := range f.loop.appliers {
		if ref.Name == "apps-a" {
			assert.NotNil(t, state.inflight, "the stuck apply is still followed")
		}
	}
}

// TestHold_TheNextRoundWaitsForTheHold: a push that reaches team-b's folder while team-a's apply runs
// is fetched and waits: its apply is asked for in the next round, once the first one ended.
func TestHold_TheNextRoundWaitsForTheHold(t *testing.T) {
	f := newTeamsFixture(t, "hold-next-round", separateTeams...)
	startTeamARound(t, f)

	f.pushFile(teamFile("team-b", "b2"), echoDocument("b2", "b2-outside"))
	f.hint()
	assert.Empty(t, f.requester.taken(), "the next round waits for the running one")

	f.endApplies(ApplySucceeded)
	assert.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-b": configv1alpha3.ApplyReasonForeignCommit},
		appliersAsked(f.requester.taken()), "the push that waited is applied in the next round")
}

// TestHold_AnApplyWhoseApplierIsNoLongerListedStillHolds: a GitTarget that stops naming its claim drops
// the applier from the branch, and its apply is no longer followed. It may still run, so it keeps the
// pushes back until the hold's limit, never shorter.
func TestHold_AnApplyWhoseApplierIsNoLongerListedStillHolds(t *testing.T) {
	f := newTeamsFixture(t, "hold-dropped-applier", separateTeams...)
	startTeamARound(t, f)
	var target configv1alpha3.GitTarget
	require.NoError(t, f.worker.Client.Get(f.worker.ctx, keyOf("team-a"), &target))
	target.Spec.ApplierClaimRef = nil
	require.NoError(t, f.worker.Client.Update(f.worker.ctx, &target))

	f.loop.endWake(0)
	assert.True(t, f.loop.holdsPushes(time.Now()), "the abandoned apply still holds the pushes")
}
