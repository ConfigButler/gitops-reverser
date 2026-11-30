// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/queue"
	"github.com/ConfigButler/gitops-reverser/internal/reconcile"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

func TestTargetWatchKeys_UsesOneWatchPerScope(t *testing.T) {
	clusterRoles := schema.GroupVersionResource{
		Group:    "rbac.authorization.k8s.io",
		Version:  "v1",
		Resource: "clusterroles",
	}
	table := WatchedTypeTable{
		GitDest: types.NewResourceReference("target", "default"),
		Types: []WatchedType{
			{GVR: configmapsGVR, NamespaceScopes: map[string]string{"apps": "", "ops": ""}},
			{GVR: clusterRoles, NamespaceScopes: map[string]string{"": ""}},
		},
	}

	assert.Equal(t, []targetWatchKey{
		{GVR: configmapsGVR, Namespace: "apps"},
		{GVR: configmapsGVR, Namespace: "ops"},
		{GVR: clusterRoles},
	}, targetWatchKeys(table))
}

// A cluster-wide selection and a named-namespace selection on the SAME GVR are two streams.
// Collapsing them to one all-namespaces watch gave the named rule events from every namespace
// the credential could read. The resolver refuses that pair on one GitTarget (collection_overlap.go);
// the planner still never collapses it.
func TestTargetWatchKeys_NamedAndClusterWideScopesStayDistinctStreams(t *testing.T) {
	table := WatchedTypeTable{
		GitDest: types.NewResourceReference("target", "default"),
		Types: []WatchedType{{
			GVR:             configmapsGVR,
			NamespaceScopes: map[string]string{"": "", "team-a": ""},
		}},
	}

	assert.Equal(t, []targetWatchKey{
		{GVR: configmapsGVR},
		{GVR: configmapsGVR, Namespace: "team-a"},
	}, targetWatchKeys(table), "a cluster-wide selection must not swallow the named-namespace stream")
}

// Two served versions of one resource, selected under the same scope, are ONE collection: one sweep
// boundary, one render-fidelity scope, one coalescing key. Streaming both would put two
// snapshots on that boundary, each sweeping the documents the other gathered.
func TestTargetWatchStreams_OneStreamPerCollectionAcrossServedVersions(t *testing.T) {
	v1beta1 := schema.GroupVersionResource{Group: "apps", Version: "v1beta1", Resource: "deployments"}
	v1 := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	table := WatchedTypeTable{
		GitDest: types.NewResourceReference("target", "default"),
		Types: []WatchedType{
			{GVR: v1beta1, NamespaceScopes: map[string]string{"team-a": ""}},
			{GVR: v1, Preferred: true, NamespaceScopes: map[string]string{"team-a": ""}},
		},
	}

	streams := targetWatchStreams(table)

	require.Len(t, streams, 1, "one collection is one stream, whatever versions serve it")
	_, ok := streams[targetWatchKey{GVR: v1, Namespace: "team-a"}]
	require.True(t, ok, "the preferred served version is the one streamed")
}

// The choice must be stable: a re-declare that flapped the served version would cancel the
// stream and replay the whole collection every time.
func TestTargetWatchStreams_ServedVersionChoiceIsStable(t *testing.T) {
	v1 := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	v2 := schema.GroupVersionResource{Group: "apps", Version: "v2", Resource: "deployments"}
	scopes := map[string]string{"": ""}
	ascending := WatchedTypeTable{Types: []WatchedType{
		{GVR: v1, NamespaceScopes: scopes}, {GVR: v2, NamespaceScopes: scopes},
	}}
	descending := WatchedTypeTable{Types: []WatchedType{
		{GVR: v2, NamespaceScopes: scopes}, {GVR: v1, NamespaceScopes: scopes},
	}}

	assert.Equal(t, targetWatchKeys(ascending), targetWatchKeys(descending),
		"neither declaration order nor map iteration may decide which version streams")
	_, ok := targetWatchStreams(ascending)[targetWatchKey{GVR: v2}]
	assert.True(t, ok, "with no preferred record the higher-sorting version wins, deterministically")
}

// A served-version change is the specification change that restarts a collection: the same
// collection reopens at the new version, and its first session replays rather than resuming.
func TestReplaceGitTargetWatches_ReusesUnchangedSetAndRestartsOnSpecChange(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	opened := make(chan openedWatch, 4)
	store := &fakeWatchCursorStore{rv: "41", ok: true}
	manager := &Manager{
		Log:              logr.Discard(),
		WatchCursorStore: store,
		targetWatchOpen: func(
			_ context.Context,
			_ schema.GroupVersionResource,
			namespace string,
			opts metav1.ListOptions,
		) (watch.Interface, error) {
			fw := watch.NewFake()
			opened <- openedWatch{namespace: namespace, opts: opts, watch: fw}
			return fw, nil
		},
	}
	manager.rememberGitTargetUID(gitDest.WithUID("uid-1"))
	t.Cleanup(manager.targetWatchesRunning.Wait)

	first := WatchedTypeTable{
		GitDest: gitDest,
		Types: []WatchedType{{
			GVR:             configmapsGVR,
			NamespaceScopes: map[string]string{"apps": ""},
		}},
	}
	require.NoError(t, manager.replaceGitTargetWatches(ctx, first))
	initial := receiveOpenedWatch(t, opened)
	assert.Equal(t, "apps", initial.namespace)
	assert.True(t, *initial.opts.SendInitialEvents)
	assert.Equal(t, metav1.ResourceVersionMatchNotOlderThan, initial.opts.ResourceVersionMatch)
	assert.True(t, initial.opts.AllowWatchBookmarks)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, first))
	assertNoOpenedWatch(t, opened)

	changed := WatchedTypeTable{
		GitDest: gitDest,
		Types: []WatchedType{{
			GVR:             schema.GroupVersionResource{Version: "v2", Resource: "configmaps"},
			NamespaceScopes: map[string]string{"apps": ""},
		}},
	}
	require.NoError(t, manager.replaceGitTargetWatches(ctx, changed))
	restarted := receiveOpenedWatch(t, opened)
	assert.Equal(t, "apps", restarted.namespace)
	assert.True(t, *restarted.opts.SendInitialEvents,
		"a target-watch replacement must replay the existing scope for its new fidelity epoch")
	assert.Empty(t, restarted.opts.ResourceVersion,
		"the first session of a replacement must not resume an old epoch from a durable cursor")
}

func TestRouteLiveTargetWatchEvent_ForwardsObjectEventsAsCommitter(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	manager := &Manager{EventRouter: router}

	obj := configMapObject("12")
	_, err := manager.routeLiveTargetWatchEvent(
		context.Background(),
		logr.Discard(),
		gitDest,
		testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
		watch.Event{Type: watch.Added, Object: obj},
	)

	require.NoError(t, err)
	require.Len(t, enqueuer.events, 1)
	event := enqueuer.events[0]
	assert.Equal(t, "CREATE", event.Operation)
	assert.Equal(t, "target", event.GitTargetName)
	assert.Equal(t, "default", event.GitTargetNamespace)
	assert.Empty(t, event.UserInfo.Username, "configured-author watch events leave the actor empty")
	assert.NotNil(t, event.Object)
	assert.Empty(t, event.Object.GetResourceVersion(), "live events are sanitized before entering Git")
}

// The source collection is stamped where it is known. Downstream it cannot be reconstructed: an
// object does not name the collection (all namespaces or one, which selector) that delivered it.
func TestRouteLiveTargetWatchEvent_StampsTheProducingCollection(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	manager := &Manager{EventRouter: router}
	watching := testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"})

	_, err := manager.routeLiveTargetWatchEvent(
		context.Background(),
		logr.Discard(),
		gitDest,
		watching,
		watch.Event{Type: watch.Added, Object: configMapObject("12")},
	)

	require.NoError(t, err)
	require.Len(t, enqueuer.events, 1)
	assert.Equal(t, types.CollectionKeyFor(configmapsGVR, "apps"), enqueuer.events[0].SourceCollection)
}

// A selected collection is observed through its whole lifecycle: there is no per-rule operation
// filter left to drop a create, an update or a deletion before it reaches the writer. What a
// deletion does to Git is the GitTarget's prune mode, decided downstream.
func TestRouteLiveTargetWatchEvent_ForwardsEveryObjectEventType(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	gitDest := types.NewResourceReference("my-target", "my-ns")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	manager := &Manager{EventRouter: router}
	watching := testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"})

	for _, ev := range []watch.Event{
		{Type: watch.Added, Object: configMapObject("12")},
		{Type: watch.Modified, Object: terminatingConfigMapObject("13")},
		{Type: watch.Deleted, Object: configMapObject("14")},
	} {
		_, err := manager.routeLiveTargetWatchEvent(context.Background(), logr.Discard(), gitDest, watching, ev)
		require.NoError(t, err)
	}

	require.Len(t, enqueuer.events, 3, "every object event reaches the writer")
	assert.Equal(t, "CREATE", enqueuer.events[0].Operation)
	assert.Equal(t, "DELETE", enqueuer.events[1].Operation)
	assert.Equal(t, "DELETE", enqueuer.events[2].Operation)
	routed, ok := telemetry.CollectInt64Sum(reader, watchEventsMetric, ingestMatch(watchOutcomeRouted))
	require.True(t, ok)
	assert.Equal(t, int64(3), routed, "each delivered event is counted once, as routed")
}

func TestRouteLiveTargetWatchEvent_AttributesAuthorFromResolver(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	manager := &Manager{
		EventRouter: router,
		AuthorResolver: NewAuthorResolver(
			&fakeLookup{
				resolution: queue.AuthorResolution{
					Fact:   queue.AuthorFact{Author: "alice", Email: "alice@example.com"},
					Result: queue.AttributionUIDVersion,
				},
			},
			time.Second, logr.Discard(), nil,
		),
	}

	_, err := manager.routeLiveTargetWatchEvent(
		context.Background(),
		logr.Discard(),
		gitDest,
		testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
		watch.Event{Type: watch.Added, Object: configMapObject("12")},
	)

	require.NoError(t, err)
	require.Len(t, enqueuer.events, 1)
	assert.Equal(t, "alice", enqueuer.events[0].UserInfo.Username, "a matched audit fact names the commit author")
	assert.Equal(t, "alice@example.com", enqueuer.events[0].UserInfo.Email)
}

// TestRouteLiveTargetWatchEvent_DeletionTimestampRendersAsDelete proves the
// deletion-as-intent rule: a MODIFIED carrying a deletionTimestamp renders as a
// bodyless DELETE (the object is logically absent), not an UPDATE that would commit
// the terminating state.
func TestRouteLiveTargetWatchEvent_DeletionTimestampRendersAsDelete(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	manager := &Manager{EventRouter: router}

	_, err := manager.routeLiveTargetWatchEvent(
		context.Background(),
		logr.Discard(),
		gitDest,
		testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
		watch.Event{Type: watch.Modified, Object: terminatingConfigMapObject("20")},
	)

	require.NoError(t, err)
	require.Len(t, enqueuer.events, 1)
	assert.Equal(t, "DELETE", enqueuer.events[0].Operation,
		"a terminating object renders as a removal, not an update")
	assert.Nil(t, enqueuer.events[0].Object, "a DELETE event carries no body")
	assert.Equal(t, "demo", enqueuer.events[0].Identifier.Name)
}

// TestRouteLiveTargetWatchEvent_ModifiedWithoutDeletionTimestampRendersAsUpdate is
// the guard: a normal MODIFIED still renders as a sanitized UPDATE.
func TestRouteLiveTargetWatchEvent_ModifiedWithoutDeletionTimestampRendersAsUpdate(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	manager := &Manager{EventRouter: router}

	_, err := manager.routeLiveTargetWatchEvent(
		context.Background(),
		logr.Discard(),
		gitDest,
		testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
		watch.Event{Type: watch.Modified, Object: configMapObject("21")},
	)

	require.NoError(t, err)
	require.Len(t, enqueuer.events, 1)
	assert.Equal(t, "UPDATE", enqueuer.events[0].Operation)
	assert.NotNil(t, enqueuer.events[0].Object, "an UPDATE carries the sanitized object")
}

// TestRouteLiveTargetWatchEvent_TerminatingThenDeletedAreIdenticalRemovals proves the
// follow-on events fold: the deletionTimestamp MODIFIED and the eventual DELETED emit
// the same bodyless removal for the same path, so the writer collapses the second to
// a no-op against the already-absent file.
func TestRouteLiveTargetWatchEvent_TerminatingThenDeletedAreIdenticalRemovals(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	manager := &Manager{EventRouter: router}
	key := targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}

	_, err := manager.routeLiveTargetWatchEvent(context.Background(), logr.Discard(), gitDest, testStream(key),
		watch.Event{Type: watch.Modified, Object: terminatingConfigMapObject("20")})
	require.NoError(t, err)
	_, err = manager.routeLiveTargetWatchEvent(context.Background(), logr.Discard(), gitDest, testStream(key),
		watch.Event{Type: watch.Deleted, Object: configMapObject("22")})
	require.NoError(t, err)

	require.Len(t, enqueuer.events, 2)
	assert.Equal(t, "DELETE", enqueuer.events[0].Operation)
	assert.Equal(t, "DELETE", enqueuer.events[1].Operation)
	assert.Equal(t, enqueuer.events[0].Identifier, enqueuer.events[1].Identifier,
		"both removals target the same path, so the writer folds the second to a no-op")
}

func TestHandleTargetWatchSessionEvent_CompletesReplayWithoutRouter(t *testing.T) {
	manager := &Manager{}
	gitDest := types.NewResourceReference("target", "default")
	key := targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}
	var replay replaySnapshot

	replaying, err := manager.handleTargetWatchSessionEvent(
		context.Background(),
		logr.Discard(),
		gitDest,
		testStream(key),
		watch.Event{Type: watch.Added, Object: configMapObject("10")},
		true,
		&replay,
	)
	require.NoError(t, err)
	assert.True(t, replaying)
	require.Len(t, replay.desired, 1)

	bookmark := &unstructured.Unstructured{}
	bookmark.SetResourceVersion("11")
	bookmark.SetAnnotations(map[string]string{metav1.InitialEventsAnnotationKey: "true"})
	replaying, err = manager.handleTargetWatchSessionEvent(
		context.Background(),
		logr.Discard(),
		gitDest,
		testStream(key),
		watch.Event{Type: watch.Bookmark, Object: bookmark},
		true,
		&replay,
	)
	require.NoError(t, err)
	assert.False(t, replaying)
	assert.Empty(t, replay.desired)
}

func TestTargetWatchReplayAndStream_ReturnsWhenContextCancels(t *testing.T) {
	fw := watch.NewFake()
	manager := &Manager{
		Log: logr.Discard(),
		targetWatchOpen: func(
			_ context.Context,
			_ schema.GroupVersionResource,
			_ string,
			_ metav1.ListOptions,
		) (watch.Interface, error) {
			return fw, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.targetWatchReplayAndStream(
			ctx,
			logr.Discard(),
			types.NewResourceReference("target", "default"),
			testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
			false,
		)
	}()

	fw.Add(configMapObject("10"))
	bookmark := &unstructured.Unstructured{}
	bookmark.SetResourceVersion("11")
	bookmark.SetAnnotations(map[string]string{metav1.InitialEventsAnnotationKey: "true"})
	fw.Action(watch.Bookmark, bookmark)
	cancel()

	require.NoError(t, <-done)
}

func TestTargetWatchReplayAndStream_FallsBackWhenReplayWatchIsForbidden(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	fw := watch.NewFake()
	openCount := 0
	listed := make(chan struct{})
	manager := &Manager{
		Log: logr.Discard(),
		targetWatchOpen: func(
			_ context.Context,
			_ schema.GroupVersionResource,
			_ string,
			opts metav1.ListOptions,
		) (watch.Interface, error) {
			openCount++
			if opts.SendInitialEvents != nil && *opts.SendInitialEvents {
				return nil, errors.New("sendInitialEvents: Forbidden: sendInitialEvents is forbidden")
			}
			return fw, nil
		},
		targetWatchList: func(
			_ context.Context,
			_ schema.GroupVersionResource,
			_ string,
			_ metav1.ListOptions,
		) (*unstructured.UnstructuredList, error) {
			list := &unstructured.UnstructuredList{}
			list.SetResourceVersion("9")
			close(listed)
			return list, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.targetWatchReplayAndStream(
			ctx,
			logr.Discard(),
			gitDest,
			testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
			true,
		)
	}()

	select {
	case <-listed:
	case <-time.After(time.Second):
		t.Fatal("expected fallback list to run")
	}
	cancel()

	require.NoError(t, <-done)
	assert.Equal(t, 2, openCount)
}

func TestTargetWatchReplayAndStream_ResumesFromStoredCursor(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	fw := watch.NewFake()
	store := &fakeWatchCursorStore{rv: "41", ok: true}
	manager := &Manager{
		Log:              logr.Discard(),
		EventRouter:      router,
		WatchCursorStore: store,
		targetWatchOpen: func(
			_ context.Context,
			_ schema.GroupVersionResource,
			_ string,
			opts metav1.ListOptions,
		) (watch.Interface, error) {
			assert.Nil(t, opts.SendInitialEvents)
			assert.Equal(t, "41", opts.ResourceVersion)
			return fw, nil
		},
		targetWatchList: func(
			_ context.Context,
			_ schema.GroupVersionResource,
			_ string,
			_ metav1.ListOptions,
		) (*unstructured.UnstructuredList, error) {
			t.Fatal("cursor resume should not list")
			return nil, errors.New("cursor resume should not list")
		},
	}
	// The data-plane gitDest carries no UID (it comes from the rule-derived watch
	// table); the controller's Declare is what teaches the manager the UID.
	manager.rememberGitTargetUID(gitDest.WithUID("uid-1"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.targetWatchReplayAndStream(
			ctx,
			logr.Discard(),
			gitDest,
			testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
			true,
		)
	}()

	fw.Modify(configMapObject("42"))
	require.Eventually(t, func() bool {
		return len(enqueuer.snapshot()) == 1
	}, time.Second, 10*time.Millisecond)
	cancel()

	require.NoError(t, <-done)
	assert.Equal(t, "42", store.lastRecordedRV())
	assert.Equal(t, "uid-1", store.lastRecordedUID(), "cursor is keyed by the remembered GitTarget UID")
	assert.Equal(t, "UPDATE", enqueuer.snapshot()[0].Operation)
}

func TestOpenTargetWatch_UsesConfiguredHook(t *testing.T) {
	fw := watch.NewFake()
	manager := &Manager{
		Log: logr.Discard(),
		targetWatchOpen: func(
			_ context.Context,
			gvr schema.GroupVersionResource,
			namespace string,
			opts metav1.ListOptions,
		) (watch.Interface, error) {
			assert.Equal(t, configmapsGVR, gvr)
			assert.Equal(t, "apps", namespace)
			assert.Equal(t, "42", opts.ResourceVersion)
			return fw, nil
		},
	}

	w, err := manager.openTargetWatch(
		context.Background(),
		configPlaneClusterID,
		targetWatchKey{GVR: configmapsGVR, Namespace: "apps"},
		metav1.ListOptions{ResourceVersion: "42"},
	)
	require.NoError(t, err)
	assert.Same(t, fw, w)
}

func TestTargetWatchOperationHelpers(t *testing.T) {
	keys := sortedTargetWatchKeys(map[targetWatchKey]struct{}{
		{GVR: configmapsGVR, Namespace: "b"}: {},
		{GVR: configmapsGVR, Namespace: "a"}: {},
	})
	require.Len(t, keys, 2)
	assert.Equal(t, "a", keys[0].Namespace)

	assert.Equal(t, "DELETE", operationForWatchEvent(watch.Deleted))
	assert.Empty(t, operationForWatchEvent(watch.Error))

	// Deletion-as-intent: a deletionTimestamp forces DELETE regardless of event type;
	// otherwise the helper mirrors operationForWatchEvent.
	assert.Equal(t, "UPDATE", operationForLiveTargetWatchEvent(watch.Modified, configMapObject("1")))
	assert.Equal(t, "DELETE", operationForLiveTargetWatchEvent(watch.Modified, terminatingConfigMapObject("1")))
	assert.Equal(t, "CREATE", operationForLiveTargetWatchEvent(watch.Added, configMapObject("1")))
	assert.Equal(t, "DELETE", operationForLiveTargetWatchEvent(watch.Added, terminatingConfigMapObject("1")))
}

func TestFoldTargetReplayEvent_AccumulatesUntilInitialEventsBookmark(t *testing.T) {
	manager := &Manager{}
	gitDest := types.NewResourceReference("target", "default")
	key := targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}
	var replay replaySnapshot

	done, rv, err := manager.foldTargetReplayEvent(
		logr.Discard(),
		gitDest,
		testStream(key),
		watch.Event{Type: watch.Added, Object: configMapObject("10")},
		&replay,
	)
	require.NoError(t, err)
	assert.False(t, done)
	assert.Empty(t, rv)
	require.Len(t, replay.desired, 1)

	bookmark := &unstructured.Unstructured{}
	bookmark.SetResourceVersion("11")
	bookmark.SetAnnotations(map[string]string{metav1.InitialEventsAnnotationKey: "true"})
	done, rv, err = manager.foldTargetReplayEvent(
		logr.Discard(),
		gitDest,
		testStream(key),
		watch.Event{Type: watch.Bookmark, Object: bookmark},
		&replay,
	)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, "11", rv)
}

func TestForgetGitTargetWatches_CancelsAndRemovesSet(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := make(chan struct{})
	childCtx, childCancel := context.WithCancel(ctx)
	watchKey := targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}
	manager := &Manager{}
	manager.targetWatchSet(gitDest).streams[watchKey.Collection()] = &runningTargetWatch{gate: &producerGate{},
		key: watchKey,
		cancel: func() {
			childCancel()
			close(cancelled)
		},
	}

	// Forget only cancels and drops in-memory state; the durable cursors are left to
	// expire by TTL, so a recreated GitTarget (new UID) never inherits them.
	manager.forgetGitTargetWatches(gitDest)

	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("expected target watch cancellation")
	}
	require.ErrorIs(t, childCtx.Err(), context.Canceled)
	assert.Empty(t, manager.targetWatches)
}

func TestTargetWatchReplayAndStream_ExpiredCursorFallsBackToFreshReplay(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default").WithUID("uid-1")
	store := &fakeWatchCursorStore{rv: "41", ok: true}
	fresh := watch.NewFake()
	var resumeAttempts, replayOpens int
	manager := &Manager{
		Log:              logr.Discard(),
		WatchCursorStore: store,
		targetWatchOpen: func(
			_ context.Context,
			_ schema.GroupVersionResource,
			_ string,
			opts metav1.ListOptions,
		) (watch.Interface, error) {
			if opts.ResourceVersion == "41" && opts.SendInitialEvents == nil {
				resumeAttempts++
				return nil, apierrors.NewResourceExpired("resourceVersion too old")
			}
			require.NotNil(t, opts.SendInitialEvents)
			assert.True(t, *opts.SendInitialEvents)
			replayOpens++
			return fresh, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.targetWatchReplayAndStream(
			ctx, logr.Discard(), gitDest,
			testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}), true,
		)
	}()

	// The stale cursor fails to resume (410 Gone), so the watch rebuilds from a fresh
	// sendInitialEvents replay, which overwrites the cursor — no delete required.
	fresh.Add(configMapObject("42"))
	bookmark := &unstructured.Unstructured{}
	bookmark.SetResourceVersion("43")
	bookmark.SetAnnotations(map[string]string{metav1.InitialEventsAnnotationKey: "true"})
	fresh.Action(watch.Bookmark, bookmark)
	require.Eventually(t, func() bool {
		return store.lastRecordedRV() == "43"
	}, time.Second, 10*time.Millisecond)
	cancel()

	require.NoError(t, <-done)
	assert.Equal(t, 1, resumeAttempts)
	assert.Equal(t, 1, replayOpens)
	assert.Equal(t, "uid-1", store.lastLookedUpUID(), "the GitTarget UID scopes the cursor lookup")
	assert.Equal(t, "uid-1", store.lastRecordedUID(), "the GitTarget UID scopes the cursor write")
}

func TestManager_GitTargetUIDLifecycle(t *testing.T) {
	m := &Manager{}
	gitDest := types.NewResourceReference("target", "default")

	// A UID-less data-plane gitDest resolves to nothing until the controller's Declare
	// teaches the manager the UID.
	assert.Empty(t, m.resolveGitTargetUID(gitDest))

	m.rememberGitTargetUID(gitDest.WithUID("uid-1"))
	assert.Equal(t, "uid-1", m.resolveGitTargetUID(gitDest), "the data-plane gitDest resolves via the remembered map")
	assert.Equal(t, "uid-9", m.resolveGitTargetUID(gitDest.WithUID("uid-9")), "an explicit UID on gitDest wins")

	// A UID-less forget (the delete path's NotFound reaction) is a no-op: it must not wipe the
	// stored UID, or a delete racing behind a same-name recreate would drop the fresh cursor.
	m.forgetGitTargetUID(gitDest)
	assert.Equal(t, "uid-1", m.resolveGitTargetUID(gitDest), "UID-less forget leaves the stored UID intact")

	// A forget carrying a stale UID is likewise ignored; only a matching UID clears the entry.
	m.forgetGitTargetUID(gitDest.WithUID("uid-9"))
	assert.Equal(t, "uid-1", m.resolveGitTargetUID(gitDest), "a non-matching UID does not evict the entry")

	m.forgetGitTargetUID(gitDest.WithUID("uid-1"))
	assert.Empty(t, m.resolveGitTargetUID(gitDest), "the matching UID clears the entry")
}

func receiveOpenedWatch(t *testing.T, opened <-chan openedWatch) openedWatch {
	t.Helper()
	select {
	case got := <-opened:
		return got
	case <-time.After(time.Second):
		t.Fatal("expected target watch to open")
		return openedWatch{}
	}
}

func assertNoOpenedWatch(t *testing.T, opened <-chan openedWatch) {
	t.Helper()
	select {
	case got := <-opened:
		got.watch.Stop()
		t.Fatalf("unexpected target watch opened for namespace %q", got.namespace)
	case <-time.After(50 * time.Millisecond):
	}
}

type openedWatch struct {
	namespace string
	opts      metav1.ListOptions
	watch     *watch.FakeWatcher
}

type recordingEnqueuer struct {
	mu     sync.Mutex
	events []git.Event
}

func (r *recordingEnqueuer) Enqueue(event git.Event) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return true
}

// snapshot returns a copy of the recorded events under lock, safe to read while a
// watch goroutine is still enqueuing.
func (r *recordingEnqueuer) snapshot() []git.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]git.Event(nil), r.events...)
}

func configMapObject(rv string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"namespace":       "apps",
			"name":            "demo",
			"resourceVersion": rv,
		},
		"data": map[string]interface{}{"key": "value"},
	}}
	obj.SetNamespace("apps")
	obj.SetName("demo")
	obj.SetResourceVersion(rv)
	return obj
}

// terminatingConfigMapObject is a ConfigMap that has been marked for deletion: it
// carries a deletionTimestamp (and a finalizer keeping it alive) but still exists in
// the cluster. It models the object the watch delivers as a MODIFIED while Kubernetes
// finalization is in flight.
func terminatingConfigMapObject(rv string) *unstructured.Unstructured {
	obj := configMapObject(rv)
	obj.SetDeletionTimestamp(&metav1.Time{Time: time.Unix(0, 0).UTC()})
	obj.SetFinalizers([]string{"example.com/cleanup"})
	return obj
}

type fakeWatchCursorStore struct {
	mu                 sync.Mutex
	rv                 string
	ok                 bool
	recordedRV         string
	recordedUID        string
	recordedCollection types.CollectionKey
	lookedUpUID        string
	lookedUpCollection types.CollectionKey
}

func (f *fakeWatchCursorStore) LookupWatchCursor(
	_ context.Context,
	gitTargetUID string,
	collection types.CollectionKey,
) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookedUpUID = gitTargetUID
	f.lookedUpCollection = collection
	return f.rv, f.ok
}

func (f *fakeWatchCursorStore) RecordWatchCursor(
	_ context.Context,
	gitTargetUID string,
	collection types.CollectionKey,
	rv string,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordedUID = gitTargetUID
	f.recordedCollection = collection
	f.recordedRV = rv
	return nil
}

// lastRecordedRV, lastRecordedUID, and lastLookedUpUID read the recorded values under
// lock, safe to call while a watch goroutine is still recording cursors.
func (f *fakeWatchCursorStore) lastRecordedRV() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recordedRV
}

func (f *fakeWatchCursorStore) lastRecordedUID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recordedUID
}

func (f *fakeWatchCursorStore) lastLookedUpUID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookedUpUID
}

// TestFollowFactsForWatch_ReferenceCountsPerTypeAndRoute proves the fan-out is driven by the
// watches themselves. A type is followed while at least one watch covers it and unfollowed when the
// last one goes away, so facts for a type nobody watches are appended to a stream and never
// received — which is the only reason publishing per type is cheaper than publishing everything.
//
// The reference count is the part that has to be right. Several WatchRules and several GitTargets
// routinely cover one type; a plain set would unfollow on the first watch to stop and silently kill
// attribution for the ones still running.
func TestFollowFactsForWatch_ReferenceCountsPerTypeAndRoute(t *testing.T) {
	manager := &Manager{FactStreams: queue.NewFactStreamSet()}
	gitDest := types.NewResourceReference("target", "default")
	other := types.NewResourceReference("second-target", "default")

	releaseFirst := manager.followFactsForWatch(gitDest, targetWatchKey{GVR: configmapsGVR, Namespace: "apps"})
	require.Equal(t, 1, manager.FactStreams.Len())

	// A second watch on the SAME type in another namespace, and a second GitTarget on the same
	// type, both share one stream: a fact names a write that happened, not a consumer interested
	// in it.
	releaseSecond := manager.followFactsForWatch(gitDest, targetWatchKey{GVR: configmapsGVR, Namespace: "ops"})
	releaseThird := manager.followFactsForWatch(other, targetWatchKey{GVR: configmapsGVR})
	assert.Equal(t, 1, manager.FactStreams.Len(), "one type is one stream, however many watches cover it")

	// A different type is a different stream.
	releaseDeployments := manager.followFactsForWatch(gitDest, targetWatchKey{GVR: resolverGVR})
	assert.Equal(t, 2, manager.FactStreams.Len())

	releaseFirst()
	releaseFirst() // idempotent: a watch torn down on both an error path and its deferred cleanup
	assert.Equal(t, 2, manager.FactStreams.Len(), "the type stays followed while another watch needs it")

	releaseSecond()
	releaseThird()
	assert.Equal(t, 1, manager.FactStreams.Len(), "the last watch on a type unfollows it")

	releaseDeployments()
	assert.Zero(t, manager.FactStreams.Len())
}

// Configured-author mode has no follower and no index, so a watch takes no subscription. The nil
// check is what keeps attribution optional rather than merely disabled.
func TestFollowFactsForWatch_IsANoOpWithoutAttribution(t *testing.T) {
	manager := &Manager{}
	release := manager.followFactsForWatch(
		types.NewResourceReference("target", "default"),
		targetWatchKey{GVR: configmapsGVR},
	)
	require.NotNil(t, release, "the release must be safe to defer even with attribution off")
	release()
}

// planTestManager is a manager whose target watches open fake watches, recording each one so a
// test can tell which collections were started and which were left alone.
func planTestManager(t *testing.T, gitDest types.ResourceReference) (*Manager, chan openedWatch) {
	t.Helper()
	opened := make(chan openedWatch, 8)
	manager := &Manager{
		Log:              logr.Discard(),
		WatchCursorStore: &fakeWatchCursorStore{},
		targetWatchOpen: func(
			_ context.Context,
			_ schema.GroupVersionResource,
			namespace string,
			opts metav1.ListOptions,
		) (watch.Interface, error) {
			fw := watch.NewFake()
			opened <- openedWatch{namespace: namespace, opts: opts, watch: fw}
			return fw, nil
		},
	}
	manager.rememberGitTargetUID(gitDest.WithUID("uid-1"))
	// A test cancels its streams on return; wait for their goroutines too, or their last session
	// still records metrics while the next test resets the global exporter.
	t.Cleanup(manager.targetWatchesRunning.Wait)
	return manager, opened
}

// planTable is a one-type table watching the given namespaces.
func planTable(gitDest types.ResourceReference, namespaces ...string) WatchedTypeTable {
	scopes := map[string]string{}
	for _, ns := range namespaces {
		scopes[ns] = ""
	}
	return WatchedTypeTable{
		GitDest: gitDest,
		Types:   []WatchedType{{GVR: configmapsGVR, NamespaceScopes: scopes}},
	}
}

func assertStillRunning(t *testing.T, w openedWatch) {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	assert.False(t, w.watch.IsStopped(),
		"the stream for namespace %q must be left alone by an unrelated plan change", w.namespace)
}

func assertStopped(t *testing.T, w openedWatch) {
	t.Helper()
	assert.Eventually(t, w.watch.IsStopped, time.Second, 10*time.Millisecond,
		"expected the stream for namespace %q to be cancelled", w.namespace)
}

// The performance goal of the whole refactor: adding a rule starts ONE collection, and every collection
// already running keeps running. Replacing the set wholesale replayed all of them into a queue
// shared with every other tenant on the branch.
func TestReplaceGitTargetWatches_AddingARuleStartsOnlyTheNewCollection(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager, opened := planTestManager(t, gitDest)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, planTable(gitDest, "apps")))
	apps := receiveOpenedWatch(t, opened)
	require.Equal(t, "apps", apps.namespace)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, planTable(gitDest, "apps", "ops")))

	started := receiveOpenedWatch(t, opened)
	assert.Equal(t, "ops", started.namespace, "only the new collection is started")
	assertNoOpenedWatch(t, opened)
	assertStillRunning(t, apps)
}

// Removing one of several rules cancels that collection alone. It never touches files: the mirror is
// converged afterwards by a Git-side sweep.
func TestReplaceGitTargetWatches_RemovingARuleStopsOnlyThatCollection(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager, opened := planTestManager(t, gitDest)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, planTable(gitDest, "apps", "ops")))
	first, second := receiveOpenedWatch(t, opened), receiveOpenedWatch(t, opened)
	byNamespace := map[string]openedWatch{first.namespace: first, second.namespace: second}
	require.Len(t, byNamespace, 2)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, planTable(gitDest, "apps")))

	assertStopped(t, byNamespace["ops"])
	assertStillRunning(t, byNamespace["apps"])
	assertNoOpenedWatch(t, opened)
	_, stillTracked := manager.targetWatches[gitDest.Key()].streams[types.CollectionKeyFor(configmapsGVR, "ops")]
	assert.False(t, stillTracked, "a stopped collection's key is dropped")
}

// A served-version change invalidates the running stream, so that collection restarts — and only
// that collection. A diff comparing collection keys alone would have called it a keep.
func TestReplaceGitTargetWatches_AVersionEditRestartsThatCollectionAlone(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager, opened := planTestManager(t, gitDest)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, planTable(gitDest, "apps", "ops")))
	first, second := receiveOpenedWatch(t, opened), receiveOpenedWatch(t, opened)
	byNamespace := map[string]openedWatch{first.namespace: first, second.namespace: second}

	edited := WatchedTypeTable{
		GitDest: gitDest,
		Types: []WatchedType{
			{GVR: configmapsGVR, NamespaceScopes: map[string]string{"ops": ""}},
			{
				GVR:             schema.GroupVersionResource{Version: "v2", Resource: "configmaps"},
				NamespaceScopes: map[string]string{"apps": ""},
			},
		},
	}
	require.NoError(t, manager.replaceGitTargetWatches(ctx, edited))

	restarted := receiveOpenedWatch(t, opened)
	assert.Equal(t, "apps", restarted.namespace)
	assert.True(t, *restarted.opts.SendInitialEvents, "a restarted collection replays under its fresh revision")
	assertNoOpenedWatch(t, opened)
	assertStopped(t, byNamespace["apps"])
	assertStillRunning(t, byNamespace["ops"])
}

// Readiness is per collection, so a collection that is merely KEPT holds the result its own replay produced.
// Resetting it would report a target as replaying because an unrelated rule was added.
func TestReplaceGitTargetWatches_KeptCollectionKeepsItsReadinessResult(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager, opened := planTestManager(t, gitDest)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, planTable(gitDest, "apps")))
	receiveOpenedWatch(t, opened)
	manager.seedStreamState(
		gitDest,
		targetWatchKey{GVR: configmapsGVR, Namespace: "apps"},
		targetStreamStatus{state: StreamStateStreaming, reason: "Streaming"},
	)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, planTable(gitDest, "apps", "ops")))
	receiveOpenedWatch(t, opened)

	states := manager.watchPlane().streams[gitDest.Key()]
	apps := states[types.CollectionKeyFor(configmapsGVR, "apps")]
	ops := states[types.CollectionKeyFor(configmapsGVR, "ops")]
	assert.Equal(t, StreamStateStreaming, apps.state, "a kept collection keeps its prior result")
	assert.Equal(t, StreamStateReplaying, ops.state, "a started collection is pending its first replay")
}

// A forced recheck is a recovery, not a fifth outcome: every collection restarts, including one that
// did not change, which is what gives a widened prune policy a snapshot to sweep against.
func TestReplaceGitTargetWatches_ForceRestartsEveryCollection(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager, opened := planTestManager(t, gitDest)

	table := planTable(gitDest, "apps", "ops")
	require.NoError(t, manager.replaceGitTargetWatches(ctx, table))
	first, second := receiveOpenedWatch(t, opened), receiveOpenedWatch(t, opened)

	require.NoError(t, manager.replaceGitTargetWatches(ctx, table, true))

	restarted := map[string]bool{}
	restarted[receiveOpenedWatch(t, opened).namespace] = true
	restarted[receiveOpenedWatch(t, opened).namespace] = true
	assert.Equal(t, map[string]bool{"apps": true, "ops": true}, restarted)
	assertStopped(t, first)
	assertStopped(t, second)
}

// Nothing filters the branch worker's shared queue, so what bounds a retired stream's tail is
// how promptly it stops producing. A cancelled stream enqueues nothing on its way out.
func TestRouteLiveTargetWatchEvent_ACancelledStreamStopsEnqueuing(t *testing.T) {
	gitDest := types.NewResourceReference("target", "default")
	enqueuer := &recordingEnqueuer{}
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, enqueuer, logr.Discard())
	router := &EventRouter{
		Log:              logr.Discard(),
		gitTargetStreams: map[string]*reconcile.GitTargetEventStream{gitDest.Key(): stream},
	}
	manager := &Manager{EventRouter: router}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rv, err := manager.routeLiveTargetWatchEvent(
		ctx,
		logr.Discard(),
		gitDest,
		testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
		watch.Event{Type: watch.Added, Object: configMapObject("12")},
	)

	require.NoError(t, err)
	assert.Empty(t, rv, "an event that was never enqueued must not advance the cursor")
	assert.Empty(t, enqueuer.events)
}

// A 410 must classify as an expired cursor at the ROUTING BOUNDARY, not only on the path that
// happened to pre-check for it.
//
// There are two callers of routeLiveTargetWatchEvent and only one of them used to make this check.
// processLiveTargetWatchEvent checked before routing; handleTargetWatchSessionEvent's live arm
// called straight in — and that is the ORDINARY case, because a cold-started watch stays in its
// first session after initial-events-end. So a mid-stream 410 on a freshly started watch fell
// through to the watch.Error arm, ended the session as `error` instead of `expired`, and put a
// spurious error on the one label an operator reads as "something is actually broken".
func TestRouteLiveTargetWatchEvent_ClassifiesExpiredCursorAtTheBoundary(t *testing.T) {
	manager := &Manager{}

	for _, tc := range []struct {
		name   string
		status *metav1.Status
	}{
		{"by reason", &metav1.Status{Reason: metav1.StatusReasonExpired, Message: "too old resource version"}},
		{"by code", &metav1.Status{Code: 410, Message: "too old resource version"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := telemetry.InitTestExporter()
			require.NoError(t, err)

			_, routeErr := manager.routeLiveTargetWatchEvent(
				context.Background(),
				logr.Discard(),
				types.NewResourceReference("target", "default"),
				testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
				watch.Event{Type: watch.Error, Object: tc.status},
			)

			require.ErrorIs(t, routeErr, errTargetWatchExpired,
				"a 410 must surface as the expired sentinel so the session ends with reason=expired")
			assert.Equal(t, sessionEndedExpired, sessionEndReason(context.Background(), routeErr))

			// An expired cursor is a session end, not an ingest outcome: it carried no object and
			// nothing was observed, so it must not appear in the per-event census at all.
			_, found := telemetry.CollectInt64Sum(reader, watchEventsMetric,
				map[string]string{
					"gittarget_namespace": "default", "gittarget_name": "target",
					"group": "", "version": "v1", "resource": "configmaps",
					"outcome": watchOutcomeStreamError,
				})
			assert.False(t, found, "a 410 must not be counted as a stream error")
		})
	}
}

// Every other error frame IS counted. The shutdown arm was added on the argument that a census with
// an unrecorded exit is not a census — the totals quietly stop adding up — and this arm returned
// without counting for the same reason it should have.
func TestRouteLiveTargetWatchEvent_CountsNonExpiredErrorFrames(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	manager := &Manager{}

	_, routeErr := manager.routeLiveTargetWatchEvent(
		context.Background(),
		logr.Discard(),
		types.NewResourceReference("target", "default"),
		testStream(targetWatchKey{GVR: configmapsGVR, Namespace: "apps"}),
		watch.Event{Type: watch.Error, Object: &metav1.Status{
			Reason: metav1.StatusReasonInternalError, Message: "boom",
		}},
	)

	require.Error(t, routeErr)
	require.NotErrorIs(t, routeErr, errTargetWatchExpired)
	assert.Equal(t, sessionEndedError, sessionEndReason(context.Background(), routeErr),
		"a non-410 error frame is a real error, not watch-history pressure")

	count, found := telemetry.CollectInt64Sum(reader, watchEventsMetric,
		map[string]string{
			"gittarget_namespace": "default", "gittarget_name": "target",
			"group": "", "version": "v1", "resource": "configmaps",
			"outcome": watchOutcomeStreamError,
		})
	require.True(t, found, "an error frame must appear in the ingest census")
	assert.Equal(t, int64(1), count)
}
