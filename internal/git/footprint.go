// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// A window's footprint is the set of Git files its writes may change. Two windows may be open side
// by side only while their footprints are proven not to overlap: otherwise the one that closes last
// could put an older value of a file over a newer one. See docs/design/concurrent-author-windows.md.
//
// A footprint is proven only where that is cheap and certain, and is unknown everywhere else. An
// unknown footprint still knows its GitTarget's folder: every file a GitTarget's commit changes is
// inside it (the write plan refuses a write that escapes spec.path, and the bootstrap files land
// in it), so it overlaps whatever is inside that folder and nothing outside it. Two GitTargets of
// one branch never nest, so their windows stay open side by side while both footprints stay inside
// their folders. A cause that reaches outside the folder, such as a folder that reads files outside spec.path, or a
// GitTarget that cannot be read at all, makes a footprint unknown everywhere, overlapping every
// other. A write is proven when all of these hold, on the checkout the next commit is planned on:
//
//   - the GitTarget declares no placement.default and no useKustomize, and no placement.byType
//     template for the object's kind: a template can bundle several objects into one file;
//   - its folder reads nothing outside spec.path, feeds no configMapGenerator, and holds no
//     kustomization the writer does not model;
//   - the object's file is governed by no kustomization (none in its directory or above, none
//     naming it), so the write registers nothing in a kustomization.yaml and creates none;
//   - the object's document is alone in its file, or the object has none and the built-in path is
//     free; the built-in path has no API version, so two versions of one object share it;
//   - the folder's bootstrap files are in place, so the commit adds none;
//   - the write is a whole object (not a field patch) of a type that is not encrypted.
//
// A proof holds for one revision: the checkout, named by how many resets and own commits it has
// seen, and the GitTarget's generation. Before a write is admitted beside other windows, every open
// window is proven again against the current revision (FootprintReproved). And before a proven
// window's write is committed, every path the commit would change must be inside its footprint, or
// inside its folder for a footprint unknown there: a commit that changes more is a footprint bug,
// and is refused (footprintViolationError).

// footprint is the set of Git files a window's writes may change, as proven against one revision.
type footprint struct {
	// paths are the files, slash-separated and relative to the worktree root, sorted and distinct.
	paths []string
	// unknown says why the footprint could not be proven; empty when it is.
	unknown string
	// folder is the GitTarget's folder, slash-relative to the worktree root, "" for the root. An
	// unknown footprint may change any file inside it, and none outside it, unless everywhere.
	folder string
	// everywhere says an unknown footprint may change any file of the branch: its cause reaches
	// outside the folder, or the folder is not known.
	everywhere bool
	// revision is what the footprint was proven against.
	revision footprintRevision
}

// unknownEverywhere is a footprint that cannot be proven, and may change any file of the branch.
func unknownEverywhere(why string, rev footprintRevision) footprint {
	return footprint{unknown: why, everywhere: true, revision: rev}
}

// unknownIn is a footprint that cannot be proven, and may change any file inside folder.
func unknownIn(folder, why string, rev footprintRevision) footprint {
	return footprint{unknown: why, folder: folder, revision: rev}
}

// footprintRevision is what a footprint is proven against: the checkout, named by how many resets
// and own commits the worker has made, and the spec of the window's GitTarget, named by its UID and
// generation. The UID is part of it because a GitTarget deleted and created again under its name
// starts again at the same generation, with another spec: a proof of the old one says nothing.
type footprintRevision struct {
	resets     uint64
	commits    uint64
	uid        string
	generation int64
	// read says the GitTarget could be read, so generation is its own.
	read bool
}

// known reports whether the footprint is proven.
func (f footprint) known() bool { return f.unknown == "" }

// overlaps reports whether the two footprints may change one file: when they share a path, when an
// unknown one reaches a path of the other, or when both are unknown and their folders nest. An
// unknown footprint that reaches everywhere overlaps every other.
func (f footprint) overlaps(other footprint) bool {
	switch {
	case f.known() && other.known():
		for _, p := range f.paths {
			if _, found := slices.BinarySearch(other.paths, p); found {
				return true
			}
		}
		return false
	case !f.known() && !other.known():
		return f.everywhere || other.everywhere || foldersNest(f.folder, other.folder)
	case !f.known():
		return f.reachesAny(other.paths)
	default:
		return other.reachesAny(f.paths)
	}
}

// reachesAny reports whether the unknown footprint f may change one of paths.
func (f footprint) reachesAny(paths []string) bool {
	if f.everywhere {
		return true
	}
	return slices.ContainsFunc(paths, func(p string) bool { return pathInFolder(p, f.folder) })
}

// union is every path of both, proven against f's revision; unknown when either is, as wide as the
// wider of the two.
func (f footprint) union(other footprint) footprint {
	switch {
	case !f.known() && (other.known() || f.everywhere || !other.everywhere):
		return f
	case !other.known():
		other.paths, other.revision = nil, f.revision
		return other
	}
	paths := slices.Concat(f.paths, other.paths)
	slices.Sort(paths)
	return footprint{paths: slices.Compact(paths), folder: f.folder, revision: f.revision}
}

// checkable reports whether a commit can be checked against the footprint: one that reaches
// everywhere allows any path.
func (f footprint) checkable() bool { return f.known() || !f.everywhere }

// outside returns the paths the footprint does not allow: those not in it, or, for one unknown
// inside its folder, those outside the folder.
func (f footprint) outside(paths []string) []string {
	var out []string
	for _, p := range paths {
		switch {
		case !f.known():
			if !f.everywhere && !pathInFolder(p, f.folder) {
				out = append(out, p)
			}
		default:
			if _, found := slices.BinarySearch(f.paths, p); !found {
				out = append(out, p)
			}
		}
	}
	return out
}

// String is the footprint for a log line.
func (f footprint) String() string {
	switch {
	case f.known():
		return "[" + strings.Join(f.paths, " ") + "]"
	case f.everywhere:
		return "unknown everywhere: " + f.unknown
	default:
		return "unknown in " + folderString(f.folder) + ": " + f.unknown
	}
}

// pathInFolder reports whether p, slash-relative to the worktree root, is inside folder ("" is the
// root, which holds every path).
func pathInFolder(p, folder string) bool {
	return folder == "" || p == folder || strings.HasPrefix(p, folder+"/")
}

// foldersNest reports whether one folder is the other or holds it.
func foldersNest(a, b string) bool {
	return pathInFolder(a, b) || pathInFolder(b, a)
}

// folderString is a folder for a log line.
func folderString(folder string) string {
	if folder == "" {
		return "/"
	}
	return folder + "/"
}

// String is the revision for a log line.
func (r footprintRevision) String() string {
	return fmt.Sprintf("resets=%d commits=%d uid=%s generation=%d", r.resets, r.commits, r.uid, r.generation)
}

// sameSpec reports whether r and other are of one spec of one GitTarget: one UID and one generation.
func (r footprintRevision) sameSpec(other footprintRevision) bool {
	return r.uid == other.uid && r.generation == other.generation
}

// footprintString is a window's footprint for a log line: "unproven" for a window that never had
// company, and so never needed one.
func footprintString(f *footprint) string {
	if f == nil {
		return "unproven"
	}
	return f.String()
}

// footprintIndex is what proving a GitTarget's writes needs to know about its folder at one revision.
// The loop keeps one per GitTarget, and builds it again once the revision moves.
type footprintIndex struct {
	revision footprintRevision
	// unknown says why no write of the GitTarget can be proven at this revision; empty when they can.
	unknown string
	// everywhere says the unknown's cause reaches outside the folder, or the folder is not known: a
	// write of the GitTarget may then change any file of the branch.
	everywhere bool
	// base is the GitTarget's folder, slash-relative to the worktree root.
	base   string
	root   string
	store  *manifestanalyzer.ManifestStore
	docLoc map[*manifestanalyzer.DocumentModel]manifestanalyzer.RecordRef
	policy *manifestanalyzer.PlacementPolicy
	// content is every scanned YAML file's bytes, by its path relative to base.
	content map[string][]byte
	writer  eventContentWriter
}

// currentRevision is the revision a footprint of the GitTarget is proven against now, and whether
// it could be read.
func (l *branchWorkerEventLoop) currentRevision(name, namespace string) (footprintRevision, bool) {
	target, err := l.w.getGitTarget(l.w.ctx, name, namespace)
	if err != nil {
		return footprintRevision{}, false
	}
	return footprintRevision{
		resets:     l.w.checkoutResets.Load(),
		commits:    l.w.checkoutCommits.Load(),
		uid:        string(target.UID),
		generation: target.Generation,
		read:       true,
	}, true
}

// proveEvents proves the footprint of events, all of one GitTarget, against the current revision, for
// a write the loop admits now: the next commit is planned on the checkout once it holds every decided
// write.
func (l *branchWorkerEventLoop) proveEvents(name, namespace string, events []Event) footprint {
	return l.proveOn(name, namespace, events, l.checkoutCurrent() && !l.w.worktreeDirty())
}

// proveOn proves the footprint of events against the current revision. planned says whether the
// checkout is the tree their commit is planned on; a proof of any other tree is unknown.
func (l *branchWorkerEventLoop) proveOn(name, namespace string, events []Event, planned bool) footprint {
	rev, ok := l.currentRevision(name, namespace)
	if !ok {
		return unknownEverywhere("the GitTarget cannot be read", footprintRevision{})
	}
	target := itypes.NewResourceReference(name, namespace)
	if !planned {
		return l.unplannedFootprint(target, rev)
	}
	ix := l.footprintIndexFor(target, rev, events)
	if ix.unknown != "" {
		return ix.unknownFootprint()
	}
	f := footprint{folder: ix.base, revision: rev}
	for i := range events {
		file, why := ix.fileFor(events[i])
		if why != "" {
			// Every cause fileFor names is about where in the folder the write lands: the write plan
			// refuses one that escapes spec.path.
			return unknownIn(ix.base, why, rev)
		}
		if file != "" {
			f = f.union(footprint{paths: []string{file}, folder: ix.base, revision: rev})
		}
	}
	return f
}

// unplannedFootprint is the footprint of a write proven while the checkout is not the tree its
// commit is planned on: unknown, inside the folder when the GitTarget's last index, of this spec
// (UID and generation) and with no reset since, found that the folder reaches nothing outside
// spec.path. The
// commits in between are the worker's own, which write inside their folders and add no reference
// out of one; only a reset, or a change of the GitTarget, can make a folder reach outside.
func (l *branchWorkerEventLoop) unplannedFootprint(target itypes.ResourceReference, rev footprintRevision) footprint {
	const why = "the checkout does not hold every decided write yet"
	ix := l.footprints[target]
	if ix == nil || ix.everywhere || ix.revision.resets != rev.resets || !ix.revision.sameSpec(rev) {
		return unknownEverywhere(why, rev)
	}
	return unknownIn(ix.base, why, rev)
}

// unknownFootprint is the footprint of every write of the GitTarget at the index's revision, which
// none can be proven at.
func (ix *footprintIndex) unknownFootprint() footprint {
	if ix.everywhere {
		return unknownEverywhere(ix.unknown, ix.revision)
	}
	return unknownIn(ix.base, ix.unknown, ix.revision)
}

// unknownEverywhere records that no write of the GitTarget can be proven, for a cause that reaches
// outside its folder.
func (ix *footprintIndex) unknownEverywhere(why string) *footprintIndex {
	ix.unknown, ix.everywhere = why, true
	return ix
}

// unknownInFolder records that no write of the GitTarget can be proven, for a cause inside its
// folder.
func (ix *footprintIndex) unknownInFolder(why string) *footprintIndex {
	ix.unknown = why
	return ix
}

// proveWindow proves the footprint of every write window holds, against the current revision.
func (l *branchWorkerEventLoop) proveWindow(window *openWindow) footprint {
	return l.proveEvents(window.GitTarget, window.GitTargetNamespace, window.orderedEvents())
}

// footprintIndexFor returns the GitTarget's index at rev, building it when the one kept is of another
// revision.
func (l *branchWorkerEventLoop) footprintIndexFor(
	target itypes.ResourceReference, rev footprintRevision, events []Event,
) *footprintIndex {
	if ix := l.footprints[target]; ix != nil && ix.revision == rev {
		return ix
	}
	ix := l.buildFootprintIndex(target, rev, events)
	if l.footprints == nil {
		l.footprints = map[itypes.ResourceReference]*footprintIndex{}
	}
	l.footprints[target] = ix
	return ix
}

// buildFootprintIndex scans the GitTarget's folder as the write plan does, and records what decides
// whether a write there can be proven.
func (l *branchWorkerEventLoop) buildFootprintIndex(
	target itypes.ResourceReference, rev footprintRevision, events []Event,
) *footprintIndex {
	ix := &footprintIndex{revision: rev, writer: l.w.contentWriter}
	md, err := l.w.resolveTargetMetadata(l.w.ctx, target.Name, target.Namespace)
	if err != nil {
		return ix.unknownEverywhere("the GitTarget cannot be resolved")
	}
	ix.policy = md.Placement
	ix.root, ix.base = l.w.repoPath(), sanitizePath(md.Path)
	if _, err := os.Stat(filepath.Join(ix.root, ".git")); err != nil {
		// Outside: nothing says what the first checkout holds.
		return ix.unknownEverywhere("the repository is not checked out")
	}

	// What the folder reads is decided first, before any cause inside it: a folder that reads
	// another folder's files depends on that folder's windows whatever else makes its own writes
	// unknown, so a base and the overlay that reads it never collect side by side.
	scoped, err := l.scanFolder(ix.root, ix.base)
	switch {
	case err != nil:
		// Outside: an unreadable folder may read anything.
		return ix.unknownEverywhere("the folder cannot be scanned")
	case scoped.writeSubdir != "" || generatorReadsOutside(scoped.scan.InputFiles):
		// Outside: what the folder renders depends on files another folder holds.
		return ix.unknownEverywhere("the folder reads files outside spec.path")
	case !scoped.readsKnown:
		// Outside: a build that fails stopped reading at its error, and may read any file after it.
		return ix.unknownEverywhere("a build of the folder fails, so what it reads is not known")
	}

	// Every cause from here on is inside the folder: the write plan refuses a write that escapes
	// spec.path (pathScopePrecondition), and the bootstrap files land in it.
	if why := wholeTargetUnproven(md.Placement); why != "" {
		return ix.unknownInFolder(why)
	}
	if missing := missingBootstrapFile(ix.root, ix.base, md.BootstrapOptions); missing != "" {
		return ix.unknownInFolder("the folder's bootstrap file " + missing + " is not in Git yet")
	}
	if len(scoped.scan.InputFiles) > 0 {
		return ix.unknownInFolder("the folder feeds a configMapGenerator")
	}
	mapper := l.w.mapperForCluster(clusterIDForEvents(events))
	ix.store = manifestanalyzer.BuildStoreFromScan(l.w.ctx, scoped.scan, mapper, manifestanalyzer.WriterAllowlist(),
		manifestanalyzer.WithDeclaredNamespace(md.Namespaces.declaredNamespace()),
		manifestanalyzer.WithBuilds(scoped.builds()))
	for _, k := range ix.store.Kustomizations {
		if k.Unsupported {
			return ix.unknownInFolder("the folder holds a kustomization the writer does not model")
		}
	}
	ix.docLoc = ix.store.DocumentLocations()
	ix.content = make(map[string][]byte, len(scoped.scan.YAMLFiles))
	for _, f := range scoped.scan.YAMLFiles {
		ix.content[f.Path] = f.Content
	}
	return ix
}

// scanFolder scans the folder at base as the write plan does, over the checkout's view. A folder
// that does not exist yet, as before a GitTarget's first commit, holds nothing and reads nothing.
func (l *branchWorkerEventLoop) scanFolder(root, base string) (renderScopeResult, error) {
	l.w.repoMu.Lock()
	defer l.w.repoMu.Unlock()
	repo, err := gogit.PlainOpen(root)
	if err != nil {
		return renderScopeResult{}, err
	}
	view, err := l.w.checkoutView(repo)
	if err != nil {
		return renderScopeResult{}, err
	}
	return scanRenderScope(view, base)
}

// generatorReadsOutside reports whether a configMapGenerator input, relative to the folder, is
// outside it.
func generatorReadsOutside(inputs []manifestedit.FileContent) bool {
	return slices.ContainsFunc(inputs, func(f manifestedit.FileContent) bool {
		clean := path.Clean(filepath.ToSlash(f.Path))
		return clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean)
	})
}

// wholeTargetUnproven says why no write of a GitTarget with this placement can be proven, or "".
func wholeTargetUnproven(policy *manifestanalyzer.PlacementPolicy) string {
	switch {
	case policy == nil:
		return ""
	case policy.UseKustomize:
		return "placement.useKustomize is on"
	case policy.Default != "":
		return "placement.default is set"
	default:
		return ""
	}
}

// missingBootstrapFile names a bootstrap file the next commit to the folder would add, or "". It reads
// the commit HEAD names, not the disk: a write stages its folder's bootstrap files before it plans,
// and they commit with it, or are taken back when it changes nothing (discardUncommittedBootstrap).
func missingBootstrapFile(root, base string, options pathBootstrapOptions) string {
	if !options.Enabled {
		return ""
	}
	entries, err := bootstrapTemplateFS.ReadDir(bootstrapTemplateDir)
	if err != nil {
		return bootstrapTemplateDir
	}
	tree, err := headTree(root)
	if err != nil {
		return "(HEAD cannot be read)"
	}
	for _, entry := range entries {
		if shouldSkipBootstrapEntry(entry, options) {
			continue
		}
		if _, err := tree.File(path.Join(base, entry.Name())); err != nil {
			return entry.Name()
		}
	}
	return ""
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

// fileFor is the one file, slash-relative to the worktree root, a write of the event may change: ""
// when it changes none, with why it cannot be proven when it cannot.
func (ix *footprintIndex) fileFor(event Event) (string, string) {
	switch {
	case event.IsFieldPatch():
		return "", "a field patch"
	case ix.writer.isSensitiveIdentifier(event.Identifier):
		return "", "an encrypted type"
	case event.Operation == string(itypes.OperationDelete):
		return ix.deleteFile(event)
	default:
		return ix.upsertFile(event)
	}
}

// upsertFile is fileFor for a create or an update: the file holding the object's document, or the
// built-in path for an object with none.
func (ix *footprintIndex) upsertFile(event Event) (string, string) {
	id, ok := manifestIdentity(event.Object)
	if !ok {
		return "", "an object without a manifest identity"
	}
	if dm := ix.store.ByManifestIdentity[id]; dm != nil {
		return ix.aloneIn(ix.docLoc[dm].FilePath)
	}
	if len(ix.store.GeneratedObjectsFor(event.Object)) > 0 {
		return "", "an object a configMapGenerator renders"
	}
	kind := event.Object.GetKind()
	if ix.policy != nil && ix.policy.ByType[kind] != "" {
		return "", "a placement.byType template for " + kind
	}
	placement, err := manifestanalyzer.LocateNew(ix.store, ix.policy, manifestanalyzer.PlacementRequest{
		Identifier: event.Identifier,
		Kind:       kind,
		Labels:     event.Object.GetLabels(),
	})
	switch {
	case err != nil:
		return "", "a placement that cannot be resolved"
	case placement.Source != manifestanalyzer.PlacementSourceBuiltin || placement.Append ||
		placement.Kustomization != nil:
		return "", "a new document placed beside others"
	case ix.governed(placement.Path):
		return "", "a new document under a kustomization"
	}
	destination := filepath.Join(ix.root, filepath.FromSlash(ix.base), filepath.FromSlash(placement.Path))
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		return "", "a new document at a path that is taken"
	}
	return ix.repoPath(placement.Path), ""
}

// deleteFile is fileFor for a delete: the file holding the object's document, or none when Git holds
// no document of it.
func (ix *footprintIndex) deleteFile(event Event) (string, string) {
	if id, ok := manifestIdentity(event.Object); ok {
		if dm := ix.store.ByManifestIdentity[id]; dm != nil {
			return ix.aloneIn(ix.docLoc[dm].FilePath)
		}
	}
	if action, found := manifestanalyzer.PlanDelete(ix.store, event.Identifier); found {
		return ix.aloneIn(action.Ref.FilePath)
	}
	if len(ix.store.Kustomizations) > 0 {
		// A delete of an object no document holds may still remove a generator's entry.
		return "", "a delete of an object no document holds, in a folder with a kustomization"
	}
	return "", ""
}

// aloneIn is file, which holds the object's document, when that document is alone in it and no
// kustomization governs it.
func (ix *footprintIndex) aloneIn(file string) (string, string) {
	if ix.governed(file) {
		return "", "a document under a kustomization"
	}
	inventory, diags := manifestedit.IndexFile(file, ix.content[file])
	if len(inventory.Records) != 1 {
		return "", "a document in a file with others"
	}
	for _, d := range diags {
		if d.Reason == manifestedit.ReasonNotKRM || d.Reason == manifestedit.ReasonInvalidYAML {
			return "", "a document in a file with others"
		}
	}
	return ix.repoPath(file), ""
}

// governed reports whether a kustomization governs file, relative to base: one in its directory or
// above, or one naming it, or a directory above it, among its resources or patches.
func (ix *footprintIndex) governed(file string) bool {
	within := func(dir string) bool { return dir == "." || dir == "" || strings.HasPrefix(file, dir+"/") }
	for dir, k := range ix.store.Kustomizations {
		if within(dir) || slices.Contains(k.Patches, file) {
			return true
		}
		for _, entry := range k.Resources {
			if named := path.Clean(path.Join(path.Dir(k.Path), entry)); named == file || within(named) {
				return true
			}
		}
	}
	return false
}

// repoPath is file, relative to base, relative to the worktree root.
func (ix *footprintIndex) repoPath(file string) string {
	if ix.base == "" {
		return file
	}
	return ix.base + "/" + file
}

// footprintViolationError refuses a commit that would change files outside its window's footprint.
type footprintViolationError struct {
	outside   []string
	footprint footprint
}

func (e *footprintViolationError) Error() string {
	return fmt.Sprintf("the commit would change %s, outside its window's footprint %s",
		strings.Join(e.outside, ", "), e.footprint)
}

// proveBeforeCommit proves the footprint of the decided write at i again on the tree its first commit
// is planned on, once the checkout holds every write before it: the windows a write's admission
// closed commit before it, and can move what it changes (a delete committed first turns its update
// into a create). The check before the commit is then of a proof of that very tree.
func (l *branchWorkerEventLoop) proveBeforeCommit(i int) {
	pendingWrite := &l.pendingWrites[i]
	if pendingWrite.footprint == nil || pendingWrite.committedOnce || len(pendingWrite.Events) == 0 {
		return
	}
	name, namespace := pendingWrite.windowTarget()
	planned := l.w.checkoutHolds(i) && !l.w.rootParentStale() && !l.w.worktreeDirty()
	proven := l.proveOn(name, namespace, pendingWrite.Events, planned)
	pendingWrite.footprint = &proven
}

// checkFootprint refuses the commit about to be made from the staged changes when it changes a file
// outside the write's footprint, or outside its folder for a footprint unknown inside it. It checks a write's first commit only, against a footprint proven
// on the tree the commit is planned on (proveBeforeCommit). A proof of another tree, after a reset
// or a change of the GitTarget, says nothing about this one, and the commit is not checked
// (FootprintCheckSkipped). It reports whether it checked the commit: the caller logs
// FootprintChecked once the commit is made.
func (w *BranchWorker) checkFootprint(
	worktree *gogit.Worktree, pendingWrite *PendingWrite, first bool,
) (bool, error) {
	f := pendingWrite.footprint
	if f == nil || !f.checkable() || !first {
		return false, nil
	}
	if !w.provenOnCheckout(pendingWrite.Target(), f.revision) {
		w.Log.V(1).Info("Not checking a commit against its window's footprint: the proof is of another tree",
			"branch", w.Branch, "footprint", f.String(), "revision", f.revision.String(),
			"decision", decisionFootprintCheckSkipped)
		return false, nil
	}
	changed, err := stagedPaths(worktree)
	if err != nil {
		return false, fmt.Errorf("read the staged changes: %w", err)
	}
	if outside := f.outside(changed); len(outside) > 0 {
		return false, &footprintViolationError{outside: outside, footprint: *f}
	}
	return true, nil
}

// logFootprintChecked logs the commit checkFootprint checked, once it is made. The tree and its
// parent's tree name the change that was checked across a rebuild of the commit onto the same
// parent, which makes a new commit of it and checks it no more: its actions were decided already.
// The tree alone is not enough: a later commit can return to the same tree from another parent, by
// a change nobody checked.
func (w *BranchWorker) logFootprintChecked(
	repo *gogit.Repository, hash plumbing.Hash, pendingWrite *PendingWrite, checked bool,
) {
	if !checked {
		return
	}
	var tree, parentTree plumbing.Hash
	if commit, err := repo.CommitObject(hash); err == nil {
		tree = commit.TreeHash
		if parent, err := commit.Parent(0); err == nil {
			parentTree = parent.TreeHash
		}
	}
	w.Log.Info("Checked a commit against its window's footprint", "branch", w.Branch,
		"commit", hash.String(), "tree", tree.String(), "parentTree", parentTree.String(),
		"footprint", pendingWrite.footprint.String(), "decision", decisionFootprintChecked)
}

// provenOnCheckout reports whether rev is the revision the checkout is at now.
func (w *BranchWorker) provenOnCheckout(target ResolvedTargetMetadata, rev footprintRevision) bool {
	current, err := w.getGitTarget(w.ctx, target.Name, target.Namespace)
	return err == nil && string(current.UID) == rev.uid && current.Generation == rev.generation &&
		w.checkoutResets.Load() == rev.resets &&
		w.checkoutCommits.Load() == rev.commits
}

// stagedPaths is every path the next commit changes: the index against HEAD, sorted.
func stagedPaths(worktree *gogit.Worktree) ([]string, error) {
	status, err := worktree.Status()
	if err != nil {
		return nil, err
	}
	var paths []string
	for p, s := range status {
		if s.Staging != gogit.Unmodified && s.Staging != gogit.Untracked {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return paths, nil
}
