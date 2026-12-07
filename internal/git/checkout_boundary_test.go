// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// outsideDir gives a directory outside every checkout, holding one file, and returns its path.
func outsideDir(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	return dir
}

func TestRefuseSymlinkIn(t *testing.T) {
	root := t.TempDir()
	outside := outsideDir(t, "data.txt", "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "apps/demo"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "apps/demo/cm.yaml"), []byte("x"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "linked")))
	require.NoError(t, os.Symlink("cm.yaml", filepath.Join(root, "apps/demo/alias.yaml")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "gone"), filepath.Join(root, "apps/demo/dangling")))

	for _, ok := range []string{"", ".", "apps", "apps/demo", "apps/demo/cm.yaml", "apps/demo/new/dir/file.yaml"} {
		require.NoError(t, refuseSymlinkIn(root, ok), ok)
	}
	for _, through := range []string{
		"linked", "linked/data.txt", "linked/new/file.yaml", // a directory on the way
		"apps/demo/alias.yaml", // the file itself, even pointing inside the checkout
		"apps/demo/dangling",   // a dangling link a write would follow
	} {
		require.ErrorIs(t, refuseSymlinkIn(root, through), errThroughSymlink, through)
	}
	for _, leaves := range []string{"..", "../x", "/etc/passwd"} {
		assert.Error(t, refuseSymlinkIn(root, leaves), leaves)
	}
}

// A configMapGenerator input reached through a symlinked directory above spec.path is never read:
// a view holds a symlink as a link, never as the content it points at, so the build does not find
// the input and fails.
func TestScanRenderScope_NeverReadsAnInputThroughASymlink(t *testing.T) {
	root := t.TempDir()
	outside := outsideDir(t, "data.txt", "SYNTHETIC-OUTSIDE-CONTENT")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "apps/demo"), 0o750))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "external")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "apps/demo/kustomization.yaml"), []byte(
		"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"+
			"configMapGenerator:\n- name: demo\n  files:\n  - ../../external/data.txt\n"), 0o600))

	scoped, err := scanRenderScope(viewOfDir(t, root), "apps/demo")
	require.NoError(t, err)
	require.Error(t, scoped.view.graph.Render("apps/demo").Err, "the build does not find the input")
	for _, file := range scoped.scan.InputFiles {
		assert.NotEqual(t, "SYNTHETIC-OUTSIDE-CONTENT", string(file.Content), file.Path)
	}
}

// A GitTarget whose spec.path sits under a symlinked directory is refused as a foreign symlink,
// and a flush into it writes nothing outside the checkout.
func TestFlush_RefusesASpecPathUnderASymlink(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "target"), 0o750))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "linked")))
	stageWorktree(t, worktree)

	writer := newContentWriter(types.SensitiveResourcePolicy{})
	gate := &BranchWorker{contentWriter: writer}
	err := gate.refuseUnsafeWorktree(context.Background(), worktree, "linked/target", ResolvedTargetMetadata{})
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	require.Len(t, refused.Issues, 1)
	assert.Equal(t, manifestanalyzer.IssueForeignSymlink, refused.Issues[0].Kind)
	assert.Equal(t, "linked/target", refused.Issues[0].Path)

	event := cmEvent("CREATE", "demo", "green")
	_, err = flushAtBase(t, writer, worktree, nil, "linked/target", event)
	require.Error(t, err)
	entries, readErr := os.ReadDir(filepath.Join(outside, "target"))
	require.NoError(t, readErr)
	assert.Empty(t, entries, "nothing may be written outside the checkout")
}

// The write and delete primitives refuse a symlinked directory themselves, whatever planned the
// path: the outside file is neither created nor removed.
func TestWriteAndDelete_RefuseAPathThroughASymlink(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	outside := outsideDir(t, "victim.yaml", "keep me")
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "linked")))

	err := writeAndStageFile(worktree, "linked/new.yaml", filepath.Join(root, "linked/new.yaml"), []byte("x"))
	require.ErrorIs(t, err, errThroughSymlink)
	_, statErr := os.Stat(filepath.Join(outside, "new.yaml"))
	require.ErrorIs(t, statErr, os.ErrNotExist, "the write must not land outside")

	victim := "linked/victim.yaml"
	err = removeFileFromWorktree(logr.Discard(), victim, filepath.Join(root, victim), worktree)
	require.ErrorIs(t, err, errThroughSymlink)
	content, readErr := os.ReadFile(filepath.Join(outside, "victim.yaml"))
	require.NoError(t, readErr)
	assert.Equal(t, "keep me", string(content))
}

// Bootstrap refuses a symlinked folder and a symlinked bootstrap file, dangling or not.
func TestBootstrap_RefusesAPathThroughASymlink(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "linked")))

	err := stageBootstrapTemplateInPath(worktree, "linked/target", pathBootstrapOptions{})
	require.ErrorIs(t, err, errThroughSymlink)
	_, statErr := os.Stat(filepath.Join(outside, "target"))
	require.ErrorIs(t, statErr, os.ErrNotExist, "no folder may be made outside")

	require.NoError(t, os.MkdirAll(filepath.Join(root, "apps/demo"), 0o750))
	entries, err := bootstrapTemplateFS.ReadDir(bootstrapTemplateDir)
	require.NoError(t, err)
	var file string
	for _, entry := range entries {
		if !entry.IsDir() && entry.Name() != sopsConfigFileName {
			file = entry.Name()
			break
		}
	}
	require.NotEmpty(t, file, "the bootstrap template holds a file")
	require.NoError(t, os.Symlink(filepath.Join(outside, "planted"), filepath.Join(root, "apps/demo", file)))

	err = stageBootstrapTemplateInPath(worktree, "apps/demo", pathBootstrapOptions{})
	require.ErrorIs(t, err, errThroughSymlink)
	_, statErr = os.Stat(filepath.Join(outside, "planted"))
	require.ErrorIs(t, statErr, os.ErrNotExist, "a dangling link must not be written through")
}

// A .gittargetignore that is a symlink is not read: its target may be anywhere the process can reach.
// The folder scan refuses the link itself as a foreign symlink.
func TestScanSubtree_DoesNotFollowAGitTargetIgnoreSymlink(t *testing.T) {
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "ignore"), []byte("*.yaml\n"), 0o600))
	base := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(outside, "ignore"),
		filepath.Join(base, manifestanalyzer.GitTargetIgnoreFileName)))

	scan, err := viewOfDir(t, base).scanSubtree("")
	require.NoError(t, err)
	assert.Nil(t, scan.Ignore, "the link's target was not read")
	assert.Empty(t, scan.IgnoreIssues)
	require.Len(t, scan.Foreign, 1)
	assert.Equal(t, manifestanalyzer.ForeignSymlink, scan.Foreign[0].Kind)

	require.NoError(t, os.Remove(filepath.Join(base, manifestanalyzer.GitTargetIgnoreFileName)))
	require.NoError(t, os.WriteFile(filepath.Join(base, manifestanalyzer.GitTargetIgnoreFileName),
		[]byte("*.yaml\n"), 0o600))
	scan, err = viewOfDir(t, base).scanSubtree("")
	require.NoError(t, err)
	assert.NotNil(t, scan.Ignore, "a regular ignore file is read")
}
