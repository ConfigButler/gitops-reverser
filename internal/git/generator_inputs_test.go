// SPDX-License-Identifier: Apache-2.0

package git

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// A file a configMapGenerator reads is a generator input: the kustomization registers it as used, so
// its role is decided before the ignore patterns (docs/spec/gittarget-folder-rule.md). No default
// hides it, an entry over it changes nothing, and a live edit of its key lands in it.

const siteKustomization = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: web
configMapGenerator:
  - name: site
    files:
      - nginx.conf
      - docs/guide.md
    envs:
      - config/site.env
generatorOptions:
  disableNameSuffixHash: true
`

const (
	siteNginx = "server { listen 80; }\n"
	siteGuide = "# Guide\n"
	siteEnv   = "# Colours of the site.\nCOLOR=blue\nSIZE=large\n"
)

// seedSiteWorktree writes a folder whose ConfigMap site a generator fills from nginx.conf, a
// Markdown guide and an env file under config/, beside a script there nothing reads.
func seedSiteWorktree(t *testing.T, kustomization string) (*gogit.Worktree, string) {
	t.Helper()
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	seedFile(t, root, "kustomization.yaml", kustomization)
	seedFile(t, root, "nginx.conf", siteNginx)
	seedFile(t, root, "docs/guide.md", siteGuide)
	seedFile(t, root, "config/site.env", siteEnv)
	seedFile(t, root, "config/rotate.sh", "#!/bin/sh\necho rotate\n")
	commitCorpusWorktree(t, worktree, "seed a generator folder")
	return worktree, root
}

// siteEvent is a live edit of the ConfigMap site: the data it holds, and the folder's
// spec.ignoredFiles.
func siteEvent(data map[string]interface{}, ignoredFiles ...string) Event {
	event := Event{
		Identifier: types.NewResourceIdentifier("", "v1", "configmaps", "web", "site"),
		Operation:  "UPDATE",
		Object: &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]interface{}{"name": "site", "namespace": "web"},
			"data":       data,
		}},
	}
	event.IgnoredFiles = ignoredFiles
	return event
}

// siteData is the ConfigMap site as the folder renders it, with the given keys changed.
func siteData(changes map[string]string) map[string]interface{} {
	data := map[string]interface{}{
		"nginx.conf": siteNginx, "guide.md": siteGuide, "COLOR": "blue", "SIZE": "large",
	}
	for k, v := range changes {
		data[k] = v
	}
	return data
}

// treeBytes is every file of the folder with its content, .git left out.
func treeBytes(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = string(raw)
		return nil
	}))
	return out
}

// filesThatDiffer lists the files whose content differs between two trees, or that one holds alone.
func filesThatDiffer(before, after map[string]string) []string {
	var out []string
	for p, content := range after {
		if before[p] != content {
			out = append(out, p)
		}
	}
	for p := range before {
		if _, kept := after[p]; !kept {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func TestPlanFlush_ALiveEditOfAMarkdownKeyRewritesTheMarkdownFile(t *testing.T) {
	worktree, root := seedSiteWorktree(t, siteKustomization)
	before := treeBytes(t, root)
	guide := "# Guide\n\nRead this first.\n"

	changed, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(siteData(map[string]string{"guide.md": guide}), "config/"))
	require.NoError(t, err, "no default hides a file the generator reads, and no entry is needed")
	assert.True(t, changed)
	after := treeBytes(t, root)
	assert.Equal(t, []string{"docs/guide.md"}, filesThatDiffer(before, after), "the file the key came from, alone")
	assert.Equal(t, guide, after["docs/guide.md"])
}

func TestPlanFlush_AnEnvFileUnderAnIgnoredFolderIsEditedOnItsLine(t *testing.T) {
	worktree, root := seedSiteWorktree(t, siteKustomization)
	before := treeBytes(t, root)

	changed, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(siteData(map[string]string{"COLOR": "green"}), "config/"))
	require.NoError(t, err, "config/ is ignored for its scripts; the env file the generator reads is not")
	assert.True(t, changed)
	after := treeBytes(t, root)
	assert.Equal(t, []string{"config/site.env"}, filesThatDiffer(before, after))
	assert.Equal(t, "# Colours of the site.\nCOLOR=green\nSIZE=large\n", after["config/site.env"])
}

func TestPlanFlush_AnEntryNamingAnInputChangesNothing(t *testing.T) {
	worktree, root := seedSiteWorktree(t, siteKustomization)
	guide := "# Guide, second edition\n"

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(siteData(map[string]string{"guide.md": guide}), "config/", "docs/guide.md", "docs/"))
	require.NoError(t, err, "an entry over an input changes nothing, as one over a chart does not")
	assert.Equal(t, guide, treeBytes(t, root)["docs/guide.md"])
}

func TestPlanFlush_ANewKeyOfAnEntryWithOneEnvFileLandsInIt(t *testing.T) {
	worktree, root := seedSiteWorktree(t, siteKustomization)

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(siteData(map[string]string{"SHADE": "dark"}), "config/"))
	require.NoError(t, err)
	assert.Equal(t, siteEnv+"SHADE=dark\n", treeBytes(t, root)["config/site.env"])
}

// A new key of an entry with no env file and no literals: becomes a file of its own in the folder of
// the entry's files: inputs. nginx.conf and the guide under docs are in two folders, so there is no single
// one to put it in, and the refusal names both.
func TestPlanFlush_ANewKeyOfAFilesOnlyEntryInTwoFoldersIsRefusedNamingThem(t *testing.T) {
	kustomization := strings.Replace(siteKustomization, "    envs:\n      - config/site.env\n", "", 1)
	worktree, root := seedSiteWorktree(t, kustomization)
	before := treeBytes(t, root)
	data := siteData(map[string]string{"SHADE": "dark"})
	delete(data, "COLOR")
	delete(data, "SIZE")

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(data, "config/"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `key "SHADE" is new`)
	assert.Contains(t, err.Error(), "2 folders (., docs)")
	assert.Empty(t, filesThatDiffer(before, treeBytes(t, root)))
}

// docsKustomization is an entry whose files: inputs are all in docs/, beside a second entry that
// reads one of the same files.
const docsKustomization = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: web
configMapGenerator:
  - name: site
    files:
      - docs/guide.md
      - docs/faq.md
  - name: mirror
    files:
      - docs/guide.md
generatorOptions:
  disableNameSuffixHash: true
`

// seedDocsWorktree writes the docs folder, and a file in it nothing reads.
func seedDocsWorktree(t *testing.T, kustomization string) (*gogit.Worktree, string) {
	t.Helper()
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	seedFile(t, root, "kustomization.yaml", kustomization)
	seedFile(t, root, "docs/guide.md", siteGuide)
	seedFile(t, root, "docs/faq.md", "# FAQ\n")
	seedFile(t, root, "docs/notes.md", "# Notes nothing reads\n")
	commitCorpusWorktree(t, worktree, "seed a docs generator folder")
	return worktree, root
}

// A new key of an entry whose files: inputs share one folder lands in a new file of that folder,
// named after the key, which joins the entry's files:. The default "*.md" does not stop the write:
// the file is a generator input from the moment it is planned.
func TestPlanFlush_ANewKeyOfAFilesOnlyEntryBecomesAFileInItsFolder(t *testing.T) {
	worktree, root := seedDocsWorktree(t, docsKustomization)
	before := treeBytes(t, root)
	data := map[string]interface{}{"guide.md": siteGuide, "faq.md": "# FAQ\n", "contact.md": "# Contact\n"}

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(data))
	require.NoError(t, err)
	after := treeBytes(t, root)
	assert.Equal(t, []string{"docs/contact.md", "kustomization.yaml"}, filesThatDiffer(before, after))
	assert.Equal(t, "# Contact\n", after["docs/contact.md"])
	assert.Contains(t, after["kustomization.yaml"],
		"      - docs/guide.md\n      - docs/faq.md\n      - docs/contact.md\n  - name: mirror\n")
}

// A new key whose file would take the place of one the tree holds is refused, though nothing reads
// that file: notes.md stays the team's.
func TestPlanFlush_ANewKeyNeverWritesOverAFileTheTreeHolds(t *testing.T) {
	worktree, root := seedDocsWorktree(t, docsKustomization)
	before := treeBytes(t, root)
	data := map[string]interface{}{"guide.md": siteGuide, "faq.md": "# FAQ\n", "notes.md": "# Mine now\n"}

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(data))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `key "notes.md" is new, and docs/notes.md already exists`)
	assert.Empty(t, filesThatDiffer(before, treeBytes(t, root)))
}

// An entry with no inputs at all puts a new key's file beside its kustomization.
func TestPlanFlush_ANewKeyOfAnEntryWithNoInputsLandsBesideTheKustomization(t *testing.T) {
	worktree, root := seedDocsWorktree(t, strings.Replace(docsKustomization,
		"  - name: site\n    files:\n      - docs/guide.md\n      - docs/faq.md\n", "  - name: site\n", 1))
	before := treeBytes(t, root)

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(map[string]interface{}{"motd.txt": "Welcome\n"}))
	require.NoError(t, err)
	after := treeBytes(t, root)
	assert.Equal(t, []string{"kustomization.yaml", "motd.txt"}, filesThatDiffer(before, after))
	assert.Equal(t, "Welcome\n", after["motd.txt"])
	assert.Contains(t, after["kustomization.yaml"], "  - name: site\n    files:\n      - motd.txt\n")
}

// A removed files: key leaves the entry's files:, and its file goes with it when nothing else reads
// it. faq.md goes; guide.md, which the entry mirror reads too, stays.
func TestPlanFlush_ARemovedFilesKeyTakesItsFileWhenNothingElseReadsIt(t *testing.T) {
	worktree, root := seedDocsWorktree(t, docsKustomization)
	before := treeBytes(t, root)

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(map[string]interface{}{"guide.md": siteGuide}))
	require.NoError(t, err)
	after := treeBytes(t, root)
	assert.Equal(t, []string{"docs/faq.md", "kustomization.yaml"}, filesThatDiffer(before, after))
	assert.NotContains(t, after, "docs/faq.md")

	before = after
	empty := siteEvent(nil)
	delete(empty.Object.Object, "data") // kustomize renders an entry with no inputs without data
	_, err = flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		empty)
	require.NoError(t, err)
	after = treeBytes(t, root)
	assert.Equal(t, []string{"kustomization.yaml"}, filesThatDiffer(before, after), "mirror still reads guide.md")
	assert.Contains(t, after["kustomization.yaml"], "  - name: site\n  - name: mirror\n")
}

func TestPlanFlush_AHashedEntryReadingMarkdownIsRefusedForItsHashAlone(t *testing.T) {
	kustomization := strings.Replace(siteKustomization, "generatorOptions:\n  disableNameSuffixHash: true\n", "", 1)
	worktree, root := seedSiteWorktree(t, kustomization)
	before := treeBytes(t, root)

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		siteEvent(siteData(map[string]string{"COLOR": "green"}), "config/"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disableNameSuffixHash", "the fix for a hashed entry")
	assert.NotContains(t, err.Error(), "*.md", "the Markdown input is no reason")
	assert.NotContains(t, err.Error(), "config/", "the ignored folder is no reason")
	assert.Empty(t, filesThatDiffer(before, treeBytes(t, root)))
}

// The folder rule's precedence holds for every other file: a Markdown file nothing reads stays
// ignored beside an input, and refuses the folder as foreign content once "!*.md" takes Markdown back.
func TestScanRenderScope_AMarkdownFileNothingReadsStaysIgnoredBesideAnInput(t *testing.T) {
	view := viewOfFiles(withFiles(siteFiles("app"), "app/docs/notes.md", "# Notes\n"))
	scoped, err := scanRenderScope(view, "app", []string{"config/"})
	require.NoError(t, err)
	assert.Equal(t, []string{"config/site.env", "docs/guide.md", "nginx.conf"}, inputPaths(scoped.scan))
	assert.Empty(t, scoped.scan.Foreign)

	scoped, err = scanRenderScope(view, "app", []string{"config/", "!*.md"})
	require.NoError(t, err)
	var foreign []string
	for _, f := range scoped.scan.Foreign {
		foreign = append(foreign, f.Path)
	}
	assert.Equal(t, []string{"docs/notes.md"}, foreign, "the input stays an input; the other file is foreign")
}

// A file a kustomization lists under resources: stays a resource, even when a generator reads it as
// well: a pattern over it refuses the build, naming the pattern.
func TestNewWriteBatch_AResourceAGeneratorAlsoReadsStillRefusesUnderAPattern(t *testing.T) {
	view := viewOfFiles([]manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [settings.yaml]\nconfigMapGenerator:\n" +
			"- name: copy\n  files: [settings.yaml]\ngeneratorOptions:\n  disableNameSuffixHash: true\n")},
		{Path: "app/settings.yaml", Content: []byte(configMapDoc("app", "settings", nil))},
	})
	scoped, err := scanRenderScope(view, "app", []string{"settings.yaml"})
	require.NoError(t, err)
	batch := newWriteBatch(t.Context(), newContentWriter(types.SensitiveResourcePolicy{}), nil, scoped,
		batchTarget{})
	require.Error(t, batch.refusal())
	assert.Contains(t, diagnosticMessages(batch),
		`app/settings.yaml, which spec.ignoredFiles entry "settings.yaml" excludes`)
}

// A kustomization under an ignored directory is no build of the folder, so the files its generator
// reads stay ignored with it: an examples/ folder the patterns leave out refuses nothing, though its
// kustomization reads a Markdown file.
func TestScanRenderScope_AGeneratorUnderAnIgnoredDirectoryRegistersNoInput(t *testing.T) {
	files := withFiles(siteFiles("app"), "app/examples/kustomization.yaml",
		"configMapGenerator:\n- name: example\n  files: [guide.md]\n")
	files = withFiles(files, "app/examples/guide.md", "# An example\n")
	scoped, err := scanRenderScope(viewOfFiles(files), "app", []string{"config/", "examples/"})
	require.NoError(t, err)
	assert.Equal(t, []string{"config/site.env", "docs/guide.md", "nginx.conf"}, inputPaths(scoped.scan))
	assert.Empty(t, scoped.scan.Foreign)
	batch := newWriteBatch(t.Context(), newContentWriter(types.SensitiveResourcePolicy{}), nil, scoped,
		batchTarget{})
	require.NoError(t, batch.refusal())
}

// The matcher is relative to spec.path, the scan to the render anchor: a GitTarget on an overlay that
// reads a base outside it registers its own generator's Markdown input in spec.path coordinates.
func TestScanRenderScope_AnOverlayReadingABaseRegistersItsInputsInItsOwnCoordinates(t *testing.T) {
	files := append(siteFiles("apps/prod"),
		manifestedit.FileContent{Path: "apps/base/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		manifestedit.FileContent{Path: "apps/base/cm.yaml", Content: []byte(configMapDoc("web", "base", nil))},
	)
	files[0].Content = []byte(strings.Replace(string(files[0].Content), "configMapGenerator:",
		"resources: [../base]\nconfigMapGenerator:", 1))
	scoped, err := scanRenderScope(viewOfFiles(files), "apps/prod", []string{"config/"})
	require.NoError(t, err)
	require.Equal(t, "prod", scoped.writeSubdir, "the scan is anchored above spec.path")
	assert.Equal(t, []string{"prod/config/site.env", "prod/docs/guide.md", "prod/nginx.conf"},
		inputPaths(scoped.scan))
	assert.True(t, scoped.scan.Ignore.IsInput("docs/guide.md"), "the matcher stays relative to spec.path")
	batch := newWriteBatch(t.Context(), newContentWriter(types.SensitiveResourcePolicy{}), nil, scoped,
		batchTarget{})
	require.NoError(t, batch.refusal())
}

// A base outside the folder can run a generator that reads a file inside it: the folder's build runs
// that generator, so the file is registered as an input like one of the folder's own, and "*.md"
// does not exclude it. A base no build of the folder includes registers nothing in it.
func TestScanRenderScope_ABaseOutsideTheFolderRegistersTheInputItReadsInIt(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "apps/base/kustomization.yaml", Content: []byte("configMapGenerator:\n- name: guide\n" +
			"  files: [../overlay/guide.md]\n" + unhashed)},
		{Path: "apps/overlay/kustomization.yaml", Content: []byte("resources: [../base]\n")},
		{Path: "apps/overlay/guide.md", Content: []byte("# Guide\n")},
		{Path: "apps/other/kustomization.yaml", Content: []byte("configMapGenerator:\n- name: notes\n" +
			"  files: [../overlay/notes.md]\n" + unhashed)},
		{Path: "apps/overlay/notes.md", Content: []byte("# Notes\n")},
	}
	scoped, err := scanRenderScope(viewOfFiles(files), "apps/overlay", nil)
	require.NoError(t, err)
	assert.True(t, scoped.scan.Ignore.IsInput("guide.md"), "the overlay's build runs the base's generator")
	assert.False(t, scoped.scan.Ignore.IsInput("notes.md"), "no build of the overlay runs other's generator")
	batch := newWriteBatch(t.Context(), newContentWriter(types.SensitiveResourcePolicy{}), nil, scoped,
		batchTarget{})
	require.NoError(t, batch.refusal())
}

// siteFiles is the site folder at dir, as view files.
func siteFiles(dir string) []manifestedit.FileContent {
	return []manifestedit.FileContent{
		{Path: dir + "/kustomization.yaml", Content: []byte(siteKustomization)},
		{Path: dir + "/nginx.conf", Content: []byte(siteNginx)},
		{Path: dir + "/docs/guide.md", Content: []byte(siteGuide)},
		{Path: dir + "/config/site.env", Content: []byte(siteEnv)},
		{Path: dir + "/config/rotate.sh", Content: []byte("#!/bin/sh\n")},
	}
}

// withFiles is files with one more.
func withFiles(files []manifestedit.FileContent, p, content string) []manifestedit.FileContent {
	return append(files, manifestedit.FileContent{Path: p, Content: []byte(content)})
}

// inputPaths are the scan's generator inputs, sorted.
func inputPaths(scan manifestanalyzer.FolderScan) []string {
	var out []string
	for _, f := range scan.InputFiles {
		out = append(out, f.Path)
	}
	sort.Strings(out)
	return out
}

// diagnosticMessages joins the store's diagnostics.
func diagnosticMessages(batch *writeBatch) string {
	var messages []string
	for _, d := range batch.store.Diagnostics {
		messages = append(messages, d.Message)
	}
	return strings.Join(messages, "\n")
}

// menuEvent is a live edit or delete of the ConfigMap menu, which a base's generator renders in no
// namespace.
func menuEvent(operation string, data map[string]interface{}, ignoredFiles ...string) Event {
	event := Event{
		Identifier: types.NewResourceIdentifier("", "v1", "configmaps", "", "menu"),
		Operation:  operation,
	}
	if data != nil {
		event.Object = &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]interface{}{"name": "menu"},
			"data":       data,
		}}
	}
	event.IgnoredFiles = ignoredFiles
	return event
}

const unhashed = "generatorOptions:\n  disableNameSuffixHash: true\n"

func TestPlanFlush_AnInputTwoRenderRootsReadIsRefusedNamingThem(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	seedFile(t, root, "base/kustomization.yaml", "configMapGenerator:\n  - name: menu\n    files: [docs/menu.md]\n"+
		unhashed)
	seedFile(t, root, "base/docs/menu.md", "# Menu\n")
	seedFile(t, root, "overlays/a/kustomization.yaml", "resources: [../../base]\n")
	seedFile(t, root, "overlays/b/kustomization.yaml", "resources: [../../base]\n")
	commitCorpusWorktree(t, worktree, "seed a base two overlays render")
	before := treeBytes(t, root)

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		menuEvent("UPDATE", map[string]interface{}{"menu.md": "# Menu of the day\n"}))
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	require.Len(t, refused.Issues, 1)
	assert.Equal(t, manifestanalyzer.IssueWriteFanIn, refused.Issues[0].Kind)
	assert.Equal(t, "base/docs/menu.md", refused.Issues[0].Path)
	assert.Contains(t, refused.Issues[0].Message, "(overlays/a, overlays/b)", "the roots that share the file")
	assert.Empty(t, filesThatDiffer(before, treeBytes(t, root)))
}

func TestPlanFlush_AnInputInsideAChartIsRefusedNamingIt(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	seedFile(t, root, "kustomization.yaml", "configMapGenerator:\n  - name: menu\n    files: [chart/values.yaml]\n"+
		unhashed)
	seedFile(t, root, "chart/Chart.yaml", "apiVersion: v2\nname: shop\nversion: 0.1.0\n")
	seedFile(t, root, "chart/values.yaml", "replicas: 2\n")
	commitCorpusWorktree(t, worktree, "seed a generator reading a chart's values")
	before := treeBytes(t, root)

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		menuEvent("UPDATE", map[string]interface{}{"values.yaml": "replicas: 3\n"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "chart/values.yaml")
	assert.Empty(t, filesThatDiffer(before, treeBytes(t, root)), "a chart's file is read, never written")
}

func TestPlanFlush_ADeleteKeepsAnInputAnotherEntryReads(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	seedFile(t, root, "kustomization.yaml", "configMapGenerator:\n"+
		"  - name: menu\n    files: [docs/menu.md, docs/prices.md]\n"+
		"  - name: board\n    files: [docs/menu.md]\n"+unhashed)
	seedFile(t, root, "docs/menu.md", "# Menu\n")
	seedFile(t, root, "docs/prices.md", "# Prices\n")
	commitCorpusWorktree(t, worktree, "seed two entries sharing an input")

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		menuEvent("DELETE", nil))
	require.NoError(t, err)
	after := treeBytes(t, root)
	assert.Equal(t, "# Menu\n", after["docs/menu.md"], "the board entry reads it too")
	assert.NotContains(t, after, "docs/prices.md", "the menu entry alone read it")
	assert.Equal(t, "configMapGenerator:\n  - name: board\n    files: [docs/menu.md]\n"+unhashed,
		after["kustomization.yaml"])
}

// A YAML file a generator reads is an input, not a document, under an ignored folder as anywhere: a
// ConfigMap it holds is no object of the folder, so its key is written through.
func TestPlanFlush_AYAMLInputHoldingAnObjectIsWrittenAsAnInput(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	snippet := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: menu\ndata:\n  a: \"1\"\n"
	seedFile(t, root, "kustomization.yaml", "configMapGenerator:\n  - name: menu\n    files: [snippets/menu.yaml]\n"+
		unhashed)
	seedFile(t, root, "snippets/menu.yaml", snippet)
	commitCorpusWorktree(t, worktree, "seed a generator reading a YAML snippet")
	edited := strings.Replace(snippet, `"1"`, `"2"`, 1)

	_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree, corpusMapper(),
		menuEvent("UPDATE", map[string]interface{}{"menu.yaml": edited}, "snippets/"))
	require.NoError(t, err, "the snippet is neither a second copy of menu nor ignored")
	assert.Equal(t, edited, treeBytes(t, root)["snippets/menu.yaml"])
}

// A YAML file can be both a resource and a generator input: kustomize reads it once as objects and
// once as a value, and checks neither against the other. A live edit of either object would change
// the other through the one file, so the render proof refuses both, and the file keeps its bytes.
func TestPlanFlush_AFileThatIsAResourceAndAnInputRefusesAnEditOfEither(t *testing.T) {
	doc := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: web\ndata:\n  color: blue\n"
	edited := strings.Replace(doc, "blue", "red", 1)
	configMap := func(name string, data map[string]interface{}) Event {
		return Event{
			Identifier: types.NewResourceIdentifier("", "v1", "configmaps", "web", name),
			Operation:  "UPDATE",
			Object: &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]interface{}{"name": name, "namespace": "web"}, "data": data,
			}},
		}
	}
	for name, tc := range map[string]struct {
		event Event
		other string
	}{
		"the resource":         {configMap("settings", map[string]interface{}{"color": "green"}), "ConfigMap/copy"},
		"the generated object": {configMap("copy", map[string]interface{}{"settings.yaml": edited}), "ConfigMap/settings"},
	} {
		t.Run(name, func(t *testing.T) {
			worktree := newWorktreeForTest(t)
			root := worktree.Filesystem().Root()
			seedFile(t, root, "kustomization.yaml", "resources: [settings.yaml]\nconfigMapGenerator:\n"+
				"  - name: copy\n    namespace: web\n    files: [settings.yaml]\n"+unhashed)
			seedFile(t, root, "settings.yaml", doc)
			commitCorpusWorktree(t, worktree, "seed a file that is a resource and an input")

			_, err := flushEventsForTest(t, newContentWriter(types.SensitiveResourcePolicy{}), worktree,
				corpusMapper(), tc.event)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.other, "the refusal names the object the edit would also change")
			assert.NotContains(t, err.Error(), "refused at :", "a refusal with no path names none")
			assert.Equal(t, doc, treeBytes(t, root)["settings.yaml"])
		})
	}
}
