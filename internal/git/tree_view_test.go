// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// viewOfDir is the view of a directory on disk, as the tests lay a tree out: its regular files,
// and its symlinks as links. A .git directory is left out.
func viewOfDir(t *testing.T, root string) *treeView {
	t.Helper()
	var files []manifestedit.FileContent
	links := map[string]filemode.FileMode{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil || rel == "." {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir() && d.Name() == ".git":
			return filepath.SkipDir
		case d.Type()&fs.ModeSymlink != 0:
			links[rel] = filemode.Symlink
		case d.Type().IsRegular():
			content, readErr := os.ReadFile(p)
			if readErr != nil {
				return readErr
			}
			files = append(files, manifestedit.FileContent{Path: rel, Content: content})
		}
		return nil
	}))
	v := viewOfFiles(files)
	v.links = links
	return v
}

// stageWorktree stages everything a test wrote into the worktree, as the operator's own writes are
// staged: a plan reads the tree the next commit records, which is the index.
func stageWorktree(t *testing.T, worktree *gogit.Worktree) {
	t.Helper()
	require.NoError(t, worktree.AddWithOptions(&gogit.AddOptions{All: true}))
}

// materializeTree writes tree under root.
func materializeTree(root string, tree plannedTree) error {
	for rel, content := range tree {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(full, content, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// The writer's view is the tree the next commit records: what the index holds, whatever the disk
// holds besides. Staging a change moves the view, and only by the files whose blob changed; a file
// written but not staged is not in it; a symlink is a link, never content.
func TestCheckoutView_IsTheIndex(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)
	write := func(rel, content string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	write("apps/a.yaml", configMapDoc("apps", "a", map[string]string{"k": "1"}))
	write("apps/b.yaml", configMapDoc("apps", "b", map[string]string{"k": "1"}))
	stageWorktree(t, worktree)
	_, err = worktree.Commit("seed", &gogit.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com"}})
	require.NoError(t, err)

	w := &BranchWorker{}
	first, err := w.checkoutView(repo)
	require.NoError(t, err)
	assert.Equal(t, []string{"apps/a.yaml", "apps/b.yaml"}, first.graph.FilesUnder(""))

	write("apps/a.yaml", configMapDoc("apps", "a", map[string]string{"k": "2"}))
	_, err = worktree.Add("apps/a.yaml")
	require.NoError(t, err)
	_, err = worktree.Remove("apps/b.yaml")
	require.NoError(t, err)
	write("apps/unstaged.yaml", configMapDoc("apps", "unstaged", nil))
	require.NoError(t, os.Symlink("a.yaml", filepath.Join(root, "apps", "link.yaml")))
	_, err = worktree.Add("apps/link.yaml")
	require.NoError(t, err)

	second, err := w.checkoutView(repo)
	require.NoError(t, err)
	assert.Equal(t, []string{"apps/a.yaml"}, second.graph.FilesUnder(""))
	content, held, err := second.file("apps/a.yaml")
	require.NoError(t, err)
	require.True(t, held)
	assert.Contains(t, string(content), "k: 2")
	assert.Equal(t, map[string]filemode.FileMode{"apps/link.yaml": filemode.Symlink}, second.links)
	assert.Equal(t, 1, second.graph.Work().FilesParsed, "only the file whose blob changed is read again")

	_, _, err = first.file("apps/b.yaml")
	require.NoError(t, err, "a view is never changed once built")
	assert.Equal(t, []string{"apps/a.yaml", "apps/b.yaml"}, first.graph.FilesUnder(""))

	scoped, err := scanRenderScope(second, "apps", nil)
	require.NoError(t, err)
	require.Len(t, scoped.scan.Foreign, 1, "the link is foreign content of the folder")
	assert.Equal(t, "link.yaml", scoped.scan.Foreign[0].Path)
}

// A blob the view could not read is read again at the next view, not kept failed until its file
// changes: the folder recovers once the object is back.
func TestCheckoutView_RetriesABlobItCouldNotRead(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "apps"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "apps", "a.yaml"),
		[]byte(configMapDoc("apps", "a", map[string]string{"k": "1"})), 0o600))
	hash, err := worktree.Add("apps/a.yaml")
	require.NoError(t, err)
	object := filepath.Join(root, ".git", "objects", hash.String()[:2], hash.String()[2:])
	require.NoError(t, os.Rename(object, object+".away"))

	w := &BranchWorker{}
	view, err := w.checkoutView(repo)
	require.NoError(t, err)
	_, _, readErr := view.file("apps/a.yaml")
	require.Error(t, readErr, "the blob is missing")

	require.NoError(t, os.Rename(object+".away", object))
	view, err = w.checkoutView(repo)
	require.NoError(t, err)
	content, held, readErr := view.file("apps/a.yaml")
	require.NoError(t, readErr)
	require.True(t, held)
	assert.Contains(t, string(content), "name: a")
}

// Every view update is timed, the first view apart from the catch-ups after it: an update runs on
// the worker goroutine, and its time is time later events wait.
func TestCheckoutView_RecordsEveryUpdate(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	worktree := newWorktreeForTest(t)
	repo, err := gogit.PlainOpen(worktree.Filesystem().Root())
	require.NoError(t, err)
	w := &BranchWorker{GitBranch: k8stypes.NamespacedName{Namespace: "default", Name: "view-update-metric"}}

	count := func(update string) uint64 {
		n, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_git_view_update_duration_seconds",
			map[string]string{"gitbranch_name": "view-update-metric", "update": update})
		return n
	}
	_, err = w.checkoutView(repo)
	require.NoError(t, err)
	_, err = w.checkoutView(repo)
	require.NoError(t, err)
	_, err = w.checkoutView(repo)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), count(viewUpdateFresh))
	assert.Equal(t, uint64(2), count(viewUpdateIncremental))
}

// A Git path with a backslash is one file on Linux; the graph would read the backslash as a
// separator. The view holds such a file apart, and a scan of its folder names it as foreign
// content instead of reading it at another path.
func TestCheckoutView_HoldsABackslashPathApart(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app", `a\b.yaml`),
		[]byte(configMapDoc("app", "b", nil)), 0o600))
	stageWorktree(t, worktree)

	w := &BranchWorker{}
	view, err := w.checkoutView(repo)
	require.NoError(t, err)
	assert.Empty(t, view.graph.FilesUnder(""))
	view, err = w.checkoutView(repo)
	require.NoError(t, err)
	assert.Empty(t, view.graph.FilesUnder(""), "the next view holds it apart the same way")

	scoped, err := scanRenderScope(view, "app", nil)
	require.NoError(t, err)
	assert.Empty(t, scoped.scan.YAMLFiles)
	require.Len(t, scoped.scan.Foreign, 1)
	assert.Equal(t, `a\b.yaml`, scoped.scan.Foreign[0].Path)
}

// A file the graph cannot hold is still asked about the ignore rules first: an ignored file is
// never read, so a backslash in its name does not refuse the folder.
func TestCheckoutView_IgnoresABackslashPathTheIgnoreFileExcludes(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app", `old\notes.txt`), []byte("notes\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app", `old\cm.yaml`),
		[]byte(configMapDoc("app", "cm", nil)), 0o600))
	stageWorktree(t, worktree)

	view, err := (&BranchWorker{}).checkoutView(repo)
	require.NoError(t, err)
	scoped, err := scanRenderScope(view, "app", []string{"*.txt"})
	require.NoError(t, err)
	assert.NotContains(t, scoped.scan.NonYAML, `old\notes.txt`)
	require.Len(t, scoped.scan.Foreign, 1, "the file the ignore file does not exclude is still foreign")
	assert.Equal(t, `old\cm.yaml`, scoped.scan.Foreign[0].Path)
}

// The folder a GitTarget names is normalized before it is checked: "./linked/target" is under the
// symlink "linked" as much as "linked/target" is.
func TestScanRenderScope_NormalizesTheFolderBeforeTheLinkCheck(t *testing.T) {
	view := viewOfFiles(nil)
	view.links = map[string]filemode.FileMode{"linked": filemode.Symlink}
	_, err := scanRenderScope(view, "./linked/target", nil)
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, manifestanalyzer.IssueForeignSymlink, refused.Issues[0].Kind)
}

// A file kustomize reads is in the scan whatever its extension: a strategic-merge patch named
// labels.patch is a document the store must see.
func TestScanRenderScope_KeepsAPatchWithAnyExtension(t *testing.T) {
	view := viewOfFiles([]manifestedit.FileContent{
		{
			Path:    "app/kustomization.yaml",
			Content: []byte("resources: [cm.yaml]\npatches:\n- path: ../shared/labels.patch\n"),
		},
		{Path: "app/cm.yaml", Content: []byte(configMapDoc("app", "cm", nil))},
		{Path: "shared/labels.patch", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n" +
			"  namespace: app\n  labels:\n    team: a\n")},
	})
	scoped, err := scanRenderScope(view, "app", nil)
	require.NoError(t, err)
	var paths []string
	for _, f := range scoped.scan.YAMLFiles {
		paths = append(paths, f.Path)
	}
	assert.Contains(t, paths, "shared/labels.patch")
	assert.True(t, scoped.readsKnown)
}

// A build that fails stopped reading at its error, so the scope does not hold all it reads.
func TestScanRenderScope_AFailingBuildLeavesTheReadsUnknown(t *testing.T) {
	view := viewOfFiles([]manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [missing.yaml, ../base]\n")},
		{Path: "base/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		{Path: "base/cm.yaml", Content: []byte(configMapDoc("app", "cm", nil))},
	})
	scoped, err := scanRenderScope(view, "app", nil)
	require.NoError(t, err)
	assert.False(t, scoped.readsKnown)
}

// A build that reads a file the GitTarget's spec.ignoredFiles excludes is one the operator does not
// reason about: the scan leaves the file out, so the store's build of it fails, naming it, and the
// folder is refused.
func TestNewWriteBatch_RefusesABuildThatReadsAnIgnoredFile(t *testing.T) {
	view := viewOfFiles([]manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [cm.yaml, hidden.yaml]\n")},
		{Path: "app/cm.yaml", Content: []byte(configMapDoc("app", "cm", nil))},
		{Path: "app/hidden.yaml", Content: []byte(configMapDoc("app", "hidden", nil))},
	})
	scoped, err := scanRenderScope(view, "app", []string{"hidden.yaml"})
	require.NoError(t, err)
	batch := newWriteBatch(context.Background(), newContentWriter(types.SensitiveResourcePolicy{}), nil,
		scoped, batchTarget{})
	require.Error(t, batch.refusal())
	var messages []string
	for _, d := range batch.store.Diagnostics {
		messages = append(messages, d.Message)
	}
	assert.Contains(t, strings.Join(messages, "\n"),
		`app/hidden.yaml, which spec.ignoredFiles entry "hidden.yaml" excludes`)
}

// A negation cannot bring back a file under an ignored folder: the scan never descends the folder,
// so a build that reads a file in it is refused like one that reads an ignored file.
func TestNewWriteBatch_RefusesABuildThatReadsAFileUnderAnIgnoredFolder(t *testing.T) {
	view := viewOfFiles([]manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [cm.yaml, scratch/cm.yaml]\n")},
		{Path: "app/cm.yaml", Content: []byte(configMapDoc("app", "cm", nil))},
		{Path: "app/scratch/cm.yaml", Content: []byte(configMapDoc("app", "scratch", nil))},
	})
	scoped, err := scanRenderScope(view, "app", []string{"scratch/", "!scratch/cm.yaml"})
	require.NoError(t, err)
	for _, f := range scoped.scan.YAMLFiles {
		require.NotEqual(t, "scratch/cm.yaml", f.Path, "the scan does not descend an ignored folder")
	}
	batch := newWriteBatch(context.Background(), newContentWriter(types.SensitiveResourcePolicy{}), nil,
		scoped, batchTarget{})
	require.Error(t, batch.refusal())
	var messages []string
	for _, d := range batch.store.Diagnostics {
		messages = append(messages, d.Message)
	}
	assert.Contains(t, strings.Join(messages, "\n"),
		`app/scratch/cm.yaml, which spec.ignoredFiles entry "scratch/" excludes`)
}

// A configMapGenerator that reads a Markdown file reads a file a default ignore pattern excludes:
// the build is refused, naming the default and the entry that takes the file back, and that entry
// lets the build through.
func TestNewWriteBatch_ABuildThatReadsMarkdownNamesTheDefaultPattern(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte(
			"resources: [cm.yaml]\nconfigMapGenerator:\n- name: site\n  files: [docs/guide.md]\n" +
				"generatorOptions:\n  disableNameSuffixHash: true\n")},
		{Path: "app/cm.yaml", Content: []byte(configMapDoc("app", "cm", nil))},
		{Path: "app/docs/guide.md", Content: []byte("# guide\n")},
	}
	scoped, err := scanRenderScope(viewOfFiles(files), "app", nil)
	require.NoError(t, err)
	batch := newWriteBatch(context.Background(), newContentWriter(types.SensitiveResourcePolicy{}), nil,
		scoped, batchTarget{})
	require.Error(t, batch.refusal())
	var messages []string
	for _, d := range batch.store.Diagnostics {
		messages = append(messages, d.Message)
	}
	assert.Contains(t, strings.Join(messages, "\n"), `app/docs/guide.md, which the default ignore pattern "*.md" `+
		`(a spec.ignoredFiles entry "!docs/guide.md" takes it back) excludes`)

	scoped, err = scanRenderScope(viewOfFiles(files), "app", []string{"!docs/guide.md"})
	require.NoError(t, err)
	batch = newWriteBatch(context.Background(), newContentWriter(types.SensitiveResourcePolicy{}), nil,
		scoped, batchTarget{})
	require.NoError(t, batch.refusal(), "the entry takes the generator's input back")
}

// The fan-in of a file is counted in the tree the batch would commit as well: a batch that edits a
// file one root reads and lists it in a second kustomization gives it a second reader, and is
// refused.
func TestFanInPrecondition_CountsTheReadersTheBatchAdds(t *testing.T) {
	kust := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"
	view := viewOfFiles([]manifestedit.FileContent{
		{Path: "other/kustomization.yaml", Content: []byte(kust + "resources: [../app/shared.yaml]\n")},
		{Path: "app/kustomization.yaml", Content: []byte(kust + "resources: [own.yaml]\n")},
		{Path: "app/own.yaml", Content: []byte(configMapDoc("app", "own", nil))},
		{Path: "app/shared.yaml", Content: []byte(configMapDoc("app", "shared", map[string]string{"k": "1"}))},
	})
	scoped, err := scanRenderScope(view, "app", nil)
	require.NoError(t, err)
	batch := newWriteBatch(context.Background(), newContentWriter(types.SensitiveResourcePolicy{}), nil,
		scoped, batchTarget{})
	at := func(p string) string { return relUnder(scoped.renderBase, p) }
	batch.buffer(at("app/shared.yaml")).current = []byte(configMapDoc("app", "shared", map[string]string{"k": "2"}))
	require.NoError(t, batch.fanInPrecondition(), "one root reads the file before the batch and after it")

	batch.buffer(at("app/kustomization.yaml")).current = []byte(kust + "resources: [own.yaml, shared.yaml]\n")
	batch.committed = nil
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, batch.fanInPrecondition(), &refused)
	assert.Equal(t, manifestanalyzer.IssueWriteFanIn, refused.Issues[0].Kind)
	assert.Equal(t, at("app/shared.yaml"), refused.Issues[0].Path)
}

// The writer's scan lists a leftover .gittargetignore as the analyzer's does: it refuses nothing, and
// the layout the GitTarget publishes names it.
func TestScanRenderScope_ALeftoverGitTargetIgnoreIsReported(t *testing.T) {
	view := viewOfFiles([]manifestedit.FileContent{
		{Path: "app/cm.yaml", Content: []byte(configMapDoc("app", "cm", nil))},
		{Path: "app/.gittargetignore", Content: []byte("cm.yaml\n")},
	})
	scoped, err := scanRenderScope(view, "app", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{".gittargetignore"}, scoped.scan.Obsolete)
	assert.Empty(t, scoped.scan.Foreign)
	batch := newWriteBatch(context.Background(), newContentWriter(types.SensitiveResourcePolicy{}), nil,
		scoped, batchTarget{})
	require.NoError(t, batch.refusal())
	assert.Equal(t, []string{".gittargetignore"},
		manifestanalyzer.ResolveLayout(batch.store, batch.writeSubdir).ObsoleteFiles)
}
