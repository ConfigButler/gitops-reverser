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

// directTarget is the GitTarget name naming the DirectClaim "web" in targetNS, the DirectClaim
// itself for the stub DirectApplier at url, and its signing Secret.
func directTarget(name, url string) []client.Object {
	target := gitTarget(name, nil, "")
	target.Spec.ApplierClaimRef = &v1alpha3.ApplierClaimReference{Kind: v1alpha3.ApplierClaimKindDirect, Name: "web"}
	return []client.Object{
		target,
		&v1alpha3.DirectClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNS, Name: "web"},
			Spec: v1alpha3.DirectClaimSpec{
				KubeProviderRef: kubeProviderRef(localCluster),
				URL:             url + "/appliers/web",
				Auth: v1alpha3.DirectClaimAuth{HMAC: v1alpha3.DirectClaimHMAC{
					SecretRef: fluxmeta.LocalObjectReference{Name: "signing"},
				}},
				WritesAs: []string{"system:serviceaccount:tools:deployer"},
			},
			Status: v1alpha3.DirectClaimStatus{Source: &v1alpha3.DirectClaimSource{
				Repository: testRepoURL, Branch: testBranch, Path: name,
			}},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNS, Name: "signing"},
			Data:       map[string][]byte{v1alpha3.DirectClaimHMACKey: []byte(applierKey)},
		},
	}
}

// directApplierRef is the applier the DirectClaim "web" stands for.
var directApplierRef = git.ApplierRef{
	ApplierClaim: git.ApplierClaimRef{Kind: v1alpha3.ApplierClaimKindDirect, Namespace: targetNS, Name: "web"},
	Cluster:      clusterID(localCluster), Kind: v1alpha3.ApplierKindDirect, Namespace: targetNS, Name: "web",
}

// A DirectApplier is asked over HTTP, with no client of any cluster: the dispatcher reads its
// DirectClaim from the control cluster, asks the DirectApplier, and follows its operation to its end.
func TestDispatcher_AsksADirectApplierOverHTTPAndFollowsItsOperation(t *testing.T) {
	stub := &stubApplier{t: t, describe: protocol.Describe{
		Protocol: protocol.Version, Repository: testRepoURL, Branch: testBranch, Path: "apps",
	}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	f := newDispatcherFixture(t, directTarget("apps", srv.URL))

	req := request(directApplierRef, v1alpha3.ApplyReasonForeignCommit, "apps")
	req.Token = "tok-1"
	// The applier's describe names the request's operation, done.
	stub.set(func(s *stubApplier) {
		s.describe.Operation = &protocol.Operation{ID: "tok-1", Commit: testCommit, Phase: protocol.PhaseSucceeded}
	})
	reports := f.carryOut(context.Background(), req)

	assert.Equal(t, git.ApplyRequested, next(t, reports).Outcome)
	done := next(t, reports)
	require.Equal(t, git.ApplySucceeded, done.Outcome, done.Message)
	assert.Equal(t, testCommit, done.AppliedRevision)
	var applied []protocol.Request
	stub.set(func(s *stubApplier) { applied = append(applied, s.applied...) })
	require.Len(t, applied, 1)
	assert.Equal(t, testCommit, applied[0].Commit)
	assert.Equal(t, string(v1alpha3.ApplyReasonForeignCommit), applied[0].Reason)
	assert.Empty(t, f.source.clusters, "no cluster client is asked for")
	assert.Equal(t, int64(1), f.countKind(applierKindDirect, v1alpha3.ApplyReasonForeignCommit, outcomeSent))
}
