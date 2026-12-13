// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// clientCertificate is a PEM client certificate whose common name is user.
func clientCertificate(t *testing.T, user string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: user, Organization: []string{"system:kcp:admin"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// kubeconfigWith is a kubeconfig whose one user authenticates with the given user stanza.
func kubeconfigWith(user string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: workspace
  cluster:
    server: https://kcp.example:6443/clusters/abc
contexts:
- name: workspace
  context:
    cluster: workspace
    user: applier
current-context: workspace
users:
- name: applier
  user:
%s
`, user)
}

// kubeconfigSecret is the Secret flux-system/remote holding kubeconfig under key.
func kubeconfigSecret(key, kubeconfig string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"namespace": fluxSystemNS, "name": "remote"},
		"data":     map[string]any{key: base64.StdEncoding.EncodeToString([]byte(kubeconfig))},
	}}
}

// serviceAccountToken is an unsigned token whose subject is sub.
func serviceAccountToken(sub string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":%q}`, sub)))
	return header + "." + payload + ".signature"
}

// TestFluxWriters_WhoAKustomizationWritesAs: the impersonated ServiceAccount wins; a kubeconfig says its
// own user, a client certificate's common name or a ServiceAccount token's subject; with neither,
// kustomize-controller writes as itself. What cannot be read is unknown, with the reason.
func TestFluxWriters_WhoAKustomizationWritesAs(t *testing.T) {
	cert := base64.StdEncoding.EncodeToString(clientCertificate(t, "flux-tenant-acme"))
	for _, tc := range []struct {
		name    string
		spec    map[string]any
		secret  *unstructured.Unstructured
		want    []string
		unknown string
	}{
		{name: "its own ServiceAccount", spec: map[string]any{},
			want: []string{"system:serviceaccount:*:kustomize-controller"}},
		{name: "an impersonated ServiceAccount", spec: map[string]any{"serviceAccountName": "applier"},
			want: []string{"system:serviceaccount:flux-system:applier"}},
		{name: "an impersonated ServiceAccount through a kubeconfig",
			spec: map[string]any{"serviceAccountName": "applier",
				"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "remote"}}},
			want: []string{"system:serviceaccount:flux-system:applier"}},
		{name: "a kubeconfig's client certificate",
			spec:   map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "remote"}}},
			secret: kubeconfigSecret("value", kubeconfigWith("    client-certificate-data: "+cert)),
			want:   []string{"flux-tenant-acme"}},
		{name: "a kubeconfig under the key the Kustomization names",
			spec: map[string]any{"kubeConfig": map[string]any{
				"secretRef": map[string]any{"name": "remote", "key": "config"}}},
			secret: kubeconfigSecret("config", kubeconfigWith("    client-certificate-data: "+cert)),
			want:   []string{"flux-tenant-acme"}},
		{name: "a kubeconfig's ServiceAccount token",
			spec: map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "remote"}}},
			secret: kubeconfigSecret("value.yaml",
				kubeconfigWith("    token: "+serviceAccountToken("system:serviceaccount:tenant:flux"))),
			want: []string{"system:serviceaccount:tenant:flux"}},
		{name: "a kubeconfig that impersonates",
			spec: map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "remote"}}},
			secret: kubeconfigSecret("value",
				kubeconfigWith("    as: flux-applier\n    client-certificate-data: "+cert)),
			want: []string{"flux-applier"}},
		{name: "a kubeconfig whose user runs a plugin",
			spec: map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "remote"}}},
			secret: kubeconfigSecret("value",
				kubeconfigWith("    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: login")),
			unknown: "neither an embedded client certificate nor a ServiceAccount token"},
		{name: "a kubeconfig Secret that cannot be read",
			spec:    map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "remote"}}},
			unknown: "cannot read Secret flux-system/remote"},
		{name: "a kubeconfig from a provider",
			spec:    map[string]any{"kubeConfig": map[string]any{"configMapRef": map[string]any{"name": "eks"}}},
			unknown: "names no Secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ks := kustomizationObj(fluxSystemNS, "apps", nil)
			for key, value := range tc.spec {
				require.NoError(t, unstructured.SetNestedField(ks.Object, value, "spec", key))
			}
			var objs []runtime.Object
			if tc.secret != nil {
				objs = append(objs, tc.secret)
			}
			writers, err := (&Flux{client: newSourceClient(objs...)}).writers(context.Background(), ks)
			require.NoError(t, err)
			if tc.unknown != "" {
				assert.False(t, writers.Known())
				assert.Contains(t, writers.Unknown, tc.unknown)
				return
			}
			assert.Equal(t, git.ApplierWriters{Users: tc.want}, writers)
		})
	}
}

// TestFluxWriters_ASecretReadThatMayPassKeepsThePublishedVerdict: a read of the kubeconfig Secret that
// fails for a reason that may pass is an error, which keeps what the claim published, so an apply that
// runs is not dropped; a missing Secret is a conclusive answer.
func TestFluxWriters_ASecretReadThatMayPassKeepsThePublishedVerdict(t *testing.T) {
	ks := kustomizationObj(fluxSystemNS, "apps", nil)
	require.NoError(t, unstructured.SetNestedField(ks.Object,
		map[string]any{"secretRef": map[string]any{"name": "remote"}}, "spec", "kubeConfig"))
	client := newSourceClient()
	client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection reset by peer")
	})

	_, err := (&Flux{client: client}).writers(context.Background(), ks)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection reset by peer")
}

// TestArgoCDWriters_OnlyTheClusterArgoCDRunsIn: the application controller writes to its own cluster as
// its ServiceAccount; to another, through credentials GitOps Reverser does not read.
func TestArgoCDWriters_OnlyTheClusterArgoCDRunsIn(t *testing.T) {
	app := func(destination map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"destination": destination}}}
	}
	inCluster := git.ApplierWriters{Users: []string{"system:serviceaccount:*:argocd-application-controller"}}
	assert.Equal(t, inCluster, argoCDWriters(app(map[string]any{"server": "https://kubernetes.default.svc"})))
	assert.Equal(t, inCluster, argoCDWriters(app(map[string]any{"name": "in-cluster"})))

	remote := argoCDWriters(app(map[string]any{"server": "https://prod.example:6443"}))
	assert.False(t, remote.Known())
	assert.Contains(t, remote.Unknown, `"https://prod.example:6443"`)
}

// TestArgoCDWriters_AServerSideSyncIsNotAppliedBack: a server-side apply sends unchanged objects too,
// and the audit fact of its answer can arrive before the fact of the person's write that made the
// version, so it can name Argo CD at a person's version.
func TestArgoCDWriters_AServerSideSyncIsNotAppliedBack(t *testing.T) {
	app := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"destination": map[string]any{"server": "https://kubernetes.default.svc"},
		"syncPolicy":  map[string]any{"syncOptions": []any{"CreateNamespace=true", "ServerSideApply=true"}},
	}}}
	writers := argoCDWriters(app)
	assert.False(t, writers.Known())
	assert.Contains(t, writers.Unknown, "ServerSideApply=true")
}
