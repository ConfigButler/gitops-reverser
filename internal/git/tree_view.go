// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// The writer plans over a view of the tree, not over the checkout on disk: the dependency graph
// of the tree (internal/depgraph), which holds every file's content and builds every kustomization
// with the one renderer the write path uses. A plan reads the files of its folder and of the
// bases it renders through the view, and the store takes its builds from the view's renderer, so
// nothing walks a folder or runs kustomize a second time. See
// docs/spec/dependency-graph-on-the-write-path.md, step 1.

// treeView is the dependency graph of one tree, with the tree's entries that are not regular
// files. A view is never changed once built; an update makes a new one.
type treeView struct {
	graph *depgraph.Graph
	// links are the tree's entries that are not regular files, symlinks and submodules, by slash
	// path. The graph holds no content for them, and the writer never reads or writes through one.
	links map[string]filemode.FileMode
	// unheld are the tree's files whose Git path the graph cannot hold as it is: a path with a
	// backslash, which the graph would read as a separator. A scan names each as foreign content.
	unheld map[string]struct{}
	// stores are the folders' stores, shared by every view of one worker (storeCache). Nil for a
	// view made from files alone, whose stores are built for each batch.
	stores *storeCache
}

// checkoutView is the view of the tree the checkout's next commit records: its index, which holds
// HEAD's tree and what a write has staged since (a folder's bootstrap files, another folder's
// flush). It catches up the view the worker holds by the files whose blob differs, so it costs what
// changed since the last view, not what the repository holds. The caller owns repoMu.
func (w *BranchWorker) checkoutView(repo *gogit.Repository) (*treeView, error) {
	started := time.Now()
	update := viewUpdateIncremental
	if w.view == nil {
		update = viewUpdateFresh
	}
	view, err := w.catchUpView(repo)
	if err == nil {
		w.recordViewUpdate(update, started)
	}
	return view, err
}

// The kinds of view update the update duration metric tells apart.
const (
	viewUpdateFresh       = "fresh"
	viewUpdateIncremental = "incremental"
)

// recordViewUpdate records the time one view update took.
func (w *BranchWorker) recordViewUpdate(update string, started time.Time) {
	if telemetry.GitViewUpdateDurationSeconds == nil {
		return
	}
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	telemetry.GitViewUpdateDurationSeconds.Record(ctx, time.Since(started).Seconds(),
		metric.WithAttributes(w.gitBranchAttrs(attribute.String("update", update))...))
}

// catchUpView is checkoutView's work: the view caught up with the index.
func (w *BranchWorker) catchUpView(repo *gogit.Repository) (*treeView, error) {
	idx, err := repo.Storer.Index()
	if err != nil {
		return nil, fmt.Errorf("read the index: %w", err)
	}
	targets, appliers := w.graphInputs()
	opts := depgraph.Options{SelfURLs: selfURLs(w.repo.URL), Targets: targets, Appliers: appliers,
		Read: blobReader(repo)}
	var g *depgraph.Graph
	stores := newStoreCache()
	if w.view == nil {
		g = depgraph.Empty(opts)
	} else {
		g = w.view.graph.WithOptions(opts)
		stores = w.view.stores
	}

	links := map[string]filemode.FileMode{}
	unheld := map[string]struct{}{}
	staged := map[string]struct{}{}
	var changes []depgraph.FileChange
	for _, e := range idx.Entries {
		if e.Stage != 0 {
			return nil, fmt.Errorf("the index holds a merge conflict at %s", e.Name)
		}
		switch {
		case e.Mode != filemode.Regular && e.Mode != filemode.Executable:
			links[e.Name] = e.Mode
			continue
		case strings.Contains(e.Name, `\`):
			unheld[e.Name] = struct{}{}
			continue
		}
		staged[e.Name] = struct{}{}
		if blob, held := g.Blob(e.Name); !held || blob != e.Hash.String() || unread(g, e.Name) {
			changes = append(changes, depgraph.FileChange{Path: e.Name, Blob: e.Hash.String()})
		}
	}
	for _, p := range g.FilesUnder("") {
		if _, kept := staged[p]; !kept {
			changes = append(changes, depgraph.FileChange{Path: p, Removed: true})
		}
	}
	w.view = &treeView{graph: g.Apply(changes), links: links, unheld: unheld, stores: stores}
	return w.view, nil
}

// takeCommittedView makes the view of the tree a flushed batch committed to the index the worker's
// view, when the batch built one. The next checkoutView then catches up from it by the files whose
// content it holds by blob instead of from the view before the batch, and the renderer, which goes on
// with the graph built last, is not built again over the whole tree.
func (w *BranchWorker) takeCommittedView(batch *writeBatch, flushErr error) {
	if flushErr == nil && batch.committed != nil {
		w.view = batch.committed
	}
}

// unread reports a file of the graph whose blob could not be read. Naming the blob again reads it
// again, so a read that failed once is retried at the next view, not kept until the file changes.
func unread(g *depgraph.Graph, p string) bool {
	_, _, err := g.File(p)
	return err != nil
}

// worktreeView is the checkout view of the repository a worktree belongs to. The caller owns
// repoMu.
func (w *BranchWorker) worktreeView(worktree *gogit.Worktree) (*treeView, error) {
	repo, err := gogit.PlainOpen(worktree.Filesystem().Root())
	if err != nil {
		return nil, err
	}
	return w.checkoutView(repo)
}

// viewOfFiles is the view of a tree held as files, such as one a candidate plans over: no links,
// and no URL that addresses it.
func viewOfFiles(files []manifestedit.FileContent) *treeView {
	return &treeView{graph: depgraph.New(files, depgraph.Options{})}
}

// selfURLs are the URLs that address the worker's repository, for the deployers the graph binds.
func selfURLs(url string) []string {
	if url == "" {
		return nil
	}
	return []string{url}
}

// blobReader reads a blob of the repository's object store.
func blobReader(repo *gogit.Repository) func(string) ([]byte, error) {
	return func(hash string) ([]byte, error) {
		blob, err := repo.BlobObject(plumbing.NewHash(hash))
		if err != nil {
			return nil, err
		}
		r, err := blob.Reader()
		if err != nil {
			return nil, err
		}
		defer func() { _ = r.Close() }()
		return io.ReadAll(r)
	}
}

// holds reports a path the view holds as a file of any kind, a link, a file the graph cannot hold, or
// a folder of files.
func (v *treeView) holds(p string) bool {
	if _, held, _ := v.file(p); held {
		return true
	}
	_, link := v.links[p]
	_, unheld := v.unheld[p]
	return link || unheld || len(v.graph.FilesUnder(p)) > 0 || v.underLinkOrUnheld(p)
}

// underLinkOrUnheld reports a link or a file the graph cannot hold under p, so p is a folder.
func (v *treeView) underLinkOrUnheld(p string) bool {
	for q := range v.links {
		if pathWithin(q, p) && q != p {
			return true
		}
	}
	for q := range v.unheld {
		if pathWithin(q, p) && q != p {
			return true
		}
	}
	return false
}

// file is the content of a file of the view: ok is false for a file it does not hold, and err says
// why one it holds could not be read.
func (v *treeView) file(p string) ([]byte, bool, error) {
	return v.graph.File(p)
}

// linkAbove names the link at base or at a directory above it, "" when there is none: a folder
// reached through a symlink is never read or written.
func (v *treeView) linkAbove(base string) string {
	if base == "" {
		return ""
	}
	parts := strings.Split(base, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		if _, ok := v.links[p]; ok {
			return p
		}
	}
	return ""
}

// linkAboveError is the error a folder under a link is refused with, as refuseSymlinkIn refuses one on
// disk.
func linkAboveError(base, link string) error {
	return fmt.Errorf("path %q %w: %q", base, errThroughSymlink, link)
}

// scanSubtree is the view's files under base (slash, "" for the whole tree) as a FolderScan,
// classified by the same ClassifyEntry the analyzer uses, so a plan and a dry-run scan agree. A
// folder the view does not hold scans as empty. A file whose content cannot be read fails the scan:
// planning against a partial view would re-create the file it skipped. ignored is the GitTarget's
// spec.ignoredFiles, relative to base.
//
// The folder's generator inputs (generatorInputs) are registered with the matcher before anything is
// classified, so no pattern hides one, and one under an ignored directory is read by its path. A
// kustomization the scan itself leaves out registers none.
func (v *treeView) scanSubtree(base string, ignored []string) (manifestanalyzer.FolderScan, error) {
	ignore, ignoreIssues := manifestanalyzer.ParseIgnorePatterns(ignored)
	inputs := v.generatorInputs(base, ignore)
	ignore = ignore.WithInputs(inputs)
	scan := manifestanalyzer.FolderScan{Ignore: ignore, IgnoreIssues: ignoreIssues}
	entries := v.graph.FilesUnder(base)
	for p := range v.links {
		if pathWithin(p, base) {
			entries = append(entries, p)
		}
	}
	for p := range v.unheld {
		if pathWithin(p, base) {
			entries = append(entries, p)
		}
	}
	charts := v.chartsUnder(base, entries)
	scan.RootChart = charts.RootChart() || v.insideChart(base)
	chartContents := map[string][]byte{}
	skipped := map[string]bool{}
	for _, p := range entries {
		rel := relUnder(base, p)
		if rel == "" {
			continue
		}
		if _, inChart := charts.ChartOf(rel); !inChart && !ignore.IsInput(rel) &&
			v.underSkippedDir(rel, ignore, skipped) {
			continue
		}
		if err := v.addEntry(&scan, p, rel, ignore, charts, chartContents); err != nil {
			return manifestanalyzer.FolderScan{}, err
		}
	}
	v.refuseLinkedInputs(&scan, base, inputs)
	scan.Charts = manifestanalyzer.ScanCharts(charts, chartContents)
	sortScan(&scan)
	return scan, nil
}

// refuseLinkedInputs refuses the link at or above each generator input, relative to base, as the
// onboarding scan does (manifestanalyzer.inputBoundary): the tree holds no file under a link, so the
// build would fail on the input, and the refusal names the link a team can remove. A link the walk
// already refused is not refused twice.
func (v *treeView) refuseLinkedInputs(scan *manifestanalyzer.FolderScan, base string, inputs []string) {
	for _, in := range inputs {
		link := v.linkAbove(cleanSlash(path.Join(base, in)))
		if link == "" || !pathWithin(link, base) {
			continue
		}
		entry := manifestanalyzer.ForeignEntry{Path: relUnder(base, link), Kind: manifestanalyzer.ForeignSymlink}
		if !slices.Contains(scan.Foreign, entry) {
			scan.Foreign = append(scan.Foreign, entry)
		}
	}
}

// generatorInputs are the files, relative to base, that a configMapGenerator entry of a kustomization
// the folder's builds run reads inside base (depgraph.Graph.GeneratorInputsRun): one at or under
// base, or a base outside the folder that one of them includes and that reads ../overlay/guide.md.
// The kustomization registers them as used. A file a build also reads under another field, such as a
// resources: entry or a patch, keeps that role and is not among them: a pattern over a resource
// still refuses its build.
//
// Only a kustomization the scan reads starts a build of the folder. One the patterns leave out, such
// as examples/kustomization.yaml under an ignored examples/, is no build of the folder: its inputs,
// and those of the bases it includes, stay what the patterns make them, so an ignored example
// reading a Markdown file refuses nothing.
func (v *treeView) generatorInputs(base string, ignore *manifestanalyzer.IgnoreMatcher) []string {
	runs := func(kustomization string) bool { return v.scanLeavesOut(relUnder(base, kustomization), ignore) == "" }
	var out []string
	for _, in := range v.graph.GeneratorInputsRun(base, runs) {
		if in.Kind != "ConfigMap" || !pathWithin(in.File, base) || readByABuild(v.graph, in.File) {
			continue
		}
		out = append(out, relUnder(base, in.File))
	}
	return out
}

// readByABuild reports a file a build reads under a field of its own, not as a generator's input.
func readByABuild(g *depgraph.Graph, file string) bool {
	for _, r := range g.ReadersOf(file) {
		if g.Kind(r.Node) == depgraph.KindBuild {
			return true
		}
	}
	return false
}

// insideChart reports whether a folder above base is a chart, so base is inside one: its files are
// the chart's, and the operator does not write them.
func (v *treeView) insideChart(base string) bool {
	for base != "" && base != "." {
		parent := path.Dir(base)
		file := "Chart.yaml"
		if parent != "." {
			file = parent + "/" + file
		}
		set := manifestanalyzer.FindCharts([]string{"Chart.yaml"}, func(string) ([]byte, bool) {
			content, held, err := v.file(file)
			return content, held && err == nil
		})
		if set.RootChart() {
			return true
		}
		base = parent
	}
	return false
}

// chartsUnder finds the charts among the view's entries under base, relative to base: every
// Chart.yaml the view holds, whatever the ignore patterns say.
func (v *treeView) chartsUnder(base string, entries []string) *manifestanalyzer.ChartSet {
	var charts []string
	for _, p := range entries {
		if _, link := v.links[p]; link {
			continue
		}
		if rel := relUnder(base, p); rel != "" && path.Base(rel) == "Chart.yaml" {
			charts = append(charts, rel)
		}
	}
	return manifestanalyzer.FindCharts(charts, func(rel string) ([]byte, bool) {
		content, _, err := v.file(cleanSlash(path.Join(base, rel)))
		return content, err == nil
	})
}

// addEntry adds one entry of the view, at p in the tree and rel in the folder, to scan as its role
// says.
func (v *treeView) addEntry(
	scan *manifestanalyzer.FolderScan,
	p, rel string,
	ignore *manifestanalyzer.IgnoreMatcher,
	charts *manifestanalyzer.ChartSet,
	chartContents map[string][]byte,
) error {
	if _, ok := v.unheld[p]; ok {
		if fileIgnored(rel, ignore) {
			return nil // ignored content is never read, whether or not the graph can hold it
		}
		scan.NonYAML = append(scan.NonYAML, rel)
		scan.Foreign = append(
			scan.Foreign,
			manifestanalyzer.ForeignEntry{Path: rel, Kind: manifestanalyzer.ForeignFile},
		)
		return nil
	}
	mode, link := v.links[p]
	if !link {
		mode = filemode.Regular
	}
	switch manifestanalyzer.ClassifyEntryIn(rel, entryOf(rel, mode), ignore, charts) {
	case manifestanalyzer.RoleManagedYAML:
		content, _, err := v.file(p)
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}
		scan.YAMLFiles = append(scan.YAMLFiles, manifestedit.FileContent{Path: rel, Content: content})
	case manifestanalyzer.RoleChartFile:
		// For the report only: a chart file the view cannot read is listed with nothing read from it.
		content, _, _ := v.file(p)
		chartContents[rel] = content
	case manifestanalyzer.RoleOperatorArtifact:
		scan.NonYAML = append(scan.NonYAML, rel)
	case manifestanalyzer.RoleObsoleteFile:
		scan.Obsolete = append(scan.Obsolete, rel)
	case manifestanalyzer.RoleForeignFile:
		scan.NonYAML = append(scan.NonYAML, rel)
		scan.Foreign = append(
			scan.Foreign,
			manifestanalyzer.ForeignEntry{Path: rel, Kind: manifestanalyzer.ForeignFile},
		)
	case manifestanalyzer.RoleForeignSymlink:
		scan.Foreign = append(
			scan.Foreign,
			manifestanalyzer.ForeignEntry{Path: rel, Kind: manifestanalyzer.ForeignSymlink},
		)
	case manifestanalyzer.RoleIgnored, manifestanalyzer.RoleDescend, manifestanalyzer.RoleSkipDir:
		// Ignored content is never read.
	}
	return nil
}

// scanLeavesOut names what leaves a file, at rel in a folder, out of the folder's scan: the pattern
// that ignores the file, or a directory above it. It is "" for a file the scan reads, a generator
// input among them.
func (v *treeView) scanLeavesOut(rel string, ignore *manifestanalyzer.IgnoreMatcher) string {
	if ignore.IsInput(rel) {
		return "" // read by its path, whatever a directory above it says (scanSubtree)
	}
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		if manifestanalyzer.ClassifyEntry(dir, entryOf(dir, filemode.Dir), ignore) == manifestanalyzer.RoleSkipDir {
			if by := ignore.Describe(dir, true); by != "" {
				return by
			}
			return "the folder rule" // a .git directory
		}
	}
	if fileIgnored(rel, ignore) {
		return ignore.Describe(rel, false)
	}
	return ""
}

// fileIgnored reports a file, at rel in a folder, that the folder's spec.ignoredFiles excludes, as
// ClassifyEntry decides: an operator artifact or a build directive is never ignored.
func fileIgnored(rel string, ignore *manifestanalyzer.IgnoreMatcher) bool {
	return manifestanalyzer.ClassifyEntry(rel, entryOf(rel, filemode.Regular), ignore) ==
		manifestanalyzer.RoleIgnored
}

// underSkippedDir reports whether a directory above rel is one the scan does not descend: an
// ignored directory, or a .git. Each directory's answer is kept in skipped.
func (v *treeView) underSkippedDir(
	rel string, ignore *manifestanalyzer.IgnoreMatcher, skipped map[string]bool,
) bool {
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		skip, seen := skipped[dir]
		if !seen {
			skip = manifestanalyzer.ClassifyEntry(dir, entryOf(dir, filemode.Dir), ignore) ==
				manifestanalyzer.RoleSkipDir
			skipped[dir] = skip
		}
		if skip {
			return true
		}
	}
	return false
}

// readScope is what the builds of the folder read outside base: every file kustomize opened while
// building a directory the store builds (manifestanalyzer.RenderTargets), a base, a patch, a
// component or a generator input, and every directory it looked into. The builds are the view's:
// the render targets of the tree are already built, and any other is built once, now.
func (v *treeView) readScope(base string, specFiles []manifestedit.FileContent) buildScope {
	read, probed := map[string]struct{}{}, map[string]struct{}{}
	all, allProbed := map[string]struct{}{}, map[string]struct{}{}
	scope := buildScope{complete: true}
	for _, dir := range manifestanalyzer.RenderTargets(specFiles) {
		r := v.graph.Render(treeDir(base, dir))
		scope.complete = scope.complete && r.Err == nil
		for _, f := range r.Reads.Files {
			all[f] = struct{}{}
			if !pathWithin(f, base) {
				read[f] = struct{}{}
			}
		}
		for _, d := range r.Reads.Dirs {
			allProbed[d] = struct{}{}
			if !pathWithin(d, base) {
				probed[d] = struct{}{}
			}
		}
	}
	scope.files, scope.dirs = sortedKeys(read), sortedKeys(probed)
	scope.all, scope.allDirs = sortedKeys(all), sortedKeys(allProbed)
	return scope
}

// buildScope is what the builds of a folder read.
type buildScope struct {
	// files are the files they read outside the folder, and dirs the directories outside it whose
	// contents they looked at, a file appearing in one of which can change a build. Sorted, slash,
	// from the tree root.
	files, dirs []string
	// all and allDirs are every file they read and every directory they looked into, in the folder
	// or outside it: a chart's file a kustomization lists is read by the build and is no document of
	// the scan. Sorted, slash, from the tree root.
	all, allDirs []string
	// complete is false when one of the builds fails: kustomize stops reading at its first error,
	// so what it read is not all it reads.
	complete bool
}

// builds is the view's builds, anchored at renderBase, for a store keyed relative to it. A build
// that reads an ignored file fails, naming it: the scan never reads a file its GitTarget's
// spec.ignoredFiles excludes, so a build that needs one is one the writer cannot reason about. The
// graph holds the file's content all the same, so its whole-tree reader count includes that build
// (docs/spec/gittarget-folder-rule.md, "The folder rule").
func (v *treeView) builds(renderBase string, ignored func(file string) string) manifestanalyzer.Builds {
	return manifestanalyzer.BuildsUnder(renderBase, func(dir string) ([]manifestanalyzer.RenderedEvidence, error) {
		r := v.graph.Render(dir)
		if r.Err != nil {
			return nil, r.Err
		}
		for _, f := range r.Reads.Files {
			if ignored == nil {
				continue
			}
			if by := ignored(f); by != "" {
				return nil, fmt.Errorf("build %s reads %s, which %s excludes: an ignored file is never read",
					dir, f, by)
			}
		}
		return r.Objects, nil
	})
}

// treeDir is a directory of a folder at base as a directory of the tree, "." for its root.
func treeDir(base, dir string) string {
	if joined := cleanSlash(path.Join(base, dir)); joined != "" {
		return joined
	}
	return "."
}

// entryOf is a directory entry for a path of the view, for ClassifyEntry.
func entryOf(rel string, mode filemode.FileMode) viewEntry {
	return viewEntry{name: path.Base(rel), mode: mode}
}

// sortScan sorts a scan's lists, so a scan does not depend on the order the view lists files in.
func sortScan(scan *manifestanalyzer.FolderScan) {
	sort.Slice(scan.YAMLFiles, func(i, j int) bool { return scan.YAMLFiles[i].Path < scan.YAMLFiles[j].Path })
	sort.Strings(scan.NonYAML)
	sort.Strings(scan.Obsolete)
	sort.Slice(scan.Foreign, func(i, j int) bool { return scan.Foreign[i].Path < scan.Foreign[j].Path })
}

// viewEntry is one entry of a view as a directory entry: a file, a link or a directory.
type viewEntry struct {
	name string
	mode filemode.FileMode
}

func (e viewEntry) Name() string { return e.name }

// IsDir reports a directory, or a submodule, which a checkout holds as one.
func (e viewEntry) IsDir() bool { return e.mode == filemode.Dir || e.mode == filemode.Submodule }

func (e viewEntry) Type() fs.FileMode {
	switch {
	case e.mode == filemode.Symlink:
		return fs.ModeSymlink
	case e.IsDir():
		return fs.ModeDir
	default:
		return 0
	}
}

func (e viewEntry) Info() (fs.FileInfo, error) {
	return nil, errors.New("a view entry has no file info")
}
