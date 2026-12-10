// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"sync"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"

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
	mu    sync.Mutex
	repo  *gogit.Repository
	sizes *packedSizes // of repo
	root  string
}

// during makes the source read through repo until the returned function is called, and the checkout of
// repo from then on.
func (s *blobSource) during(repo *gogit.Repository) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repo, s.sizes = repo, newPackedSizes(repo)
	if worktree, err := repo.Worktree(); err == nil {
		s.root = worktree.Filesystem().Root()
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = s.sizes.close()
		s.repo, s.sizes = nil, nil
	}
}

// read returns a blob's content, or a manifestanalyzer.FileTooLargeError for one of more than limit
// bytes, whose content is never built (packedSizes).
func (s *blobSource) read(hash string, limit int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repo != nil {
		return readBlobWithin(s.repo, s.sizes, hash, limit)
	}
	repo, err := gogit.PlainOpen(s.root)
	if err != nil {
		return nil, fmt.Errorf("open the checkout: %w", err)
	}
	defer func() { _ = repo.Close() }()
	sizes := newPackedSizes(repo)
	defer func() { _ = sizes.close() }()
	return readBlobWithin(repo, sizes, hash, limit)
}

// readBlobWithin reads a blob of the repository's object store, unless it holds more than limit bytes.
func readBlobWithin(repo *gogit.Repository, sizes *packedSizes, hash string, limit int64) ([]byte, error) {
	h := plumbing.NewHash(hash)
	size, err := sizes.size(h)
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
