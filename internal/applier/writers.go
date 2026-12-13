// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// Who an applier writes as (git.ApplierWriters), read from the applier and its configuration, so a
// branch worker can tell the applier's writes from edits by the audit fact of each. Nothing here is
// trusted beyond that: GitOps Reverser does not design against an applier's identity being spoofed.

// inClusterServer and inClusterName are how an Application names the cluster Argo CD runs in.
const (
	inClusterServer = "https://kubernetes.default.svc"
	inClusterName   = "in-cluster"
)

// secretsGVR is the core Secrets resource.
func secretsGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
}

// fluxWriters is who a Kustomization's kustomize-controller writes as in the cluster it applies to:
//
//   - the ServiceAccount spec.serviceAccountName names, in the Kustomization's namespace, which
//     kustomize-controller impersonates, also through a kubeconfig;
//   - else the user of the kubeconfig spec.kubeConfig.secretRef names: a client certificate's common
//     name, a ServiceAccount token's subject, or the user the kubeconfig impersonates;
//   - else kustomize-controller's own ServiceAccount.
//
// A kustomize-controller run with --default-service-account impersonates that account for every
// Kustomization that names none, which its spec does not say.
//
// A Secret that cannot be read for a reason that may pass (anything but missing or forbidden) is an
// error: the claim then keeps what it published, rather than taking the applier's user for unknown and
// dropping an apply that may be running.
func (f *Flux) writers(ctx context.Context, ks *unstructured.Unstructured) (git.ApplierWriters, error) {
	if sa, _, _ := unstructured.NestedString(ks.Object, "spec", "serviceAccountName"); sa != "" {
		return git.ApplierWriters{Users: []string{git.ServiceAccountUser(ks.GetNamespace(), sa)}}, nil
	}
	kubeConfig, found, _ := unstructured.NestedMap(ks.Object, "spec", "kubeConfig")
	if !found {
		return git.DefaultApplierWriters(v1alpha3.ApplierKindKustomization), nil
	}
	name, _, _ := unstructured.NestedString(kubeConfig, "secretRef", "name")
	if name == "" {
		return git.ApplierWriters{Unknown: "its spec.kubeConfig names no Secret, so who it writes as is not known; " +
			"set spec.serviceAccountName, which kustomize-controller impersonates"}, nil
	}
	secret, err := f.client.Resource(secretsGVR()).Namespace(ks.GetNamespace()).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err != nil && !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err):
		return git.ApplierWriters{}, fmt.Errorf("read Secret %s/%s, its spec.kubeConfig: %w",
			ks.GetNamespace(), name, err)
	case err != nil:
		return git.ApplierWriters{Unknown: fmt.Sprintf("cannot read Secret %s/%s, its spec.kubeConfig, to learn who "+
			"it writes as (%v); allow get on it, or set spec.serviceAccountName", ks.GetNamespace(), name, err)}, nil
	}
	key, _, _ := unstructured.NestedString(kubeConfig, "secretRef", "key")
	raw, err := kubeConfigData(secret, key)
	if err != nil {
		return git.ApplierWriters{Unknown: fmt.Sprintf("Secret %s/%s: %v", ks.GetNamespace(), name, err)}, nil
	}
	user, err := kubeConfigUser(raw)
	if err != nil {
		return git.ApplierWriters{Unknown: fmt.Sprintf("the kubeconfig in Secret %s/%s does not say who it writes "+
			"as (%v); set spec.serviceAccountName, which kustomize-controller impersonates",
			ks.GetNamespace(), name, err)}, nil
	}
	return git.ApplierWriters{Users: []string{user}}, nil
}

// kubeConfigData is the kubeconfig a Secret holds under key, or, with no key, under "value" or
// "value.yaml", as kustomize-controller reads it.
func kubeConfigData(secret *unstructured.Unstructured, key string) ([]byte, error) {
	data, _, _ := unstructured.NestedStringMap(secret.Object, "data")
	keys := []string{key}
	if key == "" {
		keys = []string{"value", "value.yaml"}
	}
	for _, k := range keys {
		if encoded, ok := data[k]; ok {
			raw, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return nil, fmt.Errorf("key %q is not base64: %w", k, err)
			}
			return raw, nil
		}
	}
	return nil, fmt.Errorf("no kubeconfig under %s", strings.Join(keys, " or "))
}

// kubeConfigUser is the username a kubeconfig authenticates as: the user its current context
// impersonates, its client certificate's common name, or the subject of a ServiceAccount token. Any
// other credential, such as an exec plugin or an OIDC token, names a user only the API server knows.
func kubeConfigUser(raw []byte) (string, error) {
	cfg, err := clientcmd.Load(raw)
	if err != nil {
		return "", err
	}
	current := cfg.Contexts[cfg.CurrentContext]
	if current == nil {
		return "", errors.New("no current context")
	}
	auth := cfg.AuthInfos[current.AuthInfo]
	switch {
	case auth == nil:
		return "", errors.New("its current context names no user")
	case auth.Impersonate != "":
		return auth.Impersonate, nil
	case len(auth.ClientCertificateData) > 0:
		return certificateUser(auth.ClientCertificateData)
	case auth.Token != "":
		return serviceAccountTokenUser(auth.Token)
	}
	return "", errors.New("its user authenticates with neither an embedded client certificate nor a " +
		"ServiceAccount token")
}

// certificateUser is the username a client certificate authenticates as: its common name.
func certificateUser(data []byte) (string, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return "", errors.New("its client certificate is not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("its client certificate: %w", err)
	}
	if cert.Subject.CommonName == "" {
		return "", errors.New("its client certificate has no common name")
	}
	return cert.Subject.CommonName, nil
}

// jwtParts is how many dot-separated parts a JSON Web Token has: header, payload and signature.
const jwtParts = 3

// serviceAccountTokenUser is the username a ServiceAccount token authenticates as: its subject. The
// token's signature is not checked: it says who the applier writes as, and grants nothing here.
func serviceAccountTokenUser(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != jwtParts {
		return "", errors.New("its token is not a ServiceAccount token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("its token is not a ServiceAccount token: %w", err)
	}
	var claims struct {
		Subject string `json:"sub"`
	}
	if err := json.Unmarshal(
		payload,
		&claims,
	); err != nil ||
		!strings.HasPrefix(claims.Subject, "system:serviceaccount:") {
		return "", errors.New("its token is not a ServiceAccount token")
	}
	return claims.Subject, nil
}

// argoCDWriters is who an Application's application controller writes as: its own ServiceAccount, for
// an Application whose destination is the cluster Argo CD runs in. Another destination is written
// through the credentials Argo CD keeps for that cluster, which are not read; nor is the account a sync
// impersonates when Argo CD's sync impersonation is turned on.
//
// An Application that syncs with ServerSideApply=true sends every object, an unchanged one too, and the
// API server answers it with the version as it stood: a person's, written just before. Its audit event
// can arrive before the person's, since the API server emits one when a request finishes, and a
// person's request can still be sending its response (test/mutationlab/e2e/noop_apply_order_test.go).
// The fact index keeps the first fact of a version, which then names Argo CD, and the person's edit
// would be taken for Argo CD's write. Such an Application is not applied back.
func argoCDWriters(app *unstructured.Unstructured) git.ApplierWriters {
	options, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "syncPolicy", "syncOptions")
	if slices.Contains(options, "ServerSideApply=true") {
		return git.ApplierWriters{Unknown: "it syncs with ServerSideApply=true, which sends unchanged objects too: " +
			"the audit fact of such a sync can name Argo CD as the writer of a person's edit, so it is not " +
			"applied back; sync with a client-side apply"}
	}
	server, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "server")
	name, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "name")
	if server == inClusterServer || (server == "" && name == inClusterName) {
		return git.DefaultApplierWriters(v1alpha3.ApplierKindApplication)
	}
	where := server
	if where == "" {
		where = name
	}
	return git.ApplierWriters{Unknown: fmt.Sprintf("it syncs to cluster %q through the credentials Argo CD keeps for "+
		"it, so who it writes as is not known; only an Application whose destination is the cluster Argo CD runs "+
		"in is applied back", where)}
}
