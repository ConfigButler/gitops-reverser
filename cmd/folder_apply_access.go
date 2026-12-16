// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/ConfigButler/gitops-reverser/internal/applier"
)

// defaultFolderApplyCAFile is where the chart mounts the CA of the certificate it mints for the
// FolderApplier.
const defaultFolderApplyCAFile = "/var/run/secrets/gitops-reverser/folder-apply-ca/ca.crt"

// folderApplyCallTimeout bounds one call to a FolderApplier; an apply is answered once it has ended, without it.
const folderApplyCallTimeout = 30 * time.Second

// folderApplyAccess is how this process reaches FolderAppliers: at endpoint, the one place the token in
// tokenFile is ever sent, through a client that trusts the CA in caFile, read again whenever the file
// changes (cert-manager rotates the applier's certificate, and with a self-signed Issuer its CA with
// it). An empty endpoint is an installation without folder-apply.
func folderApplyAccess(endpoint, tokenFile, caFile string) (applier.FolderApplyAccess, error) {
	if err := checkFolderApplyURL(endpoint); err != nil {
		return applier.FolderApplyAccess{}, err
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return applier.FolderApplyAccess{}, errors.New("the default HTTP transport is not an *http.Transport")
	}
	// folder-apply is a Service of this cluster: a proxy has no part in reaching it, and over plain HTTP
	// would read the token.
	base = base.Clone()
	base.Proxy = nil
	transport := &reloadingTransport{file: caFile, base: base}
	if _, err := transport.current(); err != nil {
		return applier.FolderApplyAccess{}, err
	}
	return applier.FolderApplyAccess{
		URL:       endpoint,
		HTTP:      &http.Client{Transport: transport, Timeout: folderApplyCallTimeout},
		TokenFile: tokenFile,
	}, nil
}

// checkFolderApplyURL errs unless endpoint is empty, or a scheme, host and port alone.
func checkFolderApplyURL(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("--folder-apply-url: %w", err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		*u != (url.URL{Scheme: u.Scheme, Host: u.Host}) {
		return fmt.Errorf("--folder-apply-url %q: want https://host:port and nothing else", u.Redacted())
	}
	return nil
}

// reloadingTransport sends each request through a transport that trusts the certificates of a PEM file
// and nothing else, made again when the file's modification time changes. While the file does not exist
// it trusts the system's roots. The standard verification of the chain and the server's name applies.
type reloadingTransport struct {
	file string
	base *http.Transport

	mu        sync.Mutex
	modTime   time.Time
	present   bool
	transport *http.Transport
}

// RoundTrip sends r through the current transport.
func (t *reloadingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	transport, err := t.current()
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	return transport.RoundTrip(r)
}

// current is the transport for the CA file as it is now.
func (t *reloadingTransport) current() (*http.Transport, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	info, err := os.Stat(t.file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if t.transport == nil || t.present {
			t.swap(nil, false, time.Time{})
		}
		return t.transport, nil
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", t.file, err)
	case t.transport != nil && t.present && info.ModTime().Equal(t.modTime):
		return t.transport, nil
	}
	pem, err := os.ReadFile(t.file)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", t.file, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no PEM certificate", t.file)
	}
	t.swap(roots, true, info.ModTime())
	return t.transport, nil
}

// swap replaces the transport with one that trusts roots, the system's when nil. The caller holds mu.
func (t *reloadingTransport) swap(roots *x509.CertPool, present bool, modTime time.Time) {
	if t.transport != nil {
		t.transport.CloseIdleConnections()
	}
	next := t.base.Clone()
	next.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	t.transport, t.present, t.modTime = next, present, modTime
}
