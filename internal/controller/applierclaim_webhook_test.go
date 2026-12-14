// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/applier"
	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

const webhookTestKey = "shared-signing-key"

// describingTool answers a signed describe call with d, and refuses anything else.
func describingTool(t *testing.T, d protocol.Describe) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodGet ||
			r.Header.Get(applier.SignatureHeader) != applier.Sign([]byte(webhookTestKey), body) {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(d)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// webhookObjects are the WebhookApplier team-a/checkout for the tool at url, its signing Secret, and
// a GitTarget naming it.
func webhookObjects(url string) []ctrlclient.Object {
	return []ctrlclient.Object{
		&configbutleraiv1alpha3.WebhookApplier{
			ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "team-a", Generation: 1},
			Spec: configbutleraiv1alpha3.WebhookApplierSpec{
				KubeProviderRef: claimProviderRef(claimLocalProvider),
				URL:             url,
				Auth: configbutleraiv1alpha3.WebhookApplierAuth{HMAC: configbutleraiv1alpha3.WebhookApplierHMAC{
					SecretRef: meta.LocalObjectReference{Name: "signing"},
				}},
				WritesAs: []string{"system:serviceaccount:tools:deployer"},
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "signing", Namespace: "team-a"},
			Data:       map[string][]byte{configbutleraiv1alpha3.WebhookApplierHMACKey: []byte(webhookTestKey)},
		},
		referencingTarget("checkout-webhook", configbutleraiv1alpha3.ApplierClaimKindWebhook),
	}
}

// A WebhookApplier whose tool answers that it applies the branch its GitTarget writes is Configured
// and Ready, publishes what the tool answered, and holds nothing: no finalizer, no InControl.
func TestWebhookApplier_ConfiguredFromWhatTheToolAnswers(t *testing.T) {
	srv := describingTool(t, protocol.Describe{
		Protocol: protocol.Version, Repository: applierTestRepo, Branch: "main", Path: "checkout-webhook",
		Operation: &protocol.Operation{ID: "t-0", Commit: "c0ffee1", Phase: protocol.PhaseSucceeded},
	})
	c := claimTestClient(t, webhookObjects(srv.URL)...)
	r := &ApplierClaimReconciler{Client: c, Kind: configbutleraiv1alpha3.ApplierClaimKindWebhook}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: claimKey})
	require.NoError(t, err)

	claim := &configbutleraiv1alpha3.WebhookApplier{}
	require.NoError(t, c.Get(context.Background(), claimKey, claim))
	configured := findCondition(claim.Status.Conditions, ApplierClaimConditionConfigured)
	require.NotNil(t, configured)
	assert.Equal(t, metav1.ConditionTrue, configured.Status, configured.Message)
	assert.True(t, conditionIsTrue(claim.Status.Conditions, ConditionTypeReady),
		"%+v", claim.Status.Conditions)
	assert.Nil(t, findCondition(claim.Status.Conditions, ApplierClaimConditionInControl), "it holds nothing")
	assert.Empty(t, claim.Finalizers)
	require.NotNil(t, claim.Status.Source)
	assert.Equal(t, configbutleraiv1alpha3.WebhookApplierSource{
		Repository: applierTestRepo, Branch: "main", Path: "checkout-webhook",
		TracksOperations: true, AppliedRevision: "c0ffee1",
	}, *claim.Status.Source)
}

// A tool that applies another branch than its GitTarget writes leaves the WebhookApplier
// Configured=False, and so does one that does not answer what it applies.
func TestWebhookApplier_NotConfiguredForAnotherBranchOrNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		url    func(t *testing.T) string
		reason string
	}{
		{name: "another branch", reason: applier.ReasonSourceMismatch, url: func(t *testing.T) string {
			return describingTool(t, protocol.Describe{
				Protocol: protocol.Version, Repository: applierTestRepo, Branch: "release", Path: "x",
			}).URL
		}},
		{name: "no describe", reason: applier.ReasonDescribeRefused, url: func(t *testing.T) string {
			srv := httptest.NewServer(http.NotFoundHandler())
			t.Cleanup(srv.Close)
			return srv.URL
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := claimTestClient(t, webhookObjects(tc.url(t))...)
			r := &ApplierClaimReconciler{Client: c, Kind: configbutleraiv1alpha3.ApplierClaimKindWebhook}
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: claimKey})
			require.NoError(t, err)
			claim := &configbutleraiv1alpha3.WebhookApplier{}
			require.NoError(t, c.Get(context.Background(), claimKey, claim))
			configured := findCondition(claim.Status.Conditions, ApplierClaimConditionConfigured)
			require.NotNil(t, configured)
			assert.Equal(t, metav1.ConditionFalse, configured.Status, configured.Message)
			assert.Equal(t, tc.reason, configured.Reason, configured.Message)
		})
	}
}
