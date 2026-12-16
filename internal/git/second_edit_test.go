// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// These tests are docs/facts/second-edit-before-a-repair.md: an object edited twice before a Repair, where every
// write is credited to the right author and the first edit is lost all the same, and how that is said.

const bob = "bob@example.com"

// versioned is a live update of the ConfigMap x to the fields a and b, by author, that made version. Its audit fact is
// joined on the object's uid and version, and the request's audit ID is "audit-" and the version.
func versioned(a, b, author, version string) Event {
	event := writtenBy(echoEvent("x", "x1"), author)
	event.Object.Object["data"] = map[string]any{"a": a, "b": b}
	event.UID, event.ResourceVersion = "uid-x", version
	event.Requests[0].AuditID, event.Requests[0].ResourceVersion = "audit-"+version, version
	return event
}

// secondEditFixture is an authorFixture whose Git and cluster hold a1 and b1 in ConfigMap x, with its log lines and
// metrics captured.
func secondEditFixture(t *testing.T, slug string) (
	*echoFixture, *recordingRequester, *infoLines, *sdkmetric.ManualReader,
) {
	t.Helper()
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	f, requester := authorFixture(t, slug)
	f.writeWindow(versioned("a1", "b1", alice, "100"))
	f.publishAny()
	return f, requester, captureInfo(f.worker), reader
}

// possiblyLost is how many edits were counted as possibly lost.
func possiblyLost(reader *sdkmetric.ManualReader) int64 {
	got, _ := telemetry.CollectInt64Sum(reader, "gitopsreverser_apply_edits_possibly_lost_total", nil)
	return got
}

// valuesInHistory is every value field a of ConfigMap x had in Git, newest first, each with its commit's author.
func (f *echoFixture) valuesInHistory() []string {
	f.t.Helper()
	var values []string
	for _, commit := range splitLines(gitIn(f.t, f.repoDir, "log", "--format=%H", "main", "--", echoFile("x"))) {
		document := gitIn(f.t, f.repoDir, "show", commit+":"+echoFile("x"))
		for _, line := range splitLines(document) {
			if len(line) > 5 && line[:5] == "  a: " {
				values = append(values, line[5:]+" "+gitIn(f.t, f.repoDir, "log", "-1", "--format=%an", commit))
			}
		}
	}
	return values
}

// Alice changes a while an apply runs, Flux writes the older a over it, and Bob changes b before the Repair. Audit names
// all three right. Bob's version still holds the older a, so Git ends with it, and the Repair applies that. Alice's
// value is in one commit of hers, and Bob's commit takes it away.
func TestSecondEdit_ByAnotherPersonLosesTheFirstAndIsSaid(t *testing.T) {
	f, requester, logged, reader := secondEditFixture(t, "second-edit-other-person")
	req := startApply(t, f, requester)
	f.writeWindow(
		versioned("a2", "b1", alice, "101"),
		versioned("a1", "b1", fluxUser, "102"),
		versioned("a1", "b2", bob, "103"),
	)
	endApply(f, req)
	f.publishAny()

	document := f.onMain(echoFile("x"))
	assert.Contains(t, document, "a: a1", "alice's edit is lost")
	assert.Contains(t, document, "b: b2", "bob's is kept")
	assert.Equal(t, []string{"a1 bob@example.com", "a2 alice@example.com", "a1 alice@example.com"}, f.valuesInHistory())

	assert.Equal(t, int64(1), possiblyLost(reader))
	lines := logged.matching("An edit may be lost")
	require.Len(t, lines, 1)
	for _, want := range []string{
		`"object"="v1/configmaps/x"`, `"lostAuthor"="alice@example.com"`, `"lostAuditID"="audit-101"`, `"lostResourceVersion"="101"`,
		`"author"="bob@example.com"`, `"auditID"="audit-103"`, `"resourceVersion"="103"`, `"gitTarget"="default/team-a"`,
	} {
		assert.Contains(t, lines[0], want)
	}
	message := gitIn(t, f.repoDir, "log", "-1", "--format=%B", "main", "--", echoFile("x"))
	assert.Contains(t, message, "Audit-ID-Strong: audit-103", "the logged audit ID finds the commit")

	f.loop.endWake(0)
	repair := requester.taken()
	require.Len(t, repair, 1, "the Repair applies what Git holds")
	assert.Equal(t, configv1alpha3.ApplyReasonRepair, repair[0].Reason)
}

// The same, by one person in one commit window: the window commits the last version of the object, so the value that was
// lost is in no commit at all.
func TestSecondEdit_ByTheSamePersonLeavesTheFirstInNoCommit(t *testing.T) {
	f, requester, logged, reader := secondEditFixture(t, "second-edit-same-person")
	req := startApply(t, f, requester)
	f.writeWindow(
		versioned("a2", "b1", alice, "101"),
		versioned("a1", "b1", fluxUser, "102"),
		versioned("a1", "b2", alice, "103"),
	)
	endApply(f, req)
	f.publishAny()

	assert.Equal(t, []string{"a1 alice@example.com", "a1 alice@example.com"}, f.valuesInHistory())
	assert.Equal(t, int64(1), possiblyLost(reader))
	assert.Len(t, logged.matching("An edit may be lost"), 1)
}

// Once the Repair wrote the object, the next edit is made on top of the first one. Both are kept, also while the Repair
// still runs, and nothing is said.
func TestSecondEdit_AfterTheRepairWroteTheObjectKeepsBoth(t *testing.T) {
	f, requester, logged, reader := secondEditFixture(t, "second-edit-after-repair")
	req := startApply(t, f, requester)
	f.writeWindow(versioned("a2", "b1", alice, "101"), versioned("a1", "b1", fluxUser, "102"))
	endApply(f, req)
	f.publishAny()
	f.loop.endWake(0)
	repair := requester.taken()
	require.Len(t, repair, 1)

	f.writeWindow(versioned("a2", "b1", fluxUser, "103"), versioned("a2", "b2", bob, "104"))
	endApply(f, repair[0])
	f.publishAny()

	document := f.onMain(echoFile("x"))
	assert.Contains(t, document, "a: a2")
	assert.Contains(t, document, "b: b2")
	assert.Zero(t, possiblyLost(reader))
	assert.Empty(t, logged.matching("An edit may be lost"))
}

// Alice watches the object, sees her value go back, and sets it again before the Repair. The new version holds it, so
// nothing is lost. It is counted all the same: the count says "may", and compares no values.
func TestSecondEdit_SettingTheLostValueAgainKeepsIt(t *testing.T) {
	f, requester, _, reader := secondEditFixture(t, "second-edit-set-again")
	req := startApply(t, f, requester)
	f.writeWindow(
		versioned("a2", "b1", alice, "101"),
		versioned("a1", "b1", fluxUser, "102"),
		versioned("a2", "b1", alice, "103"),
	)
	endApply(f, req)
	f.publishAny()

	assert.Contains(t, f.onMain(echoFile("x")), "a: a2")
	assert.Equal(t, int64(1), possiblyLost(reader))
}

// A Repair that was asked for and did not write the object yet changes nothing: the cluster still runs the older value,
// and so does the edit made now.
func TestSecondEdit_WhileTheRepairIsOnItsWayIsSaid(t *testing.T) {
	f, requester, _, reader := secondEditFixture(t, "second-edit-during-repair")
	req := startApply(t, f, requester)
	f.writeWindow(versioned("a2", "b1", alice, "101"), versioned("a1", "b1", fluxUser, "102"))
	endApply(f, req)
	f.publishAny()
	f.loop.endWake(0)
	require.Len(t, requester.taken(), 1)

	f.writeWindow(versioned("a1", "b2", bob, "103"))
	assert.Equal(t, int64(1), possiblyLost(reader))
}

// An overwrite counts once, at the first edit after it: the third edit loses nothing more. Two edits with no write of the
// applier's between them lose nothing.
func TestSecondEdit_EachOverwriteCountsOnce(t *testing.T) {
	f, requester, _, reader := secondEditFixture(t, "second-edit-once")
	startApply(t, f, requester)
	f.writeWindow(versioned("a2", "b1", alice, "101"), versioned("a3", "b1", alice, "102"))
	assert.Zero(t, possiblyLost(reader), "nothing was written over")

	f.writeWindow(versioned("a1", "b1", fluxUser, "103"), versioned("a1", "b2", bob, "104"))
	assert.Equal(t, int64(1), possiblyLost(reader))
	f.writeWindow(versioned("a1", "b3", bob, "105"))
	assert.Equal(t, int64(1), possiblyLost(reader))
	f.writeWindow(versioned("a1", "b1", fluxUser, "106"), versioned("a1", "b4", bob, "107"))
	assert.Equal(t, int64(2), possiblyLost(reader), "the applier wrote over bob's edit too")
}

// Two GitTargets on the branch can watch one object, so one write can arrive twice, the second time after the applier wrote
// over it. That is no second edit. The one that follows still is.
func TestSecondEdit_TheSameWriteSeenAgainIsNoSecondEdit(t *testing.T) {
	f, requester, _, reader := secondEditFixture(t, "second-edit-seen-again")
	startApply(t, f, requester)
	edit := versioned("a2", "b1", alice, "101")
	f.writeWindow(edit, versioned("a1", "b1", fluxUser, "102"), edit)
	assert.Zero(t, possiblyLost(reader))
	f.writeWindow(versioned("a1", "b2", bob, "103"))
	assert.Equal(t, int64(1), possiblyLost(reader))
}

// A deletion carries no older value, so deleting the object after its edit was written over is not a loss. The other way
// round is: the applier makes a deleted object again, and an edit of it brings the object back to Git.
func TestSecondEdit_ADeletionAsTheSecondOrTheFirstEdit(t *testing.T) {
	deleted := func(author, version string) Event {
		event := versioned("a1", "b1", author, version)
		event.Operation, event.Object = string(itypes.OperationDelete), nil
		event.Requests[0].Match = MatchDeleteUID
		return event
	}
	t.Run("the object is deleted after its edit was written over", func(t *testing.T) {
		f, requester, _, reader := secondEditFixture(t, "second-edit-then-delete")
		startApply(t, f, requester)
		f.writeWindow(
			versioned("a2", "b1", alice, "101"), versioned("a1", "b1", fluxUser, "102"), deleted(bob, "103"))
		assert.Zero(t, possiblyLost(reader))
	})
	t.Run("the applier makes a deleted object again, and somebody edits it", func(t *testing.T) {
		f, requester, _, reader := secondEditFixture(t, "second-edit-delete-first")
		req := startApply(t, f, requester)
		remade := versioned("a1", "b1", fluxUser, "102")
		remade.Operation = string(itypes.OperationCreate)
		f.writeWindow(deleted(alice, "101"), remade, versioned("a1", "b2", bob, "103"))
		endApply(f, req)
		f.publishAny()
		assert.Contains(t, f.onMain(echoFile("x")), "b: b2", "the object alice deleted is in Git")
		assert.Equal(t, int64(1), possiblyLost(reader))
	})
}

// folder-apply says itself which versions it wrote, and its folder's events wait for that answer. It knows its own writes
// without audit, and the first edit is lost, and said, just the same.
func TestSecondEdit_WithFolderApplyIsTheSame(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	f, requester := reportFixture(t, "second-edit-folder-apply")
	f.writeWindow(versioned("a1", "b1", alice, "100"))
	f.publishAny()
	req := startApply(t, f, requester)
	f.writeWindow(
		versioned("a2", "b1", alice, "101"),
		versioned("a1", "b1", applierUser, "102"),
		versioned("a1", "b2", bob, "103"),
	)
	answered(f, req, ApplySucceeded, protocol.Write{UID: "uid-x", Version: "102"})
	f.publishAny()

	assert.Contains(t, f.onMain(echoFile("x")), "a: a1")
	assert.Equal(t, int64(1), possiblyLost(reader))
}
