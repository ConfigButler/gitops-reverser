// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// This file implements render-root scoping's read half: a GitTarget whose spec.path is a
// kustomize overlay reads a base OUTSIDE its subtree (the base/ + overlays/{env} shape
// reached via `../../base`). The operator must READ that base to render the overlay, while
// only ever WRITING inside spec.path.
//
// The mechanism is a re-root: the scan is anchored at renderBase — the lowest common
// ancestor of spec.path and every file the build reads outside it — so the store, the
// attribution, and the render oracle all run in one coordinate system with no `..`-escaping
// paths, exactly as a self-contained render root already does. writeSubdir is spec.path
// expressed relative to renderBase; it is the write jail the flush enforces. When the subtree
// reads no out-of-scope file, renderBase == spec.path and writeSubdir == "", so the scan is
// the plain subtree scan and nothing downstream changes.
//
// Read scope is what the folder's builds READ, as kustomize recorded it while the view built
// them: a base, a component, a patch, a generator input, whichever field named it. Nothing here
// follows a kustomization's references by hand. See
// docs/design/support-boundary/render-root-scoping.md §4 ("Read scope grows; write scope
// does not").

// renderScopeResult is the outcome of resolving a GitTarget subtree's read scope.
type renderScopeResult struct {
	// scan is the structural view the store is built from, keyed relative to renderBase.
	scan manifestanalyzer.FolderScan
	// renderBase is the scan anchor, slash-relative to the worktree root (equal to base
	// when no out-of-scope file is read).
	renderBase string
	// writeSubdir is spec.path relative to renderBase — the write jail. Empty when
	// renderBase == spec.path.
	writeSubdir string
	// view is the tree the scan was read from. The store takes its builds from it.
	view *treeView
	// readsKnown says every build of the folder succeeded, so scan holds everything they read. A
	// failed build stopped reading at its error, and may read any file of the tree after it.
	readsKnown bool
	// storeKey is a digest of everything the folder's store reads from the tree (scopeKey), and
	// "" when that is not known: the store is then built for every batch.
	storeKey string
}

// builds is where the store of this scope takes its builds from: the view's renderer, anchored at
// renderBase. Nil without a view, where the store builds over the scan's own files.
func (r renderScopeResult) builds() manifestanalyzer.Builds {
	if r.view == nil {
		return nil
	}
	return r.view.builds(r.renderBase, r.ignored)
}

// ignored names what leaves a file of the tree, slash from its root, out of the folder's scan, a
// default ignore pattern or a spec.ignoredFiles entry: the file is excluded, or a directory above it
// is, so a negation of the file's own path does not bring back a file under an excluded directory.
// It is "" for a file the scan reads. The matcher is relative to spec.path.
func (r renderScopeResult) ignored(file string) string {
	base := cleanSlash(path.Join(r.renderBase, r.writeSubdir))
	if r.scan.Ignore == nil || !pathWithin(file, base) {
		return ""
	}
	return r.view.scanLeavesOut(relUnder(base, file), r.scan.Ignore)
}

// scanRenderScope resolves the read scope of the GitTarget subtree at base (slash-relative
// to the tree root) over a view of the tree, and returns the store's structural view re-rooted
// at renderBase.
//
// It scans spec.path as the plain writer does, then adds every file the subtree's builds read
// from OUTSIDE spec.path, and re-keys the whole set relative to their common ancestor. A subtree
// that reads no out-of-scope file returns the plain scan.
func scanRenderScope(v *treeView, base string, ignored []string) (renderScopeResult, error) {
	base = cleanSlash(base)
	if link := v.linkAbove(base); link != "" {
		return renderScopeResult{}, symlinkRefusal(base, linkAboveError(base, link))
	}
	specScan, err := v.scanSubtree(base, ignored)
	if err != nil {
		return renderScopeResult{}, err
	}

	reads := v.readScope(base, specScan.YAMLFiles)
	readFiles, readsKnown := reads.files, reads.complete
	renderBase := base
	if len(readFiles) > 0 {
		// renderBase is the lowest ancestor of spec.path and every out-of-scope file the build
		// reads, so the whole scan re-keys under it with no `..`-escaping paths.
		renderBase = commonAncestor(append([]string{base}, dirsOf(readFiles)...))
	}
	writeSubdir := relUnder(renderBase, base)

	scan := rekeyScan(specScan, writeSubdir)
	for _, f := range readFiles {
		content, _, readErr := v.file(f)
		if readErr != nil {
			return renderScopeResult{}, fmt.Errorf("read %s: %w", f, readErr)
		}
		// Every file the build read joins the files the store reads, whatever its extension: a
		// strategic-merge patch named labels.patch is a document the store must see. The ones a
		// configMapGenerator reads move to its render inputs (below).
		scan.YAMLFiles = append(
			scan.YAMLFiles,
			manifestedit.FileContent{Path: relUnder(renderBase, f), Content: content},
		)
	}
	sortScan(&scan)
	// The files a configMapGenerator reads move out of the documents the store models into its
	// render inputs.
	var refused []manifestanalyzer.ForeignEntry
	manifestanalyzer.AttachGeneratorInputs(&scan, func(rel string) ([]byte, bool) {
		content, held, readErr := v.file(cleanSlash(path.Join(renderBase, rel)))
		// One outside the folder is not the folder's content: the build that reads it fails, and says why.
		if manifestanalyzer.IsFileTooLarge(readErr) && pathWithin(rel, writeSubdir) {
			refused = append(refused,
				manifestanalyzer.ForeignEntry{Path: rel, Kind: manifestanalyzer.ForeignInputTooLarge})
		}
		return content, held && readErr == nil
	})
	manifestanalyzer.RefuseInputs(&scan, refused)
	return renderScopeResult{
		scan: scan, renderBase: renderBase, writeSubdir: writeSubdir, view: v, readsKnown: readsKnown,
		storeKey: v.scopeKey(scan, reads),
	}, nil
}

// rekeyScan lifts a spec.path-relative scan into render coordinates by prefixing every
// managed path with writeSubdir. The ignore matcher is deliberately left spec.path-relative
// — it is a matcher, not a path, and the flush translates a planned write back to spec.path
// coordinates before consulting it.
func rekeyScan(scan manifestanalyzer.FolderScan, writeSubdir string) manifestanalyzer.FolderScan {
	if writeSubdir == "" {
		return scan
	}
	out := scan
	out.YAMLFiles = make([]manifestedit.FileContent, len(scan.YAMLFiles))
	for i, f := range scan.YAMLFiles {
		out.YAMLFiles[i] = manifestedit.FileContent{
			Path:    cleanSlash(path.Join(writeSubdir, f.Path)),
			Content: f.Content,
		}
	}
	out.NonYAML = make([]string, len(scan.NonYAML))
	for i, p := range scan.NonYAML {
		out.NonYAML[i] = cleanSlash(path.Join(writeSubdir, p))
	}
	out.Foreign = make([]manifestanalyzer.ForeignEntry, len(scan.Foreign))
	for i, fe := range scan.Foreign {
		fe.Path = cleanSlash(path.Join(writeSubdir, fe.Path))
		out.Foreign[i] = fe
	}
	return out
}

// dirsOf returns the containing directory of each slash file path.
func dirsOf(files []string) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = cleanSlash(path.Dir(f))
	}
	return out
}

// commonAncestor returns the lowest common directory (slash) of a set of slash paths,
// segment by segment. The inputs are all in-repo directories, so the result is at worst the
// repository root ("").
func commonAncestor(dirs []string) string {
	if len(dirs) == 0 {
		return ""
	}
	parts := strings.Split(cleanSlash(dirs[0]), "/")
	for _, d := range dirs[1:] {
		cur := strings.Split(cleanSlash(d), "/")
		n := 0
		for n < len(parts) && n < len(cur) && parts[n] == cur[n] {
			n++
		}
		parts = parts[:n]
	}
	return strings.Join(parts, "/")
}

// relUnder returns child expressed relative to ancestor, where ancestor is known to contain
// child. An empty ancestor (the repository root) returns child unchanged.
func relUnder(ancestor, child string) string {
	ancestor = cleanSlash(ancestor)
	child = cleanSlash(child)
	if ancestor == "" {
		return child
	}
	if ancestor == child {
		return ""
	}
	return strings.TrimPrefix(child, ancestor+"/")
}

// pathWithin reports whether the slash path p is within dir: equal to it, or nested under it
// on a segment boundary. An empty dir (the repository root) contains every path.
func pathWithin(p, dir string) bool {
	p = cleanSlash(p)
	dir = cleanSlash(dir)
	if dir == "" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// escapesRoot reports whether a cleaned slash path climbs above the repository root.
func escapesRoot(p string) bool {
	return p == ".." || strings.HasPrefix(p, "../")
}

// sortedKeys returns the sorted keys of a set-like map, so the walk order is deterministic.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// cleanSlash cleans a slash path, mapping "." (the root) to "".
func cleanSlash(p string) string {
	c := path.Clean(p)
	if c == "." {
		return ""
	}
	return c
}
