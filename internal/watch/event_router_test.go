// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"testing"
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/reconcile"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

func eventRouterScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, configv1alpha3.AddToScheme(scheme))
	return scheme
}

func saveAttach(gitTargetName, gitTargetNamespace string) git.AttachCommitRequest {
	return git.AttachCommitRequest{
		Namespace:          gitTargetNamespace,
		Name:               "save",
		UID:                "uid-save",
		Author:             git.UserInfo{Username: "alice"},
		GitTargetName:      gitTargetName,
		GitTargetNamespace: gitTargetNamespace,
	}
}

func TestServiceCommitRequest_GitTargetNotFound(t *testing.T) {
	scheme := eventRouterScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)

	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	_, resolved, err := router.ServiceCommitRequest(context.Background(), saveAttach("missing", "team-a"))
	require.Error(t, err)
	assert.False(t, resolved)
	require.ErrorIs(t, err, errGitTargetGone)
}

// A save whose GitTarget is gone needs no apply: Applied=True with ApplierGone. Only a commit the
// branch lost is ever Applied=False.
func TestLookupCommitRequestApply_GitTargetGoneIsApplied(t *testing.T) {
	scheme := eventRouterScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	apply, known, err := router.LookupCommitRequestApply(context.Background(), saveAttach("missing", "team-a"))
	require.NoError(t, err)
	require.True(t, known)
	assert.True(t, apply.Done)
	assert.True(t, apply.Applied, "a save whose GitTarget is gone needs no apply; it is not Applied=False")
	assert.Equal(t, git.SaveApplyApplierGone, apply.Reason)
}

func TestGitTargetEventStreamRegistry(t *testing.T) {
	scheme := eventRouterScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	router := NewEventRouter(workerManager, nil, client, logr.Discard())
	gitDest := types.NewResourceReference("team-a-config", "team-a")
	stream := reconcile.NewGitTargetEventStream(gitDest.Name, gitDest.Namespace, &recordingEnqueuer{}, logr.Discard())

	router.RegisterGitTargetEventStream(gitDest, stream)
	assert.Same(t, stream, router.GetGitTargetEventStream(gitDest))

	router.UnregisterGitTargetEventStream(gitDest)
	assert.Nil(t, router.GetGitTargetEventStream(gitDest))
}

func TestEnqueueScopedResync_ReportsMissingWorker(t *testing.T) {
	scheme := eventRouterScheme(t)
	gitTarget := &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-config", Namespace: "team-a"},
		Spec: configv1alpha3.GitTargetSpec{
			GitBranchRef: meta.NamespacedObjectReference{Name: gitBranchNameForTest("team-a-provider", "main")},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gitTarget).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	resultCh, enqueued, err := router.enqueueScopedResync(
		context.Background(),
		types.NewResourceReference("team-a-config", "team-a"),
		git.ResyncScopeFor(configmapsGVR, ""),
		types.CollectionKey{},
		replaySnapshot{},
		"12",
		0,
	)

	require.Error(t, err)
	assert.Nil(t, resultCh)
	assert.False(t, enqueued)
	assert.Contains(t, err.Error(), "no worker")
}

// TestEnqueueScopedResync_ReportsGoneGitTargetAsTerminal pins the storm fix. A
// GitTarget that no longer exists is terminal, not a transient lookup failure:
// the target-watch supervisor stops on errGitTargetGone instead of reconnecting
// every backoff. Retrying instead is what let a deleted GitTarget's streams
// re-enqueue resyncs forever, filling the branch worker's shared queue and
// starving every other GitTarget on the branch.
func TestEnqueueScopedResync_ReportsGoneGitTargetAsTerminal(t *testing.T) {
	scheme := eventRouterScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build() // no GitTarget exists
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	_, enqueued, err := router.enqueueScopedResync(
		context.Background(),
		types.NewResourceReference("deleted-target", "team-a"),
		git.ResyncScopeFor(configmapsGVR, ""),
		types.CollectionKey{},
		replaySnapshot{},
		"12",
		0,
	)

	require.Error(t, err)
	assert.False(t, enqueued)
	assert.ErrorIs(t, err, errGitTargetGone,
		"a missing GitTarget is distinguishable so its supervisor can stop rather than retry")
}

// TestDrainScopedResync_TreatsSupersededAsSuccess guards the coalescing contract
// from the other side: a resync replaced by a newer one for the same scope did
// not fail — the newer one runs in its place — so it must not be counted as a
// background resync failure or logged as an error.
func TestDrainScopedResync_TreatsSupersededAsSuccess(t *testing.T) {
	scheme := eventRouterScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	resultCh := make(chan git.ResyncResult, 1)
	resultCh <- git.ResyncResult{Err: git.ErrResyncSuperseded}

	done := make(chan struct{})
	go func() {
		defer close(done)
		router.drainScopedResync(
			types.NewResourceReference("team-a-config", "team-a"),
			types.CollectionKeyFor(configmapsGVR, ""),
			"sweep",
			0,
			0,
			resultCh,
		)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not complete for a superseded resync")
	}
}

func TestDrainScopedResync_CompletesSuccessfulResult(t *testing.T) {
	scheme := eventRouterScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	router := NewEventRouter(workerManager, &Manager{Log: logr.Discard()}, client, logr.Discard())
	resultCh := make(chan git.ResyncResult, 1)
	resultCh <- git.ResyncResult{Stats: git.ResyncStats{Created: 1}}

	done := make(chan struct{})
	go func() {
		router.drainScopedResync(
			types.NewResourceReference("team-a-config", "team-a"),
			types.CollectionKeyFor(configmapsGVR, ""),
			"reconcile",
			0,
			0,
			resultCh,
		)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("expected scoped resync drain to complete")
	}
}

// A resync that the acceptance gate refused (an unsupported GitTarget path) must mark the
// target Git path refused without changing per-stream watch readiness. The typed error is
// wrapped, exactly as commitPendingWrites wraps it, so this also pins errors.As recovery.
func TestDrainScopedResync_RefusalMarksGitPathRefused(t *testing.T) {
	scheme := eventRouterScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	mgr := &Manager{Log: logr.Discard()}
	router := NewEventRouter(workerManager, mgr, client, logr.Discard())

	gitDest := types.NewResourceReference("team-a-config", "team-a")
	key := targetWatchKey{GVR: configmapsGVR}
	refusal := &manifestanalyzer.AcceptanceRefusedError{Issues: []manifestanalyzer.AcceptanceIssue{{
		Kind:    manifestanalyzer.IssueUnsupportedKustomize,
		Path:    "team-a/kustomization.yaml",
		Message: "uses patches",
	}}}
	resultCh := make(chan git.ResyncResult, 1)
	resultCh <- git.ResyncResult{Err: fmt.Errorf("execute pending writes: %w", refusal)}

	router.drainScopedResync(gitDest, key.Collection(), "reconcile", 0, 0, resultCh)

	gitPath := mgr.GitPathAcceptanceForGitTarget(gitDest)

	assert.False(t, gitPath.Accepted, "a refused Git path must mark the target path unaccepted")
	assert.Equal(t, "UnsupportedContent", gitPath.Reason)
	assert.Contains(t, gitPath.Message, "kustomization.yaml", "the refusal message must name the offending file")
	assert.Empty(t, mgr.watchPlane().streams, "Git path refusal must not mutate stream readiness")
}

func TestGitPathRefusalReason(t *testing.T) {
	shadow := manifestanalyzer.AcceptanceIssue{
		Kind: manifestanalyzer.IssueIgnoreShadowsManaged,
		Path: ".gittargetignore",
	}
	foreign := manifestanalyzer.AcceptanceIssue{Kind: manifestanalyzer.IssueForeignFile, Path: "notes.txt"}
	fanIn := manifestanalyzer.AcceptanceIssue{
		Kind: manifestanalyzer.IssueWriteFanIn,
		Path: "base/deployment.yaml",
	}
	escape := manifestanalyzer.AcceptanceIssue{
		Kind: manifestanalyzer.IssueWriteEscapesScope,
		Path: "../escape.yaml",
	}

	cases := []struct {
		name   string
		issues []manifestanalyzer.AcceptanceIssue
		want   string
	}{
		{"pure shadow refusal", []manifestanalyzer.AcceptanceIssue{shadow}, "IgnoreShadowsManagedPath"},
		{"foreign content refusal", []manifestanalyzer.AcceptanceIssue{foreign}, "UnsupportedContent"},
		{"mixed refusal falls back", []manifestanalyzer.AcceptanceIssue{shadow, foreign}, "UnsupportedContent"},
		{"write fan-in refusal", []manifestanalyzer.AcceptanceIssue{fanIn}, "WriteBoundaryRefused"},
		{"write scope-escape refusal", []manifestanalyzer.AcceptanceIssue{escape}, "WriteBoundaryRefused"},
		{"both write-boundary kinds", []manifestanalyzer.AcceptanceIssue{fanIn, escape}, "WriteBoundaryRefused"},
		{
			"write boundary mixed with content falls back",
			[]manifestanalyzer.AcceptanceIssue{fanIn, foreign},
			"UnsupportedContent",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := gitPathRefusalReason(&manifestanalyzer.AcceptanceRefusedError{Issues: c.issues})
			assert.Equal(t, c.want, got)
		})
	}
}

// A GitTarget of the name an attach carries, but with another UID than the GitTarget that admitted
// the request, replaced it and admitted nothing: no worker of it is asked to take the request.
func TestServiceCommitRequest_AReplacedGitTargetIsGone(t *testing.T) {
	scheme := eventRouterScheme(t)
	gitTarget := &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-config", Namespace: "team-a", UID: "uid-second"},
		Spec: configv1alpha3.GitTargetSpec{
			GitBranchRef: meta.NamespacedObjectReference{Name: gitBranchNameForTest("team-a-provider", "main")},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gitTarget, testGitBranchObject()).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	attach := saveAttach("team-a-config", "team-a")
	attach.GitTargetUID = "uid-first"
	_, resolved, err := router.ServiceCommitRequest(context.Background(), attach)
	require.ErrorIs(t, err, errGitTargetGone)
	assert.False(t, resolved)

	result, resolved, err := router.WithdrawCommitRequest(context.Background(), attach)
	require.NoError(t, err)
	assert.True(t, resolved, "nothing holds it, and the replacement can never take it")
	require.ErrorIs(t, result.Err, git.ErrCommitRequestWithdrawn)

	attach.GitTargetUID = "uid-second"
	_, _, err = router.ServiceCommitRequest(context.Background(), attach)
	require.NoError(t, err, "the GitTarget that admitted it is asked")
}

// TestServiceCommitRequest_NoWorkerKeepsTheRequestPending pins that a missing worker is not an
// outcome. At startup a CommitRequest can reach the controller before its GitTarget's worker exists;
// resolving it then would end the save before anything could collect its writes or record its
// message, so it stays pending and the controller polls within its safety window.
func TestServiceCommitRequest_NoWorkerKeepsTheRequestPending(t *testing.T) {
	scheme := eventRouterScheme(t)
	gitTarget := &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-config", Namespace: "team-a"},
		Spec: configv1alpha3.GitTargetSpec{
			GitBranchRef: meta.NamespacedObjectReference{Name: gitBranchNameForTest("team-a-provider", "main")},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gitTarget, testGitBranchObject()).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)

	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	result, resolved, err := router.ServiceCommitRequest(context.Background(), saveAttach("team-a-config", "team-a"))
	require.NoError(t, err, "the GitTarget resolved; only its worker is missing")
	assert.False(t, resolved, "a worker that does not exist yet is a retry, not an answer")
	assert.Empty(t, result.Outcome)
	assert.Equal(t, git.PhaseWaitingForWorker, result.Phase)
	assert.Equal(t, "main", result.Branch)
}

func TestServiceCommitRequest_RegisteredWorkerResolvesNoOpenWindow(t *testing.T) {
	scheme := eventRouterScheme(t)
	provider := &configv1alpha3.GitProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-provider", Namespace: "team-a"},
		Spec:       configv1alpha3.GitProviderSpec{URL: "file:///tmp/does-not-need-to-exist"},
	}
	gitTarget := &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-config", Namespace: "team-a"},
		Spec: configv1alpha3.GitTargetSpec{
			GitBranchRef: meta.NamespacedObjectReference{Name: gitBranchNameForTest("team-a-provider", "main")},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(provider, gitTarget).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = workerManager.Start(ctx) }()
	time.Sleep(100 * time.Millisecond) // allow the manager to record its context

	ensureErr := workerManager.EnsureWorker(
		ctx,
		claimWorkerForTest(
			workerManager,
			"team-a-provider",
			"team-a",
			"main",
			git.RepoIdentity{URL: "file:///tmp/does-not-need-to-exist"},
			"",
		),
	)

	require.NoError(t, ensureErr)

	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	// No events routed and attachTimeout 0s, so the worker has no window: the attach
	// is enqueued, processed by the worker loop, and resolves NoOpenWindow. The
	// controller polls via repeated (idempotent) ServiceCommitRequest calls.
	attach := saveAttach("team-a-config", "team-a")
	var result git.FinalizeResult
	require.Eventually(t, func() bool {
		var resolved bool
		var err error
		result, resolved, err = router.ServiceCommitRequest(context.Background(), attach)
		require.NoError(t, err)
		return resolved
	}, 5*time.Second, 50*time.Millisecond, "the worker must resolve the attached request")
	assert.Equal(t, git.FinalizeNoOpenWindow, result.Outcome)
	assert.Equal(t, "main", result.Branch)
}

// TestWithdrawCommitRequest_NothingHoldsItWithoutAWorker: a deleted GitTarget, or one whose worker
// never started, has nothing that could commit the request, so the withdraw resolves at once and
// says why when it can.
func TestWithdrawCommitRequest_NothingHoldsItWithoutAWorker(t *testing.T) {
	scheme := eventRouterScheme(t)
	gitTarget := &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-config", Namespace: "team-a"},
		Spec: configv1alpha3.GitTargetSpec{
			GitBranchRef: meta.NamespacedObjectReference{Name: gitBranchNameForTest("team-a-provider", "main")},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gitTarget, testGitBranchObject()).Build()
	workerManager := git.NewWorkerManager(
		client, logr.Discard(), git.BranchWorkerLimits{}, types.SensitiveResourcePolicy{})
	router := NewEventRouter(workerManager, nil, client, logr.Discard())

	result, resolved, err := router.WithdrawCommitRequest(context.Background(), saveAttach("team-a-config", "team-a"))
	require.NoError(t, err)
	require.True(t, resolved)
	require.ErrorIs(t, result.Err, git.ErrCommitRequestWithdrawn)
	assert.Equal(t, git.PhaseWaitingForWorker, result.Phase)
	assert.Equal(t, "main", result.Branch)

	result, resolved, err = router.WithdrawCommitRequest(context.Background(), saveAttach("deleted", "team-b"))
	require.NoError(t, err)
	require.True(t, resolved)
	require.ErrorIs(t, result.Err, git.ErrCommitRequestWithdrawn)
	assert.Empty(t, result.Branch, "a deleted GitTarget has no identity to report")
}

// TestWithdrawCommitRequest_ALiveWorkerCancelsAWaitingRequest: the withdraw rides the FIFO behind the
// attach, cancels the request while it only waits for a window, and an attach sent afterwards
// cannot bring it back.
func TestWithdrawCommitRequest_ALiveWorkerCancelsAWaitingRequest(t *testing.T) {
	scheme := eventRouterScheme(t)
	provider := &configv1alpha3.GitProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-provider", Namespace: "team-a"},
		Spec:       configv1alpha3.GitProviderSpec{URL: "file:///tmp/does-not-need-to-exist"},
	}
	gitTarget := &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-config", Namespace: "team-a"},
		Spec: configv1alpha3.GitTargetSpec{
			GitBranchRef: meta.NamespacedObjectReference{Name: gitBranchNameForTest("team-a-provider", "main")},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(provider, gitTarget).Build()
	workerManager := git.NewWorkerManager(
		client, logr.Discard(), git.BranchWorkerLimits{}, types.SensitiveResourcePolicy{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = workerManager.Start(ctx) }()
	time.Sleep(100 * time.Millisecond) // allow the manager to record its context
	require.NoError(
		t,
		workerManager.EnsureWorker(
			ctx,
			claimWorkerForTest(
				workerManager,
				"team-a-provider",
				"team-a",
				"main",
				git.RepoIdentity{URL: "file:///tmp/does-not-need-to-exist"},
				"",
			),
		),
	)

	router := NewEventRouter(workerManager, nil, client, logr.Discard())
	attach := saveAttach("team-a-config", "team-a")
	attach.AttachTimeout = time.Hour // it would wait an hour for a window

	_, resolved, err := router.ServiceCommitRequest(context.Background(), attach)
	require.NoError(t, err)
	require.False(t, resolved)

	var result git.FinalizeResult
	require.Eventually(t, func() bool {
		var err error
		result, resolved, err = router.WithdrawCommitRequest(context.Background(), attach)
		require.NoError(t, err)
		return resolved
	}, 5*time.Second, 50*time.Millisecond, "the worker must answer the withdraw")
	require.ErrorIs(t, result.Err, git.ErrCommitRequestWithdrawn)

	result, resolved, err = router.ServiceCommitRequest(context.Background(), attach)
	require.NoError(t, err)
	require.True(t, resolved, "a re-sent attach finds the withdrawn outcome")
	require.ErrorIs(t, result.Err, git.ErrCommitRequestWithdrawn)
}

// TestWithdrawCommitRequest_ADeletedGitTargetsWorkerStillAnswers: a worker is shared by every
// GitTarget on its branch, so it outlives a deleted one. The withdraw must reach that worker, and
// must never report success while the request is still registered there.
func TestWithdrawCommitRequest_ADeletedGitTargetsWorkerStillAnswers(t *testing.T) {
	scheme := eventRouterScheme(t)
	provider := &configv1alpha3.GitProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-provider", Namespace: "team-a"},
		Spec:       configv1alpha3.GitProviderSpec{URL: "file:///tmp/does-not-need-to-exist"},
	}
	gitTarget := &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-config", Namespace: "team-a"},
		Spec: configv1alpha3.GitTargetSpec{
			GitBranchRef: meta.NamespacedObjectReference{Name: gitBranchNameForTest("team-a-provider", "main")},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(provider, gitTarget).Build()
	workerManager := git.NewWorkerManager(
		client, logr.Discard(), git.BranchWorkerLimits{}, types.SensitiveResourcePolicy{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = workerManager.Start(ctx) }()
	time.Sleep(100 * time.Millisecond) // allow the manager to record its context
	require.NoError(
		t,
		workerManager.EnsureWorker(
			ctx,
			claimWorkerForTest(
				workerManager,
				"team-a-provider",
				"team-a",
				"main",
				git.RepoIdentity{URL: "file:///tmp/does-not-need-to-exist"},
				"",
			),
		),
	)
	worker, ok := workerManager.WorkerForGitBranch(gitBranchForTest("team-a-provider", "team-a", "main"))
	require.True(t, ok)

	router := NewEventRouter(workerManager, nil, client, logr.Discard())
	attach := saveAttach("team-a-config", "team-a")
	attach.AttachTimeout = time.Hour
	_, _, err := router.ServiceCommitRequest(context.Background(), attach)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return worker.LookupCommitRequestPhase(attach.Namespace, attach.Name, attach.UID) == git.PhaseWaitingForWindow
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, client.Delete(context.Background(), gitTarget))

	var result git.FinalizeResult
	require.Eventually(t, func() bool {
		var resolved bool
		result, resolved, err = router.WithdrawCommitRequest(context.Background(), attach)
		require.NoError(t, err)
		if resolved {
			require.Empty(t, worker.LookupCommitRequestPhase(attach.Namespace, attach.Name, attach.UID),
				"the withdraw reported success while the worker still held the registration")
		}
		return resolved
	}, 5*time.Second, 50*time.Millisecond)
	require.ErrorIs(t, result.Err, git.ErrCommitRequestWithdrawn)
	assert.Equal(t, "main", result.Branch, "the worker answered, not the missing GitTarget")
}

// TestDrainScopedResync_QueueFullIsDrainedNotOrphaned guards the ordering invariant behind
// Failure A/B: EnqueueResync answers a dropped request on its reply channel, so the drain MUST be
// started even when the request never entered the FIFO.
//
// enqueueReplayResync used to return on !enqueued BEFORE starting the drain, leaving that reply in
// a buffered channel nobody read. With it went the only calls that mark acceptance, render
// fidelity and retention for the collection, so the render-fidelity scope waited for a report at a revision
// no running stream would ever report again — which pins the GitTarget at Ready=False and, through
// GitTargetReady, every WatchRule pointing at it.
//
// The drain must consume the result rather than block on it. Nothing was written, so it also must
// not move any readiness the caller would read as convergence.
func TestDrainScopedResync_QueueFullIsDrainedNotOrphaned(t *testing.T) {
	scheme := eventRouterScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	workerManager := git.NewWorkerManager(
		client,
		logr.Discard(),
		git.BranchWorkerLimits{},
		types.SensitiveResourcePolicy{},
	)
	mgr := &Manager{Log: logr.Discard()}
	router := NewEventRouter(workerManager, mgr, client, logr.Discard())

	gitDest := types.NewResourceReference("team-a-config", "team-a")
	collection := types.CollectionKeyFor(configmapsGVR, "")
	resultCh := make(chan git.ResyncResult, 1)
	resultCh <- git.ResyncResult{Err: git.ErrFinalizeQueueFull}

	done := make(chan struct{})
	go func() {
		defer close(done)
		router.drainScopedResync(gitDest, collection, "reconcile", 1, 0, resultCh)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a queue-full resync result must be drained, not left in an orphaned channel")
	}

	assert.Empty(t, resultCh, "the drain must consume the queue-full reply")
	assert.Empty(t, mgr.watchPlane().streams,
		"a resync that never queued wrote nothing, so it must not move stream readiness")
}

// testGitBranchObject is the GitBranch team-a's GitTargets reference: team-a-provider's main.
func testGitBranchObject() *configv1alpha3.GitBranch {
	return &configv1alpha3.GitBranch{
		ObjectMeta: metav1.ObjectMeta{Name: gitBranchNameForTest("team-a-provider", "main"), Namespace: "team-a"},
		Spec: configv1alpha3.GitBranchSpec{
			GitProviderRef: meta.NamespacedObjectReference{Name: "team-a-provider"},
			Branch:         "main",
		},
	}
}

// The drain releases a snapshot's left-out objects (settled) only for an outcome that settles the
// snapshot: an applied one does, a discarded or superseded one does not, since its replacement will.
func TestDrainScopedResyncThen_SettlesOnlyASettledSnapshot(t *testing.T) {
	gitDest := types.NewResourceReference("target", "team-a")
	collection := targetWatchKey{GVR: configmapsGVR}.Collection()
	for _, tc := range []struct {
		name    string
		result  git.ResyncResult
		settles bool
	}{
		{name: "applied", result: git.ResyncResult{}, settles: true},
		{name: "discarded", result: git.ResyncResult{Err: git.ErrResyncDiscarded}},
		{name: "superseded", result: git.ResyncResult{Err: git.ErrResyncSuperseded}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := &EventRouter{Log: logr.Discard()}
			resultCh := make(chan git.ResyncResult, 1)
			resultCh <- tc.result
			settled := false
			router.drainScopedResyncThen(gitDest, collection, "reconcile", 0, 0, resultCh, func() { settled = true })
			assert.Equal(t, tc.settles, settled)
		})
	}
}
