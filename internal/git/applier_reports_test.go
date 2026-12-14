// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// directUser is who the DirectApplier of the tests writes as.
const directUser = "system:serviceaccount:deploy:applier"

// withDirectClaim names a DirectClaim on team-a, whose DirectApplier reports its writes, as
// withClaim names a FluxClaim.
func (f *echoFixture) withDirectClaim() *recordingRequester {
	f.t.Helper()
	var target configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, keyOf(echoTarget), &target))
	target.Spec.ApplierClaimRef = &configv1alpha3.ApplierClaimReference{
		Kind: configv1alpha3.ApplierClaimKindDirect, Name: echoTarget,
	}
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &target))
	createTestClaim(f.t, f.worker.Client, &target)
	return f.restartLoop()
}

// reportFixture is team-a's folder holding the ConfigMaps x and y, applied by a DirectApplier its
// DirectClaim names.
func reportFixture(t *testing.T, slug string) (*echoFixture, *recordingRequester) {
	t.Helper()
	f := newEchoFixture(t, slug, configv1alpha3.PruneOnEvent, map[string]string{"x": "x1", "y": "y1"})
	return f, f.withDirectClaim()
}

// startReportedApply asks team-a's DirectApplier for an apply, and begins following its report as
// the requester does, holding every object the watch delivers while it runs.
func startReportedApply(t *testing.T, f *echoFixture, requester *recordingRequester) ApplyRequest {
	t.Helper()
	req := startApply(t, f, requester)
	require.NotNil(t, req.Reports, "a DirectApplier's request carries where its report goes")
	sent := protocol.Request{Protocol: protocol.Version, ID: req.Token, Commit: req.Commit,
		ExpectKey: make([]byte, protocol.KeyBytes)}
	req.Reports.Dispatcher.Begin(sent, nil)
	return req
}

// reported is a live update of the ConfigMap name to value, by author, at version, of the object
// with uid.
func reported(name, value, author, uid, version string) Event {
	event := writtenBy(echoEvent(name, value), author)
	event.UID, event.ResourceVersion = uid, version
	return event
}

// configMapRef is the ConfigMap name of team-a's folder, as a report names it.
func configMapRef(name string) *protocol.ObjectRef {
	return &protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "default", Name: name}
}

func writeOf(name, uid, version string) protocol.Event {
	return protocol.Event{Event: protocol.EventWrite, Object: configMapRef(name), UID: uid, Version: version}
}

var reportEnd = protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseSucceeded}

// The DirectApplier reports the version its write made: that version is its own, and is not
// mirrored, whoever audit names. An edit after the apply is mirrored.
func TestApplierReport_AReportedWriteIsTheAppliersAndAnEditIsMirrored(t *testing.T) {
	f, requester := reportFixture(t, "report-write-and-edit")
	req := startReportedApply(t, f, requester)
	judge := req.Reports.Dispatcher.Judge

	judge.Report(writeOf("x", "uid-x", "11"))
	f.writeWindow(reported("x", "x2", directUser, "uid-x", "11"))
	judge.Report(reportEnd)
	endApply(f, req)
	f.publishAny()
	assert.Equal(t, echoDocument("x", "x1"), f.onMain(echoFile("x")), "the applier's write is not mirrored")

	f.writeWindow(reported("y", "y2", alice, "uid-y", "12"))
	f.loop.endWake(0)
	f.publishAny()
	assert.Equal(t, echoDocument("y", "y2"), f.onMain(echoFile("y")), "an edit is mirrored")
}

// The watch delivers the applier's write before its report line: the object is held from the start
// of the apply, so the write waits for the line and is the applier's. Audit naming a person does not
// change that.
func TestApplierReport_AWriteTheWatchDeliversBeforeItsReportLineIsTheAppliers(t *testing.T) {
	f, requester := reportFixture(t, "report-write-first")
	req := startReportedApply(t, f, requester)
	judge := req.Reports.Dispatcher.Judge

	f.writeWindow(reported("x", "x2", alice, "uid-x", "11"))
	assert.False(t, f.loop.windows.anyOpen(), "held while the apply runs")
	judge.Report(writeOf("x", "uid-x", "11"))
	judge.Report(reportEnd)
	endApply(f, req)
	assert.False(t, f.loop.windows.anyOpen(), "the applier's write is not mirrored")
}

// An edit made while the apply runs waits for the apply to end, which reports no write of it, and is
// then mirrored as it would have been: nothing is pushed while an apply runs anyway.
func TestApplierReport_AnEditDuringTheApplyIsMirroredOnceItEnds(t *testing.T) {
	f, requester := reportFixture(t, "report-edit-during")
	req := startReportedApply(t, f, requester)
	judge := req.Reports.Dispatcher.Judge

	f.writeWindow(reported("y", "y2", alice, "uid-y", "12"))
	assert.False(t, f.loop.windows.anyOpen(), "held while the apply runs")
	judge.Report(reportEnd)
	endApply(f, req)
	f.publishAny()
	assert.Equal(t, echoDocument("y", "y2"), f.onMain(echoFile("y")), "mirrored once the apply ended")
}

// A DirectClaim no GitTarget names any more drops its judge: the events it held are judged as any
// other live event, and an edit among them reaches the commit window. (The apply it abandoned still
// holds the pushes, until the hold's limit.)
func TestApplierReport_EventsHeldForAnApplierNoLongerNamedAreMirrored(t *testing.T) {
	f, requester := reportFixture(t, "report-applier-gone")
	startReportedApply(t, f, requester)

	f.writeWindow(reported("y", "y2", alice, "uid-y", "12"))
	assert.False(t, f.loop.windows.anyOpen(), "held while the apply runs")
	f.loop.syncAppliers(nil)
	assert.True(t, f.loop.windows.anyOpen(), "mirrored once nothing will judge it")
}
