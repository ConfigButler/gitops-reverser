// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/judge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// faults sits between the applier's client and the API server, and breaks the requests its rules
// match, each rule once.
type faults struct {
	mu    sync.Mutex
	rules []*faultRule
}

type faultRule struct {
	// matches a real (not dry-run) request of method, PATCH by default, to the named object of a
	// resource.
	method, resource, name string
	act                    func(rt http.RoundTripper, req *http.Request) (*http.Response, error)
	used                   bool
}

func (f *faults) add(resource, name string, act func(rt http.RoundTripper, req *http.Request) (*http.Response, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, &faultRule{method: http.MethodPatch, resource: resource, name: name, act: act})
}

// addDelete breaks the next DELETE of the named object of a resource.
func (f *faults) addDelete(resource, name string, act func(http.RoundTripper, *http.Request) (*http.Response, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, &faultRule{method: http.MethodDelete, resource: resource, name: name, act: act})
}

func (f *faults) wrap(rt http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("dryRun") == "" {
			f.mu.Lock()
			var hit *faultRule
			for _, r := range f.rules {
				if !r.used && r.method == req.Method && strings.HasSuffix(req.URL.Path, "/"+r.resource+"/"+r.name) {
					r.used, hit = true, r
					break
				}
			}
			f.mu.Unlock()
			if hit != nil {
				return hit.act(rt, req)
			}
		}
		return rt.RoundTrip(req)
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var errConnectionReset = errors.New("read: connection reset by peer")

// landsWithoutAnswer forwards the write, so the API server stores it, then loses the answer.
// then, if set, runs after the write landed and before the client hears anything.
func landsWithoutAnswer(then func()) func(http.RoundTripper, *http.Request) (*http.Response, error) {
	return func(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
		resp, err := rt.RoundTrip(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		if then != nil {
			then()
		}
		return nil, errConnectionReset
	}
}

// passes forwards the request as it is.
func passes(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
	return rt.RoundTrip(req)
}

// neverLeaves fails the write before it reaches the API server.
func neverLeaves(_ http.RoundTripper, _ *http.Request) (*http.Response, error) {
	return nil, errConnectionReset
}

// neverLeavesWhile fails the write before it reaches the API server, and runs then in its place:
// someone else's write lands where the applier's did not.
func neverLeavesWhile(then func()) func(http.RoundTripper, *http.Request) (*http.Response, error) {
	return func(_ http.RoundTripper, _ *http.Request) (*http.Response, error) {
		then()
		return nil, errConnectionReset
	}
}

// forbidden refuses the write, storing nothing.
func forbidden(_ http.RoundTripper, req *http.Request) (*http.Response, error) {
	body, _ := json.Marshal(metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure,
		Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: "refused by the test",
	})
	return &http.Response{
		StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(bytes.NewReader(body)), Request: req,
	}, nil
}

// withFaults gives the fixture's applier a client that goes through f.
func (fx *fixture) withFaults(f *faults) {
	fx.config.WrapTransport = f.wrap
	fx.restart(true)
}

// operatorSide is the operator's half: the judge, fed by a watch of the fixture's namespace, and a
// dispatcher that asks the applier over HTTP.
type operatorSide struct {
	t          *testing.T
	judge      *judge.Judge
	dispatcher *judge.Dispatcher
	server     *Server
	http       *httptest.Server

	mu       sync.Mutex
	verdicts []judge.Verdict
	// late, while true, holds back every watch event until deliverLate: the watch lags the report.
	late    bool
	backlog []watch.Event
}

var watchedResources = []schema.GroupVersionResource{
	configMapsGVR, deploymentsGVR, {Version: "v1", Resource: "secrets"},
}

func newOperatorSide(t *testing.T, fx *fixture) *operatorSide {
	t.Helper()
	o := &operatorSide{t: t, server: NewServer(fx.applier)}
	o.judge = judge.New(func(v judge.Verdict) {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.verdicts = append(o.verdicts, v)
	})
	o.http = httptest.NewServer(o.server)
	t.Cleanup(o.http.Close)
	o.dispatcher = &judge.Dispatcher{
		URL: o.http.URL, Judge: o.judge, Live: judge.ReaderLive(fx.env.client),
		RecoverWithin: 20 * time.Second, Poll: 50 * time.Millisecond,
	}
	ctx := context.Background()
	for _, gvr := range watchedResources {
		list, err := fx.env.dynamic.Resource(gvr).Namespace(fx.ns).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		w, err := fx.env.dynamic.Resource(gvr).Namespace(fx.ns).Watch(ctx, metav1.ListOptions{
			ResourceVersion: list.GetResourceVersion(),
		})
		require.NoError(t, err)
		t.Cleanup(w.Stop)
		go func() {
			for ev := range w.ResultChan() {
				o.observe(ev)
			}
		}()
	}
	return o
}

func (o *operatorSide) observe(ev watch.Event) {
	u, ok := ev.Object.(*unstructured.Unstructured)
	if !ok {
		return
	}
	o.mu.Lock()
	if o.late {
		o.backlog = append(o.backlog, ev)
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	o.judge.Observe(ev.Type, asMirrored(u))
}

// asMirrored is the object as the operator hands it to its judge: without what it keeps out of Git, and with
// what names the version.
func asMirrored(u *unstructured.Unstructured) *unstructured.Unstructured {
	out := u.DeepCopy()
	out.SetManagedFields(nil)
	out.SetOwnerReferences(nil)
	annotations := out.GetAnnotations()
	delete(annotations, protocol.OwnerAnnotation)
	delete(annotations, "kubectl.kubernetes.io/last-applied-configuration")
	out.SetAnnotations(annotations)
	for _, path := range [][]string{{"status"}, {"metadata", "generation"}, {"metadata", "creationTimestamp"}} {
		unstructured.RemoveNestedField(out.Object, path...)
	}
	return out
}

func (o *operatorSide) holdWatch() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.late = true
}

func (o *operatorSide) deliverLate() {
	o.mu.Lock()
	backlog := o.backlog
	o.backlog, o.late = nil, false
	o.mu.Unlock()
	for _, ev := range backlog {
		o.judge.Observe(ev.Type, asMirrored(ev.Object.(*unstructured.Unstructured)))
	}
}

// apply asks for one attempt at files, as the dispatcher does, with the objects the build holds.
func (o *operatorSide) apply(fx *fixture, files map[string]string) judge.Outcome {
	o.t.Helper()
	return o.applyMode(fx, protocol.ModeApply, files)
}

// applyMode asks for one attempt at files in mode.
func (o *operatorSide) applyMode(fx *fixture, mode protocol.Mode, files map[string]string) judge.Outcome {
	o.t.Helper()
	req := fx.request(mode, files)
	objects, err := buildFolder(req.Files, fx.applier.cfg.Path)
	require.NoError(o.t, err)
	refs := make([]protocol.ObjectRef, 0, len(objects))
	for _, obj := range objects {
		refs = append(refs, *refOf(obj))
	}
	out, err := o.dispatcher.Apply(context.Background(), req, refs)
	require.NoError(o.t, err)
	return out
}

// verdict waits for the verdict on one version of an object, and returns it.
func (o *operatorSide) verdict(name, version string) judge.Verdict {
	o.t.Helper()
	var found judge.Verdict
	require.Eventually(o.t, func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		for _, v := range o.verdicts {
			if v.Object.Name == name && v.Version == version {
				found = v
				return true
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond, "a verdict on %s at %s; have %s", name, version, o.describe())
	return found
}

// verdictsFor waits until the object has n verdicts, and returns them in order.
func (o *operatorSide) verdictsFor(name string, n int) []judge.Verdict {
	o.t.Helper()
	var out []judge.Verdict
	require.Eventually(o.t, func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		out = out[:0]
		for _, v := range o.verdicts {
			if v.Object.Name == name {
				out = append(out, v)
			}
		}
		return len(out) >= n
	}, 10*time.Second, 10*time.Millisecond, "%d verdicts on %s; have %s", n, name, o.describe())
	return out
}

// edits are every verdict that would be mirrored.
func (o *operatorSide) edits() []judge.Verdict {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []judge.Verdict
	for _, v := range o.verdicts {
		if v.Author == judge.AuthorEdit {
			out = append(out, v)
		}
	}
	return out
}

func (o *operatorSide) describe() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var b strings.Builder
	for _, v := range o.verdicts {
		fmt.Fprintf(&b, "\n  %s@%s %s (%s)", v.Object.Name, v.Version, v.Author, v.Rule)
	}
	return b.String()
}
