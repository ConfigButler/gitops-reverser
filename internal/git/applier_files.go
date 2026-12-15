// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"sigs.k8s.io/kustomize/api/konfig"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// An applier that builds from the request (docs/future/folder-apply-plan.md, decision 3): the
// FolderApplier holds no Git credential, so a request to it carries the files its build reads, read
// from the commit the request names, on the worker's goroutine. They are every file of the applier's
// folder, and every file outside it a kustomize build of the folder reads (a base, a component, a
// generator input), as the worker's dependency graph recorded the build. The content is always the
// commit's, read from the object store by its hash.

// RequestFiles is what a request to an applier that builds from the request carries.
type RequestFiles struct {
	// Path is the folder the files were read for: the applier's, as its claim last published it.
	Path string
	// Files holds each file's content, by slash path from the repository root.
	Files map[string][]byte
	// Err says why the files could not be read: the request is not sent, and the attempt is tried
	// again.
	Err error
}

// maxRequestFileBytes bounds the files one request carries: base64 adds a third to them, and their paths and
// the rest of the request take a little of protocol.MaxRequestBytes too.
const maxRequestFileBytes = protocol.MaxRequestBytes / 4 * 3 / 10 * 9

// errFolderNotPublished is a FolderApplyClaim whose reconciler has not published the folder its
// FolderApplier applies yet.
var errFolderNotPublished = errors.New("the FolderApplyClaim has not published the folder its FolderApplier " +
	"applies yet (status.source.path)")

// applierFolder is the folder a claim's applier applies, as the claim last published it, and whether
// it published one. Only an applier that builds from the request needs it.
func applierFolder(claim v1alpha3.ApplierClaim) (string, bool) {
	folderApply, ok := claim.(*v1alpha3.FolderApplyClaim)
	if !ok || folderApply.Status.Source == nil || folderApply.Status.Source.Repository == "" {
		return "", false
	}
	return cleanFolder(folderApply.Status.Source.Path), true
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
	if !state.folderKnown {
		return &RequestFiles{Err: errFolderNotPublished}
	}
	files, err := l.w.commitFiles(commit, state.folder, l.w.outsideReads(state.folder, commit))
	return &RequestFiles{Path: state.folder, Files: files, Err: err}
}

// outsideReads lists the files outside dir that the build of dir at commit reads, as the graph draws it; nil when
// the tree cannot be read. A folder with no kustomization is built from one that lists every file below it, and
// every folder below it that has a kustomization: what those builds read is read too.
func (w *BranchWorker) outsideReads(dir, commit string) []string {
	g := w.graphAt(commit)
	if g == nil {
		return nil
	}
	outside := map[string]bool{}
	for _, build := range buildsAt(g, dir) {
		for _, f := range g.Render(build).Reads.Files {
			if !folderHolds(dir, f) {
				outside[f] = true
			}
		}
	}
	return sortedKeys(outside)
}

// buildsAt are the folders whose kustomization a build of dir starts from: dir itself when it has one, and
// otherwise each folder below it that has one, without looking below that one.
func buildsAt(g *depgraph.Graph, dir string) []string {
	holds := map[string]bool{}
	for _, f := range g.FilesUnder(dir) {
		if slices.Contains(konfig.RecognizedKustomizationFileNames(), path.Base(f)) {
			holds[cleanFolder(path.Dir(f))] = true
		}
	}
	if holds[dir] {
		return []string{dir}
	}
	var builds []string
	for _, at := range sortedKeys(holds) {
		if !slices.ContainsFunc(builds, func(above string) bool { return folderHolds(above, at) }) {
			builds = append(builds, at)
		}
	}
	return builds
}

// folderHolds reports whether the slash path p is at or below the folder dir ("" is the root).
func folderHolds(dir, p string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}

// commitFiles reads, from commit, every regular file at or below dir and every file of extra that
// the commit holds, by slash path from the repository root. It fails once they hold more than
// maxRequestFileBytes.
func (w *BranchWorker) commitFiles(commit, dir string, extra []string) (map[string][]byte, error) {
	repo, err := gogit.PlainOpen(w.repoPath())
	if err != nil {
		return nil, fmt.Errorf("open the checkout: %w", err)
	}
	defer func() { _ = repo.Close() }()
	c, err := repo.CommitObject(plumbing.NewHash(commit))
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", short(commit), err)
	}
	root, err := c.Tree()
	if err != nil {
		return nil, fmt.Errorf("read the tree of %s: %w", short(commit), err)
	}
	reader := &budgetedReader{limit: maxRequestFileBytes, out: map[string][]byte{}}
	if err := reader.folder(root, dir); err != nil {
		return nil, err
	}
	for _, p := range extra {
		f, err := root.File(p)
		if errors.Is(err, object.ErrFileNotFound) {
			continue
		}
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

// folder adds every regular file at or below dir of root.
func (b *budgetedReader) folder(root *object.Tree, dir string) error {
	tree := root
	if dir != "" {
		sub, err := root.Tree(dir)
		if errors.Is(err, object.ErrDirectoryNotFound) || errors.Is(err, object.ErrEntryNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the folder %s: %w", dir, err)
		}
		tree = sub
	}
	return tree.Files().ForEach(func(f *object.File) error {
		return b.add(path.Join(dir, f.Name), f)
	})
}

// add adds one file, unless it is not a regular file (a symlink or a submodule, which a build never
// follows) or the budget is spent.
func (b *budgetedReader) add(p string, f *object.File) error {
	if f.Mode != filemode.Regular && f.Mode != filemode.Executable {
		return nil
	}
	if _, done := b.out[p]; done {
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
