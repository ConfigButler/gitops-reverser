// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// An edit and a push that do not fit together (merged_objects.go): the API server refuses the merged object, and Git goes
// back to the version the cluster runs. limits is the example: min may not be above max.

func limits(lowest, highest string) string {
	return "apiVersion: shop.example.com/v1\nkind: Order\nmetadata:\n  name: limits\n  namespace: default\nspec:\n" +
		"  min: " + lowest + "\n  max: " + highest + "\n"
}

const limitsFile = "limits.yaml"

// refusedLimits is what the applier says of the merged object.
func refusedLimits() RefusedObject {
	return RefusedObject{
		Group:     "shop.example.com",
		Kind:      "Order",
		Namespace: "default",
		Name:      "limits",
		Reason:    "min is above max",
	}
}

// mergedLimits is a folder where somebody pushed min 5, and Alice set max 3 before that was applied. Git holds both, and
// the apply of them is running.
func mergedLimits(t *testing.T, slug string) (*mergeFixture, ApplyRequest) {
	t.Helper()
	f := newMergeFixture(t, slug, map[string]string{
		limitsFile: limits("1", "10"), settingsFile: settings("a1", "b1"),
	})
	f.push(limitsFile, "min: 1", "min: 5")
	f.edits(f.live(alice, limits("1", "3")))
	require.Equal(t, limits("5", "3"), f.file(limitsFile), "both changes are in Git")
	require.Equal(t, int64(1), f.merged(mergedWritten))
	return f, f.nextOfPush()
}

func TestMergedObject_ThatTheAPIServerRefusesGoesBackToTheClustersVersion(t *testing.T) {
	f, req := mergedLimits(t, "fallback")
	lines := f.logged.matching("Wrote an edit beside other values")
	require.Len(t, lines, 1, "said when it is written")
	assert.Contains(t, lines[0], `"keptFromGit"=["spec.min"]`)
	assert.Contains(t, lines[0], `"author"="alice@example.com"`)

	f.refuses(req, refusedLimits())

	assert.Equal(t, limits("1", "3"), f.file(limitsFile), "what the cluster runs: alice's edit, without the push")
	assert.Equal(t, settings("a1", "b1"), f.file(settingsFile), "nothing else changes")
	commits := f.commitsOf(limitsFile)
	require.Len(t, commits, 3)
	assert.Equal(t, fileCommit{author: alice, removed: []string{"max: 10"}, added: []string{"max: 3"}}, commits[1])
	assert.Equal(t, []string{"min: 5"}, commits[2].removed)
	assert.Equal(t, []string{"min: 1"}, commits[2].added)
	assert.NotEqual(t, alice, commits[2].author, "nobody wrote this one but GitOps Reverser")
	message := gitIn(t, f.repoDir, "log", "-1", "--format=%B", "main")
	assert.Contains(t, message, "Put back shop.example.com/v1/orders/limits to the version in the cluster")
	assert.Contains(t, message, "spec.min", "the commit says what was dropped")

	assert.Equal(t, int64(1), f.merged(mergedFellBack))
	assert.Zero(t, f.merged(mergedApplied))
	lines = f.logged.matching("putting it back to the version the cluster runs")
	require.Len(t, lines, 1)
	for _, want := range []string{
		`"object"="shop.example.com/v1/orders/limits"`, `"droppedFromGit"=["spec.min"]`, `"reason"="min is above max"`,
		`"gitTarget"="default/team-a"`,
	} {
		assert.Contains(t, lines[0], want)
	}
	f.assertNothingHeld()

	// The next apply is of the commit that holds the cluster's version, and it is not merged any more.
	next := f.nextApply()
	assert.Equal(t, gitIn(t, f.repoDir, "rev-parse", "main"), next.Commit)
	endApply(f.echoFixture, next)
	assert.Equal(t, int64(1), f.merged(mergedFellBack))
	assert.Zero(t, f.merged(mergedApplied))
	assert.Empty(t, f.loop.mergedObjects)
}

func TestMergedObject_ThatFitsIsCountedAsApplied(t *testing.T) {
	f, req := mergedLimits(t, "merged-applied")
	endApply(f.echoFixture, req)
	f.publishAny()
	assert.Equal(t, limits("5", "3"), f.file(limitsFile))
	assert.Equal(t, int64(1), f.merged(mergedApplied))
	assert.Zero(t, f.merged(mergedFellBack))
	assert.Empty(t, f.loop.mergedObjects)
}

// An apply can fail for a reason that has nothing to do with the merge. The push to the merged object is a good one, and
// stays.
func TestMergedObject_StaysWhenTheApplyFailsOverSomethingElse(t *testing.T) {
	for name, refused := range map[string][]RefusedObject{
		"another object is refused": {{Kind: "ConfigMap", Namespace: "default", Name: "settings"}},
		"another kind of the name":  {{Kind: "ConfigMap", Namespace: "default", Name: "limits"}},
		"another namespace":         {{Kind: "Order", Namespace: "elsewhere", Name: "limits"}},
		"no object is named":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			f, req := mergedLimits(t, "merged-other-failure")
			f.refuses(req, refused...)
			assert.Equal(t, limits("5", "3"), f.file(limitsFile))
			assert.Zero(t, f.merged(mergedFellBack))

			// The apply after it says whether the two fit.
			f.refuses(f.nextApply(), refusedLimits())
			assert.Equal(t, limits("1", "3"), f.file(limitsFile))
		})
	}
}

// What Git held can differ from the cluster in no more than the order of a list, or in the spelling of a text that would
// be the same as a quantity. The cluster ran neither, so the object is a merged one.
func TestMergedObject_ThatDiffersInOrderOrInTextAlone(t *testing.T) {
	const orderFile = "order.yaml"
	lines := func(first, second, code, note string) string {
		return "apiVersion: shop.example.com/v1\nkind: Order\nmetadata:\n  name: order\n  namespace: default\nspec:\n" +
			"  lines:\n    - sku: " + first + "\n    - sku: " + second + "\n  code: " + code + "\n  note: " + note + "\n"
	}
	for name, tc := range map[string]struct{ old, pushed, git, kept string }{
		"order": {
			old: "    - sku: a\n    - sku: b\n", pushed: "    - sku: b\n    - sku: a\n",
			git: lines("b", "a", `"1"`, "n2"), kept: "spec.lines (order)",
		},
		"text": {
			old: `code: "1"`, pushed: "code: 1000m",
			git: lines("a", "b", "1000m", "n2"), kept: "spec.code",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMergeFixture(t, "merged-"+name, map[string]string{orderFile: lines("a", "b", `"1"`, "n1")})
			f.push(orderFile, tc.old, tc.pushed)
			f.edits(f.live(alice, lines("a", "b", `"1"`, "n2")))
			require.Equal(t, tc.git, f.file(orderFile), "the push and the edit")
			said := f.logged.matching("Wrote an edit beside other values")
			require.Len(t, said, 1)
			assert.Contains(t, said[0], `"keptFromGit"=["`+tc.kept+`"]`)
			assert.Equal(t, int64(1), f.merged(mergedWritten))

			f.refuses(f.nextOfPush(), RefusedObject{
				Group: "shop.example.com", Kind: "Order", Namespace: "default", Name: "order", Reason: "no",
			})
			assert.Equal(t, lines("a", "b", `"1"`, "n2"), f.file(orderFile), "what the cluster runs")
			assert.Contains(t, gitIn(t, f.repoDir, "log", "-1", "--format=%B", "main"), tc.kept)
			assert.Equal(t, int64(1), f.merged(mergedFellBack))
		})
	}
}

// An object nobody edited is not merged. A bad push to it fails its applies, as before, until somebody corrects it.
func TestMergedObject_ABadPushAloneIsNotPutBack(t *testing.T) {
	f := newMergeFixture(t, "bad-push-alone", map[string]string{limitsFile: limits("1", "10")})
	f.push(limitsFile, "min: 1", "min: 50")
	f.look()
	f.refuses(f.nextOfPush(), refusedLimits())
	assert.Equal(t, limits("50", "10"), f.file(limitsFile))
	assert.Zero(t, f.merged(mergedFellBack))
}

// Bob edits the object while the apply runs that is about to be refused. His edit has a commit of his own, and only then
// is the object put back.
func TestMergedObject_AnEditMadeMeanwhileKeepsItsOwnCommit(t *testing.T) {
	f, req := mergedLimits(t, "fallback-and-edit")
	f.writeWindow(f.live(bob, limits("1", "4")))
	f.refuses(req, refusedLimits())

	assert.Equal(t, limits("1", "4"), f.file(limitsFile))
	commits := f.commitsOf(limitsFile)
	require.Len(t, commits, 4)
	assert.Equal(t, fileCommit{author: bob, removed: []string{"max: 3"}, added: []string{"max: 4"}}, commits[2])
	assert.Equal(t, []string{"min: 5"}, commits[3].removed)
}

// Somebody saw the failure and pushed a correction. That commit is applied first, and not undone.
func TestMergedObject_ACorrectionIsAppliedFirst(t *testing.T) {
	t.Run("the worker knows of it", func(t *testing.T) {
		f, req := mergedLimits(t, "fallback-correction-known")
		f.push(limitsFile, "min: 5", "min: 2")
		f.look()
		f.refuses(req, refusedLimits())
		assert.Equal(t, limits("2", "3"), f.file(limitsFile))
		assert.Zero(t, f.merged(mergedFellBack))
	})
	t.Run("the worker finds it when it is about to put the object back", func(t *testing.T) {
		f, req := mergedLimits(t, "fallback-correction-found")
		f.push(limitsFile, "min: 5", "min: 2")
		f.refuses(req, refusedLimits())
		assert.Equal(t, limits("2", "3"), f.file(limitsFile))
		assert.Len(t, f.logged.matching("Not putting refused objects back yet"), 1)
		assert.Len(t, f.loop.mergedObjects, 1, "still a merged object, until an apply says it fits")

		f.refuses(f.nextApply(), refusedLimits())
		assert.Equal(t, limits("1", "3"), f.file(limitsFile), "the correction did not fit either")
	})
}

// The commit that puts the object back waits for the push cooldown. Somebody pushes a correction meanwhile, so the push is
// rejected, and the correction is not written over.
func TestMergedObject_ACorrectionPushedBeforeItIsPutBackStays(t *testing.T) {
	f, req := mergedLimits(t, "fallback-cooldown")
	f.loop.lastPushAt = f.loop.w.now()
	req.Report(ApplyResult{ID: req.ID, Outcome: ApplyFailed, Refused: []RefusedObject{refusedLimits()}})
	f.loop.endWake(0)
	require.Len(t, f.loop.pendingWrites, 1)
	require.True(t, f.loop.pendingWrites[0].committedOnce, "committed, and not pushed")
	f.push(limitsFile, "min: 5", "min: 2")
	f.publishAny()

	assert.Equal(t, limits("2", "3"), f.file(limitsFile))
	assert.Zero(t, f.merged(mergedFellBack))
	f.assertNothingHeld()
	f.refuses(f.nextApply(), refusedLimits())
	assert.Equal(t, limits("1", "3"), f.file(limitsFile), "the correction did not fit either")
	assert.Equal(t, int64(1), f.merged(mergedFellBack))
}

// Nothing can be written when the object is refused. It is put back once it can, at the next apply that refuses it.
func TestMergedObject_ThatCannotBePutBackNowIsPutBackLater(t *testing.T) {
	t.Run("the GitTarget is suspended", func(t *testing.T) {
		f, req := mergedLimits(t, "fallback-suspended")
		f.suspend(true)
		f.refuses(req, refusedLimits())
		assert.Zero(t, f.merged(mergedFellBack), "nothing was put back")
		f.assertNothingHeld()
		f.suspend(false)
		f.refuses(f.nextApply(), refusedLimits())
		assert.Equal(t, limits("1", "3"), f.file(limitsFile))
		assert.Equal(t, int64(1), f.merged(mergedFellBack))
	})
	t.Run("a push broke the folder", func(t *testing.T) {
		f, req := mergedLimits(t, "fallback-broken-folder")
		restore := failPushes(t, f.worker)
		f.refuses(req, refusedLimits())
		restore()
		takeBack := f.breaksTheFolder()
		f.publishAny()
		assert.Equal(t, limits("5", "3"), f.file(limitsFile))
		assert.Zero(t, f.merged(mergedFellBack))
		takeBack()
		f.refuses(f.nextApply(), refusedLimits())
		assert.Equal(t, limits("1", "3"), f.file(limitsFile))
	})
}

// Alice's edit was written over by the applier, and Bob's is put on top of hers. Should the two not fit, Git goes back to
// what the cluster runs, and Alice's edit is lost: the log and the commit name it.
func TestMergedObject_OfTwoEditsGoesBackToTheClustersVersionToo(t *testing.T) {
	f := newMergeFixture(t, "fallback-two-edits", map[string]string{limitsFile: limits("1", "10")})
	req := f.startsApply()
	f.edits(
		f.live(alice, limits("5", "10")), f.live(fluxUser, limits("1", "10")), f.live(bob, limits("1", "3")))
	endApply(f.echoFixture, req)
	f.publishAny()
	require.Equal(t, limits("5", "3"), f.file(limitsFile))

	repair := f.nextApply()
	require.Equal(t, configv1alpha3.ApplyReasonRepair, repair.Reason)
	f.refuses(repair, refusedLimits())
	assert.Equal(t, limits("1", "3"), f.file(limitsFile))
	assert.Contains(t, gitIn(t, f.repoDir, "log", "-1", "--format=%B", "main"), "spec.min")
}

// Two merged objects are refused together: one commit puts both back.
func TestMergedObject_TwoRefusedObjectsGoBackInOneCommit(t *testing.T) {
	second := strings.Replace(limits("1", "10"), "name: limits", "name: more", 1)
	f := newMergeFixture(t, "fallback-two", map[string]string{limitsFile: limits("1", "10"), "more.yaml": second})
	f.push(limitsFile, "min: 1\n", "min: 5\n")
	f.push("more.yaml", "min: 1\n", "min: 6\n")
	f.edits(f.live(alice, limits("1", "3")), f.live(alice, strings.Replace(second, "max: 10", "max: 4", 1)))
	more := refusedLimits()
	more.Name = "more"
	f.refuses(f.nextOfPush(), refusedLimits(), more)

	assert.Equal(t, limits("1", "3"), f.file(limitsFile))
	assert.Equal(t, strings.Replace(second, "max: 10", "max: 4", 1), f.file("more.yaml"))
	assert.Equal(t, int64(2), f.merged(mergedFellBack))
	assert.Contains(t, gitIn(t, f.repoDir, "log", "-1", "--format=%s", "main"), "Put back 2 objects")
}

// The push that puts the object back is rejected, since somebody pushed another file. It is made again on that commit.
func TestMergedObject_IsPutBackOnTopOfAPushToAnotherFile(t *testing.T) {
	f, req := mergedLimits(t, "fallback-replay")
	restore := failPushes(t, f.worker)
	f.refuses(req, refusedLimits())
	require.Equal(t, limits("5", "3"), f.file(limitsFile), "decided, and not pushed yet")
	restore()
	f.push(settingsFile, "a: a1", "a: a9")
	f.publishAny()
	assert.Equal(t, limits("1", "3"), f.file(limitsFile))
	assert.Equal(t, settings("a9", "b1"), f.file(settingsFile))
	f.assertNothingHeld()
}

// A push that follows a merge, and then an edit that makes Git hold the cluster's object again, leaves nothing merged.
func TestMergedObject_AnEditThatEndsTheDifferenceEndsTheMerge(t *testing.T) {
	f, _ := mergedLimits(t, "merged-ends")
	f.loop.hold = nil
	f.edits(f.live(bob, limits("5", "3")))
	assert.Equal(t, limits("5", "3"), f.file(limitsFile))
	f.edits(f.live(bob, limits("5", "9")))
	assert.Empty(t, f.loop.mergedObjects)
}
