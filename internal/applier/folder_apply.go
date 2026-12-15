// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/judge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/repourl"
)

// The FolderApplier (docs/future/folder-apply-plan.md), asked over HTTP with the protocol of
// internal/folderapply/protocol. GitOps Reverser asks it what it applies (GET {url}, describe), and
// asks it for an apply (POST {url}/apply). Both present this process's ServiceAccount token, so both go
// to the one endpoint the installation names (FolderApplyAccess) and nowhere else: a FolderApplyClaim
// only says which FolderApplier to ask there, and a redirect is never followed. An apply is followed by
// the operation its describe names.
//
// The answer to an apply is its report: the (uid, resourceVersion) of each write it makes. When the
// branch worker asks with somewhere to send it (Ask.Reports), the report is read on a goroutine of its
// own, for as long as the run lasts, into the worker's judge, which tells the FolderApplier's writes
// from edits by it (internal/git/applier_reports.go). An object the report leaves undecided is read
// from the cluster the FolderApplier applies to, through Cluster.
//
// GitOps Reverser does not read the FolderApplier object: what it applies is what describe answers.

// OutcomeAsked is a request the FolderApplier accepted.
const OutcomeAsked Outcome = "Asked"

// Configured reasons of a FolderApplyClaim.
const (
	// ReasonFolderApplyNotInstalled is a FolderApplyClaim in a process that was not told where folder-apply
	// is served.
	ReasonFolderApplyNotInstalled = "FolderApplyNotInstalled"
	// ReasonTokenNotFound is a FolderApplyClaim in a process that has no token for the applier's audience
	// mounted.
	ReasonTokenNotFound = "TokenNotFound"
	// ReasonDescribeRefused is a FolderApplier that does not answer what it applies: it refused the
	// describe call, or answered something else than the protocol's describe.
	ReasonDescribeRefused = "DescribeRefused"
	// ReasonProtocolNotSupported is a FolderApplier that speaks another version of the protocol.
	ReasonProtocolNotSupported = "ProtocolNotSupported"
)

const (
	// maxDescribeBytes bounds a describe answer, and maxRefusalBytes what a refusal's message keeps.
	maxDescribeBytes = 1 << 20
	maxRefusalBytes  = 512
	// defaultCallTimeout bounds one call to the FolderApplier.
	defaultCallTimeout = 30 * time.Second
	defaultResumePoll  = 5 * time.Second
)

// FolderApply asks FolderAppliers, over HTTP, at the endpoint its access names.
type FolderApply struct {
	access FolderApplyAccess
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

// FolderApplyAccess is how this process reaches FolderAppliers: where the installation serves them, the
// client that sends the calls, which trusts the certificate the chart mints for the applier, and the
// token it presents.
type FolderApplyAccess struct {
	// URL is where folder-apply is served: scheme, host and port. Each FolderApplier is asked under it
	// (protocol.ApplierURL). Empty when folder-apply is not installed.
	URL string
	// HTTP sends the calls; its timeout bounds each one, except the reading of a report. Nil is a client
	// with a 30 second timeout and the system's roots.
	HTTP *http.Client
	// TokenFile holds the ServiceAccount token every call presents, read anew for each: the kubelet
	// renews it. Defaults to DefaultFolderApplyTokenFile.
	TokenFile string
}

// NewFolderApply returns a FolderApply that reaches FolderAppliers as access says.
func NewFolderApply(access FolderApplyAccess) *FolderApply {
	if access.HTTP == nil {
		access.HTTP = &http.Client{Timeout: defaultCallTimeout}
	}
	if access.TokenFile == "" {
		access.TokenFile = DefaultFolderApplyTokenFile
	}
	return &FolderApply{access: access, Now: time.Now}
}

// DefaultFolderApplyTokenFile is where the chart mounts the ServiceAccount token issued for the audience
// v1alpha3.FolderApplyTokenAudience.
const DefaultFolderApplyTokenFile = "/var/run/secrets/gitops-reverser/folder-apply/token" //nolint:gosec // a path, no credential

// refusedError is a FolderApplier that cannot be asked as configured, or refused to say what it applies:
// the reason of the claim's Configured condition. Nothing but a change of configuration clears it.
type refusedError struct {
	reason, msg string
}

func (e refusedError) Error() string { return e.msg }

// endpoint is the URL the FolderApplier ref is asked at. It errs when folder-apply is not installed, or there
// is no token to present.
func (w *FolderApply) endpoint(ref types.NamespacedName) (string, error) {
	if w.access.URL == "" {
		return "", refusedError{ReasonFolderApplyNotInstalled,
			"folder-apply is not installed with GitOps Reverser (--folder-apply-url; the chart's folderApply.enabled)"}
	}
	if _, err := w.token(); err != nil {
		return "", refusedError{ReasonTokenNotFound, fmt.Sprintf(
			"the ServiceAccount token for audience %q is not mounted at %s: %v",
			v1alpha3.FolderApplyTokenAudience, w.access.TokenFile, err)}
	}
	return protocol.ApplierURL(w.access.URL, ref.Namespace, ref.Name), nil
}

// token reads the ServiceAccount token every call presents.
func (w *FolderApply) token() (string, error) {
	raw, err := os.ReadFile(w.access.TokenFile)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("the file is empty")
	}
	return token, nil
}

// describe asks the FolderApplier ref names what it applies.
func (w *FolderApply) describe(ctx context.Context, ref types.NamespacedName) (string, protocol.Describe, error) {
	at, err := w.endpoint(ref)
	if err != nil {
		return "", protocol.Describe{}, err
	}
	d, err := w.describeAt(ctx, at)
	return at, d, err
}

func (w *FolderApply) describeAt(ctx context.Context, at string) (protocol.Describe, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at, nil)
	if err != nil {
		return protocol.Describe{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := w.client(w.access.HTTP.Timeout).Do(req)
	if err != nil {
		return protocol.Describe{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return protocol.Describe{}, refusedError{ReasonDescribeRefused,
			fmt.Sprintf("GET %s answered %s: the FolderApplier must answer what it applies", at, resp.Status)}
	}
	var d protocol.Describe
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDescribeBytes)).Decode(&d); err != nil {
		return protocol.Describe{}, refusedError{ReasonDescribeRefused,
			fmt.Sprintf("GET %s answered no describe: %v", at, err)}
	}
	if d.Protocol != protocol.Version {
		return protocol.Describe{}, refusedError{ReasonProtocolNotSupported,
			fmt.Sprintf("GET %s answered protocol %d; GitOps Reverser speaks %d", at, d.Protocol, protocol.Version)}
	}
	if d.Repository == "" || d.Branch == "" {
		return protocol.Describe{}, refusedError{ReasonUnsupportedSource,
			fmt.Sprintf("GET %s names no repository and branch it applies", at)}
	}
	return d, nil
}

// Validate answers a FolderApplyClaim's Configured condition: folder-apply is installed, its token can be
// read, and the FolderApplier ref names answers what it applies.
func (w *FolderApply) Validate(ctx context.Context, ref types.NamespacedName) Verdict {
	_, d, err := w.describe(ctx, ref)
	var refused refusedError
	switch {
	case errors.As(err, &refused):
		return Verdict{Reason: refused.reason, Message: refused.msg}
	case err != nil:
		return Verdict{Reason: ReasonCheckFailed, Err: err,
			Message: fmt.Sprintf("could not ask FolderApplier %s what it applies: %v", ref, err)}
	}
	return Verdict{
		OK: true, Reason: ReasonSucceeded, Source: folderApplySource(ref, d),
		Message: fmt.Sprintf("FolderApplier %s applies %s of branch %q of %s",
			ref, displayPath(d.Path), d.Branch, d.Repository),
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
// every YAML file below it otherwise): Declaration draws one, named as the FolderApplier.
func folderApplySource(ref types.NamespacedName, d protocol.Describe) *Source {
	source := &Source{
		URL: d.Repository, Revision: d.Branch, Path: d.Path,
		Declaration: folderApplyDeclaration(ref, d.Path),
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

// folderApplyDeclaration is the Flux Kustomization the dependency graph draws for a FolderApplier that
// applies path (depgraph.DeclarationOf's form).
func folderApplyDeclaration(ref types.NamespacedName, path string) string {
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": v1alpha3.ApplierKindKustomization,
		"metadata": map[string]any{"namespace": ref.Namespace, "name": ref.Name},
		"spec": map[string]any{
			"path": path, "prune": true,
			"sourceRef": map[string]any{"kind": "GitRepository", "name": ref.Name},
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
	at, d, err := w.bound(ctx, ref, ask.Want)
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
	if err := w.readyReports(ctx, at, ask.Reports); err != nil {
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
		return w.requestReported(ctx, at, ask, req, body, started)
	}
	return w.requestUnreported(ctx, at, body, started)
}

// requestUnreported sends an apply request whose report nobody reads: only its answer counts.
func (w *FolderApply) requestUnreported(
	ctx context.Context,
	at string,
	body []byte,
	started Started,
) (Started, error) {
	err := w.post(ctx, at, body)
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

// bound asks the FolderApplier ref names what it applies, and errs, permanently, when that is not want or
// cannot be used.
func (w *FolderApply) bound(ctx context.Context, ref types.NamespacedName, want Binding) (string, protocol.Describe,
	error) {
	at, d, err := w.describe(ctx, ref)
	var refused refusedError
	switch {
	case errors.As(err, &refused):
		return "", protocol.Describe{}, permanentError{err}
	case err != nil:
		return "", protocol.Describe{}, err
	}
	if !repourl.Same(d.Repository, want.RepositoryURL) || d.Branch != want.Branch {
		return "", protocol.Describe{}, permanentError{fmt.Errorf(
			"FolderApplier %s applies branch %q of %s, not %s of %s",
			ref, d.Branch, d.Repository, want.Branch, want.RepositoryURL)}
	}
	return at, d, nil
}

// readyReports points the judge's dispatcher at the FolderApplier, and follows a run whose report broke
// off to its end: it may still write, so no request goes until it has ended. Nothing for a request
// with no report.
func (w *FolderApply) readyReports(ctx context.Context, at string, reports *git.ApplyReports) error {
	if reports == nil {
		return nil
	}
	reports.Dispatcher.SetEndpoint(at, w.client(w.access.HTTP.Timeout))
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
		at, d, err := w.describe(ctx, ref)
		if err == nil {
			ask.Reports.Dispatcher.SetEndpoint(at, w.client(w.access.HTTP.Timeout))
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
func (w *FolderApply) requestReported(ctx context.Context, at string, ask Ask, req protocol.Request, body []byte,
	started Started) (Started, error) {
	d := ask.Reports.Dispatcher
	follow := ask.Follow
	if follow == nil {
		follow = context.WithoutCancel(ctx)
	}
	url := at + "/apply"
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
	resp, err := w.client(0).Do(hreq)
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

// client is how every call to a FolderApplier is made: with the token presented, and following no redirect,
// which would carry the token and the request's files to whatever host the answer names. A redirect is an
// answer like any other that is not a success. A timeout of zero is for a report, which is read for as long
// as the run lasts, bounded by the request's context.
func (w *FolderApply) client(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport:     bearerTransport{token: w.token, next: w.access.HTTP.Transport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       timeout,
	}
}

// bearerTransport presents the ServiceAccount token on each request, read anew each time.
type bearerTransport struct {
	token func() (string, error)
	next  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	token, err := b.token()
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("read the ServiceAccount token: %w", err)
	}
	authorized := r.Clone(r.Context())
	authorized.Header.Set("Authorization", "Bearer "+token)
	next := b.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(authorized)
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
func (w *FolderApply) post(ctx context.Context, at string, body []byte) error {
	url := at + "/apply"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return answeredError{url: url, status: http.StatusBadRequest, text: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client(w.access.HTTP.Timeout).Do(req)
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
	_, d, err := w.describe(ctx, ref)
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
