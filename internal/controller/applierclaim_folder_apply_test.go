// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/applier"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// folderApplyTestToken is the ServiceAccount token the describing applier takes.
const folderApplyTestToken = "operator-token"

// describingApplier answers a describe call that presents folderApplyTestToken with d, and refuses
// anything else.
func describingApplier(t *testing.T, d protocol.Describe) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/appliers/team-a/web" ||
			r.Header.Get("Authorization") != "Bearer "+folderApplyTestToken {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(d)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// folderApplyReconciler reconciles FolderApplyClaims with folderApplyTestToken mounted, and folder-apply
// served at url.
func folderApplyReconciler(t *testing.T, c ctrlclient.Client, url string) *ApplierClaimReconciler {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte(folderApplyTestToken), 0o600))
	return &ApplierClaimReconciler{Client: c, Kind: configbutleraiv1alpha3.ApplierClaimKindFolderApply,
		FolderApplyAccess: applier.FolderApplyAccess{URL: url, TokenFile: tokenFile}}
}

// folderApplyObjects are the FolderApplyClaim team-a/checkout for the FolderApplier team-a/web, and a
// GitTarget naming it.
func folderApplyObjects() []ctrlclient.Object {
	return []ctrlclient.Object{
		&configbutleraiv1alpha3.FolderApplyClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "team-a", Generation: 1},
			Spec: configbutleraiv1alpha3.FolderApplyClaimSpec{
				KubeProviderRef:  claimProviderRef(claimLocalProvider),
				FolderApplierRef: meta.LocalObjectReference{Name: "web"},
			},
		},
		referencingTarget("checkout-folder-apply", configbutleraiv1alpha3.ApplierClaimKindFolderApply),
	}
}

// A FolderApplyClaim whose FolderApplier answers that it applies the branch its GitTarget writes is
// Configured and Ready, publishes what it answered, and holds nothing: no finalizer, no InControl.
func TestFolderApplyClaim_ConfiguredFromWhatTheFolderApplierAnswers(t *testing.T) {
	srv := describingApplier(t, protocol.Describe{
		Protocol: protocol.Version, Repository: applierTestRepo, Branch: "main", Path: "checkout-folder-apply",
		Operation: &protocol.Operation{ID: "t-0", Commit: "c0ffee1", Phase: protocol.PhaseSucceeded},
	})
	c := claimTestClient(t, folderApplyObjects()...)
	r := folderApplyReconciler(t, c, srv.URL)
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: claimKey})
	require.NoError(t, err)

	claim := &configbutleraiv1alpha3.FolderApplyClaim{}
	require.NoError(t, c.Get(context.Background(), claimKey, claim))
	configured := findCondition(claim.Status.Conditions, ApplierClaimConditionConfigured)
	require.NotNil(t, configured)
	assert.Equal(t, metav1.ConditionTrue, configured.Status, configured.Message)
	assert.True(t, conditionIsTrue(claim.Status.Conditions, ConditionTypeReady),
		"%+v", claim.Status.Conditions)
	assert.Nil(t, findCondition(claim.Status.Conditions, ApplierClaimConditionInControl), "it holds nothing")
	assert.Empty(t, claim.Finalizers)
	require.NotNil(t, claim.Status.Source)
	assert.Equal(t, configbutleraiv1alpha3.FolderApplyClaimSource{
		Repository: applierTestRepo, Branch: "main", Path: "checkout-folder-apply",
		AppliedRevision: "c0ffee1",
	}, *claim.Status.Source)
}

// A FolderApplier that applies another branch than its GitTarget writes leaves the FolderApplyClaim
// Configured=False, and so does one that does not answer what it applies.
func TestFolderApplyClaim_NotConfiguredForAnotherBranchOrNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		url    func(t *testing.T) string
		reason string
	}{
		{name: "another branch", reason: applier.ReasonSourceMismatch, url: func(t *testing.T) string {
			return describingApplier(t, protocol.Describe{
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
			c := claimTestClient(t, folderApplyObjects()...)
			r := folderApplyReconciler(t, c, tc.url(t))
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: claimKey})
			require.NoError(t, err)
			claim := &configbutleraiv1alpha3.FolderApplyClaim{}
			require.NoError(t, c.Get(context.Background(), claimKey, claim))
			configured := findCondition(claim.Status.Conditions, ApplierClaimConditionConfigured)
			require.NotNil(t, configured)
			assert.Equal(t, metav1.ConditionFalse, configured.Status, configured.Message)
			assert.Equal(t, tc.reason, configured.Reason, configured.Message)
		})
	}
}

// Two FolderApplyClaims naming one FolderApplier do not both ask it: the one created first does.
func TestFolderApplyClaim_OneClaimHoldsAFolderApplier(t *testing.T) {
	srv := describingApplier(t, protocol.Describe{
		Protocol: protocol.Version, Repository: applierTestRepo, Branch: "main", Path: "checkout-folder-apply",
	})
	objects := folderApplyObjects()
	later, ok := objects[0].DeepCopyObject().(*configbutleraiv1alpha3.FolderApplyClaim)
	require.True(t, ok)
	later.Name = "later"
	later.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour))
	target := referencingTarget("later-target", configbutleraiv1alpha3.ApplierClaimKindFolderApply)
	target.Spec.ApplierClaimRef.Name = later.Name
	c := claimTestClient(t, append(objects, later, target)...)
	r := folderApplyReconciler(t, c, srv.URL)
	// The first pass of each publishes the source the line is judged against.
	for _, name := range []string{claimKey.Name, later.Name, claimKey.Name, later.Name} {
		key := types.NamespacedName{Namespace: claimKey.Namespace, Name: name}
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
	}
	for name, reason := range map[string]string{
		claimKey.Name: applier.ReasonSucceeded, later.Name: applier.ReasonHeldByAnotherClaim,
	} {
		claim := &configbutleraiv1alpha3.FolderApplyClaim{}
		key := types.NamespacedName{Namespace: claimKey.Namespace, Name: name}
		require.NoError(t, c.Get(context.Background(), key, claim))
		configured := findCondition(claim.Status.Conditions, ApplierClaimConditionConfigured)
		require.NotNil(t, configured)
		assert.Equal(t, reason, configured.Reason, "%s: %s", name, configured.Message)
	}
}
