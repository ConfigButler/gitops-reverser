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
	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

const (
	toolRepo   = "https://git.example.com/team-a/platform.git"
	toolBranch = "main"
	toolKey    = "shared-signing-key"
)

var toolRef = types.NamespacedName{Namespace: "team-a", Name: "web"}

// stubTool is a tool behind a WebhookApplier, as a test scripts it. It refuses every call whose
// signature does not check, as a Flux generic-hmac Receiver does.
type stubTool struct {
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
}

func (s *stubTool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get(SignatureHeader) != Sign([]byte(toolKey), body) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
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
		status := s.applyStatus
		if status == 0 {
			status = http.StatusAccepted
		}
		w.WriteHeader(status)
	default:
		http.NotFound(w, r)
	}
}

func (s *stubTool) set(change func(s *stubTool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
}

// newToolFixture serves a stub tool that applies toolRepo at toolBranch, and a Webhook client that
// reads a WebhookApplier for it, and its signing Secret, from a fake control cluster.
func newToolFixture(t *testing.T, secretData map[string][]byte) (*Webhook, *stubTool) {
	t.Helper()
	tool := &stubTool{t: t, describe: protocol.Describe{
		Protocol: protocol.Version, Repository: toolRepo, Branch: toolBranch, Path: "apps/web",
	}}
	srv := httptest.NewServer(tool)
	t.Cleanup(srv.Close)

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha3.AddToScheme(scheme))
	claim := &v1alpha3.WebhookApplier{
		ObjectMeta: metav1.ObjectMeta{Namespace: toolRef.Namespace, Name: toolRef.Name},
		Spec: v1alpha3.WebhookApplierSpec{
			KubeProviderRef: meta.NamespacedObjectReference{Name: "local"},
			URL:             srv.URL + "/appliers/web",
			Auth: v1alpha3.WebhookApplierAuth{HMAC: v1alpha3.WebhookApplierHMAC{
				SecretRef: meta.LocalObjectReference{Name: "signing"},
			}},
			WritesAs: []string{"system:serviceaccount:tools:deployer"},
		},
	}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(claim)
	if secretData != nil {
		builder = builder.WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: toolRef.Namespace, Name: "signing"}, Data: secretData,
		})
	}
	return NewWebhook(builder.Build()), tool
}

func signingKey() map[string][]byte {
	return map[string][]byte{v1alpha3.WebhookApplierHMACKey: []byte(toolKey)}
}

func want() Binding { return Binding{RepositoryURL: toolRepo, Branch: toolBranch} }

// The describe answer is what the claim publishes: the binding, the folder, who the tool writes as,
// and a Kustomization the dependency graph can draw for the folder.
func TestWebhook_ValidatePublishesWhatTheToolAnswersItApplies(t *testing.T) {
	w, _ := newToolFixture(t, signingKey())
	verdict := w.Validate(context.Background(), toolRef)
	require.True(t, verdict.OK, verdict.Message)
	require.NotNil(t, verdict.Source)
	assert.Equal(t, toolRepo, verdict.Source.URL)
	assert.Equal(t, toolBranch, verdict.Source.Revision)
	assert.Equal(t, "apps/web", verdict.Source.Path)
	assert.Equal(t, []string{"system:serviceaccount:tools:deployer"}, verdict.Source.Writers.Users)
	assert.True(t, verdict.Source.Writers.Known())

	declared := &unstructured.Unstructured{}
	require.NoError(t, json.Unmarshal([]byte(verdict.Source.Declaration), &declared.Object))
	assert.Equal(t, v1alpha3.ApplierKindKustomization, declared.GetKind())
	assert.Equal(t, toolRef.Name, declared.GetName())
	path, _, _ := unstructured.NestedString(declared.Object, "spec", "path")
	assert.Equal(t, "apps/web", path)
}

func TestWebhook_ValidateRefusesWhatItCannotUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret map[string][]byte
		tool   func(s *stubTool)
		reason string
	}{
		{name: "no signing Secret", reason: ReasonSigningKeyNotFound},
		{name: "a Secret without the token key", secret: map[string][]byte{"other": []byte("x")},
			reason: ReasonSigningKeyNotFound},
		{name: "a signing key the tool does not share", secret: map[string][]byte{
			v1alpha3.WebhookApplierHMACKey: []byte("another key"),
		}, reason: ReasonDescribeRefused},
		{name: "a tool that does not describe", secret: signingKey(), reason: ReasonDescribeRefused,
			tool: func(s *stubTool) { s.describeStatus = http.StatusNotFound }},
		{name: "another protocol", secret: signingKey(), reason: ReasonProtocolNotSupported,
			tool: func(s *stubTool) { s.describe.Protocol = 2 }},
		{name: "no branch named", secret: signingKey(), reason: ReasonUnsupportedSource,
			tool: func(s *stubTool) { s.describe.Branch = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, tool := newToolFixture(t, tc.secret)
			if tc.tool != nil {
				tool.set(tc.tool)
			}
			verdict := w.Validate(context.Background(), toolRef)
			assert.False(t, verdict.OK)
			assert.Equal(t, tc.reason, verdict.Reason, verdict.Message)
			assert.NoError(t, verdict.Err, "a refusal is an answer, not a failed check")
		})
	}
}

// The operation is recorded before the request leaves, and the request names the commit, the reason
// and the token, signed.
func TestWebhook_RequestRecordsThenSendsASignedRequest(t *testing.T) {
	w, tool := newToolFixture(t, signingKey())
	var recorded bool
	tool.set(func(s *stubTool) {
		s.onApply = func() { assert.True(t, recorded, "recorded before the request reached the tool") }
	})
	started, err := w.Request(context.Background(), toolRef, Ask{
		Want: want(), Commit: "c0ffee1", Reason: v1alpha3.ApplyReasonForeignCommit, Token: "tok-1",
		Record: func(context.Context) error { recorded = true; return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeAsked, started.Outcome)
	require.NoError(t, started.Unconfirmed)
	require.Len(t, tool.applied, 1)
	req := tool.applied[0]
	assert.Equal(t, protocol.Version, req.Protocol)
	assert.Equal(t, "tok-1", req.ID)
	assert.Equal(t, "c0ffee1", req.Commit)
	assert.Equal(t, string(v1alpha3.ApplyReasonForeignCommit), req.Reason)
	assert.Equal(t, protocol.ModeApply, req.Mode)
	assert.Len(t, req.ExpectKey, protocol.KeyBytes)
}

func TestWebhook_RequestRefusesAToolThatAppliesAnotherBranch(t *testing.T) {
	w, tool := newToolFixture(t, signingKey())
	tool.set(func(s *stubTool) { s.describe.Branch = "release" })
	_, err := w.Request(context.Background(), toolRef, Ask{Want: want(), Commit: "c1", Token: "t"})
	require.Error(t, err)
	assert.True(t, isPermanent(err), "a binding no retry changes")
	assert.Empty(t, tool.applied)
}

func TestWebhook_RequestAsksNothingOnceTheDecisionNoLongerHolds(t *testing.T) {
	w, tool := newToolFixture(t, signingKey())
	_, err := w.Request(context.Background(), toolRef, Ask{
		Want: want(), Commit: "c1", Token: "t", Current: func() bool { return false },
	})
	require.ErrorIs(t, err, errStale)
	assert.Empty(t, tool.applied)
}

// A refusal no retry changes is permanent; a busy tool, a rate limit and a failure of its own are
// tried again; an answer that never comes leaves the request unconfirmed, to be followed.
func TestWebhook_RequestTellsARefusalFromABusyToolFromALostAnswer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tool        func(s *stubTool)
		permanent   bool
		unconfirmed bool
	}{
		{name: "forbidden", tool: func(s *stubTool) { s.applyStatus = http.StatusForbidden }, permanent: true},
		{name: "busy", tool: func(s *stubTool) { s.applyStatus = http.StatusConflict }},
		{name: "rate limited", tool: func(s *stubTool) { s.applyStatus = http.StatusTooManyRequests }},
		{name: "its own failure", tool: func(s *stubTool) { s.applyStatus = http.StatusInternalServerError }},
		{name: "no answer", tool: func(s *stubTool) { s.dropApply = true }, unconfirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, tool := newToolFixture(t, signingKey())
			tool.set(tc.tool)
			started, err := w.Request(context.Background(), toolRef, Ask{Want: want(), Commit: "c1", Token: "t"})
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

// Progress follows the operation the tool names in its describe answer, when it is the request's.
func TestWebhook_ProgressFollowsTheOperationTheToolNames(t *testing.T) {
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
		{name: "a tool that tracks nothing is done once it accepted", started: asked, want: git.ApplySucceeded},
		{name: "a tool that tracks nothing, asked with no answer, is asked again", started: unconfirmed,
			want: git.ApplyFailed},
		{name: "a recovered request to a tool that tracks nothing is asked again", started: recovered,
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
		{name: "an earlier operation, asked with no answer: never reached the tool", started: unconfirmed,
			want: git.ApplyFailed, op: &protocol.Operation{ID: "tok-0", Commit: "c0", Phase: protocol.PhaseSucceeded}},
		{name: "another operation running, asked with no answer: wait", started: unconfirmed,
			want: git.ApplyRequested, op: &protocol.Operation{ID: "tok-0", Commit: "c0", Phase: protocol.PhaseRunning}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, tool := newToolFixture(t, signingKey())
			tool.set(func(s *stubTool) { s.describe.Operation = tc.op })
			progress, err := w.Progress(context.Background(), toolRef, &tc.started)
			require.NoError(t, err)
			assert.Equal(t, tc.want, progress.Outcome, progress.Message)
			if tc.want == git.ApplySucceeded && tc.op != nil {
				assert.Equal(t, "c1", progress.AppliedRevision)
			}
		})
	}
}
