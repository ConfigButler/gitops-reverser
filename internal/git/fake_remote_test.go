// SPDX-License-Identifier: Apache-2.0

package git

import (
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/require"
)

// remoteMain reads and writes main in the repository of the Git server of a test, within this process. The random
// models look at every commit of hundreds of runs, and starting git for each took most of their time. The worker itself
// still goes through the server.
type remoteMain struct {
	t   *testing.T
	dir string
	// repo was opened when main was at the commit at: go-git does not find what is packed after that.
	repo *gogit.Repository
	at   plumbing.Hash
}

// tip is the commit that main is at.
func (r *remoteMain) tip() plumbing.Hash {
	r.t.Helper()
	repo, err := gogit.PlainOpen(r.dir)
	require.NoError(r.t, err)
	ref, err := repo.Reference(plumbing.NewBranchReferenceName("main"), true)
	require.NoError(r.t, err)
	if r.repo == nil || ref.Hash() != r.at {
		r.repo, r.at = repo, ref.Hash()
	}
	return r.at
}

func (r *remoteMain) commit(hash plumbing.Hash) *object.Commit {
	r.t.Helper()
	if r.repo == nil {
		r.tip()
	}
	c, err := r.repo.CommitObject(hash)
	require.NoError(r.t, err)
	return c
}

// since are the commits of main after a commit, oldest first.
func (r *remoteMain) since(commit plumbing.Hash) []plumbing.Hash {
	r.t.Helper()
	var out []plumbing.Hash
	for at := r.tip(); at != commit; {
		out = append(out, at)
		parents := r.commit(at).ParentHashes
		require.Len(r.t, parents, 1, "main has one line of commits")
		at = parents[0]
	}
	slices.Reverse(out)
	return out
}

// file is the content of a file at a commit, and whether it is there.
func (r *remoteMain) file(commit plumbing.Hash, name string) (string, bool) {
	r.t.Helper()
	file, err := r.commit(commit).File(name)
	if err != nil {
		require.ErrorIs(r.t, err, object.ErrFileNotFound)
		return "", false
	}
	content, err := file.Contents()
	require.NoError(r.t, err)
	return content, true
}

// push has somebody else commit files to main: nil content takes a file away.
func (r *remoteMain) push(files map[string]*string, message string) {
	r.t.Helper()
	parent := r.tip()
	tree := r.commit(parent).TreeHash
	for name, content := range files {
		tree = r.with(tree, strings.Split(path.Clean(name), "/"), content)
	}
	by := object.Signature{Name: outsider, Email: "outside@example.com", When: time.Now()}
	commit := &object.Commit{Author: by, Committer: by, Message: message + "\n", TreeHash: tree,
		ParentHashes: []plumbing.Hash{parent}}
	encoded := r.repo.Storer.NewEncodedObject()
	require.NoError(r.t, commit.Encode(encoded))
	hash, err := r.repo.Storer.SetEncodedObject(encoded)
	require.NoError(r.t, err)
	require.NoError(r.t, r.repo.Storer.SetReference(
		plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), hash)))
}

// with is the tree hash with a file in it, zero for a tree that holds nothing then.
func (r *remoteMain) with(hash plumbing.Hash, name []string, content *string) plumbing.Hash {
	r.t.Helper()
	tree := &object.Tree{}
	if !hash.IsZero() {
		held, err := r.repo.TreeObject(hash)
		require.NoError(r.t, err)
		tree.Entries = slices.Clone(held.Entries)
	}
	entry := object.TreeEntry{Name: name[0], Mode: filemode.Regular}
	at := slices.IndexFunc(tree.Entries, func(e object.TreeEntry) bool { return e.Name == name[0] })
	switch {
	case len(name) > 1:
		entry.Mode = filemode.Dir
		if at >= 0 {
			entry.Hash = tree.Entries[at].Hash
		}
		entry.Hash = r.with(entry.Hash, name[1:], content)
	case content != nil:
		blob := r.repo.Storer.NewEncodedObject()
		blob.SetType(plumbing.BlobObject)
		w, err := blob.Writer()
		require.NoError(r.t, err)
		_, err = w.Write([]byte(*content))
		require.NoError(r.t, err)
		require.NoError(r.t, w.Close())
		entry.Hash, err = r.repo.Storer.SetEncodedObject(blob)
		require.NoError(r.t, err)
	}
	if at >= 0 {
		tree.Entries = slices.Delete(tree.Entries, at, at+1)
	}
	if !entry.Hash.IsZero() {
		tree.Entries = append(tree.Entries, entry)
	}
	if len(tree.Entries) == 0 {
		return plumbing.ZeroHash
	}
	slices.SortFunc(tree.Entries, func(a, b object.TreeEntry) int { return strings.Compare(sortName(a), sortName(b)) })
	encoded := r.repo.Storer.NewEncodedObject()
	require.NoError(r.t, tree.Encode(encoded))
	out, err := r.repo.Storer.SetEncodedObject(encoded)
	require.NoError(r.t, err)
	return out
}

// sortName is the name that Git sorts an entry of a tree by.
func sortName(e object.TreeEntry) string {
	if e.Mode == filemode.Dir {
		return e.Name + "/"
	}
	return e.Name
}
