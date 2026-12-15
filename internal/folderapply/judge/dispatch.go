// SPDX-License-Identifier: Apache-2.0

package judge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Dispatcher asks an applier for one attempt and feeds its report to the judge. When the report
// breaks off, it asks the applier where the run stands and takes its record; when there is no
// record to have, it reads each object it cannot decide and lets the content rule decide it.
type Dispatcher struct {
	// URL is the applier's, as a FolderApplyClaim's spec.url names it.
	URL  string
	HTTP *http.Client
	// Judge judges the versions the watch delivers; the caller feeds it the watch.
	Judge *Judge
	// Live reads the objects of the applied cluster, which the operator already watches.
	Live LiveReader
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
	// resumed is the run Resume began to follow, with the key it made, until FollowResumed takes it.
	resumed *protocol.Request
}

// errResumed is the send error of a run this process did not send: there is no report to read.
var errResumed = errors.New("a run an earlier process asked for: no report to read")

// Resume begins following a run an earlier process of the operator asked for, the request with
// this id, whose end that process did not see. Call it before the watch delivers anything the run
// may have written: from here on every object is held (Judge.Resume). FollowResumed then follows
// the run to its end.
func (d *Dispatcher) Resume(id string) error {
	key, err := protocol.NewKey()
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.resumed = &protocol.Request{ID: id, ExpectKey: key}
	d.mu.Unlock()
	d.Judge.Resume(id, key)
	return nil
}

// FollowResumed follows the run Resume began to its end: from describe and the run's record, as a
// report that broke off is followed. req is the run's request as far as the operator still knows
// it (the commit, the repository and branch, the files, its mode) for the plan that gives the
// expected values the run's record holds as hashes; its id and key are Resume's. It does nothing
// when Resume did not begin a run of req's id.
func (d *Dispatcher) FollowResumed(ctx context.Context, req protocol.Request) (Outcome, error) {
	d.mu.Lock()
	resumed := d.resumed
	if resumed != nil && resumed.ID == req.ID {
		d.resumed = nil
	}
	d.mu.Unlock()
	if resumed == nil || resumed.ID != req.ID {
		return Outcome{}, fmt.Errorf("no run %s is resumed", req.ID)
	}
	req.ExpectKey = resumed.ExpectKey
	d.keep(req)
	return d.Follow(ctx, req, nil, errResumed)
}

// LiveReader reads where an object of the applied cluster stands now.
type LiveReader interface {
	// LiveVersion is the object's resourceVersion; found is false when the object does not exist.
	LiveVersion(ctx context.Context, ref protocol.ObjectRef) (version string, found bool, err error)
}

// ReaderLive is a LiveReader over a controller-runtime reader, which maps each kind to its resource.
func ReaderLive(r client.Reader) LiveReader { return readerLive{r} }

type readerLive struct{ r client.Reader }

func (l readerLive) LiveVersion(ctx context.Context, ref protocol.ObjectRef) (string, bool, error) {
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil {
		return "", false, err
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gv.WithKind(ref.Kind))
	err = l.r.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, live)
	switch {
	case err == nil:
		return live.GetResourceVersion(), true, nil
	case apierrors.IsNotFound(err):
		return "", false, nil
	default:
		return "", false, err
	}
}

// ErrRunOpen is a request not sent: an earlier run's report broke off, and the run has not ended
// yet. Its objects stay held, and the applier runs one request at a time.
var ErrRunOpen = errors.New("an earlier run has not ended")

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

// SetLive sets the reader of the applied cluster for every settle from now on. Safe while a run is
// followed.
func (d *Dispatcher) SetLive(live LiveReader) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Live = live
}

func (d *Dispatcher) live() LiveReader {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Live
}

// SetEndpoint sets where the applier is reached, and the client that reaches it, for every call
// from now on. Safe while a run is followed.
func (d *Dispatcher) SetEndpoint(url string, hc *http.Client) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.URL, d.HTTP = url, hc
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
	if err := d.Ready(ctx); err != nil {
		if errors.Is(err, ErrRunOpen) {
			return Outcome{Phase: protocol.PhaseFailed, Reason: "not sent: " + err.Error(),
				Undecided: d.Judge.Unknown()}, nil
		}
		return Outcome{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Outcome{}, err
	}
	url, hc := d.endpoint()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(url, "/")+"/apply",
		bytes.NewReader(body))
	if err != nil {
		return Outcome{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	d.Begin(req, objects)
	resp, err := hc.Do(hreq) //nolint:bodyclose // Follow closes it
	return d.Follow(ctx, req, resp, err)
}

// Ready follows an earlier run whose report broke off to its end, and returns ErrRunOpen, wrapped,
// when it has not ended yet: no request may be sent then.
func (d *Dispatcher) Ready(ctx context.Context) error {
	open := d.openRequest()
	if open == nil {
		return nil
	}
	if _, err := d.follow(ctx, *open); err != nil {
		return err
	}
	if d.openRequest() != nil {
		return fmt.Errorf("%w: request %s", ErrRunOpen, open.ID)
	}
	return nil
}

// Begin starts the judge's attempt for req, just before it is sent: from here on the versions of
// objects are held, and the request is kept for the plans its unknown objects may need. objects are
// what the commit's build holds; nil holds every object the watch delivers a version of while the
// attempt runs. req must carry its ExpectKey.
func (d *Dispatcher) Begin(req protocol.Request, objects []protocol.ObjectRef) {
	d.keep(req)
	if objects == nil {
		d.Judge.BeginAll(req.ID, req.ExpectKey)
		return
	}
	d.Judge.Begin(req.ID, objects, req.ExpectKey)
}

// Follow follows the run of a request Begin started and that was sent: resp is the answer, or nil
// with sendErr when none came. It reads the report into the judge to the run's end, recovers a
// report that breaks off, and settles what is left unknown. It closes resp's body.
func (d *Dispatcher) Follow(ctx context.Context, req protocol.Request, resp *http.Response,
	sendErr error) (Outcome, error) {
	if sendErr != nil || resp == nil {
		// No answer at all: the request may or may not have started a run. Describe tells.
		return d.recover(ctx, req)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBytes))
		out := d.Refused(ctx)
		out.Reason = strings.TrimSpace(fmt.Sprintf("the applier answered %s %s", resp.Status, text))
		return out, nil
	}
	var end protocol.Event
	err := protocol.ReadEvents(resp.Body, func(ev protocol.Event) {
		if ev.Event == protocol.EventEnd {
			end = ev
		}
		d.Judge.Report(ev)
	})
	if err != nil {
		// A report that breaks off, or a line that cannot be read: what the run did is not known
		// from it any more. Describe and the run's record tell.
		return d.recover(ctx, req)
	}
	out := Outcome{Phase: end.Phase, Reason: end.Reason}
	out.Undecided = d.settle(ctx)
	return out, nil
}

// Refused ends the attempt of a request the applier refused: it started no run, so nothing of it
// was written. What earlier attempts left unknown is settled.
func (d *Dispatcher) Refused(ctx context.Context) Outcome {
	d.Judge.Report(protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseFailed})
	return Outcome{Phase: protocol.PhaseFailed, Undecided: d.settle(ctx)}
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
			d.Judge.Over()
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
		d.Judge.Over()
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
		live := d.live()
		if live == nil {
			undecided = append(undecided, ref)
			continue
		}
		version, found, err := live.LiveVersion(ctx, ref)
		switch {
		case err != nil:
			undecided = append(undecided, ref)
		case found:
			d.Judge.Settle(ref, version)
		default:
			d.Judge.Settle(ref, "")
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
	url, hc := d.endpoint()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(url, "/")+"/apply",
		bytes.NewReader(body))
	if err != nil {
		return
	}
	resp, err := hc.Do(hreq)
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
	return out, d.getJSON(ctx, "", &out)
}

func (d *Dispatcher) run(ctx context.Context, id string) (protocol.Run, error) {
	var out protocol.Run
	return out, d.getJSON(ctx, "/runs/"+id, &out)
}

func (d *Dispatcher) getJSON(ctx context.Context, path string, v any) error {
	base, hc := d.endpoint()
	url := strings.TrimRight(base, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// endpoint is the applier's URL and the client that reaches it.
func (d *Dispatcher) endpoint() (string, *http.Client) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.HTTP != nil {
		return d.URL, d.HTTP
	}
	return d.URL, http.DefaultClient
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
	// maxRefusalBytes bounds how much of a refusal's body is kept for its reason.
	maxRefusalBytes      = 4 << 10
	defaultRecoverWithin = time.Minute
	defaultPoll          = 200 * time.Millisecond
)
