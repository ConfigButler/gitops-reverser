// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// In a folder that is applied back, an edit changes in Git only the fields it changed in the cluster
// (docs/architecture.md, "An edit writes the fields it changed"). Each test says what people and the applier did, and
// checks what Git holds and what each commit changed.

func newSettingsFixture(t *testing.T, slug string) *mergeFixture {
	t.Helper()
	return newMergeFixture(t, slug, map[string]string{settingsFile: settings("a1", "b1")})
}

// Alice sets a while an apply runs, Flux writes the older a back, and Bob sets b before the Repair.
func TestMergeEdits_TwoPeopleAroundAnApply(t *testing.T) {
	f := newSettingsFixture(t, "merge-around-apply")
	req := f.startsApply()
	f.edits(
		f.live(alice, settings("a2", "b1")), f.live(fluxUser, settings("a1", "b1")), f.live(bob, settings("a1", "b2")))
	endApply(f.echoFixture, req)
	f.publishAny()

	assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))
	assert.Equal(t, []fileCommit{
		{author: alice, removed: []string{"a: a1"}, added: []string{"a: a2"}},
		{author: bob, removed: []string{"b: b1"}, added: []string{"b: b2"}},
	}, f.commitsOf(settingsFile), "each commit holds what its author changed, and the applier has none")
	assert.Zero(t, possiblyLost(f.reader), "nothing is lost")
	f.assertNothingHeld()

	repair := f.nextApply()
	assert.Equal(
		t,
		configv1alpha3.ApplyReasonRepair,
		repair.Reason,
		"the Repair brings alice's value back to the cluster",
	)
	assert.Equal(t, gitIn(t, f.repoDir, "rev-parse", "main"), repair.Commit)
}

// The same by one person, whose edits are one commit window.
func TestMergeEdits_OnePersonAroundAnApplyInOneWindow(t *testing.T) {
	f := newSettingsFixture(t, "merge-one-window")
	req := f.startsApply()
	f.writeWindow(
		f.live(
			alice,
			settings("a2", "b1"),
		),
		f.live(fluxUser, settings("a1", "b1")),
		f.live(alice, settings("a1", "b2")),
	)
	require.NotNil(t, f.loop.windows.only(), "one window holds both edits")
	endApply(f.echoFixture, req)
	f.publishAny()

	assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))
	assert.Len(t, f.commitsOf(settingsFile), 1)
	f.assertNothingHeld()
}

// folder-apply says after the apply what it wrote, so the events of its folder wait for that.
func TestMergeEdits_TwoPeopleAroundAnApplyOfFolderApply(t *testing.T) {
	f, requester := reportFixture(t, "merge-folder-apply")
	f.writeWindow(versioned("a1", "b1", alice, "100"))
	f.publishAny()
	req := startApply(t, f, requester)
	f.writeWindow(
		versioned(
			"a2",
			"b1",
			alice,
			"101",
		),
		versioned("a1", "b1", applierUser, "102"),
		versioned("a1", "b2", bob, "103"),
	)
	answered(f, req, ApplySucceeded, protocol.Write{UID: "uid-x", Version: "102"})
	f.publishAny()

	assert.Contains(t, f.onMain(echoFile("x")), "a: a2")
	assert.Contains(t, f.onMain(echoFile("x")), "b: b2")
}

// Somebody pushed b9, and the worker knows: it asked for the apply that brings b9 to the cluster.
func TestMergeEdits_APushThatIsNotAppliedYet(t *testing.T) {
	f := newSettingsFixture(t, "merge-known-push")
	f.push(settingsFile, "b: b1", "b: b9")
	f.look()
	req := f.nextOfPush()
	f.edits(f.live(alice, settings("a2", "b1")))
	endApply(f.echoFixture, req)
	f.publishAny()

	assert.Equal(t, settings("a2", "b9"), f.file(settingsFile))
	assert.Equal(t, fileCommit{author: alice, removed: []string{"a: a1"}, added: []string{"a: a2"}},
		f.commitsOf(settingsFile)[1])
}

// nextOfPush is the apply a push brought.
func (f *mergeFixture) nextOfPush() ApplyRequest {
	f.t.Helper()
	sent := f.requester.taken()
	if len(sent) == 0 {
		return f.nextApply()
	}
	require.Len(f.t, sent, 1)
	return sent[0]
}

// The worker does not know of the push: its own push is rejected, and its writes are planned again on the new commit.
func TestMergeEdits_APushFoundByARejectedPush(t *testing.T) {
	f := newSettingsFixture(t, "merge-unknown-push")
	f.push(settingsFile, "b: b1", "b: b9")
	f.edits(f.live(alice, settings("a2", "b1")))

	assert.Equal(t, settings("a2", "b9"), f.file(settingsFile))
	f.assertNothingHeld()
}

// Two pushes, one before the edit and one between the edit and its push.
func TestMergeEdits_TwoPushesAndAnEdit(t *testing.T) {
	f := newSettingsFixture(t, "merge-two-pushes")
	f.push(settingsFile, "b: b1", "b: b9")
	f.look()
	f.requester.taken()
	f.loop.hold = nil
	holdPushes(f.loop)
	f.writeWindow(f.live(alice, settings("a2", "b1")))
	f.loop.finalizeOpenWindow()
	f.loop.advance()
	require.Len(t, f.loop.pendingWrites, 1, "committed on the first push, and not pushed yet")
	f.push(settingsFile, "b: b9", "b: b9\n  c: c9")
	f.publishAny()

	assert.Equal(t, settings("a2", "b9")+"  c: c9\n", f.file(settingsFile))
}

// A second edit before the push is applied keeps it as well, and so does a snapshot of the cluster, which does not have
// it yet: that one is discarded.
func TestMergeEdits_WhatFollowsAMergeKeepsIt(t *testing.T) {
	f := newSettingsFixture(t, "merge-afterwards")
	f.push(settingsFile, "b: b1", "b: b9")
	f.look()
	req := f.nextOfPush()
	f.edits(f.live(alice, settings("a2", "b1")), f.live(bob, settings("a3", "b1")))
	require.ErrorIs(t, f.snapshot(false, settings("a3", "b1")).Err, ErrResyncDiscarded)
	endApply(f.echoFixture, req)
	f.publishAny()
	assert.Equal(t, settings("a3", "b9"), f.file(settingsFile))

	// The apply brings b9 to the cluster, and the next edit is made on top of it.
	f.edits(f.live(fluxUser, settings("a3", "b9")), f.live(bob, settings("a3", "b10")))
	f.appliesEnd()
	assert.Equal(t, settings("a3", "b10"), f.file(settingsFile))
}

// When both sides changed one field, the Kubernetes API wins.
func TestMergeEdits_OneFieldTheAPIWins(t *testing.T) {
	t.Run("a push and an edit of one field", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-same-field")
		f.push(settingsFile, "a: a1", "a: a9")
		f.edits(f.live(alice, settings("a2", "b1")))
		assert.Equal(t, settings("a2", "b1"), f.file(settingsFile))
	})
	t.Run("two edits of one field around an apply: the last one wins", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-last-edit")
		req := f.startsApply()
		f.edits(
			f.live(
				alice,
				settings("a2", "b1"),
			),
			f.live(fluxUser, settings("a1", "b1")),
			f.live(bob, settings("a3", "b1")),
		)
		endApply(f.echoFixture, req)
		f.publishAny()
		assert.Equal(t, settings("a3", "b1"), f.file(settingsFile))
	})
}

// Alice sets a2 and then a1 again, while somebody pushed a9. She did set it, so the API wins, wherever a window ends.
func TestMergeEdits_AValueSetAndSetBack(t *testing.T) {
	for name, between := range map[string]func(*mergeFixture){
		"in one window": func(*mergeFixture) {},
		"in two windows": func(f *mergeFixture) {
			f.loop.finalizeOpenWindow()
			f.loop.advance()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSettingsFixture(t, "merge-set-back")
			holdPushes(f.loop)
			f.push(settingsFile, "a: a1", "a: a9")
			f.look()
			f.requester.taken()
			f.loop.hold = nil
			f.writeWindow(f.live(alice, settings("a2", "b1")))
			between(f)
			f.writeWindow(f.live(alice, settings("a1", "b1")))
			f.publishAny()
			assert.Equal(t, settings("a1", "b1"), f.file(settingsFile))
		})
	}
}

// The edits end at what Git already holds, so there is nothing to commit, and a push found only after that is kept.
func TestMergeEdits_SetBackToWhatGitHoldsCommitsNothing(t *testing.T) {
	f := newSettingsFixture(t, "merge-back-to-git")
	f.writeWindow(f.live(alice, settings("a2", "b1")), f.live(alice, settings("a1", "b1")))
	f.publishAny()
	assert.Empty(t, f.commitsOf(settingsFile))

	f.push(settingsFile, "a: a1", "a: a9")
	f.edits(f.live(alice, settings("a1", "b2")))
	assert.Equal(t, settings("a9", "b2"), f.file(settingsFile))
}

// app is a Deployment with a container app.
func app(image, level, extra string) string {
	return `apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels: {app: app}
  template:
    metadata:
      labels: {app: app}
    spec:
      containers:
        # The web server.
        - name: app
          image: ` + image + `
          env:
            - name: LEVEL
              value: ` + level + `
` + extra
}

const proxy = `        - name: proxy
          image: proxy:1
`

// asTheClusterHasIt is app with what the API server fills in.
func asTheClusterHasIt(document string) string {
	filled := strings.Replace(document, "  replicas: 1\n", "  replicas: 1\n  revisionHistoryLimit: 10\n", 1)
	return strings.Replace(filled, "          env:\n",
		"          imagePullPolicy: IfNotPresent\n          env:\n", 1)
}

// Somebody pushes a new image, and Alice changes an environment variable of the same container. The file does not have
// the fields the API server filled in, and does not get them.
func TestMergeEdits_APushAndAnEditOfOneContainer(t *testing.T) {
	f := newUnseenMergeFixture(t, "merge-container", map[string]string{"app.yaml": app("app:1", "info", proxy)})
	f.seen(asTheClusterHasIt(app("app:1", "info", proxy)))
	f.push("app.yaml", "image: app:1", "image: app:2")
	f.edits(f.live(alice, asTheClusterHasIt(app("app:1", "debug", proxy))))

	assert.Equal(t, app("app:2", "debug", proxy), f.file("app.yaml"), "comments and all")
	commits := f.commitsOf("app.yaml")
	assert.Equal(
		t,
		fileCommit{author: alice, removed: []string{"value: info"}, added: []string{"value: debug"}},
		commits[1],
	)
}

// A container only Git has stays, and one the edit adds goes after the one it follows in the cluster.
func TestMergeEdits_APushAndAnEditEachAddAContainer(t *testing.T) {
	f := newMergeFixture(t, "merge-add-container", map[string]string{"app.yaml": app("app:1", "info", "")})
	f.pullOutside()
	f.commitOutside(echoTarget+"/app.yaml", app("app:1", "info", proxy), "outside: proxy")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	f.edits(f.live(alice, app("app:1", "info", "        - name: logs\n          image: logs:1\n")))

	assert.Equal(t, parsed(t, app("app:1", "info", "        - name: logs\n          image: logs:1\n"+proxy)),
		parsed(t, f.file("app.yaml")))
}

// An Order's lines have a name, and are keyed by their sku: the CRD says so.
func TestMergeEdits_ACustomResourceKeyedByAnotherFieldThanName(t *testing.T) {
	order := func(first, second string) string {
		return "apiVersion: shop.example.com/v1\nkind: Order\nmetadata:\n  name: o\n  namespace: default\nspec:\n  lines:\n" +
			"    - sku: s1\n      name: box\n      count: " + first + "\n    - sku: s2\n      name: box\n      count: " + second + "\n"
	}
	f := newMergeFixture(t, "merge-custom-resource", map[string]string{"o.yaml": order("1", "2")})
	f.push("o.yaml", "count: 1", "count: 9")
	f.edits(f.live(alice, order("1", "3")))
	assert.Equal(t, order("9", "3"), f.file("o.yaml"))
}

// Nothing says how the lists of this kind merge, so a list is one field, and the other fields still merge.
func TestMergeEdits_AKindWhoseSchemaIsNotKnown(t *testing.T) {
	unknown := func(count, size string) string {
		return "apiVersion: other.example.com/v1\nkind: Unknown\nmetadata:\n  name: u\n  namespace: default\nspec:\n  size: " +
			size + "\n  items:\n    - name: one\n      count: " + count + "\n      kind: plain\n"
	}
	f := newMergeFixture(t, "merge-unknown-kind", map[string]string{"u.yaml": unknown("1", "1")})
	f.push("u.yaml", "kind: plain", "kind: pushed")
	f.push("u.yaml", "size: 1", "size: 9")
	f.edits(f.live(alice, unknown("2", "1")))
	assert.Equal(t, unknown("2", "9"), f.file("u.yaml"), "the list is the API's, and the size the push's")
}

// The tools that apply a file read a plain y, yes or on as true, and a plain date as text. An edit beside such a value
// leaves it as it is spelled. One that moves it, because an item is added before it, writes it with the same meaning.
func TestMergeEdits_PlainValuesThatYAMLReadersDisagreeOn(t *testing.T) {
	t.Run("an edit beside them", func(t *testing.T) {
		document := strings.Replace(settings("a1", "b1"), "data:\n", "data:\n  on: y\n  since: 2026-01-01\n", 1)
		f := newUnseenMergeFixture(t, "merge-plain-values", map[string]string{settingsFile: document})
		live := func(a string) string {
			return strings.Replace(settings(a, "b1"), "data:\n", "data:\n  \"on\": \"y\"\n  since: \"2026-01-01\"\n", 1)
		}
		f.seen(live("a1"))
		f.edits(f.live(alice, live("a2")))
		assert.Equal(t, strings.Replace(document, "a: a1", "a: a2", 1), f.file(settingsFile))
	})
	t.Run("an edit that moves them", func(t *testing.T) {
		document := strings.Replace(
			app("app:1", "2026-01-01", ""),
			"          env:\n",
			"          volumeMounts:\n            - name: one\n              mountPath: /one\n              readOnly: yes\n          env:\n",
			1,
		)
		live := strings.NewReplacer("2026-01-01", `"2026-01-01"`, "yes", "true").Replace(document)
		f := newUnseenMergeFixture(t, "merge-plain-values-moved", map[string]string{"app.yaml": document})
		f.seen(live)
		edited := strings.NewReplacer(
			"          env:\n",
			"          env:\n            - name: FIRST\n              value: x\n",
			"          volumeMounts:\n",
			"          volumeMounts:\n            - name: zero\n              mountPath: /zero\n",
		).Replace(live)
		f.edits(f.live(alice, edited))
		assert.Equal(t, parsed(t, edited), parsed(t, f.file("app.yaml")))
	})
}

const overlay = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: default
resources:
  - app.yaml
images:
  - name: app
    newTag: "1"
`

// The folder is a kustomization that sets the image. A push of the tag and an edit of the container are both kept, each
// in its own file.
func TestMergeEdits_AKustomizationThatSetsTheImage(t *testing.T) {
	inFile := strings.Replace(app("app", "info", ""), "  namespace: default\n", "", 1)
	f := newUnseenMergeFixture(t, "merge-overlay", map[string]string{"kustomization.yaml": overlay, "app.yaml": inFile})
	f.seen(app("app:1", "info", ""))
	f.push("kustomization.yaml", `newTag: "1"`, `newTag: "2"`)
	f.edits(f.live(alice, app("app:1", "debug", "")))

	assert.Equal(t, strings.Replace(overlay, `"1"`, `"2"`, 1), f.file("kustomization.yaml"), "the pushed tag stays")
	assert.Equal(t, strings.Replace(inFile, "value: info", "value: debug", 1), f.file("app.yaml"))

	// An edit of the image goes to the kustomization, where it is set, and nowhere else.
	f.appliesEnd()
	f.edits(f.live(fluxUser, app("app:2", "debug", "")), f.live(bob, app("app:3", "debug", "")))
	assert.Contains(t, f.file("kustomization.yaml"), `newTag: "3"`)
	assert.Equal(t, strings.Replace(inFile, "value: info", "value: debug", 1), f.file("app.yaml"))
}

// A ConfigMap that a generator fills: a push to one key and an edit of another.
func TestMergeEdits_AConfigMapAGeneratorFills(t *testing.T) {
	kustomization := func(b string) string {
		return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: default\nconfigMapGenerator:\n" +
			"  - name: settings\n    literals:\n      - a=a1\n      - b=" + b + "\ngeneratorOptions:\n  disableNameSuffixHash: true\n"
	}
	f := newUnseenMergeFixture(t, "merge-generator", map[string]string{"kustomization.yaml": kustomization("b1")})
	f.seen(settings("a1", "b1"))
	f.push("kustomization.yaml", "b=b1", "b=b9")
	f.edits(f.live(alice, settings("a2", "b1")))
	assert.Equal(t, strings.Replace(kustomization("b9"), "a=a1", "a=a2", 1), f.file("kustomization.yaml"))
}

// What is still written as the whole object, where a push that is not applied yet is undone.
func TestMergeEdits_WhereTheWholeObjectIsStillWritten(t *testing.T) {
	t.Run("a folder that is only mirrored", func(t *testing.T) {
		e := newEchoFixtureWith(t, "merge-mirrored", configv1alpha3.PruneOnEvent, nil,
			map[string]string{echoTarget + "/" + settingsFile: settings("a1", "b1")})
		f := &mergeFixture{echoFixture: e, version: 100}
		f.edits(f.live(alice, settings("a1", "b1")))
		f.push(settingsFile, "b: b1", "b: b9")
		f.edits(f.live(alice, settings("a2", "b1")))
		assert.Equal(t, settings("a2", "b1"), f.file(settingsFile), "nothing would bring b9 to the cluster")
		assert.Empty(t, f.loop.versions, "and no version is kept for it")
	})
	t.Run("the first edit the worker sees", func(t *testing.T) {
		f := newUnseenMergeFixture(t, "merge-first", map[string]string{settingsFile: settings("a1", "b1")})
		f.push(settingsFile, "b: b1", "b: b9")
		f.edits(f.live(alice, settings("a2", "b1")))
		assert.Equal(t, settings("a2", "b1"), f.file(settingsFile))
		f.push(settingsFile, "b: b1", "b: b10")
		f.edits(f.live(alice, settings("a3", "b1")))
		assert.Equal(t, settings("a3", "b10"), f.file(settingsFile), "the second is merged")
	})
	t.Run("an object that was made again", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-made-again")
		f.push(settingsFile, "b: b1", "b: b9")
		f.edits(f.deleted(alice, settings("a1", "b1")), f.created(alice, settings("a2", "b1")))
		assert.Equal(t, settings("a2", "b1"), f.file(settingsFile))
	})
	t.Run("an object its applier made again after its deletion, and somebody edits", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-remade-by-applier")
		again := f.created(fluxUser, settings("a1", "b1"))
		edit := f.live(alice, settings("a1", "b2"))
		edit.UID = again.UID
		f.edits(f.deleted(alice, settings("a1", "b1")), again, edit)
		f.appliesEnd()
		assert.Empty(t, f.file(settingsFile), "the deletion is in Git")
		assert.Equal(t, settings("a1", "b2"), f.onMain(echoFile("settings")), "and the object is a new file")
	})
	t.Run("an object whose deletion and creation were not seen", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-another-uid")
		f.push(settingsFile, "b: b1", "b: b9")
		again := f.live(alice, settings("a2", "b1"))
		again.UID = "another"
		f.edits(again)
		assert.Equal(t, settings("a2", "b1"), f.file(settingsFile))
	})
	t.Run("an object the watch now reads at another apiVersion", func(t *testing.T) {
		f := newUnseenMergeFixture(t, "merge-api-version", map[string]string{"app.yaml": app("app:1", "info", "")})
		f.seen(strings.Replace(app("app:1", "info", ""), "apps/v1", "apps/v1beta1", 1))
		f.push("app.yaml", "image: app:1", "image: app:2")
		f.edits(f.live(alice, app("app:1", "debug", "")))
		assert.Equal(t, app("app:1", "debug", ""), f.file("app.yaml"))
	})
}

// The folder cannot be written: a push broke it. Alice's edit is refused, and Bob's next edit changes another field. It is
// written as the whole object, so Alice's is in Git after all. The price is a push to the object made meanwhile.
func TestMergeEdits_AfterAnEditThatWasRefused(t *testing.T) {
	f := newSettingsFixture(t, "merge-after-refusal")
	f.pullOutside()
	f.commitOutside(echoTarget+"/twice.yaml", settings("other", "other"), "outside: the object a second time")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	f.look()
	f.requester.taken()
	f.loop.hold = nil
	f.edits(f.live(alice, settings("a2", "b1")))
	require.Equal(t, settings("a1", "b1"), f.file(settingsFile), "refused")
	f.assertNothingHeld()

	f.pullOutside()
	gitIn(t, f.clone, "rm", "--quiet", echoTarget+"/twice.yaml")
	gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: once again")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	f.look()
	f.requester.taken()
	f.loop.hold = nil
	f.edits(f.live(bob, settings("a2", "b2")))
	assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))

	f.push(settingsFile, "a: a2", "a: a9")
	f.edits(f.live(bob, settings("a2", "b3")))
	assert.Equal(t, settings("a9", "b3"), f.file(settingsFile), "and the one after that is merged again")
}

// A write that was committed and then failed for good takes its edits with it. A window that is open and holds a later
// edit of the object is written whole, and brings them. A write decided before the failed one owes it nothing, and stays
// as it is.
func TestMergeEdits_AFailedWriteIsBroughtByLaterWritesAlone(t *testing.T) {
	f := newSettingsFixture(t, "merge-replay-refused")
	holdPushes(f.loop)
	decide := func(author, a, b string) {
		f.writeWindow(f.live(author, settings(a, b)))
		f.loop.finalizeOpenWindow()
		f.loop.advance()
	}
	decide(alice, "a1", "b2")
	decide(bob, "a2", "b2")
	f.writeWindow(f.live(alice, settings("a2", "b3")))
	window := f.loop.windows.only()
	require.NotNil(t, window)
	require.Len(t, f.loop.pendingWrites, 2)

	f.loop.settleFailed(1, assert.AnError)
	assert.Empty(t, window.orderedEvents()[0].edits, "alice's later write is the whole object now")
	assert.NotEmpty(t, f.loop.pendingWrites[0].Events[0].edits, "her earlier one is not")
}

// The declaration of a list can change between two edits, since a CRD can. Each edit keeps the keys it was made with.
func TestMergeEdits_AListWhoseKeysChangeBetweenTwoEdits(t *testing.T) {
	order := func(first, second string) string {
		return "apiVersion: shop.example.com/v1\nkind: Order\nmetadata:\n  name: o\n  namespace: default\nspec:\n  lines:\n" +
			"    - sku: s1\n      id: i1\n      count: " + first + "\n    - sku: s2\n      id: i2\n      count: " + second + "\n"
	}
	f := newMergeFixture(t, "merge-keys-change", map[string]string{"o.yaml": order("1", "2")})
	f.writeWindow(f.live(alice, order("3", "2")))
	f.worker.mergeDeclarations = func(string, schema.GroupVersionKind) *fieldmerge.Declaration {
		return &fieldmerge.Declaration{Fields: map[string]*fieldmerge.Declaration{
			"spec": {Fields: map[string]*fieldmerge.Declaration{
				"lines": {List: fieldmerge.ListKeyed, Keys: []fieldmerge.Key{{Name: "id"}}},
			}},
		}}
	}
	f.writeWindow(f.live(alice, order("3", "4")))
	require.Len(t, f.loop.windows.only().orderedEvents()[0].edits, 2, "kept apart")
	f.push("o.yaml", "id: i1\n", "id: i1\n      note: pushed\n")
	f.publishAny()
	assert.Equal(t, strings.Replace(order("3", "4"), "id: i1\n", "id: i1\n      note: pushed\n", 1), f.file("o.yaml"))
}

// A new object and an edit of it are one window. The applier took a large field away in between, and the window brings it
// back, so it is charged for it.
func TestMergeEdits_AWindowIsChargedForWhatItBringsBack(t *testing.T) {
	f := newUnseenMergeFixture(t, "merge-charge", map[string]string{settingsFile: settings("a1", "b1")})
	large := strings.Repeat("x", 10_000)
	// Not a whole wake: its end would close the window, for the Repair that the applier's write asks for.
	f.loop.handleLiveEvents(&WriteRequest{Events: []Event{
		f.live(
			alice,
			settings(large, "b1"),
		),
		f.live(fluxUser, settings("a1", "b1")),
		f.live(alice, settings("a1", "b2")),
	}})
	assert.Greater(t, f.loop.windows.bytes(), int64(len(large)))
	f.publishAny()
	assert.Equal(t, settings(large, "b2"), f.file(settingsFile))
	f.assertNothingHeld()
}

// Alice's edit is in an open window when the applier writes over it. Bob's edit closes that window, which cannot be
// built, so his is written whole after all, with the applier's older value in it. That is said.
func TestMergeEdits_AnEditThatIsWrittenWholeAfterAllSaysWhatItMayLose(t *testing.T) {
	f := newSettingsFixture(t, "merge-said-late")
	f.startsApply()
	f.writeWindow(f.live(alice, settings("a2", "b1")), f.live(fluxUser, settings("a1", "b1")))
	assert.Zero(t, possiblyLost(f.reader))
	f.withoutProvider(func() { f.writeWindow(f.live(bob, settings("a1", "b2"))) })
	assert.Equal(t, int64(1), possiblyLost(f.reader))
	lines := f.logged.matching("An edit may be lost")
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], `"lostAuthor"="alice@example.com"`)
}

// Alice deleted the object, and the applier made it again. Bob's edit of the new one brings the object back to Git, which
// is said at once. That his write turns out to be a whole object adds nothing to it.
func TestMergeEdits_AnEditOverADeletionThatIsWrittenWholeAfterAllIsSaidOnce(t *testing.T) {
	f := newSettingsFixture(t, "merge-deletion-said-once")
	f.startsApply()
	again := f.created(fluxUser, settings("a1", "b1"))
	second := f.live(bob, settings("a1", "b2"))
	second.UID = again.UID
	f.writeWindow(f.deleted(alice, settings("a1", "b1")), again)
	f.withoutProvider(func() { f.writeWindow(second) })
	assert.Equal(t, int64(1), possiblyLost(f.reader))
	assert.Len(t, f.logged.matching("An edit may be lost"), 1)
}

// A suspended GitTarget writes nothing. The next edit after it is resumed brings what was edited meanwhile, also when a
// snapshot came in between, which wrote nothing either.
func TestMergeEdits_AfterEditsOfASuspendedGitTarget(t *testing.T) {
	for name, meanwhile := range map[string]func(*mergeFixture){
		"an edit": func(f *mergeFixture) { f.edits(f.live(alice, settings("a2", "b1"))) },
		"an edit, and then a snapshot": func(f *mergeFixture) {
			f.edits(f.live(alice, settings("a2", "b1")))
			require.NoError(t, f.snapshot(false, settings("a2", "b1")).Err)
		},
		"an edit that only a snapshot shows": func(f *mergeFixture) {
			require.NoError(t, f.snapshot(false, settings("a2", "b1")).Err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSettingsFixture(t, "merge-suspended")
			f.suspend(true)
			meanwhile(f)
			require.Equal(t, settings("a1", "b1"), f.file(settingsFile))
			f.suspend(false)
			f.edits(f.live(bob, settings("a2", "b2")))
			assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))

			f.push(settingsFile, "a: a2", "a: a9")
			f.edits(f.live(bob, settings("a2", "b3")))
			assert.Equal(t, settings("a9", "b3"), f.file(settingsFile), "and the one after that is merged again")
		})
	}
}

// Alice's edit did not reach Git. A snapshot that holds it is discarded, because its fetch finds a push. Bob's next edit
// still brings hers.
func TestMergeEdits_AfterAnEditThatWasNotWrittenAndASnapshotThatIsDiscarded(t *testing.T) {
	f := newMergeFixture(t, "merge-discarded-at-fetch", map[string]string{
		settingsFile: settings("a1", "b1"), limitsFile: limits("1", "10"),
	})
	f.suspend(true)
	f.edits(f.live(alice, settings("a2", "b1")))
	f.suspend(false)
	f.push(limitsFile, "min: 1\n", "min: 5\n")
	require.ErrorIs(t, f.snapshot(false, settings("a2", "b1"), limits("1", "10")).Err, ErrResyncDiscarded)
	f.edits(f.live(bob, settings("a2", "b2")))
	assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))
}

// The GitProvider cannot be read for a moment.
func TestMergeEdits_WhileNoWriteCanBeBuilt(t *testing.T) {
	t.Run("alice's window is closed by bob's edit, and dropped: his write brings her edit", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-window-not-built")
		f.writeWindow(f.live(alice, settings("a2", "b1")))
		f.withoutProvider(func() { f.writeWindow(f.live(bob, settings("a2", "b2"))) })
		f.publishAny()
		assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))
		f.assertNothingHeld()
	})
	t.Run("a snapshot of what the applier wrote is dropped: it is no part of the next edit", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-snapshot-not-built")
		f.edits(f.live(alice, settings("a2", "b1")))
		f.withoutProvider(func() { require.Error(t, f.snapshot(false, settings("a1", "b1")).Err) })
		f.edits(f.live(bob, settings("a1", "b2")))
		assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))
	})
}

// An edit made while the watch was down is seen only in a snapshot that is discarded, because an apply is due. It is not
// part of the next edit: nobody knows whose the difference is. The fresh snapshot brings it.
func TestMergeEdits_AnEditOnlyADiscardedSnapshotShows(t *testing.T) {
	f := newSettingsFixture(t, "merge-discarded-snapshot")
	req := f.startsApply()
	require.ErrorIs(t, f.snapshot(false, settings("a2", "b1")).Err, ErrResyncDiscarded)
	f.edits(f.live(bob, settings("a2", "b2")))
	endApply(f.echoFixture, req)
	f.publishAny()
	assert.Equal(t, settings("a1", "b2"), f.file(settingsFile), "bob's commit holds what bob changed")

	require.NoError(t, f.snapshot(false, settings("a2", "b2")).Err)
	f.publishAny()
	assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))
}

// What the applier wrote, seen only in a discarded snapshot, is no part of the next edit either.
func TestMergeEdits_ADiscardedSnapshotOfWhatTheApplierWrote(t *testing.T) {
	f := newSettingsFixture(t, "merge-snapshot-of-apply")
	req := f.startsApply()
	f.edits(f.live(alice, settings("a2", "b1")))
	require.ErrorIs(t, f.snapshot(false, settings("a1", "b1")).Err, ErrResyncDiscarded)
	f.edits(f.live(bob, settings("a1", "b2")))
	endApply(f.echoFixture, req)
	f.publishAny()
	assert.Equal(t, settings("a2", "b2"), f.file(settingsFile))
}

// After a restart nothing is known of the versions before. The first snapshot is used, also when Git is ahead of the
// cluster. These pin what is lost then, and that edits are merged again after it.
func TestMergeEdits_AcrossARestart(t *testing.T) {
	restart := func(f *mergeFixture) {
		f.requester = f.restartLoop()
		f.logged = captureInfo(f.worker)
	}
	t.Run("between two edits nothing is lost", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-restart-edits")
		f.edits(f.live(alice, settings("a2", "b1")))
		restart(f)
		require.NoError(t, f.snapshot(true, settings("a2", "b1")).Err)
		f.push(settingsFile, "b: b1", "b: b9")
		f.edits(f.live(bob, settings("a3", "b1")))
		assert.Equal(t, settings("a3", "b9"), f.file(settingsFile))
	})
	t.Run("a push that was not applied yet is lost", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-restart-push")
		f.push(settingsFile, "b: b1", "b: b9")
		f.look()
		restart(f)
		require.NoError(t, f.snapshot(true, settings("a1", "b1")).Err)
		f.publishAny()
		assert.Equal(t, settings("a1", "b1"), f.file(settingsFile))
	})
	t.Run("an edit the applier wrote over, before its Repair, is lost", func(t *testing.T) {
		f := newSettingsFixture(t, "merge-restart-repair")
		req := f.startsApply()
		f.edits(f.live(alice, settings("a2", "b1")), f.live(fluxUser, settings("a1", "b1")))
		endApply(f.echoFixture, req)
		f.publishAny()
		require.Equal(t, settings("a2", "b1"), f.file(settingsFile))
		restart(f)
		require.NoError(t, f.snapshot(true, settings("a1", "b1")).Err)
		f.publishAny()
		assert.Equal(t, settings("a1", "b1"), f.file(settingsFile))
	})
}

// A folder that is no longer applied back is mirrored, and its versions are forgotten: they would be old when it is
// applied again.
func TestMergeEdits_AFolderThatIsNoLongerAppliedForgetsItsVersions(t *testing.T) {
	f := newSettingsFixture(t, "merge-forgets")
	require.Len(t, f.loop.versions, 1)
	f.loop.syncAppliers(nil)
	assert.Empty(t, f.loop.versions)
}

// A window charges what it holds. Versions the applier wrote between two edits are kept beside the last one, and edits
// that follow each other are not.
func TestMergeEdits_AWindowHoldsNoMoreVersionsThanItNeeds(t *testing.T) {
	f := newSettingsFixture(t, "merge-window-size")
	for i := range 20 {
		f.writeWindow(f.live(alice, settings("a"+strings.Repeat("x", i%3), "b1")))
	}
	window := f.loop.windows.only()
	require.NotNil(t, window)
	require.Len(t, window.orderedEvents()[0].edits, 1)

	f.writeWindow(f.live(fluxUser, settings("a1", "b1")), f.live(alice, settings("a1", "b2")))
	require.Len(t, window.orderedEvents()[0].edits, 2)
	f.publishAny()
	f.assertNothingHeld()
}
