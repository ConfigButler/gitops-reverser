// SPDX-License-Identifier: Apache-2.0

package judge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// Dispatcher asks an applier for one attempt and feeds its report to the judge. When the report
// breaks off, it asks the applier where the run stands and takes its record; when there is no
// record to have, it reads each object it cannot decide and lets the content rule decide it.
type Dispatcher struct {
	// URL is the applier's, as a DirectClaim's spec.url names it.
	URL  string
	HTTP *http.Client
	// Judge judges the versions the watch delivers; the caller feeds it the watch.
	Judge *Judge
	// Reader reads the objects of the applied cluster, which the operator already watches.
	Reader client.Reader
	// RecoverWithin bounds how long the dispatcher waits for an applier to answer after its report
	// broke off. Defaults to a minute.
	RecoverWithin time.Duration
	// Poll is how often it asks while it waits. Defaults to 200ms.
	Poll time.Duration

	// requests keeps each request an object is still unknown for, by id: a plan of its commit gives
	// the expected values its report did not carry.
	mu       sync.Mutex
	requests map[string]protocol.Request
	// open is a request whose report broke off and whose run had not ended when the dispatcher
	// stopped waiting: its objects stay held, and no request is sent until it ends.
	open *protocol.Request
}

// Outcome is how an attempt ended, as far as the operator can tell.
type Outcome struct {
	// Phase is the run's end, or Interrupted when the applier died in it.
	Phase  protocol.Phase
	Reason string
	// Broken says the report broke off and the end came from describe and the run's record.
	Broken bool
	// Undecided lists objects still held when the dispatcher gave up: their versions are neither
	// mirrored nor taken as the applier's until something decides them.
	Undecided []protocol.ObjectRef
}

// Open reports whether an earlier run's report broke off and the run had not ended when the
// dispatcher stopped waiting for it. The next Apply follows that run to its end first.
func (d *Dispatcher) Open() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.open != nil
}

// Apply sends req and follows the run to its end. objects are what the commit's build holds,
// from the operator's own graph. A request with no ExpectKey gets a new one. Objects an earlier
// attempt left undecided stay held, and are settled with this attempt's.
func (d *Dispatcher) Apply(ctx context.Context, req protocol.Request, objects []protocol.ObjectRef) (Outcome, error) {
	if len(req.ExpectKey) == 0 {
		key, err := protocol.NewKey()
		if err != nil {
			return Outcome{}, err
		}
		req.ExpectKey = key
	}
	if open := d.openRequest(); open != nil {
		// An earlier run may still write: its objects stay held, and the applier runs one request
		// at a time. Follow it to its end before asking for another.
		prev, err := d.follow(ctx, *open)
		if err != nil {
			return Outcome{}, err
		}
		if d.openRequest() != nil {
			return Outcome{
				Phase:     protocol.PhaseFailed,
				Reason:    fmt.Sprintf("not sent: the run of request %s has not ended", open.ID),
				Undecided: prev.Undecided,
			}, nil
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Outcome{}, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(d.URL, "/")+"/apply",
		bytes.NewReader(body))
	if err != nil {
		return Outcome{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	d.keep(req)
	d.Judge.Begin(req.ID, objects, req.ExpectKey)
	resp, err := d.http().Do(hreq)
	if err != nil {
		// No answer at all: the request may or may not have started a run. Describe tells.
		return d.recover(ctx, req)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		d.Judge.Report(protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseFailed})
		out := Outcome{Phase: protocol.PhaseFailed, Reason: fmt.Sprintf("the applier answered %s", resp.Status)}
		out.Undecided = d.settle(ctx)
		return out, nil
	}
	var end protocol.Event
	err = protocol.ReadEvents(resp.Body, func(ev protocol.Event) {
		if ev.Event == protocol.EventEnd {
			end = ev
		}
		d.Judge.Report(ev)
	})
	if errors.Is(err, protocol.ErrReportBroken) {
		return d.recover(ctx, req)
	}
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{Phase: end.Phase, Reason: end.Reason}
	out.Undecided = d.settle(ctx)
	return out, nil
}

// recover follows a run whose report broke off: from the applier's record while it is running or
// after it restarted, then by reading what is still undecided.
func (d *Dispatcher) recover(ctx context.Context, req protocol.Request) (Outcome, error) {
	d.Judge.Broken()
	return d.follow(ctx, req)
}

// follow waits for the run of a request whose report broke off to end, and decides its objects.
// Only an end the applier confirms lets the objects be read and settled: a run still going, or an
// applier that does not answer, may write any of them yet, and a write read as settled before it
// lands is judged an edit. When the wait runs out first, the objects stay held, the request stays
// open, and Outcome.Phase is Running.
func (d *Dispatcher) follow(ctx context.Context, req protocol.Request) (Outcome, error) {
	out := Outcome{Broken: true, Phase: protocol.PhaseInterrupted}
	deadline := time.Now().Add(d.recoverWithin())
	var seen runSeen
	for {
		if d.askOnce(ctx, req, &out, &seen) {
			d.setOpen(nil)
			out.Undecided = d.settle(ctx)
			return out, nil
		}
		if time.Now().After(deadline) {
			return d.stopWaiting(ctx, req, out, seen.ended), nil
		}
		select {
		case <-ctx.Done():
			d.setOpen(&req)
			return out, ctx.Err()
		case <-time.After(d.poll()):
		}
	}
}

// runSeen is what describe said of a run being followed. started: it named the run once. ended: it
// named the run ended, and the run's record could not be read yet.
type runSeen struct{ started, ended bool }

// askOnce asks describe where the run stands once, and reports whether its end is known: then out
// carries the end, and the judge has the run's record where there is one.
func (d *Dispatcher) askOnce(ctx context.Context, req protocol.Request, out *Outcome, seen *runSeen) bool {
	desc, err := d.describe(ctx)
	if err != nil {
		// The applier is down or unreachable: wait for it.
		return false
	}
	ours := desc.Operation != nil && desc.Operation.ID == req.ID
	switch {
	case !ours && seen.started:
		// The run ended and the applier went on, or lost its record: settle by reading.
		out.Reason = "the applier no longer reports the run"
		return true
	case !ours:
		// The request never started a run: nothing of it was written.
		d.Judge.Record(protocol.Run{Operation: protocol.Operation{ID: req.ID}, Events: []protocol.Event{
			{Event: protocol.EventEnd, Phase: protocol.PhaseFailed},
		}})
		out.Phase, out.Reason = protocol.PhaseFailed, "the applier has no record of the request"
		return true
	case desc.Operation.Phase == protocol.PhaseRunning:
		seen.started = true
		return false
	}
	seen.started, seen.ended = true, true
	run, err := d.run(ctx, req.ID)
	if err != nil {
		return false
	}
	d.Judge.Record(run)
	out.Phase, out.Reason = run.Operation.Phase, run.Operation.Reason
	return true
}

// stopWaiting ends the wait for a run. One the applier named ended is settled by reading; any other
// keeps its objects held and its request open.
func (d *Dispatcher) stopWaiting(ctx context.Context, req protocol.Request, out Outcome, ended bool) Outcome {
	if ended {
		d.setOpen(nil)
		out.Reason = "the run ended and its record could not be read"
		out.Undecided = d.settle(ctx)
		return out
	}
	d.setOpen(&req)
	out.Phase = protocol.PhaseRunning
	out.Reason = "the run has not ended after its report broke off: its objects stay held"
	out.Undecided = d.Judge.Unknown()
	return out
}

func (d *Dispatcher) openRequest() *protocol.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.open
}

func (d *Dispatcher) setOpen(req *protocol.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.open = req
}

// settle reads each object whose write is lost or whose report broke off, this attempt's or an
// earlier one's, and lets the judge decide it once the watch has delivered what was read. An object
// with no expected values gets them from a plan of its request's commit first. It returns the
// objects it could not decide.
func (d *Dispatcher) settle(ctx context.Context) []protocol.ObjectRef {
	for id := range d.Judge.NeedExpect() {
		if req, ok := d.kept(id); ok {
			d.expect(ctx, req)
		}
	}
	var undecided []protocol.ObjectRef
	for _, ref := range d.Judge.Unknown() {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil {
			undecided = append(undecided, ref)
			continue
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(gv.WithKind(ref.Kind))
		err = d.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, live)
		switch {
		case err == nil:
			d.Judge.Settle(ref, live.GetResourceVersion())
		case apierrors.IsNotFound(err):
			d.Judge.Settle(ref, "")
		default:
			undecided = append(undecided, ref)
		}
	}
	need := d.Judge.NeedExpect()
	d.forget(need)
	for _, refs := range need {
		undecided = append(undecided, refs...)
	}
	return undecided
}

// keep remembers a request until no object needs a plan of it.
func (d *Dispatcher) keep(req protocol.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.requests == nil {
		d.requests = map[string]protocol.Request{}
	}
	d.requests[req.ID] = req
}

func (d *Dispatcher) kept(id string) (protocol.Request, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	req, ok := d.requests[id]
	return req, ok
}

// forget drops every request no object needs a plan of.
func (d *Dispatcher) forget(need map[string][]protocol.ObjectRef) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id := range d.requests {
		if _, ok := need[id]; !ok {
			delete(d.requests, id)
		}
	}
}

// expect asks the applier to plan the request's commit again, and gives the judge the expected
// values of each object it plans. A plan writes nothing, and its dry runs leave, for every field
// the folder sets, the values a forced apply of the commit leaves, whatever landed since. The plan
// carries the request's key, so its hashes are the request's.
func (d *Dispatcher) expect(ctx context.Context, req protocol.Request) {
	plan := req
	plan.ID, plan.Mode, plan.PlanOf = req.ID+"-expect", protocol.ModePlan, req.Mode
	if req.Mode == protocol.ModePlan {
		plan.PlanOf = req.PlanOf
	}
	body, err := json.Marshal(plan)
	if err != nil {
		return
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(d.URL, "/")+"/apply",
		bytes.NewReader(body))
	if err != nil {
		return
	}
	resp, err := d.http().Do(hreq)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return
	}
	_ = protocol.ReadEvents(resp.Body, func(ev protocol.Event) {
		if ev.Event == protocol.EventPlan && ev.Object != nil && len(ev.Expect) > 0 {
			d.Judge.Expect(req.ID, *ev.Object, ev.Expect)
		}
	})
}

func (d *Dispatcher) describe(ctx context.Context) (protocol.Describe, error) {
	var out protocol.Describe
	return out, d.getJSON(ctx, strings.TrimRight(d.URL, "/"), &out)
}

func (d *Dispatcher) run(ctx context.Context, id string) (protocol.Run, error) {
	var out protocol.Run
	return out, d.getJSON(ctx, strings.TrimRight(d.URL, "/")+"/runs/"+id, &out)
}

func (d *Dispatcher) getJSON(ctx context.Context, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := d.http().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func (d *Dispatcher) http() *http.Client {
	if d.HTTP != nil {
		return d.HTTP
	}
	return http.DefaultClient
}

func (d *Dispatcher) recoverWithin() time.Duration {
	if d.RecoverWithin > 0 {
		return d.RecoverWithin
	}
	return defaultRecoverWithin
}

func (d *Dispatcher) poll() time.Duration {
	if d.Poll > 0 {
		return d.Poll
	}
	return defaultPoll
}

const (
	defaultRecoverWithin = time.Minute
	defaultPoll          = 200 * time.Millisecond
)
