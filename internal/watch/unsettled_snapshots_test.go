// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
