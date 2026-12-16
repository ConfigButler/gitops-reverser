// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"path"
	"slices"
	"strings"

	"github.com/fluxcd/pkg/sourceignore"
	"github.com/fluxcd/pkg/sourceignore/gitignore"
	"sigs.k8s.io/kustomize/api/konfig"
)

// A FolderApplier has no source of its own: GitOps Reverser sends it the files its folder is built from. Which
// files those are is decided here, once, for what the graph draws (applyFluxPath) and for what a request
// carries (SourceFiles). An applier whose source is another tool's, a GitRepository, is not modeled this way: its
// spec.ignore is a gap (sourceFilters).

// sourceFilter says which files of the tree are left out of a FolderApplier's source. A nil one leaves out none.
type sourceFilter struct {
	defaults gitignore.Matcher
}

func newSourceFilter() *sourceFilter {
	return &sourceFilter{defaults: sourceignore.NewDefaultMatcher(nil, nil)}
}

// skips reports a file that a folder without a kustomization is not built from, since Flux leaves it out by
// default, such as .sops.yaml. It is still sent when a kustomization names it.
func (f *sourceFilter) skips(p string) bool {
	return f != nil && f.defaults.Match(strings.Split(p, "/"), false)
}

// sourceFilterOf is the filter of a deployer with spec: nil for one whose source is a tool's own object. Only the
// declaration of a FolderApplier (internal/applier) has spec.sourceRef.ignore.
func sourceFilterOf(spec map[string]any) *sourceFilter {
	if _, found := nested(spec, "sourceRef")["ignore"].(string); !found {
		return nil
	}
	return newSourceFilter()
}

// SourceFiles are the files the folder dir is built from, sorted: what a request to a FolderApplier that applies
// dir carries.
//
//   - With a kustomization in dir, the files its build reads, inside dir and outside it.
//   - Without one, every YAML file below dir that no kustomization below it covers, and what the builds of
//     those kustomizations read.
//
// When one of those builds fails here, it stopped somewhere, and what it would have read after that is not known. Every
// file below dir is then listed too: folder-apply's error is the one to show.
func (g *Graph) SourceFiles(dir string) []string {
	dir = cleanPath(dir)
	filter := newSourceFilter()
	below := g.FilesUnder(dir)
	builds := sourceBuilds(dir, below, filter)

	files, failed := map[string]struct{}{}, false
	for _, build := range builds {
		r := g.Render(build)
		failed = failed || r.Err != nil
		for _, f := range r.Reads.Files {
			files[f] = struct{}{}
		}
	}
	for _, f := range below {
		if !filter.skips(f) && (failed || (isYAMLPath(f) && !withinAny(f, builds))) {
			files[f] = struct{}{}
		}
	}
	return sortedKeys(files)
}

// sourceBuilds are the folders whose kustomization a build of dir starts from: dir itself when it has one, and
// otherwise each folder below it that has one, without looking below that one.
func sourceBuilds(dir string, below []string, filter *sourceFilter) []string {
	holds := map[string]struct{}{}
	for _, f := range below {
		if !slices.Contains(konfig.RecognizedKustomizationFileNames(), path.Base(f)) {
			continue
		}
		at := cleanPath(path.Dir(f))
		if at == dir {
			return []string{dir}
		}
		if !filter.skips(f) {
			holds[at] = struct{}{}
		}
	}
	var builds []string
	for _, at := range sortedKeys(holds) { // a folder before those below it
		if at != dir && !withinAny(at, builds) {
			builds = append(builds, at)
		}
	}
	return builds
}

// withinAny reports whether p is at or under one of dirs.
func withinAny(p string, dirs []string) bool {
	for _, dir := range dirs {
		if pathWithin(p, dir) {
			return true
		}
	}
	return false
}
