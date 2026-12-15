// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func pemOf(t *testing.T, srv *httptest.Server) []byte {
	t.Helper()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// otherCA is the PEM of a self-signed certificate of its own: no test server's.
func otherCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func get(t *testing.T, c *http.Client, url string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

// The client trusts the CA in the file the chart mounts, and follows it when cert-manager rotates
// it: a call to an applier whose certificate the file does not hold is refused, and succeeds once the
// file holds it.
func TestDirectApplierAccess_TrustsTheMountedCAAndFollowsItsRotation(t *testing.T) {
	applier := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(applier.Close)
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caFile, otherCA(t), 0o600))
	access, err := directApplierAccess("/token", caFile)
	require.NoError(t, err)
	require.Equal(t, "/token", access.TokenFile)
	require.Error(t, get(t, access.HTTP, applier.URL), "a certificate the mounted CA did not sign")

	require.NoError(t, os.WriteFile(caFile, pemOf(t, applier), 0o600))
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(caFile, later, later))
	require.NoError(t, get(t, access.HTTP, applier.URL), "the rotated CA is read again")
}

// Without the file, the system's roots alone are trusted; a file that holds no certificate is an error.
func TestDirectApplierAccess_WithoutTheFileOrWithABrokenOne(t *testing.T) {
	applier := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(applier.Close)
	access, err := directApplierAccess("/token", filepath.Join(t.TempDir(), "absent"))
	require.NoError(t, err)
	require.Error(t, get(t, access.HTTP, applier.URL))

	broken := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(broken, []byte("not a certificate"), 0o600))
	_, err = directApplierAccess("/token", broken)
	require.Error(t, err)
}
