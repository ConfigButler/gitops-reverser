// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// In a folder that folder-apply applies, an edit is never written over, and Git never gets a push and an edit together
// that the API server refuses. These tests run the worker with a Git server and an in-memory cluster
// (folder_apply_cluster_test.go).

// Somebody pushes b9 while an edit of a waits. The push is applied first, and the edit's commit holds that edit alone.
func TestFolderApply_APushIsAppliedBeforeTheEditIsPushed(t *testing.T) {
	for name, notified := range map[string]bool{"a Git host reports the push": true, "the worker's own push finds it": false} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t, "apply-first", map[string]values{"web": {"a": "a1", "b": "b1"}})
			c.edits(alice, "web", values{"a": "a2"})
			c.deliver()
			c.pushes(map[string]values{"web": {"a": "a1", "b": "b9"}})
			if notified {
				c.look()
			}
			c.publishAny()
			c.loop.endWake(0)

			git, _ := c.inGit("web")
			assert.Equal(t, values{"a": "a1", "b": "b9"}, git, "nothing is pushed before the push is applied")
			c.answers(c.asked())
			assert.Equal(t, values{"a": "a2", "b": "b9"}, c.objects["web"].data)
			c.settled()
			assert.Equal(
				t,
				[]values{{"a": "a1", "b": "b1"}, {"a": "a1", "b": "b9"}, {"a": "a2", "b": "b9"}},
				c.history("web"),
			)
			assert.Contains(t, c.gitLog(1)[0], alice)
		})
	}
}

// A window stays open through a push and its apply: it is no reason to split somebody's commit.
func TestFolderApply_APushLeavesACommitWindowOpen(t *testing.T) {
	c := newFakeCluster(t, "window-open", map[string]values{"web": {"a": "a1", "b": "b1"}})
	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.pushes(map[string]values{"web": {"a": "a1", "b": "b9"}})
	c.look()
	c.answers(c.asked())
	assert.True(t, c.loop.windows.anyOpen())
	c.edits(alice, "web", values{"c": "c2"})
	c.deliver()
	c.settled()
	assert.Len(t, c.history("web"), 3, "one commit for the two edits")
}

func TestFolderApply_APushToTheFieldOfAnEditKeepsTheEditAndCountsIt(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	c := newFakeCluster(t, "same-field", map[string]values{"web": {"a": "a1", "b": "b1"}})
	logged := captureInfo(c.worker)
	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.pushes(map[string]values{"web": {"a": "a9", "b": "b9"}})
	c.look()

	// The first run fails, and names what it kept all the same.
	req := c.asked()
	c.forbidden["web"] = true
	failed := c.applies(req)
	failed.Wrote.Kept = []protocol.Kept{
		{Object: refOfFake("web"), Reason: protocol.KeptFieldsEdited, Fields: []string{"data.a"}},
	}
	req.Report(failed)
	c.loop.endWake(0)
	delete(c.forbidden, "web")
	c.answers(c.retries())

	c.settled()
	assert.Equal(t, values{"a": "a2", "b": "b9"}, c.objects["web"].data)
	dropped, _ := telemetry.CollectInt64Sum(
		reader,
		"gitopsreverser_apply_push_dropped_total",
		map[string]string{"what": "field"},
	)
	assert.Equal(t, int64(1), dropped, "once for the push, however often it is tried")
	lines := logged.matching("A push and an edit changed the same fields; the edit stays")
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], alice)
	assert.Contains(t, lines[0], "data.a")
}

// Two changes that each are fine, and that the API server refuses together.
func (c *fakeCluster) refusesBoth() {
	c.refuses = func(data values) bool { return data["a"] == "a2" && data["b"] == "b9" }
}

func (c *fakeCluster) requireNeverBoth(name string) {
	c.t.Helper()
	for _, data := range append(c.history(name), c.seen[name]...) {
		require.False(c.t, data["a"] == "a2" && data["b"] == "b9", "the two were never accepted together: %v", data)
	}
}

func TestFolderApply_APushThatDoesNotFitAnEditIsTakenBackAndTheMixIsNeverInGit(t *testing.T) {
	for name, tc := range map[string]struct{ late, committed bool }{
		"the edit is in an open window":           {},
		"the edit was about to be pushed":         {committed: true},
		"the edit's event comes after the answer": {late: true},
	} {
		t.Run(name, func(t *testing.T) {
			reader, err := telemetry.InitTestExporter()
			require.NoError(t, err)
			c := newFakeCluster(
				t,
				"refused-mix",
				map[string]values{"web": {"a": "a1", "b": "b1", "c": "c1"}, "other": {"a": "a1"}},
			)
			c.refusesBoth()
			c.edits(alice, "web", values{"a": "a2"})
			if !tc.late {
				c.deliver()
			}
			c.pushes(map[string]values{"web": {"a": "a1", "b": "b9", "c": "c9"}, "other": {"a": "a9"}})
			if tc.committed {
				c.publishAny()
			} else {
				c.look()
			}
			c.loop.endWake(0)
			req := c.asked()
			late := c.undelivered
			c.undelivered = nil
			res := c.applies(req)
			require.Equal(t, ApplyFailed, res.Outcome)
			req.Report(res)
			c.loop.endWake(0)
			c.undelivered = late
			c.deliver()
			c.publishAny()

			c.requireNeverBoth("web")
			git, _ := c.inGit("web")
			assert.Equal(t, values{"a": "a2", "b": "b1", "c": "c1"}, git)
			other, _ := c.inGit("other")
			assert.Equal(t, values{"a": "a9"}, other, "the push to another object stays")
			message := c.commitMessage("Take back the push to v1/ConfigMap/default/web")
			assert.Contains(t, message, "data.b, data.c")
			if !tc.late {
				assert.Contains(t, message, "by "+alice)
			}
			assert.Contains(t, c.gitLog(1)[0], alice, "the edit's own commit follows")

			c.answers(c.retries())
			c.settled()
			c.requireNeverBoth("web")
			dropped, _ := telemetry.CollectInt64Sum(reader, "gitopsreverser_apply_push_dropped_total",
				map[string]string{"what": "refused"})
			assert.Equal(t, int64(1), dropped)
		})
	}
}

// Nobody edited the object: whoever pushed has to correct it, so Git keeps the push.
func TestFolderApply_APushThatIsRefusedOnItsOwnStaysInGit(t *testing.T) {
	c := newFakeCluster(t, "refused-alone", map[string]values{"web": {"a": "a1"}, "other": {"a": "a1"}})
	c.refuses = func(data values) bool { return data["a"] == "wrong" }
	c.edits(alice, "other", values{"a": "a2"})
	c.deliver()
	c.pushes(map[string]values{"web": {"a": "wrong"}})
	c.look()
	require.Equal(t, ApplyFailed, c.answers(c.asked()).Outcome)
	c.publishAny()
	git, _ := c.inGit("web")
	assert.Equal(t, values{"a": "wrong"}, git)
	git, _ = c.inGit("other")
	assert.Equal(t, values{"a": "a2"}, git, "an edit does not wait for a folder that cannot be applied")

	// The correction is applied at once, whatever the backoff says.
	c.pushes(map[string]values{"web": {"a": "a9"}})
	c.look()
	c.answers(c.asked())
	c.settled()
}

// The push is taken back in a commit that is not published yet, and then somebody pushes the correction.
func TestFolderApply_ACorrectionThatComesBeforeThePushIsTakenBackIsApplied(t *testing.T) {
	c := newFakeCluster(t, "correction", map[string]values{"web": {"a": "a1", "b": "b1"}})
	c.refusesBoth()
	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.pushes(map[string]values{"web": {"a": "a1", "b": "b9"}})
	c.look()
	req := c.asked()
	res := c.applies(req)
	c.pushes(map[string]values{"web": {"a": "a1", "b": "b3"}})
	req.Report(res)
	c.loop.endWake(0)
	c.loop.endWake(0)

	c.answers(c.asked())
	c.settled()
	assert.Equal(t, values{"a": "a2", "b": "b3"}, c.objects["web"].data)
	c.requireNeverBoth("web")
	for _, subject := range c.gitLog(3) {
		assert.NotContains(t, subject, "Take back")
	}
}

// Somebody deletes the file of an object with an edit that is not in Git. The object stays and its file comes back, with
// what Git held before, and then the edit.
func TestFolderApply_ADeletedFileOfAnEditedObjectComesBack(t *testing.T) {
	c := newFakeCluster(t, "not-deleted", map[string]values{"web": {"a": "a1", "b": "b1"}, "old": {"a": "a1"},
		"idle": {"a": "a1"}})
	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.pushes(map[string]values{"web": nil, "old": nil})
	c.look()
	c.answers(c.asked())
	c.settled()
	assert.NotContains(t, c.objects, "old", "nobody edited it")
	assert.Equal(
		t,
		[]values{{"a": "a1", "b": "b1"}, nil, {"a": "a1", "b": "b1"}, {"a": "a2", "b": "b1"}},
		c.history("web"),
	)
	message := c.commitMessage("Keep v1/ConfigMap/default/web: it was edited while its deletion was applied")
	assert.Contains(t, message, "The edit by "+alice)
	assert.Contains(t, c.gitLog(1)[0], alice)

	// Deleting it once more has it gone, since the edit is in Git now.
	c.pushes(map[string]values{"web": nil})
	c.look()
	c.answers(c.asked())
	assert.NotContains(t, c.objects, "web")
}

// Each thing somebody can do to an object between the dry run of an apply and its write, and then the object's file is
// deleted: it has to go.
func TestFolderApply_AfterAnEditInTheMiddleOfAnApplyTheObjectCanBeDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		push    values
		between func(c *fakeCluster)
		stays   bool
	}{
		"another field":  {values{"a": "a1", "b": "b9"}, func(c *fakeCluster) { c.edits(alice, "web", values{"a": "a2"}) }, true},
		"the same field": {values{"a": "a1", "b": "b9"}, func(c *fakeCluster) { c.edits(alice, "web", values{"b": "b2"}) }, true},
		"the same value": {values{"a": "a1", "b": "b9"}, func(c *fakeCluster) { c.edits(alice, "web", values{"b": "b9"}) }, true},
		"edited and set back": {values{"a": "a1", "b": "b9"}, func(c *fakeCluster) {
			c.edits(alice, "web", values{"a": "a2"})
			c.edits(alice, "web", values{"a": "a1"})
		}, true},
		"deleted": {values{"a": "a1", "b": "b9"}, func(c *fakeCluster) { c.deletes(alice, "web") }, false},
		"made again": {values{"a": "a1", "b": "b9"}, func(c *fakeCluster) {
			c.deletes(alice, "web")
			c.edits(alice, "web", values{"c": "c3"})
		}, true},
		"edited while its file is deleted": {nil, func(c *fakeCluster) { c.edits(alice, "web", values{"a": "a2"}) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t, "middle", map[string]values{"web": {"a": "a1", "b": "b1"}, "other": {"a": "a1"}})
			c.pushes(map[string]values{"web": tc.push})
			c.look()
			c.between = func() { c.between = nil; tc.between(c) }
			c.answers(c.asked())
			c.settled()
			_, held := c.inGit("web")
			require.Equal(t, tc.stays, held)
			if !tc.stays {
				return
			}
			c.loop.endWake(0)
			c.answersAll() // an object that was made again gets the applier's mark
			c.pushes(map[string]values{"web": nil})
			c.look()
			c.answersAll()
			assert.NotContains(t, c.objects, "web")
		})
	}
}

// A first push is written to one object and fails on another. A newer push of the same field wins from it, and an edit
// that still waits wins from both.
func TestFolderApply_AfterAnApplyThatFailedHalfwayTheNewestPushWins(t *testing.T) {
	c := newFakeCluster(t, "halfway", map[string]values{"one": {"a": "a1", "b": "b1"}, "two": {"a": "a1"}})
	c.edits(alice, "one", values{"a": "a2"})
	c.deliver()
	c.forbidden["two"] = true
	c.pushes(map[string]values{"one": {"a": "a1", "b": "b8"}, "two": {"a": "a8"}})
	c.look()
	require.Equal(t, ApplyFailed, c.answers(c.asked()).Outcome)
	require.Equal(t, values{"a": "a2", "b": "b8"}, c.objects["one"].data)

	delete(c.forbidden, "two")
	c.pushes(map[string]values{"one": {"a": "a9", "b": "b9"}, "two": {"a": "a9"}})
	c.look()
	c.answers(c.asked())
	assert.Equal(t, values{"a": "a2", "b": "b9"}, c.objects["one"].data)
	assert.Equal(t, values{"a": "a9"}, c.objects["two"].data)
	c.settled()
}

// The apply fails on every object, somebody pushes again, and the second apply holds both pushes.
func TestFolderApply_ASecondPushKeepsAFirstOneThatWasNotApplied(t *testing.T) {
	c := newFakeCluster(t, "two-pushes", map[string]values{"one": {"a": "a1"}, "two": {"a": "a1"}})
	c.forbidden["one"] = true
	c.pushes(map[string]values{"one": {"a": "a9"}})
	c.look()
	require.Equal(t, ApplyFailed, c.answers(c.asked()).Outcome)
	delete(c.forbidden, "one")
	c.edits(alice, "two", values{"b": "b2"})
	c.deliver()
	c.publishAny()
	c.pushes(map[string]values{"two": {"a": "a9", "b": "b2"}})
	c.look()
	c.answers(c.asked())
	assert.Equal(t, values{"a": "a9"}, c.objects["one"].data)
	assert.Equal(t, values{"a": "a9", "b": "b2"}, c.objects["two"].data)
	c.settled()
}

// Two people set a field and take it back, and somebody pushes the object away. There is no edit left to keep, so it goes,
// and the commits of the two must not bring its file back.
func TestFolderApply_AFileThatAPushTookAwayStaysAwayWhenTheEditsCancelOut(t *testing.T) {
	edits := func(c *fakeCluster) {
		c.edits(alice, "one", values{"b": "b2"})
		c.edits(alice, "two", values{"b": "b2"})
		c.deliver()
		c.edits(bob, "one", values{"b": ""})
		c.deliver()
	}
	docs := map[string]values{"one": {"a": "a1"}, "two": {"a": "a1"}}
	for name, closes := range map[string]bool{"in open commit windows": false, "in commits that are not pushed": true} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t, fmt.Sprintf("cancel-out-%v", closes), docs)
			holdPushes(c.loop)
			edits(c)
			if closes {
				c.loop.finalizeOpenWindow()
				c.loop.endWake(0)
				require.NotEmpty(t, c.loop.pendingWrites)
			}
			c.pushes(map[string]values{"one": nil})
			c.look()
			c.answersAll()
			require.NotContains(t, c.objects, "one")
			c.settled()
			_, held := c.inGit("one")
			assert.False(t, held)
			assert.Equal(
				t,
				values{"a": "a1", "b": "b2"},
				c.objects["two"].data,
				"the other edit of the same commit stays",
			)
		})
	}
}

// Somebody pushes, and before the worker finds that, a snapshot arrives while an edit waits. Written to Git, the snapshot
// would put the cluster's older value over the push.
func TestFolderApply_ASnapshotIsNotWrittenOverAPushNobodyHasSeen(t *testing.T) {
	t.Run("found by the commit of an edit before it", func(t *testing.T) {
		c := newFakeCluster(t, "snapshot-after-push", map[string]values{"one": {"a": "a1"}, "two": {"a": "a1"}})
		c.edits(alice, "one", values{"a": "a2"})
		c.deliver()
		c.pushes(map[string]values{"two": {"a": "a9"}})
		c.worker.invalidateBase("the commit of the edit fetches")
		c.snapshot()
		c.answersAll()
		assert.Equal(t, values{"a": "a9"}, c.objects["two"].data)
		c.settled()
	})
	t.Run("found by the push of the snapshot", func(t *testing.T) {
		c := newFakeCluster(t, "push-after-snapshot", map[string]values{"one": {"a": "a1"}, "two": {"a": "a1"}})
		holdPushes(c.loop)
		c.edits(alice, "two", values{"b": "b2"})
		c.undelivered = nil // the snapshot is the first to tell of it
		c.snapshot()
		require.NotEmpty(t, c.loop.pendingWrites)
		c.pushes(map[string]values{"two": {"a": "a9"}})
		c.publishAny()
		c.loop.endWake(0)
		c.answersAll()
		assert.Equal(t, values{"a": "a9", "b": "b2"}, c.objects["two"].data)
		require.True(t, c.snapshotAsked, "a fresh one takes the edit to Git")
		c.snapshot()
		c.settled()
	})
}

// A commit waits for its push, and a snapshot finds nothing to add to it. That does not make the edit one that Git has.
func TestFolderApply_ASnapshotWithNothingNewLeavesAnUnpushedEditWaiting(t *testing.T) {
	c := newFakeCluster(t, "snapshot-no-news", map[string]values{"web": {"a": "a1"}})
	holdPushes(c.loop)
	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.loop.finalizeOpenWindow()
	c.loop.endWake(0)
	c.snapshot()
	require.Len(t, c.loop.pendingWrites, 1, "the snapshot changes nothing")
	c.pushes(map[string]values{"web": {"a": "a9"}})
	c.look()
	c.answersAll()
	assert.Equal(t, values{"a": "a2"}, c.objects["web"].data)
	c.settled()
}

// The answer is there before the watch has delivered what the apply wrote, and somebody has pushed again. The answer says
// what the first push made of the object, so the worker does not take its value for an edit, and has to wait for nothing.
func TestFolderApply_TheNextApplyDoesNotWaitForTheEventsOfTheLastOne(t *testing.T) {
	c := newFakeCluster(t, "events-late", map[string]values{"web": {"a": "a1"}})
	c.pushes(map[string]values{"web": {"a": "a8"}})
	c.look()
	req := c.asked()
	res := c.applies(req)
	req.Report(res)
	c.loop.endWake(0)
	c.pushes(map[string]values{"web": {"a": "a9"}})
	c.look()
	c.applies(c.asked())
	assert.Equal(t, "a9", c.objects["web"].data["a"])
}

// An apply writes one object and fails on the next. Reverting the push is what people do then, and it has to reach the
// object that was written: the files are as they were before the push, and the cluster is not.
func TestFolderApply_ARevertAfterAnApplyThatFailedHalfwayReachesTheCluster(t *testing.T) {
	start := map[string]values{"app": {"a": "a1", "b": "b1"}, "old": {"a": "a1"}, "web": {"a": "a1"}}
	for name, tc := range map[string]struct {
		push   map[string]values
		revert map[string]values
		edit   values
		want   values
	}{
		"of a changed field": {push: map[string]values{"app": {"a": "a9", "b": "b1"}},
			revert: map[string]values{"app": start["app"]}, want: start["app"]},
		"of an added field": {push: map[string]values{"app": {"a": "a1", "b": "b1", "c": "c9"}},
			revert: map[string]values{"app": start["app"]}, want: start["app"]},
		"of a removed field": {push: map[string]values{"app": {"a": "a1"}},
			revert: map[string]values{"app": start["app"]}, want: start["app"]},
		"of a new object": {push: map[string]values{"add": {"a": "a9"}}, revert: map[string]values{"add": nil}},
		"beside an edit": {push: map[string]values{"app": {"a": "a9", "b": "b1"}}, edit: values{"b": "b2"},
			revert: map[string]values{"app": start["app"]}, want: values{"a": "a1", "b": "b2"}},
		"of a field that was edited since": {push: map[string]values{"app": {"a": "a9", "b": "b1"}}, edit: values{"a": "a2"},
			revert: map[string]values{"app": start["app"]}, want: values{"a": "a2", "b": "b1"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t, "revert-halfway", start)
			tc.push["web"], tc.revert["web"] = values{"a": "a9"}, start["web"]
			c.pushes(tc.push)
			c.look()
			c.forbidden["web"] = true
			require.Equal(t, ApplyFailed, c.answers(c.asked()).Outcome)
			delete(c.forbidden, "web")
			if tc.edit != nil {
				c.edits(alice, "app", tc.edit)
				c.deliver()
			}
			c.pushes(tc.revert)
			c.look()
			c.answersAll()
			c.settled()
			c.answersAll()
			for object := range tc.revert {
				if object == "web" {
					continue
				}
				if tc.want == nil {
					assert.Nil(t, c.objects[object], "the object of the reverted push is gone")
					continue
				}
				require.NotNil(t, c.objects[object])
				assert.Equal(t, tc.want, c.objects[object].data)
			}
			c.settled()
		})
	}
}

// The commit of an edit reaches Git beside a push that cannot be applied, and somebody reverts that commit. The edit is
// in Git by then, so the revert takes it out of the cluster.
func TestFolderApply_ARevertOfAnEditBesideAPushThatIsNotAppliedReachesTheCluster(t *testing.T) {
	c := newFakeCluster(t, "revert-edit", map[string]values{"app": {"a": "a1"}, "web": {"a": "a1"}})
	c.pushes(map[string]values{"web": {"a": "a9"}})
	c.look()
	c.forbidden["web"] = true
	c.answers(c.asked())
	c.edits(alice, "app", values{"a": "a2"})
	c.deliver()
	c.publishAny()
	git, _ := c.inGit("app")
	require.Equal(t, values{"a": "a2"}, git)

	delete(c.forbidden, "web")
	c.pushes(map[string]values{"app": {"a": "a1"}})
	c.look()
	c.answersAll()
	assert.Equal(t, values{"a": "a1"}, c.objects["app"].data)
	c.settled()
}

// Alice and Bob both edit an object while an apply runs, and the watch starts again before the answer is in. The snapshot
// holds both edits, and the events say whose each is. That is so as well after applies that failed for longer than
// snapshotHoldLimit.
func TestFolderApply_ASnapshotDuringAnApplyDoesNotPutOnePersonsEditInAnothersCommit(t *testing.T) {
	for name, tt := range map[string]struct{ lost, waited bool }{
		"both events came":                      {},
		"Bob's event was lost with the watch":   {lost: true},
		"after the limit, both events came":     {waited: true},
		"after the limit, Bob's event was lost": {lost: true, waited: true},
	} {
		lost := tt.lost
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t, "two-authors", map[string]values{"web": {"a": "a1", "b": "b1"}, "app": {"a": "a1"}})
			c.pushes(map[string]values{"app": {"a": "a9"}})
			c.look()
			req := c.asked()
			res := c.applies(req)
			c.edits(alice, "web", values{"a": "a2", "b": "b1"})
			c.deliver()
			c.edits(bob, "web", values{"b": "b2"})
			if !lost {
				c.deliver()
			}
			if tt.waited {
				key := itypes.NewResourceReference(echoTarget, "default").String()
				c.loop.snapshotHeldSince = map[string]time.Time{key: time.Now().Add(-snapshotHoldLimit)}
			}
			c.snapshot()
			req.Report(res)
			c.loop.endWake(0)
			c.publishAny()
			if c.snapshotAsked {
				c.snapshot()
			}
			c.settled()
			history := slices.CompactFunc(c.history("web"), maps.Equal)
			assert.Equal(t, []values{{"a": "a1", "b": "b1"}, {"a": "a2", "b": "b1"}, {"a": "a2", "b": "b2"}}, history)
			authors := c.gitLog(2)
			assert.Contains(t, authors[1], alice)
			if !lost {
				assert.Contains(t, authors[0], bob)
			} else {
				assert.NotContains(t, authors[0], alice)
			}
		})
	}
}

// The deletion of an object, and the object that somebody made under its name since, are both seen only after an apply.
func TestFolderApply_AHeldDeletionIsNotOfTheObjectMadeSince(t *testing.T) {
	c := newFakeCluster(t, "held-deletion", map[string]values{"web": {"a": "a1"}, "app": {"a": "a1"}})
	c.pushes(map[string]values{"app": {"a": "a9"}})
	c.look()
	req := c.asked()
	res := c.applies(req)
	c.deletes(alice, "web")
	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.snapshot()
	req.Report(res)
	c.loop.endWake(0)
	c.settled()
	git, _ := c.inGit("web")
	assert.Equal(t, values{"a": "a2"}, git)
}

// An event that never comes does not hold the next apply for ever.
func TestReportedWrites_AwaitsAnEventForALimitedTime(t *testing.T) {
	now := time.Now()
	r := &reportedWrites{awaitUntil: now.Add(time.Second), awaited: map[string]string{"u1": "7"}}
	r.add(
		AppliedWrites{Written: []protocol.Write{{UID: "u1", Version: "6"}}},
	) // of an apply before, lost with its watch
	r.add(AppliedWrites{Written: []protocol.Write{{UID: "u1", Version: "7"}, {UID: "not-followed", Version: "8"}}})
	assert.True(t, r.awaits(now))
	assert.False(t, r.awaits(now.Add(time.Second)))
	require.True(t, r.wrote(Event{UID: "u1", ResourceVersion: "7"}))
	assert.False(t, r.awaits(now))
}

// Somebody makes an object through the API, and somebody else pushes a file of it.
func TestFolderApply_AnObjectThatIsMadeAndPushedAtOnceKeepsBoth(t *testing.T) {
	for name, seen := range map[string]bool{"the worker saw it": true, "its event comes later": false} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t, "made-twice", map[string]values{"web": {"a": "a1"}})
			c.pushes(map[string]values{"new": {"a": "a9", "b": "b9"}})
			c.edits(alice, "new", values{"a": "a2", "c": "c2"})
			if seen {
				c.deliver()
			}
			c.look()
			c.answersAll()
			assert.Equal(t, values{"a": "a2", "b": "b9", "c": "c2"}, c.objects["new"].data)
			c.settled()
		})
	}
}

// An edit that is deleted, or made again, stays so when somebody pushes to the object, and the push is counted.
func TestFolderApply_APushToADeletedObjectLeavesItDeleted(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	c := newFakeCluster(t, "deleted", map[string]values{"web": {"a": "a1"}, "again": {"a": "a1"}})
	c.pushes(map[string]values{"web": {"a": "a9"}, "again": {"a": "a9"}})
	c.deletes(alice, "web")
	c.deletes(alice, "again")
	c.edits(bob, "again", values{"c": "c3"})
	c.look()
	c.deliver()
	c.answersAll()
	assert.NotContains(t, c.objects, "web")
	assert.Equal(t, values{"c": "c3"}, c.objects["again"].data)
	c.settled()
	_, held := c.inGit("web")
	assert.False(t, held)
	dropped, _ := telemetry.CollectInt64Sum(
		reader,
		"gitopsreverser_apply_push_dropped_total",
		map[string]string{"what": "object"},
	)
	assert.Equal(t, int64(2), dropped)
}

// An object that was made through the API gets the applier's mark once it is in Git, and is deleted with its file.
func TestFolderApply_AnObjectMadeThroughTheAPIIsMarkedAndLeavesWithItsFile(t *testing.T) {
	c := newFakeCluster(t, "adopt", map[string]values{"web": {"a": "a1"}})
	c.edits(alice, "new", values{"a": "a1"})
	c.deliver()
	assert.Empty(t, c.requester.taken(), "it is not in Git yet, so no apply would hold it")
	c.publishAny()
	c.loop.endWake(0)
	req := c.asked()
	assert.Empty(t, req.Files.Before)
	assert.NotNil(t, req.Files.Before, "nobody pushed, which is not the same as not saying so")
	c.edits(bob, "web", values{"a": "a2"})
	c.answers(req)
	assert.True(t, c.objects["new"].marked)
	assert.Equal(t, "a2", c.objects["web"].data["a"])
	c.settled()
	c.pushes(map[string]values{"new": nil})
	c.look()
	c.answers(c.asked())
	assert.NotContains(t, c.objects, "new")
}

// The first apply of a worker knows no commit that was applied. It says that every file is new, so the folder is
// written and an edit since the snapshot stays.
func TestFolderApply_TheFirstApplyKeepsAnEditSinceTheSnapshot(t *testing.T) {
	c := newFakeCluster(t, "first-apply", map[string]values{"web": {"a": "a1", "b": "b1"}})
	c.echoApplier().reports.applied = nil
	c.pushes(map[string]values{"web": {"a": "a1", "b": "b1"}, "more": {"a": "a1"}})
	c.edits(alice, "web", values{"a": "a2"})
	c.look()
	req := c.asked()
	assert.Len(t, req.Files.Before, 2)
	c.answers(req)
	assert.Equal(t, values{"a": "a2", "b": "b1"}, c.objects["web"].data)
	assert.Contains(t, c.objects, "more")
	c.settled()
}

// A new process sees that the applier applied the tip while the initial snapshot still holds the applier. The next
// push is compared with that tip, so a field it takes out leaves the cluster.
func TestFolderApply_TheFirstPushAfterARestartTakesAFieldOut(t *testing.T) {
	c := newFakeCluster(t, "restart", map[string]values{"web": {"a": "a1", "b": "b1"}})
	c.echoApplier().reports.applied = nil
	settled := false
	c.worker.initialSnapshots = func(itypes.ResourceReference) bool { return settled }
	c.echoApplier().converge = true
	c.loop.endWake(0)
	require.Empty(t, c.requester.taken(), "the applier applied the tip already")
	settled = true
	c.loop.endWake(0)
	require.Empty(t, c.requester.taken())

	c.pushes(map[string]values{"web": {"a": "a1"}})
	c.look()
	c.answers(c.asked())
	assert.Equal(t, values{"a": "a1"}, c.objects["web"].data, "the push took b out")
	c.settled()
}

// The snapshot of a new process finds an edit made while it was down, and its commit moves the tip before the barrier
// lets go. That commit is applied, and the next push is compared with it.
func TestFolderApply_TheFirstPushAfterARestartWithAnEditMadeWhileDownTakesAFieldOut(t *testing.T) {
	c := newFakeCluster(t, "restart-edit", map[string]values{"web": {"a": "a1", "b": "b1"}})
	c.echoApplier().reports.applied = nil
	settled := false
	c.worker.initialSnapshots = func(itypes.ResourceReference) bool { return settled }
	c.echoApplier().converge = true
	c.loop.endWake(0)
	c.edits(alice, "web", values{"a": "a2"})
	c.snapshot()
	settled = true
	c.publishAny()
	c.loop.endWake(0)
	git, _ := c.inGit("web")
	require.Equal(t, values{"a": "a2", "b": "b1"}, git, "the snapshot has the edit")
	c.answers(c.asked())

	c.pushes(map[string]values{"web": {"a": "a2"}})
	c.look()
	c.answers(c.asked())
	assert.Equal(t, values{"a": "a2"}, c.objects["web"].data, "the push took b out, and the edit stays")
	c.settled()
}

// The FolderApplier puts its objects in another namespace. Nothing that a push changed says so, and the edits are
// pushed first.
func TestFolderApply_AfterANewTargetNamespaceTheWholeFolderIsWritten(t *testing.T) {
	c := newFakeCluster(t, "moves", map[string]values{"web": {"a": "a1"}})
	c.echoApplier().reports.applied.folder.targetNamespace = "shop-old"
	c.edits(alice, "web", values{"b": "b2"})
	c.deliver()
	c.pushes(map[string]values{"web": {"a": "a9"}})
	c.look()
	req := c.asked()
	require.NoError(t, req.Files.Err)
	assert.Nil(t, req.Files.Before)
	git, _ := c.inGit("web")
	assert.Equal(t, values{"a": "a9", "b": "b2"}, git, "the edit is in what is written")
	c.answers(req)
	c.settled()
}

// What the request says of an object: the whole version the cluster has, with the edit that waits set back.
func TestFolderApply_KnownIsTheWholeVersionThatGitHadToo(t *testing.T) {
	c := newFakeCluster(
		t,
		"known",
		map[string]values{"web": {"a": "a1", "b": "b1"}, "idle": {"a": "a1"}, "gone": {"a": "a1"}},
	)
	c.edits(alice, "web", values{"a": "a2", "c": "c2"})
	c.deletes(alice, "gone")
	c.deliver()
	c.pushes(map[string]values{"web": {"a": "a1", "b": "b9"}, "file": {"a": "a1"}})
	c.look()
	req := c.asked()
	c.applies(req)

	web := objectOf(c.last.known["web"])
	data, _, _ := unstructured.NestedStringMap(web.Object, "data")
	assert.Equal(t, map[string]string{"a": "a1", "b": "b1"}, data)
	assert.Equal(t, "uid-web", string(web.GetUID()))
	assert.NotEmpty(t, web.GetCreationTimestamp(), "also what Git never holds")
	assert.NotEmpty(t, web.GetAnnotations()[protocol.OwnerAnnotation])
	assert.Empty(t, web.GetResourceVersion(), "the cluster was never at it")
	assert.NotEmpty(t, objectOf(c.last.known["idle"]).GetResourceVersion())
	assert.Equal(t, "uid-gone", string(objectOf(c.last.known["gone"]).GetUID()))
	assert.JSONEq(t, `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"namespace":"default","name":"file"}}`,
		string(c.last.known["file"]), "nobody saw it in the cluster")
}

// An annotation that Git never holds changes. That is no edit and gets no commit, and the next request has it.
func TestFolderApply_AChangeOfWhatGitNeverHoldsIsKnownAndIsNoEdit(t *testing.T) {
	c := newFakeCluster(t, "version-only", map[string]values{"web": {"a": "a1"}})
	event := c.event("web", alice)
	event.VersionOnly, event.Whole = true, []byte(`{"apiVersion":"v1","kind":"ConfigMap","immutable":false,
		"metadata":{"name":"web","namespace":"default","uid":"uid-web","resourceVersion":"77"},"data":{"a":"a1"}}`)
	c.writeWindow(event)
	assert.False(t, c.loop.windows.anyOpen())
	c.pushes(map[string]values{"web": {"a": "a9"}})
	c.look()
	c.applies(c.asked())
	assert.Contains(t, string(c.last.known["web"]), `"immutable":false`)
}

// GitOps Reverser does not follow everything in a folder. Those objects are left out of the request, so they are written
// as Git has them.
func TestFolderApply_AnObjectThatIsNotFollowedIsNotNamed(t *testing.T) {
	c := newFakeCluster(t, "not-followed", map[string]values{"web": {"a": "a1"}})
	c.worker.followedCollections = func(itypes.ResourceReference) []itypes.CollectionKey {
		return []itypes.CollectionKey{{Resource: "configmaps", Namespace: "default", LabelSelector: "app=web"}}
	}
	c.pushes(map[string]values{"new": {"a": "a1"}})
	c.look()
	c.applies(c.asked())
	assert.NotContains(t, c.last.known, "new", "nobody can tell whether the selector picks it")
	assert.Contains(t, c.last.known, "web")
}

// An encrypted file cannot be merged here. After the apply, the edit's commit writes the last version, with the push in
// it.
func TestFolderApply_AnEditOfASecretIsWrittenAsTheApplyLeftIt(t *testing.T) {
	for name, decided := range map[string]bool{"in an open window": false, "in a write that waits": true} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t, "secret", map[string]values{"web": {"a": "a1", "b": "b1"}})
			policy, err := itypes.ParseSensitiveResourcePolicy("configmaps")
			require.NoError(t, err)
			c.worker.contentWriter.sensitiveResources = policy
			for _, o := range c.loop.followed {
				o.live.object = nil // as it is kept of an encrypted one
			}
			c.edits(alice, "web", values{"a": "a2"})
			c.deliver()
			c.pushes(map[string]values{"web": {"a": "a1", "b": "b9"}})
			c.look()
			req := c.asked()
			c.writes("web", values{"a": "a2", "b": "b9"})
			version := c.objects["web"].version
			res := ApplyResult{ID: req.ID, Outcome: ApplySucceeded, Wrote: AppliedWrites{
				Written: []protocol.Write{{Object: refOfFake("web"), UID: "uid-web", Version: version}},
				Agreed:  []protocol.Agreed{{Object: refOfFake("web"), UID: "uid-web", Version: version}},
			}}
			c.deliver()
			var known []string
			for _, raw := range req.Files.Known {
				known = append(known, string(raw))
			}
			assert.Equal(
				t,
				[]string{`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"web","namespace":"default",` +
					`"uid":"uid-web"}}`},
				known,
				"no value of it",
			)
			c.loop.hold = &applyHold{
				out:   map[uint64]bool{99: true},
				until: time.Now().Add(time.Hour),
			} // look before it goes
			if decided {
				c.loop.finalizeOpenWindowWithReason(windowFinalizeReasonUnspecified)
			}
			c.loop.takeAnswer(c.echoApplier(), res)

			waiting := c.loop.waitingEvents()
			require.Len(t, waiting, 1)
			data, _, _ := unstructured.NestedStringMap(waiting[0].Object.Object, "data")
			assert.Equal(t, map[string]string{"a": "a2", "b": "b9"}, data)
			assert.Equal(t, alice, waiting[0].UserInfo.Username)
		})
	}
}

// A GitTarget names its claim long after its snapshots: the worker kept nothing of its objects until then, and asks for
// a fresh snapshot before it asks for an apply.
func TestFolderApply_AGitTargetThatNamesItsClaimLaterGetsAFreshSnapshotFirst(t *testing.T) {
	c := newFakeCluster(t, "claims-later", map[string]values{"web": {"a": "a1"}})
	var asked []itypes.ResourceReference
	c.worker.resyncRecheck = func(target itypes.ResourceReference) { asked = append(asked, target) }
	c.worker.initialSnapshots = func(itypes.ResourceReference) bool { return true }
	c.loop.followed, c.loop.baselines = nil, nil
	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.pushes(map[string]values{"more": {"a": "a1"}})
	c.look()
	assert.Empty(t, c.requester.taken())
	assert.Equal(t, []itypes.ResourceReference{itypes.NewResourceReference(echoTarget, "default")}, asked)
	assert.Contains(t, c.echoApplier().held, "since it named its applier claim")

	c.snapshot()
	c.publishAny()
	c.loop.endWake(0)
	c.answers(c.asked())
	c.settled()
	assert.Len(t, asked, 1)
}

// Two commits of one object: the second holds what the second person changed, also with a push applied between them.
func TestFolderApply_EachCommitHoldsWhatItsAuthorChanged(t *testing.T) {
	c := newFakeCluster(t, "two-authors", map[string]values{"web": {"a": "a1", "b": "b1", "c": "c1"}})
	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.pushes(map[string]values{"web": {"a": "a1", "b": "b1", "c": "c9"}})
	c.look()
	req := c.asked()
	c.between = func() { c.between = nil }
	c.edits(bob, "web", values{"b": "b2"})
	c.answers(req)
	c.settled()
	assert.Equal(t, []values{{"a": "a1", "b": "b1", "c": "c1"}, {"a": "a1", "b": "b1", "c": "c9"},
		{"a": "a2", "b": "b1", "c": "c9"}, {"a": "a2", "b": "b2", "c": "c9"}}, c.history("web"))
	log := c.gitLog(2)
	assert.Contains(t, log[0], bob)
	assert.Contains(t, log[1], alice)
}

// An edit that is taken back before its commit changes nothing, and gets none.
func TestFolderApply_AnEditThatIsSetBackGetsNoCommit(t *testing.T) {
	c := newFakeCluster(t, "set-back", map[string]values{"web": {"a": "a1"}})
	before := gitIn(t, c.repoDir, "rev-parse", "main")
	c.edits(alice, "web", values{"a": "a2"})
	c.edits(alice, "web", values{"a": "a1"})
	c.deliver()
	c.settled()
	assert.Equal(t, before, gitIn(t, c.repoDir, "rev-parse", "main"))
}

// Flux applies another folder of the branch: folder-apply goes first, then the edits are pushed, and Flux applies that.
func TestFolderApply_OnABranchWithFluxItGoesFirst(t *testing.T) {
	c := newFakeCluster(t, "with-flux", map[string]values{"web": {"a": "a1", "b": "b1"}})
	createGitTargetWithPruneMode(t, c.worker, secondFolder, secondFolder, configv1alpha3.PruneOnEvent)
	var target configv1alpha3.GitTarget
	require.NoError(t, c.worker.Client.Get(c.worker.ctx, keyOf(secondFolder), &target))
	target.Spec.ApplierClaimRef = testApplier(secondFolder)
	require.NoError(t, c.worker.Client.Update(c.worker.ctx, &target))
	createTestClaim(t, c.worker.Client, &target)
	var claim configv1alpha3.FluxClaim
	require.NoError(t, c.worker.Client.Get(c.worker.ctx, keyOf(secondFolder), &claim))
	c.worker.observed.Observe(&claim, "", secondFolder, DefaultApplierWriters(configv1alpha3.ApplierKindKustomization))
	c.pullOutside()
	c.commitOutside(secondFolder+"/cm.yaml", dataDocument("flux", values{"a": "a1"}), "outside: Flux's folder")
	gitIn(t, c.clone, "push", "--quiet", "origin", "HEAD:main")
	c.look()
	for _, req := range c.requester.taken() {
		if req.Applier.Kind == configv1alpha3.ApplierKindFolderApplier {
			c.answers(req)
		} else {
			report(req, ApplySucceeded)
			c.loop.endWake(0)
		}
	}
	for _, req := range c.requester.taken() {
		report(req, ApplySucceeded)
		c.loop.endWake(0)
	}

	c.edits(alice, "web", values{"a": "a2"})
	c.deliver()
	c.pushes(map[string]values{"web": {"a": "a1", "b": "b9"}})
	c.pullOutside()
	c.commitOutside(secondFolder+"/cm.yaml", dataDocument("flux", values{"a": "a9"}), "outside: both folders")
	gitIn(t, c.clone, "push", "--quiet", "origin", "HEAD:main")
	c.look()

	first := c.asked()
	assert.Equal(t, configv1alpha3.ApplierKindFolderApplier, first.Applier.Kind)
	c.answers(first)
	second := c.asked()
	assert.Equal(t, configv1alpha3.ApplierKindKustomization, second.Applier.Kind)
	git, _ := c.inGit("web")
	assert.Equal(t, values{"a": "a2", "b": "b9"}, git, "the edit is pushed before Flux is asked")
	assert.Equal(t, gitIn(t, c.repoDir, "rev-parse", "main"), second.Commit)
}

// GitOps Reverser refuses an edit, and the GitTarget asks to put such an edit back. Nobody else's edit goes with it.
func TestFolderApply_ReapplyNamesOnlyTheRefusedObject(t *testing.T) {
	c := newFakeCluster(t, "reapply", map[string]values{"web": {"a": "a1"}, "idle": {"a": "a1"}, "busy": {"a": "a1"}})
	c.edits(alice, "web", values{"a": "refused"})
	c.deliver()
	// Its write was refused, so the window is gone and the edit is not in Git.
	c.loop.windows = commitWindows{}
	c.edits(bob, "busy", values{"a": "a2"})
	c.deliver()
	refs := c.loop.refusedObjects(newRefusalKey(itypes.NewResourceReference(echoTarget, "default"),
		itypes.CollectionKey{Resource: "configmaps", Namespace: "default"}))
	assert.Equal(t, []protocol.ObjectRef{refOfFake("web")}, refs)

	var target configv1alpha3.GitTarget
	require.NoError(t, c.worker.Client.Get(c.worker.ctx, keyOf(echoTarget), &target))
	target.Spec.OnRefusal = configv1alpha3.RefusalActionReapply
	require.NoError(t, c.worker.Client.Update(c.worker.ctx, &target))
	c.loop.followRecordedOperations()
	c.loop.addUnsentRefusal(newRefusalKey(itypes.NewResourceReference(echoTarget, "default"),
		itypes.CollectionKey{Resource: "configmaps", Namespace: "default"}), unsentRefusal{uid: target.UID}, "seen")
	c.loop.endWake(0)
	c.loop.endWake(0)
	req := c.asked()
	assert.Equal(t, configv1alpha3.ApplyReasonRefusal, req.Reason)
	assert.Equal(t, []protocol.ObjectRef{refOfFake("web")}, req.Files.Reapply)
	c.answers(req)
	assert.Equal(t, "a1", c.objects["web"].data["a"])
	assert.Equal(t, "a2", c.objects["busy"].data["a"])
	c.settled()
}

// A push breaks the folder, and the next push mends it. Somebody takes a key away while it is broken, which waits, since
// the folder cannot be read; somebody else takes another one away right after the mending push. Both stay taken away,
// in the cluster and in Git: what the mending push changed is told from the commit that was applied last, which built,
// and not from the broken one.
func TestFolderApply_APushThatMendsABrokenFolderKeepsEveryEdit(t *testing.T) {
	if testing.Short() {
		t.Skip("it starts an API server")
	}
	c := newFakeClusterOn(t, "mends", map[string]values{"web": {"a": "a1", "b": "b1", "c": "c1", "d": "auto"}}, true,
		newRealCluster(t))
	c.remote.push(map[string]*string{echoFile("broken"): new("kind: [\n")}, "outside: a file that does not build")
	c.look()
	broken := c.answers(c.asked())
	require.Equal(t, ApplyFailed, broken.Outcome)
	require.Equal(t, string(protocol.CauseBuildFailed), broken.Cause, broken.Err)

	c.edits(alice, "web", values{"b": ""})
	c.deliver()
	c.publishAny()
	c.loop.endWake(0)
	c.requester.taken()

	c.remote.push(map[string]*string{echoFile("broken"): nil, echoFile("web"): new(dataDocument("web",
		values{"a": "a9", "c": "c1", "d": "auto"}))}, "outside: the fix, which changes a")
	c.edits(bob, "web", values{"c": ""})
	c.deliver()
	c.look()
	c.answersAll()

	assert.Equal(t, values{"a": "a9", "d": "auto"}, c.objects["web"].data)
	c.settled()
	git, _ := c.inGit("web")
	assert.Equal(t, values{"a": "a9", "d": "auto"}, git)
}

// folder-apply cannot build the folder of the commit that was applied last: its key is gone, say. It writes nothing,
// the edit that waits is pushed, and then the whole folder is written, with the edit in it. Once that succeeds, the
// next push is told from it again.
func TestFolderApply_WhenTheFolderAppliedLastNoLongerBuildsTheEditGoesFirst(t *testing.T) {
	c := newFakeCluster(t, "before-not-built", map[string]values{"web": {"a": "a1", "b": "b1"}})
	c.pushes(map[string]values{"web": {"a": "a9", "b": "b1"}})
	c.edits(alice, "web", values{"b": "b2"})
	c.deliver()
	c.look()
	req := c.asked()
	require.NotNil(t, req.Files.Before)
	req.Report(ApplyResult{ID: req.ID, Outcome: ApplyFailed, Cause: string(protocol.CauseBeforeNotBuilt),
		Err: errors.New("the folder builds, and not as it was before the push")})
	c.loop.endWake(0)
	assert.Equal(t, values{"a": "a1", "b": "b2"}, c.objects["web"].data, "nothing was written")

	whole := c.retries()
	require.NoError(t, whole.Files.Err)
	assert.Nil(t, whole.Files.Before, "the whole folder")
	git, _ := c.inGit("web")
	assert.Equal(t, values{"a": "a9", "b": "b2"}, git, "the edit is in what is written")
	c.answers(whole)
	assert.Equal(t, values{"a": "a9", "b": "b2"}, c.objects["web"].data)
	c.settled()

	c.pushes(map[string]values{"web": {"a": "a10", "b": "b2"}})
	c.look()
	assert.NotNil(t, c.asked().Files.Before, "the commit applied last says what a push changed again")
}
