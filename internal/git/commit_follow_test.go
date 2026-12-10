// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// followLastCommits records, by GitTarget, the subject of the last commit the worker reports for it.
func followLastCommits(f *echoFixture) map[string]string {
	reached := map[string]string{}
	f.worker.lastCommitReporter = func(target itypes.ResourceReference, commit ReachedCommit) {
		reached[target.Name] = commit.Commit.Message.Subject
	}
	return reached
}

// commitOutside commits content at path from another clone, without pushing it.
func (f *echoFixture) commitOutside(path, content, subject string) {
	f.t.Helper()
	full := filepath.Join(f.clone, path)
	require.NoError(f.t, os.MkdirAll(filepath.Dir(full), 0o750))
	require.NoError(f.t, os.WriteFile(full, []byte(content), 0o600))
	gitIn(f.t, f.clone, "add", path)
	gitIn(f.t, f.clone, "commit", "--quiet", "-m", subject)
}

// pushOutside pushes what the other clone committed, and has the worker look at the remote.
func (f *echoFixture) pushOutside() {
	f.t.Helper()
	gitIn(f.t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	f.look()
}

// look has the worker look at the remote, in a wake of its own.
func (f *echoFixture) look() {
	f.t.Helper()
	f.loop.handleRefreshRequest(&RefreshRequest{PushNotice: true})
	f.loop.endWake(0)
}

func (f *echoFixture) pullOutside() {
	f.t.Helper()
	gitIn(f.t, f.clone, "pull", "--quiet", "--ff-only", "origin", "main")
}

// Nothing is looked up from before the worker ran: what its first look finds is where it starts.
func TestLastCommit_TheFirstLookReportsNothing(t *testing.T) {
	f := newEchoFixture(t, "follow-baseline", configv1alpha3.PruneOnEvent, map[string]string{"x": "x1"})
	reached := followLastCommits(f)
	f.loop.endWake(0)
	assert.Empty(t, reached)

	observed, ok := f.worker.LastRemoteObservation()
	require.True(t, ok)
	require.NotNil(t, observed.LastCommit, "the branch's own tip is at hand")
	assert.Equal(t, observed.Commit, observed.LastCommit.Hash)
	assert.Equal(t, "outside: x=x1", observed.LastCommit.Message.Subject)
	assert.Equal(t, configv1alpha3.LastCommitAuthor{Name: "Outside", Email: "outside@example.com"},
		observed.LastCommit.Author)
}

// Several commits this worker pushes at once are told apart: each GitTarget gets the newest that
// reached it.
func TestLastCommit_OwnCommitsOfOnePushAreToldApart(t *testing.T) {
	f := newOverlayResyncFixture(t, "follow-own")
	f.loop.pushPending()
	f.loop.endWake(0)
	reached := followLastCommits(f)

	f.loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{baseEdit("ghcr.io/example/podinfo:2.0.0")}}})
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	other := configMapTargetEvent("only-b", "bob", "team-b")
	f.loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{other}}})
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonShutdown)
	f.loop.pushPending()
	f.loop.endWake(0)

	subjects := splitLines(gitIn(t, f.repoDir, "log", "-2", "--format=%s", "main"))
	require.Len(t, subjects, 2)
	assert.Equal(t, map[string]string{"team-a": subjects[1], "team-b": subjects[0]}, reached)
}

// A commit counts for a folder when it changes a file the folder's build reads, as an edit of a base
// does for its overlay, and not for a folder it does not reach. A file no build reads does not count.
func TestLastCommit_ABaseCountsForItsOverlay(t *testing.T) {
	f := newOverlayResyncFixture(t, "follow-base")
	createGitTargetWithPruneMode(t, f.worker, "team-c", "team-c", configv1alpha3.PruneOnEvent)
	f.loop.pushPending()
	f.loop.endWake(0)
	reached := followLastCommits(f)
	f.pullOutside()

	f.commitOutside(echoTarget+"/README.md", "about the base\n", "describe the base")
	f.pushOutside()
	assert.Equal(t, map[string]string{"team-a": "describe the base"}, reached)

	f.commitOutside("team-b/kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1beta1\n"+
		"kind: Kustomization\nnamespace: staging\nresources:\n- ../team-a\n", "move the overlay")
	f.pushOutside()
	assert.Equal(t, map[string]string{"team-a": "describe the base", "team-b": "move the overlay"}, reached)

	f.commitOutside(echoTarget+"/deployment.yaml", overlayBaseDeploymentYAML+"# touched\n", "touch the base")
	f.pushOutside()
	assert.Equal(t, map[string]string{"team-a": "touch the base", "team-b": "touch the base"}, reached)
}

// Of several commits somebody else pushed at once the checkout holds the last alone, and it is named
// for everything they changed.
func TestLastCommit_OfSomebodyElsesPushTheLastIsNamed(t *testing.T) {
	f := newAdmissionFixture(t, "follow-foreign", nil)
	f.loop.pushPending()
	f.loop.endWake(0)
	reached := followLastCommits(f)
	f.pullOutside()

	f.commitOutside("elsewhere/a.txt", "a\n", "not this folder")
	f.pushOutside()
	assert.Empty(t, reached)

	f.commitOutside(echoFile("z"), echoDocument("z", "z9"), "change z")
	f.commitOutside("elsewhere/b.txt", "b\n", "and something else")
	f.pushOutside()
	assert.Equal(t, map[string]string{"team-a": "and something else"}, reached)
}

// A branch that begins while the worker runs is followed from its first commit: from its parent's tip,
// or, in an empty repository, from nothing.
func TestTipFollower_StartsWhereTheBranchBegins(t *testing.T) {
	for name, absent := range map[string]RemoteObservation{
		"from a parent":            {ParentState: ParentFound, ParentCommit: "parent"},
		"in an empty repository":   {ParentState: ParentUnborn},
		"from a tip it was at":     {Commit: "tip"},
		"absent, its parent moved": {ParentState: ParentFound, ParentCommit: "parent-2"},
	} {
		t.Run(name, func(t *testing.T) {
			var f tipFollower
			_, ok := f.pending()
			require.False(t, ok, "nothing observed")
			if name == "absent, its parent moved" {
				f.observe(RemoteObservation{ParentState: ParentFound, ParentCommit: "parent"})
			}
			f.observe(absent)
			_, ok = f.pending()
			require.False(t, ok, "where following starts")

			f.observe(RemoteObservation{Commit: "first"})
			f.observe(RemoteObservation{Commit: "second"})
			move, ok := f.pending()
			require.True(t, ok)
			assert.Equal(t, incomingMove{from: absent.Commit + absent.ParentCommit, to: "second"}, move)
			f.reported(move.to)
			_, ok = f.pending()
			assert.False(t, ok)
		})
	}
}

// The first commit of an empty repository has no parent: everything in it is new.
func TestCommitsOver_TheFirstCommitOfABranch(t *testing.T) {
	f := newEchoFixture(t, "follow-first", configv1alpha3.PruneOnEvent, map[string]string{"x": "x1"})
	observed, ok := f.worker.LastRemoteObservation()
	require.True(t, ok)
	commits, err := f.worker.commitsOver(incomingMove{to: observed.Commit})
	require.NoError(t, err)
	require.NotEmpty(t, commits)
	assert.Contains(t, commits[0].paths, echoFile("x"))
}

// An open window keeps the checkout behind the remote, and what the folders' builds read is asked of the
// commit the remote holds: an overlay moved to another base follows that base at once.
func TestLastCommit_FollowsTheRemoteWhileAWindowIsOpen(t *testing.T) {
	f := newOverlayResyncFixture(t, "follow-lagging")
	f.loop.pushPending()
	f.loop.endWake(0)
	reached := followLastCommits(f)
	f.pullOutside()
	f.loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{baseEdit("ghcr.io/example/podinfo:2.0.0")}}})
	require.True(t, f.loop.windows.anyOpen())

	f.commitOutside("base-c/kustomization.yaml", kustomizationOf("deployment.yaml"), "add base c")
	f.commitOutside("base-c/deployment.yaml", overlayBaseDeploymentYAML, "fill base c")
	f.commitOutside("team-b/kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1beta1\n"+
		"kind: Kustomization\nnamespace: production\nresources:\n- ../base-c\n", "switch to base c")
	f.pushOutside()
	assert.Equal(t, "switch to base c", reached["team-b"])

	f.commitOutside("base-c/deployment.yaml", overlayBaseDeploymentYAML+"# touched\n", "touch base c")
	f.pushOutside()
	assert.Equal(t, "touch base c", reached["team-b"])
}

// A listing that fails keeps the commits for the next wake.
func TestLastCommit_AFailedListingIsTriedAgain(t *testing.T) {
	f := newAdmissionFixture(t, "follow-retry", nil)
	f.loop.pushPending()
	f.loop.endWake(0)
	reached := followLastCommits(f)
	f.pullOutside()
	f.commitOutside(echoFile("z"), echoDocument("z", "z9"), "change z")
	gitIn(t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	f.loop.handleRefreshRequest(&RefreshRequest{PushNotice: true})

	working := f.worker.Client
	f.worker.Client = interceptor.NewClient(working.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("the API server is away")
		},
	})
	f.loop.reportLastCommits()
	require.Empty(t, reached)
	f.worker.Client = working
	f.loop.reportLastCommits()
	assert.Equal(t, map[string]string{"team-a": "change z"}, reached)
}
