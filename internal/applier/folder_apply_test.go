// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

const (
	applierRepo   = "https://git.example.com/team-a/platform.git"
	applierBranch = "main"
	applierKey    = "shared-signing-key"
)

var claimRef = types.NamespacedName{Namespace: "team-a", Name: "web"}

// stubApplier is a FolderApplier behind a FolderApplyClaim, as a test scripts it. It refuses every call whose
// signature does not check, as a Flux generic-hmac Receiver does.
type stubApplier struct {
	t        *testing.T
	mu       sync.Mutex
	describe protocol.Describe
	// describeStatus, when set, answers describe with that status instead.
	describeStatus int
	// applyStatus answers an apply; 0 is 202.
	applyStatus int
	// dropApply loses the apply's answer: the connection closes with nothing said.
	dropApply bool
	applied   []protocol.Request
	// onApply runs before an apply is answered.
	onApply func()
	// report, when set, answers an apply with 200 and these report lines.
	report []protocol.Event
	// run, when set, answers GET runs/{its id}.
	run *protocol.Run
	// token, when set, is the bearer token every call must present, in place of a signature.
	token string
}

func (s *stubApplier) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if !s.authentic(r, body) {
		http.Error(w, "not authenticated", http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/appliers/web":
		if s.describeStatus != 0 {
			http.Error(w, "no", s.describeStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(s.describe)
	case r.Method == http.MethodPost && r.URL.Path == "/appliers/web/apply":
		var req protocol.Request
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if s.onApply != nil {
			s.onApply()
		}
		s.applied = append(s.applied, req)
		if s.dropApply {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		s.answerApply(w)
	default:
		s.serveRun(w, r)
	}
}

// serveRun answers GET runs/{id} of the run the stub keeps, and 404 to anything else.
func (s *stubApplier) serveRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || s.run == nil || r.URL.Path != "/appliers/web/runs/"+s.run.Operation.ID {
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(s.run)
}

// authentic reports whether a call carries the stub's token, or else a signature with the shared key.
func (s *stubApplier) authentic(r *http.Request, body []byte) bool {
	if s.token != "" {
		return r.Header.Get("Authorization") == "Bearer "+s.token && r.Header.Get(SignatureHeader) == ""
	}
	return r.Header.Get(SignatureHeader) == Sign([]byte(applierKey), body)
}

// answerApply answers an apply: with its report when one is set, otherwise with applyStatus alone.
func (s *stubApplier) answerApply(w http.ResponseWriter) {
	if s.report != nil && s.applyStatus == 0 {
		w.Header().Set("Content-Type", protocol.ContentType)
		ew := protocol.NewEventWriter(w)
		for _, ev := range s.report {
			_ = ew.Write(ev)
		}
		return
	}
	status := s.applyStatus
	if status == 0 {
		status = http.StatusAccepted
	}
	w.WriteHeader(status)
}

func (s *stubApplier) set(change func(s *stubApplier)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
}

// newApplierFixture serves a stub FolderApplier that applies applierRepo at applierBranch, and a FolderApply
// client that reads a FolderApplyClaim for it, and its signing Secret, from a fake control cluster.
func newApplierFixture(t *testing.T, secretData map[string][]byte) (*FolderApply, *stubApplier) {
	t.Helper()
	stub := &stubApplier{t: t, describe: protocol.Describe{
		Protocol: protocol.Version, Repository: applierRepo, Branch: applierBranch, Path: "apps/web",
	}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha3.AddToScheme(scheme))
	claim := &v1alpha3.FolderApplyClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: claimRef.Namespace, Name: claimRef.Name},
		Spec: v1alpha3.FolderApplyClaimSpec{
			KubeProviderRef: meta.NamespacedObjectReference{Name: "local"},
			URL:             srv.URL + "/appliers/web",
			Auth: v1alpha3.FolderApplyClaimAuth{HMAC: &v1alpha3.FolderApplyClaimHMAC{
				SecretRef: meta.LocalObjectReference{Name: "signing"},
			}},
		},
	}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(claim)
	if secretData != nil {
		builder = builder.WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: claimRef.Namespace, Name: "signing"}, Data: secretData,
		})
	}
	return NewFolderApply(builder.Build()), stub
}

func signingKey() map[string][]byte {
	return map[string][]byte{v1alpha3.FolderApplyClaimHMACKey: []byte(applierKey)}
}

func want() Binding { return Binding{RepositoryURL: applierRepo, Branch: applierBranch} }

// The describe answer is what the claim publishes: the binding, the folder, and a Kustomization the
// dependency graph can draw for the folder. It names nobody the applier writes as: its report tells
// its writes from edits.
func TestDirect_ValidatePublishesWhatTheApplierAnswersItApplies(t *testing.T) {
	w, _ := newApplierFixture(t, signingKey())
	verdict := w.Validate(context.Background(), claimRef)
	require.True(t, verdict.OK, verdict.Message)
	require.NotNil(t, verdict.Source)
	assert.Equal(t, applierRepo, verdict.Source.URL)
	assert.Equal(t, applierBranch, verdict.Source.Revision)
	assert.Equal(t, "apps/web", verdict.Source.Path)
	assert.Empty(t, verdict.Source.Writers.Users)

	declared := &unstructured.Unstructured{}
	require.NoError(t, json.Unmarshal([]byte(verdict.Source.Declaration), &declared.Object))
	assert.Equal(t, v1alpha3.ApplierKindKustomization, declared.GetKind())
	assert.Equal(t, claimRef.Name, declared.GetName())
	path, _, _ := unstructured.NestedString(declared.Object, "spec", "path")
	assert.Equal(t, "apps/web", path)
}

func TestDirect_ValidateRefusesWhatItCannotUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret map[string][]byte
		stub   func(s *stubApplier)
		reason string
	}{
		{name: "no signing Secret", reason: ReasonSigningKeyNotFound},
		{name: "a Secret without the token key", secret: map[string][]byte{"other": []byte("x")},
			reason: ReasonSigningKeyNotFound},
		{name: "a signing key the applier does not share", secret: map[string][]byte{
			v1alpha3.FolderApplyClaimHMACKey: []byte("another key"),
		}, reason: ReasonDescribeRefused},
		{name: "an applier that does not describe", secret: signingKey(), reason: ReasonDescribeRefused,
			stub: func(s *stubApplier) { s.describeStatus = http.StatusNotFound }},
		{name: "another protocol", secret: signingKey(), reason: ReasonProtocolNotSupported,
			stub: func(s *stubApplier) { s.describe.Protocol = 2 }},
		{name: "no branch named", secret: signingKey(), reason: ReasonUnsupportedSource,
			stub: func(s *stubApplier) { s.describe.Branch = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, stub := newApplierFixture(t, tc.secret)
			if tc.stub != nil {
				stub.set(tc.stub)
			}
			verdict := w.Validate(context.Background(), claimRef)
			assert.False(t, verdict.OK)
			assert.Equal(t, tc.reason, verdict.Reason, verdict.Message)
			assert.NoError(t, verdict.Err, "a refusal is an answer, not a failed check")
		})
	}
}

// The operation is recorded before the request leaves, and the request names the commit, the reason
// and the token, signed.
func TestDirect_RequestRecordsThenSendsASignedRequest(t *testing.T) {
	w, stub := newApplierFixture(t, signingKey())
	var recorded bool
	stub.set(func(s *stubApplier) {
		s.onApply = func() { assert.True(t, recorded, "recorded before the request reached the applier") }
	})
	started, err := w.Request(context.Background(), claimRef, Ask{
		Want: want(), Commit: "c0ffee1", Reason: v1alpha3.ApplyReasonForeignCommit, Token: "tok-1",
		Record: func(context.Context) error { recorded = true; return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeAsked, started.Outcome)
	require.NoError(t, started.Unconfirmed)
	require.Len(t, stub.applied, 1)
	req := stub.applied[0]
	assert.Equal(t, protocol.Version, req.Protocol)
	assert.Equal(t, "tok-1", req.ID)
	assert.Equal(t, "c0ffee1", req.Commit)
	assert.Equal(t, string(v1alpha3.ApplyReasonForeignCommit), req.Reason)
	assert.Equal(t, protocol.ModeApply, req.Mode)
	assert.Len(t, req.ExpectKey, protocol.KeyBytes)
}

func TestDirect_RequestRefusesAnApplierThatAppliesAnotherBranch(t *testing.T) {
	w, stub := newApplierFixture(t, signingKey())
	stub.set(func(s *stubApplier) { s.describe.Branch = "release" })
	_, err := w.Request(context.Background(), claimRef, Ask{Want: want(), Commit: "c1", Token: "t"})
	require.Error(t, err)
	assert.True(t, isPermanent(err), "a binding no retry changes")
	assert.Empty(t, stub.applied)
}

func TestDirect_RequestAsksNothingOnceTheDecisionNoLongerHolds(t *testing.T) {
	w, stub := newApplierFixture(t, signingKey())
	_, err := w.Request(context.Background(), claimRef, Ask{
		Want: want(), Commit: "c1", Token: "t", Current: func() bool { return false },
	})
	require.ErrorIs(t, err, errStale)
	assert.Empty(t, stub.applied)
}

// A refusal no retry changes is permanent; a busy applier, a rate limit and a failure of its own are
// tried again; an answer that never comes leaves the request unconfirmed, to be followed.
func TestDirect_RequestTellsARefusalFromABusyApplierFromALostAnswer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stub        func(s *stubApplier)
		permanent   bool
		unconfirmed bool
	}{
		{name: "forbidden", stub: func(s *stubApplier) { s.applyStatus = http.StatusForbidden }, permanent: true},
		{name: "busy", stub: func(s *stubApplier) { s.applyStatus = http.StatusConflict }},
		{name: "rate limited", stub: func(s *stubApplier) { s.applyStatus = http.StatusTooManyRequests }},
		{name: "its own failure", stub: func(s *stubApplier) { s.applyStatus = http.StatusInternalServerError }},
		{name: "no answer", stub: func(s *stubApplier) { s.dropApply = true }, unconfirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, stub := newApplierFixture(t, signingKey())
			stub.set(tc.stub)
			started, err := w.Request(context.Background(), claimRef, Ask{Want: want(), Commit: "c1", Token: "t"})
			if tc.unconfirmed {
				require.NoError(t, err)
				require.Error(t, started.Unconfirmed)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tc.permanent, isPermanent(err), err.Error())
			var answered answeredError
			assert.ErrorAs(t, err, &answered)
		})
	}
}

// Progress follows the operation the applier names in its describe answer, until the request's has ended.
func TestDirect_ProgressFollowsTheOperationTheApplierNames(t *testing.T) {
	asked := Started{Outcome: OutcomeAsked, Token: "tok-1", Commit: "c1"}
	unconfirmed := asked
	unconfirmed.Unconfirmed = errors.New("connection reset")
	recovered := asked
	recovered.Recovered = true
	for _, tc := range []struct {
		name    string
		op      *protocol.Operation
		started Started
		want    git.ApplyOutcome
	}{
		{name: "no operation yet: not started", started: asked, want: git.ApplyRequested},
		{name: "no operation, asked with no answer: never reached the applier", started: unconfirmed,
			want: git.ApplyFailed},
		{name: "no operation, recovered after a restart: never reached the applier", started: recovered,
			want: git.ApplyFailed},
		{name: "running", started: asked, want: git.ApplyRunning,
			op: &protocol.Operation{ID: "tok-1", Commit: "c1", Phase: protocol.PhaseRunning}},
		{name: "succeeded", started: asked, want: git.ApplySucceeded,
			op: &protocol.Operation{ID: "tok-1", Commit: "c1", Phase: protocol.PhaseSucceeded}},
		{name: "failed", started: asked, want: git.ApplyFailed,
			op: &protocol.Operation{ID: "tok-1", Commit: "c1", Phase: protocol.PhaseFailed, Reason: "refused"}},
		{name: "interrupted", started: asked, want: git.ApplyFailed,
			op: &protocol.Operation{ID: "tok-1", Commit: "c1", Phase: protocol.PhaseInterrupted}},
		{name: "an earlier operation: not started yet", started: asked, want: git.ApplyRequested,
			op: &protocol.Operation{ID: "tok-0", Commit: "c0", Phase: protocol.PhaseSucceeded}},
		{name: "an earlier operation, asked with no answer: never reached the applier", started: unconfirmed,
			want: git.ApplyFailed, op: &protocol.Operation{ID: "tok-0", Commit: "c0", Phase: protocol.PhaseSucceeded}},
		{name: "another operation running, asked with no answer: wait", started: unconfirmed,
			want: git.ApplyRequested, op: &protocol.Operation{ID: "tok-0", Commit: "c0", Phase: protocol.PhaseRunning}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, stub := newApplierFixture(t, signingKey())
			stub.set(func(s *stubApplier) { s.describe.Operation = tc.op })
			progress, err := w.Progress(context.Background(), claimRef, &tc.started)
			require.NoError(t, err)
			assert.Equal(t, tc.want, progress.Outcome, progress.Message)
			if tc.want == git.ApplySucceeded && tc.op != nil {
				assert.Equal(t, "c1", progress.AppliedRevision)
			}
		})
	}
}
