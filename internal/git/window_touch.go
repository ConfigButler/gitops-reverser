// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	gogit "github.com/go-git/go-git/v6"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
)

// What a write touches and reaches, over the dependency graph of the tree it is planned on
// (docs/future/dependency-graph-plan-and-backlog.md, step 3). It is the one definition of what a
// window touches: window admission asks it whether two open windows depend on each other, a resync
// asks it which windows it reaches, and the check before a commit compares the commit with the
// plan it made.
//
// A window's touch is its plan, made in memory over the view of the checkout: the nodes the plan
// changes (the documents, or the files when a document cannot address the change), the identities
// of its events and the nodes of the objects they name, so a write that changes nothing still
// counts (#505), and its GitTarget, whose discovery files decide how its folder is read. What it
// reaches is what the graph says a change to those nodes can affect, over the view and the
// candidate the plan makes, stopping at what re-renders unchanged (depgraph.Settle).
//
// Two windows depend on each other when either reaches what the other touches. The window model
// (window_pair_model_test.go) holds this to the reference that replans each window over the tree the
// other leaves: sets of windows it calls pairwise independent close in any order with the same
// result.
//
// Where the graph cannot answer, the answer is the coarsest of the same query (decision 6): a write
// that cannot be planned touches every file of its GitTarget's folder, as a resync does, and one
// whose GitTarget cannot be read, or whose reach meets a gap, depends on every other window.

// viewRevision is what a touch is computed against: the checkout, named by how many resets and own
// commits the worker has made, and the spec of the window's GitTarget, named by its UID and
// generation. The UID is part of it because a GitTarget deleted and created again under its name
// starts again at the same generation, with another spec.
type viewRevision struct {
	resets     uint64
	commits    uint64
	uid        string
	generation int64
}

// String is the revision for a log line.
func (r viewRevision) String() string {
	return fmt.Sprintf("resets=%d commits=%d uid=%s generation=%d", r.resets, r.commits, r.uid, r.generation)
}

// touch is what a write, a window or a resync changes and reaches over one view.
type touch struct {
	revision viewRevision
	// before and after are the graphs of the view and of the candidate the plan makes; after is nil
	// for a touch that was not planned. They answer Explain for a close reason.
	before, after *depgraph.Graph
	// changed is what the touch starts from: the changed nodes of the plan, or of the folder.
	changed []string
	// touched is what the touch changes, the identities of its objects among them; reads is what it
	// depends on without changing: its GitTarget, whose discovery files decide how the folder is read,
	// and for a resync what the folder's builds read. A change of another window must reach neither.
	// reaches is what this one's change reaches; touched is part of it.
	touched, reads, reaches map[string]struct{}
	// gaps are where its reach runs out of evidence.
	gaps []depgraph.Gap
	// everything says the touch depends on every other: why says what it could not read.
	everything bool
	// coarse says why the touch is a whole folder's rather than a plan's; "" for a planned touch.
	coarse string
	// paths are the files the plan changes, slash from the tree root, sorted.
	paths []string
	// objects are the identities of the objects its events write, as depgraph.ObjectIdentity spells
	// them: an apply that overwrites one of them overwrites the window's live edit, whatever the
	// plan changes in Git.
	objects []string
	// folder is the GitTarget folder a window's or a resync's touch writes in, slash from the tree
	// root; documents are, for a change of the tree that is no plan (an incoming commit), the files
	// of the documents it changes, by the identity of the object each holds.
	folder    string
	documents map[string][]string
}

// everythingTouch is the coarsest answer: a touch that depends on every other.
func everythingTouch(why string, rev viewRevision) *touch {
	return &touch{revision: rev, everything: true, coarse: why}
}

// String is the touch for a log line.
func (t *touch) String() string {
	switch {
	case t == nil:
		return "unplanned"
	case t.everything:
		return "everything: " + t.coarse
	case t.coarse != "":
		return fmt.Sprintf("folder (%s): %d nodes", t.coarse, len(t.touched))
	default:
		return "[" + strings.Join(t.paths, " ") + "]"
	}
}

// dependence is why two touches depend on each other: the close reason it gives, and what names
// the dependency, a node both touch, the chain from one change to what the other touches, or the
// gap.
type dependence struct {
	reason windowFinalizeReason
	why    string
}

// dependenceOf says whether two touches depend on each other, and why: when either reaches what the
// other touches or reads. A node both change is a path_conflict, as is a change of a document, in a
// window's folder, of an object the window writes; a change of one that reaches what the other
// touches or reads is reaches, named by the chain the graph explains. A touch that depends
// on everything, a reach into a gap, and a dependence of a touch that is a whole folder's rather than
// a plan's are reach_unknown, named by why the graph cannot say more.
func dependenceOf(a, b *touch) (dependence, bool) {
	switch {
	case a.everything:
		return dependence{windowFinalizeReasonReachUnknown, a.coarse}, true
	case b.everything:
		return dependence{windowFinalizeReasonReachUnknown, b.coarse}, true
	}
	if why, ok := sharedChange(a, b); ok {
		return coarseOr(a, b, dependence{windowFinalizeReasonPathConflict, why}), true
	}
	if gaps := slices.Concat(a.gaps, b.gaps); len(gaps) > 0 {
		return dependence{windowFinalizeReasonReachUnknown,
			"the graph cannot say what a change reaches past " + gaps[0].Node + ": " + gaps[0].Reason}, true
	}
	for _, pair := range [][2]*touch{{a, b}, {b, a}} {
		from, to := pair[0], pair[1]
		n, ok := firstShared(from.reaches, to.touched)
		if !ok {
			n, ok = firstShared(from.reaches, to.reads)
		}
		if ok {
			return coarseOr(a, b, dependence{windowFinalizeReasonReaches, from.chainTo(n)}), true
		}
	}
	return dependence{}, false
}

// sharedChange names what two touches both change: a node, or an object one writes whose document,
// in its folder, the other changes.
func sharedChange(a, b *touch) (string, bool) {
	if n, ok := firstShared(a.touched, b.touched); ok {
		return "both change " + n, true
	}
	for _, pair := range [][2]*touch{{a, b}, {b, a}} {
		if id, ok := writesDocumentOf(pair[0], pair[1]); ok {
			return "both write " + id, true
		}
	}
	return "", false
}

// coarseOr is dep, unless either touch is a whole folder's rather than a plan's: then the
// dependence is reach_unknown, named by why the touch is coarse.
func coarseOr(a, b *touch, dep dependence) dependence {
	for _, t := range []*touch{a, b} {
		if t.coarse != "" {
			return dependence{windowFinalizeReasonReachUnknown, t.coarse + ": " + dep.why}
		}
	}
	return dep
}

// firstShared is the first node, in sorted order, of a that b holds.
func firstShared(a, b map[string]struct{}) (string, bool) {
	var shared []string
	for n := range a {
		if _, ok := b[n]; ok {
			shared = append(shared, n)
		}
	}
	if len(shared) == 0 {
		return "", false
	}
	return slices.Min(shared), true
}

// chainTo names how the touch's change reaches n: the shortest edge path the graph explains from one
// of its changed nodes, in the view or in the candidate.
func (t *touch) chainTo(n string) string {
	for _, g := range []*depgraph.Graph{t.after, t.before} {
		if g == nil {
			continue
		}
		for _, from := range t.changed {
			if path := g.Explain(from, n); len(path) > 0 {
				return chainString(path)
			}
		}
	}
	return "a change reaches " + n
}

// chainString is an edge path for a log line: "a -reads-> b -produces-> c".
func chainString(path []depgraph.Edge) string {
	var b strings.Builder
	b.WriteString(path[0].From)
	for _, e := range path {
		fmt.Fprintf(&b, " -%s-> %s", e.Kind, e.To)
	}
	return b.String()
}

// touchOf is what a write of events, all of one GitTarget, touches and reaches, planned now on the
// tree its commit is planned on: the checkout, once it holds every decided write. While it does not,
// the write touches its whole folder.
func (l *branchWorkerEventLoop) touchOf(name, namespace string, events []Event) *touch {
	rev, ok := l.currentRevision(name, namespace)
	if !ok {
		return everythingTouch("the GitTarget cannot be read", rev)
	}
	md, err := l.w.resolveTargetMetadata(l.w.ctx, name, namespace)
	if err != nil {
		return everythingTouch("the GitTarget cannot be resolved", rev)
	}
	view, err := l.w.currentView()
	if err != nil {
		return everythingTouch("the checkout cannot be read: "+err.Error(), rev)
	}
	if !l.checkoutCurrent() || l.w.worktreeDirty() {
		return coarseWriteTouch(view, md, events, rev, "the checkout does not hold every decided write yet")
	}
	return l.w.planTouch(view, md, events, rev)
}

// coarseWriteTouch is the touch of a write that cannot be planned over the view: a resync's touch of
// its folder, which reads what the folder's builds read outside it, and the write's own objects, so
// another write of one of them, or a change that reaches what renders it, depends on it as on a plan.
// It is never narrower than the plan it stands for.
func coarseWriteTouch(view *treeView, md ResolvedTargetMetadata, events []Event, rev viewRevision,
	why string,
) *touch {
	t := folderTouch(view, md, rev, why, true)
	base := sanitizePath(md.Path)
	for _, e := range events {
		for _, n := range append(objectNodes(view.graph, base, e), eventNode(e)) {
			t.touched[n] = struct{}{}
			t.reaches[n] = struct{}{}
		}
	}
	t.objects = eventObjects(events)
	return t
}

// eventObjects are the identities of the objects events write, sorted: a delete that carries no
// object is known by the document its plan removes.
func eventObjects(events []Event) []string {
	var out []string
	for _, e := range events {
		if e.Object == nil {
			continue
		}
		out = append(out, depgraph.ObjectIdentity(e.Object.GetAPIVersion(), e.Object.GetKind(),
			e.Object.GetNamespace(), e.Object.GetName()))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// currentRevision is the revision a touch of the GitTarget is computed against now, and whether
// the GitTarget could be read.
func (l *branchWorkerEventLoop) currentRevision(name, namespace string) (viewRevision, bool) {
	rev := viewRevision{resets: l.w.checkoutResets.Load(), commits: l.w.checkoutCommits.Load()}
	target, err := l.w.getGitTarget(l.w.ctx, name, namespace)
	if err != nil {
		return rev, false
	}
	rev.uid, rev.generation = string(target.UID), target.Generation
	return rev, true
}

// currentView is the view of the checkout's next commit.
func (w *BranchWorker) currentView() (*treeView, error) {
	w.repoMu.Lock()
	defer w.repoMu.Unlock()
	root := w.repoPath()
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return nil, fmt.Errorf("the repository is not checked out: %w", err)
	}
	repo, err := gogit.PlainOpen(root)
	if err != nil {
		return nil, err
	}
	return w.checkoutView(repo)
}

// planTouch plans events over view in memory, as their commit plans them, and is what the plan
// touches and reaches. A plan the writer refuses commits nothing, and touches its whole folder:
// the writer's refusal is not evidence about where else it would write.
func (w *BranchWorker) planTouch(view *treeView, md ResolvedTargetMetadata, events []Event, rev viewRevision) *touch {
	changes, err := w.plannedChanges(view, md, events)
	if err != nil {
		return coarseWriteTouch(view, md, events, rev, "the write cannot be planned: "+err.Error())
	}
	g := view.graph
	t := changeTouch(g, changes)
	t.revision = rev
	t.reads[targetNode(md)] = struct{}{}
	base := sanitizePath(md.Path)
	for _, e := range events {
		for _, n := range append(objectNodes(g, base, e), eventNode(e)) {
			t.touched[n] = struct{}{}
			t.reaches[n] = struct{}{}
		}
	}
	t.objects, t.folder = eventObjects(events), base
	return t
}

// changeTouch is what a change to the tree g describes touches and reaches: the nodes it changes,
// and what those reach over g and the candidate the change makes, stopping at what re-renders
// unchanged. A directory's membership and subtree are reached, never touched: two changes that each
// add a file of their own do not change one thing. It is a plan's touch before its GitTarget and
// objects, and an incoming commit's.
func changeTouch(g *depgraph.Graph, changes []depgraph.FileChange) *touch {
	t := &touch{before: g, touched: map[string]struct{}{}, reads: map[string]struct{}{}, reaches: map[string]struct{}{}}
	t.changed = g.ChangedNodes(changes)
	t.after = g.Candidate(changes)
	reached, _, gaps := depgraph.Settle(t.changed, g, t.after)
	for _, n := range t.changed {
		if !depgraph.IsMembershipNode(n) {
			t.touched[n] = struct{}{}
		}
	}
	for _, n := range reached {
		t.reaches[n] = struct{}{}
	}
	t.gaps = gaps
	for _, c := range changes {
		t.paths = append(t.paths, c.Path)
	}
	slices.Sort(t.paths)
	t.documents = documentObjects(t.changed)
	return t
}

// deltaTouch is what a change between two trees touches and reaches, over the graph g of a tree
// that may hold either side of it, or a change of its own beside it: the graph of each side is g with
// the change's paths as that side holds them, which is g itself where g holds that side already. An
// incoming commit is inspected this way whether the checkout is still before it (fetched without a
// reset) or already on it (reset or replayed onto it). from and to name the same paths.
func deltaTouch(g *depgraph.Graph, from, to []depgraph.FileChange) *touch {
	before, after := g.Candidate(from), g.Candidate(to)
	t := &touch{before: before, after: after, touched: map[string]struct{}{}, reads: map[string]struct{}{},
		reaches: map[string]struct{}{}}
	t.changed = before.ChangedNodes(to)
	reached, _, gaps := depgraph.Settle(t.changed, before, after)
	for _, n := range t.changed {
		if !depgraph.IsMembershipNode(n) {
			t.touched[n] = struct{}{}
		}
	}
	for _, n := range reached {
		t.reaches[n] = struct{}{}
	}
	t.gaps = gaps
	for _, c := range to {
		t.paths = append(t.paths, c.Path)
	}
	slices.Sort(t.paths)
	t.documents = documentObjects(t.changed)
	return t
}

// documentObjects are the files of the document nodes among nodes, by the identity of the object
// each holds, as depgraph.ObjectIdentity spells it.
func documentObjects(nodes []string) map[string][]string {
	out := map[string][]string{}
	for _, n := range nodes {
		if !strings.HasPrefix(n, string(depgraph.KindDocument)+":") {
			continue
		}
		if file, kind, ns, name, ok := objectIdentity(n); ok {
			id := kind + "|" + ns + "|" + name
			out[id] = append(out[id], file)
		}
	}
	return out
}

// writesDocumentOf is an object window writes that change changes a document of in window's folder:
// one of the same kind and name, in the same namespace, or in any when the document names none (the
// build, or the cluster, gives it one). The writer finds an object's document in its folder, so a
// change that adds one there, at a path of its own, turns the window's create into an edit of it,
// though the two touch no node in common.
func writesDocumentOf(change, window *touch) (string, bool) {
	if len(change.documents) == 0 || len(window.objects) == 0 {
		return "", false
	}
	for _, id := range window.objects {
		kind, rest, _ := strings.Cut(id, "|")
		_, name, _ := strings.Cut(rest, "|")
		for _, key := range []string{id, kind + "||" + name} {
			for _, file := range change.documents[key] {
				if pathWithin(file, window.folder) {
					return id, true
				}
			}
		}
	}
	return "", false
}

// folderTouch is the coarsest touch a GitTarget's write has short of everything: every file of its
// folder, every document in them, and its GitTarget, with what those reach. A resync rewrites the
// folder, and a write that cannot be planned may land anywhere in it: the write plan refuses one
// that escapes spec.path, and GitTargets never nest. reads adds what the folder's builds read
// outside it, which a resync renders through: a change there changes what the resync writes.
func folderTouch(view *treeView, md ResolvedTargetMetadata, rev viewRevision, why string, reads bool) *touch {
	g := view.graph
	base := sanitizePath(md.Path)
	t := &touch{
		revision: rev, before: g, coarse: why, folder: base,
		touched: map[string]struct{}{}, reads: map[string]struct{}{}, reaches: map[string]struct{}{},
	}
	t.changed = g.NodesUnder(base)
	reached, gaps := depgraph.Reach(t.changed, g)
	for _, n := range t.changed {
		if !depgraph.IsMembershipNode(n) {
			t.touched[n] = struct{}{}
		}
	}
	for _, n := range reached {
		t.reaches[n] = struct{}{}
	}
	t.gaps = gaps
	t.reads[targetNode(md)] = struct{}{}
	if reads {
		scope := g.ReadScope(targetName(md))
		t.gaps = append(t.gaps, scope.Unknown...)
		for _, f := range scope.Items {
			if pathWithin(f, base) {
				continue
			}
			for _, n := range g.NodesUnder(f) {
				if !depgraph.IsMembershipNode(n) {
					t.reads[n] = struct{}{}
				}
			}
		}
	}
	return t
}

// plannedChanges is what a commit of events changes, planned over view in memory as the commit
// plans it: the folder's missing bootstrap files, which the commit stages first, and the files
// the plan writes or removes over the tree that holds them. A plan that changes nothing changes no
// bootstrap file either: the commit takes them back. A suspended GitTarget changes nothing.
func (w *BranchWorker) plannedChanges(view *treeView, md ResolvedTargetMetadata, events []Event) (
	[]depgraph.FileChange, error,
) {
	changes, _, err := w.plannedEventChanges(view, md, events)
	return changes, err
}

// plannedEventChanges is plannedChanges, and says, by event and in order, whether that event changed
// the tree, as the commit's plan says it (planPendingWriteEvents).
func (w *BranchWorker) plannedEventChanges(view *treeView, md ResolvedTargetMetadata, events []Event) (
	[]depgraph.FileChange, []bool, error,
) {
	changedBy := make([]bool, len(events))
	if md.Suspend || len(events) == 0 {
		return nil, changedBy, nil
	}
	base := sanitizePath(md.Path)
	bootstrap, err := missingBootstrapChanges(view, base, md.BootstrapOptions)
	if err != nil {
		return nil, nil, err
	}
	planView := view
	if len(bootstrap) > 0 {
		planView = &treeView{
			graph: view.graph.Candidate(bootstrap), links: view.links, unheld: view.unheld, stores: view.stores,
		}
	}
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// The commit plans events resolved against the GitTarget, which carry its spec.ignoredFiles; so
	// does this plan, which must change what the commit changes.
	stamped := make([]Event, len(events))
	for i, e := range events {
		e.IgnoredFiles = md.IgnoredFiles
		stamped[i] = e
	}
	planned, err := w.planBatch(ctx, planView, base, stamped, md.Placement, md.Namespaces, md.PruneMode, nil)
	if err != nil {
		return nil, nil, err
	}
	changes := planned.batch.bufferChanges()
	if len(changes) == 0 {
		return nil, planned.changedBy, nil
	}
	return append(bootstrap, changes...), planned.changedBy, nil
}

// missingBootstrapChanges is the bootstrap files of the folder at base that the view does not hold,
// with the content the commit writes for them.
func missingBootstrapChanges(view *treeView, base string, options pathBootstrapOptions) (
	[]depgraph.FileChange, error,
) {
	if !options.Enabled {
		return nil, nil
	}
	entries, err := bootstrapTemplateFS.ReadDir(bootstrapTemplateDir)
	if err != nil {
		return nil, fmt.Errorf("read the bootstrap template: %w", err)
	}
	var out []depgraph.FileChange
	for _, entry := range entries {
		if shouldSkipBootstrapEntry(entry, options) {
			continue
		}
		p := cleanSlash(path.Join(base, entry.Name()))
		if _, held, _ := view.file(p); held {
			continue
		}
		content, err := readBootstrapTemplateContent(entry.Name(), options)
		if err != nil {
			return nil, err
		}
		out = append(out, depgraph.FileChange{Path: p, Content: content})
	}
	return out, nil
}

// targetName is a GitTarget's name in the graph, and targetNode its node.
func targetName(md ResolvedTargetMetadata) string { return md.Namespace + "/" + md.Name }

func targetNode(md ResolvedTargetMetadata) string {
	return string(depgraph.KindTarget) + ":" + targetName(md)
}

// eventNode stands for the identity of the object an event names, whether or not the tree holds it:
// two writes of one object depend on each other even when neither changes a file. The identifier
// names it for every operation, a delete that carries no object included; its version does not.
func eventNode(e Event) string {
	id := e.Identifier
	return fmt.Sprintf("event:%s/%s/%s/%s", id.Group, id.Resource, id.Namespace, id.Name)
}

// objectNodes are the graph nodes that stand for the object an event names, as the GitTarget at
// base deploys it: a document of a file under base, or an object a render target under base
// renders. A namespace on either side must agree; a document without one (a namespace-free base)
// matches.
func objectNodes(g *depgraph.Graph, base string, e Event) []string {
	if e.Object == nil {
		return nil
	}
	kind, ns, name := qualifiedKind(e.Object.GetAPIVersion(), e.Object.GetKind()), e.Object.GetNamespace(),
		e.Object.GetName()
	var out []string
	seen := map[string]struct{}{}
	for _, id := range append(g.ObjectsNamed(e.Object.GetKind(), name), g.TargetBuildObjects(base)...) {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		scope, nk, nns, nname, ok := objectIdentity(id)
		if ok && nk == kind && nname == name && (nns == "" || nns == ns) && pathWithin(scope, base) {
			out = append(out, id)
		}
	}
	return out
}

// objectIdentity reads the scope (build directory or file), kind, namespace and name off a rendered
// node ID ("rendered:<dir>|<kind>|<namespace>|<name>") or a document node ID
// ("doc:<file>#<kind>/<name>", or "doc:<file>#<kind>/<namespace>/<name>").
func objectIdentity(id string) (string, string, string, string, bool) {
	if key, ok := strings.CutPrefix(id, string(depgraph.KindRendered)+":"); ok {
		scope, rest, _ := strings.Cut(key, "|")
		kind, rest, _ := strings.Cut(rest, "|")
		ns, name, found := strings.Cut(rest, "|")
		return scope, kind, ns, name, found && !strings.Contains(name, "|")
	}
	key, ok := strings.CutPrefix(id, string(depgraph.KindDocument)+":")
	if !ok {
		return "", "", "", "", false
	}
	file, rest, _ := strings.Cut(key, "#")
	kind, rest, found := strings.Cut(rest, "/")
	if !found {
		return "", "", "", "", false
	}
	ns, name, namespaced := strings.Cut(rest, "/")
	if !namespaced {
		return file, kind, "", rest, true
	}
	return file, kind, ns, name, !strings.Contains(name, "/")
}

// qualifiedKind is the kind as the graph keys it: "Deployment.apps", or "ConfigMap" for core.
func qualifiedKind(apiVersion, kind string) string {
	if group, _, ok := strings.Cut(apiVersion, "/"); ok {
		return kind + "." + group
	}
	return kind
}
