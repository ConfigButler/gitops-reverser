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
	"os"
	"path"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/judge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/repourl"
)

// The FolderApplier (docs/future/folder-apply-plan.md), asked over HTTP with the protocol of
// internal/folderapply/protocol. GitOps Reverser asks it what it applies (GET {url}, describe), and
// asks it for an apply (POST {url}/apply). Both are signed the way a Flux generic-hmac Receiver checks
// a request. An apply is followed by the operation its describe names.
//
// The answer to an apply is its report: the (uid, resourceVersion) of each write it makes. When the
// branch worker asks with somewhere to send it (Ask.Reports), the report is read on a goroutine of its
// own, for as long as the run lasts, into the worker's judge, which tells the FolderApplier's writes
// from edits by it (internal/git/applier_reports.go). An object the report leaves undecided is read
// from the cluster the FolderApplier applies to, through Cluster.
//
// The FolderApplier has no object GitOps Reverser reads: the FolderApplyClaim stands for it, so the client
// reads the FolderApplyClaim and its signing Secret from the control cluster.

// OutcomeAsked is a request the FolderApplier accepted.
const OutcomeAsked Outcome = "Asked"

// SignatureHeader carries a request's signature: "sha256=" and the hex HMAC-SHA256 of its body.
const SignatureHeader = "X-Signature"

// Configured reasons of a FolderApplyClaim.
const (
	// ReasonSigningKeyNotFound is a signing Secret that does not exist or holds no "token" key.
	ReasonSigningKeyNotFound = "SigningKeyNotFound"
	// ReasonTokenNotFound is a FolderApplyClaim with spec.auth.serviceAccountToken in a process that has no
	// token for the applier's audience mounted.
	ReasonTokenNotFound = "TokenNotFound"
	// ReasonDescribeRefused is a FolderApplier that does not answer what it applies: it refused the
	// describe call, or answered something else than the protocol's describe.
	ReasonDescribeRefused = "DescribeRefused"
	// ReasonProtocolNotSupported is a FolderApplier that speaks another version of the protocol.
	ReasonProtocolNotSupported = "ProtocolNotSupported"
)

// kindFolderApplyClaim names the claim in messages.
const kindFolderApplyClaim = v1alpha3.ApplierClaimKindFolderApply

const (
	// maxDescribeBytes bounds a describe answer, and maxRefusalBytes what a refusal's message keeps.
	maxDescribeBytes = 1 << 20
	maxRefusalBytes  = 512
	// defaultCallTimeout bounds one call to the FolderApplier.
	defaultCallTimeout = 30 * time.Second
	defaultResumePoll  = 5 * time.Second
)

// FolderApply asks the FolderAppliers of FolderApplyClaims. It reads each FolderApplyClaim and its Secret
// through reader, the control cluster, and calls the FolderApplier with HTTP.
type FolderApply struct {
	reader client.Reader
	// HTTP sends the calls; its timeout bounds each one. Defaults to a client with a 30 second timeout.
	HTTP *http.Client
	// TokenFile holds the ServiceAccount token a FolderApplyClaim with spec.auth.serviceAccountToken
	// presents, read for every call: the kubelet renews it. Defaults to DefaultFolderApplyTokenFile.
	TokenFile string
	// Now is the clock request ids are taken from.
	Now func() time.Time
	// Cluster reads the cluster the FolderApplier applies to, for the objects its report leaves
	// undecided. Nil leaves them held until a later apply decides them.
	Cluster dynamic.Interface
	// Mapper names the resource of an object no event the worker saw named it for, in that cluster.
	// Nil leaves such an object held.
	Mapper meta.RESTMapper
	// ResumePoll is how often Resume asks a FolderApplier that does not answer again. Defaults to
	// five seconds.
	ResumePoll time.Duration
}

var _ Client = (*FolderApply)(nil)

// NewFolderApply returns a FolderApply that reads FolderApplyClaims through reader.
func NewFolderApply(reader client.Reader) *FolderApply {
	return &FolderApply{reader: reader, HTTP: &http.Client{Timeout: defaultCallTimeout}, Now: time.Now}
}

// FolderApplyAccess is how this process reaches FolderAppliers: the client that sends the calls, which
// trusts the certificate the chart mints for the applier, and the token it presents.
type FolderApplyAccess struct {
	// HTTP sends the calls; nil is a client with a 30 second timeout and the system's roots.
	HTTP *http.Client
	// TokenFile is FolderApply.TokenFile.
	TokenFile string
}

// NewFolderApplyWith returns a FolderApply that reads FolderApplyClaims through reader and reaches their
// FolderAppliers as access says.
func NewFolderApplyWith(reader client.Reader, access FolderApplyAccess) *FolderApply {
	w := NewFolderApply(reader)
	if access.HTTP != nil {
		w.HTTP = access.HTTP
	}
	w.TokenFile = access.TokenFile
	return w
}

// DefaultFolderApplyTokenFile is where the chart mounts the ServiceAccount token issued for the audience
// v1alpha3.FolderApplyTokenAudience.
const DefaultFolderApplyTokenFile = "/var/run/secrets/gitops-reverser/folder-apply/token" //nolint:gosec // a path, no credential

// endpoint is one FolderApplyClaim as a call needs it: where to send, and how to prove the call: the key
// to sign with, or the file of the token to present.
type endpoint struct {
	claim     *v1alpha3.FolderApplyClaim
	key       []byte
	tokenFile string
}

// signingKeyError is a signing Secret, or a token, that cannot be used.
type signingKeyError struct{ msg, reason string }

func (e signingKeyError) Error() string { return e.msg }

// read reads the FolderApplyClaim ref names and its signing key, or checks that its token can be read.
func (w *FolderApply) read(ctx context.Context, ref types.NamespacedName) (endpoint, error) {
	claim := &v1alpha3.FolderApplyClaim{}
	if err := w.reader.Get(ctx, ref, claim); err != nil {
		return endpoint{}, err
	}
	if claim.Spec.Auth.HMAC == nil {
		t := endpoint{claim: claim, tokenFile: w.tokenFile()}
		if _, err := t.token(); err != nil {
			return endpoint{}, signingKeyError{reason: ReasonTokenNotFound, msg: fmt.Sprintf(
				"spec.auth.serviceAccountToken: the token for audience %q is not mounted at %s: %v",
				v1alpha3.FolderApplyTokenAudience, t.tokenFile, err)}
		}
		return t, nil
	}
	secret := &corev1.Secret{}
	name := types.NamespacedName{Namespace: ref.Namespace, Name: claim.Spec.Auth.HMAC.SecretRef.Name}
	if err := w.reader.Get(ctx, name, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return endpoint{}, signingKeyError{
				msg: fmt.Sprintf("Secret %s named by spec.auth.hmac.secretRef was not found", name),
			}
		}
		return endpoint{}, err
	}
	key := secret.Data[v1alpha3.FolderApplyClaimHMACKey]
	if len(key) == 0 {
		return endpoint{}, signingKeyError{
			msg: fmt.Sprintf("Secret %s holds no %q key", name, v1alpha3.FolderApplyClaimHMACKey),
		}
	}
	return endpoint{claim: claim, key: key}, nil
}

func (w *FolderApply) tokenFile() string {
	if w.TokenFile != "" {
		return w.TokenFile
	}
	return DefaultFolderApplyTokenFile
}

// token reads the ServiceAccount token the endpoint presents.
func (t endpoint) token() (string, error) {
	raw, err := os.ReadFile(t.tokenFile)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("the file is empty")
	}
	return token, nil
}

// Sign is the X-Signature value of body under key.
func Sign(key, body []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// describeError is a describe call the FolderApplier refused, or answered with something else than a describe.
type describeError struct {
	reason, msg string
}

func (e describeError) Error() string { return e.msg }

// describe asks the FolderApplier what it applies.
func (w *FolderApply) describe(ctx context.Context, t endpoint) (protocol.Describe, error) {
	url := strings.TrimRight(t.claim.Spec.URL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return protocol.Describe{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := w.authorized(t, w.http()).Do(req)
	if err != nil {
		return protocol.Describe{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return protocol.Describe{}, describeError{ReasonDescribeRefused,
			fmt.Sprintf("GET %s answered %s: the FolderApplier must answer what it applies", url, resp.Status)}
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

// Validate answers a FolderApplyClaim's Configured condition: its signing key can be read, and the
// FolderApplier answers what it applies.
func (w *FolderApply) Validate(ctx context.Context, ref types.NamespacedName) Verdict {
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
			Message: fmt.Sprintf("could not ask %s %s what it applies: %v", kindFolderApplyClaim, ref, err)}
	}
	return Verdict{
		OK: true, Reason: ReasonSucceeded, Source: folderApplySource(t.claim, d),
		Message: fmt.Sprintf("the FolderApplier at %s applies %s of branch %q of %s",
			t.claim.Spec.URL, displayPath(d.Path), d.Branch, d.Repository),
	}
}

// readVerdict is the verdict of a failed read of the FolderApplyClaim or its key, and whether it failed.
func readVerdict(ref types.NamespacedName, err error) (Verdict, bool) {
	var key signingKeyError
	switch {
	case err == nil:
		return Verdict{}, false
	case errors.As(err, &key):
		reason := key.reason
		if reason == "" {
			reason = ReasonSigningKeyNotFound
		}
		return Verdict{Reason: reason, Message: key.msg}, true
	case apierrors.IsNotFound(err):
		return Verdict{Reason: ReasonApplierNotFound,
			Message: fmt.Sprintf("%s %s not found", kindFolderApplyClaim, ref)}, true
	default:
		return Verdict{Reason: ReasonCheckFailed, Err: err,
			Message: fmt.Sprintf("could not read %s %s: %v", kindFolderApplyClaim, ref, err)}, true
	}
}

func displayPath(path string) string {
	if path == "" || path == "." || path == "/" {
		return "the root"
	}
	return "folder " + strings.Trim(path, "/")
}

// folderApplySource is what a describe answer says the FolderApplier applies. The dependency graph is
// told it applies its folder as a Flux Kustomization would (a kustomization when the folder has one,
// every YAML file below it otherwise): Declaration draws one, named as the FolderApplyClaim.
func folderApplySource(claim *v1alpha3.FolderApplyClaim, d protocol.Describe) *Source {
	source := &Source{
		URL: d.Repository, Revision: d.Branch, Path: d.Path,
		Declaration: folderApplyDeclaration(claim, d.Path),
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

// folderApplyDeclaration is the Flux Kustomization the dependency graph draws for a FolderApplyClaim that
// applies path (depgraph.DeclarationOf's form).
func folderApplyDeclaration(claim *v1alpha3.FolderApplyClaim, path string) string {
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

// Request asks the FolderApplier to apply ask.Commit, after asking it again what it applies.
func (w *FolderApply) Request(ctx context.Context, ref types.NamespacedName, ask Ask) (Started, error) {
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
	req := protocol.Request{
		Protocol: protocol.Version, ID: ask.Token, Repository: d.Repository, Branch: d.Branch,
		Commit: ask.Commit, Reason: string(ask.Reason), Mode: protocol.ModeApply, ExpectKey: key,
	}
	if req.Files, err = requestFiles(ask.Files, d); err != nil {
		return Started{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Started{}, err
	}
	if err := w.readyReports(ctx, t, ask.Reports); err != nil {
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
	if ask.Reports != nil {
		return w.requestReported(ctx, t, ask, req, body, started)
	}
	return w.requestUnreported(ctx, t, body, started)
}

// requestUnreported sends an apply request whose report nobody reads: only its answer counts.
func (w *FolderApply) requestUnreported(
	ctx context.Context,
	t endpoint,
	body []byte,
	started Started,
) (Started, error) {
	err := w.post(ctx, t, body)
	var answered answeredError
	switch {
	case err == nil:
		return started, nil
	case !errors.As(err, &answered):
		// No answer: the FolderApplier may have taken the request. Its describe says.
		started.Unconfirmed = err
		return started, nil
	case answered.permanent():
		return Started{}, permanentError{err}
	default:
		return Started{}, err
	}
}

// bound reads the FolderApplyClaim and asks its FolderApplier what it applies, and errs, permanently, when that
// is not want or cannot be used.
func (w *FolderApply) bound(ctx context.Context, ref types.NamespacedName, want Binding) (endpoint, protocol.Describe,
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
			"the FolderApplier at %s applies branch %q of %s, not %s of %s",
			t.claim.Spec.URL, d.Branch, d.Repository, want.Branch, want.RepositoryURL)}
	}
	return t, d, nil
}

// readyReports points the judge's dispatcher at the FolderApplier, and follows a run whose report broke
// off to its end: it may still write, so no request goes until it has ended. Nothing for a request
// with no report.
func (w *FolderApply) readyReports(ctx context.Context, t endpoint, reports *git.ApplyReports) error {
	if reports == nil {
		return nil
	}
	reports.Dispatcher.SetEndpoint(strings.TrimRight(t.claim.Spec.URL, "/"), w.authorized(t, w.http()))
	reports.Dispatcher.SetLive(w.live(reports))
	return reports.Dispatcher.Ready(ctx)
}

// live reads the objects of the cluster the FolderApplier applies to.
func (w *FolderApply) live(reports *git.ApplyReports) clusterLive {
	return clusterLive{cluster: w.Cluster, mapper: w.Mapper, resourceOf: reports.ResourceOf}
}

// Resume follows the report side of an apply an earlier process of the operator asked for and did
// not see end, whose judge's attempt the branch worker resumed (judge.Dispatcher.Resume) before any
// live event: it asks the FolderApplier what it applies, until it answers or ask.Abandoned closes,
// and then follows the run by describe and its record, on a goroutine of its own. The FolderApplyClaim's
// status.operation, which ask carries, is all this process knows of the request.
func (w *FolderApply) Resume(ref types.NamespacedName, ask Ask) {
	follow := ask.Follow
	if follow == nil {
		follow = context.Background()
	}
	go w.resume(follow, ref, ask)
}

func (w *FolderApply) resume(ctx context.Context, ref types.NamespacedName, ask Ask) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-ask.Abandoned:
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		t, d, err := w.described(ctx, ref)
		if err == nil {
			ask.Reports.Dispatcher.SetEndpoint(strings.TrimRight(t.claim.Spec.URL, "/"), w.authorized(t, w.http()))
			ask.Reports.Dispatcher.SetLive(w.live(ask.Reports))
			// Without the files a plan of the run's commit cannot be made: an object it would decide
			// stays held, never mirrored.
			files, _ := requestFiles(ask.Files, d)
			_, _ = ask.Reports.Dispatcher.FollowResumed(ctx, protocol.Request{
				Protocol: protocol.Version, ID: ask.Token, Repository: d.Repository, Branch: d.Branch,
				Commit: ask.Commit, Reason: string(ask.Reason), Mode: protocol.ModeApply, Files: files,
			})
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(w.resumePoll()):
		}
	}
}

// requestFiles are the files a request carries: those the worker read for the folder the FolderApplier
// answers it applies, none when it read none. Files read for another folder, or not read, send no
// request: the worker tries again, once the claim publishes the folder or the commit can be read.
func requestFiles(files *git.RequestFiles, d protocol.Describe) (map[string][]byte, error) {
	switch {
	case files == nil:
		return map[string][]byte{}, nil
	case files.Err != nil:
		return nil, fmt.Errorf("read the files of the build: %w", files.Err)
	case strings.Trim(path.Clean("/"+d.Path), "/") != files.Path:
		return nil, fmt.Errorf("the FolderApplier applies %s, and the files were read for %s",
			displayPath(d.Path), displayPath(files.Path))
	}
	return files.Files, nil
}

// described reads the FolderApplyClaim ref names and asks its FolderApplier what it applies.
func (w *FolderApply) described(ctx context.Context, ref types.NamespacedName) (endpoint, protocol.Describe, error) {
	t, err := w.read(ctx, ref)
	if err != nil {
		return endpoint{}, protocol.Describe{}, err
	}
	d, err := w.describe(ctx, t)
	return t, d, err
}

func (w *FolderApply) resumePoll() time.Duration {
	if w.ResumePoll > 0 {
		return w.ResumePoll
	}
	return defaultResumePoll
}

// requestReported sends an apply request whose report the branch worker reads: the judge's attempt
// begins just before it is sent, and the report is read into it on a goroutine of its own, for as long
// as the run lasts, under ask.Follow. Only the wait for the answer's headers is bounded by ctx, the
// attempt's.
func (w *FolderApply) requestReported(ctx context.Context, t endpoint, ask Ask, req protocol.Request, body []byte,
	started Started) (Started, error) {
	d := ask.Reports.Dispatcher
	follow := ask.Follow
	if follow == nil {
		follow = context.WithoutCancel(ctx)
	}
	url := strings.TrimRight(t.claim.Spec.URL, "/") + "/apply"
	sendCtx, cancelSend := context.WithCancel(follow)
	hreq, err := http.NewRequestWithContext(sendCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		cancelSend()
		return Started{}, permanentError{err}
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", protocol.ContentType)
	stop := context.AfterFunc(ctx, cancelSend)
	d.Begin(req, nil)
	resp, err := w.authorized(t, &http.Client{Transport: w.http().Transport}).Do(hreq)
	stop()
	if err == nil && (resp.StatusCode < 200 || resp.StatusCode > 299) {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBytes))
		_ = resp.Body.Close()
		cancelSend()
		d.Refused(context.WithoutCancel(ctx))
		refused := answeredError{url: url, status: resp.StatusCode, text: string(text)}
		if refused.permanent() {
			return Started{}, permanentError{refused}
		}
		return Started{}, refused
	}
	if err != nil {
		// No answer: the FolderApplier may have taken the request. Its describe says.
		started.Unconfirmed = err
	}
	go followReport(follow, cancelSend, ask.Abandoned, d, req, resp, err)
	return started, nil
}

// followReport reads the report of one run into the judge to the run's end, and stops early when the
// worker abandons the attempt. done ends the request's own context once it is read.
func followReport(ctx context.Context, done context.CancelFunc, abandoned <-chan struct{}, d *judge.Dispatcher,
	req protocol.Request, resp *http.Response, sendErr error) {
	defer done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-abandoned:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, _ = d.Follow(ctx, req, resp, sendErr)
}

// authorized is a client that proves every call it sends as the endpoint says, signed or with its
// token, on top of base's transport and timeout. A report is read with a base with no timeout: for as
// long as the run lasts, bounded by the request's context.
func (w *FolderApply) authorized(t endpoint, base *http.Client) *http.Client {
	var rt http.RoundTripper = signingTransport{key: t.key, next: base.Transport}
	if t.key == nil {
		rt = bearerTransport{endpoint: t, next: base.Transport}
	}
	return &http.Client{Transport: rt, Timeout: base.Timeout}
}

// bearerTransport presents the endpoint's ServiceAccount token on each request, read anew each time.
type bearerTransport struct {
	endpoint endpoint
	next     http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	token, err := b.endpoint.token()
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("read the token at %s: %w", b.endpoint.tokenFile, err)
	}
	authorized := r.Clone(r.Context())
	authorized.Header.Set("Authorization", "Bearer "+token)
	next := b.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(authorized)
}

// signingTransport signs each request it sends over its body.
type signingTransport struct {
	key  []byte
	next http.RoundTripper
}

func (s signingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		read, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		body = read
	}
	signed := r.Clone(r.Context())
	signed.Body = io.NopCloser(bytes.NewReader(body))
	signed.ContentLength = int64(len(body))
	signed.Header.Set(SignatureHeader, Sign(s.key, body))
	next := s.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(signed)
}

// clusterLive reads objects of the cluster the FolderApplier applies to, naming each object's resource
// from the events the worker has seen of it, or else by the cluster's discovery.
type clusterLive struct {
	cluster    dynamic.Interface
	mapper     meta.RESTMapper
	resourceOf func(ref protocol.ObjectRef) (schema.GroupVersionResource, bool)
}

// resource names ref's resource: as an event of it named it, or as the cluster serves its kind.
func (l clusterLive) resource(ref protocol.ObjectRef) (schema.GroupVersionResource, error) {
	if l.resourceOf != nil {
		if gvr, ok := l.resourceOf(ref); ok {
			return gvr, nil
		}
	}
	if l.mapper == nil {
		return schema.GroupVersionResource{}, fmt.Errorf("%s: no event named its resource", ref)
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil {
		return schema.GroupVersionResource{}, err
	}
	mapping, err := l.mapper.RESTMapping(gv.WithKind(ref.Kind).GroupKind(), gv.Version)
	if err != nil {
		return schema.GroupVersionResource{}, fmt.Errorf("%s: %w", ref, err)
	}
	return mapping.Resource, nil
}

func (l clusterLive) LiveVersion(ctx context.Context, ref protocol.ObjectRef) (string, bool, error) {
	if l.cluster == nil {
		return "", false, errors.New("no client of the cluster the FolderApplier applies to")
	}
	gvr, err := l.resource(ref)
	if err != nil {
		return "", false, err
	}
	live, err := l.cluster.Resource(gvr).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	switch {
	case err == nil:
		return live.GetResourceVersion(), true, nil
	case apierrors.IsNotFound(err):
		return "", false, nil
	default:
		return "", false, err
	}
}

// answeredError is an apply request the FolderApplier answered with a refusal.
type answeredError struct {
	url    string
	status int
	text   string
}

func (e answeredError) Error() string {
	return fmt.Sprintf("POST %s answered %d %s", e.url, e.status, strings.TrimSpace(e.text))
}

// permanent reports a refusal no retry changes: the FolderApplier does not take this request as
// configured. A busy applier (409), a rate limit (429) and a failure of its own (5xx) are tried again.
func (e answeredError) permanent() bool {
	return e.status >= 400 && e.status < 500 && e.status != http.StatusConflict &&
		e.status != http.StatusTooManyRequests && e.status != http.StatusRequestTimeout
}

// post sends an apply request. Any 2xx is accepted; the body of a report stream is not read.
func (w *FolderApply) post(ctx context.Context, t endpoint, body []byte) error {
	url := strings.TrimRight(t.claim.Spec.URL, "/") + "/apply"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return answeredError{url: url, status: http.StatusBadRequest, text: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.authorized(t, w.http()).Do(req)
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

// Progress reads how far the FolderApplier is with the apply, from the operation its describe
// answer names: the apply is done once that operation is the request's and has ended. An absent
// operation, or another one, is no run of the request yet. A request whose answer was lost, or that
// this process did not send, never reached the FolderApplier when its describe names no running
// operation and none of the request's: it is then asked again.
func (w *FolderApply) Progress(ctx context.Context, ref types.NamespacedName, s *Started) (Progress, error) {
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
		return Progress{Outcome: git.ApplyFailed, Message: "the FolderApplier has no record of the request"}, nil
	}
	return Progress{Outcome: git.ApplyRequested}, nil
}

// operationProgress is where the request stands, as the operation the FolderApplier names for it says.
func operationProgress(op protocol.Operation) Progress {
	switch op.Phase {
	case protocol.PhaseSucceeded:
		return Progress{Outcome: git.ApplySucceeded, AppliedRevision: op.Commit}
	case protocol.PhaseFailed, protocol.PhaseInterrupted:
		msg := op.Reason
		if msg == "" {
			msg = "the FolderApplier reports the apply " + strings.ToLower(string(op.Phase))
		}
		return Progress{Outcome: git.ApplyFailed, Message: msg}
	case protocol.PhaseRunning:
		return Progress{Outcome: git.ApplyRunning}
	default:
		return Progress{Outcome: git.ApplyRunning}
	}
}

func (w *FolderApply) http() *http.Client {
	if w.HTTP != nil {
		return w.HTTP
	}
	return http.DefaultClient
}
