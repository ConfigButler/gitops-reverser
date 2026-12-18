// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// keyedWriter writes as one person, impersonated like author's kubectl, with every request sent
// under the change key: an Audit-ID header of "chg-<key>.<n>", n counting the requests. kubectl
// cannot set that header; a client such as a browser app or an agent does, and kube-apiserver takes
// the value as the request's audit ID.
type keyedWriter struct {
	key     string
	clients *kubernetes.Clientset
}

// newKeyedWriter is user's client for the change key.
func newKeyedWriter(user, key string) keyedWriter {
	return newAuditIDWriter(user, key, func(n int64) string { return fmt.Sprintf("chg-%s.%d", key, n) })
}

// newAuditIDWriter is user's client that sends every request under the Audit-ID auditID gives the
// n-th request: the shape a client that already structures its audit IDs sends, which a GitTarget's
// spec.commit.changeKey.fromAuditID reads key from.
func newAuditIDWriter(user, key string, auditID func(n int64) string) keyedWriter {
	config := impersonatedConfig(user)
	var requests atomic.Int64
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			req = req.Clone(req.Context())
			req.Header.Set("Audit-Id", auditID(requests.Add(1)))
			return next.RoundTrip(req)
		})
	})
	clients, err := kubernetes.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred(), "build the keyed client")
	return keyedWriter{key: key, clients: clients}
}

// impersonatedConfig is the client config of the e2e kubeconfig, impersonating user in system:masters, as
// author's kubectl does.
func impersonatedConfig(user string) *rest.Config {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{}
	if ctx := kubectlContext(); ctx != "" {
		overrides.CurrentContext = ctx
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides).ClientConfig()
	Expect(err).NotTo(HaveOccurred(), "load kubeconfig")
	config.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters"}}
	return config
}

// impersonatedClients is user's client, with no change key: the API server gives every request an audit ID of its own.
func impersonatedClients(user string) *kubernetes.Clientset {
	clients, err := kubernetes.NewForConfig(impersonatedConfig(user))
	Expect(err).NotTo(HaveOccurred(), "build the client of %s", user)
	return clients
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// create creates a zero-replica Deployment, as deploymentManifest renders one.
func (w keyedWriter) create(namespace, name string) {
	w.createAnnotated(namespace, name, nil)
}

// createAnnotated is create with annotations on the Deployment.
func (w keyedWriter) createAnnotated(namespace, name string, annotations map[string]string) {
	labels := map[string]string{"app.kubernetes.io/name": name}
	replicas := int32(0)
	_, err := w.clients.AppsV1().Deployments(namespace).Create(context.Background(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "pause", Image: "registry.k8s.io/pause:3.10",
				}}},
			},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "create Deployment %s under change key %s", name, w.key)
}

// patchConfigMap merge-patches the ConfigMap name with patch.
func (w keyedWriter) patchConfigMap(namespace, name, patch string) {
	_, err := w.clients.CoreV1().ConfigMaps(namespace).Patch(context.Background(), name, types.MergePatchType,
		[]byte(patch), metav1.PatchOptions{})
	Expect(err).NotTo(HaveOccurred(), "patch ConfigMap %s under change key %s", name, w.key)
}

// keyedCommitRequestManifest is commitRequestManifest with spec.changeKey.
func keyedCommitRequestManifest(namespace, name, gitTargetName, message, key, window string) string {
	return commitRequestManifest(namespace, name, gitTargetName, message, window) +
		fmt.Sprintf("  changeKey: %q\n", key)
}
