// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// The token is read anew for every call: the kubelet renews it while the process runs.
func TestFolderApply_ReadsTheTokenForEveryCall(t *testing.T) {
	w, stub := newApplierFixtureWithToken(t, "an expired token")
	verdict := w.Validate(context.Background(), applierRef)
	require.Equal(t, ReasonDescribeRefused, verdict.Reason, verdict.Message)

	require.NoError(t, os.WriteFile(w.access.TokenFile, []byte(applierToken), 0o600))
	verdict = w.Validate(context.Background(), applierRef)
	require.True(t, verdict.OK, verdict.Message)
	started, err := w.Request(context.Background(), applierRef,
		Ask{Want: want(), Commit: "c1", Token: "tok-1", Files: webFiles()})
	require.NoError(t, err)
	require.NoError(t, started.Unconfirmed)
	require.Len(t, stub.applied, 1)
}

// Without the token mounted the claim is not Configured, and says which token is missing.
func TestFolderApply_WithoutItsTokenTheClaimIsNotConfigured(t *testing.T) {
	w, _ := newApplierFixtureWithToken(t, "")
	verdict := w.Validate(context.Background(), applierRef)
	assert.False(t, verdict.OK)
	assert.Equal(t, ReasonTokenNotFound, verdict.Reason)
	assert.Contains(t, verdict.Message, v1alpha3.FolderApplyTokenAudience)
}

// The request carries the files the worker read for the folder the FolderApplier applies; files read
// for another folder, or not read at all, send no request, and the worker tries again.
func TestFolderApply_TheRequestCarriesTheFilesReadForTheAppliersFolder(t *testing.T) {
	w, stub := newApplierFixture(t)
	files := map[string][]byte{"apps/web/settings.yaml": []byte("kind: ConfigMap\n")}
	_, err := w.Request(context.Background(), applierRef, Ask{Want: want(), Commit: "c1", Token: "tok-1",
		Files: &git.RequestFiles{Path: "apps/web", Files: files}})
	require.NoError(t, err)
	require.Len(t, stub.applied, 1)
	assert.Equal(t, files, stub.applied[0].Files)

	_, err = w.Request(context.Background(), applierRef, Ask{Want: want(), Commit: "c1", Token: "tok-2",
		Files: &git.RequestFiles{Path: "apps", Files: files}})
	require.ErrorContains(t, err, "the files were read for folder apps")
	assert.False(t, isPermanent(err), "tried again once the claim publishes the folder")

	for name, unread := range map[string]*git.RequestFiles{
		"not read": nil, "no list": {Path: "apps/web"}, "could not be read": {Err: os.ErrNotExist},
	} {
		_, err = w.Request(context.Background(), applierRef,
			Ask{Want: want(), Commit: "c1", Token: "tok-3", Files: unread})
		require.Error(t, err, name)
		assert.False(t, isPermanent(err), name)
	}
	assert.Len(t, stub.applied, 1, "nothing more was sent")
}

// A folder with nothing to build is asked for, with a list that is there and empty: folder-apply then deletes what it
// applied, and refuses a request without the list.
func TestFolderApply_AnEmptyFolderIsSentAsAnEmptyList(t *testing.T) {
	w, stub := newApplierFixture(t)
	_, err := w.Request(context.Background(), applierRef,
		Ask{Want: want(), Commit: "c1", Token: "tok-1", Files: webFiles()})
	require.NoError(t, err)
	require.Len(t, stub.applied, 1)
	assert.NotNil(t, stub.applied[0].Files)
	assert.Empty(t, stub.applied[0].Files)
}

// The token and the request's files go to the endpoint the installation names and nowhere else: a redirect
// is an answer like any other refusal, for every call a claim's FolderApplier gets.
func TestFolderApply_ARedirectIsNeverFollowedWithTheToken(t *testing.T) {
	var leaked atomic.Int64
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Add(1) }))
	t.Cleanup(elsewhere.Close)
	redirects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+applierToken, r.Header.Get("Authorization"))
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirects.Close)
	w := NewFolderApply(FolderApplyAccess{URL: redirects.URL, TokenFile: mountToken(t, applierToken)})
	at, err := w.endpoint(applierRef)
	require.NoError(t, err)

	verdict := w.Validate(context.Background(), applierRef)
	assert.Equal(t, ReasonDescribeRefused, verdict.Reason, verdict.Message)
	var answered answeredError
	_, err = w.post(context.Background(), at+"/apply", Ask{}, []byte("{}"))
	require.ErrorAs(t, err, &answered)
	assert.Equal(t, http.StatusTemporaryRedirect, answered.status)
	_, err = w.Progress(context.Background(), applierRef, &Started{Token: "tok-1"})
	require.ErrorContains(t, err, "307")

	assert.Zero(t, leaked.Load(), "a request reached the host the redirect names")
}

// Without folder-apply in the installation there is nowhere to ask, and the claim says so.
func TestFolderApply_WithoutFolderApplyInstalledTheClaimIsNotConfigured(t *testing.T) {
	w := NewFolderApply(FolderApplyAccess{TokenFile: mountToken(t, applierToken)})
	verdict := w.Validate(context.Background(), applierRef)
	assert.False(t, verdict.OK)
	assert.Equal(t, ReasonFolderApplyNotInstalled, verdict.Reason)
	require.NoError(t, verdict.Err)
	_, err := w.Request(context.Background(), applierRef, Ask{Want: want(), Commit: "c1", Token: "t"})
	assert.True(t, isPermanent(err))
}
