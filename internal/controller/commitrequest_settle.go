// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// A save's outcome is decided by its branch worker and lives in the worker's memory until a step of
// the request reads it and writes it to the request's status. A clean shutdown is where those two
// part: the workers close their windows, push and settle every save they hold as they stop, but the
// CommitRequest controllers stop at the same moment, so nothing reads those outcomes, and the process
// exits with them. The next process sends the request's attach again, and its new worker, which never
// saw it, ends the save NoWindow, or attaches its message to a later window.
//
// So the shutdown writes them itself. Every request a path attached is remembered here with that
// path, and once every worker has stopped (git.WorkerManager.SetAfterWorkersStopped), Settle writes
// the outcome each worker decided through the request's own path: the same decide a step makes,
// conditional on the resourceVersion, re-applying the outcome on a conflict. A request no worker
// decided anything for ends Interrupted, and so does one a crash left: the next process finds a claim
// it does not know, and ends it. A save never continues in another process.

// CommitRequestsInFlight remembers every CommitRequest a path of this process claimed and has not
// finished, with that path and what its claim established. It is the only proof of a claim: a status
// that says a request is claimed proves nothing. All paths of a process share one. Nil remembers nothing.
type CommitRequestsInFlight struct {
	mu       sync.Mutex
	requests map[inFlightKey]inFlightRequest
	// Started is when this process started (predecessorMayDrain). Zero is long ago.
	Started time.Time
	// Log reports what Settle wrote and what it left.
	Log logr.Logger
}

// inFlightKey is one request on one path: the KubeProvider whose watch serves it, empty on the control
// cluster, and its name there.
type inFlightKey struct {
	provider types.NamespacedName
	request  types.NamespacedName
}

// inFlightRequest is a remembered request: which one it is, its claim, and how to take a step of it.
type inFlightRequest struct {
	uid   types.UID
	claim requestClaim
	core  *commitRequestCore
	path  commitRequestPath
}

// remember records cr, and the claim p has on it.
func (f *CommitRequestsInFlight) remember(
	c *commitRequestCore, p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest, claim requestClaim,
) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.requests == nil {
		f.requests = map[inFlightKey]inFlightRequest{}
	}
	f.requests[inFlightKey{provider: p.provider, request: client.ObjectKeyFromObject(cr)}] = inFlightRequest{
		uid: cr.UID, claim: claim, core: c, path: p,
	}
}

// claimOf is the claim p has on cr; known is false for a request this path did not claim.
func (f *CommitRequestsInFlight) claimOf(
	p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest,
) (requestClaim, bool) {
	if f == nil {
		return requestClaim{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	held, ok := f.requests[inFlightKey{provider: p.provider, request: client.ObjectKeyFromObject(cr)}]
	if !ok || held.uid != cr.UID {
		return requestClaim{}, false
	}
	return held.claim, true
}

// claimedElsewhere reports whether another path of this process claimed cr: two paths see one request
// when a KubeProvider's kubeconfig points at a cluster another path serves.
func (f *CommitRequestsInFlight) claimedElsewhere(
	p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest,
) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for key, held := range f.requests {
		if held.uid == cr.UID && key.provider != p.provider {
			return true
		}
	}
	return false
}

// predecessorDrain is how long after its start a process leaves the claims it does not know alone: more
// than the chart's terminationGracePeriodSeconds (20s), within which the process before it ends its own.
const predecessorDrain = 30 * time.Second

// predecessorMayDrain is how long the process before this one may still be ending its saves, zero once it
// cannot be.
func (f *CommitRequestsInFlight) predecessorMayDrain(now time.Time) time.Duration {
	if f == nil || f.Started.IsZero() {
		return 0
	}
	return max(0, predecessorDrain-now.Sub(f.Started))
}

// uidAt is the request remembered at key on path p, empty when there is none.
func (f *CommitRequestsInFlight) uidAt(p commitRequestPath, key types.NamespacedName) types.UID {
	if f == nil {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[inFlightKey{provider: p.provider, request: key}].uid
}

// forget drops the request uid at key, which finished or is gone, and keeps a newer one of its name.
func (f *CommitRequestsInFlight) forget(p commitRequestPath, key types.NamespacedName, uid types.UID) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if at := (inFlightKey{provider: p.provider, request: key}); f.requests[at].uid == uid {
		delete(f.requests, at)
	}
}

// remembered copies the requests out, for Settle to step through without the lock.
func (f *CommitRequestsInFlight) remembered() map[inFlightKey]inFlightRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[inFlightKey]inFlightRequest, len(f.requests))
	for key, request := range f.requests {
		out[key] = request
	}
	return out
}

// Settle writes, on ctx, the outcome each remembered request's worker decided, commitRequestConcurrency
// at a time. It runs at shutdown once every worker has stopped, so no worker decides anything more.
// What ctx leaves no time for is left for the next process, which ends it Interrupted.
func (f *CommitRequestsInFlight) Settle(ctx context.Context) {
	if f == nil {
		return
	}
	requests := f.remembered()
	if len(requests) == 0 {
		return
	}
	f.Log.Info("Writing the outcomes of the CommitRequests in flight at shutdown", "requests", len(requests))
	slots := make(chan struct{}, commitRequestConcurrency)
	var wg sync.WaitGroup
	for key, request := range requests {
		if ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-slots }()
				if err := request.core.settle(ctx, request, key.request); err != nil {
					request.path.log.Error(err, "Could not write a CommitRequest's outcome at shutdown; "+
						"the next process ends it Interrupted", "name", key.request)
				}
			})
		}
	}
	wg.Wait()
	if left := f.remembered(); len(left) > 0 {
		names := make([]string, 0, len(left))
		for key := range left {
			names = append(names, key.request.String())
		}
		f.Log.Info("CommitRequests left without an outcome at shutdown; the next process ends them Interrupted",
			"requests", names)
	}
}

// settle is a request's last step at shutdown: it writes the outcome the worker that held it decided,
// as drive would, or Interrupted when no worker decided one, since none runs any more.
func (c *commitRequestCore) settle(
	ctx context.Context, request inFlightRequest, key types.NamespacedName,
) error {
	p := request.path
	cr, err := p.store.get(ctx, key)
	gone := apierrors.IsNotFound(err)
	if err != nil && !gone {
		return err
	}
	if gone || cr.UID != request.uid || !cr.DeletionTimestamp.IsZero() || commitRequestIsTerminal(cr) {
		c.inFlight.forget(p, key, request.uid)
		return nil
	}
	result, resolved, err := c.finalizer.LookupCommitRequestOutcome(ctx, c.attachFor(cr, request.claim))
	if err != nil {
		return err
	}
	outcome := commitRequestOutcome{interrupted: true, author: request.claim.reported()}
	if resolved {
		outcome = commitRequestOutcome{result: result, err: result.Err, author: request.claim.reported()}
	}
	p.log.Info("CommitRequest settled at shutdown", "name", key, "outcome", outcome.metricOutcome(),
		"commit", result.CommitHash(), "err", result.Err)
	_, err = c.decide(ctx, p, cr, outcome, true)
	return err
}
