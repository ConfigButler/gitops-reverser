// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseFlags_DefaultsAndValues(t *testing.T) {
	cfg, opts, err := parseFlags(flag.NewFlagSet("applier", flag.ContinueOnError), nil)
	require.NoError(t, err)
	require.NotNil(t, opts)
	require.Equal(t, ":9443", cfg.bindAddress)
	require.Equal(t, "folder-apply", cfg.audience)
	require.Equal(t, defaultShutdownTimeout, cfg.shutdownTimeout)
	require.Empty(t, cfg.certDir)

	cfg, _, err = parseFlags(flag.NewFlagSet("applier", flag.ContinueOnError), []string{
		"--bind-address=:8080", "--cert-dir=/certs", "--shutdown-timeout=90s", "--concurrent=2", "--concurrent-ssa=8",
		"--override-manager=team-ui", "--override-manager=console", "--metrics-bind-address=:9090",
	})
	require.NoError(t, err)
	require.Equal(t, ":8080", cfg.bindAddress)
	require.Equal(t, "/certs", cfg.certDir)
	require.Equal(t, 90*time.Second, cfg.shutdownTimeout)
	require.Equal(t, 2, cfg.concurrent)
	require.Equal(t, 8, cfg.concurrentSSA)
	require.Equal(t, []string{"team-ui", "console"}, cfg.overrideManagers)
	require.Equal(t, ":9090", cfg.metricsAddress)

	for _, bad := range []string{"--no-such-flag", "--override-manager=", "--concurrent=0", "--concurrent-ssa=-1"} {
		_, _, err = parseFlags(flag.NewFlagSet("applier", flag.ContinueOnError), []string{bad})
		require.Error(t, err, bad)
	}
}

// The process holds its memory under four fifths of the container's, unless GOMEMLIMIT says what it may take.
func TestLimitMemory_FollowsTheContainersLimit(t *testing.T) {
	before := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	t.Setenv("GOMEMLIMIT", "")
	require.NoError(t, limitMemory(""))
	require.Equal(t, before, debug.SetMemoryLimit(-1))
	require.Error(t, limitMemory("512Mi"))
	require.NoError(t, limitMemory("1000000000"))
	require.EqualValues(t, 800000000, debug.SetMemoryLimit(-1))
	t.Setenv("GOMEMLIMIT", "1GiB")
	require.NoError(t, limitMemory("2000000000"))
	require.EqualValues(t, 800000000, debug.SetMemoryLimit(-1))
}

// freeAddress is a loopback address nothing listens on.
func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

// serve starts s, and returns a func that stops it and the error Start returned.
func serve(t *testing.T, s *server) func() error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("the server did not stop")
			return nil
		}
	}
}

func getStatus(t *testing.T, c *http.Client, url string) int {
	t.Helper()
	var status int
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		require.NoError(t, err)
		resp, err := c.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		status = resp.StatusCode
		return true
	}, 5*time.Second, 20*time.Millisecond)
	return status
}

// Without a certificate the protocol is served over plain HTTP, and a stop returns at once when no
// apply runs.
func TestServer_ServesPlainHTTPWithoutACertificate(t *testing.T) {
	addr := freeAddress(t)
	s, err := newServer(config{bindAddress: addr, shutdownTimeout: time.Second},
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	require.NoError(t, err)
	stop := serve(t, s)
	require.Equal(t, http.StatusTeapot, getStatus(t, http.DefaultClient, "http://"+addr+"/"))
	require.NoError(t, stop())
}

// With a certificate it serves TLS with it; a missing certificate fails at once.
func TestServer_ServesTLSWithTheMountedCertificate(t *testing.T) {
	dir := t.TempDir()
	caPEM := writeServingCert(t, dir)
	addr := freeAddress(t)
	s, err := newServer(config{bindAddress: addr, certDir: dir, certName: "tls.crt", keyName: "tls.key",
		shutdownTimeout: time.Second},
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	require.NoError(t, err)
	stop := serve(t, s)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(caPEM))
	c := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}}
	require.Equal(t, http.StatusTeapot, getStatus(t, c, "https://"+addr+"/"))
	require.NoError(t, stop())

	_, err = newServer(config{certDir: t.TempDir(), certName: "tls.crt", keyName: "tls.key"}, http.NotFoundHandler())
	require.Error(t, err)
}

// A stop waits for a request in progress, which is a run that finishes and is recorded.
func TestServer_AStopWaitsForARunningApply(t *testing.T) {
	addr := freeAddress(t)
	started, release := make(chan struct{}), make(chan struct{})
	s, err := newServer(config{bindAddress: addr, shutdownTimeout: 10 * time.Second},
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
		}))
	require.NoError(t, err)
	stop := serve(t, s)
	answered := make(chan int, 1)
	go func() {
		// Until the server listens: Start runs on a goroutine of its own.
		for range 250 {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/", nil)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				answered <- resp.StatusCode
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		answered <- 0
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the request never reached the server")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	select {
	case <-stopped:
		t.Fatal("stopped while the apply ran")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	require.Equal(t, http.StatusOK, <-answered)
	require.NoError(t, <-stopped)
}

// writeServingCert writes a self-signed certificate for 127.0.0.1 and its key to dir, and returns the
// certificate's PEM.
func writeServingCert(t *testing.T, dir string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "applier"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), certPEM, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), keyPEM, 0o600))
	return certPEM
}
