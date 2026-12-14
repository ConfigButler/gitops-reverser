// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// The live-event write path has no result channel: a commit window is finalized on a timer, so
// a refused write plan used to be logged and dropped, leaving the GitTarget looking healthy
// while its edit was silently prevented. ReportGitPathRefusal is the hook the branch worker
// calls instead, and it must produce the same GitPathAccepted=False transition the resync path
// produces (TestDrainScopedResync_RefusalMarksGitPathRefused pins that side).

// TestReportGitPathRefusal_SurfacesWriteBoundaryRefusal proves a live write-boundary refusal
// reaches the GitTarget status surface with the specific WriteBoundaryRefused reason, naming
// the file the operator refused to write through.
func TestReportGitPathRefusal_SurfacesWriteBoundaryRefusal(t *testing.T) {
	mgr := &Manager{Log: logr.Discard()}
	gitDest := types.NewResourceReference("podinfo-test", "team-a")
	collection := types.CollectionKeyFor(configmapsGVR, "apps")

	mgr.ReportGitPathRefusal(gitDest, collection, &manifestanalyzer.AcceptanceRefusedError{
		Issues: []manifestanalyzer.AcceptanceIssue{{
			Kind:    manifestanalyzer.IssueWriteFanIn,
			Path:    "base/deployment.yaml",
			Message: "more than one kustomize render path reaches it",
		}},
	})

	gitPath := mgr.GitPathAcceptanceForGitTarget(gitDest)
	assert.False(t, gitPath.Accepted, "a refused live write must mark the target Git path unaccepted")
	assert.Equal(t, "WriteBoundaryRefused", gitPath.Reason,
		"a pure write-boundary refusal must not hide behind the umbrella UnsupportedContent reason")
	assert.Contains(t, gitPath.Message, "base/deployment.yaml", "the refusal must name the offending file")
	assert.Equal(t, collection, gitPath.RefusedCollection)
	assert.True(t, gitPath.RefusedCollectionSet)
	assert.Empty(t, mgr.watchPlane().streams, "a Git path refusal must not mutate stream readiness")
}

// TestReportGitPathRefusal_ContentRefusalKeepsUmbrellaReason pins the fallback: a live refusal
// that is not purely a write-boundary violation still surfaces, under UnsupportedContent.
func TestReportGitPathRefusal_ContentRefusalKeepsUmbrellaReason(t *testing.T) {
	mgr := &Manager{Log: logr.Discard()}
	gitDest := types.NewResourceReference("podinfo-test", "team-a")

	mgr.ReportGitPathRefusal(gitDest, types.CollectionKey{}, &manifestanalyzer.AcceptanceRefusedError{
		Issues: []manifestanalyzer.AcceptanceIssue{{
			Kind:    manifestanalyzer.IssueForeignFile,
			Path:    "notes.txt",
			Message: "foreign file",
		}},
	})

	gitPath := mgr.GitPathAcceptanceForGitTarget(gitDest)
	assert.False(t, gitPath.Accepted)
	assert.Equal(t, "UnsupportedContent", gitPath.Reason)
}

func TestGitPathAcceptance_MessageChangePublishesStatus(t *testing.T) {
	mgr := &Manager{Log: logr.Discard()}
	events := mgr.GitPathEvents()
	gitDest := types.NewResourceReference("podinfo-test", "team-a")

	mgr.MarkTargetGitPathRefused(gitDest, "UnsupportedContent", "Git path refused at a.yaml")
	requireGitPathEvent(t, events)

	mgr.MarkTargetGitPathRefused(gitDest, "UnsupportedContent", "Git path refused at b.yaml")
	requireGitPathEvent(t, events)

	gitPath := mgr.GitPathAcceptanceForGitTarget(gitDest)
	assert.Equal(t, "Git path refused at b.yaml", gitPath.Message)
}

func TestGitPathAcceptance_SiblingScopeSuccessDoesNotClearRefusal(t *testing.T) {
	mgr := &Manager{Log: logr.Discard()}
	gitDest := types.NewResourceReference("podinfo-test", "team-a")
	configMaps := types.CollectionKeyFor(configmapsGVR, "apps")
	secrets := types.CollectionKeyFor(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, "apps")

	mgr.MarkTargetGitPathScopeRefused(gitDest, configMaps, "UnsupportedContent", "configmaps refused")
	mgr.MarkTargetGitPathScopeAccepted(gitDest, secrets)

	gitPath := mgr.GitPathAcceptanceForGitTarget(gitDest)
	assert.False(t, gitPath.Accepted, "an unrelated successful scope must not clear the target refusal")
	assert.Equal(t, configMaps, gitPath.RefusedCollection)

	mgr.MarkTargetGitPathScopeAccepted(gitDest, configMaps)
	assert.True(t, mgr.GitPathAcceptanceForGitTarget(gitDest).Accepted)
}

func TestGitPathAcceptance_ScopedSuccessDoesNotClearUnscopedRefusal(t *testing.T) {
	mgr := &Manager{Log: logr.Discard()}
	gitDest := types.NewResourceReference("podinfo-test", "team-a")
	configMaps := types.CollectionKeyFor(configmapsGVR, "apps")

	mgr.MarkTargetGitPathRefused(gitDest, "UnsupportedContent", "whole target refused")
	mgr.MarkTargetGitPathScopeAccepted(gitDest, configMaps)

	assert.False(t, mgr.GitPathAcceptanceForGitTarget(gitDest).Accepted,
		"a collection success must not clear a target-wide refusal")

	mgr.MarkTargetGitPathScopeAccepted(gitDest, types.CollectionKey{})
	assert.True(t, mgr.GitPathAcceptanceForGitTarget(gitDest).Accepted,
		"a whole-target proof may clear an unscoped refusal")
}

// TestReportGitPathRefusal_SatisfiesWorkerManagerReporter is a compile-time proof that the
// Manager method can be installed as the branch workers' refusal hook, so the live-path wiring
// in cmd/main.go cannot drift out of shape unnoticed.
func TestReportGitPathRefusal_SatisfiesWorkerManagerReporter(t *testing.T) {
	var reporter git.PathRefusalReporter = (&Manager{Log: logr.Discard()}).ReportGitPathRefusal
	assert.NotNil(t, reporter)
}

// A started or restarted collection gets a revision no stream has held, a collection whose stream was
// left running keeps its own, and a collection that left the plan is dropped. A stream carries the
// revision it was STARTED with, so a cancelled stream still in flight with a replay result reports
// under a revision the plan has moved past, and its report is ignored (retention_rollup.go).
func TestTargetWatchSet_IssuesAFreshRevisionOnlyToStartedCollections(t *testing.T) {
	manager := &Manager{Log: logr.Discard()}
	set := manager.targetWatchSet(types.NewResourceReference("podinfo-test", "team-a"))
	apps := targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}.Collection()
	ops := targetWatchKey{GVR: configmapsGVR, Namespace: "ops"}.Collection()

	first := set.issueRevisions([]types.CollectionKey{apps, ops}, nil, manager.nextStreamRevision)
	require.NotZero(t, first[apps])
	require.NotZero(t, first[ops])
	require.NotEqual(t, first[apps], first[ops])

	second := set.issueRevisions([]types.CollectionKey{apps, ops}, []types.CollectionKey{ops},
		manager.nextStreamRevision)
	assert.Equal(t, first[apps], second[apps], "a stream left running keeps its revision")
	assert.NotEqual(t, first[ops], second[ops], "a restarted stream reports under a fresh one")

	third := set.issueRevisions([]types.CollectionKey{apps}, nil, manager.nextStreamRevision)
	assert.NotContains(t, third, ops, "a collection that left the plan is dropped")
	back := set.issueRevisions([]types.CollectionKey{apps, ops}, nil, manager.nextStreamRevision)
	assert.NotEqual(t, second[ops], back[ops], "a collection back in the plan is a new stream")
}

// A live value written over a rendered ${...} token is refused like every other write the folder
// cannot take: GitPathAccepted=False with its own reason, for the collection it was found in, and
// cleared by the next clean resync of that collection.
func TestReportGitPathRefusal_ATokenRefusalIsAGitPathRefusal(t *testing.T) {
	manager := &Manager{Log: logr.Discard()}
	target := types.NewResourceReference("podinfo-test", "team-a")
	deployments := targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}.Collection()
	other := targetWatchKey{GVR: configmapsGVR, Namespace: "ops"}.Collection()

	manager.ReportGitPathRefusal(target, deployments, &manifestanalyzer.AcceptanceRefusedError{
		Issues: []manifestanalyzer.AcceptanceIssue{
			{
				Kind:    manifestanalyzer.IssueRenderDoesNotMatchLive,
				Field:   "data.region",
				Token:   "${REGION}",
				Message: `ConfigMap/region in configmap.yaml: rendered token "${REGION}" at data.region does not match live`,
			},
		},
	})

	refused := manager.GitPathAcceptanceForGitTarget(target)
	assert.False(t, refused.Accepted)
	assert.Equal(t, "RenderDoesNotMatchLive", refused.Reason)
	assert.Contains(t, refused.Message, "${REGION}")

	manager.MarkTargetGitPathScopeAccepted(target, other)
	assert.False(t, manager.GitPathAcceptanceForGitTarget(target).Accepted,
		"a clean resync of another collection proves nothing about this one")
	manager.MarkTargetGitPathScopeAccepted(target, deployments)
	assert.True(t, manager.GitPathAcceptanceForGitTarget(target).Accepted)
}

func requireGitPathEvent(t *testing.T, events <-chan event.GenericEvent) {
	t.Helper()
	select {
	case <-events:
	case <-time.After(time.Second):
		t.Fatal("expected GitTarget reconcile event after acceptance status changed")
	}
}

// Every refused collection's refusal stands until a resync of that collection writes cleanly. They
// used to share one slot: a refusal of secrets replaced the standing one of configmaps, and a clean
// resync of secrets then published the target as accepted while configmaps still could not be
// written. Two collections refused in turn also moved the published view on every report, and each
// move enqueued a reconcile that restarts every stream.
func TestGitPathAcceptance_EveryRefusedCollectionStandsUntilItsOwnResync(t *testing.T) {
	mgr := &Manager{Log: logr.Discard()}
	events := mgr.GitPathEvents()
	gitDest := types.NewResourceReference("podinfo-test", "team-a")
	configMaps := types.CollectionKeyFor(configmapsGVR, "apps")
	secrets := types.CollectionKeyFor(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, "apps")

	mgr.MarkTargetGitPathScopeRefused(gitDest, configMaps, "RenderDoesNotMatchLive", "configmaps refused")
	requireGitPathEvent(t, events)
	mgr.MarkTargetGitPathScopeRefused(gitDest, secrets, "RenderDoesNotMatchLive", "secrets refused")
	requireGitPathEvent(t, events)
	both := mgr.GitPathAcceptanceForGitTarget(gitDest)
	assert.False(t, both.Accepted)
	assert.Equal(t, configMaps, both.RefusedCollection, "the first collection in a stable order is published")
	assert.Contains(t, both.Message, "configmaps refused")
	assert.Contains(t, both.Message, "1 other collection(s) refused: "+secrets.String())

	for range 3 {
		mgr.MarkTargetGitPathScopeRefused(gitDest, secrets, "RenderDoesNotMatchLive", "secrets refused")
		mgr.MarkTargetGitPathScopeRefused(gitDest, configMaps, "RenderDoesNotMatchLive", "configmaps refused")
	}
	assertNoGitPathEvent(t, events, "two standing refusals reported in turn publish nothing new")

	mgr.MarkTargetGitPathScopeAccepted(gitDest, secrets)
	requireGitPathEvent(t, events)
	left := mgr.GitPathAcceptanceForGitTarget(gitDest)
	assert.False(t, left.Accepted, "a clean resync of secrets proves nothing about configmaps")
	assert.Equal(t, configMaps, left.RefusedCollection)
	assert.Equal(t, "configmaps refused", left.Message)

	mgr.MarkTargetGitPathScopeAccepted(gitDest, configMaps)
	requireGitPathEvent(t, events)
	assert.True(t, mgr.GitPathAcceptanceForGitTarget(gitDest).Accepted)
}

// A refusal of a second collection is recorded even when it does not change what is published: the
// first collection's refusal stays in front, and the second is still there once the first clears.
func TestGitPathAcceptance_ARefusalBehindAnotherIsKept(t *testing.T) {
	mgr := &Manager{Log: logr.Discard()}
	gitDest := types.NewResourceReference("podinfo-test", "team-a")
	configMaps := types.CollectionKeyFor(configmapsGVR, "apps")
	secrets := types.CollectionKeyFor(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, "apps")

	mgr.MarkTargetGitPathRefused(gitDest, "UnsupportedContent", "whole target refused")
	mgr.MarkTargetGitPathScopeRefused(gitDest, secrets, "UnsupportedContent", "secrets refused")
	mgr.MarkTargetGitPathScopeRefused(gitDest, configMaps, "UnsupportedContent", "configmaps refused")

	mgr.MarkTargetGitPathScopeAccepted(gitDest, types.CollectionKey{})
	assert.True(t, mgr.GitPathAcceptanceForGitTarget(gitDest).Accepted,
		"a resync that names no collection clears every write refusal")

	mgr.MarkTargetGitPathRefused(gitDest, "UnsupportedContent", "whole target refused")
	mgr.MarkTargetGitPathScopeRefused(gitDest, secrets, "UnsupportedContent", "secrets refused")
	mgr.MarkTargetGitPathScopeAccepted(gitDest, configMaps)
	unscoped := mgr.GitPathAcceptanceForGitTarget(gitDest)
	assert.False(t, unscoped.RefusedCollectionSet, "the refusal that names no collection is published first")
	assert.Contains(t, unscoped.Message, "whole target refused")
}
