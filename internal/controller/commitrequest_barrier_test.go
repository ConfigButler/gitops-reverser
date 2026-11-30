// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// These tests pin step 1 of docs/design/commit-trailers-and-watched-saves.md: a request is held until
// the watch has queued every write accepted before it, and only then claimed and attached, so a save
// filed after its writes reaches the branch worker after them. It is best effort
// (docs/design/commit-account.md): a request that did not wait says so on Ready.

// fakeBarrier answers a save barrier for streams streams, through answer.
type fakeBarrier struct {
	streams int
	err     error
	// answer, when set, is run with the barrier's deliver: it decides when, and how often, to answer.
	answer func(deliver func())

	gitDest  itypes.ResourceReference
	rv       string
	released atomic.Bool
}

func (b *fakeBarrier) barrier(
	_ context.Context, gitDest itypes.ResourceReference, rv string, deliver func(),
) (int, error) {
	b.gitDest, b.rv = gitDest, rv
	if b.err != nil {
		return 0, b.err
	}
	if b.answer != nil {
		go b.answer(deliver)
	}
	return b.streams, nil
}

// serveHeld serves the request once with barrier, and reports whether the barrier was released
// when the claim was written: the claim, and the attach after it, come only once it is.
func serveHeld(t *testing.T, barrier *fakeBarrier, limit time.Duration) (*fakeFinalizer, bool) {
	t.Helper()
	c := newCommitRequestClient(t, nil, newCommitRequest("save"))
	f := &fakeFinalizer{}
	core := &commitRequestCore{reader: c, finalizer: f, barrier: barrier.barrier, barrierLimit: limit}
	path := controlPath(c)
	var releasedAtClaim atomic.Bool
	path.store = authorCheckingStore{typedCommitRequestStore: typedCommitRequestStore{reader: c, writer: c},
		onWrite: func(*configv1alpha3.CommitRequest) {
			if len(f.calls) == 0 {
				releasedAtClaim.Store(barrier.released.Load())
			}
		}}
	serveStep(t, core, path, "save")
	return f, releasedAtClaim.Load()
}

// The claim and the attach wait for every stream: two streams, answering a moment apart.
func TestCommitRequestBarrier_TheAttachWaitsForEveryStream(t *testing.T) {
	barrier := &fakeBarrier{streams: 2}
	barrier.answer = func(deliver func()) {
		deliver()
		time.Sleep(50 * time.Millisecond)
		barrier.released.Store(true)
		deliver()
	}
	f, releasedAtClaim := serveHeld(t, barrier, 0)

	assert.True(t, releasedAtClaim, "the claim waited for the second stream")
	require.Len(t, f.calls, 1, "the request attached once the barrier was passed")
	assert.Equal(t, itypes.NewResourceReference("team-a-config", "default"), barrier.gitDest,
		"the barrier is of the request's GitTarget")
	assert.NotEmpty(t, barrier.rv, "the mark is the request's own resourceVersion")
}

// A barrier that cannot be placed holds nothing: the request attaches as it would without one.
func TestCommitRequestBarrier_AFailedBarrierDoesNotHoldTheSave(t *testing.T) {
	f, _ := serveHeld(t, &fakeBarrier{err: errors.New("resourceVersion is not a number")}, 0)
	require.Len(t, f.calls, 1)
}

// A stream that never answers holds the request for the barrier's limit, no longer.
func TestCommitRequestBarrier_AnUnansweredBarrierIsPassedAtItsLimit(t *testing.T) {
	const limit = 30 * time.Millisecond
	start := time.Now()
	f, _ := serveHeld(t, &fakeBarrier{streams: 1}, limit)
	require.Len(t, f.calls, 1, "the request attaches at the limit")
	assert.GreaterOrEqual(t, time.Since(start), limit)
}

// barrierCore is a core over one request "save", with barrier, its limit, and finalizer f.
func barrierCore(
	t *testing.T, barrier SaveBarrierFunc, limit time.Duration, f *fakeFinalizer,
) (*commitRequestCore, commitRequestPath, client.Client) {
	t.Helper()
	c := newCommitRequestClient(t, nil, newCommitRequest("save"))
	core := &commitRequestCore{reader: c, finalizer: f, barrier: barrier, barrierLimit: limit,
		notes: &barrierNotes{}}
	return core, controlPath(c), c
}

// A barrier that did not wait is said on Ready, from the claim through to the request's final status,
// and a committed save stays Ready=True.
func TestCommitRequestBarrier_ASaveThatDidNotWaitSaysSoThroughToItsFinalStatus(t *testing.T) {
	for _, tc := range []struct {
		name    string
		barrier *fakeBarrier
		note    string
	}{
		{"timed out", &fakeBarrier{streams: 1},
			"; attached before every watch stream had caught up (timed out after 30ms)"},
		{"not established", &fakeBarrier{err: errors.New(`the save's resourceVersion "x" is not a number`)},
			`; attached without waiting for earlier writes: the barrier could not be established: ` +
				`the save's resourceVersion "x" is not a number`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, path, c := barrierCore(t, tc.barrier.barrier, 30*time.Millisecond, &fakeFinalizer{})

			serveStep(t, core, path, "save")
			ready := commitRequestReady(t, c, "save")
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionUnknown, ready.Status)
			assert.True(t, strings.HasSuffix(ready.Message, tc.note), "while it runs: %q", ready.Message)

			// A later step is served by another core, as every reconcile builds one: the note is
			// carried by the notes they share, not by the core that claimed.
			next := &commitRequestCore{reader: c, finalizer: committed(), notes: core.notes}
			serveStep(t, next, path, "save")
			ready = commitRequestReady(t, c, "save")
			assert.Equal(t, metav1.ConditionTrue, ready.Status, "the save committed, and is not failed")
			assert.Equal(t, crReasonCommitted, ready.Reason)
			assert.True(t, strings.HasSuffix(ready.Message, tc.note), "in its final status: %q", ready.Message)
			assert.Equal(t, 1, strings.Count(ready.Message, tc.note), "said once")
		})
	}
}

// A barrier every stream answered says nothing more.
func TestCommitRequestBarrier_AWaitedBarrierAddsNothing(t *testing.T) {
	barrier := &fakeBarrier{streams: 1, answer: func(deliver func()) { deliver() }}
	core, path, c := barrierCore(t, barrier.barrier, 0, committed())
	serveStep(t, core, path, "save")
	ready := commitRequestReady(t, c, "save")
	require.NotNil(t, ready)
	assert.Equal(t, "the open commit window was closed, committed, and pushed", ready.Message)
}

// The barrier's list calls are under its deadline too: a list that does not return holds the save
// for the limit, and the claim after it still runs on the step's own context.
func TestCommitRequestBarrier_ASlowListIsBoundedByTheSameDeadline(t *testing.T) {
	const limit = 30 * time.Millisecond
	slowList := func(ctx context.Context, _ itypes.ResourceReference, _ string, _ func()) (int, error) {
		<-ctx.Done() // a list that returns only once its context ends
		return 0, ctx.Err()
	}
	core, path, c := barrierCore(t, slowList, limit, committed())
	start := time.Now()
	serveStep(t, core, path, "save")

	assert.Less(t, time.Since(start), 5*time.Second, "the list did not hold the save past its limit")
	ready := commitRequestReady(t, c, "save")
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status, "the request attached and committed after the barrier")
	assert.Contains(t, ready.Message, "timed out after 30ms")
}

// The reconciler builds a core for every reconcile, so the note written at the claim must reach the
// outcome written by a later Reconcile call.
func TestCommitRequestBarrier_TheNoteOutlivesTheReconcileThatClaimed(t *testing.T) {
	c := newCommitRequestClient(t, nil, newCommitRequest("save"))
	barrier := &fakeBarrier{err: errors.New(`the save's resourceVersion "x" is not a number`)}
	r := &CommitRequestReconciler{Client: c, Finalizer: &fakeFinalizer{}, Barrier: barrier.barrier}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "save"}}

	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	r.Finalizer = committed()
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	ready := commitRequestReady(t, c, "save")
	require.NotNil(t, ready)
	assert.Equal(t, crReasonCommitted, ready.Reason)
	assert.True(t, strings.HasSuffix(ready.Message, "the barrier could not be established: "+
		`the save's resourceVersion "x" is not a number`), "in its final status: %q", ready.Message)
}
