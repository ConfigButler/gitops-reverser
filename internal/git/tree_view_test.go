// SPDX-License-Identifier: Apache-2.0

package git

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// viewOfDir is the view of a directory on disk, as the tests lay a tree out: its regular files,
// and its symlinks as links. A .git directory is left out.
func viewOfDir(t *testing.T, root string) *treeView {
	t.Helper()
	var files []manifestedit.FileContent
	links := map[string]filemode.FileMode{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil || rel == "." {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir() && d.Name() == ".git":
			return filepath.SkipDir
		case d.Type()&fs.ModeSymlink != 0:
			links[rel] = filemode.Symlink
		case d.Type().IsRegular():
			content, readErr := os.ReadFile(p)
			if readErr != nil {
				return readErr
			}
			files = append(files, manifestedit.FileContent{Path: rel, Content: content})
		}
		return nil
	}))
	v := viewOfFiles(files)
	v.links = links
	return v
}

// stageWorktree stages everything a test wrote into the worktree, as the operator's own writes are
// staged: a plan reads the tree the next commit records, which is the index.
func stageWorktree(t *testing.T, worktree *gogit.Worktree) {
	t.Helper()
	require.NoError(t, worktree.AddWithOptions(&gogit.AddOptions{All: true}))
}

// materializeTree writes tree under root.
func materializeTree(root string, tree plannedTree) error {
	for rel, content := range tree {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(full, content, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// The writer's view is the tree the next commit records: what the index holds, whatever the disk
// holds besides. Staging a change moves the view, and only by the files whose blob changed; a file
// written but not staged is not in it; a symlink is a link, never content.
func TestCheckoutView_IsTheIndex(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)
	write := func(rel, content string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	write("apps/a.yaml", configMapDoc("apps", "a", map[string]string{"k": "1"}))
	write("apps/b.yaml", configMapDoc("apps", "b", map[string]string{"k": "1"}))
	stageWorktree(t, worktree)
	_, err = worktree.Commit("seed", &gogit.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com"}})
	require.NoError(t, err)

	w := &BranchWorker{}
	first, err := w.checkoutView(repo)
	require.NoError(t, err)
	assert.Equal(t, []string{"apps/a.yaml", "apps/b.yaml"}, first.graph.FilesUnder(""))

	write("apps/a.yaml", configMapDoc("apps", "a", map[string]string{"k": "2"}))
	_, err = worktree.Add("apps/a.yaml")
	require.NoError(t, err)
	_, err = worktree.Remove("apps/b.yaml")
	require.NoError(t, err)
	write("apps/unstaged.yaml", configMapDoc("apps", "unstaged", nil))
	require.NoError(t, os.Symlink("a.yaml", filepath.Join(root, "apps", "link.yaml")))
	_, err = worktree.Add("apps/link.yaml")
	require.NoError(t, err)

	second, err := w.checkoutView(repo)
	require.NoError(t, err)
	assert.Equal(t, []string{"apps/a.yaml"}, second.graph.FilesUnder(""))
	content, held, err := second.file("apps/a.yaml")
	require.NoError(t, err)
	require.True(t, held)
	assert.Contains(t, string(content), "k: 2")
	assert.Equal(t, map[string]filemode.FileMode{"apps/link.yaml": filemode.Symlink}, second.links)
	assert.Equal(t, 1, second.graph.Work().FilesParsed, "only the file whose blob changed is read again")

	_, _, err = first.file("apps/b.yaml")
	require.NoError(t, err, "a view is never changed once built")
	assert.Equal(t, []string{"apps/a.yaml", "apps/b.yaml"}, first.graph.FilesUnder(""))

	scoped, err := scanRenderScope(second, "apps")
	require.NoError(t, err)
	require.Len(t, scoped.scan.Foreign, 1, "the link is foreign content of the folder")
	assert.Equal(t, "link.yaml", scoped.scan.Foreign[0].Path)
}
