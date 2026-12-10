// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// FromDir builds the graph of the tree under dir as it is on disk: every regular file, by slash path
// relative to dir. The .git directory and symlinks are left out, and nothing is read outside dir.
// It is for the tools that draw a checkout (depgraph-explorer, manifest-analyzer); the operator
// reads its trees from the repository's object store instead. The graph reads a file that holds no
// manifest when something asks for it, so dir must stay as it is while the graph is used. opts.Read
// is not used.
func FromDir(dir string, opts Options) (*Graph, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	defer root.Close()
	var changes []FileChange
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
		info, err := d.Info()
		if err != nil {
			return err
		}
		changes = append(changes, FileChange{Path: path.Clean(p), Blob: diskBlob(p, info)})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	opts.Read = diskReader(dir)
	g := Empty(opts).Apply(changes)
	for _, c := range changes {
		if g.Unread(c.Path) {
			_, _, err := g.File(c.Path)
			return nil, fmt.Errorf("reading %s: %s: %w", dir, c.Path, err)
		}
	}
	return g, nil
}

// diskBlob names the content of a file on disk: its size, when it was last changed, and its path.
func diskBlob(p string, info fs.FileInfo) string {
	return fmt.Sprintf("%d|%d|%s", info.Size(), info.ModTime().UnixNano(), path.Clean(p))
}

// diskReader reads the files diskBlob names under dir, and nothing outside it.
func diskReader(dir string) BlobReader {
	return func(blob string, limit int64) ([]byte, error) {
		_, named, _ := strings.Cut(blob, "|")
		_, p, ok := strings.Cut(named, "|")
		if !ok {
			return nil, fmt.Errorf("%q names no file on disk", blob)
		}
		f, err := os.OpenInRoot(dir, p)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		return manifestanalyzer.ReadWithin(f, info.Size(), limit)
	}
}
