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

// The webhook applier (docs/future/direct-applier-plan.md, step 1): a tool asked over HTTP with the
// protocol of internal/directapply/protocol, ask-only. GitOps Reverser asks it what it applies (GET
// {url}, describe), and asks it for an apply (POST {url}/apply). Both are signed the way a Flux
// generic-hmac Receiver checks a request. A tool that answers with a report is followed only as far
// as an ask-only one: its writes are told from edits by audit, as Flux's and Argo CD's are.
//
// The tool has no object GitOps Reverser reads: the WebhookApplier stands for it, so the client reads
// the WebhookApplier and its signing Secret from the control cluster, and nothing from the cluster the
// tool applies to.

// OutcomeAsked is a request the tool accepted.
const OutcomeAsked Outcome = "Asked"

// SignatureHeader carries a request's signature: "sha256=" and the hex HMAC-SHA256 of its body.
const SignatureHeader = "X-Signature"

// Configured reasons of a WebhookApplier.
const (
	// ReasonSigningKeyNotFound is a signing Secret that does not exist or holds no "token" key.
	ReasonSigningKeyNotFound = "SigningKeyNotFound"
	// ReasonDescribeRefused is a tool that does not answer what it applies: it refused the describe
	// call, or answered something else than the protocol's describe.
	ReasonDescribeRefused = "DescribeRefused"
	// ReasonProtocolNotSupported is a tool that speaks another version of the protocol.
	ReasonProtocolNotSupported = "ProtocolNotSupported"
)

// kindWebhookApplier names the claim in messages.
const kindWebhookApplier = v1alpha3.ApplierClaimKindWebhook

const (
	// maxDescribeBytes bounds a describe answer, and maxRefusalBytes what a refusal's message keeps.
	maxDescribeBytes = 1 << 20
	maxRefusalBytes  = 512
	// defaultCallTimeout bounds one call to the tool.
	defaultCallTimeout = 30 * time.Second
)

// Webhook asks tools behind WebhookAppliers. It reads each WebhookApplier and its Secret through
// reader, the control cluster, and calls the tool with HTTP.
type Webhook struct {
	reader client.Reader
	// HTTP sends the calls; its timeout bounds each one. Defaults to a client with a 30 second timeout.
	HTTP *http.Client
	// Now is the clock request ids are taken from.
	Now func() time.Time
}

var _ Client = (*Webhook)(nil)

// NewWebhook returns a Webhook that reads WebhookAppliers through reader.
func NewWebhook(reader client.Reader) *Webhook {
	return &Webhook{reader: reader, HTTP: &http.Client{Timeout: defaultCallTimeout}, Now: time.Now}
}

// tool is one WebhookApplier as a call needs it: where to send, and the key to sign with.
type tool struct {
	claim *v1alpha3.WebhookApplier
	key   []byte
}

// signingKeyError is a signing Secret that cannot be used.
type signingKeyError struct{ msg string }

func (e signingKeyError) Error() string { return e.msg }

// read reads the WebhookApplier ref names and its signing key.
func (w *Webhook) read(ctx context.Context, ref types.NamespacedName) (tool, error) {
	claim := &v1alpha3.WebhookApplier{}
	if err := w.reader.Get(ctx, ref, claim); err != nil {
		return tool{}, err
	}
	secret := &corev1.Secret{}
	name := types.NamespacedName{Namespace: ref.Namespace, Name: claim.Spec.Auth.HMAC.SecretRef.Name}
	if err := w.reader.Get(ctx, name, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return tool{}, signingKeyError{
				fmt.Sprintf("Secret %s named by spec.auth.hmac.secretRef was not found", name),
			}
		}
		return tool{}, err
	}
	key := secret.Data[v1alpha3.WebhookApplierHMACKey]
	if len(key) == 0 {
		return tool{}, signingKeyError{fmt.Sprintf("Secret %s holds no %q key", name, v1alpha3.WebhookApplierHMACKey)}
	}
	return tool{claim: claim, key: key}, nil
}

// Sign is the X-Signature value of body under key.
func Sign(key, body []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// describeError is a describe call the tool refused, or answered with something else than a describe.
type describeError struct {
	reason, msg string
}

func (e describeError) Error() string { return e.msg }

// describe asks the tool what it applies.
func (w *Webhook) describe(ctx context.Context, t tool) (protocol.Describe, error) {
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
			fmt.Sprintf("GET %s answered %s: the tool must answer what it applies", url, resp.Status)}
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

// Validate answers a WebhookApplier's Configured condition: its signing key can be read, and the
// tool answers what it applies.
func (w *Webhook) Validate(ctx context.Context, ref types.NamespacedName) Verdict {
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
			Message: fmt.Sprintf("could not ask %s %s what it applies: %v", kindWebhookApplier, ref, err)}
	}
	read := webhookSource(t.claim, d)
	mode := "ask-only"
	if d.Reports {
		mode = "reports its writes"
	}
	return Verdict{
		OK: true, Reason: ReasonSucceeded, Source: read,
		Message: fmt.Sprintf("the tool at %s applies %s of branch %q of %s (%s)",
			t.claim.Spec.URL, displayPath(d.Path), d.Branch, d.Repository, mode),
	}
}

// readVerdict is the verdict of a failed read of the WebhookApplier or its key, and whether it failed.
func readVerdict(ref types.NamespacedName, err error) (Verdict, bool) {
	var key signingKeyError
	switch {
	case err == nil:
		return Verdict{}, false
	case errors.As(err, &key):
		return Verdict{Reason: ReasonSigningKeyNotFound, Message: key.msg}, true
	case apierrors.IsNotFound(err):
		return Verdict{Reason: ReasonApplierNotFound,
			Message: fmt.Sprintf("%s %s not found", kindWebhookApplier, ref)}, true
	default:
		return Verdict{Reason: ReasonCheckFailed, Err: err,
			Message: fmt.Sprintf("could not read %s %s: %v", kindWebhookApplier, ref, err)}, true
	}
}

func displayPath(path string) string {
	if path == "" || path == "." || path == "/" {
		return "the root"
	}
	return "folder " + strings.Trim(path, "/")
}

// webhookSource is what a describe answer says the tool applies. The dependency graph is told it
// applies its folder as a Flux Kustomization would (a kustomization when the folder has one, every
// YAML file below it otherwise): Declaration draws one, named as the WebhookApplier.
func webhookSource(claim *v1alpha3.WebhookApplier, d protocol.Describe) *Source {
	source := &Source{
		URL: d.Repository, Revision: d.Branch, Path: d.Path,
		Declaration: webhookDeclaration(claim, d.Path),
		Writers:     git.ApplierWriters{Users: append([]string(nil), claim.Spec.WritesAs...)},
		Reports:     d.Reports, TracksOperations: d.Operation != nil,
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

// webhookDeclaration is the Flux Kustomization the dependency graph draws for a WebhookApplier that
// applies path (depgraph.DeclarationOf's form).
func webhookDeclaration(claim *v1alpha3.WebhookApplier, path string) string {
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

// Request asks the tool to apply ask.Commit, after asking it again what it applies.
func (w *Webhook) Request(ctx context.Context, ref types.NamespacedName, ask Ask) (Started, error) {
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
		// No answer: the tool may have taken the request. Its describe says, if it tracks it.
		started.Unconfirmed = err
		return started, nil
	case answered.permanent():
		return Started{}, permanentError{err}
	default:
		return Started{}, err
	}
}

// bound reads the WebhookApplier and asks its tool what it applies, and errs, permanently, when that is
// not want or cannot be used.
func (w *Webhook) bound(ctx context.Context, ref types.NamespacedName, want Binding) (tool, protocol.Describe,
	error) {
	t, err := w.read(ctx, ref)
	var key signingKeyError
	switch {
	case errors.As(err, &key):
		return tool{}, protocol.Describe{}, permanentError{err}
	case err != nil:
		return tool{}, protocol.Describe{}, err
	}
	d, err := w.describe(ctx, t)
	var refused describeError
	switch {
	case errors.As(err, &refused):
		return tool{}, protocol.Describe{}, permanentError{err}
	case err != nil:
		return tool{}, protocol.Describe{}, err
	}
	if !repourl.Same(d.Repository, want.RepositoryURL) || d.Branch != want.Branch {
		return tool{}, protocol.Describe{}, permanentError{fmt.Errorf(
			"the tool at %s applies branch %q of %s, not %s of %s",
			t.claim.Spec.URL, d.Branch, d.Repository, want.Branch, want.RepositoryURL)}
	}
	return t, d, nil
}

// answeredError is an apply request the tool answered with a refusal.
type answeredError struct {
	url    string
	status int
	text   string
}

func (e answeredError) Error() string {
	return fmt.Sprintf("POST %s answered %d %s", e.url, e.status, strings.TrimSpace(e.text))
}

// permanent reports a refusal no retry changes: the tool does not take this request as configured.
// A busy tool (409), a rate limit (429) and a failure of its own (5xx) are tried again.
func (e answeredError) permanent() bool {
	return e.status >= 400 && e.status < 500 && e.status != http.StatusConflict &&
		e.status != http.StatusTooManyRequests && e.status != http.StatusRequestTimeout
}

// post sends an apply request. Any 2xx is accepted; the body of a report stream is not read.
func (w *Webhook) post(ctx context.Context, t tool, body []byte) error {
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

// Progress reads how far the tool is with the apply, from its describe answer: the operation it
// names, when it is this request's. A tool that tracks no operation is done once it accepted the
// request; one whose request got no answer, or that this process did not send, is then asked again,
// since nothing says it ran.
func (w *Webhook) Progress(ctx context.Context, ref types.NamespacedName, s *Started) (Progress, error) {
	t, err := w.read(ctx, ref)
	if err != nil {
		return Progress{}, err
	}
	d, err := w.describe(ctx, t)
	if err != nil {
		return Progress{}, err
	}
	doubtful := s.Unconfirmed != nil || s.Recovered
	op := d.Operation
	switch {
	case op == nil && doubtful:
		return Progress{Outcome: git.ApplyFailed,
			Message: "the tool tracks no operation, and nothing says it took the request"}, nil
	case op == nil:
		return Progress{
			Outcome: git.ApplySucceeded,
			Message: "the tool accepted the request; it tracks no operation",
		}, nil
	case op.ID != s.Token && doubtful && op.Phase != protocol.PhaseRunning:
		return Progress{Outcome: git.ApplyFailed, Message: "the tool has no record of the request"}, nil
	case op.ID != s.Token:
		return Progress{Outcome: git.ApplyRequested}, nil
	}
	return operationProgress(*op), nil
}

// operationProgress is where the request stands, as the operation the tool names for it says.
func operationProgress(op protocol.Operation) Progress {
	switch op.Phase {
	case protocol.PhaseSucceeded:
		return Progress{Outcome: git.ApplySucceeded, AppliedRevision: op.Commit}
	case protocol.PhaseFailed, protocol.PhaseInterrupted:
		msg := op.Reason
		if msg == "" {
			msg = "the tool reports the apply " + strings.ToLower(string(op.Phase))
		}
		return Progress{Outcome: git.ApplyFailed, Message: msg}
	case protocol.PhaseRunning:
		return Progress{Outcome: git.ApplyRunning}
	default:
		return Progress{Outcome: git.ApplyRunning}
	}
}

func (w *Webhook) http() *http.Client {
	if w.HTTP != nil {
		return w.HTTP
	}
	return http.DefaultClient
}
