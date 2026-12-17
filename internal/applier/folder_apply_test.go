// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

const (
	applierRepo   = "https://git.example.com/team-a/platform.git"
	applierBranch = "main"
	// applierToken is the ServiceAccount token the stub takes.
	applierToken = "operator-token"
)

// applierRef is the FolderApplier the stub serves.
var applierRef = types.NamespacedName{Namespace: "team-a", Name: "web"}

// stubApplier is the FolderApplier applierRef names, as a test scripts it. It refuses every call
// that does not present applierToken, as the applier refuses a token the API server does not know.
type stubApplier struct {
	t        *testing.T
	mu       sync.Mutex
	describe protocol.Describe
	// describeStatus, when set, answers describe with that status instead.
	describeStatus int
	// applyStatus, when set, refuses an apply with that status.
	applyStatus int
	// dropApply loses the apply's answer: the connection closes with nothing said.
	dropApply bool
	applied   []protocol.Request
	// onApply runs before an apply is answered.
	onApply func()
	// answer, when set, is the answer to an apply; cut breaks the connection off before it.
	answer *protocol.Run
	cut    bool
	// run, when set, answers GET runs/{its id}.
	run *protocol.Run
}

func (s *stubApplier) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+applierToken {
		http.NotFound(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/appliers/team-a/web":
		if s.describeStatus != 0 {
			http.Error(w, "no", s.describeStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(s.describe)
	case r.Method == http.MethodPost && r.URL.Path == "/appliers/team-a/web/apply":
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
	if r.Method != http.MethodGet || s.run == nil || r.URL.Path != "/appliers/team-a/web/runs/"+s.run.Operation.ID {
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(s.run)
}

// answerApply answers an apply: the status, and then the answer when one is set.
func (s *stubApplier) answerApply(w http.ResponseWriter) {
	if s.applyStatus != 0 {
		w.WriteHeader(s.applyStatus)
		return
	}
	w.WriteHeader(http.StatusOK)
	if s.answer != nil && !s.cut {
		_ = json.NewEncoder(w).Encode(s.answer)
	}
}

func (s *stubApplier) set(change func(s *stubApplier)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
}

// newApplierFixture serves a stub FolderApplier that applies applierRepo at applierBranch, and a FolderApply
// client that asks it, presenting applierToken.
func newApplierFixture(t *testing.T) (*FolderApply, *stubApplier) {
	t.Helper()
	return newApplierFixtureWithToken(t, applierToken)
}

// newApplierFixtureWithToken is newApplierFixture with token mounted instead; none when it is empty.
func newApplierFixtureWithToken(t *testing.T, token string) (*FolderApply, *stubApplier) {
	t.Helper()
	stub := &stubApplier{t: t, describe: protocol.Describe{
		Protocol: protocol.Version, Repository: applierRepo, Branch: applierBranch, Path: "apps/web",
	}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	return NewFolderApply(FolderApplyAccess{URL: srv.URL, TokenFile: mountToken(t, token)}), stub
}

// mountToken writes token as the kubelet mounts it and returns the file's path; an empty token leaves
// the file missing.
func mountToken(t *testing.T, token string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	if token != "" {
		require.NoError(t, os.WriteFile(file, []byte(token+"\n"), 0o600))
	}
	return file
}

// webFiles are what the worker read for the folder the stub applies: nothing to build.
func webFiles() *git.RequestFiles {
	return &git.RequestFiles{Path: "apps/web", Files: map[string][]byte{}}
}

func want() Binding { return Binding{RepositoryURL: applierRepo, Branch: applierBranch} }

// The describe answer is what the claim publishes: the binding, the folder, and a Kustomization the
// dependency graph can draw for the folder. It names nobody the applier writes as: its answers tell
// its writes from edits.
func TestFolderApply_ValidatePublishesWhatTheApplierAnswersItApplies(t *testing.T) {
	w, stub := newApplierFixture(t)
	assert.False(t, w.Validate(context.Background(), applierRef).Source.Prune)
	stub.set(func(s *stubApplier) { s.describe.Prune = true })
	verdict := w.Validate(context.Background(), applierRef)
	require.True(t, verdict.OK, verdict.Message)
	require.NotNil(t, verdict.Source)
	assert.Equal(t, applierRepo, verdict.Source.URL)
	assert.Equal(t, applierBranch, verdict.Source.Revision)
	assert.Equal(t, "apps/web", verdict.Source.Path)
	assert.Empty(t, verdict.Source.Writers.Users)

	declared := &unstructured.Unstructured{}
	require.NoError(t, json.Unmarshal([]byte(verdict.Source.Declaration), &declared.Object))
	assert.Equal(t, v1alpha3.ApplierKindKustomization, declared.GetKind())
	assert.Equal(t, applierRef.Name, declared.GetName())
	prune, _, _ := unstructured.NestedBool(declared.Object, "spec", "prune")
	assert.True(t, prune && verdict.Source.Prune)
	path, _, _ := unstructured.NestedString(declared.Object, "spec", "path")
	assert.Equal(t, "apps/web", path)
	_, set, _ := unstructured.NestedString(declared.Object, "spec", "targetNamespace")
	assert.False(t, set)

	stub.set(func(s *stubApplier) { s.describe.TargetNamespace, s.describe.Ignore = "shop", "/docs/" })
	declaration := w.Validate(context.Background(), applierRef).Source.Declaration
	assert.Equal(t, "/docs/", depgraph.DeclaredIgnore(declaration))
	assert.Contains(t, declaration, `"targetNamespace":"shop"`)
}

// Files read before the FolderApplier's spec.ignore changed are not sent: the claim reads it again first.
func TestFolderApply_RequestSendsNoFilesReadForAnotherFolderOrIgnore(t *testing.T) {
	w, stub := newApplierFixture(t)
	stub.set(func(s *stubApplier) { s.describe.Ignore = "/docs/" })
	for name, files := range map[string]git.RequestFiles{
		"another ignore": {Path: "apps/web"},
		"another folder": {Path: "apps/other", Ignore: "/docs/"},
	} {
		_, err := w.Request(
			context.Background(),
			applierRef,
			Ask{Want: want(), Commit: "c1", Token: "t", Files: &files},
		)
		require.Error(t, err, name)
		assert.False(t, isPermanent(err), "asked again once the claim read it")
	}
	assert.Empty(t, stub.applied)
	_, err := w.Request(context.Background(), applierRef, Ask{Want: want(), Commit: "c1", Token: "t",
		Files: &git.RequestFiles{Path: "apps/web", Ignore: "/docs/", Files: map[string][]byte{}}})
	require.NoError(t, err)
	assert.Len(t, stub.applied, 1)
}

func TestFolderApply_ValidateRefusesWhatItCannotUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		token  string
		stub   func(s *stubApplier)
		reason string
	}{
		{name: "no token mounted", reason: ReasonTokenNotFound},
		{name: "a token the applier refuses", token: "another token", reason: ReasonDescribeRefused},
		{name: "an applier that does not describe", token: applierToken, reason: ReasonDescribeRefused,
			stub: func(s *stubApplier) { s.describeStatus = http.StatusNotFound }},
		{name: "another protocol", token: applierToken, reason: ReasonProtocolNotSupported,
			stub: func(s *stubApplier) { s.describe.Protocol = protocol.Version - 1 }},
		{name: "no branch named", token: applierToken, reason: ReasonUnsupportedSource,
			stub: func(s *stubApplier) { s.describe.Branch = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, stub := newApplierFixtureWithToken(t, tc.token)
			if tc.stub != nil {
				stub.set(tc.stub)
			}
			verdict := w.Validate(context.Background(), applierRef)
			assert.False(t, verdict.OK)
			assert.Equal(t, tc.reason, verdict.Reason, verdict.Message)
			assert.NoError(t, verdict.Err, "a refusal is an answer, not a failed check")
		})
	}
}

// The operation is recorded before the request leaves, and the request names the commit, the reason
// and the token.
func TestFolderApply_RequestRecordsThenSendsASignedRequest(t *testing.T) {
	w, stub := newApplierFixture(t)
	var recorded bool
	stub.set(func(s *stubApplier) {
		s.onApply = func() { assert.True(t, recorded, "recorded before the request reached the applier") }
	})
	started, err := w.Request(context.Background(), applierRef, Ask{
		Want: want(), Commit: "c0ffee1", Reason: v1alpha3.ApplyReasonForeignCommit, Token: "tok-1", Files: webFiles(),
		Record: func(context.Context) error { recorded = true; return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeAsked, started.Outcome)
	require.NoError(t, started.Unconfirmed)
	require.Len(t, stub.applied, 1)
	req := stub.applied[0]
	assert.Equal(t, protocol.Version, req.Protocol)
	assert.Equal(t, "tok-1", req.ID)
	assert.Equal(t, "apps/web", req.Path)
	assert.Equal(t, "c0ffee1", req.Commit)
	assert.Equal(t, string(v1alpha3.ApplyReasonForeignCommit), req.Reason)
}

func TestFolderApply_RequestRefusesAnApplierThatAppliesAnotherBranch(t *testing.T) {
	w, stub := newApplierFixture(t)
	stub.set(func(s *stubApplier) { s.describe.Branch = "release" })
	_, err := w.Request(context.Background(), applierRef, Ask{Want: want(), Commit: "c1", Token: "t"})
	require.Error(t, err)
	assert.True(t, isPermanent(err), "a binding no retry changes")
	assert.Empty(t, stub.applied)
}

func TestFolderApply_RequestAsksNothingOnceTheDecisionNoLongerHolds(t *testing.T) {
	w, stub := newApplierFixture(t)
	_, err := w.Request(context.Background(), applierRef, Ask{
		Want: want(), Commit: "c1", Token: "t", Files: webFiles(), Current: func() bool { return false },
	})
	require.ErrorIs(t, err, errStale)
	assert.Empty(t, stub.applied)
}

// A refusal no retry changes is permanent; a busy applier, a rate limit and a failure of its own are
// tried again; an answer that never comes leaves the request unconfirmed, to be followed.
func TestFolderApply_RequestTellsARefusalFromABusyApplierFromALostAnswer(t *testing.T) {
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
			w, stub := newApplierFixture(t)
			stub.set(tc.stub)
			started, err := w.Request(context.Background(), applierRef,
				Ask{Want: want(), Commit: "c1", Token: "t", Files: webFiles()})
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

// progressOf reads the progress of a request until it has ended.
func progressOf(t *testing.T, w *FolderApply, started *Started) Progress {
	t.Helper()
	var progress Progress
	require.Eventually(t, func() bool {
		var err error
		progress, err = w.Progress(context.Background(), applierRef, started)
		require.NoError(t, err)
		return progress.Outcome.Ends()
	}, 5*time.Second, 5*time.Millisecond)
	return progress
}

// The answer says how the apply went, and what it wrote. One that breaks off, or never comes, is read from the run's
// record, which is the same.
func TestFolderApply_TheAnswerIsTheProgressAndSoIsTheRunsRecord(t *testing.T) {
	ended := func(phase protocol.Phase) *protocol.Run {
		return &protocol.Run{Operation: protocol.Operation{ID: "tok-1", Commit: "c1", Phase: phase},
			Written: []protocol.Write{{UID: "u1", Version: "11"}}, Deleted: []string{"u2"}}
	}
	failed := ended(protocol.PhaseFailed)
	failed.Cause, failed.Reason = protocol.CauseWriteRefused, "refused by the API server"
	wrote := git.AppliedWrites{Written: []protocol.Write{{UID: "u1", Version: "11"}}, Deleted: []string{"u2"}}
	for name, stub := range map[string]func(s *stubApplier, run *protocol.Run){
		"the answer":                        func(s *stubApplier, run *protocol.Run) { s.answer = run },
		"the record, the answer broke off":  func(s *stubApplier, run *protocol.Run) { s.cut, s.run = true, run },
		"the record, the request was lost":  func(s *stubApplier, run *protocol.Run) { s.dropApply, s.run = true, run },
		"the record of a run that goes on ": func(s *stubApplier, run *protocol.Run) { s.cut, s.run = true, goesOn(s, run) },
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				run  *protocol.Run
				want Progress
			}{
				{run: ended(protocol.PhaseSucceeded),
					want: Progress{Outcome: git.ApplySucceeded, AppliedRevision: "c1", Wrote: wrote}},
				{run: failed, want: Progress{Outcome: git.ApplyFailed, Message: "refused by the API server",
					Cause: "WriteRefused", Wrote: wrote}},
				{run: ended(protocol.PhaseInterrupted), want: Progress{Outcome: git.ApplyFailed,
					Message: "the FolderApplier reports the apply interrupted", Wrote: wrote}},
			} {
				w, applier := newApplierFixture(t)
				applier.set(func(s *stubApplier) { stub(s, tc.run) })
				started, err := w.Request(context.Background(), applierRef,
					Ask{Want: want(), Commit: "c1", Token: "tok-1", Files: webFiles()})
				require.NoError(t, err)
				assert.Equal(t, tc.want, progressOf(t, w, &started))
			}
		})
	}
}

// A push to a large folder has a long answer, also when it is read from the record after the connection broke. Cut off, the
// apply would never count as done.
func TestFolderApply_TheRecordOfALargeRunIsReadInFull(t *testing.T) {
	run := &protocol.Run{Operation: protocol.Operation{ID: "tok-1", Commit: "c1", Phase: protocol.PhaseSucceeded},
		Agreed: []protocol.Agreed{{UID: "u1", Version: "11",
			Content: json.RawMessage(`"` + strings.Repeat("a", protocol.MaxRequestBytes/2) + `"`)}}}
	w, stub := newApplierFixture(t)
	stub.set(func(s *stubApplier) { s.cut, s.run = true, run })
	started, err := w.Request(
		t.Context(),
		applierRef,
		Ask{Want: want(), Commit: "c1", Token: "tok-1", Files: webFiles()},
	)
	require.NoError(t, err)
	progress := progressOf(t, w, &started)
	assert.Equal(t, git.ApplySucceeded, progress.Outcome)
	require.Len(t, progress.Wrote.Agreed, 1)
	assert.Len(t, progress.Wrote.Agreed[0].Content, protocol.MaxRequestBytes/2+2)
}

// goesOn is run while it is running, which ends shortly after.
func goesOn(s *stubApplier, run *protocol.Run) *protocol.Run {
	running := &protocol.Run{
		Operation: protocol.Operation{ID: run.ID, Commit: run.Commit, Phase: protocol.PhaseRunning},
	}
	time.AfterFunc(50*time.Millisecond, func() { s.set(func(s *stubApplier) { s.run = run }) })
	return running
}

// An operation an earlier process asked for is read from its run's record. Without a record the request never reached
// the applier, or the applier lost it: it is asked again.
func TestFolderApply_ARequestOfAnEarlierProcessIsReadFromItsRecord(t *testing.T) {
	recovered := &Started{Outcome: OutcomeAsked, Token: "tok-1", Commit: "c1", Recovered: true}
	w, stub := newApplierFixture(t)
	assert.Equal(t, git.ApplyFailed, progressOf(t, w, recovered).Outcome)
	stub.set(func(s *stubApplier) {
		s.run = &protocol.Run{Operation: protocol.Operation{ID: "tok-1", Commit: "c1", Phase: protocol.PhaseSucceeded}}
	})
	assert.Equal(t, git.ApplySucceeded, progressOf(t, w, recovered).Outcome)
}

// While the answer is not in, the apply runs; an attempt the worker abandons stops reading it.
func TestFolderApply_AnAnswerNotInYetIsAnApplyThatRuns(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(protocol.Describe{
				Protocol: protocol.Version, Repository: applierRepo, Branch: applierBranch, Path: "apps/web",
			})
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	w := NewFolderApply(FolderApplyAccess{URL: srv.URL, TokenFile: mountToken(t, applierToken)})
	abandoned := make(chan struct{})
	started, err := w.Request(context.Background(), applierRef,
		Ask{Want: want(), Commit: "c1", Token: "tok-1", Files: webFiles(), Abandoned: abandoned})
	require.NoError(t, err)
	progress, err := w.Progress(context.Background(), applierRef, &started)
	require.NoError(t, err)
	assert.Equal(t, git.ApplyRunning, progress.Outcome)
	close(abandoned)
	select {
	case <-started.answered():
	case <-time.After(5 * time.Second):
		t.Fatal("an abandoned answer is still read")
	}
}

// What the worker says of a push goes to the applier as it is. Null is a request that does not say, and an empty object
// is a push that changed nothing.
func TestFolderApply_RequestSaysWhatThePushChanged(t *testing.T) {
	for name, before := range map[string]map[string][]byte{
		"a push": {"apps/web/a.yaml": []byte("old"), "apps/web/new.yaml": nil}, "nobody pushed": {}, "not said": nil,
	} {
		t.Run(name, func(t *testing.T) {
			w, stub := newApplierFixture(t)
			files := webFiles()
			files.Before = before
			files.Known = []json.RawMessage{[]byte(`{"kind":"ConfigMap"}`)}
			files.Reapply = []protocol.ObjectRef{{APIVersion: "v1", Kind: "ConfigMap", Name: "web"}}
			files.Unfinished = []protocol.Unfinished{{Known: files.Known[0], Wanted: files.Known[0]}}
			_, err := w.Request(context.Background(), applierRef,
				Ask{Want: want(), Commit: "c1", Token: "t", Files: files})
			require.NoError(t, err)
			require.Len(t, stub.applied, 1)
			assert.Equal(t, before, stub.applied[0].Before)
			assert.Equal(t, files.Known, stub.applied[0].Known)
			assert.Equal(t, files.Reapply, stub.applied[0].Reapply)
			assert.Equal(t, files.Unfinished, stub.applied[0].Unfinished)
		})
	}
}

// The files were read while the applier put its objects in another namespace: what they say of the push is then wrong.
func TestFolderApply_RequestSendsNoFilesReadForAnotherTargetNamespace(t *testing.T) {
	w, stub := newApplierFixture(t)
	stub.set(func(s *stubApplier) { s.describe.TargetNamespace = "shop" })
	_, err := w.Request(
		context.Background(),
		applierRef,
		Ask{Want: want(), Commit: "c1", Token: "t", Files: webFiles()},
	)
	require.ErrorContains(t, err, "spec.targetNamespace changed")
	assert.Empty(t, stub.applied)
}

// The applier would refuse it every time, so it is not sent. It ends as an apply that failed, which the claim shows.
func TestFolderApply_ARequestThatIsTooLargeIsNotSentAndSaysSoAsAFailedApply(t *testing.T) {
	large := webFiles()
	large.Known = []json.RawMessage{[]byte(`"` + strings.Repeat("a", protocol.MaxRequestBytes) + `"`)}
	for name, files := range map[string]*git.RequestFiles{
		"the request": large,
		"its files":   {Err: fmt.Errorf("%w: the files of the build hold more than 5 bytes", git.ErrRequestTooLarge)},
	} {
		t.Run(name, func(t *testing.T) {
			w, stub := newApplierFixture(t)
			recorded := false
			started, err := w.Request(context.Background(), applierRef, Ask{Want: want(), Commit: "c1", Token: "t",
				Files: files, Record: func(context.Context) error { recorded = true; return nil }})
			require.NoError(t, err)
			assert.True(t, recorded, "the claim shows only an operation it holds")
			progress := progressOf(t, w, &started)
			assert.Equal(t, git.ApplyFailed, progress.Outcome)
			assert.Equal(t, string(protocol.CauseTooLarge), progress.Cause)
			assert.Contains(t, progress.Message, "the folder is too large")
			assert.Contains(t, progress.Message, "Split the folder")
			assert.Empty(t, stub.applied)
		})
	}
}
