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
	// URL is the applier's, as a WebhookApplier's spec.url names it.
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

// Apply sends req and follows the run to its end. objects are what the commit's build holds,
// from the operator's own graph.
func (d *Dispatcher) Apply(ctx context.Context, req protocol.Request, objects []protocol.ObjectRef) (Outcome, error) {
	d.Judge.Begin(objects)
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
	resp, err := d.http().Do(hreq)
	if err != nil {
		// No answer at all: the request may or may not have started a run. Describe tells.
		return d.recover(ctx, req)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		d.Judge.Report(protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseFailed})
		return Outcome{Phase: protocol.PhaseFailed, Reason: fmt.Sprintf("the applier answered %s", resp.Status)}, nil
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
	out.Undecided = d.settle(ctx, req)
	return out, nil
}

// recover follows a run whose report broke off: from the applier's record while it is running or
// after it restarted, then by reading what is still undecided.
func (d *Dispatcher) recover(ctx context.Context, req protocol.Request) (Outcome, error) {
	d.Judge.Broken()
	out := Outcome{Broken: true, Phase: protocol.PhaseInterrupted}
	deadline := time.Now().Add(d.recoverWithin())
	for {
		desc, err := d.describe(ctx)
		switch {
		case err != nil:
			// The applier is down or unreachable: wait for it.
		case desc.Operation == nil || desc.Operation.ID != req.ID:
			// The request never started a run: nothing of it was written.
			d.Judge.Record(protocol.Run{Operation: protocol.Operation{ID: req.ID}, Events: []protocol.Event{
				{Event: protocol.EventEnd, Phase: protocol.PhaseFailed},
			}})
			out.Phase, out.Reason = protocol.PhaseFailed, "the applier has no record of the request"
			out.Undecided = d.settle(ctx, req)
			return out, nil
		case desc.Operation.Phase != protocol.PhaseRunning:
			run, rerr := d.run(ctx, req.ID)
			if rerr == nil {
				d.Judge.Record(run)
				out.Phase, out.Reason = run.Operation.Phase, run.Operation.Reason
				out.Undecided = d.settle(ctx, req)
				return out, nil
			}
		}
		if time.Now().After(deadline) {
			out.Reason = "the applier did not answer after its report broke off"
			out.Undecided = d.settle(ctx, req)
			return out, nil
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(d.poll()):
		}
	}
}

// settle reads each object whose write is lost or whose report broke off, and lets the judge
// decide it once the watch has delivered what was read. An object with no expected values gets them
// from a plan of the same commit first. It returns the objects it could not decide.
func (d *Dispatcher) settle(ctx context.Context, req protocol.Request) []protocol.ObjectRef {
	if len(d.Judge.NeedExpect()) > 0 {
		d.expect(ctx, req)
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
	return append(undecided, d.Judge.NeedExpect()...)
}

// expect asks the applier to plan the same commit, and gives the judge the expected values of each
// object it plans. A plan writes nothing, and its dry runs leave, for every field the folder sets,
// the values a forced apply of the commit leaves, whatever landed since.
func (d *Dispatcher) expect(ctx context.Context, req protocol.Request) {
	plan := req
	plan.ID, plan.Mode = req.ID+"-expect", protocol.ModePlan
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
			d.Judge.Expect(*ev.Object, ev.Expect)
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
