// SPDX-License-Identifier: Apache-2.0

package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The tests here pin G3 of docs/future/commit-window-use-cases.md: windows of different GitTargets on
// one branch stay open side by side, because a footprint that cannot be proven still knows its folder,
// and two GitTargets of a branch never share one.

// kustomizationOf is a kustomization listing resources.
func kustomizationOf(resources ...string) string {
	return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- " +
		strings.Join(resources, "\n- ") + "\n"
}

// teamBDocument is the document the worker writes for teamBEvent(_, value).
func teamBDocument(value string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: b\n  namespace: default\ndata:\n  key: " + value + "\n"
}

// teamBDelete is a delete by author of a ConfigMap of team-b that Git does not hold.
func teamBDelete(author string) Event {
	event := configMapTargetEvent("gone", author, "team-b")
	event.Operation = string(itypes.OperationDelete)
	return event
}

// footprintOf is the footprint of the open window of author in target.
func footprintOf(t *testing.T, f *echoFixture, author, target string) footprint {
	t.Helper()
	for _, w := range f.loop.windows.all() {
		if w.Author == author && w.GitTarget == target {
			require.NotNil(t, w.footprint, "%s's window in %s was proven", author, target)
			return *w.footprint
		}
	}
	require.Failf(t, "no window", "%s has no open window in %s", author, target)
	return footprint{}
}

// Unknown footprints of two GitTargets stay open side by side: each is unknown inside its own folder,
// and the folders are siblings. Both layouts that make a write unknown inside its folder are covered:
// a kustomization listing the document, and a file holding several documents.
func TestWindowTargets_UnknownFootprintsOfTwoTargetsStayOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		why   string
	}{
		"a kustomize layout in each target": {
			files: map[string]string{
				echoTarget + "/kustomization.yaml": kustomizationOf("default/configmaps/x.yaml",
					"default/configmaps/z.yaml", "default/configmaps/q.yaml"),
				"team-b/kustomization.yaml":        kustomizationOf("default/configmaps/b.yaml"),
				"team-b/default/configmaps/b.yaml": teamBDocument("b0"),
			},
			why: "a document under a kustomization",
		},
		"a shared file in each target": {
			files: map[string]string{
				echoTarget + "/default/configmaps/x.yaml": echoDocument("x", "x1") + "---\n" + echoDocument("v", "v1"),
				"team-b/default/configmaps/b.yaml":        teamBDocument("b0") + "---\n" + echoDocument("other", "o"),
			},
			why: "a document in a file with others",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t, "targets-unknown-"+strings.ReplaceAll(name, " ", "-"), tc.files)
			bootstrapTeamB(f)

			f.writeBy("alice", "x", "x2")
			f.writeWindow(teamBEvent("bob", "b2"))
			f.writeBy("alice", "x", "x3")

			require.Equal(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()))
			alice, bob := footprintOf(t, f, "alice", echoTarget), footprintOf(t, f, "bob", "team-b")
			assert.Equal(t, unknownIn(echoTarget, tc.why, alice.revision), alice)
			assert.Equal(t, unknownIn("team-b", tc.why, bob.revision), bob)

			f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
			f.loop.endWake(0)
			f.loop.pushPending()
			assert.False(t, f.loop.singleWindow, "both commits passed the check of their folder")
			assert.Equal(t, []string{"alice", "bob"},
				splitLines(gitIn(t, f.repoDir, "log", "--reverse", "--format=%an", "-2", "main")))
			for _, file := range changedFiles(t, f.repoDir, "main~1") {
				assert.True(t, pathInFolder(file, echoTarget), file)
			}
			for _, file := range changedFiles(t, f.repoDir, "main") {
				assert.True(t, pathInFolder(file, "team-b"), file)
			}
		})
	}
}

// Within one GitTarget an unknown footprint still closes the windows beside it: they share the folder.
func TestWindowTargets_AnUnknownFootprintStillClosesItsOwnTargetsWindows(t *testing.T) {
	f := newAdmissionFixture(t, "targets-unknown-same-target", map[string]string{
		echoTarget + "/kustomization.yaml": kustomizationOf("default/configmaps/x.yaml"),
	})
	reader := captureInfo(f.worker)
	bootstrapTeamB(f)
	f.writeWindow(teamBEvent("bob", "b2"))
	f.writeBy("carol", "z", "z2")
	f.writeBy("alice", "x", "x2")

	assert.Equal(t, []string{"bob", "alice"}, authorsOf(f.loop.windows.all()),
		"alice's unknown write closes carol's window in her folder, and leaves bob's in team-b")
	assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="unproven-footprint" `+
		`"windowAuthor"="carol"`), 1)
}

// A folder that reads files outside spec.path stays serial: its footprint is unknown everywhere, and
// closes the windows of every other GitTarget on the branch.
func TestWindowTargets_AFolderThatReadsOutsideStaysSerial(t *testing.T) {
	f := newAdmissionFixture(t, "targets-reads-outside", map[string]string{
		"team-b/kustomization.yaml":        kustomizationOf("../shared", "default/configmaps/b.yaml"),
		"team-b/default/configmaps/b.yaml": teamBDocument("b0"),
		"shared/kustomization.yaml":        kustomizationOf("cm.yaml"),
		"shared/cm.yaml":                   echoDocument("shared", "s"),
	})
	reader := captureInfo(f.worker)
	bootstrapTeamB(f)
	f.writeBy("alice", "x", "x2")
	f.writeBy("carol", "z", "z2")
	f.writeWindow(teamBEvent("bob", "b2"))

	assert.Equal(t, []string{"bob"}, authorsOf(f.loop.windows.all()))
	for _, author := range []string{"alice", "carol"} {
		assert.Len(t, reader.matching(`"msg"="Finalizing open commit window" "reason"="unproven-footprint" `+
			`"windowAuthor"="`+author+`"`), 1, author)
	}
	bob := footprintOf(t, f, "bob", "team-b")
	assert.True(t, bob.everywhere)
	assert.Equal(t, "the folder reads files outside spec.path", bob.unknown)
}

// A GitTarget's first commit adds its bootstrap files, all inside its folder, so it opens beside
// another GitTarget's windows, and its commit passes the check of its folder.
func TestWindowTargets_AFirstCommitWithItsBootstrapFilesOpensBeside(t *testing.T) {
	f := newAdmissionFixture(t, "targets-first-commit", nil)
	createGitTargetWithPruneMode(t, f.worker, "team-b", "team-b", configv1alpha3.PruneOnEvent)
	f.writeBy("alice", "x", "x2")
	f.writeBy("carol", "z", "z2")
	f.writeWindow(teamBEvent("bob", "b1"))

	require.Equal(t, []string{"alice", "carol", "bob"}, authorsOf(f.loop.windows.all()))
	bob := footprintOf(t, f, "bob", "team-b")
	assert.False(t, bob.everywhere)
	assert.Equal(t, "team-b", bob.folder)
	assert.Contains(t, bob.unknown, "bootstrap file")

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	require.False(t, f.loop.singleWindow, "bob's first commit stayed inside team-b")
	first := changedFiles(t, f.repoDir, "main")
	assert.Contains(t, first, "team-b/"+gitTargetIgnoreFileName, "the bootstrap files commit with it")
	assert.Contains(t, first, teamBFile())
	for _, file := range first {
		assert.True(t, pathInFolder(file, "team-b"), file)
	}
}

// Every bootstrap file, .sops.yaml among them, lands inside the folder it is staged for.
func TestWindowTargets_TheBootstrapFilesLandInsideTheFolder(t *testing.T) {
	f := newAdmissionFixture(t, "targets-bootstrap-paths", nil)
	repo, err := gogit.PlainOpen(f.worker.repoPath())
	require.NoError(t, err)
	worktree, err := repo.Worktree()
	require.NoError(t, err)
	options := pathBootstrapOptions{Enabled: true, IncludeSOPSConfig: true,
		TemplateData: bootstrapTemplateData{AgeRecipients: []string{"age1example"}}}

	require.NoError(t, ensureBootstrapTemplateInPath(repo, "deep/team-c", options))

	staged, err := stagedPaths(worktree)
	require.NoError(t, err)
	require.Contains(t, staged, "deep/team-c/"+sopsConfigFileName)
	require.Contains(t, staged, "deep/team-c/"+gitTargetIgnoreFileName)
	for _, file := range staged {
		assert.True(t, pathInFolder(file, "deep/team-c"), file)
	}
}

// A write that changes nothing takes back the bootstrap files it staged: the index is shared by every
// GitTarget of the branch, and they would ride the next commit, another GitTarget's, out of the folder
// its window was proven in, and refuse it.
func TestWindowTargets_AWriteThatChangesNothingLeavesNoBootstrapFileStaged(t *testing.T) {
	f := newAdmissionFixture(t, "targets-bootstrap-leftover", nil)
	createGitTargetWithPruneMode(t, f.worker, "team-b", "team-b", configv1alpha3.PruneOnEvent)
	f.writeBy("alice", "x", "x2")
	f.writeBy("carol", "z", "z2")
	f.writeWindow(teamBDelete("bob"))
	require.Equal(t, []string{"alice", "carol", "bob"}, authorsOf(f.loop.windows.all()))

	f.loop.finalizeWindow(f.loop.windows.all()[2], windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	assert.Empty(t, gitIn(t, f.worker.repoPath(), "status", "--porcelain"), "bob's write staged nothing")
	assert.NoDirExists(t, filepath.Join(f.worker.repoPath(), "team-b"))

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	assert.False(t, f.loop.singleWindow, "alice's and carol's commits passed their checks")
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(echoFile("x")))
	assert.Equal(t, echoDocument("z", "z2"), f.onMain(echoFile("z")))
}

// A save in each GitTarget at once: each attaches to its author's window, and each commits.
func TestWindowTargets_ASaveInEachTargetAtOnce(t *testing.T) {
	f := newAdmissionFixture(t, "targets-two-saves", nil)
	bootstrapTeamB(f)
	f.writeBy("alice", "x", "x2")
	f.writeWindow(teamBEvent("bob", "b2"))
	serviceAttach(f.loop, attachReq("alice", time.Hour))
	bobSave := attachReq("bob", time.Hour)
	bobSave.Name, bobSave.UID = "save-bob", "uid-save-bob"
	bobSave.GitTargetName = "team-b"
	serviceAttach(f.loop, bobSave)

	open := f.loop.windows.all()
	require.Equal(t, []string{"alice", "bob"}, authorsOf(open))
	require.NotNil(t, open[0].pendingCR)
	require.NotNil(t, open[1].pendingCR)

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	for _, save := range []*AttachCommitRequest{attachReq("alice", time.Hour), bobSave} {
		result, ok := f.worker.LookupCommitRequestOutcome(save.Namespace, save.Name, save.UID)
		require.True(t, ok, "%s is resolved", save.Name)
		require.NoError(t, result.Err, save.Name)
		assert.Equal(t, FinalizeCommitted, result.Outcome, save.Name)
		assert.Empty(t, result.WindowClosedEarly, save.Name)
		assert.NotEmpty(t, result.Commit, save.Name)
	}
	aliceResult, _ := outcome(t, f.worker)
	bobResult, _ := f.worker.LookupCommitRequestOutcome(bobSave.Namespace, bobSave.Name, bobSave.UID)
	assert.NotEqual(t, aliceResult.Commit, bobResult.Commit, "one commit each")
	assert.Equal(t, teamBDocument("b2"), f.onMain(teamBFile()))
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(echoFile("x")))
}

// Keyed windows across GitTargets: one author's change key in each of two targets is two windows,
// one per target, open side by side.
func TestWindowTargets_KeyedWindowsAcrossTargets(t *testing.T) {
	f := newAdmissionFixture(t, "targets-keyed", nil)
	bootstrapTeamB(f)
	keyed := func(event Event) Event {
		event.ChangeKey = "release-1"
		return event
	}
	alice := keyed(echoEvent("x", "x2"))
	f.writeWindow(alice)
	f.writeWindow(keyed(teamBEvent("alice", "b2")))
	f.writeWindow(keyed(echoEvent("z", "z2")))

	open := f.loop.windows.all()
	require.Len(t, open, 2)
	assert.Equal(t, []string{echoTarget, "team-b"}, []string{open[0].GitTarget, open[1].GitTarget})
	assert.Equal(t, []string{"release-1", "release-1"}, []string{open[0].ChangeKey, open[1].ChangeKey})
	assert.Equal(t, []string{echoFile("x"), echoFile("z")}, open[0].footprint.paths)
}

// The check before a commit knows the folder of an unknown footprint: a commit that writes outside
// it is refused on the real path, and the worker falls back to one window at a time.
func TestWindowTargets_AFolderScopedCommitOutsideItsFolderIsRefused(t *testing.T) {
	f := newAdmissionFixture(t, "targets-scoped-violation", map[string]string{
		echoTarget + "/kustomization.yaml": kustomizationOf("default/configmaps/x.yaml"),
	})
	var asked []itypes.ResourceReference
	f.worker.resyncRecheck = func(target itypes.ResourceReference) { asked = append(asked, target) }
	bootstrapTeamB(f)
	f.writeBy("alice", "x", "x2")
	f.writeWindow(teamBEvent("bob", "b2"))
	require.Equal(t, []string{"alice", "bob"}, authorsOf(f.loop.windows.all()))
	require.Equal(t, echoTarget, footprintOf(t, f, "alice", echoTarget).folder)
	head := gitIn(t, f.worker.repoPath(), "rev-parse", "HEAD")

	// A footprint bug: team-a's index names another folder, so alice's proof says she writes there.
	ix := f.loop.footprints[itypes.NewResourceReference(echoTarget, "default")]
	require.NotNil(t, ix)
	ix.base = "elsewhere"

	f.loop.finalizeWindow(f.loop.windows.all()[0], windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)

	assert.Equal(t, head, gitIn(t, f.worker.repoPath(), "rev-parse", "HEAD"), "nothing was committed")
	assert.Empty(t, gitIn(t, f.worker.repoPath(), "status", "--porcelain"), "and the worktree was undone")
	assert.True(t, f.loop.singleWindow)
	assert.Equal(t, []itypes.ResourceReference{itypes.NewResourceReference(echoTarget, "default")}, asked)
}

// A write proven while the checkout does not hold every decided write is unknown inside its folder
// when the GitTarget's last index, at the same generation and with no reset since, reached nothing
// outside it, and unknown everywhere otherwise.
func TestWindowTargets_AnUnplannedProofKeepsTheFolderItsIndexKnew(t *testing.T) {
	f := newAdmissionFixture(t, "targets-unplanned", nil)
	target := itypes.NewResourceReference(echoTarget, "default")
	const why = "the checkout does not hold every decided write yet"
	unplanned := func() footprint {
		return f.loop.proveOn(echoTarget, "default", []Event{echoEvent("x", "x9")}, false)
	}

	delete(f.loop.footprints, target)
	got := unplanned()
	assert.True(t, got.everywhere, "no index: nothing says the folder stays inside")
	assert.Equal(t, why, got.unknown)

	planned := f.loop.proveEvents(echoTarget, "default", []Event{echoEvent("x", "x9")})
	require.True(t, planned.known())
	got = unplanned()
	assert.Equal(t, unknownIn(echoTarget, why, got.revision), got, "the index found the folder self-contained")

	f.loop.footprints[target].everywhere = true
	assert.True(t, unplanned().everywhere, "an index that reaches outside")

	f.loop.footprints[target].everywhere = false
	f.worker.checkoutResets.Add(1)
	assert.True(t, unplanned().everywhere, "a reset since the index")
}

// The causes of an unknown footprint that no folder bounds: a GitTarget that cannot be read or
// resolved, and a repository that is not checked out.
func TestWindowTargets_CausesThatReachEverywhere(t *testing.T) {
	f := newAdmissionFixture(t, "targets-everywhere", nil)

	missing := f.loop.proveEvents("no-such-target", "default", []Event{echoEvent("x", "x9")})
	assert.True(t, missing.everywhere)
	assert.Equal(t, "the GitTarget cannot be read", missing.unknown)

	rev, ok := f.loop.currentRevision(echoTarget, "default")
	require.True(t, ok)
	dotGit := filepath.Join(f.worker.repoPath(), ".git")
	require.NoError(t, os.Rename(dotGit, dotGit+"-away"))
	ix := f.loop.buildFootprintIndex(itypes.NewResourceReference(echoTarget, "default"), rev, nil)
	require.NoError(t, os.Rename(dotGit+"-away", dotGit))
	assert.True(t, ix.everywhere)
	assert.Equal(t, "the repository is not checked out", ix.unknown)
}

// discardUncommittedBootstrapIn, as a resync that changes nothing calls it: it takes back the
// bootstrap files HEAD does not hold, and the folder they made, and keeps those HEAD holds.
func TestWindowTargets_DiscardUncommittedBootstrapKeepsWhatHEADHolds(t *testing.T) {
	f := newAdmissionFixture(t, "targets-discard-bootstrap", nil)
	repo, err := gogit.PlainOpen(f.worker.repoPath())
	require.NoError(t, err)
	worktree, err := repo.Worktree()
	require.NoError(t, err)
	options := pathBootstrapOptions{Enabled: true}

	require.NoError(t, ensureBootstrapTemplateInPath(repo, "team-c", options))
	require.NoError(t, ensureBootstrapTemplateInPath(repo, echoTarget, options))
	require.NotEmpty(t, gitIn(t, f.worker.repoPath(), "status", "--porcelain"))

	require.NoError(t, discardUncommittedBootstrapIn(worktree, "team-c", options))
	require.NoError(t, discardUncommittedBootstrapIn(worktree, echoTarget, options))

	assert.Empty(t, gitIn(t, f.worker.repoPath(), "status", "--porcelain"))
	assert.NoDirExists(t, filepath.Join(f.worker.repoPath(), "team-c"))
	assert.FileExists(t, filepath.Join(f.worker.repoPath(), echoTarget, gitTargetIgnoreFileName),
		"a bootstrap file HEAD holds stays")
}

// A window of another GitTarget never holds a save's edits, so a save that finds only such a window
// open ends NoOpenWindow, not WindowMismatch: nobody else's commit took its author's work.
func TestWindowTargets_AnotherTargetsWindowIsNoMismatch(t *testing.T) {
	f := newAdmissionFixture(t, "targets-no-mismatch", nil)
	bootstrapTeamB(f)
	f.writeWindow(teamBEvent("bob", "b2"))
	serviceAttach(f.loop, attachReq("alice", time.Hour))
	require.Equal(t, []string{"bob"}, authorsOf(f.loop.windows.all()))

	forceDue(f.loop)
	f.loop.expireWaitingCommitRequests()
	f.loop.endWake(0)

	result, ok := outcome(t, f.worker)
	require.True(t, ok)
	assert.Equal(t, FinalizeNoOpenWindow, result.Outcome)
}

// A folder that reads another folder's files is unknown everywhere whatever else makes its writes
// unknown: what it reads is decided before any cause inside it. Placement settings and a missing
// bootstrap file used to be decided first, which scoped the overlay's footprint to its own folder and
// let it collect beside the base it reads.
func TestWindowTargets_AFolderThatReadsOutsideIsGlobalWhateverElseHoldsIt(t *testing.T) {
	for _, mode := range []string{"useKustomize", "placement.default", "a missing bootstrap file"} {
		t.Run(mode, func(t *testing.T) {
			f := newAdmissionFixture(t, "targets-reads-outside-"+strings.ReplaceAll(mode, " ", "-"), map[string]string{
				"team-b/kustomization.yaml":        kustomizationOf("../shared", "default/configmaps/b.yaml"),
				"team-b/default/configmaps/b.yaml": teamBDocument("b0"),
				"shared/kustomization.yaml":        kustomizationOf("cm.yaml"),
				"shared/cm.yaml":                   echoDocument("shared", "s"),
			})
			if mode == "a missing bootstrap file" {
				createGitTargetWithPruneMode(t, f.worker, "team-b", "team-b", configv1alpha3.PruneOnEvent)
			} else {
				bootstrapTeamB(f)
				bumpGitTarget(f, "team-b", func(target *configv1alpha3.GitTarget) {
					target.Spec.Placement = &configv1alpha3.GitTargetPlacementSpec{}
					if mode == "useKustomize" {
						target.Spec.Placement.UseKustomize = true
					} else {
						target.Spec.Placement.Default = "all.yaml"
					}
				})
			}
			f.writeBy("alice", "x", "x2")
			f.writeWindow(teamBEvent("bob", "b2"))

			require.Equal(t, []string{"bob"}, authorsOf(f.loop.windows.all()), "bob's write closes alice's window")
			bob := footprintOf(t, f, "bob", "team-b")
			assert.True(t, bob.everywhere)
			assert.Equal(t, "the folder reads files outside spec.path", bob.unknown)
		})
	}
}

// The ordering a base and its overlay need: alice edits the base's image in team-a, then bob edits
// the overlay in team-b twice, ending at the image the base held. Were their windows side by side,
// bob's last edit would be a no-op against the base Git holds, dropped, and alice's base edit,
// committed after, would show through the overlay. Serial, the overlay ends at bob's image.
func TestWindowTargets_AnOverlayEditLandsAfterTheBaseEditItReads(t *testing.T) {
	overlay := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: production\n" +
		"resources:\n- ../team-a\nimages:\n- name: ghcr.io/example/podinfo\n  newName: ghcr.io/example/podinfo\n"
	f := newAdmissionFixture(t, "targets-overlay-order", map[string]string{
		echoTarget + "/kustomization.yaml": kustomizationOf("deployment.yaml"),
		echoTarget + "/deployment.yaml":    overlayBaseDeploymentYAML,
		"team-b/kustomization.yaml":        overlay,
	})
	f.worker.mapper = deploymentAndConfigMapMapper()
	bumpGitTarget(f, echoTarget, func(target *configv1alpha3.GitTarget) { target.Spec.SerializeNamespace = new(bool) })
	createGitTargetWithPruneMode(t, f.worker, "team-b", "team-b", configv1alpha3.PruneOnEvent)

	base := overlayDeploymentEvent("ghcr.io/example/podinfo:6.5.0")
	base.Object.SetNamespace("default")
	base.Identifier.Namespace = "default"
	base.GitTargetName, base.GitTargetNamespace, base.Path = echoTarget, "default", echoTarget
	base.UserInfo.Username = "alice"
	f.writeWindow(base)
	for _, image := range []string{"ghcr.io/example/podinfo:6.4.0", "ghcr.io/example/podinfo:6.3.0"} {
		edit := overlayDeploymentEvent(image)
		edit.GitTargetName, edit.GitTargetNamespace, edit.Path = "team-b", "default", "team-b"
		edit.UserInfo.Username = "bob"
		f.writeWindow(edit)
	}
	require.Equal(t, []string{"bob"}, authorsOf(f.loop.windows.all()), "the overlay's write closed the base's window")

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.endWake(0)
	f.loop.pushPending()
	// The fixture's base already holds 6.3.0, so bob's last edit would render even with alice's lost:
	// her base edit must be on main, committed before bob's.
	assert.Equal(t, []string{"bob", "alice"}, splitLines(gitIn(t, f.repoDir, "log", "-2", "--format=%an", "main")),
		"alice's base commit, then bob's overlay commit")
	assert.Contains(t, f.onMain(echoTarget+"/deployment.yaml"), "image: ghcr.io/example/podinfo:6.5.0",
		"alice's base edit is published")
	resources, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).
		Run(filesys.MakeFsOnDisk(), filepath.Join(f.worker.repoPath(), "team-b"))
	require.NoError(t, err)
	rendered, err := resources.AsYaml()
	require.NoError(t, err)
	assert.Contains(t, string(rendered), "image: ghcr.io/example/podinfo:6.3.0", "bob's last overlay edit stands")
}

// On an unborn branch HEAD holds nothing, so a write that changes nothing takes back every bootstrap
// file it staged. A resync of an empty GitTarget made before the branch's first commit used to leave
// them staged, and the first commit, another GitTarget's, carried them.
func TestWindowTargets_DiscardUncommittedBootstrapOnAnUnbornBranch(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)
	options := pathBootstrapOptions{Enabled: true}
	require.NoError(t, ensureBootstrapTemplateInPath(repo, "team-c", options))
	staged, err := stagedPaths(worktree)
	require.NoError(t, err)
	require.NotEmpty(t, staged)

	require.NoError(t, discardUncommittedBootstrapIn(worktree, "team-c", options))

	staged, err = stagedPaths(worktree)
	require.NoError(t, err)
	assert.Empty(t, staged)
	assert.NoDirExists(t, filepath.Join(root, "team-c"))
}
