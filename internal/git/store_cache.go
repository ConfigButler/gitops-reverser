// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"sync"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// storeCache keeps the ManifestStore each folder's batch built, so the next batch of a folder whose
// scope did not change takes it instead of building it again: the scan is parsed, every document
// modeled and every root's render attributed once per change of what the folder reads, not once
// per write. A worker's views share one cache. An entry is keyed by everything the store reads
// (storeKey), so a write elsewhere in the tree keeps it, and one that changed the folder, a base it
// renders or the type mapping finds no entry and builds again. One entry per folder: a new key
// replaces the old one, so the cache holds no more stores than the worker has folders.
//
// A store is read-only once built: a batch plans against it and swaps a store of its own in for a
// re-entering object (stagedRender), never changing the one it was given.
type storeCache struct {
	mu     sync.Mutex
	byBase map[string]cachedStore
}

type cachedStore struct {
	key   string
	store *manifestanalyzer.ManifestStore
}

func newStoreCache() *storeCache { return &storeCache{byBase: map[string]cachedStore{}} }

// store is the folder's store under key, built by build when the cache holds none. An empty key
// is not cacheable, and builds every time; so does a nil cache.
func (c *storeCache) store(
	base, key string, build func() *manifestanalyzer.ManifestStore,
) *manifestanalyzer.ManifestStore {
	if c == nil || key == "" {
		return build()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.byBase[base]; ok && e.key == key {
		return e.store
	}
	s := build()
	c.byBase[base] = cachedStore{key: key, store: s}
	return s
}

// folderStore is the store of a folder's scope: the one the view's cache holds for the same scope,
// type mapping and declared namespace, or a new one.
func folderStore(
	ctx context.Context,
	scoped renderScopeResult,
	mapper typeset.Lookup,
	namespaces namespacePolicy,
) *manifestanalyzer.ManifestStore {
	declared := namespaces.declaredNamespace()
	key := ""
	if m, ok := mapperKey(mapper); ok && scoped.storeKey != "" {
		key = scoped.storeKey + "|" + m + "|" + declared
	}
	var stores *storeCache
	if scoped.view != nil {
		stores = scoped.view.stores
	}
	return stores.store(scoped.renderBase+"|"+scoped.writeSubdir, key, func() *manifestanalyzer.ManifestStore {
		return manifestanalyzer.BuildStoreFromScan(ctx, scoped.scan, mapper, manifestanalyzer.WriterAllowlist(),
			manifestanalyzer.WithDeclaredNamespace(declared),
			manifestanalyzer.WithBuilds(scoped.builds()))
	})
}

// revisioned is a type mapping that says when its answers change.
type revisioned interface {
	Revision() uint64
}

// mapperKey names a type mapping and the revision of its answers. A mapping that cannot say when
// its answers change is not cacheable; no mapping (the CLI's, structure only) answers nothing.
func mapperKey(mapper typeset.Lookup) (string, bool) {
	if mapper == nil {
		return "none", true
	}
	r, ok := mapper.(revisioned)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%p@%d,%t", mapper, r.Revision(), mapper.Ready()), true
}

// scopeKey is a digest of everything a folder's store reads from the view: every entry under
// base (a file by its content, a link or a file the graph cannot hold by its path), and what the
// folder's builds read outside it (each file by its content, each directory they looked into by
// the files it holds). It is "" when a build failed: what a failed build reads is not known.
func (v *treeView) scopeKey(base string, reads buildScope) string {
	if !reads.complete {
		return ""
	}
	h := sha256.New()
	write := func(parts ...string) {
		for _, p := range parts {
			_, _ = io.WriteString(h, p)
			_, _ = h.Write([]byte{0})
		}
	}
	write("base", base)
	files := v.graph.FilesUnder(base)
	files = append(files, reads.files...)
	for _, f := range files {
		digest, _ := v.graph.Digest(f)
		write("file", f, digest)
	}
	for _, d := range reads.dirs {
		write("dir", d)
		for _, f := range v.graph.FilesUnder(d) {
			write(f)
		}
	}
	for _, p := range sortedKeysUnder(v.links, base) {
		write("link", p, v.links[p].String())
	}
	for _, p := range sortedKeysUnder(v.unheld, base) {
		write("unheld", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sortedKeysUnder are the keys of m at or under base, sorted.
func sortedKeysUnder[V any](m map[string]V, base string) []string {
	var out []string
	for p := range m {
		if pathWithin(p, base) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
