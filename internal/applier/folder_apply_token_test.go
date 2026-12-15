// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// newTokenFixture serves a stub FolderApplier that takes only the bearer token "operator-token", and a
// Direct client for a FolderApplyClaim with spec.auth.serviceAccountToken, whose token file holds token
// (none when token is empty).
func newTokenFixture(t *testing.T, token string) (*FolderApply, *stubApplier) {
	t.Helper()
	stub := &stubApplier{t: t, token: "operator-token", describe: protocol.Describe{
		Protocol: protocol.Version, Repository: applierRepo, Branch: applierBranch, Path: "apps/web",
	}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha3.AddToScheme(scheme))
	claim := &v1alpha3.FolderApplyClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: claimRef.Namespace, Name: claimRef.Name},
		Spec: v1alpha3.FolderApplyClaimSpec{
			KubeProviderRef: meta.NamespacedObjectReference{Name: "local"},
			URL:             srv.URL + "/appliers/web",
			Auth: v1alpha3.FolderApplyClaimAuth{
				ServiceAccountToken: &v1alpha3.FolderApplyClaimServiceAccountToken{},
			},
		},
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if token != "" {
		require.NoError(t, os.WriteFile(tokenFile, []byte(token+"\n"), 0o600))
	}
	w := NewFolderApplyWith(fake.NewClientBuilder().WithScheme(scheme).WithObjects(claim).Build(),
		FolderApplyAccess{TokenFile: tokenFile})
	return w, stub
}

// A FolderApplyClaim with spec.auth.serviceAccountToken presents the mounted token on every call, read
// anew each time, and signs nothing.
func TestDirect_ATokenClaimPresentsItsServiceAccountToken(t *testing.T) {
	w, stub := newTokenFixture(t, "operator-token")
	verdict := w.Validate(context.Background(), claimRef)
	require.True(t, verdict.OK, verdict.Message)

	started, err := w.Request(context.Background(), claimRef, Ask{Want: want(), Commit: "c1", Token: "tok-1"})
	require.NoError(t, err)
	require.NoError(t, started.Unconfirmed)
	require.Len(t, stub.applied, 1)
}

// Without the token mounted the claim is not Configured, and says why.
func TestDirect_ATokenClaimWithoutItsTokenIsNotConfigured(t *testing.T) {
	w, _ := newTokenFixture(t, "")
	verdict := w.Validate(context.Background(), claimRef)
	assert.False(t, verdict.OK)
	assert.Equal(t, ReasonTokenNotFound, verdict.Reason)
	assert.Contains(t, verdict.Message, v1alpha3.FolderApplyTokenAudience)
}

// The request carries the files the worker read for the folder the FolderApplier applies; files read
// for another folder, or not read at all, send no request, and the worker tries again.
func TestDirect_TheRequestCarriesTheFilesReadForTheAppliersFolder(t *testing.T) {
	w, stub := newApplierFixture(t, signingKey())
	files := map[string][]byte{"apps/web/settings.yaml": []byte("kind: ConfigMap\n")}
	_, err := w.Request(context.Background(), claimRef, Ask{Want: want(), Commit: "c1", Token: "tok-1",
		Files: &git.RequestFiles{Path: "apps/web", Files: files}})
	require.NoError(t, err)
	require.Len(t, stub.applied, 1)
	assert.Equal(t, files, stub.applied[0].Files)

	_, err = w.Request(context.Background(), claimRef, Ask{Want: want(), Commit: "c1", Token: "tok-2",
		Files: &git.RequestFiles{Path: "apps", Files: files}})
	require.ErrorContains(t, err, "the files were read for folder apps")
	assert.False(t, isPermanent(err), "tried again once the claim publishes the folder")

	_, err = w.Request(context.Background(), claimRef, Ask{Want: want(), Commit: "c1", Token: "tok-3",
		Files: &git.RequestFiles{Err: os.ErrNotExist}})
	require.Error(t, err)
	assert.Len(t, stub.applied, 1, "nothing more was sent")
}
