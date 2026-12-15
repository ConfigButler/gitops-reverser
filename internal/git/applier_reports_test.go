// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// applierUser is who the FolderApplier of the tests writes as.
const applierUser = "system:serviceaccount:deploy:applier"

// withFolderApplyClaim names a FolderApplyClaim on team-a, whose FolderApplier reports its writes, as
// withClaim names a FluxClaim.
func (f *echoFixture) withFolderApplyClaim() *recordingRequester {
	f.t.Helper()
	var target configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, keyOf(echoTarget), &target))
	target.Spec.ApplierClaimRef = &configv1alpha3.ApplierClaimReference{
		Kind: configv1alpha3.ApplierClaimKindFolderApply, Name: echoTarget,
	}
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &target))
	createTestClaim(f.t, f.worker.Client, &target)
	return f.restartLoop()
}

// reportFixture is team-a's folder holding the ConfigMaps x and y, applied by a FolderApplier its
// FolderApplyClaim names.
func reportFixture(t *testing.T, slug string) (*echoFixture, *recordingRequester) {
	t.Helper()
	f := newEchoFixture(t, slug, configv1alpha3.PruneOnEvent, map[string]string{"x": "x1", "y": "y1"})
	return f, f.withFolderApplyClaim()
}

// startReportedApply asks team-a's FolderApplier for an apply, and begins following its report as
// the requester does, holding every object the watch delivers while it runs.
func startReportedApply(t *testing.T, f *echoFixture, requester *recordingRequester) ApplyRequest {
	t.Helper()
	req := startApply(t, f, requester)
	require.NotNil(t, req.Reports, "a FolderApplier's request carries where its report goes")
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

// The FolderApplier reports the version its write made: that version is its own, and is not
// mirrored, whoever audit names. An edit after the apply is mirrored.
func TestApplierReport_AReportedWriteIsTheAppliersAndAnEditIsMirrored(t *testing.T) {
	f, requester := reportFixture(t, "report-write-and-edit")
	req := startReportedApply(t, f, requester)
	judge := req.Reports.Dispatcher.Judge

	judge.Report(writeOf("x", "uid-x", "11"))
	f.writeWindow(reported("x", "x2", applierUser, "uid-x", "11"))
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

// A FolderApplyClaim no GitTarget names any more drops its judge: the events it held are judged as any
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

// The operator restarted while an apply it asked of its FolderApplier ran. The new worker follows
// the operation its FolderApplyClaim records, and its judge holds every object of the folder before any
// live event: a write the run made is held until the run's record says it is the applier's, never
// mirrored as an edit meanwhile.
func TestApplierReport_ARunAskedBeforeARestartHoldsItsWritesUntilItsRecord(t *testing.T) {
	f, _ := reportFixture(t, "report-restart")
	var target configv1alpha3.GitTarget
	require.NoError(t, f.worker.Client.Get(f.worker.ctx, keyOf(echoTarget), &target))
	var claim configv1alpha3.FolderApplyClaim
	require.NoError(t, f.worker.Client.Get(f.worker.ctx,
		client.ObjectKey{Namespace: target.Namespace, Name: target.Spec.ApplierClaimRef.Name}, &claim))
	claim.Status.Operation = &configv1alpha3.ApplyOperation{
		Phase: configv1alpha3.ApplyOperationRunning, Reason: configv1alpha3.ApplyReasonForeignCommit,
		Commit: f.worker.inbox.lastTip(), Token: "T1",
	}
	require.NoError(t, f.worker.Client.Update(f.worker.ctx, &claim))

	requester := f.restartLoop()
	followed := requester.taken()
	require.Len(t, followed, 1, "the recorded operation is followed")
	require.NotNil(t, followed[0].Recovered)
	require.NotNil(t, followed[0].Reports, "and its report side with it")
	judge := followed[0].Reports.Dispatcher.Judge

	f.writeWindow(reported("y", "y2", alice, "uid-y", "11"))
	assert.False(t, f.loop.windows.anyOpen(), "held until the run's record is read")

	judge.Record(protocol.Run{Operation: protocol.Operation{ID: "T1", Phase: protocol.PhaseSucceeded},
		Events: []protocol.Event{writeOf("y", "uid-y", "11"), reportEnd}})
	f.loop.endWake(0)
	assert.False(t, f.loop.windows.anyOpen(), "the run's write is the applier's")
}

// A resync of the GitTarget lists the object the applier wrote: its snapshot stands for the
// write's event, so the version the judge kept for that event is dropped, and the snapshot is
// judged as one.
func TestApplierReport_AResyncThatListsAWrittenObjectDropsItsKeptVersion(t *testing.T) {
	f, requester := reportFixture(t, "report-relist")
	req := startReportedApply(t, f, requester)
	judge := req.Reports.Dispatcher.Judge
	judge.Report(writeOf("x", "uid-x", "14"))
	judge.Report(reportEnd)
	endApply(f, req)

	listed := echoDesired("x", "x2")
	listed.UID, listed.ResourceVersion = "uid-x", "14"
	require.NoError(t, resyncOf(f, echoTarget, listed, echoDesired("y", "y1")).Err)

	f.writeWindow(reported("x", "x3", alice, "uid-x", "14"))
	assert.True(t, f.loop.windows.anyOpen(), "no kept version claims it any more")
}
