// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// The token is read anew for every call: the kubelet renews it while the process runs.
func TestFolderApply_ReadsTheTokenForEveryCall(t *testing.T) {
	w, stub := newApplierFixtureWithToken(t, "an expired token")
	verdict := w.Validate(context.Background(), claimRef)
	require.Equal(t, ReasonDescribeRefused, verdict.Reason, verdict.Message)

	require.NoError(t, os.WriteFile(w.TokenFile, []byte(applierToken), 0o600))
	verdict = w.Validate(context.Background(), claimRef)
	require.True(t, verdict.OK, verdict.Message)
	started, err := w.Request(context.Background(), claimRef, Ask{Want: want(), Commit: "c1", Token: "tok-1"})
	require.NoError(t, err)
	require.NoError(t, started.Unconfirmed)
	require.Len(t, stub.applied, 1)
}

// Without the token mounted the claim is not Configured, and says which token is missing.
func TestFolderApply_WithoutItsTokenTheClaimIsNotConfigured(t *testing.T) {
	w, _ := newApplierFixtureWithToken(t, "")
	verdict := w.Validate(context.Background(), claimRef)
	assert.False(t, verdict.OK)
	assert.Equal(t, ReasonTokenNotFound, verdict.Reason)
	assert.Contains(t, verdict.Message, v1alpha3.FolderApplyTokenAudience)
}

// The request carries the files the worker read for the folder the FolderApplier applies; files read
// for another folder, or not read at all, send no request, and the worker tries again.
func TestFolderApply_TheRequestCarriesTheFilesReadForTheAppliersFolder(t *testing.T) {
	w, stub := newApplierFixture(t)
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
