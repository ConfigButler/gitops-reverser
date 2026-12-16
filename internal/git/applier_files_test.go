// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// A request to the FolderApplier carries the files its folder is built from, read from the commit it
// names: files outside the folder, and files the commit does not hold, are not sent.
func TestRequestFiles_AreTheFolderOfTheCommitTheRequestNames(t *testing.T) {
	f, _ := reportFixture(t, "files-of-the-commit")
	state := f.echoApplier()
	state.folder = &requestFolder{path: echoTarget}

	tip := f.worker.inbox.lastTip()
	files := f.loop.requestFiles(state, tip)
	require.NoError(t, files.Err)
	assert.Equal(t, echoTarget, files.Path)
	assert.Equal(t, echoDocument("x", "x1"), string(files.Files[echoFile("x")]))
	assert.Equal(t, echoDocument("y", "y1"), string(files.Files[echoFile("y")]))
	for p := range files.Files {
		assert.True(t, pathWithin(p, echoTarget), "%s is outside the folder", p)
	}

	f.pushFromOutside("x", "x2")
	assert.Equal(t, echoDocument("x", "x1"), string(f.loop.requestFiles(state, tip).Files[echoFile("x")]),
		"the commit's content, whatever came after it")
}

// A folder the commit holds with nothing to build in it is an empty list, which has the applier delete what it applied.
// One the commit does not hold is an error that names both. The root is always there.
func TestRequestFiles_TellAnEmptyFolderFromOneThatIsMissing(t *testing.T) {
	f := twoFolders(t, "files-empty-or-missing", map[string]string{
		echoTarget + "/README.md":   "# Nothing left\n",
		secondFolder + "/cm.yaml":   echoDocument("z", "z1"),
		"elsewhere/deep/README.md":  "# Not a manifest\n",
		"elsewhere/kustomized.yaml": "resources: []\n",
	})
	tip := f.worker.inbox.lastTip()
	for folder, missing := range map[string]bool{
		echoTarget: false, "": false, "elsewhere/deep": false,
		"team": true, echoTarget + "/below": true, echoTarget + "/README.md": true, "gone/deeper": true,
	} {
		files, err := f.worker.sourceFiles(tip, requestFolder{path: folder})
		if !missing {
			require.NoError(t, err, folder)
			assert.NotNil(t, files, folder)
			assert.Equal(t, folder == "", len(files) > 0, folder)
			continue
		}
		var gone *FolderMissingError
		require.ErrorAs(t, err, &gone, folder)
		assert.Equal(t, FolderMissingError{Folder: folder, Commit: tip}, *gone)
		assert.Contains(t, err.Error(), "the folder "+folder+" is not in commit "+short(tip))
	}
}

// Until the FolderApplyClaim publishes the folder its FolderApplier applies, no files can be read for it,
// and the request is not sent.
func TestRequestFiles_WaitForTheClaimToPublishItsFolder(t *testing.T) {
	f, _ := reportFixture(t, "files-folder-unknown")
	state := f.echoApplier()
	state.folder = nil
	files := f.loop.requestFiles(state, f.worker.inbox.lastTip())
	require.ErrorIs(t, files.Err, errFolderNotPublished)
}

// The folder is the one a FolderApplyClaim publishes in status.source.path, with the files its declaration leaves
// out. Until the claim read both since this process started, it is not known; a FluxClaim's never is.
func TestRequestFolderOf_IsWhatTheFolderApplyClaimReadLast(t *testing.T) {
	w := &BranchWorker{observed: &ObservedAppliers{}}
	claim := &configv1alpha3.FolderApplyClaim{}
	assert.Nil(t, w.requestFolderOf(claim), "nothing published")
	claim.Status.Source = &configv1alpha3.FolderApplyClaimSource{
		Repository: "r",
		Branch:     "main",
		Path:       "./apps/web/",
	}
	assert.Nil(t, w.requestFolderOf(claim), "published by an earlier process: what is left out is not known")
	w.observed.Observe(claim, `{"spec":{"sourceRef":{"ignore":"/docs/"}}}`, "./apps/web/", ApplierWriters{})
	assert.Equal(t, &requestFolder{path: "apps/web", ignore: "/docs/"}, w.requestFolderOf(claim))
	assert.Nil(t, w.requestFolderOf(&configv1alpha3.FluxClaim{}))
}

// A file the commit does not hold sends nothing, since the applier would prune what it held; nor does a commit the
// checkout does not hold, or files of more than the budget.
func TestCommitFiles_SendNothingWhenOneCannotBeRead(t *testing.T) {
	f, _ := reportFixture(t, "files-of-commit-errors")
	tip := f.worker.inbox.lastTip()

	files, err := f.worker.commitFiles(tip, []string{echoFile("x")})
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{echoFile("x"): []byte(echoDocument("x", "x1"))}, files)

	_, err = f.worker.commitFiles(tip, []string{echoFile("x"), "no/such/file.yaml"})
	require.ErrorContains(t, err, "no/such/file.yaml")
	const unknown = "0123456789012345678901234567890123456789"
	_, err = f.worker.commitFiles(unknown, []string{echoFile("x")})
	require.Error(t, err)
	_, err = f.worker.sourceFiles(unknown, requestFolder{path: echoTarget})
	require.Error(t, err, "no graph of another tree stands in for it")

	repo, err := gogit.PlainOpen(f.worker.repoPath())
	require.NoError(t, err)
	tree, err := commitTree(repo, tip)
	require.NoError(t, err)
	file, err := tree.File(echoFile("x"))
	require.NoError(t, err)
	small := &budgetedReader{limit: 10, out: map[string][]byte{}}
	require.ErrorContains(t, small.add(echoFile("x"), file), "hold more than 10 bytes")
}
