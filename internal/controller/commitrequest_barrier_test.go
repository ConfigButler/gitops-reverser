// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// These tests pin step 1 of docs/design/commit-trailers-and-watched-saves.md: a request is held until
// the watch has queued every write accepted before it, and only then claimed and attached, so a save
// filed after its writes reaches the branch worker after them.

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
