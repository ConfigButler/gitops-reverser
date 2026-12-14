// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/rulestore"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// A GitTarget is not Ready while a collection it watches has no snapshot in Git: what it mirrors is
// not there yet. Each collection's first settle asks for a reconcile, so Ready moves when the last one
// lands, and a later snapshot of a settled collection asks for nothing. A worker's replacement starts
// the record over, so every collection waits again for the new worker's snapshot.
func TestUnsettledSnapshots_ReadyWaitsForEveryCollectionsFirstSnapshot(t *testing.T) {
	manager, store := makeWatchedTypeManager(t)
	for _, ns := range []string{"ns-a", "ns-b"} {
		rule := watchRuleForTarget("rule-"+ns, "snap-target", ns)
		store.AddOrUpdateWatchRule(rule, ownNamespaceScope(rule),
			"snap-target", "test-ns", "test-provider", "test-ns", "test-path")
	}
	manager.refreshWatchedTypeTables()
	target := gitDestRef("snap-target")
	events := manager.GitPathEvents()

	unsettled := manager.UnsettledSnapshots(target)
	require.Len(t, unsettled, 2, "no collection has a snapshot yet")
	first, second := unsettled[0], unsettled[1]
	generation := manager.snapshotGeneration(target)
	manager.retainSettledSnapshots(target, map[types.CollectionKey]uint64{first: 1, second: 2}, unsettled)

	manager.markSnapshotSettled(target, first, 1, generation, "")
	requireGitPathEvent(t, events)
	assert.Equal(t, []types.CollectionKey{second}, manager.UnsettledSnapshots(target))

	manager.markSnapshotSettled(target, first, 1, generation, "")
	assertNoGitPathEvent(t, events, "a later snapshot of a settled collection moves nothing")

	manager.markSnapshotSettled(target, second, 2, generation, "")
	requireGitPathEvent(t, events)
	assert.Empty(t, manager.UnsettledSnapshots(target))

	manager.RestartInitialSnapshots(target)
	assert.Len(t, manager.UnsettledSnapshots(target), 2, "a replaced worker holds none of them")
	manager.markSnapshotSettled(target, first, 1, generation, "")
	assert.Len(t, manager.UnsettledSnapshots(target), 2,
		"a snapshot the old worker answers settles nothing for the new one")
}

// A pass asks for a reconcile only when it starts a collection with no settled snapshot. A restart of a
// settled one asks for nothing: a refused GitTarget forces a restart of every stream on each reconcile,
// so a reconcile asked for there would force the next one, and the target would list its whole source
// every settle window for as long as it stays refused. A collection that leaves the plan loses its
// settle, so when it comes back it waits for its first snapshot again.
func TestReplaceGitTargetWatches_AsksForAReconcileOnlyForAnUnsettledCollection(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	opened := make(chan openedWatch, 8)
	manager := &Manager{
		Log: logr.Discard(),
		targetWatchOpen: func(
			_ context.Context, _ schema.GroupVersionResource, namespace string, opts metav1.ListOptions,
		) (watch.Interface, error) {
			fw := watch.NewFake()
			opened <- openedWatch{namespace: namespace, opts: opts, watch: fw}
			return fw, nil
		},
	}
	manager.rememberGitTargetUID(gitDest.WithUID("uid-1"))
	t.Cleanup(manager.targetWatchesRunning.Wait)
	events := manager.GitPathEvents()
	table := func(namespaces ...string) WatchedTypeTable {
		scopes := map[string]string{}
		for _, ns := range namespaces {
			scopes[ns] = ""
		}
		return WatchedTypeTable{GitDest: gitDest, Types: []WatchedType{{GVR: configmapsGVR, NamespaceScopes: scopes}}}
	}
	apps := targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}.Collection()
	ops := targetWatchKey{GVR: configmapsGVR, Namespace: "ops"}.Collection()
	generation := manager.snapshotGeneration(gitDest)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table("apps")))
	receiveOpenedWatch(t, opened)
	requireGitPathEvent(t, events)
	manager.markSnapshotSettled(gitDest, apps, manager.targetWatchSet(gitDest).revisions[apps], generation, "")
	requireGitPathEvent(t, events)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table("apps"), true))
	receiveOpenedWatch(t, opened)
	assertNoGitPathEvent(t, events, "a forced restart of a settled collection asks for no reconcile")

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table("apps", "ops")))
	receiveOpenedWatch(t, opened)
	requireGitPathEvent(t, events)
	manager.markSnapshotSettled(gitDest, ops, manager.targetWatchSet(gitDest).revisions[ops], generation, "")
	requireGitPathEvent(t, events)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table("apps")))
	assertNoGitPathEvent(t, events, "stopping a collection starts nothing")
	assert.False(t, manager.snapshotsSettled(gitDest, []types.CollectionKey{ops}),
		"a collection that left the plan keeps no settle")
	assert.True(t, manager.snapshotsSettled(gitDest, []types.CollectionKey{apps}))

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table("apps", "ops")))
	receiveOpenedWatch(t, opened)
	requireGitPathEvent(t, events)
}

// A collection that leaves the plan while its snapshot is with the branch worker, and comes back,
// waits for the new stream's snapshot: the retired stream's late answer settles nothing. Settled by
// it, the collection would read as settled on its return, so Ready would not wait for its snapshot,
// that snapshot would not be initial, and its appliers could be asked before it is in Git.
func TestUnsettledSnapshots_ALateAnswerFromARetiredStreamSettlesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager, store, target := snapshotPlanManager(t)
	router := &EventRouter{WatchManager: manager, Log: logr.Discard()}
	events := manager.GitPathEvents()
	rules := map[string]k8stypes.NamespacedName{}
	addRule := func(ns string) {
		rule := watchRuleForTarget("rule-"+ns, "snap-target", ns)
		store.AddOrUpdateWatchRule(rule, ownNamespaceScope(rule),
			"snap-target", "test-ns", "test-provider", "test-ns", "test-path")
		rules[ns] = k8stypes.NamespacedName{Name: rule.Name, Namespace: rule.Namespace}
	}
	replan := func() {
		t.Helper()
		table, ok := manager.watchedTypeTableForGitDest(target)
		require.True(t, ok)
		require.NoError(t, manager.replaceGitTargetWatches(ctx, table))
	}
	addRule("ns-a")
	addRule("ns-b")
	replan()
	requireGitPathEvent(t, events)
	nsA := targetWatchKey{GVR: configmapsGVR, Namespace: "ns-a"}.Collection()
	nsB := targetWatchKey{GVR: configmapsGVR, Namespace: "ns-b"}.Collection()
	generation := manager.snapshotGeneration(target)
	settle(router, target, nsA, manager.targetWatchSet(target).revisions[nsA], generation)
	requireGitPathEvent(t, events)
	inFlight := manager.targetWatchSet(target).revisions[nsB]

	store.Delete(rules["ns-b"])
	replan()
	settle(router, target, nsB, inFlight, generation)
	drainGitPathEvents(events)
	addRule("ns-b")
	replan()

	assert.Equal(t, []types.CollectionKey{nsB}, manager.UnsettledSnapshots(target),
		"the collection waits for its new stream's snapshot")
	requireGitPathEvent(t, events) // the pass that starts it asks for a reconcile
	assert.True(t, router.initialSnapshot(target, nsB), "the new stream's snapshot is initial")
}

// drainGitPathEvents drops the reconcile requests already sent, so the next check sees only new ones.
func drainGitPathEvents(events <-chan event.GenericEvent) {
	for {
		select {
		case <-events:
		default:
			return
		}
	}
}

// A collection restarted before its first snapshot settled is settled only by the new stream's
// snapshot: the old stream's, of what may be another selection, settles nothing.
func TestUnsettledSnapshots_ARestartBeforeTheFirstSnapshotWaitsForTheNewStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager, store, target := snapshotPlanManager(t)
	router := &EventRouter{WatchManager: manager, Log: logr.Discard()}
	rule := watchRuleForTarget("rule-ns-a", "snap-target", "ns-a")
	store.AddOrUpdateWatchRule(rule, ownNamespaceScope(rule),
		"snap-target", "test-ns", "test-provider", "test-ns", "test-path")
	table, ok := manager.watchedTypeTableForGitDest(target)
	require.True(t, ok)
	nsA := targetWatchKey{GVR: configmapsGVR, Namespace: "ns-a"}.Collection()
	generation := manager.snapshotGeneration(target)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table))
	old := manager.targetWatchSet(target).revisions[nsA]
	require.NoError(t, manager.replaceGitTargetWatches(ctx, table, true))
	current := manager.targetWatchSet(target).revisions[nsA]
	require.NotEqual(t, old, current)

	settle(router, target, nsA, old, generation)
	assert.Equal(t, []types.CollectionKey{nsA}, manager.UnsettledSnapshots(target),
		"the old stream's answer settles nothing")
	settle(router, target, nsA, current, generation)
	assert.Empty(t, manager.UnsettledSnapshots(target), "the new stream's answer settles it")
}

// snapshotPlanManager is a manager that resolves its GitTarget's plan from a rule store and runs its
// streams against fake watches that never answer, so a test settles each snapshot by hand.
func snapshotPlanManager(t *testing.T) (*Manager, *rulestore.RuleStore, types.ResourceReference) {
	t.Helper()
	manager, store := makeWatchedTypeManager(t)
	target := gitDestRef("snap-target")
	manager.WatchCursorStore = &fakeWatchCursorStore{}
	manager.targetWatchOpen = func(
		_ context.Context, _ schema.GroupVersionResource, _ string, _ metav1.ListOptions,
	) (watch.Interface, error) {
		return watch.NewFake(), nil
	}
	manager.rememberGitTargetUID(target.WithUID("uid-1"))
	t.Cleanup(manager.targetWatchesRunning.Wait)
	return manager, store, target
}

// settle answers a stream's snapshot as the branch worker would once it applied it.
func settle(
	router *EventRouter, gitDest types.ResourceReference, collection types.CollectionKey, revision, generation uint64,
) {
	resultCh := make(chan git.ResyncResult, 1)
	resultCh <- git.ResyncResult{}
	router.drainScopedResync(gitDest, collection, "reconcile", revision, generation, resultCh)
}

// A GitTarget that watches nothing has nothing to wait for.
func TestUnsettledSnapshots_NoneForAGitTargetThatWatchesNothing(t *testing.T) {
	manager, _ := makeWatchedTypeManager(t)
	assert.Empty(t, manager.UnsettledSnapshots(gitDestRef("no-rules")))
}

func assertNoGitPathEvent(t *testing.T, events <-chan event.GenericEvent, msg string) {
	t.Helper()
	select {
	case <-events:
		t.Fatal(msg)
	case <-time.After(50 * time.Millisecond):
	}
}

// A resync's verdict on the Git path counts only from the stream the plan runs for its collection,
// under the current generation, as a settle does. A success from a stream a restart retired, still in
// flight, used to clear the refusal its replacement had reported.
func TestGitPathAcceptance_ARetiredStreamsAnswerChangesNothing(t *testing.T) {
	configmaps := types.CollectionKeyFor(configmapsGVR, "")
	gitDest := types.NewResourceReference("alpha", "team-a")
	m := &Manager{Log: logr.Discard()}
	router := &EventRouter{WatchManager: m, Log: logr.Discard()}
	m.retainSettledSnapshots(gitDest, map[types.CollectionKey]uint64{configmaps: 2}, nil)
	generation := m.snapshotGeneration(gitDest)
	drain := func(revision, generation uint64, err error) {
		resultCh := make(chan git.ResyncResult, 1)
		resultCh <- git.ResyncResult{Err: err}
		router.drainScopedResync(gitDest, configmaps, "reconcile", revision, generation, resultCh)
	}
	refusal := &manifestanalyzer.AcceptanceRefusedError{Issues: []manifestanalyzer.AcceptanceIssue{{
		Kind: manifestanalyzer.IssueRenderDoesNotMatchLive, Message: "token does not match live",
	}}}

	drain(1, generation, refusal)
	assert.True(t, m.GitPathAcceptanceForGitTarget(gitDest).Accepted, "a retired stream's refusal is not recorded")

	drain(2, generation, refusal)
	require.False(t, m.GitPathAcceptanceForGitTarget(gitDest).Accepted)
	drain(1, generation, nil)
	assert.False(t, m.GitPathAcceptanceForGitTarget(gitDest).Accepted,
		"a late success from the retired stream clears nothing")

	m.RestartInitialSnapshots(gitDest)
	drain(2, generation, nil)
	assert.False(t, m.GitPathAcceptanceForGitTarget(gitDest).Accepted,
		"a replaced worker's answer clears nothing")
	drain(2, m.snapshotGeneration(gitDest), nil)
	assert.True(t, m.GitPathAcceptanceForGitTarget(gitDest).Accepted, "the current stream's success clears it")
}

// A snapshot that failed settled its collection, so appliers are not held on it, but it is not in Git.
// The GitTarget reads it (FailedSnapshots) until a later snapshot of the collection settles without
// failing. A failure starting or ending asks for a reconcile; one that only changes its message asks
// for nothing, since a failing GitTarget is re-checked on every reconcile.
func TestFailedSnapshots_StandUntilALaterSnapshotReachesGit(t *testing.T) {
	manager, store := makeWatchedTypeManager(t)
	rule := watchRuleForTarget("rule-ns-a", "snap-target", "ns-a")
	store.AddOrUpdateWatchRule(rule, ownNamespaceScope(rule),
		"snap-target", "test-ns", "test-provider", "test-ns", "test-path")
	manager.refreshWatchedTypeTables()
	target := gitDestRef("snap-target")
	events := manager.GitPathEvents()
	unsettled := manager.UnsettledSnapshots(target)
	require.Len(t, unsettled, 1)
	collection := unsettled[0]
	generation := manager.snapshotGeneration(target)
	manager.retainSettledSnapshots(target, map[types.CollectionKey]uint64{collection: 1}, unsettled)
	router := &EventRouter{WatchManager: manager, Log: logr.Discard()}
	drain := func(err error) {
		resultCh := make(chan git.ResyncResult, 1)
		resultCh <- git.ResyncResult{Err: err}
		router.drainScopedResync(target, collection, "reconcile", 1, generation, resultCh)
	}

	drain(errors.New("push failed"))
	requireGitPathEvent(t, events)
	assert.Empty(t, manager.UnsettledSnapshots(target), "a failed snapshot settled")
	assert.Equal(t, []SnapshotFailure{{Collection: collection, Message: "push failed"}},
		manager.FailedSnapshots(target))

	drain(errors.New("push failed again"))
	assertNoGitPathEvent(t, events, "a failure that only changes its message asks for nothing")
	assert.Equal(t, "push failed again", manager.FailedSnapshots(target)[0].Message)

	drain(nil)
	requireGitPathEvent(t, events)
	assert.Empty(t, manager.FailedSnapshots(target), "a snapshot that reached Git ends the failure")

	drain(errors.New("push failed"))
	requireGitPathEvent(t, events)
	drain(&manifestanalyzer.AcceptanceRefusedError{Issues: []manifestanalyzer.AcceptanceIssue{{
		Kind: manifestanalyzer.IssueForeignFile, Path: "notes.txt",
	}}})
	assert.Empty(t, manager.FailedSnapshots(target), "a refusal is published as GitPathAccepted, not as a failure")
}
