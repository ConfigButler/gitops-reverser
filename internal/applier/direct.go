// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/repourl"
)

// The DirectApplier (docs/future/direct-applier-plan.md), asked over HTTP with the protocol of
// internal/directapply/protocol. GitOps Reverser asks it what it applies (GET {url}, describe), and
// asks it for an apply (POST {url}/apply). Both are signed the way a Flux generic-hmac Receiver checks
// a request. Its report is not read yet: its writes are told from edits by audit, as Flux's and Argo
// CD's are, and an apply is followed by the operation its describe names.
//
// The DirectApplier has no object GitOps Reverser reads: the DirectClaim stands for it, so the client
// reads the DirectClaim and its signing Secret from the control cluster, and nothing from the cluster
// the DirectApplier applies to.

// OutcomeAsked is a request the DirectApplier accepted.
const OutcomeAsked Outcome = "Asked"

// SignatureHeader carries a request's signature: "sha256=" and the hex HMAC-SHA256 of its body.
const SignatureHeader = "X-Signature"

// Configured reasons of a DirectClaim.
const (
	// ReasonSigningKeyNotFound is a signing Secret that does not exist or holds no "token" key.
	ReasonSigningKeyNotFound = "SigningKeyNotFound"
	// ReasonDescribeRefused is a DirectApplier that does not answer what it applies: it refused the
	// describe call, or answered something else than the protocol's describe.
	ReasonDescribeRefused = "DescribeRefused"
	// ReasonProtocolNotSupported is a DirectApplier that speaks another version of the protocol.
	ReasonProtocolNotSupported = "ProtocolNotSupported"
)

// kindDirectClaim names the claim in messages.
const kindDirectClaim = v1alpha3.ApplierClaimKindDirect

const (
	// maxDescribeBytes bounds a describe answer, and maxRefusalBytes what a refusal's message keeps.
	maxDescribeBytes = 1 << 20
	maxRefusalBytes  = 512
	// defaultCallTimeout bounds one call to the DirectApplier.
	defaultCallTimeout = 30 * time.Second
)

// Direct asks the DirectAppliers of DirectClaims. It reads each DirectClaim and its Secret through
// reader, the control cluster, and calls the DirectApplier with HTTP.
type Direct struct {
	reader client.Reader
	// HTTP sends the calls; its timeout bounds each one. Defaults to a client with a 30 second timeout.
	HTTP *http.Client
	// Now is the clock request ids are taken from.
	Now func() time.Time
}

var _ Client = (*Direct)(nil)

// NewDirect returns a Direct that reads DirectClaims through reader.
func NewDirect(reader client.Reader) *Direct {
	return &Direct{reader: reader, HTTP: &http.Client{Timeout: defaultCallTimeout}, Now: time.Now}
}

// endpoint is one DirectClaim as a call needs it: where to send, and the key to sign with.
type endpoint struct {
	claim *v1alpha3.DirectClaim
	key   []byte
}

// signingKeyError is a signing Secret that cannot be used.
type signingKeyError struct{ msg string }

func (e signingKeyError) Error() string { return e.msg }

// read reads the DirectClaim ref names and its signing key.
func (w *Direct) read(ctx context.Context, ref types.NamespacedName) (endpoint, error) {
	claim := &v1alpha3.DirectClaim{}
	if err := w.reader.Get(ctx, ref, claim); err != nil {
		return endpoint{}, err
	}
	secret := &corev1.Secret{}
	name := types.NamespacedName{Namespace: ref.Namespace, Name: claim.Spec.Auth.HMAC.SecretRef.Name}
	if err := w.reader.Get(ctx, name, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return endpoint{}, signingKeyError{
				fmt.Sprintf("Secret %s named by spec.auth.hmac.secretRef was not found", name),
			}
		}
		return endpoint{}, err
	}
	key := secret.Data[v1alpha3.DirectClaimHMACKey]
	if len(key) == 0 {
		return endpoint{}, signingKeyError{fmt.Sprintf("Secret %s holds no %q key", name, v1alpha3.DirectClaimHMACKey)}
	}
	return endpoint{claim: claim, key: key}, nil
}

// Sign is the X-Signature value of body under key.
func Sign(key, body []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// describeError is a describe call the DirectApplier refused, or answered with something else than a describe.
type describeError struct {
	reason, msg string
}

func (e describeError) Error() string { return e.msg }

// describe asks the DirectApplier what it applies.
func (w *Direct) describe(ctx context.Context, t endpoint) (protocol.Describe, error) {
	url := strings.TrimRight(t.claim.Spec.URL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return protocol.Describe{}, err
	}
	req.Header.Set(SignatureHeader, Sign(t.key, nil))
	req.Header.Set("Accept", "application/json")
	resp, err := w.http().Do(req)
	if err != nil {
		return protocol.Describe{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return protocol.Describe{}, describeError{ReasonDescribeRefused,
			fmt.Sprintf("GET %s answered %s: the DirectApplier must answer what it applies", url, resp.Status)}
	}
	var d protocol.Describe
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDescribeBytes)).Decode(&d); err != nil {
		return protocol.Describe{}, describeError{ReasonDescribeRefused,
			fmt.Sprintf("GET %s answered no describe: %v", url, err)}
	}
	if d.Protocol != protocol.Version {
		return protocol.Describe{}, describeError{ReasonProtocolNotSupported,
			fmt.Sprintf("GET %s answered protocol %d; GitOps Reverser speaks %d", url, d.Protocol, protocol.Version)}
	}
	if d.Repository == "" || d.Branch == "" {
		return protocol.Describe{}, describeError{ReasonUnsupportedSource,
			fmt.Sprintf("GET %s names no repository and branch it applies", url)}
	}
	return d, nil
}

// Validate answers a DirectClaim's Configured condition: its signing key can be read, and the
// DirectApplier answers what it applies.
func (w *Direct) Validate(ctx context.Context, ref types.NamespacedName) Verdict {
	t, err := w.read(ctx, ref)
	if verdict, failed := readVerdict(ref, err); failed {
		return verdict
	}
	d, err := w.describe(ctx, t)
	var refused describeError
	switch {
	case errors.As(err, &refused):
		return Verdict{Reason: refused.reason, Message: refused.msg}
	case err != nil:
		return Verdict{Reason: ReasonCheckFailed, Err: err,
			Message: fmt.Sprintf("could not ask %s %s what it applies: %v", kindDirectClaim, ref, err)}
	}
	return Verdict{
		OK: true, Reason: ReasonSucceeded, Source: directSource(t.claim, d),
		Message: fmt.Sprintf("the DirectApplier at %s applies %s of branch %q of %s",
			t.claim.Spec.URL, displayPath(d.Path), d.Branch, d.Repository),
	}
}

// readVerdict is the verdict of a failed read of the DirectClaim or its key, and whether it failed.
func readVerdict(ref types.NamespacedName, err error) (Verdict, bool) {
	var key signingKeyError
	switch {
	case err == nil:
		return Verdict{}, false
	case errors.As(err, &key):
		return Verdict{Reason: ReasonSigningKeyNotFound, Message: key.msg}, true
	case apierrors.IsNotFound(err):
		return Verdict{Reason: ReasonApplierNotFound,
			Message: fmt.Sprintf("%s %s not found", kindDirectClaim, ref)}, true
	default:
		return Verdict{Reason: ReasonCheckFailed, Err: err,
			Message: fmt.Sprintf("could not read %s %s: %v", kindDirectClaim, ref, err)}, true
	}
}

func displayPath(path string) string {
	if path == "" || path == "." || path == "/" {
		return "the root"
	}
	return "folder " + strings.Trim(path, "/")
}

// directSource is what a describe answer says the DirectApplier applies. The dependency graph is
// told it applies its folder as a Flux Kustomization would (a kustomization when the folder has one,
// every YAML file below it otherwise): Declaration draws one, named as the DirectClaim.
func directSource(claim *v1alpha3.DirectClaim, d protocol.Describe) *Source {
	source := &Source{
		URL: d.Repository, Revision: d.Branch, Path: d.Path,
		Declaration: directDeclaration(claim, d.Path),
		Writers:     git.ApplierWriters{Users: append([]string(nil), claim.Spec.WritesAs...)},
	}
	if op := d.Operation; op != nil && op.Commit != "" {
		switch op.Phase {
		case protocol.PhaseSucceeded:
			source.AppliedRevision = op.Commit
		case protocol.PhaseRunning, protocol.PhaseFailed, protocol.PhaseInterrupted:
			source.AttemptedRevision = op.Commit
		}
	}
	return source
}

// directDeclaration is the Flux Kustomization the dependency graph draws for a DirectClaim that
// applies path (depgraph.DeclarationOf's form).
func directDeclaration(claim *v1alpha3.DirectClaim, path string) string {
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": v1alpha3.ApplierKindKustomization,
		"metadata": map[string]any{"namespace": claim.Namespace, "name": claim.Name},
		"spec": map[string]any{
			"path": path, "prune": true,
			"sourceRef": map[string]any{"kind": "GitRepository", "name": claim.Name},
		},
	})
	if err != nil {
		return ""
	}
	return string(raw)
}

// Request asks the DirectApplier to apply ask.Commit, after asking it again what it applies.
func (w *Direct) Request(ctx context.Context, ref types.NamespacedName, ask Ask) (Started, error) {
	if ask.Commit == "" {
		return Started{}, permanentError{errors.New("no commit to apply: the remote does not carry the branch")}
	}
	t, d, err := w.bound(ctx, ref, ask.Want)
	if err != nil {
		return Started{}, err
	}
	key, err := protocol.NewKey()
	if err != nil {
		return Started{}, err
	}
	body, err := json.Marshal(protocol.Request{
		Protocol: protocol.Version, ID: ask.Token, Repository: d.Repository, Branch: d.Branch,
		Commit: ask.Commit, Reason: string(ask.Reason), Mode: protocol.ModeApply, ExpectKey: key,
	})
	if err != nil {
		return Started{}, err
	}
	if !ask.holds() {
		return Started{}, errStale
	}
	if err := ask.recordOnce()(ctx); err != nil {
		return Started{}, err
	}
	if !ask.holds() {
		return Started{}, errStale
	}
	started := Started{Outcome: OutcomeAsked, Token: ask.Token, Commit: ask.Commit}
	err = w.post(ctx, t, body)
	var answered answeredError
	switch {
	case err == nil:
		return started, nil
	case !errors.As(err, &answered):
		// No answer: the DirectApplier may have taken the request. Its describe says.
		started.Unconfirmed = err
		return started, nil
	case answered.permanent():
		return Started{}, permanentError{err}
	default:
		return Started{}, err
	}
}

// bound reads the DirectClaim and asks its DirectApplier what it applies, and errs, permanently, when that is
// not want or cannot be used.
func (w *Direct) bound(ctx context.Context, ref types.NamespacedName, want Binding) (endpoint, protocol.Describe,
	error) {
	t, err := w.read(ctx, ref)
	var key signingKeyError
	switch {
	case errors.As(err, &key):
		return endpoint{}, protocol.Describe{}, permanentError{err}
	case err != nil:
		return endpoint{}, protocol.Describe{}, err
	}
	d, err := w.describe(ctx, t)
	var refused describeError
	switch {
	case errors.As(err, &refused):
		return endpoint{}, protocol.Describe{}, permanentError{err}
	case err != nil:
		return endpoint{}, protocol.Describe{}, err
	}
	if !repourl.Same(d.Repository, want.RepositoryURL) || d.Branch != want.Branch {
		return endpoint{}, protocol.Describe{}, permanentError{fmt.Errorf(
			"the DirectApplier at %s applies branch %q of %s, not %s of %s",
			t.claim.Spec.URL, d.Branch, d.Repository, want.Branch, want.RepositoryURL)}
	}
	return t, d, nil
}

// answeredError is an apply request the DirectApplier answered with a refusal.
type answeredError struct {
	url    string
	status int
	text   string
}

func (e answeredError) Error() string {
	return fmt.Sprintf("POST %s answered %d %s", e.url, e.status, strings.TrimSpace(e.text))
}

// permanent reports a refusal no retry changes: the DirectApplier does not take this request as
// configured. A busy applier (409), a rate limit (429) and a failure of its own (5xx) are tried again.
func (e answeredError) permanent() bool {
	return e.status >= 400 && e.status < 500 && e.status != http.StatusConflict &&
		e.status != http.StatusTooManyRequests && e.status != http.StatusRequestTimeout
}

// post sends an apply request. Any 2xx is accepted; the body of a report stream is not read.
func (w *Direct) post(ctx context.Context, t endpoint, body []byte) error {
	url := strings.TrimRight(t.claim.Spec.URL, "/") + "/apply"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return answeredError{url: url, status: http.StatusBadRequest, text: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SignatureHeader, Sign(t.key, body))
	resp, err := w.http().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	text, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBytes))
	return answeredError{url: url, status: resp.StatusCode, text: string(text)}
}

// Progress reads how far the DirectApplier is with the apply, from the operation its describe
// answer names: the apply is done once that operation is the request's and has ended. An absent
// operation, or another one, is no run of the request yet. A request whose answer was lost, or that
// this process did not send, never reached the DirectApplier when its describe names no running
// operation and none of the request's: it is then asked again.
func (w *Direct) Progress(ctx context.Context, ref types.NamespacedName, s *Started) (Progress, error) {
	t, err := w.read(ctx, ref)
	if err != nil {
		return Progress{}, err
	}
	d, err := w.describe(ctx, t)
	if err != nil {
		return Progress{}, err
	}
	op := d.Operation
	if op != nil && op.ID == s.Token {
		return operationProgress(*op), nil
	}
	if (s.Unconfirmed != nil || s.Recovered) && (op == nil || op.Phase != protocol.PhaseRunning) {
		return Progress{Outcome: git.ApplyFailed, Message: "the DirectApplier has no record of the request"}, nil
	}
	return Progress{Outcome: git.ApplyRequested}, nil
}

// operationProgress is where the request stands, as the operation the DirectApplier names for it says.
func operationProgress(op protocol.Operation) Progress {
	switch op.Phase {
	case protocol.PhaseSucceeded:
		return Progress{Outcome: git.ApplySucceeded, AppliedRevision: op.Commit}
	case protocol.PhaseFailed, protocol.PhaseInterrupted:
		msg := op.Reason
		if msg == "" {
			msg = "the DirectApplier reports the apply " + strings.ToLower(string(op.Phase))
		}
		return Progress{Outcome: git.ApplyFailed, Message: msg}
	case protocol.PhaseRunning:
		return Progress{Outcome: git.ApplyRunning}
	default:
		return Progress{Outcome: git.ApplyRunning}
	}
}

func (w *Direct) http() *http.Client {
	if w.HTTP != nil {
		return w.HTTP
	}
	return http.DefaultClient
}
