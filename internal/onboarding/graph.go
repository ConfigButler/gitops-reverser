// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/repograph"
)

// What the dependency graph of the repository tells a check about its folder: what the folder's
// kustomize builds render, which files they read, which Flux or Argo CD object applies the folder,
// and where the graph is blind. The graph is the one the operator's writer builds
// (docs/spec/dependency-graph-on-the-write-path.md), drawn here over the checkout on disk, once per
// run. The scanner stays the folder gate: the graph answers what the scanner cannot.

// targetNodeName names the GitTarget in the graph's options: the graph draws the builds the
// writer makes of its folder.
const targetNodeName = "gittarget"

// BuildAnswer is one kustomize build the writer makes of the folder.
type BuildAnswer struct {
	// Dir is the build's directory, a slash path from the repository root.
	Dir string `json:"dir"`
	// Objects is how many objects it renders.
	Objects int `json:"objects"`
	// Error is why it fails: what it renders is then unknown.
	Error string `json:"error,omitempty"`
}

// BuildReads are the files the folder's builds read outside the folder: its bases, components and
// generator inputs elsewhere.
type BuildReads struct {
	// Outside are the files, slash paths from the repository root, sorted.
	Outside []string `json:"outside"`
	// Complete says no build failed before it was known what it reads.
	Complete bool `json:"complete"`
}

// The answers about who applies the folder are the scanner's, shared with the repository scan.
type (
	// ApplierVerdict says whether an object applies the folder.
	ApplierVerdict = manifestanalyzer.ApplierVerdict
	// ApplierAnswer is one Flux or Argo CD object that applies the folder, or may.
	ApplierAnswer = manifestanalyzer.ApplierAnswer
	// AppliedBy is who applies the folder, as far as the repository says.
	AppliedBy = manifestanalyzer.AppliedBy
)

const (
	// ApplierApplies is a Flux or Argo CD object the graph shows applying a file of the folder.
	ApplierApplies = manifestanalyzer.ApplierApplies
	// ApplierMayApply is one whose path holds the folder or lies in it, and whose source the graph
	// cannot tie to this repository.
	ApplierMayApply = manifestanalyzer.ApplierMayApply
)

// FileReaders is one file and what reads it.
type FileReaders struct {
	Path    string   `json:"path"`
	Readers []string `json:"readers"`
}

// folderGraph is the graph of the repository and what it says about the folder.
type folderGraph struct {
	repo   *repograph.Repo
	g      *depgraph.Graph
	folder string
	// leftOut names what leaves a file of the folder out of its scan; see newFolderGraph.
	leftOut func(rel string) string
	builds  []BuildAnswer
	// rendered are the objects the folder's builds render.
	rendered []renderedObject
	reads    BuildReads
	applied  AppliedBy
	gaps     []string
	// kustomizationDirs are the directories, slash from the repository root, whose kustomization a
	// build of the folder reads.
	kustomizationDirs map[string]struct{}
	// docIndexes memoizes documentIndexes, by file.
	docIndexes map[string]map[string]int
}

// renderedObject is one object a build of the folder renders.
type renderedObject struct {
	build string
	ev    manifestanalyzer.RenderedEvidence
	// index is the document of ev.OriginPath it renders, -1 when the graph names none.
	index int
}

// newFolderGraph builds the graph of the repository and asks it about the folder. leftOut names
// what leaves a file of the folder, relative to it, out of the scan, "" for a file the scan reads: a
// build that reads such a file fails, as the writer fails it (docs/spec/gittarget-folder-rule.md).
func newFolderGraph(repoRoot, folder string, selfURLs []string, leftOut func(rel string) string) (
	*folderGraph, error,
) {
	repo, err := repograph.Open(repoRoot, selfURLs, []depgraph.Target{{Name: targetNodeName, Path: folder}})
	if err != nil {
		return nil, err
	}
	fg := &folderGraph{repo: repo, g: repo.Graph(), folder: folder, leftOut: leftOut}
	fg.readBuilds()
	scope := fg.g.ReadScope(targetNodeName)
	fg.reads = BuildReads{Outside: []string{}, Complete: scope.Complete()}
	for _, f := range scope.Items {
		if !within(f, folder) {
			fg.reads.Outside = append(fg.reads.Outside, f)
		}
	}
	fg.applied = repo.AppliedBy(folder)
	var failures []repograph.BuildFailure
	for _, b := range fg.builds {
		if b.Error != "" {
			failures = append(failures, repograph.BuildFailure{Dir: b.Dir, Err: b.Error})
		}
	}
	fg.gaps = repo.Unknown(folder, failures, scope.Unknown, fg.applied)
	return fg, nil
}

// readBuilds reads what each build of the folder renders.
func (fg *folderGraph) readBuilds() {
	fg.builds = []BuildAnswer{}
	dirs := fg.g.TargetBuilds(fg.folder)
	var reads []string
	for _, dir := range dirs {
		reads = append(reads, fg.g.Render(dir).Reads.Files...)
	}
	fg.kustomizationDirs = manifestanalyzer.KustomizationDirs(dirs, reads)
	for _, dir := range dirs {
		objects, err := fg.render(dir)
		b := BuildAnswer{Dir: dir, Objects: len(objects)}
		if err != nil {
			b.Error = err.Error()
		}
		fg.builds = append(fg.builds, b)
		for _, ev := range objects {
			fg.rendered = append(fg.rendered, renderedObject{build: dir, ev: ev, index: fg.sourceIndex(dir, ev)})
		}
	}
}

// render is the build of dir as the writer takes it: the graph's, failed when it reads a file of
// the folder the scan leaves out.
func (fg *folderGraph) render(dir string) ([]manifestanalyzer.RenderedEvidence, error) {
	r := fg.g.Render(dir)
	if r.Err != nil {
		return nil, r.Err
	}
	for _, f := range r.Reads.Files {
		if fg.leftOut == nil || !within(f, fg.folder) {
			continue
		}
		if by := fg.leftOut(relativeTo(fg.folder, f)); by != "" {
			return nil, fmt.Errorf("it reads %s, which %s excludes: an ignored file is never read", f, by)
		}
	}
	return r.Objects, nil
}

// storeBuilds are the folder's builds for its store, in the scan's coordinates: the store renders
// what the writer renders, a base outside the folder included.
func (fg *folderGraph) storeBuilds() manifestanalyzer.Builds {
	return manifestanalyzer.BuildsUnder(fg.folder, fg.render)
}

// failure is the error of the first build of the folder that fails, "" when none does.
func (fg *folderGraph) failure() string {
	for _, b := range fg.builds {
		if b.Error != "" {
			return fmt.Sprintf("the build of %s fails: %s", b.Dir, b.Error)
		}
	}
	return ""
}

// rendersDocument reports whether a build of the folder renders an object from the document at
// index of the file at p, a slash path from the repository root. An object whose document the graph
// does not name counts for every document of its file.
func (fg *folderGraph) rendersDocument(p string, index int) bool {
	return slices.ContainsFunc(fg.rendered, func(o renderedObject) bool {
		return o.ev.OriginPath == p && (o.index == index || o.index < 0)
	})
}

// sourceIndex is the document of the object's origin file the graph draws it from: the list's
// document for an item of a list, -1 when it names none, a generated object or one whose origin
// kustomize lost.
func (fg *folderGraph) sourceIndex(build string, ev manifestanalyzer.RenderedEvidence) int {
	if ev.OriginPath == "" {
		return -1
	}
	indexes := fg.documentIndexes(ev.OriginPath)
	for _, n := range fg.g.Sources(depgraph.RenderedNode(build, ev.Object), depgraph.EdgeProduces) {
		if i, ok := indexes[n]; ok {
			return i
		}
	}
	return -1
}

// documentIndexes is, for one file, the document of every object it declares, read once per file.
func (fg *folderGraph) documentIndexes(file string) map[string]int {
	if indexes, ok := fg.docIndexes[file]; ok {
		return indexes
	}
	var indexes map[string]int
	if content, _, err := fg.g.File(file); err == nil {
		indexes = depgraph.DocumentIndexes(file, content)
	}
	if fg.docIndexes == nil {
		fg.docIndexes = map[string]map[string]int{}
	}
	fg.docIndexes[file] = indexes
	return indexes
}

// readersOf describes what reads a file of the repository, for a person.
func (fg *folderGraph) readersOf(file string) []string { return fg.repo.ReadersOf(file) }

// scanLeavesOut names what leaves a file of the folder, at rel, out of its scan: an ignore line
// that ignores it or a folder above it, or "" for a file the scan reads. A generator input is read
// by its path, whatever a line says. It is the writer's rule (scanLeavesOut in internal/git).
func scanLeavesOut(rel string, ignore *manifestanalyzer.IgnoreMatcher) string {
	if ignore.IsInput(rel) {
		return ""
	}
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		if manifestanalyzer.ClassifyEntry(dir, entry{name: parts[i-1], dir: true}, ignore) ==
			manifestanalyzer.RoleSkipDir {
			if by := ignore.Describe(dir, true); by != "" {
				return by
			}
			return "the folder rule"
		}
	}
	if manifestanalyzer.ClassifyEntry(rel, entry{name: path.Base(rel)}, ignore) == manifestanalyzer.RoleIgnored {
		return ignore.Describe(rel, false)
	}
	return ""
}

// entry is a file or folder as a directory entry, for ClassifyEntry.
type entry struct {
	name string
	dir  bool
}

func (e entry) Name() string { return e.name }
func (e entry) IsDir() bool  { return e.dir }
func (e entry) Type() fs.FileMode {
	if e.dir {
		return fs.ModeDir
	}
	return 0
}
func (e entry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

// within reports a slash path at or under dir; "" and "." are the whole repository.
func within(p, dir string) bool { return repograph.Within(p, dir) }

// relativeTo is a slash path from the repository root as a path from the folder: "cm.yaml",
// "../base/cm.yaml".
func relativeTo(folder, p string) string {
	rel, err := filepath.Rel(filepath.FromSlash(folder), filepath.FromSlash(p))
	if err != nil {
		return p
	}
	return filepath.ToSlash(rel)
}
