// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"io/fs"
	"os"
	"path"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// ReadDir reads the tree under dir as it is on disk, for New: every regular file, by slash path
// relative to dir. The .git directory and symlinks are left out, and nothing is read outside dir.
// It is the reader of the tools that draw a checkout (depgraph-explorer, manifest-analyzer); the
// operator reads its trees from the repository's object store instead.
func ReadDir(dir string) ([]manifestedit.FileContent, error) {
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
	return out, nil
}
