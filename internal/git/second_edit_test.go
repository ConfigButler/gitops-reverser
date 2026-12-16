// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// These tests are docs/facts/second-edit-before-a-repair.md: an object edited twice before a Repair. An edit that is
// written by field leaves the first one in Git (merge_edits_test.go). One that is written as the whole object does not,
// though every write is credited to the right author: an encrypted object, which the ConfigMap x is here. That is said in
// the log and counted.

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

// encryptedEditFixture is secondEditFixture where ConfigMaps are written encrypted. The worker has no key, so it writes
// none of them: these tests are about what it would write, and what it says.
func encryptedEditFixture(
	t *testing.T,
	slug string,
) (*echoFixture, *recordingRequester, *infoLines, *sdkmetric.ManualReader) {
	t.Helper()
	f, requester, logged, reader := secondEditFixture(t, slug)
	policy, err := itypes.ParseSensitiveResourcePolicy("configmaps")
	require.NoError(t, err)
	f.worker.contentWriter.sensitiveResources = policy
	f.loop.versions = nil
	return f, requester, logged, reader
}

// possiblyLost is how many edits were counted as possibly lost.
func possiblyLost(reader *sdkmetric.ManualReader) int64 {
	got, _ := telemetry.CollectInt64Sum(reader, "gitopsreverser_apply_edits_possibly_lost_total", nil)
	return got
}

// Alice changes a while an apply runs, Flux writes the older a over it, and Bob changes b before the Repair. Audit names
// all three right. Bob's version still holds the older a, and an encrypted file can only be replaced by the whole object,
// so alice's value goes.
func TestSecondEdit_OfAnEncryptedObjectLosesTheFirstAndIsSaid(t *testing.T) {
	f, requester, logged, reader := encryptedEditFixture(t, "second-edit-encrypted")
	startApply(t, f, requester)
	f.writeWindow(
		versioned("a2", "b1", alice, "101"),
		versioned("a1", "b1", fluxUser, "102"),
		versioned("a1", "b2", bob, "103"),
	)

	window := f.loop.windows.only()
	require.NotNil(t, window, "bob's window; alice's is closed, since both write one object")
	written := window.orderedEvents()[0]
	assert.Empty(t, written.edits, "it is written as the whole object")
	assert.Equal(t, map[string]any{"a": "a1", "b": "b2"}, written.Object.Object["data"])
	assert.Empty(t, f.loop.versions, "and no version of it is kept in memory")

	assert.Equal(t, int64(1), possiblyLost(reader))
	lines := logged.matching("An edit may be lost")
	require.Len(t, lines, 1)
	for _, want := range []string{
		`"object"="v1/configmaps/x"`, `"lostAuthor"="alice@example.com"`, `"lostAuditID"="audit-101"`, `"lostResourceVersion"="101"`,
		`"author"="bob@example.com"`, `"auditID"="audit-103"`, `"resourceVersion"="103"`, `"gitTarget"="default/team-a"`,
	} {
		assert.Contains(t, lines[0], want)
	}
}

// The same edits of an object that is written by field lose nothing, and nothing is said.
func TestSecondEdit_ThatIsWrittenByFieldIsNotCounted(t *testing.T) {
	f, requester, logged, reader := secondEditFixture(t, "second-edit-by-field")
	startApply(t, f, requester)
	f.writeWindow(
		versioned("a2", "b1", alice, "101"), versioned("a1", "b1", fluxUser, "102"), versioned("a1", "b2", bob, "103"))
	assert.Zero(t, possiblyLost(reader))
	assert.Empty(t, logged.matching("An edit may be lost"))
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
func TestSecondEdit_SettingTheLostValueAgainIsCountedAllTheSame(t *testing.T) {
	f, requester, _, reader := encryptedEditFixture(t, "second-edit-set-again")
	startApply(t, f, requester)
	f.writeWindow(
		versioned("a2", "b1", alice, "101"),
		versioned("a1", "b1", fluxUser, "102"),
		versioned("a2", "b1", alice, "103"),
	)
	assert.Equal(t, "a2", f.loop.windows.only().orderedEvents()[0].Object.Object["data"].(map[string]any)["a"])
	assert.Equal(t, int64(1), possiblyLost(reader))
}

// A Repair that was asked for and did not write the object yet changes nothing: the cluster still runs the older value,
// and so does the edit made now.
func TestSecondEdit_WhileTheRepairIsOnItsWayIsSaid(t *testing.T) {
	f, requester, _, reader := encryptedEditFixture(t, "second-edit-during-repair")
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
	f, requester, _, reader := encryptedEditFixture(t, "second-edit-once")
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
	f, requester, _, reader := encryptedEditFixture(t, "second-edit-seen-again")
	startApply(t, f, requester)
	edit := versioned("a2", "b1", alice, "101")
	f.writeWindow(edit, versioned("a1", "b1", fluxUser, "102"), edit)
	assert.Zero(t, possiblyLost(reader))
	f.writeWindow(versioned("a1", "b2", bob, "103"))
	assert.Equal(t, int64(1), possiblyLost(reader))
}

// A deletion carries no older value, so deleting the object after its edit was written over is not a loss. The other way
// round is: the applier makes a deleted object again, and an edit of it brings the object back to Git, also when that
// edit is written by field.
func TestSecondEdit_ADeletionAsTheSecondOrTheFirstEdit(t *testing.T) {
	deleted := func(author, version string) Event {
		event := versioned("a1", "b1", author, version)
		event.Operation, event.Object = string(itypes.OperationDelete), nil
		event.Requests[0].Match = MatchDeleteUID
		return event
	}
	t.Run("the object is deleted after its edit was written over", func(t *testing.T) {
		f, requester, _, reader := encryptedEditFixture(t, "second-edit-then-delete")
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
