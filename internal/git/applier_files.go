// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// An applier that builds from the request (docs/future/folder-apply-plan.md, decision 3): the
// FolderApplier holds no Git credential, so a request to it carries the files its folder is built from, read
// from the commit the request names, on the worker's goroutine. Which files those are the dependency graph says
// (depgraph.Graph.SourceFiles), as it draws them. The content is always the commit's, read from the object
// store.

// RequestFiles is what a request to an applier that builds from the request carries.
type RequestFiles struct {
	// Path is the folder the files were read for, and Ignore what was left out of it: the applier's, as its
	// claim last read them.
	Path, Ignore string
	// Files holds each file's content, by slash path from the repository root.
	Files map[string][]byte
	// Err says why the files could not be read: the request is not sent, and the attempt is tried
	// again.
	Err error
}

// maxRequestFileBytes bounds the files one request carries: base64 adds a third to them, and their paths and
// the rest of the request take a little of protocol.MaxRequestBytes too.
const maxRequestFileBytes = protocol.MaxRequestBytes / 4 * 3 / 10 * 9

// errFolderNotPublished is a FolderApplyClaim whose reconciler has not read the folder its
// FolderApplier applies yet, since this process started.
var errFolderNotPublished = errors.New("the FolderApplyClaim has not read the folder its FolderApplier " +
	"applies yet")

// requestFolder is what an applier that builds from the request applies: the folder, "" for the root of the
// repository, and the files it leaves out (spec.ignore).
type requestFolder struct {
	path, ignore string
}

// requestFolderOf is the folder a claim's applier applies, as the claim last read it: nil while it has not, and
// for an applier that does not build from the request. What it leaves out is in the declaration the graph draws it
// from, so the two are always of one reading.
func (w *BranchWorker) requestFolderOf(claim v1alpha3.ApplierClaim) *requestFolder {
	folderApply, ok := claim.(*v1alpha3.FolderApplyClaim)
	if !ok || folderApply.Status.Source == nil || folderApply.Status.Source.Repository == "" {
		return nil
	}
	folder := &requestFolder{path: cleanFolder(folderApply.Status.Source.Path)}
	if w.observed == nil {
		return folder // the CLI, and tests that build a worker by hand
	}
	declaration, _, read := w.observed.Of(claim)
	if !read {
		return nil
	}
	folder.ignore = depgraph.DeclaredIgnore(declaration)
	return folder
}

// cleanFolder is a folder as a slash path from the repository root, "" for the root.
func cleanFolder(dir string) string {
	return strings.Trim(path.Clean("/"+dir), "/")
}

// requestFiles reads the files a request to the applier carries, from commit: nil for an applier
// that does not build from the request.
func (l *branchWorkerEventLoop) requestFiles(state *applierState, commit string) *RequestFiles {
	if state.reports == nil {
		return nil
	}
	if state.folder == nil {
		return &RequestFiles{Err: errFolderNotPublished}
	}
	files, err := l.w.sourceFiles(commit, *state.folder)
	return &RequestFiles{Path: state.folder.path, Ignore: state.folder.ignore, Files: files, Err: err}
}

// sourceFiles are the files folder is built from at commit, with their content: none for a folder that holds nothing to
// build, whose objects the applier then deletes.
func (w *BranchWorker) sourceFiles(commit string, folder requestFolder) (map[string][]byte, error) {
	if err := w.folderInCommit(commit, folder.path); err != nil {
		return nil, err
	}
	g, err := w.graphOf(commit)
	if err != nil {
		return nil, err
	}
	paths, err := g.SourceFiles(folder.path, folder.ignore)
	if err != nil {
		return nil, err
	}
	return w.commitFiles(commit, paths)
}

// folderInCommit errs when commit does not hold folder, so that no request goes for it: its list of files would be that
// of an emptied folder. The barrier has a missing folder made again before an attempt (missingFolders), so this is one
// that left the branch since. The root, "", is always there.
func (w *BranchWorker) folderInCommit(commit, folder string) error {
	if folder == "" {
		return nil
	}
	repo, err := gogit.PlainOpen(w.repoPath())
	if err != nil {
		return fmt.Errorf("open the checkout: %w", err)
	}
	defer func() { _ = repo.Close() }()
	root, err := commitTree(repo, commit)
	if err != nil {
		return fmt.Errorf("read the tree of %s: %w", short(commit), err)
	}
	_, err = root.Tree(folder)
	switch {
	case errors.Is(err, object.ErrDirectoryNotFound):
		return fmt.Errorf("the folder %s is not in commit %s", folder, short(commit))
	case err != nil:
		return fmt.Errorf("read %s at %s: %w", folder, short(commit), err)
	}
	return nil
}

// graphOf is the graph of the tree of commit, and of no other: a file the graph does not hold is one the request
// does not carry, and the applier prunes its objects. It errs when that tree cannot be read. The attempt is then
// tried again: a commit the graph cannot follow closes every window, and the checkout is at it after that.
func (w *BranchWorker) graphOf(commit string) (*depgraph.Graph, error) {
	view, err := w.currentView()
	if err != nil {
		return nil, fmt.Errorf("read the checkout: %w", err)
	}
	delta, err := w.changesToHead(commit)
	if err != nil {
		return nil, fmt.Errorf("read the tree of %s: %w", short(commit), err)
	}
	if len(delta.from) == 0 {
		return view.graph, nil
	}
	return view.graph.Candidate(delta.from), nil
}

// commitFiles reads paths from commit. It fails when commit does not hold one of them, and once they hold more
// than maxRequestFileBytes.
func (w *BranchWorker) commitFiles(commit string, paths []string) (map[string][]byte, error) {
	repo, err := gogit.PlainOpen(w.repoPath())
	if err != nil {
		return nil, fmt.Errorf("open the checkout: %w", err)
	}
	defer func() { _ = repo.Close() }()
	root, err := commitTree(repo, commit)
	if err != nil {
		return nil, fmt.Errorf("read the tree of %s: %w", short(commit), err)
	}
	reader := &budgetedReader{limit: maxRequestFileBytes, out: map[string][]byte{}}
	for _, p := range paths {
		f, err := root.File(p)
		if err != nil {
			return nil, fmt.Errorf("read %s at %s: %w", p, short(commit), err)
		}
		if err := reader.add(p, f); err != nil {
			return nil, err
		}
	}
	return reader.out, nil
}

// budgetedReader collects file contents up to a total size.
type budgetedReader struct {
	limit int64
	used  int64
	out   map[string][]byte
}

// add adds one file, unless it is not a regular file (a symlink or a submodule, which a build never
// follows) or the budget is spent.
func (b *budgetedReader) add(p string, f *object.File) error {
	if f.Mode != filemode.Regular && f.Mode != filemode.Executable {
		return nil
	}
	b.used += f.Size
	if b.used > b.limit {
		return fmt.Errorf("the files of the build hold more than %d bytes", b.limit)
	}
	r, err := f.Reader()
	if err != nil {
		return fmt.Errorf("read %s: %w", p, err)
	}
	defer func() { _ = r.Close() }()
	content, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("read %s: %w", p, err)
	}
	b.out[p] = content
	return nil
}
