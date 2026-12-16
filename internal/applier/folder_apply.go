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
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/repourl"
)

// The FolderApplier (docs/future/folder-apply-plan.md), asked over HTTP with the protocol of
// internal/folderapply/protocol. GitOps Reverser asks it what it applies (GET {url}, describe), and
// asks it for an apply (POST {url}/apply). Both present this process's ServiceAccount token, so both go
// to the one endpoint the installation names (FolderApplyAccess) and nowhere else: a FolderApplyClaim
// only says which FolderApplier to ask there, and a redirect is never followed.
//
// An apply is answered once it has ended: how, and which versions it wrote. The answer is read on a
// goroutine of its own, for as long as the run lasts. When the connection breaks before it, or when an
// earlier process asked, the run's record (GET {url}/runs/{id}) is the same answer.
//
// GitOps Reverser does not read the FolderApplier object: what it applies is what describe answers.

const (
	// OutcomeAsked is a request the FolderApplier accepted.
	OutcomeAsked Outcome = "Asked"
	// OutcomeFolderMissing is a request that was not sent: the commit does not hold the folder. The apply has
	// failed with it, so the claim says which folder is missing from which commit.
	OutcomeFolderMissing Outcome = "FolderMissing"
)

// causeFolderMissing is the code of an apply that failed with OutcomeFolderMissing. It is none of the protocol's: the
// FolderApplier was not asked.
const causeFolderMissing = "FolderMissing"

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
	// maxRunBytes bounds a run's record, which lists what it wrote: more than an inventory can hold.
	maxRunBytes = 8 << 20
	// defaultCallTimeout bounds one call to the FolderApplier.
	defaultCallTimeout = 30 * time.Second
)

// FolderApply asks FolderAppliers, over HTTP, at the endpoint its access names.
type FolderApply struct {
	access FolderApplyAccess
	// Now is the clock request ids are taken from.
	Now func() time.Time
}

var _ Client = (*FolderApply)(nil)

// FolderApplyAccess is how this process reaches FolderAppliers: where the installation serves them, the
// client that sends the calls, which trusts the certificate the chart mints for the applier, and the
// token it presents.
type FolderApplyAccess struct {
	// URL is where folder-apply is served: scheme, host and port. Each FolderApplier is asked under it
	// (protocol.ApplierURL). Empty when folder-apply is not installed.
	URL string
	// HTTP sends the calls; its timeout bounds each one, except an apply's. Nil is a client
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
	var d protocol.Describe
	status, err := w.get(ctx, at, maxDescribeBytes, &d)
	switch {
	case status != 0 && status != http.StatusOK:
		return protocol.Describe{}, refusedError{ReasonDescribeRefused,
			fmt.Sprintf("GET %s answered %d: the FolderApplier must answer what it applies", at, status)}
	case status != 0 && err != nil:
		return protocol.Describe{}, refusedError{ReasonDescribeRefused,
			fmt.Sprintf("GET %s answered no describe: %v", at, err)}
	case err != nil:
		return protocol.Describe{}, err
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

// get reads the JSON a FolderApplier answers at url into v, up to limit bytes. It returns the answer's status, 0
// when there was none, and the error of an answer that is no such JSON.
func (w *FolderApply) get(ctx context.Context, url string, limit int64, v any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := w.client(w.access.HTTP.Timeout).Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(v)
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
		URL: d.Repository, Revision: d.Branch, Path: d.Path, Prune: d.Prune,
		Declaration: folderApplyDeclaration(ref, d),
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

// folderApplyDeclaration is the Flux Kustomization the dependency graph draws for a FolderApplier that applies
// what d says (depgraph.DeclarationOf's form). Flux has the files to leave out in another object, the
// GitRepository; here they are in the sourceRef, which tells the graph that this source is a FolderApplier's.
func folderApplyDeclaration(ref types.NamespacedName, d protocol.Describe) string {
	spec := map[string]any{
		"path": d.Path, "prune": d.Prune,
		"sourceRef": map[string]any{"kind": "GitRepository", "name": ref.Name, "ignore": d.Ignore},
	}
	if d.TargetNamespace != "" {
		spec["targetNamespace"] = d.TargetNamespace
	}
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": v1alpha3.ApplierKindKustomization,
		"metadata": map[string]any{"namespace": ref.Namespace, "name": ref.Name},
		"spec":     spec,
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
	req := protocol.Request{
		Protocol: protocol.Version, ID: ask.Token, Repository: d.Repository, Branch: d.Branch,
		Path: d.Path, Commit: ask.Commit, Reason: string(ask.Reason),
	}
	req.Files, err = requestFiles(ask.Files, d)
	missing := folderMissing(ask, err)
	if err != nil && missing == nil {
		return Started{}, err
	}
	body, err := json.Marshal(req)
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
	if missing != nil {
		return *missing, nil
	}
	return w.post(ctx, at+"/apply", ask, body)
}

// folderMissing is an apply that has failed, with nothing sent, when err says that the commit does not hold the folder:
// nil for any other.
func folderMissing(ask Ask, err error) *Started {
	var missing *git.FolderMissingError
	if !errors.As(err, &missing) {
		return nil
	}
	answered := &answer{done: make(chan struct{}), run: &protocol.Run{Operation: protocol.Operation{
		ID: ask.Token, Commit: ask.Commit, Phase: protocol.PhaseFailed, Cause: causeFolderMissing,
		Reason: missing.Error(),
	}}}
	close(answered.done)
	return &Started{Outcome: OutcomeFolderMissing, Token: ask.Token, Commit: ask.Commit, answer: answered}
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

// requestFiles are the files a request carries: those the worker read for the folder the FolderApplier
// answers it applies. Files read for another folder, or not read, send no request: the worker tries again, once
// the claim publishes the folder or the commit can be read. No files at all is an error too, and not a folder
// that holds none, whose objects would be deleted. A git.FolderMissingError says the commit holds no such folder.
func requestFiles(files *git.RequestFiles, d protocol.Describe) (map[string][]byte, error) {
	var missing *git.FolderMissingError
	switch {
	case files == nil:
		return nil, errNoFiles
	case files.Err != nil && !errors.As(files.Err, &missing):
		return nil, fmt.Errorf("read the files of the build: %w", files.Err)
	case strings.Trim(path.Clean("/"+d.Path), "/") != files.Path:
		return nil, fmt.Errorf("the FolderApplier applies %s, and the files were read for %s",
			displayPath(d.Path), displayPath(files.Path))
	case d.Ignore != files.Ignore:
		return nil, errors.New("the FolderApplier's spec.ignore changed since the files were read")
	case missing != nil:
		return nil, missing
	case files.Files == nil:
		return nil, errNoFiles
	}
	return files.Files, nil
}

// errNoFiles is a request for an apply whose files nobody read.
var errNoFiles = errors.New("the files of the build were not read")

// answer is the answer to an apply request, while it is read. done is closed once it was read, or broke off;
// run, written before, is nil for one that broke off.
type answer struct {
	done chan struct{}
	run  *protocol.Run
}

// post sends an apply request. The FolderApplier sends the answer's status when it starts the run, so a refusal
// is known here, and the answer itself once the run has ended: that is read on a goroutine of its own, under
// ask.Follow, until ask.Abandoned closes. ctx bounds only the wait for the status.
func (w *FolderApply) post(ctx context.Context, url string, ask Ask, body []byte) (Started, error) {
	follow := ask.Follow
	if follow == nil {
		follow = context.WithoutCancel(ctx)
	}
	follow, cancel := context.WithCancel(follow)
	req, err := http.NewRequestWithContext(follow, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		cancel()
		return Started{}, permanentError{err}
	}
	req.Header.Set("Content-Type", "application/json")
	started := Started{Outcome: OutcomeAsked, Token: ask.Token, Commit: ask.Commit}
	stop := context.AfterFunc(ctx, cancel)
	resp, err := w.client(0).Do(req)
	stop()
	if err != nil {
		// No answer: the FolderApplier may have taken the request. The run's record says.
		cancel()
		started.Unconfirmed = err
		return started, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer cancel()
		defer func() { _ = resp.Body.Close() }()
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBytes))
		refused := answeredError{url: url, status: resp.StatusCode, text: string(text)}
		if refused.permanent() {
			return Started{}, permanentError{refused}
		}
		return Started{}, refused
	}
	started.answer = &answer{done: make(chan struct{})}
	go func() {
		select {
		case <-ask.Abandoned:
			cancel()
		case <-follow.Done():
		}
	}()
	go started.answer.read(resp.Body, cancel)
	return started, nil
}

// read reads the answer to its end, and then calls done.
func (a *answer) read(body io.ReadCloser, done context.CancelFunc) {
	defer done()
	defer close(a.done)
	defer func() { _ = body.Close() }()
	var run protocol.Run
	if json.NewDecoder(body).Decode(&run) == nil {
		a.run = &run
	}
}

// client is how every call to a FolderApplier is made: with the token presented, and following no redirect,
// which would carry the token and the request's files to whatever host the answer names. A redirect is an
// answer like any other that is not a success. A timeout of zero is for an apply, which is answered once the
// run has ended, bounded by the request's context.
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

// Progress is how far the FolderApplier is with the apply: its answer, once it is there. One that broke off, or
// that this process did not ask for, is read from the run's record. Without a record there is no run: the request
// never reached the FolderApplier, or it has run another since, and it is asked again.
func (w *FolderApply) Progress(ctx context.Context, ref types.NamespacedName, s *Started) (Progress, error) {
	if s.answer != nil {
		select {
		case <-s.answer.done:
		default:
			return Progress{Outcome: git.ApplyRunning}, nil
		}
		if s.answer.run != nil {
			return runProgress(*s.answer.run), nil
		}
	}
	at, err := w.endpoint(ref)
	if err != nil {
		return Progress{}, err
	}
	var run protocol.Run
	status, err := w.get(ctx, at+"/runs/"+url.PathEscape(s.Token), maxRunBytes, &run)
	switch {
	case err != nil:
		return Progress{}, err
	case status == http.StatusNotFound:
		return Progress{Outcome: git.ApplyFailed, Message: "the FolderApplier has no record of the request"}, nil
	case status != http.StatusOK:
		return Progress{}, fmt.Errorf("the FolderApplier answered %d for the run's record", status)
	}
	return runProgress(run), nil
}

// runProgress is where the request stands, as its run says.
func runProgress(run protocol.Run) Progress {
	switch run.Phase {
	case protocol.PhaseSucceeded:
		return Progress{Outcome: git.ApplySucceeded, AppliedRevision: run.Commit, Wrote: wroteOf(run)}
	case protocol.PhaseFailed, protocol.PhaseInterrupted:
		msg := run.Reason
		if msg == "" {
			msg = "the FolderApplier reports the apply " + strings.ToLower(string(run.Phase))
		}
		return Progress{Outcome: git.ApplyFailed, Message: msg, Cause: string(run.Cause), Wrote: wroteOf(run)}
	case protocol.PhaseRunning:
	}
	return Progress{Outcome: git.ApplyRunning}
}

func wroteOf(run protocol.Run) git.AppliedWrites {
	return git.AppliedWrites{Written: run.Written, Deleted: run.Deleted}
}
