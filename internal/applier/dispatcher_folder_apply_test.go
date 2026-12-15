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
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// folderApplyTarget is the GitTarget name naming the FolderApplyClaim "web" in targetNS, the FolderApplyClaim
// itself for the stub FolderApplier at url, and its signing Secret.
func folderApplyTarget(name, url string) []client.Object {
	target := gitTarget(name, nil, "")
	target.Spec.ApplierClaimRef = &v1alpha3.ApplierClaimReference{
		Kind: v1alpha3.ApplierClaimKindFolderApply,
		Name: "web",
	}
	return []client.Object{
		target,
		&v1alpha3.FolderApplyClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNS, Name: "web"},
			Spec: v1alpha3.FolderApplyClaimSpec{
				KubeProviderRef: kubeProviderRef(localCluster),
				URL:             url + "/appliers/web",
				Auth: v1alpha3.FolderApplyClaimAuth{HMAC: &v1alpha3.FolderApplyClaimHMAC{
					SecretRef: fluxmeta.LocalObjectReference{Name: "signing"},
				}},
			},
			Status: v1alpha3.FolderApplyClaimStatus{Source: &v1alpha3.FolderApplyClaimSource{
				Repository: testRepoURL, Branch: testBranch, Path: name,
			}},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNS, Name: "signing"},
			Data:       map[string][]byte{v1alpha3.FolderApplyClaimHMACKey: []byte(applierKey)},
		},
	}
}

// folderApplierRef is the applier the FolderApplyClaim "web" stands for.
var folderApplierRef = git.ApplierRef{
	ApplierClaim: git.ApplierClaimRef{Kind: v1alpha3.ApplierClaimKindFolderApply, Namespace: targetNS, Name: "web"},
	Cluster:      clusterID(localCluster), Kind: v1alpha3.ApplierKindFolderApplier, Namespace: targetNS, Name: "web",
}

// A FolderApplier is asked over HTTP, with no client of any cluster: the dispatcher reads its
// FolderApplyClaim from the control cluster, asks the FolderApplier, and follows its operation to its end.
func TestDispatcher_AsksAFolderApplierOverHTTPAndFollowsItsOperation(t *testing.T) {
	stub := &stubApplier{t: t, describe: protocol.Describe{
		Protocol: protocol.Version, Repository: testRepoURL, Branch: testBranch, Path: "apps",
	}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	f := newDispatcherFixture(t, folderApplyTarget("apps", srv.URL))

	req := request(folderApplierRef, v1alpha3.ApplyReasonForeignCommit, "apps")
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
