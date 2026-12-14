// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"net/http/httptest"
	"testing"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// webhookTarget is the GitTarget name naming the WebhookApplier "tool" in targetNS, the
// WebhookApplier itself for the stub tool at url, and its signing Secret.
func webhookTarget(name, url string) []client.Object {
	target := gitTarget(name, nil, "")
	target.Spec.ApplierClaimRef = &v1alpha3.ApplierClaimReference{Kind: v1alpha3.ApplierClaimKindWebhook, Name: "tool"}
	return []client.Object{
		target,
		&v1alpha3.WebhookApplier{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNS, Name: "tool"},
			Spec: v1alpha3.WebhookApplierSpec{
				KubeProviderRef: kubeProviderRef(localCluster),
				URL:             url + "/appliers/web",
				Auth: v1alpha3.WebhookApplierAuth{HMAC: v1alpha3.WebhookApplierHMAC{
					SecretRef: fluxmeta.LocalObjectReference{Name: "signing"},
				}},
				WritesAs: []string{"system:serviceaccount:tools:deployer"},
			},
			Status: v1alpha3.WebhookApplierStatus{Source: &v1alpha3.WebhookApplierSource{
				Repository: testRepoURL, Branch: testBranch, Path: name,
			}},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNS, Name: "signing"},
			Data:       map[string][]byte{v1alpha3.WebhookApplierHMACKey: []byte(toolKey)},
		},
	}
}

// webhookApplierRef is the applier the WebhookApplier "tool" stands for.
var webhookApplierRef = git.ApplierRef{
	ApplierClaim: git.ApplierClaimRef{Kind: v1alpha3.ApplierClaimKindWebhook, Namespace: targetNS, Name: "tool"},
	Cluster:      clusterID(localCluster), Kind: v1alpha3.ApplierKindWebhook, Namespace: targetNS, Name: "tool",
}

// A webhook applier is asked over HTTP, with no client of any cluster: the dispatcher reads its
// WebhookApplier from the control cluster, asks the tool, and follows the tool's operation to its end.
func TestDispatcher_AsksAWebhookApplierOverHTTPAndFollowsItsOperation(t *testing.T) {
	tool := &stubTool{t: t, describe: protocol.Describe{
		Protocol: protocol.Version, Repository: testRepoURL, Branch: testBranch, Path: "apps",
	}}
	srv := httptest.NewServer(tool)
	t.Cleanup(srv.Close)
	f := newDispatcherFixture(t, webhookTarget("apps", srv.URL))

	req := request(webhookApplierRef, v1alpha3.ApplyReasonForeignCommit, "apps")
	req.Token = "tok-1"
	// The tool's describe names the request's operation, done.
	tool.set(func(s *stubTool) {
		s.describe.Operation = &protocol.Operation{ID: "tok-1", Commit: testCommit, Phase: protocol.PhaseSucceeded}
	})
	reports := f.carryOut(context.Background(), req)

	assert.Equal(t, git.ApplyRequested, next(t, reports).Outcome)
	done := next(t, reports)
	require.Equal(t, git.ApplySucceeded, done.Outcome, done.Message)
	assert.Equal(t, testCommit, done.AppliedRevision)
	var applied []protocol.Request
	tool.set(func(s *stubTool) { applied = append(applied, s.applied...) })
	require.Len(t, applied, 1)
	assert.Equal(t, testCommit, applied[0].Commit)
	assert.Equal(t, string(v1alpha3.ApplyReasonForeignCommit), applied[0].Reason)
	assert.Empty(t, f.source.clusters, "no cluster client is asked for")
	assert.Equal(t, int64(1), f.countKind(applierKindWebhook, v1alpha3.ApplyReasonForeignCommit, outcomeSent))
}
