// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bufio"
	"fmt"
	"math"
	"path"
	"sync"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	packutil "github.com/go-git/go-git/v6/plumbing/format/packfile/util"
	"github.com/go-git/go-git/v6/storage/filesystem"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// blobSource reads the blobs of a worker's checkout for its graph (depgraph.BlobReader), for as long as
// the graph is used. It keeps no repository open: an opened one holds the last blobs read in a cache
// of up to 96 MiB, and a worker keeps its graph, so every connected branch would keep that cache too.
// A view being caught up reads through the repository its caller opened (during); a later read, of a
// file a build or the writer asks for, opens the checkout for itself.
//
// It takes no lock of the worker's, so a read works whether or not the caller holds repoMu: a blob is
// never changed once written.
type blobSource struct {
	mu   sync.Mutex
	repo *gogit.Repository
	root string
}

// during makes the source read through repo until the returned function is called, and the checkout of
// repo from then on.
func (s *blobSource) during(repo *gogit.Repository) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repo = repo
	if worktree, err := repo.Worktree(); err == nil {
		s.root = worktree.Filesystem().Root()
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.repo = nil
	}
}

// read returns a blob's content, or a manifestanalyzer.FileTooLargeError for one of more than limit
// bytes, whose content is never built (blobSize).
func (s *blobSource) read(hash string, limit int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repo != nil {
		return readBlobWithin(s.repo, hash, limit)
	}
	repo, err := gogit.PlainOpen(s.root)
	if err != nil {
		return nil, fmt.Errorf("open the checkout: %w", err)
	}
	defer func() { _ = repo.Close() }()
	return readBlobWithin(repo, hash, limit)
}

// readBlobWithin reads a blob of the repository's object store, unless it holds more than limit bytes.
func readBlobWithin(repo *gogit.Repository, hash string, limit int64) ([]byte, error) {
	h := plumbing.NewHash(hash)
	size, err := blobSize(repo, h)
	if err != nil {
		return nil, err
	}
	if size > limit {
		return nil, &manifestanalyzer.FileTooLargeError{Size: size, Limit: limit}
	}
	blob, err := repo.BlobObject(h)
	if err != nil {
		return nil, err
	}
	r, err := blob.Reader()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return manifestanalyzer.ReadWithin(r, size, limit)
}

// blobSize is the size of a blob, without building its content. EncodedObjectSize does build it for a
// blob a pack holds as a delta, which is how a clone holds every file that resembles another one: it
// applies the delta to its base, in memory, to count the result. The delta itself begins with that
// count, so only the delta is read here.
func blobSize(repo *gogit.Repository, h plumbing.Hash) (int64, error) {
	storage, ok := repo.Storer.(*filesystem.Storage)
	if !ok || isLoose(storage, h) {
		return repo.Storer.EncodedObjectSize(h) // a loose object's header holds its size
	}
	obj, err := storage.DeltaObject(plumbing.AnyObject, h)
	if err != nil {
		return 0, err
	}
	delta, ok := obj.(plumbing.DeltaObject)
	if !ok {
		return obj.Size(), nil
	}
	r, err := delta.Reader()
	if err != nil {
		return 0, err
	}
	defer func() { _ = r.Close() }()
	head := bufio.NewReader(r)
	if _, err := packutil.DecodeLEB128FromReader(head); err != nil { // the size of the base
		return 0, fmt.Errorf("read the delta of %s: %w", h, err)
	}
	size, err := packutil.DecodeLEB128FromReader(head)
	if err != nil {
		return 0, fmt.Errorf("read the delta of %s: %w", h, err)
	}
	if size > math.MaxInt64 {
		return 0, fmt.Errorf("the delta of %s says its size is %d", h, size)
	}
	return int64(size), nil
}

// isLoose reports an object the repository holds in a file of its own, not in a pack.
func isLoose(storage *filesystem.Storage, h plumbing.Hash) bool {
	name := h.String()
	_, err := storage.Filesystem().Stat(path.Join("objects", name[:2], name[2:]))
	return err == nil
}
