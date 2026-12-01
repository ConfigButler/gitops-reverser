// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// A save's barrier (docs/design/commit-trailers-and-watched-saves.md, step 1, and
// docs/design/commit-account.md): before a request is claimed, it waits until every running watch
// stream of its GitTarget has handled the writes and deletions accepted before it. It is best effort
// in both directions: a save can still miss an earlier write (past the limit, when the barrier cannot
// be established, or for an object written again since), and can hold a later one. When it did not
// wait, the request's Ready message says so, through to its final status, without failing the save.

// SaveBarrierFunc marks every running watch stream of gitDest at the write a save, at
// saveResourceVersion, must not overtake, has each call deliver once it is past it, and returns how
// many will. *watch.Manager's SaveBarrier satisfies it.
type SaveBarrierFunc func(
	ctx context.Context, gitDest itypes.ResourceReference, saveResourceVersion string, deliver func(),
) (int, error)

// saveBarrierLimit bounds the whole barrier: its list calls and its wait. A stream that stopped never
// answers, and an audit wait ends within its grace, so the limit is a backstop: past it the request
// attaches as it would have without the barrier, and its own timers bound the rest.
const saveBarrierLimit = 10 * time.Second

// barrierEnd is how a request's barrier ended.
type barrierEnd int

const (
	// barrierSkipped is no barrier: none is configured, or the request's step was canceled.
	barrierSkipped barrierEnd = iota
	// barrierWaited is a barrier every stream answered.
	barrierWaited
	// barrierTimedOut is a barrier its limit ended, in its lists or its wait.
	barrierTimedOut
	// barrierNotEstablished is a barrier that could not be placed.
	barrierNotEstablished
)

// barrierResult is how a request's barrier ended, and why when it could not be established.
type barrierResult struct {
	end    barrierEnd
	limit  time.Duration
	reason string
}

// note is what the request's Ready message adds for a barrier that did not wait, or "".
func (r barrierResult) note() string {
	switch r.end {
	case barrierTimedOut:
		return fmt.Sprintf("; attached before every watch stream had caught up (timed out after %s)", r.limit)
	case barrierNotEstablished:
		return "; attached without waiting for earlier writes: the barrier could not be established: " + r.reason
	case barrierSkipped, barrierWaited:
		return ""
	default:
		return ""
	}
}

// awaitEarlierWrites holds the request until every running watch stream of its GitTarget has queued
// the writes accepted before it, so a save filed after its writes reaches the branch worker after
// them, even when its own audit fact arrived first. It runs before the claim, so the first attach is
// the one it orders. The request and its writes are on one API server: the control-cluster path owns a
// request only for an in-cluster KubeProvider, and a source-cluster path only for its own.
//
// The barrier's list calls and its wait run under one deadline, saveBarrierLimit; the claim after it
// keeps the step's own context, so an expired barrier still attaches.
func (c *commitRequestCore) awaitEarlierWrites(
	ctx context.Context, p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest,
	target *configbutleraiv1alpha3.GitTarget,
) barrierResult {
	if c.barrier == nil {
		return barrierResult{end: barrierSkipped}
	}
	limit := c.barrierLimit
	if limit == 0 {
		limit = saveBarrierLimit
	}
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	name := client.ObjectKeyFromObject(cr)
	var answered atomic.Int64
	answer := make(chan struct{}, 1)
	deliver := func() {
		answered.Add(1)
		select {
		case answer <- struct{}{}:
		default:
		}
	}
	gitDest := itypes.NewResourceReference(target.Name, target.Namespace)
	streams, err := c.barrier(bounded, gitDest, cr.ResourceVersion, deliver)
	if err != nil {
		if ctx.Err() != nil {
			return barrierResult{end: barrierSkipped}
		}
		if errors.Is(bounded.Err(), context.DeadlineExceeded) {
			p.log.Info("CommitRequest attaches before every watch stream reached it", "name", name,
				"reason", err.Error(), "waited", limit.String())
			recordSaveBarrier(ctx, barrierTimedOut, start)
			return barrierResult{end: barrierTimedOut, limit: limit}
		}
		p.log.Info("CommitRequest attaches without waiting for the writes before it", "name", name,
			"reason", err.Error())
		recordSaveBarrier(ctx, barrierNotEstablished, start)
		return barrierResult{end: barrierNotEstablished, reason: err.Error()}
	}
	for answered.Load() < int64(streams) {
		select {
		case <-answer:
		case <-bounded.Done():
			if ctx.Err() != nil {
				return barrierResult{end: barrierSkipped}
			}
			p.log.Info("CommitRequest attaches before every watch stream reached it", "name", name,
				"streams", streams, "answered", answered.Load(), "waited", limit.String())
			recordSaveBarrier(ctx, barrierTimedOut, start)
			return barrierResult{end: barrierTimedOut, limit: limit}
		}
	}
	p.log.V(1).Info("CommitRequest waited for the writes before it", "name", name,
		"streams", streams, "waited", time.Since(start).String())
	recordSaveBarrier(ctx, barrierWaited, start)
	return barrierResult{end: barrierWaited}
}

// recordSaveBarrier observes how long a barrier that started at start held its request, by how it
// ended. A skipped barrier took no time worth counting and records nothing.
func recordSaveBarrier(ctx context.Context, end barrierEnd, start time.Time) {
	if telemetry.CommitRequestBarrierDurationSeconds == nil {
		return
	}
	outcome := ""
	switch end {
	case barrierWaited:
		outcome = "waited"
	case barrierTimedOut:
		outcome = "timed_out"
	case barrierNotEstablished:
		outcome = "not_established"
	case barrierSkipped:
		return
	}
	telemetry.CommitRequestBarrierDurationSeconds.Record(ctx, time.Since(start).Seconds(),
		metric.WithAttributes(attribute.String("outcome", outcome)))
}

// barrierNotes holds the barrier note of each request claimed, by path, name and UID, until the
// request is finished or gone. The reconciler, or the source-cluster server, holds one for every core
// it builds; the server serves many source clusters, each of which may hold a request of the same
// name. It is in memory: a restart loses the request's attach anyway. A nil one holds nothing.
type barrierNotes struct {
	notes sync.Map // inFlightKey -> barrierNote
}

type barrierNote struct {
	uid  types.UID
	note string
}

// noteKey is cr's key among the notes, on path p.
func noteKey(p commitRequestPath, key types.NamespacedName) inFlightKey {
	return inFlightKey{provider: p.provider, request: key}
}

// remember records cr's barrier note on path p. An empty one, from a barrier that waited, drops what
// an earlier attempt at the claim recorded: the claim that is written says how this one ended.
func (n *barrierNotes) remember(p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest, note string) {
	if n == nil {
		return
	}
	if note == "" {
		n.drop(p, cr)
		return
	}
	n.notes.Store(noteKey(p, client.ObjectKeyFromObject(cr)), barrierNote{uid: cr.UID, note: note})
}

// appendTo adds cr's barrier note, if any, to its Ready message. It follows every write of that
// message, which always writes it afresh.
func (n *barrierNotes) appendTo(p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest) {
	if n == nil {
		return
	}
	value, ok := n.notes.Load(noteKey(p, client.ObjectKeyFromObject(cr)))
	if !ok {
		return
	}
	note, _ := value.(barrierNote)
	if note.uid != cr.UID {
		return
	}
	if ready := apimeta.FindStatusCondition(cr.Status.Conditions, ConditionTypeReady); ready != nil {
		ready.Message += note.note
	}
}

// drop removes cr's own note, once its outcome is written: no later write rewrites Ready. A note of
// a newer request of the same name is kept.
func (n *barrierNotes) drop(p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest) {
	if n == nil {
		return
	}
	key := noteKey(p, client.ObjectKeyFromObject(cr))
	if value, ok := n.notes.Load(key); ok {
		if note, _ := value.(barrierNote); note.uid == cr.UID {
			n.notes.CompareAndDelete(key, value)
		}
	}
}

// forget drops the note of the request at key on path p, which is gone or finished.
func (n *barrierNotes) forget(p commitRequestPath, key types.NamespacedName) {
	if n == nil {
		return
	}
	n.notes.Delete(noteKey(p, key))
}
