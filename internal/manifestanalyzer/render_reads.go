// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"path"
	"path/filepath"
	"sort"
	"strings"

	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// BuildReads is what one kustomize build touched in the tree, measured rather than reasoned
// about: every file it read, and every directory it looked into or probed for a file.
type BuildReads struct {
	// Files are the files the build read, relative to the tree root, sorted.
	Files []string
	// Dirs are the directories whose contents the build looked at: listed, globbed, or probed
	// for a kustomization file. A file appearing in one of them can change the build. Sorted,
	// "." for the root.
	Dirs []string
}

// Reads builds dir over the tree as it is and records what kustomize touched. The objects are
// discarded; a build that fails still reports what it read before it failed, with the error.
//
// A dependency graph that lists a kustomization's fields by hand misses a field it forgot. This
// asks kustomize instead: whatever the build opened is an input, whichever field named it.
func (r *TreeRenderer) Reads(dir string) (BuildReads, error) {
	return r.plainTree().reads(dir)
}

// ReadsWith records what a build of dir touches over a counterfactual tree, replace layered over
// it as RenderWith layers it: a kustomization a controller rewrites before it builds, such as
// the components Flux and Argo CD append.
func (r *TreeRenderer) ReadsWith(dir string, replace map[string][]byte) (BuildReads, error) {
	if len(replace) == 0 {
		return r.Reads(dir)
	}
	return r.prepareTree(replace, r.parsedWith(replace)).reads(dir)
}

// RenderRecorded is Render and Reads in one build: the plain build runs over the recording
// filesystem, so a caller that needs both pays for one build, and the dyed one Render adds. An
// object with a source document carries its render in Overrides when the build can be attributed;
// a dyed build that fails, or renders objects that do not align with the plain build's, attributes
// nothing, and every object's Overrides is nil. A build that read none of the kustomizations the
// dye rewrites is not dyed again: it would read the same bytes and render the same objects, so
// its Overrides carry the render and name no entry.
func (r *TreeRenderer) RenderRecorded(dir string) ([]RenderedEvidence, BuildReads, error) {
	objects, reads, err := r.plainTree().recorded(dir)
	if err != nil {
		return nil, reads, err
	}
	return r.attributed(dir, objects, reads), reads, nil
}

// readsAny reports whether a build read any of the given files.
func readsAny(reads BuildReads, files map[string][]byte) bool {
	for _, f := range reads.Files {
		if _, ok := files[f]; ok {
			return true
		}
	}
	return false
}

// RenderWithRecorded is RenderWith and ReadsWith in one build.
func (r *TreeRenderer) RenderWithRecorded(
	dir string, replace map[string][]byte,
) ([]RenderedEvidence, BuildReads, error) {
	objects, reads, err := r.prepareTree(replace, r.parsedWith(replace)).recorded(dir)
	if err != nil {
		return nil, reads, err
	}
	return evidenceOf(objects), reads, nil
}

func (t *preparedTree) reads(dir string) (BuildReads, error) {
	_, reads, err := t.recorded(dir)
	return reads, err
}

// recorded builds dir over the recording filesystem: what it renders, and what it read.
func (t *preparedTree) recorded(dir string) ([]renderedObject, BuildReads, error) {
	if t.err != nil {
		return nil, BuildReads{}, t.err
	}
	if err := refuseBeforeBuild(t.kusts, dir); err != nil {
		return nil, BuildReads{}, err
	}
	rec := &recordingFS{FileSystem: t.fSys, files: map[string]struct{}{}, dirs: map[string]struct{}{}}
	plainRoot := t.fSys
	t.fSys = rec
	objects, err := t.render(dir)
	t.fSys = plainRoot
	return objects, rec.reads(), err
}

// recordingFS wraps a filesystem and records the tree paths kustomize reads or probes. Writes
// pass through unrecorded: render swaps the root kustomization in and out.
type recordingFS struct {
	filesys.FileSystem

	files, dirs map[string]struct{}
}

func (f *recordingFS) reads() BuildReads {
	out := BuildReads{}
	for p := range f.files {
		out.Files = append(out.Files, p)
	}
	for d := range f.dirs {
		out.Dirs = append(out.Dirs, d)
	}
	sort.Strings(out.Files)
	sort.Strings(out.Dirs)
	return out
}

// rel maps a filesystem path to a tree path, or "" outside the tree.
func rel(p string) string {
	p = path.Clean(p)
	if p == renderMountPoint {
		return "."
	}
	if !strings.HasPrefix(p, renderMountPoint+"/") {
		return ""
	}
	return strings.TrimPrefix(p, renderMountPoint+"/")
}

func (f *recordingFS) file(p string) {
	if r := rel(p); r != "" && r != "." {
		f.files[r] = struct{}{}
	}
}

func (f *recordingFS) dir(p string) {
	if r := rel(p); r != "" {
		f.dirs[r] = struct{}{}
	}
}

// probe records a path checked for existence: a file there, if one appears, changes the build.
func (f *recordingFS) probe(p string) {
	if r := rel(p); r != "" && r != "." {
		f.dirs[slashDir(r)] = struct{}{}
	}
}

// Open and ReadFile record a file only when it is there: kustomize reads every name a
// kustomization file may have, and a name that is not there is a probe of its directory. A file that
// is there and could not be read is one the build reads, so a caller that reads the same files meets
// the same error; one over the limit is not, because nothing ever reads it.
func (f *recordingFS) Open(p string) (filesys.File, error) {
	file, err := f.FileSystem.Open(p)
	f.opened(p, err)
	return file, err
}

func (f *recordingFS) ReadFile(p string) ([]byte, error) {
	content, err := f.FileSystem.ReadFile(p)
	f.opened(p, err)
	return content, err
}

func (f *recordingFS) opened(p string, err error) {
	if err != nil && (IsFileTooLarge(err) || !f.FileSystem.Exists(p) || f.FileSystem.IsDir(p)) {
		f.probe(p)
		return
	}
	f.file(p)
}

func (f *recordingFS) ReadDir(p string) ([]string, error) {
	f.dir(p)
	return f.FileSystem.ReadDir(p)
}

func (f *recordingFS) Glob(pattern string) ([]string, error) {
	f.dir(path.Dir(pattern))
	return f.FileSystem.Glob(pattern)
}

func (f *recordingFS) Exists(p string) bool {
	f.probe(p)
	return f.FileSystem.Exists(p)
}

func (f *recordingFS) IsDir(p string) bool {
	f.probe(p)
	return f.FileSystem.IsDir(p)
}

func (f *recordingFS) Walk(p string, walkFn filepath.WalkFunc) error {
	f.dir(p)
	return f.FileSystem.Walk(p, walkFn)
}
