// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"path"
	"slices"
	"strings"

	"github.com/fluxcd/pkg/sourceignore"
	"github.com/fluxcd/pkg/sourceignore/gitignore"
	"sigs.k8s.io/kustomize/api/konfig"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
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
// When one of those builds fails here, it stopped somewhere, and what it would have read after that is not known. The
// files its kustomizations name are then listed too (namedBy), and every file below dir. folder-apply can succeed
// where the graph cannot, as it decrypts first, and otherwise its error is the one to show.
func (g *Graph) SourceFiles(dir string) []string {
	dir = cleanPath(dir)
	filter := newSourceFilter()
	below := g.FilesUnder(dir)
	builds := sourceBuilds(dir, below, filter)

	files, failed := map[string]struct{}{}, false
	for _, build := range builds {
		r := g.Render(build)
		reads := r.Reads.Files
		if r.Err != nil {
			failed = true
			reads = slices.Concat(reads, g.namedBy(build, map[string]struct{}{}))
		}
		for _, f := range reads {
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

// namedBy are the files of the tree that the kustomization in dir names, with that of the kustomization itself, and
// those of every kustomization it includes: what its build reads, as far as that can be told without building it.
// seen holds the folders looked at.
func (g *Graph) namedBy(dir string, seen map[string]struct{}) []string {
	drawn := g.st.frags.at(fragDecl + dir)
	if _, again := seen[dir]; again || drawn == nil {
		return nil
	}
	seen[dir] = struct{}{}
	var files []string
	if file, ok := g.st.builds.get(dir); ok {
		files = append(files, file)
	}
	for _, r := range drawn.reads {
		if r.isBuild {
			files = append(files, g.namedBy(r.entry, seen)...)
		} else {
			files = append(files, r.entry)
		}
	}
	if drawn.opensOther {
		files = append(files, g.namedInPluginConfigs(dir)...)
	}
	return files
}

// namedInPluginConfigs are the files of the tree that the generators, transformers and validators of the kustomization
// in dir name in their configuration: the files: of a ConfigMapGenerator, the path: of a PatchTransformer. An entry is
// a file or the configuration itself, and what it names is relative to dir either way. A folder of configurations is
// refused by every build of ours (the renderer's fetch guard).
//
// Every value that names a file counts, whatever its field: a build opens only what it needs, so one too many does
// nothing, and one too few fails it.
func (g *Graph) namedInPluginConfigs(dir string) []string {
	kustomization, _ := g.st.builds.get(dir)
	var kt kustypes.Kustomization
	if kt.Unmarshal(g.contentOf(kustomization)) != nil {
		return nil
	}
	var files []string
	for _, entry := range slices.Concat(kt.Generators, kt.Transformers, kt.Validators) {
		config := []byte(entry)
		if p := manifestanalyzer.KustomizeEntryPath(dir, entry); g.st.files.has(p) {
			config = g.contentOf(p)
		}
		for _, body := range documentBodies(config) {
			var doc any
			if yaml.Unmarshal(body, &doc) == nil {
				files = g.appendNamed(files, dir, doc)
			}
		}
	}
	return files
}

// appendNamed adds to files every file of the tree that a string in value names, relative to dir, by itself or after
// the key of a "key=file" entry.
func (g *Graph) appendNamed(files []string, dir string, value any) []string {
	switch v := value.(type) {
	case map[string]any:
		for _, item := range v {
			files = g.appendNamed(files, dir, item)
		}
	case []any:
		for _, item := range v {
			files = g.appendNamed(files, dir, item)
		}
	case string:
		_, afterKey, _ := strings.Cut(v, "=")
		for _, entry := range []string{v, afterKey} {
			if p := manifestanalyzer.KustomizeEntryPath(dir, entry); entry != "" && g.st.files.has(p) {
				files = append(files, p)
			}
		}
	}
	return files
}

// contentOf is the content of the file p, nil when it cannot be read: the commit's is what a request carries, and
// reading it there says why it cannot be.
func (g *Graph) contentOf(p string) []byte {
	content, err := g.st.bytesOf(p, g.st.files.at(p))
	if err != nil {
		return nil
	}
	return content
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
