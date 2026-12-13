// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/event"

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

	manager.markSnapshotSettled(target, first, generation)
	requireGitPathEvent(t, events)
	assert.Equal(t, []types.CollectionKey{second}, manager.UnsettledSnapshots(target))

	manager.markSnapshotSettled(target, first, generation)
	assertNoGitPathEvent(t, events, "a later snapshot of a settled collection moves nothing")

	manager.markSnapshotSettled(target, second, generation)
	requireGitPathEvent(t, events)
	assert.Empty(t, manager.UnsettledSnapshots(target))

	manager.RestartInitialSnapshots(target)
	assert.Len(t, manager.UnsettledSnapshots(target), 2, "a replaced worker holds none of them")
	manager.markSnapshotSettled(target, first, generation)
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
	manager.markSnapshotSettled(gitDest, apps, generation)
	requireGitPathEvent(t, events)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table("apps"), true))
	receiveOpenedWatch(t, opened)
	assertNoGitPathEvent(t, events, "a forced restart of a settled collection asks for no reconcile")

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table("apps", "ops")))
	receiveOpenedWatch(t, opened)
	requireGitPathEvent(t, events)
	manager.markSnapshotSettled(gitDest, ops, generation)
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
