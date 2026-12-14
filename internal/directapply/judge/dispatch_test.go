// SPDX-License-Identifier: Apache-2.0

package judge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// fakeApplier answers the protocol the way a test scripts it.
type fakeApplier struct {
	apply    func(w http.ResponseWriter)
	describe func(w http.ResponseWriter)
	run      func(w http.ResponseWriter)
	// requests, when set, receives each apply request and may name the answer to it in place of
	// apply.
	requests func(req protocol.Request) func(w http.ResponseWriter)
}

func (f *fakeApplier) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/apply":
		if f.requests != nil {
			var req protocol.Request
			_ = json.NewDecoder(r.Body).Decode(&req)
			if answer := f.requests(req); answer != nil {
				answer(w)
				return
			}
		}
		f.apply(w)
	case r.Method == http.MethodGet && r.URL.Path == "/":
		f.describe(w)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/runs/"):
		f.run(w)
	default:
		http.NotFound(w, r)
	}
}

func lines(events ...protocol.Event) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", protocol.ContentType)
		ew := protocol.NewEventWriter(w)
		for _, ev := range events {
			_ = ew.Write(ev)
		}
	}
}

func answer(v any) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func unavailable(w http.ResponseWriter) {
	http.Error(w, "down", http.StatusServiceUnavailable)
}

type harness struct {
	t          *testing.T
	recorded   *recorded
	judge      *Judge
	dispatcher *Dispatcher
}

func newHarness(t *testing.T, applier *fakeApplier, live ...*unstructured.Unstructured) *harness {
	t.Helper()
	srv := httptest.NewServer(applier)
	t.Cleanup(srv.Close)
	r := &recorded{}
	j := New(r.add)
	builder := fake.NewClientBuilder()
	for _, obj := range live {
		builder = builder.WithObjects(obj)
	}
	return &harness{t: t, recorded: r, judge: j, dispatcher: &Dispatcher{
		URL: srv.URL, Judge: j, Live: ReaderLive(builder.Build()), RecoverWithin: 300 * time.Millisecond,
		Poll: 20 * time.Millisecond,
	}}
}

func request() protocol.Request {
	return protocol.Request{Protocol: protocol.Version, ID: "run-1", Commit: "c1", Mode: protocol.ModeApply}
}

func (h *harness) apply() Outcome {
	h.t.Helper()
	out, err := h.dispatcher.Apply(context.Background(), request(), []protocol.ObjectRef{settings})
	require.NoError(h.t, err)
	return out
}

func TestDispatcher_AWholeReportIsJudgedAsItArrives(t *testing.T) {
	h := newHarness(t, &fakeApplier{apply: lines(planGreen(), written(), end)})
	out := h.apply()
	require.Equal(t, protocol.PhaseSucceeded, out.Phase)
	require.False(t, out.Broken)
	h.judge.Observe(watch.Modified, version("11", "green"))
	v, _ := h.recorded.of("11")
	require.Equal(t, AuthorApplier, v.Author)
}

func TestDispatcher_ARefusedRequestEndsTheAttempt(t *testing.T) {
	h := newHarness(t, &fakeApplier{apply: func(w http.ResponseWriter) { http.NotFound(w, nil) }})
	out := h.apply()
	require.Equal(t, protocol.PhaseFailed, out.Phase)
	require.Contains(t, out.Reason, "404")
	require.False(t, h.judge.Holding(), "nothing was written, so nothing is held")
}

// The report breaks off and describe has no record of the request: no run started, so nothing of
// it was written.
func TestDispatcher_ABrokenReportOfARunThatNeverStartedReleasesEverything(t *testing.T) {
	h := newHarness(t, &fakeApplier{
		apply:    lines(),
		describe: answer(protocol.Describe{Protocol: protocol.Version}),
	})
	out := h.apply()
	require.True(t, out.Broken)
	require.Equal(t, protocol.PhaseFailed, out.Phase)
	require.False(t, h.judge.Holding())
}

// The report breaks off, the applier carries on, and its record arrives when the run ends.
func TestDispatcher_ABrokenReportIsReadFromTheRunsRecord(t *testing.T) {
	var asks atomic.Int32
	h := newHarness(t, &fakeApplier{
		apply: lines(planGreen()),
		describe: func(w http.ResponseWriter) {
			phase := protocol.PhaseRunning
			if asks.Add(1) > 2 {
				phase = protocol.PhaseSucceeded
			}
			answer(protocol.Describe{Operation: &protocol.Operation{ID: "run-1", Phase: phase}})(w)
		},
		run: answer(protocol.Run{
			Operation: protocol.Operation{ID: "run-1", Phase: protocol.PhaseSucceeded},
			Events:    []protocol.Event{planGreen(), written(), end},
		}),
	})
	out := h.apply()
	require.True(t, out.Broken)
	require.Equal(t, protocol.PhaseSucceeded, out.Phase)
	require.Empty(t, out.Undecided)
	h.judge.Observe(watch.Modified, version("11", "green"))
	v, _ := h.recorded.of("11")
	require.Equal(t, RuleInSet, v.Rule)
}

// The report breaks off and the run is still going when the dispatcher stops waiting. Its objects
// stay held: the run can still write, and a write read as settled before it lands would be judged
// an edit. The next attempt follows the run to its end before it is sent, and the run's record
// decides the write that landed meanwhile.
func TestDispatcher_ARunStillGoingWhenTheWaitEndsKeepsItsObjectsHeld(t *testing.T) {
	var ended atomic.Bool
	var sent atomic.Int32
	fa := &fakeApplier{
		describe: func(w http.ResponseWriter) {
			phase := protocol.PhaseRunning
			if ended.Load() {
				phase = protocol.PhaseSucceeded
			}
			answer(protocol.Describe{Operation: &protocol.Operation{ID: "run-1", Phase: phase}})(w)
		},
		run: answer(protocol.Run{
			Operation: protocol.Operation{ID: "run-1", Phase: protocol.PhaseSucceeded},
			Events:    []protocol.Event{planGreen(), written(), end},
		}),
	}
	fa.requests = func(req protocol.Request) func(w http.ResponseWriter) {
		sent.Add(1)
		if req.ID == "run-1" {
			return lines(planGreen())
		}
		return lines(end)
	}
	h := newHarness(t, fa, version("10", "blue"))

	out := h.apply()
	require.True(t, out.Broken)
	require.Equal(t, protocol.PhaseRunning, out.Phase, out.Reason)
	require.Equal(t, []protocol.ObjectRef{settings}, out.Undecided)
	require.True(t, h.dispatcher.Open())

	// The run's write lands after the wait ended.
	h.judge.Observe(watch.Modified, version("11", "green"))
	_, judged := h.recorded.of("11")
	require.False(t, judged, "a write of a run still going is held, not judged an edit")

	ended.Store(true)
	next := request()
	next.ID, next.Commit = "run-2", "c2"
	out, err := h.dispatcher.Apply(context.Background(), next, nil)
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseSucceeded, out.Phase)
	require.EqualValues(t, 2, sent.Load())
	require.False(t, h.dispatcher.Open())
	v, _ := h.recorded.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleInSet, v.Rule)
	require.False(t, h.judge.Holding())
}

// The report breaks off and the applier does not answer: it may be writing still. The objects stay
// held, and no next request is sent while that lasts. The applier comes back with the run
// interrupted and a record that ends at its plan: it died once the write landed. The content rule
// then decides the write.
func TestDispatcher_AnApplierThatDoesNotAnswerKeepsItsObjectsHeldUntilItIsBack(t *testing.T) {
	live := version("11", "green")
	var back, delivered atomic.Bool
	var sent atomic.Int32
	fa := &fakeApplier{
		run: answer(protocol.Run{
			Operation: protocol.Operation{ID: "run-1", Phase: protocol.PhaseInterrupted},
			Events:    []protocol.Event{planGreen()},
		}),
	}
	fa.requests = func(req protocol.Request) func(w http.ResponseWriter) {
		sent.Add(1)
		if req.ID == "run-1" {
			return lines(planGreen())
		}
		return lines(end)
	}
	h := newHarness(t, fa, live)
	fa.describe = func(w http.ResponseWriter) {
		if !delivered.Swap(true) {
			h.judge.Observe(watch.Modified, live) // the watch delivers the write while the applier is down
		}
		if !back.Load() {
			unavailable(w)
			return
		}
		answer(protocol.Describe{
			Operation: &protocol.Operation{ID: "run-1", Phase: protocol.PhaseInterrupted},
		})(w)
	}

	out := h.apply()
	require.Equal(t, protocol.PhaseRunning, out.Phase, out.Reason)
	require.Equal(t, []protocol.ObjectRef{settings}, out.Undecided)
	_, judged := h.recorded.of("11")
	require.False(t, judged)

	next := request()
	next.ID, next.Commit = "run-2", "c2"
	out, err := h.dispatcher.Apply(context.Background(), next, nil)
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseFailed, out.Phase)
	require.Contains(t, out.Reason, "not sent")
	require.EqualValues(t, 1, sent.Load(), "nothing is sent while the earlier run may still write")

	back.Store(true)
	out, err = h.dispatcher.Apply(context.Background(), next, nil)
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseSucceeded, out.Phase)
	require.EqualValues(t, 2, sent.Load())
	v, _ := h.recorded.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleContentMatch, v.Rule)
	require.False(t, h.judge.Holding())
}

// An object the dispatcher cannot read stays held, and is reported undecided: never mirrored by
// default.
func TestDispatcher_AnObjectThatCannotBeReadStaysUndecided(t *testing.T) {
	h := newHarness(t, &fakeApplier{
		apply: lines(planGreen()),
		describe: answer(protocol.Describe{
			Operation: &protocol.Operation{ID: "run-1", Phase: protocol.PhaseInterrupted},
		}),
		run: unavailable,
	})
	h.dispatcher.Live = ReaderLive(fake.NewClientBuilder().WithInterceptorFuncs(failingGets()).Build())
	out := h.apply()
	require.Equal(t, []protocol.ObjectRef{settings}, out.Undecided)
	require.True(t, h.judge.Holding())
}

func failingGets() interceptor.Funcs {
	return interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object,
		...client.GetOption) error {
		return errors.New("the API server is unreachable")
	}}
}

// A lean attempt loses a write's answer, and the plan that would give its expected values fails:
// the object is undecided when the attempt ends. The next attempt, for another commit, keeps it
// held, plans the first attempt's commit for its values, and decides it.
func TestDispatcher_ANextAttemptSettlesWhatTheLastLeftUndecided(t *testing.T) {
	other := protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "team", Name: "other"}
	live := version("11", "green")
	var (
		mu      sync.Mutex
		planned []string
	)
	fa := &fakeApplier{}
	fa.requests = func(req protocol.Request) func(w http.ResponseWriter) {
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, req.ExpectKey, protocol.KeyBytes)
		switch req.ID {
		case "run-1":
			return lines(
				protocol.Event{
					Event:       protocol.EventPlan,
					Object:      &settings,
					Action:      protocol.ActionApply,
					ReadVersion: "10",
				},
				lostAt("10"),
				failed,
			)
		case "run-1-expect":
			planned = append(planned, req.ID)
			if len(planned) == 1 {
				return unavailable
			}
			return lines(planGreen(), end)
		default:
			return lines(protocol.Event{Event: protocol.EventPlan, Object: &other, Action: protocol.ActionApply}, end)
		}
	}
	h := newHarness(t, fa, live)

	first, err := h.dispatcher.Apply(context.Background(), request(), []protocol.ObjectRef{settings})
	require.NoError(t, err)
	require.Equal(t, []protocol.ObjectRef{settings}, first.Undecided)

	second := request()
	second.ID, second.Commit = "run-2", "c2"
	h.judge.Observe(watch.Modified, live)
	out, err := h.dispatcher.Apply(context.Background(), second, []protocol.ObjectRef{other})
	require.NoError(t, err)
	require.Empty(t, out.Undecided)
	require.Equal(t, []string{"run-1-expect", "run-1-expect"}, planned, "the first attempt's commit is planned again")
	v, _ := h.recorded.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleContentMatch, v.Rule)
	require.False(t, h.judge.Holding())
}

// The operator restarted while its run went on. The new process resumes before the watch delivers
// anything, so the run's write is held, not mirrored; describe names the run ended, and its record
// decides the write.
func TestDispatcher_ARunAskedBeforeARestartIsFollowedFromItsRecord(t *testing.T) {
	h := newHarness(t, &fakeApplier{
		describe: answer(protocol.Describe{
			Operation: &protocol.Operation{ID: "run-1", Phase: protocol.PhaseSucceeded},
		}),
		run: answer(protocol.Run{
			Operation: protocol.Operation{ID: "run-1", Phase: protocol.PhaseSucceeded},
			Events:    []protocol.Event{planGreen(), written(), end},
		}),
	})
	require.NoError(t, h.dispatcher.Resume("run-1"))
	h.judge.Observe(watch.Modified, version("11", "green"))
	_, judged := h.recorded.of("11")
	require.False(t, judged)

	out, err := h.dispatcher.FollowResumed(context.Background(), request())
	require.NoError(t, err)
	require.Equal(t, protocol.PhaseSucceeded, out.Phase)
	v, _ := h.recorded.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleInSet, v.Rule)
	require.False(t, h.judge.Holding())
}

// Both the operator and the applier died after the applier's write landed: its record ends at the
// plan, which holds its values hashed with the lost key. The dispatcher plans the run's commit with
// the resumed attempt's key, and the content rule takes the write as the applier's.
func TestDispatcher_AResumedRunWithAHashedRecordIsPlannedWithTheNewKey(t *testing.T) {
	lostKey, _ := protocol.NewKey()
	live := version("11", longColor)
	var planKey []byte
	fa := &fakeApplier{
		describe: answer(protocol.Describe{
			Operation: &protocol.Operation{ID: "run-1", Phase: protocol.PhaseInterrupted},
		}),
		run: answer(protocol.Run{
			Operation: protocol.Operation{ID: "run-1", Phase: protocol.PhaseInterrupted},
			Events:    []protocol.Event{hashedPlan(lostKey)},
		}),
	}
	fa.requests = func(req protocol.Request) func(w http.ResponseWriter) {
		require.Equal(t, protocol.ModePlan, req.Mode)
		planKey = req.ExpectKey
		return lines(hashedPlan(req.ExpectKey), end)
	}
	h := newHarness(t, fa, live)
	require.NoError(t, h.dispatcher.Resume("run-1"))
	h.judge.Observe(watch.Modified, live)

	out, err := h.dispatcher.FollowResumed(context.Background(), request())
	require.NoError(t, err)
	require.Empty(t, out.Undecided)
	require.NotEqual(t, lostKey, planKey)
	v, _ := h.recorded.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleContentMatch, v.Rule)
}

func TestDispatcher_FollowResumedWithoutResumeFollowsNothing(t *testing.T) {
	h := newHarness(t, &fakeApplier{})
	_, err := h.dispatcher.FollowResumed(context.Background(), request())
	require.Error(t, err)
}
