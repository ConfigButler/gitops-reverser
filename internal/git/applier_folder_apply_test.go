// SPDX-License-Identifier: Apache-2.0

package git

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The operator's side of folder-apply (docs/future/folder-apply-plan.md): the branch worker against a scripted
// answer, with no cluster and no applier.

// secondFolder is the second GitTarget of these tests, and its folder.
const secondFolder = "team-b"

// folderApplierOf declares, on target, a FolderApplyClaim of its own for a FolderApplier of the same name that
// answered it applies target's folder, as its reconciler would publish it.
func folderApplierOf(f *echoFixture, target string) { folderApplierLeavingOut(f, target, "") }

// folderApplierLeavingOut is folderApplierOf with a spec.ignore.
func folderApplierLeavingOut(f *echoFixture, target, ignore string) {
	f.t.Helper()
	w := f.worker
	if w.observed == nil {
		w.observed = &ObservedAppliers{}
	}
	var gt configv1alpha3.GitTarget
	require.NoError(f.t, w.Client.Get(w.ctx, keyOf(target), &gt))
	gt.Spec.ApplierClaimRef = &configv1alpha3.ApplierClaimReference{
		Kind: configv1alpha3.ApplierClaimKindFolderApply, Name: target,
	}
	require.NoError(f.t, w.Client.Update(w.ctx, &gt))
	claim := &configv1alpha3.FolderApplyClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: target},
		Spec: configv1alpha3.FolderApplyClaimSpec{
			KubeProviderRef:  meta.NamespacedObjectReference{Name: testKubeProvider},
			FolderApplierRef: meta.LocalObjectReference{Name: target},
		},
		Status: configv1alpha3.FolderApplyClaimStatus{Source: &configv1alpha3.FolderApplyClaimSource{
			Repository: w.repo.URL, Branch: "main", Path: target, Prune: true,
		}},
	}
	require.NoError(f.t, w.Client.Create(w.ctx, claim))
	declaration, err := json.Marshal(map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"namespace": "default", "name": target},
		"spec": map[string]any{"path": target, "prune": true,
			"sourceRef": map[string]any{"kind": "GitRepository", "name": target, "ignore": ignore}},
	})
	require.NoError(f.t, err)
	w.observed.Observe(claim, string(declaration), target, ApplierWriters{})
}

// twoFolders is a branch with the folders team-a and team-b, each applied by a FolderApplier of its own, and
// the documents docs holds by path.
func twoFolders(t *testing.T, slug string, docs map[string]string) *echoFixture {
	t.Helper()
	f := newEchoFixtureWith(t, slug, configv1alpha3.PruneAlways, nil, docs)
	createGitTargetWithPruneMode(t, f.worker, secondFolder, secondFolder, configv1alpha3.PruneAlways)
	folderApplierOf(f, echoTarget)
	folderApplierOf(f, secondFolder)
	f.restartLoop()
	return f
}

// stateOf is the applier of target.
func (f *echoFixture) stateOf(target string) *applierState {
	f.t.Helper()
	state := f.loop.applierOf(target, "default")
	require.NotNil(f.t, state, target)
	return state
}

// onOwner is event, of an object the FolderApplier named owner applies.
func onOwner(event Event, owner string) Event {
	event.AppliedBy = AppliedBy{Kind: configv1alpha3.ApplierKindFolderApplier, Namespace: "default", Name: owner}
	return event
}

func TestAppliedByOf_ReadsTheFolderApplierBeforeFluxsMark(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetLabels(map[string]string{fluxOwnerNameLabel: "flux", fluxOwnerNamespaceLabel: "flux-system"})
	assert.Equal(t, "Kustomization", AppliedByOf(u).Kind)
	u.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "team-a/web"})
	assert.Equal(t, AppliedBy{Kind: "FolderApplier", Namespace: "team-a", Name: "web"}, AppliedByOf(u))
	u.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "no-namespace"})
	assert.Equal(t, "Kustomization", AppliedByOf(u).Kind, "a mark that names no FolderApplier is none")
}

// Another FolderApplier took x, wrote it and then pruned it. None of that reaches this folder, live or in a
// snapshot that lists x as the other's: its file stays as it is.
func TestFolderApply_WhatAnotherFolderApplierDoesToAnObjectStaysOutOfThisFolder(t *testing.T) {
	f := newEchoFixture(t, "owned-elsewhere", configv1alpha3.PruneAlways, map[string]string{"x": "x1", "y": "y1"})
	f.withFolderApplyClaim()

	f.writeWindow(onOwner(reported("x", "theirs", alice, "uid-x", "11"), "other"))
	f.publishAny()
	assert.Equal(t, echoDocument("x", "x1"), f.onMain(echoFile("x")), "a live write")

	theirs := echoDesired("x", "theirs")
	req := &ResyncRequest{GitTargetName: echoTarget, GitTargetNamespace: "default",
		Desired: []manifestanalyzer.DesiredResource{theirs, echoDesired("y", "y1")},
		Owners: map[itypes.ResourceIdentifier]AppliedBy{
			theirs.Resource: {Kind: configv1alpha3.ApplierKindFolderApplier, Namespace: "default", Name: "other"},
		}, Result: make(chan ResyncResult, 1)}
	f.loop.applyResync(req)
	f.loop.endWake(0)
	require.NoError(t, (<-req.Result).Err)
	f.publishAny()
	assert.Equal(t, echoDocument("x", "x1"), f.onMain(echoFile("x")), "a snapshot")

	pruned := onOwner(reported("x", "theirs", alice, "uid-x", "12"), "other")
	pruned.Operation, pruned.Object = string(itypes.OperationDelete), nil
	f.writeWindow(pruned)
	f.publishAny()
	assert.Equal(t, echoDocument("x", "x1"), f.onMain(echoFile("x")), "a prune")

	own := onOwner(reported("x", "x1", alice, "uid-x2", "14"), echoTarget)
	own.Operation, own.Object = string(itypes.OperationDelete), nil
	f.writeWindow(own)
	f.publishAny()
	assert.Empty(t, f.onMain(echoFile("x")), "somebody deleting this folder's own object is mirrored")
}

// Another FolderApplier applies an object of the folder: the apply fails, and nothing else is asked of either applier.
// What this one was asked for is asked again after its backoff, as it was.
func TestFolderApply_AnObjectOfAnotherFolderApplierIsNotTakenOver(t *testing.T) {
	f, requester := reportFixture(t, "owned-by-another")
	req := startApply(t, f, requester)
	req.Report(ApplyResult{ID: req.ID, Outcome: ApplyFailed, Cause: string(protocol.CauseOwnedByAnother),
		Err: errors.New("v1/ConfigMap/default/x: applied by another: FolderApplier default/other applies it")})
	f.loop.endWake(0)
	assert.Empty(t, requester.taken())
	operation := f.echoApplier().operation
	assert.Equal(t, configv1alpha3.ApplyOperationFailed, operation.Phase)
	assert.Contains(t, operation.Message, "FolderApplier default/other applies it")

	f.echoApplier().retryAt = time.Time{}
	f.loop.endWake(0)
	again := requester.taken()
	require.Len(t, again, 1)
	assert.Equal(t, req.Commit, again[0].Commit)
	assert.Equal(t, req.Reason, again[0].Reason)
}

// The branch pushes again in the wake that takes the answer.
func TestFolderApply_TheBranchPushesAgainAtOnceAfterTheAnswer(t *testing.T) {
	f, requester := reportFixture(t, "push-after-answer")
	req := startApply(t, f, requester)
	f.writeWindow(reported("y", "y2", alice, "uid-y", "12"))
	require.True(t, f.loop.holdsPushes(time.Now()))
	answered(f, req, ApplySucceeded)
	assert.False(t, f.loop.holdsPushes(time.Now()))
	f.publishAny()
	assert.Equal(t, echoDocument("y", "y2"), f.onMain(echoFile("y")))
}

// What a FolderApplier applied before is in the way of its next apply only when it prunes.
func TestFolderApply_AnApplierThatDoesNotPruneScopesWhatItAppliesNow(t *testing.T) {
	f := twoFolders(t, "no-prune-scope", map[string]string{echoTarget + "/cm.yaml": echoDocument("x", "x1")})
	claim := f.stateOf(echoTarget).ref.ApplierClaim
	view, err := f.worker.currentView()
	require.NoError(t, err)
	const unsettled = "its last apply did not succeed"

	var stored configv1alpha3.FolderApplyClaim
	key := client.ObjectKey{Namespace: claim.Namespace, Name: claim.Name}
	require.NoError(t, f.worker.Client.Get(f.worker.ctx, key, &stored))
	assert.Equal(t, unsettled, f.worker.flushScopeOf(claim, "", unsettled, view).all, "it may delete what it applied")

	stored.Status.Source.Prune = false
	require.NoError(t, f.worker.Client.Update(f.worker.ctx, &stored))
	assert.Empty(t, f.worker.flushScopeOf(claim, "", unsettled, view).all)
}

// The build of a folder with no kustomization reads every folder below it that has one, and what those read
// from outside. A folder below one of those is that one's to read.
func TestRequestFiles_HoldWhatASubfoldersBuildReadsFromOutside(t *testing.T) {
	f := twoFolders(t, "subfolder-reads", map[string]string{
		echoTarget + "/plain.yaml":                  echoDocument("x", "x1"),
		echoTarget + "/overlay/kustomization.yaml":  "resources: [../../base]\n",
		echoTarget + "/overlay/unused/example.yaml": echoDocument("example", "e"),
		"base/kustomization.yaml":                   "resources: [cm.yaml]\n",
		"base/cm.yaml":                              echoDocument("shared", "s1"),
		"elsewhere/cm.yaml":                         echoDocument("q", "q1"),
	})
	files := f.loop.requestFiles(f.stateOf(echoTarget), f.worker.inbox.lastTip())
	require.NoError(t, files.Err)
	assert.Contains(t, files.Files, "base/kustomization.yaml")
	assert.Contains(t, files.Files, "base/cm.yaml")
	assert.Contains(t, files.Files, echoTarget+"/overlay/kustomization.yaml")
	assert.NotContains(t, files.Files, "elsewhere/cm.yaml")
	assert.NotContains(t, files.Files, echoTarget+"/overlay/unused/example.yaml", "no build reads it")
}

// An apply of a folder closes the windows of no other folder, also when the folder holds the .sops.yaml GitOps
// Reverser writes into a folder it encrypts and has no kustomization: what is applied is then known.
func TestFolderApply_ASopsConfigInThePlainFolderLeavesOtherFoldersWindowsOpen(t *testing.T) {
	f := twoFolders(t, "plain-sops", map[string]string{
		echoTarget + "/cm.yaml":    echoDocument("x", "x1"),
		echoTarget + "/.sops.yaml": "creation_rules:\n  - age: age1\n",
		echoTarget + "/README.md":  "# Web\n",
		secondFolder + "/cm.yaml":  echoDocument("z", "z1"),
	})
	claim := f.stateOf(echoTarget).ref.ApplierClaim
	view, err := f.worker.currentView()
	require.NoError(t, err)
	assert.Empty(t, f.worker.flushScopeOf(claim, f.worker.inbox.lastTip(), "", view).all)

	files := f.loop.requestFiles(f.stateOf(echoTarget), f.worker.inbox.lastTip())
	require.NoError(t, files.Err)
	assert.Equal(t, []string{echoTarget + "/cm.yaml"}, sortedKeys(files.Files), "only what is applied is sent")
	files = f.loop.requestFiles(f.stateOf(secondFolder), f.worker.inbox.lastTip())
	require.NoError(t, files.Err)
	assert.Equal(t, []string{secondFolder + "/cm.yaml"}, sortedKeys(files.Files))
}

// removeFromOutside removes a folder from main, as somebody does in another clone, and has the worker find it.
func (f *echoFixture) removeFromOutside(folder string) {
	f.t.Helper()
	gitIn(f.t, f.clone, "pull", "--quiet", "--ff-only", "origin", "main")
	gitIn(f.t, f.clone, "rm", "-r", "--quiet", folder)
	gitIn(f.t, f.clone, "commit", "--quiet", "-m", "outside: remove "+folder)
	gitIn(f.t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	f.worker.EnqueuePushNotification("")
	f.loop.handleQueueItem(<-f.worker.eventQueue)
	f.loop.endWake(0)
}

// setApplied records on target's claim that its FolderApplier applied a commit, or that it never ran.
func (f *echoFixture) setApplied(target, revision string) {
	f.t.Helper()
	var claim configv1alpha3.FolderApplyClaim
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, keyOf(target), &claim))
	claim.Status.Source.AppliedRevision = revision
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &claim))
}

// resync hands the worker a snapshot of target that holds desired, and returns how it went.
func (f *echoFixture) resync(target string, desired ...manifestanalyzer.DesiredResource) {
	f.t.Helper()
	req := &ResyncRequest{GitTargetName: target, GitTargetNamespace: "default", Desired: desired, Initial: true,
		Result: make(chan ResyncResult, 1)}
	f.loop.handleResyncRequest(req)
	f.loop.endWake(0)
	require.NoError(f.t, (<-req.Result).Err)
}

// Somebody removes a folder that was applied before. Its apply goes, and fails for that reason: nobody asks a resync to
// make the folder again, and one that comes anyway, with nothing to write, does not make it. It would be an emptied
// folder then, and everything that was applied from it deleted.
func TestFolderApply_AFolderRemovedFromGitFailsItsApplyAndIsNotMadeAgain(t *testing.T) {
	f := twoFolders(t, "folder-removed", map[string]string{
		echoTarget + "/cm.yaml": echoDocument("x", "x1"), secondFolder + "/cm.yaml": echoDocument("z", "z1"),
	})
	requester := f.worker.applyRequester.(*recordingRequester)
	f.worker.resyncRecheck = func(target itypes.ResourceReference) { t.Errorf("a resync of %s is asked for", target) }
	f.setApplied(echoTarget, f.worker.inbox.lastTip())

	f.removeFromOutside(echoTarget)

	tip := gitIn(t, f.repoDir, "rev-parse", "main")
	var asked []ApplyRequest
	for _, req := range requester.taken() {
		if req.Applier.Name == echoTarget {
			asked = append(asked, req)
		}
		report(req, ApplySucceeded)
	}
	require.Len(t, asked, 1)
	assert.Equal(t, tip, asked[0].Commit)
	var missing *FolderMissingError
	require.ErrorAs(t, asked[0].Files.Err, &missing)
	assert.Equal(t, echoTarget, missing.Folder)
	assert.Empty(t, f.stateOf(echoTarget).held)

	f.loop.endWake(0)
	f.resync(echoTarget)
	f.publishAny()
	assert.Equal(t, tip, gitIn(t, f.repoDir, "rev-parse", "main"), "no commit makes the folder")

	// An edit made in the cluster is written all the same, so the folder is back, with that object alone.
	f.writeWindow(echoEvent("x", "x2"))
	f.publishAny()
	files, err := f.worker.sourceFiles(f.worker.inbox.lastTip(), requestFolder{path: echoTarget})
	require.NoError(t, err)
	assert.Equal(t, []string{echoFile("x")}, sortedKeys(files))
}

// The folder of a new GitTarget is not in Git yet. Its FolderApplier never ran, so the apply waits for the GitTarget's
// resync to make the folder, as for Flux and Argo CD, and fails nothing.
func TestFolderApply_TheFolderOfANewGitTargetIsMadeBeforeItsFirstApply(t *testing.T) {
	f := twoFolders(t, "folder-new", map[string]string{secondFolder + "/cm.yaml": echoDocument("z", "z1")})
	requester := f.worker.applyRequester.(*recordingRequester)
	var asked []itypes.ResourceReference
	f.worker.resyncRecheck = func(target itypes.ResourceReference) { asked = append(asked, target) }
	f.stateOf(echoTarget).foreign = true
	f.loop.endWake(0)
	assert.Empty(t, requester.taken())
	assert.Contains(t, f.stateOf(echoTarget).held, "is not on the branch")
	assert.Equal(t, []itypes.ResourceReference{itypes.NewResourceReference(echoTarget, "default")}, asked)

	f.resync(echoTarget)
	f.publishAny()
	f.loop.endWake(0)
	sent := requester.taken()
	require.Len(t, sent, 1)
	require.NoError(t, sent[0].Files.Err)
	assert.NotNil(t, sent[0].Files.Files)
	assert.Empty(t, sent[0].Files.Files, "a README.md is nothing to build")
}

// The folder is made only for an applier that is known never to have run: while the claim has not read its
// FolderApplier, or records an apply, there may be objects that an emptied folder would have deleted.
func TestCreatesFolder_OnlyBeforeTheFirstApplyOfAFolderApplier(t *testing.T) {
	source := func(applied, attempted string) *configv1alpha3.FolderApplyClaimSource {
		return &configv1alpha3.FolderApplyClaimSource{
			Repository: "r", Branch: "main", AppliedRevision: applied, AttemptedRevision: attempted}
	}
	for name, tc := range map[string]struct {
		status configv1alpha3.FolderApplyClaimStatus
		want   bool
	}{
		"not read yet":    {},
		"it never ran":    {status: configv1alpha3.FolderApplyClaimStatus{Source: source("", "")}, want: true},
		"it applied":      {status: configv1alpha3.FolderApplyClaimStatus{Source: source("c1", "")}},
		"an apply failed": {status: configv1alpha3.FolderApplyClaimStatus{Source: source("", "c1")}},
		"one was asked for, and the claim did not read it back yet": {status: configv1alpha3.FolderApplyClaimStatus{
			Source: source("", ""), Operation: &configv1alpha3.ApplyOperation{Commit: "c1"}}},
	} {
		assert.Equal(t, tc.want, createsFolder(&configv1alpha3.FolderApplyClaim{Status: tc.status}), name)
	}
	assert.True(t, createsFolder(&configv1alpha3.FluxClaim{}))
	assert.True(t, createsFolder(&configv1alpha3.ArgoCDClaim{}))
}

// saveOf is a save by alice of team-a's folder that closes its window the moment it attaches.
func saveOf() *AttachCommitRequest {
	save := attachReq(alice, time.Hour)
	save.Name, save.UID, save.GitTargetName, save.MaxDuration = "save", "uid-save", echoTarget, 0
	save.Message = "save"
	save.Attribution = AttributionResolved
	return save
}

func (f *echoFixture) saved() (FinalizeResult, bool) {
	return f.worker.LookupCommitRequestOutcome("default", "save", "uid-save")
}

// Two edits and a save are made while an apply runs. The save waits for the apply to end, whatever the controller
// thinks of how long that takes, and then takes both edits in one commit.
func TestFolderApply_TwoEditsAndASaveDuringAnApplyEndInOneCommit(t *testing.T) {
	f, requester := reportFixture(t, "save-during-apply")
	req := startApply(t, f, requester)
	before := gitIn(t, f.repoDir, "rev-parse", "main")

	f.writeWindow(reported("x", "x2", alice, "uid-x", "11"), reported("y", "y2", alice, "uid-y", "12"))
	serviceAttach(f.loop, saveOf())
	assert.Equal(t, PhaseWaitingForApply, f.worker.LookupCommitRequestPhase("default", "save", "uid-save"))
	serviceAttach(f.loop, saveOf())
	f.loop.handleWithdrawCommitRequest(saveOf())
	_, done := f.saved()
	require.False(t, done)

	answered(f, req, ApplySucceeded)
	f.loop.endWake(0)
	result, done := f.saved()
	require.True(t, done)
	require.NoError(t, result.Err)
	assert.Equal(t, FinalizeCommitted, result.Outcome)
	assert.ElementsMatch(t, []string{echoFile("x"), echoFile("y")}, f.changedSince(before))
	assert.Equal(t, "save", gitIn(t, f.repoDir, "log", "-1", "--format=%s", "main"))
	assert.Equal(t, before, gitIn(t, f.repoDir, "rev-parse", "main~1"), "one commit")
	assert.Empty(t, f.loop.savesWaiting)
}

// A save with nothing to save waits for its apply and then its attachTimeout, counted from there.
func TestFolderApply_ASavesAttachTimeoutCountsFromTheEndOfTheApply(t *testing.T) {
	f, requester := reportFixture(t, "save-timeout")
	now := time.Now()
	f.worker.clock = func() time.Time { return now }
	req := startApply(t, f, requester)
	save := saveOf()
	save.AttachTimeout = time.Minute
	serviceAttach(f.loop, save)
	now = now.Add(2 * time.Minute)
	answered(f, req, ApplySucceeded)
	f.loop.handleWithdrawCommitRequest(save)
	assert.Equal(t, PhaseWaitingForWindow, f.worker.LookupCommitRequestPhase("default", "save", "uid-save"))
	now = now.Add(time.Minute)
	f.loop.endWake(0)
	result, done := f.saved()
	require.True(t, done)
	assert.Equal(t, FinalizeNoOpenWindow, result.Outcome)
}
