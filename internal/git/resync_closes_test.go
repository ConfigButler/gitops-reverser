// SPDX-License-Identifier: Apache-2.0

package git

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// A resync closes the open windows it must land after (closeWindowsBeforeResync): every window of
// its GitTarget, and every window of another GitTarget the proofs cannot keep apart from its whole
// folder, in either direction. When nothing can be proven, every window of the branch closes.

// resyncOf runs a resync of the GitTarget holding desired, and returns its result.
func resyncOf(f *echoFixture, target string, desired ...manifestanalyzer.DesiredResource) ResyncResult {
	f.t.Helper()
	req := &ResyncRequest{Desired: desired, GitTargetName: target, GitTargetNamespace: "default",
		Result: make(chan ResyncResult, 1)}
	f.loop.applyResync(req)
	f.loop.endWake(0)
	return <-req.Result
}

// windowAuthorInLog finds the windowAuthor of a log line.
var windowAuthorInLog = regexp.MustCompile(`"windowAuthor"="([^"]*)"`)

// closedForResync is the authors whose windows closed with resync_before_apply, in close order.
func closedForResync(reader *infoLines) []string {
	var authors []string
	for _, line := range reader.matching(`"msg"="Finalizing open commit window" "reason"="resync-before-apply"`) {
		if m := windowAuthorInLog.FindStringSubmatch(line); m != nil {
			authors = append(authors, m[1])
		}
	}
	return authors
}

// Every window of the resynced GitTarget closes, whoever's and whatever its change key, oldest first;
// dave's window in team-b, a sibling folder the proofs keep apart, stays open. The commits land in
// close order, the resync's after the windows it closed, and dave's after it, each with its content.
func TestResyncWindows_ClosesItsGitTargetsWindowsAndKeepsAnIndependentSibling(t *testing.T) {
	f := newAdmissionFixture(t, "resync-own-target", nil)
	bootstrapTeamB(f)
	reader := captureInfo(f.worker)
	f.writeBy("alice", "x", "x2")
	f.writeKeyed("alice", "limits", "z", "z2")
	f.writeBy("bob", "q", "q3")
	f.writeWindow(teamBEvent("dave", "b2"))
	require.Equal(t, []string{"alice", "alice", "bob", "dave"}, authorsOf(f.loop.windows.all()))

	result := resyncOf(f, echoTarget, echoDesired("x", "x9"), echoDesired("z", "z2"), echoDesired("q", "q3"))
	require.NoError(t, result.Err)

	assert.Equal(t, []string{"dave"}, authorsOf(f.loop.windows.all()), "dave's window in team-b stays open")
	assert.Equal(t, []string{"alice", "alice", "bob"}, closedForResync(reader),
		"every window of team-a closed for the resync, oldest first")
	assert.Len(t, reader.matching(`"msg"="A resync leaves the windows of other GitTargets`), 1)

	f.loop.finalizeWindow(f.loop.windows.all()[0], windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	f.loop.pushPending()
	assert.Contains(t, f.onMain(echoFile("x")), "key: x9", "the resync's value is the last of x")
	assert.Contains(t, f.onMain(echoFile("z")), "key: z2")
	assert.Contains(t, f.onMain(echoFile("q")), "key: q3")
	assert.Contains(t, f.onMain("team-b/default/configmaps/b.yaml"), "key: b2", "dave's edit, after the resync")
	assert.Equal(t, "dave", gitIn(t, f.repoDir, "log", "-1", "--format=%an", "main"), "dave's commit is the last")
}

// newOverlayResyncFixture is team-a, a namespace-free base, and team-b, an overlay over ../team-a, on
// one branch.
func newOverlayResyncFixture(t *testing.T, slug string) *echoFixture {
	t.Helper()
	overlay := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: production\n" +
		"resources:\n- ../team-a\nimages:\n- name: ghcr.io/example/podinfo\n  newName: ghcr.io/example/podinfo\n"
	f := newAdmissionFixture(t, slug, map[string]string{
		echoTarget + "/kustomization.yaml": kustomizationOf("deployment.yaml"),
		echoTarget + "/deployment.yaml":    overlayBaseDeploymentYAML,
		"team-b/kustomization.yaml":        overlay,
	})
	f.worker.mapper = deploymentAndConfigMapMapper()
	bumpGitTarget(f, echoTarget, func(target *configv1alpha3.GitTarget) { target.Spec.SerializeNamespace = new(bool) })
	createGitTargetWithPruneMode(t, f.worker, "team-b", "team-b", configv1alpha3.PruneOnEvent)
	return f
}

// baseEdit is alice's edit of the base's Deployment, in team-a.
func baseEdit(image string) Event {
	event := overlayDeploymentEvent(image)
	event.Object.SetNamespace("default")
	event.Identifier.Namespace = "default"
	event.GitTargetName, event.GitTargetNamespace, event.Path = echoTarget, "default", echoTarget
	event.UserInfo.Username = "alice"
	return event
}

// overlayEdit is bob's edit of the overlay's Deployment, in team-b.
func overlayEdit(image string) Event {
	event := overlayDeploymentEvent(image)
	event.GitTargetName, event.GitTargetNamespace, event.Path = "team-b", "default", "team-b"
	event.UserInfo.Username = "bob"
	return event
}

// desiredOf is the snapshot entry of the event's object.
func desiredOf(event Event) manifestanalyzer.DesiredResource {
	return manifestanalyzer.DesiredResource{Resource: event.Identifier, Object: event.Object}
}

// A base and the overlay that reads it are never kept apart by a resync, in either direction: a resync
// of the base closes the overlay's open window, which reads the base's files, and a resync of the
// overlay, whose folder reads files outside spec.path, closes the base's.
func TestResyncWindows_ABaseAndItsOverlayCloseEachOther(t *testing.T) {
	t.Run("a resync of the base closes the overlay's window", func(t *testing.T) {
		f := newOverlayResyncFixture(t, "resync-base-closes-overlay")
		reader := captureInfo(f.worker)
		f.writeWindow(overlayEdit("ghcr.io/example/podinfo:6.4.0"))
		require.Equal(t, []string{"bob"}, authorsOf(f.loop.windows.all()))

		resyncOf(f, echoTarget, desiredOf(baseEdit("ghcr.io/example/podinfo:6.3.0")))

		assert.Empty(t, f.loop.windows.all())
		assert.Equal(t, []string{"bob"}, closedForResync(reader), "the overlay reads the folder the resync writes")
	})
	t.Run("a resync of the overlay closes the base's window", func(t *testing.T) {
		f := newOverlayResyncFixture(t, "resync-overlay-closes-base")
		reader := captureInfo(f.worker)
		f.writeWindow(baseEdit("ghcr.io/example/podinfo:6.5.0"))
		require.Equal(t, []string{"alice"}, authorsOf(f.loop.windows.all()))

		resyncOf(f, "team-b", desiredOf(overlayEdit("ghcr.io/example/podinfo:6.3.0")))

		assert.Empty(t, f.loop.windows.all())
		assert.Equal(t, []string{"alice"}, closedForResync(reader), "the overlay's resync reads the base's files")
	})
}

// Where no proof is current, a resync closes every window of the branch, oldest first: while the
// checkout does not hold every decided write, while the worker holds one window at a time, and when
// the resynced GitTarget cannot be read.
func TestResyncWindows_WithoutACurrentProofEveryWindowCloses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *echoFixture)
	}{
		{
			name: "the checkout does not hold every decided write",
			setup: func(f *echoFixture) {
				// Decided, and not yet committed: the commit is made at the end of the wake.
				f.writeBy("carol", "q", "q3")
				f.loop.finalizeWindow(f.loop.windows.all()[2], windowFinalizeReasonIdleTimeout)
				require.False(t, f.loop.checkoutCurrent(), "precondition: a decided write is not committed")
			},
		},
		{
			name:  "the worker holds one window at a time",
			setup: func(f *echoFixture) { f.loop.singleWindow = true },
		},
		{
			name: "the resynced GitTarget cannot be read",
			setup: func(f *echoFixture) {
				var target configv1alpha3.GitTarget
				require.NoError(t, f.worker.Client.Get(f.worker.ctx, keyOf(echoTarget), &target))
				require.NoError(t, f.worker.Client.Delete(f.worker.ctx, &target))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t, "resync-no-proof", nil)
			bootstrapTeamB(f)
			reader := captureInfo(f.worker)
			f.writeBy("alice", "x", "x2")
			f.writeWindow(teamBEvent("dave", "b2"))
			tc.setup(f)

			resyncOf(f, echoTarget, echoDesired("x", "x9"))

			assert.Empty(t, f.loop.windows.all(), "every window of the branch closes")
			assert.Equal(t, []string{"alice", "dave"}, closedForResync(reader), "oldest first")
		})
	}
}
