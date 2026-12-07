// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/plumbing/object"
)

const (
	sopsConfigFileName        = ".sops.yaml"
	gitTargetIgnoreFileName   = ".gittargetignore"
	bootstrapTemplateDir      = "bootstrapped-repo-template"
	bootstrapTemplateFilePerm = 0600
)

//go:embed bootstrapped-repo-template/* bootstrapped-repo-template/.sops.yaml bootstrapped-repo-template/.gittargetignore
var bootstrapTemplateFS embed.FS

type bootstrapTemplateData struct {
	AgeRecipients []string
}

type pathBootstrapOptions struct {
	Enabled           bool
	TemplateData      bootstrapTemplateData
	IncludeSOPSConfig bool
}

func ensureBootstrapTemplateInPath(
	repo *gogit.Repository,
	targetPath string,
	options pathBootstrapOptions,
) error {
	if !options.Enabled {
		return nil
	}

	worktree, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("failed to get worktree: %w", err)
	}

	if err := stageBootstrapTemplateInPath(worktree, targetPath, options); err != nil {
		return err
	}

	return nil
}

func stageBootstrapTemplateInPath(worktree *gogit.Worktree, targetPath string, options pathBootstrapOptions) error {
	entries, err := fs.ReadDir(bootstrapTemplateFS, bootstrapTemplateDir)
	if err != nil {
		return fmt.Errorf("failed to read bootstrap template directory: %w", err)
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	targetDir, err := bootstrapTargetDirectory(worktree, targetPath)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if shouldSkipBootstrapEntry(entry, options) {
			continue
		}
		if err := stageBootstrapTemplateEntry(worktree, targetPath, targetDir, entry.Name(), options); err != nil {
			return err
		}
	}

	return nil
}

func bootstrapTargetDirectory(worktree *gogit.Worktree, targetPath string) (string, error) {
	root := worktree.Filesystem().Root()
	if targetPath == "" {
		return root, nil
	}

	if err := refuseSymlinkIn(root, filepath.ToSlash(targetPath)); err != nil {
		return "", fmt.Errorf("failed to create bootstrap target path %s: %w", targetPath, err)
	}
	targetDir := filepath.Join(root, targetPath)
	if err := os.MkdirAll(targetDir, 0750); err != nil {
		return "", fmt.Errorf("failed to create bootstrap target path %s: %w", targetPath, err)
	}

	return targetDir, nil
}

func shouldSkipBootstrapEntry(entry fs.DirEntry, options pathBootstrapOptions) bool {
	if entry.IsDir() {
		return true
	}
	return entry.Name() == sopsConfigFileName && !options.IncludeSOPSConfig
}

func stageBootstrapTemplateEntry(
	worktree *gogit.Worktree,
	targetPath string,
	targetDir string,
	entryName string,
	options pathBootstrapOptions,
) error {
	content, err := readBootstrapTemplateContent(entryName, options)
	if err != nil {
		return err
	}

	// The folder was checked; the file itself may be a symlink, dangling or not, that a write
	// would follow out of the checkout.
	rel := path.Join(filepath.ToSlash(targetPath), entryName)
	if err := refuseSymlinkIn(worktree.Filesystem().Root(), rel); err != nil {
		return fmt.Errorf("failed to write bootstrap file %s: %w", entryName, err)
	}
	destinationPath := filepath.Join(targetDir, entryName)
	if err := writeBootstrapFileIfMissing(destinationPath, entryName, content); err != nil {
		return err
	}

	return stageBootstrapFile(worktree, targetPath, entryName)
}

func readBootstrapTemplateContent(entryName string, options pathBootstrapOptions) ([]byte, error) {
	templatePath := path.Join(bootstrapTemplateDir, entryName)
	content, err := bootstrapTemplateFS.ReadFile(templatePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read bootstrap template %s: %w", entryName, err)
	}

	if entryName != sopsConfigFileName {
		return content, nil
	}

	rendered, err := renderSOPSBootstrapTemplate(content, options.TemplateData)
	if err != nil {
		return nil, err
	}

	return rendered, nil
}

func writeBootstrapFileIfMissing(destinationPath, entryName string, content []byte) error {
	if _, err := os.Stat(destinationPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to stat bootstrap target %s: %w", entryName, err)
	}

	if err := os.WriteFile(destinationPath, content, bootstrapTemplateFilePerm); err != nil {
		return fmt.Errorf("failed to write bootstrap file %s: %w", entryName, err)
	}

	return nil
}

func stageBootstrapFile(worktree *gogit.Worktree, targetPath, entryName string) error {
	gitPath := entryName
	if targetPath != "" {
		gitPath = filepath.ToSlash(filepath.Join(targetPath, entryName))
	}

	if _, err := worktree.Add(gitPath); err != nil {
		return fmt.Errorf("failed to stage bootstrap file %s: %w", entryName, err)
	}

	return nil
}

func renderSOPSBootstrapTemplate(raw []byte, data bootstrapTemplateData) ([]byte, error) {
	if len(data.AgeRecipients) == 0 {
		return nil, fmt.Errorf("failed to render bootstrap file %s: missing age recipients", sopsConfigFileName)
	}
	for _, recipient := range data.AgeRecipients {
		if strings.TrimSpace(recipient) == "" {
			return nil, fmt.Errorf("failed to render bootstrap file %s: empty age recipient", sopsConfigFileName)
		}
	}

	tmpl, err := template.New(sopsConfigFileName).Parse(string(raw))
	if err != nil {
		return nil, fmt.Errorf("failed to parse bootstrap template %s: %w", sopsConfigFileName, err)
	}

	var rendered bytes.Buffer
	if err := tmpl.Execute(&rendered, data); err != nil {
		return nil, fmt.Errorf("failed to render bootstrap template %s: %w", sopsConfigFileName, err)
	}

	return rendered.Bytes(), nil
}

// discardUncommittedBootstrap takes back the bootstrap files a write that changed nothing staged in
// the folders of its events: those HEAD does not hold. They are written again by the folder's next
// write that changes something, and commit with it.
func discardUncommittedBootstrap(worktree *gogit.Worktree, events []Event) error {
	seen := map[string]struct{}{}
	for _, event := range events {
		base := sanitizePath(event.Path)
		if _, done := seen[base]; done {
			continue
		}
		seen[base] = struct{}{}
		if err := discardUncommittedBootstrapIn(worktree, base, event.BootstrapOptions); err != nil {
			return err
		}
	}
	return nil
}

// discardUncommittedBootstrapIn takes back the bootstrap files staged in the folder base that HEAD
// does not hold, and the directories they leave empty.
func discardUncommittedBootstrapIn(worktree *gogit.Worktree, base string, options pathBootstrapOptions) error {
	if !options.Enabled {
		return nil
	}
	// On an unborn branch HEAD holds nothing, so every bootstrap file staged is taken back.
	tree, err := headTree(worktree.Filesystem().Root())
	if err != nil && !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return fmt.Errorf("read HEAD to take back the bootstrap files: %w", err)
	}
	entries, err := fs.ReadDir(bootstrapTemplateFS, bootstrapTemplateDir)
	if err != nil {
		return fmt.Errorf("failed to read bootstrap template directory: %w", err)
	}
	var removed []string
	for _, entry := range entries {
		if shouldSkipBootstrapEntry(entry, options) {
			continue
		}
		gitPath := path.Join(base, entry.Name())
		if tree != nil {
			if _, err := tree.File(gitPath); err == nil {
				continue
			}
		}
		if err := discardStagedAddition(worktree, gitPath); err != nil {
			return err
		}
		removed = append(removed, gitPath)
	}
	// A folder the write created for its bootstrap files goes with them.
	pruneEmptyDirs(worktree, removed)
	return nil
}

// discardStagedAddition removes gitPath, a file HEAD does not hold, from the index and the disk.
func discardStagedAddition(worktree *gogit.Worktree, gitPath string) error {
	if _, err := worktree.Filesystem().Stat(gitPath); err != nil {
		return nil //nolint:nilerr // not written: nothing to take back
	}
	if _, err := worktree.Remove(gitPath); err != nil && !errors.Is(err, index.ErrEntryNotFound) {
		return fmt.Errorf("failed to unstage bootstrap file %s: %w", gitPath, err)
	}
	if err := worktree.Filesystem().Remove(gitPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove bootstrap file %s: %w", gitPath, err)
	}
	return nil
}

// headTree is the tree of the commit HEAD names in the repository at root.
func headTree(root string) (*object.Tree, error) {
	repo, err := gogit.PlainOpen(root)
	if err != nil {
		return nil, err
	}
	head, err := repo.Head()
	if err != nil {
		return nil, err
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, err
	}
	return commit.Tree()
}
