// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/ConfigButler/gitops-reverser/internal/applier"
)

// defaultFolderApplyCAFile is where the chart mounts the CA of the certificate it mints for the
// FolderApplier.
const defaultFolderApplyCAFile = "/var/run/secrets/gitops-reverser/folder-apply-ca/ca.crt"

// folderApplyCallTimeout bounds one call to a FolderApplier; a report stream is read without it.
const folderApplyCallTimeout = 30 * time.Second

// folderApplyAccess is how this process reaches FolderAppliers: a client that trusts the system's
// roots and the CA in caFile, read again whenever the file changes (cert-manager rotates the
// applier's certificate, and with a self-signed Issuer its CA with it), and the token in tokenFile.
func folderApplyAccess(tokenFile, caFile string) (applier.FolderApplyAccess, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return applier.FolderApplyAccess{}, errors.New("the default HTTP transport is not an *http.Transport")
	}
	transport := &reloadingTransport{file: caFile, base: base}
	if _, err := transport.current(); err != nil {
		return applier.FolderApplyAccess{}, err
	}
	return applier.FolderApplyAccess{
		HTTP:      &http.Client{Transport: transport, Timeout: folderApplyCallTimeout},
		TokenFile: tokenFile,
	}, nil
}

// reloadingTransport sends each request through a transport that trusts the system's roots and the
// certificates of a PEM file, made again when the file's modification time changes. A file that does
// not exist adds nothing. The standard verification of the chain and the server's name applies.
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
			t.swap(systemRoots(), false, time.Time{})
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
	roots := systemRoots()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no PEM certificate", t.file)
	}
	t.swap(roots, true, info.ModTime())
	return t.transport, nil
}

// swap replaces the transport with one that trusts roots. The caller holds mu.
func (t *reloadingTransport) swap(roots *x509.CertPool, present bool, modTime time.Time) {
	if t.transport != nil {
		t.transport.CloseIdleConnections()
	}
	next := t.base.Clone()
	next.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	t.transport, t.present, t.modTime = next, present, modTime
}

func systemRoots() *x509.CertPool {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		return x509.NewCertPool()
	}
	return roots
}
