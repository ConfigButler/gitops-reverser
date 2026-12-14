// SPDX-License-Identifier: Apache-2.0

package git

// Who made a write inside an apply window, read from what it moved in managedFields against the version
// before it (Event.WriteTrace). The cases are those the version alone gets wrong: a removal after the
// apply landed, and an edit and an apply in one second. See apply_window.go.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// movedBy is an event whose write moved the entries of managers, none for a removal.
func movedBy(event Event, managers ...string) Event {
	event.WriteTrace = WriteTrace{Compared: true, Managers: managers}
	return event
}

// TestApplyWindow_ARemovalAfterTheApplyLandedIsMirrored: Flux writes an object, and somebody removes an
// annotation from it while Flux still applies the rest. The removal leaves no entry of its author, so
// the latest one is Flux's, of this very apply. It was taken for that apply: kept out of Git, no Repair,
// and the next apply put the annotation back.
func TestApplyWindow_ARemovalAfterTheApplyLandedIsMirrored(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	loop, _ := sentAttempt(t)
	landed := time.Now().Add(time.Second).Truncate(time.Second)

	assert.True(t, loop.withholdLateApply(
		movedBy(windowEventAt("alpha", "2", landed, FluxFieldManager), FluxFieldManager)), "the apply landing")
	assert.False(t, loop.withholdLateApply(movedBy(windowEventAt("alpha", "", landed, FluxFieldManager))),
		"the removal is mirrored")
	assert.Equal(t, int64(1), echoes(t, reader, echoNotMirrored), "and is not counted as the apply")
	assert.False(t, onlyApplier(t, loop).repair, "the cluster holds it: nothing to put back")

	assert.True(t, loop.withholdLateApply(
		movedBy(windowEventAt("alpha", "2", landed, FluxFieldManager), FluxFieldManager)),
		"an apply over the removal is withheld, in its second too")
	assert.True(t, onlyApplier(t, loop).repair)
	assert.Equal(t, int64(1), collisions(t, reader, collisionWithheld))
}

// TestApplyWindow_AnApplyInTheSecondOfAnEditIsWithheld: both entries carry the same second, so the
// version alone could be either's, and was mirrored: the revert reached Git as the applier's commit, and
// nothing repaired it.
func TestApplyWindow_AnApplyInTheSecondOfAnEditIsWithheld(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	loop, _ := sentAttempt(t)
	second := time.Now().Add(time.Second).Truncate(time.Second)

	assert.False(t, loop.withholdLateApply(
		movedBy(windowEventAt("alpha", "3", second, "kubectl-edit"), "kubectl-edit")))
	assert.True(t, loop.withholdLateApply(
		movedBy(windowEventAt("alpha", "2", second, FluxFieldManager, "kubectl-edit"), FluxFieldManager)))
	assert.True(t, onlyApplier(t, loop).repair)
	assert.Equal(t, int64(1), collisions(t, reader, collisionWithheld))
	assert.Equal(t, int64(0), collisions(t, reader, collisionAmbiguous))
}

// TestApplyWindow_AnEditInTheSecondOfAnApplyIsMirrored is the other order of that tie: the edit came
// last, and is no collision.
func TestApplyWindow_AnEditInTheSecondOfAnApplyIsMirrored(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	loop, _ := sentAttempt(t)
	second := time.Now().Add(time.Second).Truncate(time.Second)

	require.False(t, loop.withholdLateApply(
		movedBy(windowEventAt("alpha", "3", second, "kubectl-edit"), "kubectl-edit")))
	assert.False(t, loop.withholdLateApply(
		movedBy(windowEventAt("alpha", "4", second, FluxFieldManager, "kubectl-edit"), "kubectl-edit")))
	assert.False(t, onlyApplier(t, loop).repair)
	assert.Equal(t, int64(0), collisions(t, reader, collisionAmbiguous))
}

// TestApplyWindow_AProvenApplyNeedsNoClock: the times of a write proven to be the applier's are not
// compared with the send, nor with the edit's. A server clock behind the operator's dates both before.
func TestApplyWindow_AProvenApplyNeedsNoClock(t *testing.T) {
	loop, _ := sentAttempt(t)
	behind := time.Now().Add(-time.Hour).Truncate(time.Second)

	assert.True(t, loop.withholdLateApply(
		movedBy(windowEventAt("alpha", "2", behind, FluxFieldManager), FluxFieldManager)), "the apply landing")
	assert.False(t, onlyApplier(t, loop).repair)
	assert.False(t, loop.withholdLateApply(movedBy(windowEvent("alpha", "3", "kubectl-edit"), "kubectl-edit")))
	assert.True(t, loop.withholdLateApply(
		movedBy(windowEventAt("alpha", "2", behind, FluxFieldManager), FluxFieldManager)), "its write over the edit")
	assert.True(t, onlyApplier(t, loop).repair)
}

// TestApplyWindow_ARemovalInAnotherFolderIsGuardedToo: the applier may apply a revision that holds
// objects of a folder it does not cover, so a removal there is recorded, and its write over it withheld.
func TestApplyWindow_ARemovalInAnotherFolderIsGuardedToo(t *testing.T) {
	loop, _ := sentAttempt(t)
	second := time.Now().Add(time.Second).Truncate(time.Second)

	assert.False(t, loop.withholdLateApply(movedBy(windowEventAt("bravo", "", second, FluxFieldManager))))
	assert.True(t, loop.withholdLateApply(
		movedBy(windowEventAt("bravo", "2", second, FluxFieldManager), FluxFieldManager)))
	assert.True(t, loop.appliers[applierRef("alpha")].repair)
}

// TestApplyWindow_BothSidesMovedIsReadFromTheVersion: one write moves one manager's entry, so two of
// them mean a version in between was missed. The latest entries decide then, as without a trace.
func TestApplyWindow_BothSidesMovedIsReadFromTheVersion(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	loop, _ := sentAttempt(t)

	require.False(t, loop.withholdLateApply(movedBy(windowEvent("alpha", "3", "kubectl-edit"), "kubectl-edit")))
	assert.False(t, loop.withholdLateApply(movedBy(
		windowEvent("alpha", "2", FluxFieldManager, "kubectl-edit"), FluxFieldManager, "kubectl-edit")))
	assert.Equal(t, int64(1), collisions(t, reader, collisionAmbiguous))
}

// TestApplyWindow_ARemovalWithNoWindowOpenIsNoLateEcho: it was counted as an echo that came too late.
func TestApplyWindow_ARemovalWithNoWindowOpenIsNoLateEcho(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	loop, _ := sentAttempt(t)
	onlyApplier(t, loop).window = nil

	assert.False(t, loop.withholdLateApply(movedBy(windowEvent("alpha", "", FluxFieldManager))))
	assert.Equal(t, int64(0), echoes(t, reader, echoLate))
	assert.False(t, loop.withholdLateApply(movedBy(windowEvent("alpha", "2", FluxFieldManager), FluxFieldManager)))
	assert.Equal(t, int64(1), echoes(t, reader, echoLate))
}
