// SPDX-License-Identifier: Apache-2.0

package explorer

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// GitOptions says which history of a repository to draw.
type GitOptions struct {
	// Ref is the revision whose history is drawn: a branch, a tag, a hash. Empty is HEAD.
	Ref string
	// Commits is how many commits to step through, oldest first, following first parents. The
	// tree they start from is the commit before the first; a shorter history starts from the
	// root commit's tree.
	Commits int
	// Graph are the graph's options. Read is set by FromGit. Nil SelfURLs take the URLs of the
	// repository's remotes: the URLs a deployer in the tree uses to name the tree itself.
	Graph depgraph.Options
}

// FromGit draws the history of the repository at or above dir: the tree before the last
// Commits commits of Ref, then each commit in turn. The graph reads every file through the
// repository's object store, by blob, so a commit reads only the files it changed.
func FromGit(dir string, opts GitOptions) (Data, error) {
	repo, err := gogit.PlainOpenWithOptions(dir, &gogit.PlainOpenOptions{DetectDotGit: true})
	if err != nil {
		return Data{}, fmt.Errorf("opening the repository at %s: %w", dir, err)
	}
	ref := opts.Ref
	if ref == "" {
		ref = "HEAD"
	}
	head, err := repo.ResolveRevision(plumbing.Revision(ref))
	if err != nil {
		return Data{}, fmt.Errorf("resolving %s: %w", ref, err)
	}
	history, err := firstParents(repo, *head, opts.Commits+1)
	if err != nil {
		return Data{}, err
	}
	graphOpts := opts.Graph
	if graphOpts.SelfURLs == nil {
		graphOpts.SelfURLs = remoteURLs(repo)
	}
	graphOpts.Read = func(blob string) ([]byte, error) { return readBlob(repo, blob) }

	base := history[0]
	entries, err := treeEntries(base)
	if err != nil {
		return Data{}, err
	}
	g := depgraph.Empty(graphOpts).Apply(changesBetween(nil, entries))
	tree := TreeState(g, short(base))
	tree.Message = subject(base)
	states := []State{tree}
	for _, c := range history[1:] {
		next, err := treeEntries(c)
		if err != nil {
			return Data{}, err
		}
		changes := changesBetween(entries, next)
		after := g.Apply(changes)
		st := CommitState(g, after, changes, short(c))
		st.Message = subject(c)
		states = append(states, st)
		g, entries = after, next
	}
	return Data{
		Title:  "Dependency graph explorer",
		Source: dir + " at " + ref,
		Graphs: []Graph{
			{
				Name:  "history",
				Group: "Repository",
				Title: ref,
				About: fmt.Sprintf(
					"%d commits of %s, oldest first, from the tree of %s.",
					len(history)-1,
					ref,
					short(base),
				),
				States: states,
			},
		},
	}, nil
}

// firstParents is up to n commits ending at head, oldest first, following first parents.
func firstParents(repo *gogit.Repository, head plumbing.Hash, n int) ([]*object.Commit, error) {
	var out []*object.Commit
	c, err := repo.CommitObject(head)
	if err != nil {
		return nil, fmt.Errorf("reading commit %s: %w", head, err)
	}
	for {
		out = append(out, c)
		if len(out) == n || c.NumParents() == 0 {
			break
		}
		if c, err = c.Parent(0); err != nil {
			return nil, fmt.Errorf("reading the parent of %s: %w", out[len(out)-1].Hash, err)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// treeEntries is every regular file of a commit's tree, by path, with its blob. Symlinks and
// submodules hold no manifest of the tree, and are left out.
func treeEntries(c *object.Commit) (map[string]string, error) {
	tree, err := c.Tree()
	if err != nil {
		return nil, fmt.Errorf("reading the tree of %s: %w", c.Hash, err)
	}
	out := map[string]string{}
	err = tree.Files().ForEach(func(f *object.File) error {
		if f.Mode == filemode.Regular || f.Mode == filemode.Executable {
			out[f.Name] = f.Hash.String()
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing the tree of %s: %w", c.Hash, err)
	}
	return out, nil
}

// changesBetween is what turns one tree's entries into another's, each change naming its blob.
func changesBetween(before, after map[string]string) []depgraph.FileChange {
	var out []depgraph.FileChange
	for p, blob := range after {
		if before[p] != blob {
			out = append(out, depgraph.FileChange{Path: p, Blob: blob})
		}
	}
	for p := range before {
		if _, kept := after[p]; !kept {
			out = append(out, depgraph.FileChange{Path: p, Removed: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func readBlob(repo *gogit.Repository, blob string) ([]byte, error) {
	b, err := repo.BlobObject(plumbing.NewHash(blob))
	if err != nil {
		return nil, err
	}
	r, err := b.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// remoteURLs is every URL of the repository's remotes, sorted.
func remoteURLs(repo *gogit.Repository) []string {
	remotes, err := repo.Remotes()
	if err != nil {
		return []string{}
	}
	urls := []string{}
	for _, r := range remotes {
		urls = append(urls, r.Config().URLs...)
	}
	sort.Strings(urls)
	return urls
}

func short(c *object.Commit) string { return c.Hash.String()[:7] }

func subject(c *object.Commit) string {
	line, _, _ := strings.Cut(strings.TrimSpace(c.Message), "\n")
	return line
}

// FromDir draws the files under dir as they are on disk: one tree, no history. The .git
// directory and symlinks are left out.
func FromDir(dir string, opts depgraph.Options) (Data, error) {
	files, err := readDir(dir)
	if err != nil {
		return Data{}, err
	}
	g := depgraph.New(files, opts)
	return Data{
		Title:  "Dependency graph explorer",
		Source: dir,
		Graphs: []Graph{{Name: "tree", Group: "Directory", Title: dir, States: []State{TreeState(g, "Tree")}}},
	}, nil
}

func readDir(dir string) ([]manifestedit.FileContent, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	defer root.Close()
	var out []manifestedit.FileContent
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		content, err := root.ReadFile(p)
		if err != nil {
			return err
		}
		out = append(out, manifestedit.FileContent{Path: path.Clean(p), Content: content})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	if len(out) == 0 {
		return nil, errors.New(dir + " holds no files")
	}
	return out, nil
}
