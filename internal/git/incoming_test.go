// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// Commits arriving from the remote while the branch is busy (incoming.go), driven in a worker over a
// real Git server: two GitTargets, teams/a and teams/b, each naming a FluxClaim that observed the
// Kustomization it holds applying this repository, declared in clusters/kind/sync.yaml.

// teamsFixture is a worker serving GitTargets team-a (teams/a) and team-b (teams/b), whose claims
// hold the Kustomizations kustomizations names, and an outside clone to push from.
type teamsFixture struct {
	*echoFixture

	requester *recordingRequester
}

// teamsKustomization is one Kustomization of the fixture's tree: its name, the folder it applies, and
// the GitTargets whose claims hold it.
type teamsKustomization struct {
	name, path string
	targets    []string
	// undeclared leaves it out of the repository: only its cluster holds it.
	undeclared bool
}

// manifest is the Kustomization as its cluster runs it.
func (k teamsKustomization) manifest() string {
	return fmt.Sprintf("apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n"+
		"  name: %s\n  namespace: default\nspec:\n  path: %s\n  sourceRef:\n    kind: GitRepository\n"+
		"    name: self\n    namespace: flux-system\n", k.name, k.path)
}

func teamFile(target, name string) string {
	return "teams/" + strings.TrimPrefix(target, "team-") + "/default/configmaps/" + name + ".yaml"
}

// teamEvent is a live update of the ConfigMap name of target to value, by author.
func teamEvent(target, author, name, value string) Event {
	event := configMapTargetEvent(name, author, target)
	event.Operation = string(itypes.OperationUpdate)
	event.Object.Object["data"] = map[string]any{"key": value}
	return event
}

func newTeamsFixture(t *testing.T, slug string, kustomizations ...teamsKustomization) *teamsFixture {
	t.Helper()
	files := map[string]string{
		teamFile("team-a", "x"):  echoDocument("x", "x1"),
		teamFile("team-a", "z"):  echoDocument("z", "z1"),
		teamFile("team-b", "b1"): echoDocument("b1", "b10"),
		teamFile("team-b", "b2"): echoDocument("b2", "b20"),
	}
	f := newEchoFixtureWith(t, slug, configv1alpha3.PruneOnEvent, nil, files)
	var sync strings.Builder
	fmt.Fprintf(&sync, "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: self\n"+
		"  namespace: flux-system\nspec:\n  url: %s\n  ref:\n    branch: main\n", f.worker.repo.URL)
	for _, k := range kustomizations {
		if !k.undeclared {
			sync.WriteString("---\n" + k.manifest())
		}
	}
	tf := &teamsFixture{echoFixture: f}
	tf.pushFile("clusters/kind/sync.yaml", sync.String())
	require.NoError(t, f.worker.Client.Delete(f.worker.ctx, &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: echoTarget, Namespace: "default"},
	}))
	createGitTargetWithPruneMode(t, f.worker, "team-a", "teams/a", configv1alpha3.PruneOnEvent)
	createGitTargetWithPruneMode(t, f.worker, "team-b", "teams/b", configv1alpha3.PruneOnEvent)
	for _, k := range kustomizations {
		for _, target := range k.targets {
			tf.nameObservedClaim(target, k)
		}
	}
	tf.requester = &recordingRequester{manual: true}
	f.worker.applyRequester = tf.requester
	f.loop.stopTimers()
	f.loop = newBranchWorkerEventLoop(f.worker, time.Hour)
	t.Cleanup(f.loop.stopTimers)
	require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	f.loop.followRecordedOperations(time.Now())
	f.worker.inbox.take()
	// The startup converge is taken as answered: each applier applied the tip the worker starts on.
	for _, state := range f.loop.appliers {
		state.converge = false
		state.appliedRevision = "main@sha1:" + f.worker.inbox.lastTip()
	}
	holdPushes(f.loop)
	return tf
}

// nameObservedClaim makes target name a FluxClaim of its own name holding k, observed applying this
// repository's main at k's path.
func (f *teamsFixture) nameObservedClaim(target string, k teamsKustomization) {
	f.t.Helper()
	claimName := target + "-claim"
	claim := fluxClaim(claimName, func(c *configv1alpha3.FluxClaim) {
		c.Namespace = "default"
		c.Spec.KustomizationRef = meta.NamespacedObjectReference{Name: k.name}
	})
	// The fake client keeps the status a claim is created with: it serves no status subresource.
	claim.Status.Source = &configv1alpha3.FluxClaimSource{
		GitRepository: meta.NamespacedObjectReference{Namespace: "flux-system", Name: "self"},
		URL:           f.worker.repo.URL, Branch: "main", Path: k.path,
	}
	require.NoError(f.t, f.worker.Client.Create(f.worker.ctx, claim))
	var gt configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, client.ObjectKey{Namespace: "default", Name: target}, &gt))
	gt.Spec.ApplierClaimRef = testApplier(claimName)
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &gt))
}

// pushFile commits one file to main from the outside clone.
func (f *teamsFixture) pushFile(path, content string) {
	f.t.Helper()
	gitIn(f.t, f.clone, "pull", "--quiet", "--ff-only", "origin", "main")
	full := filepath.Join(f.clone, path)
	require.NoError(f.t, os.MkdirAll(filepath.Dir(full), 0o750))
	require.NoError(f.t, os.WriteFile(full, []byte(content), 0o600))
	gitIn(f.t, f.clone, "add", path)
	gitIn(f.t, f.clone, "commit", "--quiet", "-m", "outside: "+path)
	gitIn(f.t, f.clone, "push", "--quiet", "origin", "HEAD:main")
}

// write sends one live write, which opens or joins its author's window.
func (f *teamsFixture) write(events ...Event) {
	f.loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: events}})
	f.loop.endWake(0)
}

// hint delivers a Git host's report of a push, and ends the wake.
func (f *teamsFixture) hint() {
	f.worker.EnqueuePushNotification("")
	item := <-f.worker.eventQueue
	f.loop.endWake(f.loop.dispatch(item))
}

// windowOf is the open window of target, or nil.
func (f *teamsFixture) windowOf(target string) *openWindow {
	for _, w := range f.loop.windows.all() {
		if w.GitTarget == target {
			return w
		}
	}
	return nil
}

// appliersAsked is the Kustomizations the requests taken ask, by name, with their reasons.
func appliersAsked(requests []ApplyRequest) map[string]configv1alpha3.ApplyReason {
	out := map[string]configv1alpha3.ApplyReason{}
	for _, req := range requests {
		out[req.Applier.Name] = req.Reason
	}
	return out
}

var separateTeams = []teamsKustomization{
	{name: "apps-a", path: "./teams/a", targets: []string{"team-a"}},
	{name: "apps-b", path: "./teams/b", targets: []string{"team-b"}},
}

// TestIncoming_APushToOneTeamsFolderLeavesTheOtherTeamsWindowOpen: a push to team-a's folder affects
// the Kustomization that applies it, which would overwrite alice's live edit of x, so her window
// closes and is published before the apply is asked for, with a ForeignCommit to that applier alone.
// Bob's window in team-b's folder stays open: neither the push nor the apply reaches it, and his edit
// is published whole when his window closes, once the apply ended.
func TestIncoming_APushToOneTeamsFolderLeavesTheOtherTeamsWindowOpen(t *testing.T) {
	f := newTeamsFixture(t, "incoming-one-team", separateTeams...)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	require.NotNil(t, f.windowOf("team-a"))
	require.NotNil(t, f.windowOf("team-b"))

	f.pushFile(teamFile("team-a", "z"), echoDocument("z", "z-outside"))
	f.hint()

	assert.Nil(t, f.windowOf("team-a"), "alice's window closed for the push")
	assert.NotNil(t, f.windowOf("team-b"), "bob's window is left open")
	asked := appliersAsked(f.requester.taken())
	assert.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-a": configv1alpha3.ApplyReasonForeignCommit}, asked,
		"the push asks only the applier it reaches")
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(teamFile("team-a", "x")), "alice's edit is published first")
	assert.Equal(t, echoDocument("z", "z-outside"), f.onMain(teamFile("team-a", "z")), "on top of the push")

	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonIdleTimeout)
	f.loop.pushPending()
	assert.Equal(t, echoDocument("b1", "b10"), f.onMain(teamFile("team-b", "b1")),
		"nothing is pushed while the apply runs")

	f.endApplies(ApplySucceeded)
	f.loop.pushPending()
	assert.Equal(t, echoDocument("b1", "b11"), f.onMain(teamFile("team-b", "b1")), "bob's edit is published whole")
}

// endApplies reports every apply out as ended with outcome, and runs the wake that settles them.
func (f *teamsFixture) endApplies(outcome ApplyOutcome) {
	f.t.Helper()
	for _, req := range f.requester.taken() {
		report(req, outcome)
	}
	for _, state := range f.loop.appliers {
		if state.inflight != nil {
			f.loop.w.inbox.addResult(ApplyResult{ID: state.inflight.id, Outcome: outcome})
		}
	}
	f.loop.endWake(0)
}

// undeclaredTeams are separateTeams' Kustomizations, held by their cluster and declared nowhere in the
// repository: a platform applies its customers' folders this way.
var undeclaredTeams = []teamsKustomization{
	{name: "apps-a", path: "./teams/a", targets: []string{"team-a"}, undeclared: true},
	{name: "apps-b", path: "./teams/b", targets: []string{"team-b"}, undeclared: true},
}

// readByTheirClaims records what each team's claim read of its Kustomization, as the claim reconciler
// does.
func (f *teamsFixture) readByTheirClaims(kustomizations []teamsKustomization) {
	f.t.Helper()
	f.worker.observed = &ObservedAppliers{}
	f.observe(kustomizations)
}

// observe records another reading of each team's Kustomization by its claim.
func (f *teamsFixture) observe(kustomizations []teamsKustomization) {
	f.t.Helper()
	for _, k := range kustomizations {
		obj := &unstructured.Unstructured{}
		require.NoError(f.t, yaml.Unmarshal([]byte(k.manifest()), &obj.Object))
		for _, target := range k.targets {
			var claim configv1alpha3.FluxClaim
			key := client.ObjectKey{Namespace: "default", Name: target + "-claim"}
			require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, key, &claim))
			f.worker.observed.Observe(&claim, depgraph.DeclarationOf(obj), k.path)
		}
	}
}

// TestIncoming_APushToTheApplicationsSourceLeavesEveryWindowOpen: no team's Kustomization is declared
// in the repository, and somebody pushes to the application's source beside the folders they apply. No
// applier applies it, so nobody's window closes and nothing is applied. Before the claims read their
// Kustomizations, what they apply is unknown, and the same push closes both windows.
func TestIncoming_APushToTheApplicationsSourceLeavesEveryWindowOpen(t *testing.T) {
	for _, read := range []bool{true, false} {
		t.Run(fmt.Sprintf("the claims read their appliers: %t", read), func(t *testing.T) {
			f := newTeamsFixture(t, fmt.Sprintf("incoming-source-%t", read), undeclaredTeams...)
			if read {
				f.readByTheirClaims(undeclaredTeams)
			}
			f.write(teamEvent("team-a", "alice", "x", "x2"))
			f.write(teamEvent("team-b", "bob", "b1", "b11"))

			f.pushFile("src/main.go", "package main\n")
			f.hint()

			assert.Equal(t, read, f.windowOf("team-a") != nil, "alice's window is open")
			assert.Equal(t, read, f.windowOf("team-b") != nil, "bob's window is open")
			assert.Equal(t, read, len(f.requester.taken()) == 0, "nothing is applied")
		})
	}
}

// TestIncoming_AnUndeclaredApplierClosesOnlyTheWindowsItOverwrites is
// TestIncoming_APushToOneTeamsFolderLeavesTheOtherTeamsWindowOpen for Kustomizations the repository
// does not declare.
func TestIncoming_AnUndeclaredApplierClosesOnlyTheWindowsItOverwrites(t *testing.T) {
	f := newTeamsFixture(t, "incoming-undeclared", undeclaredTeams...)
	f.readByTheirClaims(undeclaredTeams)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))

	f.pushFile(teamFile("team-a", "z"), echoDocument("z", "z-outside"))
	f.hint()

	assert.Nil(t, f.windowOf("team-a"), "alice's window closed for the push")
	assert.NotNil(t, f.windowOf("team-b"), "bob's window is left open")
	assert.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-a": configv1alpha3.ApplyReasonForeignCommit},
		appliersAsked(f.requester.taken()), "the push asks only the applier it reaches")
}

// TestIncoming_ASharedApplierClosesTheWindowOfEveryFolderItApplies: one Kustomization applies both
// teams' folders. A push to team-a's folder affects it, and its apply would overwrite bob's live edit
// in team-b's folder too: bob's window closes, and his edit is in the commit the apply is asked for.
func TestIncoming_ASharedApplierClosesTheWindowOfEveryFolderItApplies(t *testing.T) {
	f := newTeamsFixture(t, "incoming-shared", teamsKustomization{
		name: "teams", path: "./teams", targets: []string{"team-a", "team-b"},
	})
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	require.NotNil(t, f.windowOf("team-b"))

	f.pushFile(teamFile("team-a", "z"), echoDocument("z", "z-outside"))
	f.hint()

	assert.Nil(t, f.windowOf("team-b"), "bob's window closed: the shared applier overwrites his folder")
	requests := f.requester.taken()
	require.Len(t, requests, 1)
	assert.Equal(t, configv1alpha3.ApplyReasonForeignCommit, requests[0].Reason)
	assert.Equal(t, gitIn(t, f.repoDir, "rev-parse", "main"), requests[0].Commit)
	assert.Equal(t, echoDocument("b1", "b11"), f.onMain(teamFile("team-b", "b1")),
		"bob's edit is in the commit the apply is asked for")
}

// TestIncoming_PushesReportedTogetherAreOneDelta: two pushes, to both folders, reported before the
// worker looks, are one look and one delta: both appliers are affected, and both windows close.
func TestIncoming_PushesReportedTogetherAreOneDelta(t *testing.T) {
	f := newTeamsFixture(t, "incoming-coalesced", separateTeams...)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))

	f.pushFile(teamFile("team-a", "z"), echoDocument("z", "z-outside"))
	f.worker.EnqueuePushNotification("")
	f.pushFile(teamFile("team-b", "b2"), echoDocument("b2", "b2-outside"))
	f.worker.EnqueuePushNotification("")
	require.Len(t, f.worker.eventQueue, 1, "the second report folds into the look the first queued")
	item := <-f.worker.eventQueue
	f.loop.endWake(f.loop.dispatch(item))

	assert.Empty(t, f.loop.windows.all(), "both windows closed")
	// Both Kustomizations apply one GitRepository, which has one operation at a time: apps-a is asked
	// first, and apps-b once apps-a's apply ends.
	first := f.requester.taken()
	require.Len(t, first, 1)
	assert.Equal(t, configv1alpha3.ApplyReasonForeignCommit, first[0].Reason)
	first[0].Report(ApplyResult{ID: first[0].ID, Outcome: ApplySucceeded, AppliedRevision: first[0].Commit})
	f.loop.endWake(0)
	second := f.requester.taken()
	require.Len(t, second, 1)
	assert.Equal(t, configv1alpha3.ApplyReasonForeignCommit, second[0].Reason)
	assert.ElementsMatch(t, []string{"apps-a", "apps-b"}, []string{first[0].Applier.Name, second[0].Applier.Name})
}

// TestIncoming_APushThatCannotBeFetchedClosesEveryWindow: the remote cannot be reached when the push
// is reported, so what it changed is not known: every window closes, as before the worker inspected
// pushes. The move is found by the publication, and inspected then.
func TestIncoming_APushThatCannotBeFetchedClosesEveryWindow(t *testing.T) {
	f := newTeamsFixture(t, "incoming-unfetched", separateTeams...)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	outage := injectOutage(t)

	f.pushFile(teamFile("team-a", "z"), echoDocument("z", "z-outside"))
	outage.down = true
	f.hint()

	assert.Empty(t, f.loop.windows.all(), "every window closed")
	assert.Empty(t, f.requester.taken(), "nothing observed, nothing asked")

	outage.down = false
	f.loop.pushPending()
	f.loop.endWake(0)
	assert.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-a": configv1alpha3.ApplyReasonForeignCommit},
		appliersAsked(f.requester.taken()), "the publication found the move, and it reaches team-a's applier alone")
}

// TestIncoming_AnApplyDueLeavesTheWindowsItDoesNotOverwriteOpen: a Repair comes due for team-a's
// applier. Its apply overwrites alice's folder, not bob's, so the flush closes alice's window alone.
func TestIncoming_AnApplyDueLeavesTheWindowsItDoesNotOverwriteOpen(t *testing.T) {
	f := newTeamsFixture(t, "incoming-flush", separateTeams...)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))

	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)

	assert.Nil(t, f.windowOf("team-a"), "the flush closed alice's window")
	assert.NotNil(t, f.windowOf("team-b"), "and left bob's open")
	assert.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-a": configv1alpha3.ApplyReasonRepair},
		appliersAsked(f.requester.taken()))
}

// TestIncoming_ACommitOfTheWorkersOwnIsNotPartOfTheMove: bob's earlier window is committed and held
// back by the push cooldown when a push to team-a's folder arrives. The move is the remote's alone,
// from the tip the worker observed to the new one, so it does not reach team-b's applier through
// bob's commit: bob's open window stays open, and only team-a's applier is asked.
func TestIncoming_ACommitOfTheWorkersOwnIsNotPartOfTheMove(t *testing.T) {
	f := newTeamsFixture(t, "incoming-local", separateTeams...)
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	require.Len(t, f.loop.pendingWrites, 1, "bob's commit waits for the cooldown")
	f.write(teamEvent("team-b", "bob", "b2", "b21"))
	f.write(teamEvent("team-a", "alice", "x", "x2"))

	f.pushFile(teamFile("team-a", "z"), echoDocument("z", "z-outside"))
	f.hint()

	assert.Nil(t, f.windowOf("team-a"))
	assert.NotNil(t, f.windowOf("team-b"), "bob's open window stays open")
	assert.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-a": configv1alpha3.ApplyReasonForeignCommit},
		appliersAsked(f.requester.taken()))
	assert.Equal(t, echoDocument("b1", "b11"), f.onMain(teamFile("team-b", "b1")),
		"the flush published bob's commit, replayed onto the push")
}

// TestIncoming_AMoveThePublicationFindsIsReadBeforeTheApplyGoes: a Repair comes due for team-a's
// applier, and the flush leaves bob's window open: team-a's folder does not hold his object. The
// publication of alice's window is rejected by a push nobody reported, which adds bob's object to
// team-a's folder, and replays onto it. The apply goes for that tip, which overwrites bob's live
// edit: his window closes before the attempt is sent.
func TestIncoming_AMoveThePublicationFindsIsReadBeforeTheApplyGoes(t *testing.T) {
	f := newTeamsFixture(t, "incoming-flush-replayed", separateTeams...)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	f.pushFile(teamFile("team-a", "b1"), echoDocument("b1", "b10"))

	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)

	requests := f.requester.taken()
	require.Len(t, requests, 1)
	require.Equal(t, "apps-a", requests[0].Applier.Name)
	require.Equal(t, echoDocument("b1", "b10"), f.onMain(teamFile("team-a", "b1")), "the attempt applies the push")
	assert.Nil(t, f.windowOf("team-b"), "the apply of the replayed tip overwrites bob's live edit")
}

// TestIncoming_APruningApplyClosesTheWindowsOfWhatItAppliedLast: one Kustomization applies both
// teams' folders. A push nobody reported deletes bob's object from team-b's folder; alice's
// publication is rejected by it and replays onto it. The ForeignCommit's apply prunes what the
// applier applied last and the new tip no longer holds, bob's object among it, though the checkout's
// tree no longer has it: his window closes.
func TestIncoming_APruningApplyClosesTheWindowsOfWhatItAppliedLast(t *testing.T) {
	f := newTeamsFixture(t, "incoming-prune", teamsKustomization{
		name: "teams", path: "./teams", targets: []string{"team-a", "team-b"},
	})
	require.True(t, revisionNamesCommit(f.appliersNamed("teams").appliedRevision, f.worker.inbox.lastTip()),
		"the applier last applied the tip before the removal")
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	gitIn(t, f.clone, "pull", "--quiet", "--ff-only", "origin", "main")
	gitIn(t, f.clone, "rm", "--quiet", teamFile("team-b", "b1"))
	gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: remove b1")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")

	f.loop.finalizeWindow(f.windowOf("team-a"), windowFinalizeReasonIdleTimeout)
	f.loop.pushPending()
	f.loop.endWake(0)

	requests := f.requester.taken()
	require.Len(t, requests, 1)
	assert.Equal(t, "teams", requests[0].Applier.Name)
	assert.Equal(t, configv1alpha3.ApplyReasonForeignCommit, requests[0].Reason)
	assert.Nil(t, f.windowOf("team-b"), "the apply prunes bob's object, which his window edits")
}

// TestIncoming_AnApplierWhoseLastApplyIsNotKnownClosesEveryWindow: what team-a's applier applied last
// is not known, so neither is what its apply prunes: the flush for its Repair closes bob's window too.
func TestIncoming_AnApplierWhoseLastApplyIsNotKnownClosesEveryWindow(t *testing.T) {
	f := newTeamsFixture(t, "incoming-applied-unknown", separateTeams...)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))

	f.appliersNamed("apps-a").appliedRevision = ""
	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)

	assert.Empty(t, f.loop.windows.all(), "every window closed")
	assert.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-a": configv1alpha3.ApplyReasonRepair},
		appliersAsked(f.requester.taken()))
}

// TestIncoming_AnApplyPrunesWhatTheCommitItAppliedLastHeld: a push put bob's object b3 in team-a's
// folder, and a later one moved it to team-b's, where bob edits it. Team-a's applier is due for a
// Repair. Had it last applied the commit between the two pushes, its apply of the tip prunes b3,
// though neither the checkout's tree nor the last push puts b3 in team-a's folder: bob's window
// closes. Had it applied the tip, it prunes nothing of bob's, and his window stays open.
func TestIncoming_AnApplyPrunesWhatTheCommitItAppliedLastHeld(t *testing.T) {
	for _, tc := range []struct {
		name         string
		appliedFirst bool
		closes       bool
	}{
		{name: "applied the commit that put b3 in team-a's folder", appliedFirst: true, closes: true},
		{name: "applied the tip", appliedFirst: false, closes: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTeamsFixture(t, "incoming-applied-older", separateTeams...)
			f.pushFile(teamFile("team-a", "b3"), echoDocument("b3", "b30"))
			require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
			first := f.worker.inbox.lastTip()
			gitIn(t, f.clone, "mv", teamFile("team-a", "b3"), teamFile("team-b", "b3"))
			gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: move b3 to team-b")
			gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
			require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
			f.worker.inbox.take()
			applied := f.worker.inbox.lastTip()
			if tc.appliedFirst {
				applied = first
			}
			f.appliersNamed("apps-a").appliedRevision = "main@sha1:" + applied
			f.write(teamEvent("team-b", "bob", "b3", "b31"))
			require.NotNil(t, f.windowOf("team-b"))

			f.appliersNamed("apps-a").repair = true
			f.loop.endWake(0)

			assert.Equal(t, map[string]configv1alpha3.ApplyReason{"apps-a": configv1alpha3.ApplyReasonRepair},
				appliersAsked(f.requester.taken()))
			assert.Equal(t, tc.closes, f.windowOf("team-b") == nil, "bob's window closed")
		})
	}
}

// TestIncoming_AnApplyOfARevisionTheFlushDidNotCheckIsWithheldOverASparedWindow: a Repair comes due
// for team-a's applier, and the flush leaves bob's window open: the tip it is sent for puts nothing of
// his in team-a's folder. Before the applier reconciles, a push nobody reported adds bob's object to
// team-a's folder, and the applier applies that revision. Its write of bob's object, over his
// unpublished edit, is the apply arriving late, from another folder's applier: it is withheld, bob's
// window keeps his edit, and a Repair puts it back once it is published.
func TestIncoming_AnApplyOfARevisionTheFlushDidNotCheckIsWithheldOverASparedWindow(t *testing.T) {
	f := newTeamsFixture(t, "incoming-unchecked-revision", separateTeams...)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))

	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)
	require.Len(t, f.requester.taken(), 1)
	require.NotNil(t, f.windowOf("team-b"), "the flush spares bob's window")
	f.pushFile(teamFile("team-a", "b1"), echoDocument("b1", "b10"))

	over := teamEvent("team-b", "bob", "b1", "b10")
	over.LastFieldManagers = []string{FluxFieldManager}
	over.LastFieldManagedAt = time.Now().Add(time.Hour)
	assert.True(t, f.loop.withholdLateApply(over), "the apply over bob's unpublished edit is withheld")
	assert.True(t, f.appliersNamed("apps-a").repair, "a Repair of the applier whose apply it was")
	assert.True(t, f.appliersNamed("apps-b").repair, "and of the applier of bob's folder, which shares its manager")

	// An object nobody edited is the apply landing, from whichever applier: mirrored as before.
	landing := teamEvent("team-b", "bob", "b2", "b20")
	landing.LastFieldManagers = []string{FluxFieldManager}
	landing.LastFieldManagedAt = time.Now().Add(time.Hour)
	assert.False(t, f.loop.withholdLateApply(landing), "an object of bob's folder nobody edited")

	// Bob edits another field of b1. The live object still holds the reverted value, which the
	// withheld record keeps out of Git: both of his edits are published.
	next := teamEvent("team-b", "bob", "b1", "b10")
	next.Object.Object["data"] = map[string]any{"key": "b10", "other": "o1"}
	f.write(next)
	if w := f.windowOf("team-b"); w != nil {
		f.loop.finalizeWindow(w, windowFinalizeReasonIdleTimeout)
	}
	f.loop.pushPending()
	published := f.onMain(teamFile("team-b", "b1"))
	assert.Contains(t, published, "key: b11", "bob's first edit survives the withheld apply")
	assert.Contains(t, published, "other: o1", "and his second edit is published")
}

// TestIncoming_AnEditMadeWhileAnApplyIsOutIsWithheldFromAnyApplier: an edit to team-b's folder made
// after team-a's applier was sent is in no commit that applier applies. Should the revision it applies
// hold the object, its write over the edit is withheld like one of team-b's own applier.
func TestIncoming_AnEditMadeWhileAnApplyIsOutIsWithheldFromAnyApplier(t *testing.T) {
	f := newTeamsFixture(t, "incoming-edit-during-apply", separateTeams...)
	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)
	require.Len(t, f.requester.taken(), 1)

	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	over := teamEvent("team-b", "bob", "b1", "b10")
	over.LastFieldManagers = []string{FluxFieldManager}
	over.LastFieldManagedAt = time.Now().Add(time.Hour)
	assert.True(t, f.loop.withholdLateApply(over), "the apply over bob's edit is withheld")
	assert.True(t, f.appliersNamed("apps-a").repair)
}

// TestIncoming_AnEditInOneClusterLeavesAnotherClustersApplyAlone: team-a mirrors production and
// team-b staging, both on one branch, and both clusters hold a ConfigMap x. Alice edits production's
// x while apps-a's apply is out. Flux's write of staging's x is not apps-a's: apps-a applies to
// production alone, and staging's x is another object. It is mirrored, nobody is asked for a Repair,
// and the record of alice's edit keeps no accepted version of staging's x. The same write in
// production is the apply arriving late over her edit, and is withheld.
func TestIncoming_AnEditInOneClusterLeavesAnotherClustersApplyAlone(t *testing.T) {
	f := newTeamsFixture(t, "incoming-two-clusters", separateTeams...)
	f.setCluster("team-a", "production")
	f.setCluster("team-b", "staging")
	inCluster := func(event Event, provider string) Event {
		event.SourceCluster = "default/" + provider
		return event
	}
	byFlux := func(event Event) Event {
		event.LastFieldManagers = []string{FluxFieldManager}
		event.LastFieldManagedAt = time.Now().Add(time.Hour)
		return event
	}
	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)
	require.Len(t, f.requester.taken(), 1)
	f.write(inCluster(teamEvent("team-a", "alice", "x", "x2"), "production"))

	staging := byFlux(inCluster(teamEvent("team-b", "bob", "x", "x-staging"), "staging"))
	assert.False(t, f.loop.withholdLateApply(staging), "staging's x is not the object alice edited")
	assert.False(t, f.appliersNamed("apps-a").repair, "no Repair of production's applier")
	assert.False(t, f.appliersNamed("apps-b").repair, "nor of staging's")

	f.loop.keepAccepted(staging)
	f.loop.forgetAccepted(time.Now())
	assert.NotContains(t, f.loop.accepted, withheldKeyOf(staging),
		"the record of alice's edit keeps no accepted version of staging's x")

	production := byFlux(inCluster(teamEvent("team-a", "alice", "x", "x1"), "production"))
	assert.True(t, f.loop.withholdLateApply(production), "production's apply over alice's edit is withheld")
}

// TestIncoming_AFlushReadsWhatTheApplierReportsItAppliedLast: this worker saw no apply of team-a's
// applier end, so it reads the revision the applier's own status names, as its claim publishes it.
// Naming the tip, the apply prunes nothing of bob's, and his window stays open; naming a commit the
// checkout does not hold, what the apply prunes is not known, and every window closes.
func TestIncoming_AFlushReadsWhatTheApplierReportsItAppliedLast(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied func(f *teamsFixture) string
		closes  bool
	}{
		{name: "the tip", applied: func(f *teamsFixture) string { return "main@sha1:" + f.worker.inbox.lastTip() }},
		{name: "a commit the checkout does not hold", closes: true,
			applied: func(*teamsFixture) string { return "main@sha1:" + strings.Repeat("e", 40) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTeamsFixture(t, "incoming-applier-status", separateTeams...)
			f.write(teamEvent("team-a", "alice", "x", "x2"))
			f.write(teamEvent("team-b", "bob", "b1", "b11"))
			applied := tc.applied(f)
			f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) { c.Status.Source.AppliedRevision = applied })

			f.appliersNamed("apps-a").appliedRevision = ""
			f.appliersNamed("apps-a").repair = true
			f.loop.endWake(0)

			assert.Nil(t, f.windowOf("team-a"))
			assert.Equal(t, tc.closes, f.windowOf("team-b") == nil, "bob's window closed")
		})
	}
}

// TestIncoming_AFlushReadsBothWhatItSawAndWhatTheApplierReports: this worker saw team-a's applier
// apply the tip, but its claim reports the applier applied the commit that put b3 in team-a's folder
// since, as an Argo CD sync started by hand would. A push moved b3 to team-b's folder, where bob edits
// it. The Repair's apply prunes b3, which only the reported commit holds: bob's window closes.
func TestIncoming_AFlushReadsBothWhatItSawAndWhatTheApplierReports(t *testing.T) {
	f := newTeamsFixture(t, "incoming-applied-both", separateTeams...)
	f.pushFile(teamFile("team-a", "b3"), echoDocument("b3", "b30"))
	require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	reported := f.worker.inbox.lastTip()
	gitIn(t, f.clone, "mv", teamFile("team-a", "b3"), teamFile("team-b", "b3"))
	gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: move b3 to team-b")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	f.worker.inbox.take()
	f.appliersNamed("apps-a").appliedRevision = "main@sha1:" + f.worker.inbox.lastTip()
	f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) {
		c.Status.Source.AppliedRevision = "main@sha1:" + reported
	})
	f.write(teamEvent("team-b", "bob", "b3", "b31"))
	require.NotNil(t, f.windowOf("team-b"))

	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)

	assert.Nil(t, f.windowOf("team-b"), "the apply prunes b3, which the reported commit holds")
}

// TestIncoming_AnApplierWhoseBuildFailsClosesEveryWindow: team-a's folder holds a kustomization over
// a remote base, which the graph does not model, so what team-a's applier applies is not known: the
// flush for its Repair closes bob's window in team-b's folder too.
func TestIncoming_AnApplierWhoseBuildFailsClosesEveryWindow(t *testing.T) {
	f := newTeamsFixture(t, "incoming-build-fails", separateTeams...)
	f.pushFile("teams/a/kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"+
		"resources:\n  - default/configmaps/x.yaml\n  - https://github.com/org/other//config/default?ref=v1\n")
	require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	f.worker.inbox.take()
	f.appliersNamed("apps-a").appliedRevision = "main@sha1:" + f.worker.inbox.lastTip()
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	require.NotNil(t, f.windowOf("team-b"))

	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)

	assert.Nil(t, f.windowOf("team-b"), "what the applier applies is not known: bob's window closes")
}

// TestLastApplies_IsEveryCommitOnce: the commit the worker saw applied and the one the applier
// reports, in either claim's spelling, each once; none known is "".
func TestLastApplies_IsEveryCommitOnce(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	assert.Equal(t, []string{"main@sha1:" + a, b}, lastApplies("main@sha1:"+a, b))
	assert.Equal(t, []string{"main@sha1:" + a}, lastApplies("main@sha1:"+a, "main/"+a))
	assert.Equal(t, []string{a}, lastApplies("", a), "an Argo CD claim reports a bare hash")
	assert.Equal(t, []string{""}, lastApplies("", ""))
	argo := &configv1alpha3.ArgoCDClaim{Status: configv1alpha3.ArgoCDClaimStatus{
		Source: &configv1alpha3.ArgoCDClaimSource{AppliedRevision: a, AttemptedRevision: b},
	}}
	assert.Equal(t, a, claimAppliedRevision(argo))
	assert.Equal(t, b, claimAttemptedRevision(argo))
	assert.Contains(t, claimUnsettled(argo, a), "has not succeeded", "an Argo CD sync that failed")
	assert.Empty(t, claimUnsettled(argo, b), "an attempt of the commit the worker saw applied")
}

// TestIncoming_AnApplierItsClaimDoesNotHoldClosesEveryWindow: team-a's claim reports it does not hold
// its Kustomization, which then applies on its own, whatever this worker saw it apply last: the
// flush for its Repair closes bob's window too.
func TestIncoming_AnApplierItsClaimDoesNotHoldClosesEveryWindow(t *testing.T) {
	f := newTeamsFixture(t, "incoming-not-held", separateTeams...)
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) {
		c.Status.Conditions = []metav1.Condition{{Type: claimConditionInControl, Status: metav1.ConditionFalse,
			Reason: "Releasing", LastTransitionTime: metav1.Now()}}
	})

	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)

	assert.Empty(t, f.loop.windows.all(), "every window closed")
}

// TestIncoming_APushOutsideTheFolderOfAnApplierItsClaimReleasedClosesItsWindow: team-a's claim
// reports it does not hold its Kustomization, which then reconciles every revision on its own. A push
// to team-b's folder does not reach team-a's, yet apps-a applies the new revision, and with it the
// folder alice is editing: her window closes before the push lands under it. Once the claim holds the
// applier again, it applies only when asked and only what a move reaches, and her next window is
// spared.
func TestIncoming_APushOutsideTheFolderOfAnApplierItsClaimReleasedClosesItsWindow(t *testing.T) {
	f := newTeamsFixture(t, "incoming-released", separateTeams...)
	setTeamAControl := func(status metav1.ConditionStatus, reason string) {
		f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) {
			c.Status.Conditions = []metav1.Condition{{Type: claimConditionInControl, Status: status,
				Reason: reason, LastTransitionTime: metav1.Now()}}
		})
	}
	setTeamAControl(metav1.ConditionFalse, "Releasing")
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	require.NotNil(t, f.windowOf("team-a"))

	f.pushFile(teamFile("team-b", "b1"), echoDocument("b1", "b-outside"))
	f.hint()

	assert.Nil(t, f.windowOf("team-a"), "apps-a applies the push on its own, over alice's folder")
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(teamFile("team-a", "x")), "alice's edit is published")

	setTeamAControl(metav1.ConditionTrue, "Holding")
	f.write(teamEvent("team-a", "alice", "x", "x3"))
	require.NotNil(t, f.windowOf("team-a"))

	f.pushFile(teamFile("team-b", "b2"), echoDocument("b2", "b-outside"))
	f.hint()

	assert.NotNil(t, f.windowOf("team-a"), "apps-a waits to be asked, and the push does not reach its folder")
}

// TestIncoming_AFailedApplyLeavesWhatTheApplierHoldsUnknownUntilOneSucceeds: team-a's applier is
// asked to apply R1, but Flux reads a newer artifact, R2, which a push nobody reported put bob's object
// b3 in team-a's folder with. It applies R2, writes its inventory, and fails its health check, so its
// lastAppliedRevision still names R0, the commit it applied before. The three revisions differ, and
// only R2, which no report names, holds b3. A later push moves b3 to team-b's folder, where bob edits
// it: the retry's apply prunes b3 from the inventory, so bob's window closes. Once an apply succeeds,
// what the applier holds is known again, and a later flush spares bob's next window.
func TestIncoming_AFailedApplyLeavesWhatTheApplierHoldsUnknownUntilOneSucceeds(t *testing.T) {
	f := newTeamsFixture(t, "incoming-failed-apply", separateTeams...)
	lastApplied := "main@sha1:" + f.worker.inbox.lastTip()
	f.pushFile(teamFile("team-a", "z"), echoDocument("z", "z2"))
	require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	f.worker.inbox.take()
	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)
	sent := f.requester.taken()
	require.Len(t, sent, 1)
	requested := sent[0].Commit
	f.pushFile(teamFile("team-a", "b3"), echoDocument("b3", "b30"))
	attempted := strings.TrimSpace(gitIn(t, f.clone, "rev-parse", "HEAD"))
	require.NotEqual(t, requested, attempted)
	require.False(t, revisionNamesCommit(lastApplied, requested))
	require.False(t, revisionNamesCommit(lastApplied, attempted))
	sent[0].Report(ApplyResult{ID: sent[0].ID, Outcome: ApplyFailed, AppliedRevision: lastApplied,
		Message: "HealthCheckFailed"})
	f.loop.endWake(0)
	require.NotEmpty(t, f.appliersNamed("apps-a").unsettled, "what the applier holds is not known")

	gitIn(t, f.clone, "mv", teamFile("team-a", "b3"), teamFile("team-b", "b3"))
	gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: move b3 to team-b")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	f.worker.inbox.take()
	f.write(teamEvent("team-b", "bob", "b3", "b31"))
	require.NotNil(t, f.windowOf("team-b"))

	state := f.appliersNamed("apps-a")
	state.retryAt = time.Time{}
	f.loop.endWake(0)
	retry := f.requester.taken()
	require.Len(t, retry, 1)
	assert.Nil(t, f.windowOf("team-b"), "the apply may prune b3, which only the attempted revision holds")

	retry[0].Report(ApplyResult{ID: retry[0].ID, Outcome: ApplySucceeded,
		AppliedRevision: "main@sha1:" + retry[0].Commit})
	f.loop.endWake(0)
	require.Empty(t, state.unsettled, "an apply that succeeded settles what the applier holds")
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	require.NotNil(t, f.windowOf("team-b"))
	state.repair = true
	f.loop.endWake(0)
	require.Len(t, f.requester.taken(), 1)
	assert.NotNil(t, f.windowOf("team-b"), "the apply of team-a's folder overwrites nothing of bob's")
}

// TestIncoming_ARestartAfterFailedAppliesKeepsWhatTheApplierHoldsUnknown: before a restart, team-a's
// applier applied R0, then R1, which put bob's object b3 in team-a's folder, and failed after its
// apply, leaving b3 in its inventory; then R2, which moved b3 to team-b's folder, and failed before it
// applied anything. The new worker reads only persisted status: the claim's last operation, R2,
// failed, and the Kustomization's lastAppliedRevision is R0. Neither names R1, so what the applier
// holds is not known until an apply succeeds: the flush for its Repair closes bob's window on b3.
// Had R2 succeeded, its apply would be the baseline, and bob's window would stay open.
func TestIncoming_ARestartAfterFailedAppliesKeepsWhatTheApplierHoldsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phase  configv1alpha3.ApplyOperationPhase
		closes bool
	}{
		{name: "the last recorded apply failed", phase: configv1alpha3.ApplyOperationFailed, closes: true},
		{name: "the last recorded apply succeeded", phase: configv1alpha3.ApplyOperationSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTeamsFixture(t, "incoming-restart-failed", separateTeams...)
			r0 := f.worker.inbox.lastTip()
			f.pushFile(teamFile("team-a", "b3"), echoDocument("b3", "b30"))
			gitIn(t, f.clone, "mv", teamFile("team-a", "b3"), teamFile("team-b", "b3"))
			gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: move b3 to team-b")
			gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
			r2 := strings.TrimSpace(gitIn(t, f.clone, "rev-parse", "HEAD"))
			f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) {
				c.Status.Source.AppliedRevision = "main@sha1:" + r0
				finished := metav1.Now()
				c.Status.Operation = &configv1alpha3.ApplyOperation{
					Phase: tc.phase, Reason: configv1alpha3.ApplyReasonForeignCommit, Commit: r2,
					RequestedAt: metav1.Now(), FinishedAt: &finished,
				}
				if tc.phase == configv1alpha3.ApplyOperationSucceeded {
					c.Status.Source.AppliedRevision = "main@sha1:" + r2
					c.Status.Operation.AppliedRevision = "main@sha1:" + r2
				}
			})

			f.restartLoop()
			f.write(teamEvent("team-b", "bob", "b3", "b31"))
			require.NotNil(t, f.windowOf("team-b"))
			f.appliersNamed("apps-a").repair = true
			f.loop.endWake(0)

			require.Len(t, f.requester.taken(), 1)
			assert.Equal(t, tc.closes, f.windowOf("team-b") == nil, "bob's window closed")
		})
	}
}

// TestIncoming_AFlushReadsAnApplyTheClaimSeesNotSucceed: team-a's claim reads an apply that has not
// succeeded, as an Argo CD sync started by hand and failed would leave it: the revision it attempted
// may be partly applied, and what earlier applies left is not known, so the flush for team-a's Repair
// closes bob's window too. An attempt of the commit this worker saw the applier apply leaves nothing
// that commit does not hold: bob's window stays open.
func TestIncoming_AFlushReadsAnApplyTheClaimSeesNotSucceed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		attempted func(f *teamsFixture) string
		closes    bool
	}{
		{name: "another commit", closes: true,
			attempted: func(*teamsFixture) string { return "main@sha1:" + strings.Repeat("e", 40) }},
		{name: "the commit this worker saw applied",
			attempted: func(f *teamsFixture) string { return "main@sha1:" + f.worker.inbox.lastTip() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTeamsFixture(t, "incoming-claim-attempted", separateTeams...)
			f.write(teamEvent("team-a", "alice", "x", "x2"))
			f.write(teamEvent("team-b", "bob", "b1", "b11"))
			attempted := tc.attempted(f)
			f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) { c.Status.Source.AttemptedRevision = attempted })

			f.appliersNamed("apps-a").repair = true
			f.loop.endWake(0)

			assert.Equal(t, tc.closes, f.windowOf("team-b") == nil, "bob's window closed")
		})
	}
}

// TestIncoming_AFlushLooksAgainWhenTheClaimReadsAnotherApply: a Repair comes due for team-a's
// applier, and the flush spares bob's window on b3: neither the tip nor the commit the applier applied
// last puts b3 in team-a's folder. While the flush waits for its publication, team-a's claim reads that
// the applier applied a commit that did, as an Argo CD sync started by hand would; nothing resets the
// checkout. The apply prunes b3, so bob's window closes before the attempt is sent.
func TestIncoming_AFlushLooksAgainWhenTheClaimReadsAnotherApply(t *testing.T) {
	f := newTeamsFixture(t, "incoming-claim-moves", separateTeams...)
	f.pushFile(teamFile("team-a", "b3"), echoDocument("b3", "b30"))
	require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	holding := f.worker.inbox.lastTip()
	gitIn(t, f.clone, "mv", teamFile("team-a", "b3"), teamFile("team-b", "b3"))
	gitIn(t, f.clone, "commit", "--quiet", "-m", "outside: move b3 to team-b")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	require.NoError(t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	f.worker.inbox.take()
	tip := "main@sha1:" + f.worker.inbox.lastTip()
	f.appliersNamed("apps-a").appliedRevision = tip
	f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) { c.Status.Source.AppliedRevision = tip })
	f.write(teamEvent("team-a", "alice", "x", "x2"))
	f.write(teamEvent("team-b", "bob", "b3", "b31"))

	restore := failPushes(t, f.worker)
	f.appliersNamed("apps-a").repair = true
	f.loop.endWake(0)
	require.Nil(t, f.windowOf("team-a"), "the flush closed alice's window")
	require.NotNil(t, f.windowOf("team-b"), "and spared bob's")
	require.True(t, f.loop.flushing, "its publication has not landed")
	require.Empty(t, f.requester.taken())

	f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) {
		c.Status.Source.AppliedRevision = "main@sha1:" + holding
	})
	resets := f.worker.checkoutResets.Load()
	restore()
	f.loop.retry.due = time.Now().Add(-time.Second)
	f.loop.runRetry()
	f.loop.endWake(0)

	require.Equal(t, resets, f.worker.checkoutResets.Load(), "nothing reset the checkout")
	require.Len(t, f.requester.taken(), 1, "the attempt went")
	assert.Nil(t, f.windowOf("team-b"), "the apply prunes b3, which the commit the claim reads holds")
}

// restartLoop replaces the worker's event loop with a new one, as a restart does: it knows only what
// the claims' status persisted.
func (f *teamsFixture) restartLoop() {
	f.t.Helper()
	f.loop.stopTimers()
	f.loop = newBranchWorkerEventLoop(f.worker, time.Hour)
	f.t.Cleanup(f.loop.stopTimers)
	require.NoError(f.t, f.worker.syncWithRemote(f.worker.ctx, fetchReasonForcedRecheck))
	f.loop.followRecordedOperations(time.Now())
	f.worker.inbox.take()
	// The startup converge is taken as answered, as newTeamsFixture takes it; what each applier
	// applied is what the new loop recovered.
	for _, state := range f.loop.appliers {
		state.converge = false
	}
	holdPushes(f.loop)
}

// TestIncoming_APushThatAddsAnObjectAWindowCreatesClosesIt: alice creates ConfigMap extra in team-a's
// folder, which no applier applies, and a push adds the same object there at a path of its own. Her
// create now edits the pushed document, so her window closes for the push, though the push touches
// no node her window does. Bob's window, in team-b's folder, stays open.
func TestIncoming_APushThatAddsAnObjectAWindowCreatesClosesIt(t *testing.T) {
	f := newTeamsFixture(t, "incoming-same-object", separateTeams[1])
	create := teamEvent("team-a", "alice", "extra", "alice")
	create.Operation = string(itypes.OperationCreate)
	f.write(create)
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	require.NotNil(t, f.windowOf("team-a"))

	f.pushFile("teams/a/pushed.yaml", echoDocument("extra", "carol"))
	f.hint()

	assert.Nil(t, f.windowOf("team-a"), "alice's window closed for the push")
	assert.NotNil(t, f.windowOf("team-b"), "bob's window is left open")
	f.loop.pushPending()
	assert.Equal(t, echoDocument("extra", "alice"), f.onMain("teams/a/pushed.yaml"),
		"her create is published as an edit of the pushed document")
}

// updateTeamAClaim changes the FluxClaim team-a names, status included: the fake client serves no
// status subresource.
func (f *teamsFixture) updateTeamAClaim(mutate func(*configv1alpha3.FluxClaim)) {
	f.t.Helper()
	var claim configv1alpha3.FluxClaim
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, client.ObjectKey{Namespace: "default",
		Name: "team-a-claim"}, &claim))
	mutate(&claim)
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &claim))
}

// setCluster makes target mirror the cluster of the KubeProvider default/provider.
func (f *teamsFixture) setCluster(target, provider string) {
	f.t.Helper()
	var gt configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, client.ObjectKey{Namespace: "default", Name: target}, &gt))
	gt.Spec.KubeProviderRef = meta.NamespacedObjectReference{Name: provider}
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &gt))
}

// appliersNamed is the state of the applier the Kustomization name is.
func (f *teamsFixture) appliersNamed(name string) *applierState {
	f.t.Helper()
	for ref, state := range f.loop.appliers {
		if ref.Name == name {
			return state
		}
	}
	require.Failf(f.t, "no applier", "%s is not listed", name)
	return nil
}

// TestIncoming_AnUndeclaredApplierThatChangedPrunesWhatItAppliedBefore: somebody points team-a's
// Kustomization, which the repository does not declare, from bob's folder to alice's, and nothing has
// applied it since. Its next apply prunes what it applied in bob's folder, and no commit says what that
// was, so bob's window closes. Once the claim reads that it applied another revision, his stays open.
func TestIncoming_AnUndeclaredApplierThatChangedPrunesWhatItAppliedBefore(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(fmt.Sprintf("applied since: %t", applied), func(t *testing.T) {
			f := newTeamsFixture(t, fmt.Sprintf("incoming-repointed-%t", applied), undeclaredTeams...)
			before := slices.Clone(undeclaredTeams)
			before[0].path = "./teams/b"
			tip := "main@sha1:" + f.worker.inbox.lastTip()
			f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) {
				c.Status.Source.AppliedRevision = "main@sha1:" + strings.Repeat("a", 40)
			})
			f.readByTheirClaims(before)
			f.observe(undeclaredTeams)
			if applied {
				f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) { c.Status.Source.AppliedRevision = tip })
				f.observe(undeclaredTeams)
			} else {
				f.updateTeamAClaim(func(c *configv1alpha3.FluxClaim) { c.Status.Source.AppliedRevision = "" })
			}
			f.write(teamEvent("team-a", "alice", "x", "x2"))
			f.write(teamEvent("team-b", "bob", "b1", "b11"))

			f.appliersNamed("apps-a").repair = true
			f.loop.endWake(0)

			assert.Nil(t, f.windowOf("team-a"), "the apply overwrites alice's edit")
			assert.Equal(t, applied, f.windowOf("team-b") != nil, "bob's window is open")
		})
	}
}
