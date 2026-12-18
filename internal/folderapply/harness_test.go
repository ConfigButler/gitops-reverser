// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// faults sits between the applier's client and the API server, and breaks the requests its rules
// match, each rule once.
type faults struct {
	mu    sync.Mutex
	rules []*faultRule
}

type faultRule struct {
	// matches a request of method, PATCH by default, to the named object of a resource: a real one, or a dry run.
	method, resource, name string
	dryRun                 bool
	act                    func(rt http.RoundTripper, req *http.Request) (*http.Response, error)
	used                   bool
}

func (f *faults) add(resource, name string, act func(rt http.RoundTripper, req *http.Request) (*http.Response, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, &faultRule{method: http.MethodPatch, resource: resource, name: name, act: act})
}

// addDryRun breaks the next dry run of the ConfigMap "settings".
func (f *faults) addDryRun(act func(rt http.RoundTripper, req *http.Request) (*http.Response, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, &faultRule{
		method: http.MethodPatch, resource: "configmaps", name: "settings", act: act, dryRun: true,
	})
}

// addDelete breaks the next DELETE of the named ConfigMap.
func (f *faults) addDelete(name string, act func(http.RoundTripper, *http.Request) (*http.Response, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, &faultRule{method: http.MethodDelete, resource: "configmaps", name: name, act: act})
}

func (f *faults) wrap(rt http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		dryRun := req.URL.Query().Get("dryRun") != ""
		f.mu.Lock()
		var hit *faultRule
		for _, r := range f.rules {
			if !r.used && r.dryRun == dryRun && r.method == req.Method &&
				strings.HasSuffix(req.URL.Path, "/"+r.resource+"/"+r.name) {
				r.used, hit = true, r
				break
			}
		}
		f.mu.Unlock()
		if hit != nil {
			return hit.act(rt, req)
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

// meanwhile runs something after the applier read the object and before its write reaches the API server.
func meanwhile(do func()) func(http.RoundTripper, *http.Request) (*http.Response, error) {
	return func(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
		do()
		return rt.RoundTrip(req)
	}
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
	return refusal(req, http.StatusForbidden, metav1.StatusReasonForbidden), nil
}

// serverError answers the write 500, storing nothing.
func serverError(_ http.RoundTripper, req *http.Request) (*http.Response, error) {
	return refusal(req, http.StatusInternalServerError, metav1.StatusReasonInternalError), nil
}

// landsWithServerError stores the write, and answers it 500.
func landsWithServerError(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()
	return serverError(rt, req)
}

// refusal is the API server's answer to req with a Status.
func refusal(req *http.Request, code int32, reason metav1.StatusReason) *http.Response {
	body, _ := json.Marshal(metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure,
		Code: code, Reason: reason, Message: "refused by the test",
	})
	return &http.Response{
		StatusCode: int(code), Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(bytes.NewReader(body)), Request: req,
	}
}

// withFaults gives the fixture's applier a client that goes through f.
func (fx *fixture) withFaults(f *faults) {
	fx.config.WrapTransport = f.wrap
	fx.restart(true)
}

// verdict is who wrote a version: the applier when an answer lists it, and somebody else otherwise.
type verdict string

const (
	applier verdict = "applier"
	edit    verdict = "edit"
)

// operatorSide is the operator's half: it asks for applies over HTTP, and compares what a watch of the fixture's
// namespace delivers with the answers.
type operatorSide struct {
	t      *testing.T
	server *Server
	url    string
	client *http.Client
	// broke says the last answer broke off.
	broke bool

	mu sync.Mutex
	// seen are the versions the watch delivered, in order.
	seen []seenVersion
	// written and deleted are what the answers listed.
	written map[[2]string]bool
	deleted map[string]bool
}

type seenVersion struct{ name, uid, version string }

var watchedResources = []schema.GroupVersionResource{configMapsGVR, deploymentsGVR}

func newOperatorSide(t *testing.T, fx *fixture) *operatorSide {
	t.Helper()
	o := &operatorSide{t: t, server: NewServer(fx.applier), client: http.DefaultClient,
		written: map[[2]string]bool{}, deleted: map[string]bool{}}
	srv := httptest.NewServer(o.server)
	t.Cleanup(srv.Close)
	o.url = srv.URL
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
				if u, ok := ev.Object.(*unstructured.Unstructured); ok {
					o.mu.Lock()
					o.seen = append(o.seen, seenVersion{u.GetName(), string(u.GetUID()), u.GetResourceVersion()})
					o.mu.Unlock()
				}
			}
		}()
	}
	return o
}

// apply asks for one apply of files, as the operator does: it takes the answer, or the run's record once the
// connection broke off.
func (o *operatorSide) apply(fx *fixture, files map[string]string) protocol.Run {
	o.t.Helper()
	req := fx.request(files)
	body, err := json.Marshal(req)
	require.NoError(o.t, err)
	resp, err := o.client.Post(o.url+"/apply", "application/json", bytes.NewReader(body))
	require.NoError(o.t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(o.t, http.StatusOK, resp.StatusCode)
	var run protocol.Run
	if o.broke = json.NewDecoder(resp.Body).Decode(&run) != nil; o.broke {
		require.Eventually(o.t, func() bool {
			answer, err := http.Get(o.url + "/runs/" + req.ID)
			if err != nil {
				return false
			}
			defer func() { _ = answer.Body.Close() }()
			run = protocol.Run{}
			return answer.StatusCode == http.StatusOK && json.NewDecoder(answer.Body).Decode(&run) == nil &&
				run.Phase != protocol.PhaseRunning
		}, testWait, testPoll)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, w := range run.Written {
		o.written[[2]string{w.UID, w.Version}] = true
	}
	for _, uid := range run.Deleted {
		o.deleted[uid] = true
	}
	return run
}

func (o *operatorSide) judged(v seenVersion) verdict {
	if o.written[[2]string{v.uid, v.version}] || o.deleted[v.uid] {
		return applier
	}
	return edit
}

// verdict waits for the watch to deliver one version of an object, and tells who wrote it.
func (o *operatorSide) verdict(name, version string) verdict {
	o.t.Helper()
	var found verdict
	require.Eventually(o.t, func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		for _, v := range o.seen {
			if v.name == name && v.version == version {
				found = o.judged(v)
			}
		}
		return found != ""
	}, testWait, testPoll, "%s at %s is seen", name, version)
	return found
}

// edits are every version that would be mirrored, as "name@version".
func (o *operatorSide) edits() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for _, v := range o.seen {
		if o.judged(v) == edit {
			out = append(out, v.name+"@"+v.version)
		}
	}
	return out
}

// writeOf is the write of an object of the core group that made the version it has now.
func writeOf(kind string, obj client.Object) protocol.Write {
	return protocol.Write{
		Object: protocol.ObjectRef{APIVersion: "v1", Kind: kind, Namespace: obj.GetNamespace(), Name: obj.GetName()},
		UID:    string(obj.GetUID()), Version: obj.GetResourceVersion(),
	}
}
