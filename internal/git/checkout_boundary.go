// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// This file is the checkout's filesystem boundary: every read, write, bootstrap and delete the
// operator makes through a plain os path goes through refuseSymlinkIn first.
//
// A symlink committed to the repository can point anywhere the process can reach. Lstat on the
// last element does not stop that: it follows symlinks in the PARENT directories, so a target
// under `linked/target`, where `linked` points out of the checkout, scans, reads and writes
// outside it. Git refuses to stage such a path, but only after the bytes were written. The rule
// is therefore the one the folder scan already applies under spec.path, extended to every
// component of the path: the operator never goes through a symlink, wherever it points.
//
// go-git's own worktree filesystem is already bound to the checkout (osfs.WithBoundOS); this
// covers the calls that join a path onto worktree.Filesystem().Root() and use the os package.
// Checking before acting is sound here because nothing but the branch worker changes the
// checkout, and it does not do so concurrently with its own reads and writes.

// errThroughSymlink is wrapped by every refusal refuseSymlinkIn returns.
var errThroughSymlink = errors.New("goes through a symlink")

// refuseSymlinkIn returns an error when rel (slash, relative to the checkout root) leaves the
// checkout or when any component of it that exists, the last one included, is a symlink. The
// components that do not exist yet are the ones a write creates, as plain directories. An empty
// rel or "." is the checkout root itself.
func refuseSymlinkIn(root, rel string) error {
	native := filepath.Clean(filepath.FromSlash(rel))
	if native == "." {
		return nil
	}
	if !filepath.IsLocal(native) {
		return fmt.Errorf("path %q leaves the checkout", rel)
	}
	current := root
	walked := ""
	for _, part := range strings.Split(native, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		walked = filepath.Join(walked, part)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("path %q: %w", rel, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("path %q %w: %q", rel, errThroughSymlink, filepath.ToSlash(walked))
		}
	}
	return nil
}

// symlinkRefusal turns a refusal of a GitTarget's own folder into an acceptance refusal, so the
// GitTarget reports it (GitPathAccepted=False) the way it reports a symlink under spec.path.
// Any other error is returned unchanged.
func symlinkRefusal(base string, err error) error {
	if !errors.Is(err, errThroughSymlink) {
		return err
	}
	return &manifestanalyzer.AcceptanceRefusedError{Issues: []manifestanalyzer.AcceptanceIssue{{
		Kind:     manifestanalyzer.IssueForeignSymlink,
		Path:     base,
		Message:  "spec.path " + err.Error() + "; the operator never reads or writes through a symlink",
		Solvable: true,
		Actor:    manifestanalyzer.ActorRepositoryAuthor,
	}}}
}
