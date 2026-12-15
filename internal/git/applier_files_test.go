// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// A request to the FolderApplier carries every file of the folder its claim publishes, read from the
// commit it names: files outside the folder, and files the commit does not hold, are not sent.
func TestRequestFiles_AreTheFolderOfTheCommitTheRequestNames(t *testing.T) {
	f, _ := reportFixture(t, "files-of-the-commit")
	state := f.echoApplier()
	state.folder, state.folderKnown = echoTarget, true

	tip := f.worker.inbox.lastTip()
	files := f.loop.requestFiles(state, tip)
	require.NoError(t, files.Err)
	assert.Equal(t, echoTarget, files.Path)
	assert.Equal(t, echoDocument("x", "x1"), string(files.Files[echoFile("x")]))
	assert.Equal(t, echoDocument("y", "y1"), string(files.Files[echoFile("y")]))
	for p := range files.Files {
		assert.True(t, folderHolds(echoTarget, p), "%s is outside the folder", p)
	}

	f.pushFromOutside("x", "x2")
	assert.Equal(t, echoDocument("x", "x1"), string(f.loop.requestFiles(state, tip).Files[echoFile("x")]),
		"the commit's content, whatever came after it")
}

// Until the FolderApplyClaim publishes the folder its FolderApplier applies, no files can be read for it,
// and the request is not sent.
func TestRequestFiles_WaitForTheClaimToPublishItsFolder(t *testing.T) {
	f, _ := reportFixture(t, "files-folder-unknown")
	state := f.echoApplier()
	state.folder, state.folderKnown = "", false
	files := f.loop.requestFiles(state, f.worker.inbox.lastTip())
	require.ErrorIs(t, files.Err, errFolderNotPublished)
}

// The folder is the one a FolderApplyClaim publishes in status.source.path; a FluxClaim's is not read.
func TestApplierFolder_IsTheFolderApplyClaimsPublishedPath(t *testing.T) {
	folderApply := &configv1alpha3.FolderApplyClaim{}
	_, known := applierFolder(folderApply)
	assert.False(t, known)
	folderApply.Status.Source = &configv1alpha3.FolderApplyClaimSource{
		Repository: "r",
		Branch:     "main",
		Path:       "./apps/web/",
	}
	folder, known := applierFolder(folderApply)
	assert.True(t, known)
	assert.Equal(t, "apps/web", folder)
	_, known = applierFolder(&configv1alpha3.FluxClaim{})
	assert.False(t, known)
}

// A file outside the folder that the folder's build reads is sent too; one the commit does not hold
// is left out, and a build of more than the budget sends nothing.
func TestCommitFiles_AddTheBuildsReadsOutsideTheFolderWithinTheBudget(t *testing.T) {
	f, _ := reportFixture(t, "files-outside-reads")
	tip := f.worker.inbox.lastTip()

	files, err := f.worker.commitFiles(tip, "elsewhere", []string{echoFile("x"), "no/such/file.yaml"})
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{echoFile("x"): []byte(echoDocument("x", "x1"))}, files)

	_, err = f.worker.commitFiles("0123456789012345678901234567890123456789", echoTarget, nil)
	require.Error(t, err, "a commit the checkout does not hold")

	repo, err := gogit.PlainOpen(f.worker.repoPath())
	require.NoError(t, err)
	commit, err := repo.CommitObject(plumbing.NewHash(tip))
	require.NoError(t, err)
	tree, err := commit.Tree()
	require.NoError(t, err)
	small := &budgetedReader{limit: 10, out: map[string][]byte{}}
	require.ErrorContains(t, small.folder(tree, echoTarget), "hold more than 10 bytes")
}
