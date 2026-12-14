//go:build mutationlab_e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/ConfigButler/gitops-reverser/internal/mutationlab"
)

// The two actors of the no-op ordering scenario: a person who edits the object, and an applier that
// server-side applies it as Git holds it.
const (
	noOpOrderPerson     = "bob@example.com"
	noOpOrderApplierSA  = "noop-applier"
	noOpOrderManager    = "lab-applier"
	noOpOrderObjectName = "cm-noop-order"
)

// TestNoOpApplyFinishesBeforeTheWriteThatMadeTheVersion measures whether the audit event of the request
// that made a version always comes before the audit event of a later request that changed nothing and
// was answered with that same version.
//
// It does not. The API server emits ResponseComplete when the handler returns, after the response body
// is written, so the audit order is the order requests finished, not the order they persisted. A person's
// write persists, and its response is still being sent; an applier's server-side apply that changes
// nothing reads the new version, is answered with it, and finishes first. Its audit event is delivered
// while the person's request is still open, and names the applier at the person's version.
//
// The person's response is held open with HTTP/2 flow control: the client advertises a zero stream
// window, so the server can send the response headers but no body, and the handler blocks writing it.
// That is a slow client, made exact. Nothing about the API server is changed or simulated.
//
// The laws are the evidence that a fact index cannot tell the maker of a version from a no-op by the
// order the facts arrive in (docs/architecture.md, assumption 4). Nothing is committed to the corpus:
// the object carries padding to fill a response chunk, and the claim is about order, which the
// invariants state.
func TestNoOpApplyFinishesBeforeTheWriteThatMadeTheVersion(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	s := h.newScenario(ctx, t, "noop-apply-order")
	h.allowConfigMapWrites(ctx, t, s.ns, "scenario-person",
		rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: noOpOrderPerson})
	applier := h.asServiceAccount(ctx, t, s.ns, noOpOrderApplierSA)
	applierUser := fmt.Sprintf("system:serviceaccount:%s:%s", labActorNamespace, noOpOrderApplierSA)

	// The applier creates the object, owning what Git holds. The padding makes every response body
	// larger than the 4 KiB the HTTP/2 server buffers before it writes, so a held response blocks the
	// handler rather than fit in its buffer.
	applyAsInGit := func() *metav1.ObjectMeta {
		cm := corev1apply.ConfigMap(noOpOrderObjectName, s.ns).
			WithLabels(map[string]string{scenarioLabel: s.id}).
			WithData(map[string]string{"owned": "from-git", "padding": strings.Repeat("p", 16<<10)})
		out, err := applier.CoreV1().ConfigMaps(s.ns).Apply(ctx, cm,
			metav1.ApplyOptions{FieldManager: noOpOrderManager, Force: true})
		if err != nil {
			t.Fatalf("server-side apply as the applier: %v", err)
		}
		return &out.ObjectMeta
	}
	applyAsInGit()
	h.quiesceAndClear(t, s.id, 2)

	// The person adds a key the applier does not own, so the applier's next apply changes nothing.
	cfg, err := restConfig()
	if err != nil {
		t.Fatalf("kube config: %v", err)
	}
	edit := startHeldPatch(t, cfg, s.ns, noOpOrderObjectName, `{"data":{"edit":"by-a-person"}}`, noOpOrderPerson)
	defer edit.close()

	madeRV := awaitPersistedEdit(ctx, t, h.kube, s.ns)
	if edit.finished() {
		t.Fatal("the person's request finished before the response was released; the hold did not hold")
	}

	noOp := applyAsInGit()
	if noOp.ResourceVersion != madeRV {
		t.Fatalf("the applier's apply was answered with resourceVersion %s, not the person's %s: it was not a no-op",
			noOp.ResourceVersion, madeRV)
	}

	// Law 1: the no-op's audit event is delivered while the request that made the version is still open.
	// The settle outlasts the API server's audit batch wait (1s), so a person's event emitted by now
	// would be here.
	before := h.drain(t, s.id, drainSpec{
		minCount: 1, settle: 3 * time.Second, timeout: 60 * time.Second,
		until: func(rs []mutationlab.Record) bool { return auditOfActor(t, rs, applierUser) != nil },
	})
	if r := auditOfActor(t, before, noOpOrderPerson); r != nil {
		t.Fatalf("the person's audit event arrived while the person's request was still open: %s", r.ID)
	}
	if edit.finished() {
		t.Fatal("the person's request finished before the response was released")
	}

	bodyRV := edit.release(t)
	if bodyRV != madeRV {
		t.Fatalf("the person's response carries resourceVersion %s; the object was read at %s", bodyRV, madeRV)
	}
	after := h.drain(t, s.id, drainSpec{
		minCount: 2, settle: 2 * time.Second, timeout: 60 * time.Second,
		until: func(rs []mutationlab.Record) bool { return auditOfActor(t, rs, noOpOrderPerson) != nil },
	})

	// Law 2: both audit events name the version the person made, by their response body, which is
	// where the fact index reads it. The applier's came first.
	person, noOpEvent := auditOfActor(t, after, noOpOrderPerson), auditOfActor(t, after, applierUser)
	if got := auditResponseResourceVersion(t, person); got != madeRV {
		t.Errorf("the person's audit event names resourceVersion %q; want %q", got, madeRV)
	}
	if got := auditResponseResourceVersion(t, noOpEvent); got != madeRV {
		t.Errorf("the applier's audit event names resourceVersion %q; want the person's %q", got, madeRV)
	}
	if !noOpEvent.ObservedAt.Before(person.ObservedAt) {
		t.Errorf("the applier's audit event (%s) did not arrive before the person's (%s)",
			noOpEvent.ObservedAt, person.ObservedAt)
	}
	if person.Summary.Operation != "patch" || noOpEvent.Summary.Operation != "patch" {
		t.Errorf("verbs person=%q applier=%q; want patch for both", person.Summary.Operation,
			noOpEvent.Summary.Operation)
	}
}

// auditOfActor is the first audit record of the actor, nil when there is none.
func auditOfActor(t *testing.T, records []mutationlab.Record, actor string) *mutationlab.Record {
	t.Helper()
	for i := range records {
		if r := &records[i]; r.Source == mutationlab.SourceAudit && auditActor(t, r) == actor {
			return r
		}
	}
	return nil
}

// awaitPersistedEdit waits until the person's edit is in the object, and returns the version it made.
func awaitPersistedEdit(ctx context.Context, t *testing.T, kube kubernetes.Interface, ns string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		cm, err := kube.CoreV1().ConfigMaps(ns).Get(ctx, noOpOrderObjectName, metav1.GetOptions{})
		if err == nil && cm.Data["edit"] == "by-a-person" {
			return cm.ResourceVersion
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the person's edit never persisted")
	return ""
}

// heldPatch is one PATCH sent over a raw HTTP/2 connection whose client advertises a zero stream
// window: the API server persists the write and sends the response headers, and its handler then
// blocks writing the body until release opens the window.
type heldPatch struct {
	conn net.Conn

	writeMu sync.Mutex
	framer  *http2.Framer

	mu     sync.Mutex
	body   bytes.Buffer
	status string
	err    error
	done   chan struct{}
}

// startHeldPatch sends a JSON merge patch of a ConfigMap as user, through impersonation, and returns
// without reading the response body.
func startHeldPatch(t *testing.T, cfg *rest.Config, ns, name, patch, user string) *heldPatch {
	t.Helper()
	host, err := url.Parse(cfg.Host)
	if err != nil {
		t.Fatalf("parse API server URL %q: %v", cfg.Host, err)
	}
	tlsConfig, err := rest.TLSConfigFor(cfg)
	if err != nil {
		t.Fatalf("TLS config: %v", err)
	}
	if tlsConfig == nil {
		t.Fatal("the lab API server is reached without TLS; HTTP/2 needs it")
	}
	tlsConfig = tlsConfig.Clone()
	tlsConfig.NextProtos = []string{http2.NextProtoTLS}
	if tlsConfig.ServerName == "" {
		tlsConfig.ServerName = host.Hostname()
	}
	conn, err := tls.Dial("tcp", host.Host, tlsConfig)
	if err != nil {
		t.Fatalf("dial %s: %v", host.Host, err)
	}
	if proto := conn.ConnectionState().NegotiatedProtocol; proto != http2.NextProtoTLS {
		_ = conn.Close()
		t.Fatalf("the API server negotiated %q, not HTTP/2", proto)
	}

	p := &heldPatch{conn: conn, framer: http2.NewFramer(conn, conn), done: make(chan struct{})}
	p.framer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)

	var headers bytes.Buffer
	encoder := hpack.NewEncoder(&headers)
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s?fieldManager=lab-person", ns, name)
	fields := []hpack.HeaderField{
		{Name: ":method", Value: "PATCH"},
		{Name: ":scheme", Value: "https"},
		{Name: ":authority", Value: host.Host},
		{Name: ":path", Value: path},
		{Name: "content-type", Value: "application/merge-patch+json"},
		{Name: "content-length", Value: strconv.Itoa(len(patch))},
		{Name: "accept", Value: "application/json"},
		{Name: "impersonate-user", Value: user},
		{Name: "impersonate-group", Value: "system:authenticated"},
	}
	if cfg.BearerToken != "" {
		fields = append(fields, hpack.HeaderField{Name: "authorization", Value: "Bearer " + cfg.BearerToken})
	}
	for _, field := range fields {
		if err := encoder.WriteField(field); err != nil {
			t.Fatalf("encode header %s: %v", field.Name, err)
		}
	}

	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		t.Fatalf("write HTTP/2 preface: %v", err)
	}
	p.write(t, func(f *http2.Framer) error {
		return f.WriteSettings(
			http2.Setting{ID: http2.SettingInitialWindowSize, Val: 0},
			http2.Setting{ID: http2.SettingEnablePush, Val: 0})
	})
	p.write(t, func(f *http2.Framer) error {
		return f.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headers.Bytes(), EndHeaders: true})
	})
	p.write(t, func(f *http2.Framer) error { return f.WriteData(1, true, []byte(patch)) })
	go p.read()
	return p
}

func (p *heldPatch) write(t *testing.T, frame func(*http2.Framer) error) {
	t.Helper()
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err := frame(p.framer); err != nil {
		t.Fatalf("write HTTP/2 frame: %v", err)
	}
}

// read follows the connection until the response ends, acknowledging what the server asks for.
func (p *heldPatch) read() {
	finish := func(err error) {
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		close(p.done)
	}
	for {
		frame, err := p.framer.ReadFrame()
		if err != nil {
			finish(fmt.Errorf("read frame: %w", err))
			return
		}
		switch f := frame.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				p.writeMu.Lock()
				_ = p.framer.WriteSettingsAck()
				p.writeMu.Unlock()
			}
		case *http2.PingFrame:
			if !f.IsAck() {
				p.writeMu.Lock()
				_ = p.framer.WritePing(true, f.Data)
				p.writeMu.Unlock()
			}
		case *http2.MetaHeadersFrame:
			p.mu.Lock()
			p.status = f.PseudoValue("status")
			p.mu.Unlock()
			if f.StreamEnded() {
				finish(nil)
				return
			}
		case *http2.DataFrame:
			p.mu.Lock()
			p.body.Write(f.Data())
			p.mu.Unlock()
			if f.StreamEnded() {
				finish(nil)
				return
			}
		case *http2.RSTStreamFrame:
			finish(fmt.Errorf("stream reset: %v", f.ErrCode))
			return
		case *http2.GoAwayFrame:
			finish(fmt.Errorf("connection going away: %v", f.ErrCode))
			return
		}
	}
}

func (p *heldPatch) finished() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// release opens the window, reads the response to its end, and returns the resourceVersion its body
// names.
func (p *heldPatch) release(t *testing.T) string {
	t.Helper()
	p.write(t, func(f *http2.Framer) error { return f.WriteWindowUpdate(1, 1<<24) })
	p.write(t, func(f *http2.Framer) error { return f.WriteWindowUpdate(0, 1<<24) })
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the person's response did not end after the window opened")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		t.Fatalf("the person's request: %v", p.err)
	}
	if p.status != "200" {
		t.Fatalf("the person's request answered %s: %s", p.status, p.body.String())
	}
	var object struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(p.body.Bytes(), &object); err != nil {
		t.Fatalf("decode the person's response: %v", err)
	}
	return object.Metadata.ResourceVersion
}

func (p *heldPatch) close() { _ = p.conn.Close() }
