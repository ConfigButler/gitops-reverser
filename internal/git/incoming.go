// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
)

// Commits arriving from the remote (docs/spec/dependency-graph-on-the-write-path.md, step 5). A commit
// this worker did not push is applied by the appliers whose deployers it reaches, and an apply writes
// everything its applier applies: the open windows whose edits it would overwrite must close, so
// their edits are published first, and the appliers it does not reach have nothing to apply.
//
// The worker inspects a move of the remote without resetting its checkout: the delta is the diff
// between the tip it observed before the move and the one after, which keeps its own unpushed
// commits out of it, and the graph of the checkout says what that delta reaches. Moves observed one
// after another are one delta. A move that cannot be inspected (the fetch fails, a side of it is
// absent, the delta reaches a gap) affects every applier and closes every window, as before step 5.

// incomingMove is one stretch of the remote's history this worker did not push: from the commit it
// observed before the stretch to the last commit it observed in it.
type incomingMove struct {
	from, to string
}

// maxIncomingMoves bounds the moves the inbox keeps between two inspections. More than that, which
// takes a remote moving by others and by this worker in turn, is inspected as one unknown move.
const maxIncomingMoves = 16

// fetchReasonInspection is the fetch that reads a push a Git host reported while the branch is busy,
// without resetting the checkout: the worker inspects what the push changed.
const fetchReasonInspection = "inspection"

// Decision names of what a push does to an open window.
const (
	decisionPushClosesWindow = "PushClosesWindow"
	decisionPushSparesWindow = "PushSparesWindow"
)

// applyScope is what one applier's apply overwrites, as far as the worker knows it.
type applyScope struct {
	// name names the applier for a log line.
	name string
	// all says why its scope is not known: it then overwrites everything.
	all   string
	scope depgraph.ApplyScope
}

// meets names what of a window's touch the apply overwrites: a document or rendered object the
// window changes that becomes what the applier applies, or an object the window writes that the
// applier applies. What the window's change reaches past them does not count: the apply overwrites
// live objects, and the window's live edits are of the objects it writes. That its commit changes
// what another object renders to is a dependence on the push, which closes asks separately.
func (s applyScope) meets(t *touch) (string, bool) {
	switch {
	case s.all != "":
		return s.all, true
	case t == nil || t.everything:
		return "what the window touches is not known", true
	}
	if n := s.scope.Holds(t.touched); n != "" {
		return n, true
	}
	for _, id := range t.objects {
		if a := s.scope.Overwrites(id); a != "" {
			return a, true
		}
	}
	return "", false
}

// inspection is what the worker found out about the moves of the remote it observed: the touch of
// each, the appliers of the branch it affects, each with its apply scope, and the unheld appliers,
// which every move affects.
type inspection struct {
	key string
	// coarse says why the moves could not be inspected: every applier is affected, every window
	// closes.
	coarse string
	// touches are the moves' touches over the checkout's view.
	touches []*touch
	// held are the affected appliers claims hold, by claim; judged is every claim judged, affected
	// or not. A claim not judged, listed after the inspection, counts as affected.
	held   map[ApplierClaimRef]applyScope
	judged map[ApplierClaimRef]bool
	// unheld are the scopes of the appliers no claim holds.
	unheld []applyScope
}

func coarseInspection(why string) *inspection { return &inspection{coarse: why} }

// affects reports whether the moves affect the applier a claim holds.
func (in *inspection) affects(ref ApplierClaimRef) bool {
	if in.coarse != "" || !in.judged[ref] {
		return true
	}
	_, ok := in.held[ref]
	return ok
}

// closes says why a window with touch t must close for the moves, or false when they leave it open:
// an affected applier's apply overwrites what it touches, or a move reaches what it touches or reads.
func (in *inspection) closes(t *touch) (string, bool) {
	if in.coarse != "" {
		return in.coarse, true
	}
	refs := make([]ApplierClaimRef, 0, len(in.held))
	for ref := range in.held {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].String() < refs[j].String() })
	scopes := make([]applyScope, 0, len(refs)+len(in.unheld))
	for _, ref := range refs {
		scopes = append(scopes, in.held[ref])
	}
	for _, s := range append(scopes, in.unheld...) {
		if what, ok := s.meets(t); ok {
			return fmt.Sprintf("the push affects %s, whose apply overwrites %s", s.name, what), true
		}
	}
	for _, move := range in.touches {
		if dep, ok := dependenceOf(move, t); ok {
			return "the push reaches what the window touches: " + dep.why, true
		}
	}
	return "", false
}

// affectedNames lists the appliers the inspection affects, for a log line.
func (in *inspection) affectedNames() []string {
	if in.coarse != "" {
		return []string{"every applier"}
	}
	var out []string
	for _, s := range in.held {
		out = append(out, s.name)
	}
	for _, s := range in.unheld {
		out = append(out, s.name)
	}
	sort.Strings(out)
	return out
}

// movesKey names a list of moves, for the inspection kept of it.
func movesKey(moves []incomingMove) string {
	parts := make([]string, len(moves))
	for i, m := range moves {
		parts[i] = m.from + ".." + m.to
	}
	return strings.Join(parts, ",")
}

// inspect is the inspection of moves, made once per list of moves: a push hint and the reasons taken
// after it in the same wake ask about the same moves.
func (l *branchWorkerEventLoop) inspect(moves []incomingMove) *inspection {
	key := movesKey(moves)
	if l.inspected != nil && l.inspected.key == key {
		return l.inspected
	}
	in := l.w.inspectMoves(moves)
	in.key = key
	l.inspected = in
	if in.coarse != "" {
		l.w.Log.Info("A move of the remote could not be inspected; it affects every applier and every window",
			"branch", l.w.Branch, "moves", key, "why", in.coarse)
	} else {
		l.w.Log.Info("Inspected a move of the remote", "branch", l.w.Branch, "moves", key,
			"affected", in.affectedNames())
	}
	return in
}

// inspectMoves inspects moves of the remote over the checkout's view.
func (w *BranchWorker) inspectMoves(moves []incomingMove) *inspection {
	if len(moves) == 0 {
		return coarseInspection("no move of the remote was observed to inspect")
	}
	for _, m := range moves {
		switch {
		case m == incomingMove{}:
			return coarseInspection("the remote moved more often than the worker keeps moves between two looks")
		case m.from == "" || m.to == "":
			return coarseInspection("the remote did not carry the branch on one side of a move")
		}
	}
	targets, err := w.appliersOnBranch(w.ctx)
	if err != nil {
		return coarseInspection("the appliers on the branch cannot be listed: " + err.Error())
	}
	view, err := w.currentView()
	if err != nil {
		return coarseInspection("the checkout cannot be read: " + err.Error())
	}
	deltas := make([]incomingDelta, 0, len(moves))
	for _, m := range moves {
		changes, err := w.incomingChanges(m.from, m.to)
		if err != nil {
			return coarseInspection(fmt.Sprintf("the move %s..%s cannot be read: %v", short(m.from), short(m.to), err))
		}
		deltas = append(deltas, changes)
	}
	return inspectDeltas(view, deltas, w.claimedAppliers(targets), w.unheldAppliers())
}

// claimedAppliers is, by claim, the applier each claim on the branch names, when the claim observed it
// applying this repository and branch, and nil otherwise. One the claim does not hold is unheld: it
// applies every revision on its own.
func (w *BranchWorker) claimedAppliers(targets []branchTarget) map[ApplierClaimRef]*depgraph.Applier {
	held := map[ApplierClaimRef]*depgraph.Applier{}
	for _, target := range targets {
		ref := target.applier.ApplierClaim
		if _, seen := held[ref]; seen {
			continue
		}
		held[ref] = nil
		if applier, observed := w.observedApplierOf(ref); observed {
			held[ref] = &applier
		}
	}
	return held
}

// unheldAppliers is the appliers of the branch's repository no claim holds, as the view was built
// with them.
func (w *BranchWorker) unheldAppliers() []depgraph.Applier {
	var unheld []depgraph.Applier
	for _, a := range w.appliers {
		if !a.Held {
			unheld = append(unheld, a)
		}
	}
	return unheld
}

// namedByAClaim reports whether a is the applier one of the claims in held names: one its claim no
// longer holds is unheld in the graph, and judged once, by its claim.
func namedByAClaim(held map[ApplierClaimRef]*depgraph.Applier, a depgraph.Applier) bool {
	for _, h := range held {
		if h != nil && *h == a {
			return true
		}
	}
	return false
}

// incomingDelta is what one move of the remote changes: each changed path as the tree before the
// move holds it (from) and as the tree after it holds it (to).
type incomingDelta struct {
	from, to []depgraph.FileChange
}

// inspectDeltas inspects the deltas of the remote's moves over the view of the checkout: what each
// reaches, and which appliers each affects. The checkout may hold either side of a move: before it,
// when the push was fetched without a reset, or after it, once a reset or a replay put the checkout
// on the new tip (deltaTouch). held is the appliers the claims on the branch name, by claim, nil for
// one the claim has not observed applying this repository and branch; unheld is the appliers no
// claim holds, which the view's graph was built with. A delta that reaches a gap makes the
// inspection coarse.
func inspectDeltas(view *treeView, deltas []incomingDelta, held map[ApplierClaimRef]*depgraph.Applier,
	unheld []depgraph.Applier,
) *inspection {
	in := &inspection{held: map[ApplierClaimRef]applyScope{}, judged: map[ApplierClaimRef]bool{}}
	answers := make([]map[depgraph.Applier]depgraph.IncomingApplier, 0, len(deltas))
	for _, delta := range deltas {
		t := deltaTouch(view.graph, delta.from, delta.to)
		if len(t.gaps) > 0 {
			return coarseInspection(fmt.Sprintf("the graph cannot say what the move reaches past %s: %s",
				t.gaps[0].Node, t.gaps[0].Reason))
		}
		in.touches = append(in.touches, t)
		byApplier := map[depgraph.Applier]depgraph.IncomingApplier{}
		for _, r := range depgraph.Incoming(sortedKeys(t.reaches), t.before, t.after) {
			byApplier[r.Applier] = r
		}
		answers = append(answers, byApplier)
	}
	for ref, applier := range held {
		in.judged[ref] = true
		if applier == nil {
			in.held[ref] = applyScope{name: ref.String(), all: "its applier claim has not observed the applier " +
				"applying this repository and branch"}
			continue
		}
		if s, affected := scopeOf(ref.String(), *applier, answers); affected {
			in.held[ref] = s
		}
	}
	for _, a := range unheld {
		if namedByAClaim(held, a) {
			continue // judged with its claim, above
		}
		if s, affected := scopeOf(a.Key(), a, answers); affected {
			in.unheld = append(in.unheld, s)
		}
	}
	return in
}

// scopeOf is what the moves' answers say of one applier: whether any move affects it, and what its
// apply then overwrites. An applier the answers do not name is not known to the graph: its scope is
// everything.
func scopeOf(name string, a depgraph.Applier, answers []map[depgraph.Applier]depgraph.IncomingApplier) (
	applyScope, bool,
) {
	s := applyScope{name: name, scope: depgraph.ApplyScope{Objects: map[string]string{}, Nodes: map[string]struct{}{}}}
	affected := false
	for _, answer := range answers {
		r, found := answer[a]
		switch {
		case !found:
			return applyScope{name: name, all: "the graph was not built with it"}, true
		case len(r.Unknown) > 0:
			return applyScope{name: name, all: r.Why}, true
		case r.Affected:
			affected = true
			mergeScope(s.scope, r.Scope)
		}
	}
	return s, affected
}

// observedApplierOf is the applier the claim ref names holds, when the claim observed it applying
// this worker's repository and branch.
func (w *BranchWorker) observedApplierOf(ref ApplierClaimRef) (depgraph.Applier, bool) {
	return w.observedApplier(w.claimNamed(ref))
}

// claimNamed is the applier claim ref names, nil when it cannot be read.
func (w *BranchWorker) claimNamed(ref ApplierClaimRef) configv1alpha3.ApplierClaim {
	claim := configv1alpha3.NewApplierClaim(ref.Kind)
	if claim == nil || w.Client == nil {
		return nil
	}
	if err := w.Client.Get(w.ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, claim); err != nil {
		return nil
	}
	return claim
}

// flushScopeOf is what the apply a flush sends to one applier overwrites: what it applies in the
// checkout's view, and what it applies in each commit it may have applied last (lastApplies). A
// pruning apply deletes what the applier applied last and the new revision no longer holds, which is
// what that commit holds, whichever commits came between. A commit not known, or one the checkout
// cannot read, leaves the scope unknown: everything. So does an applier its claim does not hold: it
// applies on its own. So does one whose applies did not all succeed since the last that did, as this
// worker saw them (unsettled) or its claim reads them (claimAttemptedRevision): what they left
// applied is not known. Nor is it for an applier the repository does not declare whose object changed
// since its last apply (ChangedSinceApplied): no commit holds the object it applied with.
func (w *BranchWorker) flushScopeOf(ref ApplierClaimRef, applied, unsettled string, view *treeView) applyScope {
	claim := w.claimNamed(ref)
	applier, observed := w.observedApplier(claim)
	if !observed {
		return unobservedScope(ref)
	}
	if why := appliesOnItsOwn(claim); why != "" {
		return applyScope{name: ref.String(), all: why}
	}
	if !claimPrunes(claim) {
		// It deletes nothing, so what it applied before is not in the way of its next apply.
		return scopeOverGraphs(ref.String(), applier, view.graph)
	}
	if unsettled != "" {
		return applyScope{name: ref.String(), all: unsettled}
	}
	if why := claimUnsettled(claim, applied); why != "" {
		return applyScope{name: ref.String(), all: why}
	}
	graphs := []*depgraph.Graph{view.graph}
	for _, revision := range lastApplies(applied, claimAppliedRevision(claim)) {
		before, why := w.appliedGraph(view, revision)
		if why != "" {
			return applyScope{name: ref.String(), all: why}
		}
		graphs = append(graphs, before)
	}
	if w.observed.ChangedSinceApplied(claim) && slices.ContainsFunc(graphs, func(g *depgraph.Graph) bool {
		return g != nil && g.Bind(applier).ReadFromCluster
	}) {
		return applyScope{name: ref.String(), all: "its applier, which the repository does not declare, changed in " +
			"its cluster since its last apply, and what that apply left is not known"}
	}
	return scopeOverGraphs(ref.String(), applier, graphs...)
}

// claimConditionInControl is an applier claim's InControl condition, which its reconciler sets
// (applier.ApplierClaimConditionInControl; the applier package imports this one).
const claimConditionInControl = "InControl"

// lastApplies is every commit an applier may have applied last, each once: the one this worker saw
// its last successful apply report, and the one its claim last read from the applier's own status.
// The two can differ either way: the claim reads on its own schedule, and an applier can apply a
// revision this worker did not ask for, such as an Argo CD sync started by hand. A list holding none
// is [""], a commit not known.
func lastApplies(applied, observed string) []string {
	var out []string
	for _, revision := range []string{applied, observed} {
		commit := revisionCommit(revision)
		if commit == "" || slices.ContainsFunc(out, func(r string) bool { return revisionNamesCommit(r, commit) }) {
			continue
		}
		out = append(out, revision)
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// appliesOnItsOwn says why the applier a claim holds may apply without being asked: the claim reports
// it does not hold it (InControl not True). Empty while it holds it, or reports nothing.
func appliesOnItsOwn(claim configv1alpha3.ApplierClaim) string {
	cond := meta.FindStatusCondition(*claim.StatusConditions(), claimConditionInControl)
	if cond == nil || cond.Status == metav1.ConditionTrue {
		return ""
	}
	return fmt.Sprintf("its applier claim does not hold the applier (InControl %s, %s), which applies on its own",
		cond.Status, cond.Reason)
}

// claimAppliedRevision is the revision a claim last read its applier as having applied, "" when it
// read none.
func claimAppliedRevision(claim configv1alpha3.ApplierClaim) string {
	switch c := claim.(type) {
	case *configv1alpha3.FluxClaim:
		if c.Status.Source != nil {
			return c.Status.Source.AppliedRevision
		}
	case *configv1alpha3.ArgoCDClaim:
		if c.Status.Source != nil {
			return c.Status.Source.AppliedRevision
		}
	case *configv1alpha3.FolderApplyClaim:
		if c.Status.Source != nil {
			return c.Status.Source.AppliedRevision
		}
	}
	return ""
}

// claimPrunes reports whether an apply of the applier a claim holds may delete what left its folder: not for
// a FolderApplier that answered that it does not prune. Any other is taken to prune.
func claimPrunes(claim configv1alpha3.ApplierClaim) bool {
	folderApply, ok := claim.(*configv1alpha3.FolderApplyClaim)
	return !ok || folderApply.Status.Source == nil || folderApply.Status.Source.Prune
}

// claimUnsettled says why what the applier a claim holds left applied is not known, as the claim
// reads it: its last operation has not succeeded (claimAttemptedRevision), and may have applied part
// of a revision, besides what its earlier operations left. Empty when the claim reads none, or one
// of the commit this worker saw the applier apply (applied) since: an apply of the same commit that
// did not succeed leaves nothing that commit does not hold, and the claim, which reads on its own
// schedule, may not have read that success yet.
func claimUnsettled(claim configv1alpha3.ApplierClaim, applied string) string {
	attempted := claimAttemptedRevision(claim)
	if attempted == "" || revisionNamesCommit(applied, revisionCommit(attempted)) {
		return ""
	}
	return fmt.Sprintf("its applier claim reads an apply of %s that has not succeeded, which may have applied "+
		"part of it, and what earlier applies left applied is not known", short(revisionCommit(attempted)))
}

// claimAttemptedRevision is the revision of the operation a claim last read its applier running, or
// ending without success, "" when it read none.
func claimAttemptedRevision(claim configv1alpha3.ApplierClaim) string {
	switch c := claim.(type) {
	case *configv1alpha3.FluxClaim:
		if c.Status.Source != nil {
			return c.Status.Source.AttemptedRevision
		}
	case *configv1alpha3.ArgoCDClaim:
		if c.Status.Source != nil {
			return c.Status.Source.AttemptedRevision
		}
	case *configv1alpha3.FolderApplyClaim:
		if c.Status.Source != nil {
			return c.Status.Source.AttemptedRevision
		}
	}
	return ""
}

// scopeInputs is what the scope of an apply to the applier of ref is read from besides the checkout
// (flushScopeOf): what this worker saw it apply, and what its claim reads of it. A flush looks again
// at the windows it left open when these change (recheckSpared).
func (w *BranchWorker) scopeInputs(ref ApplierClaimRef, applied, unsettled string) string {
	claim := w.claimNamed(ref)
	if claim == nil {
		return strings.Join([]string{applied, unsettled, "no claim"}, "\x00")
	}
	url, branch, known := claim.SourceBinding()
	control := ""
	if cond := meta.FindStatusCondition(*claim.StatusConditions(), claimConditionInControl); cond != nil {
		control = string(cond.Status) + "/" + cond.Reason
	}
	declaration, declaredPath, _ := w.observed.Of(claim)
	return strings.Join([]string{
		applied,
		unsettled,
		url,
		branch,
		strconv.FormatBool(known),
		appliedPath(claim),
		declaredPath,
		declaration,
		strconv.FormatBool(claimPrunes(claim)),
		strconv.FormatBool(
			w.observed.ChangedSinceApplied(claim),
		),
		claimAppliedRevision(claim),
		claimAttemptedRevision(claim),
		control,
		strconv.FormatBool(claim.GetDeletionTimestamp().IsZero()),
	}, "\x00")
}

// unobservedScope is the scope of an applier its claim has not observed: everything.
func unobservedScope(ref ApplierClaimRef) applyScope {
	return applyScope{name: ref.String(), all: "its applier claim has not observed the applier applying this " +
		"repository and branch"}
}

// scopeOverGraphs is what applier applies in any of graphs, a nil one skipped: everything when one of
// them cannot bind it.
func scopeOverGraphs(name string, applier depgraph.Applier, graphs ...*depgraph.Graph) applyScope {
	s := applyScope{name: name, scope: depgraph.ApplyScope{Objects: map[string]string{}, Nodes: map[string]struct{}{}}}
	for _, g := range graphs {
		if g == nil {
			continue
		}
		b := g.Bind(applier)
		if !b.Complete() {
			return applyScope{name: name, all: b.Unknown[0].Reason}
		}
		mergeScope(s.scope, g.ApplyScope(b))
	}
	return s
}

// appliedGraph is the graph of the commit an applier's revision names, as a candidate of the
// checkout's view: the view with every path that differs between that commit and the checkout's
// HEAD as the commit holds it. Nil when it is HEAD, or holds HEAD's tree; why says why it cannot be
// read.
func (w *BranchWorker) appliedGraph(view *treeView, revision string) (*depgraph.Graph, string) {
	commit := revisionCommit(revision)
	if commit == "" {
		return nil, "the commit it applied last is not known, and its apply prunes what that commit holds"
	}
	delta, err := w.changesToHead(commit)
	if err != nil {
		return nil, fmt.Sprintf("the commit it applied last, %s, cannot be read: %v", short(commit), err)
	}
	if len(delta.from) == 0 {
		return nil, ""
	}
	return view.graph.Candidate(delta.from), ""
}

// changesToHead is what differs between a commit and the checkout's HEAD, as incomingChanges reads a
// move from the commit to HEAD.
func (w *BranchWorker) changesToHead(commit string) (incomingDelta, error) {
	w.repoMu.Lock()
	defer w.repoMu.Unlock()
	repo, err := gogit.PlainOpen(w.repoPath())
	if err != nil {
		return incomingDelta{}, err
	}
	head, err := repo.Head()
	if err != nil {
		return incomingDelta{}, fmt.Errorf("read HEAD: %w", err)
	}
	if head.Hash().String() == commit {
		return incomingDelta{}, nil
	}
	return incomingChangesIn(repo, commit, head.Hash().String())
}

// mergeScope adds src's objects and nodes to dst.
func mergeScope(dst, src depgraph.ApplyScope) {
	for id, n := range src.Objects {
		dst.Objects[id] = n
	}
	for n := range src.Nodes {
		dst.Nodes[n] = struct{}{}
	}
}

// incomingChanges is what the remote's move from one commit to another changes, both sides of every
// changed path as file changes the graph reads by blob. A link or a path the graph cannot hold on
// either side fails it: the graph does not model them.
func (w *BranchWorker) incomingChanges(from, to string) (incomingDelta, error) {
	w.repoMu.Lock()
	defer w.repoMu.Unlock()
	repo, err := gogit.PlainOpen(w.repoPath())
	if err != nil {
		return incomingDelta{}, err
	}
	return incomingChangesIn(repo, from, to)
}

// incomingChangesIn is incomingChanges over an open repository.
func incomingChangesIn(repo *gogit.Repository, from, to string) (incomingDelta, error) {
	before, err := commitTree(repo, from)
	if err != nil {
		return incomingDelta{}, err
	}
	after, err := commitTree(repo, to)
	if err != nil {
		return incomingDelta{}, err
	}
	diff, err := object.DiffTree(before, after)
	if err != nil {
		return incomingDelta{}, fmt.Errorf("diff the trees: %w", err)
	}
	var out incomingDelta
	side := func(e object.ChangeEntry, p string) depgraph.FileChange {
		if e.Name != p {
			return depgraph.FileChange{Path: p, Removed: true}
		}
		return depgraph.FileChange{Path: p, Blob: e.TreeEntry.Hash.String()}
	}
	for _, c := range diff {
		if err := heldByTheGraph(c); err != nil {
			return incomingDelta{}, err
		}
		for _, p := range distinctNames(c.From.Name, c.To.Name) {
			out.from = append(out.from, side(c.From, p))
			out.to = append(out.to, side(c.To, p))
		}
	}
	return out, nil
}

// heldByTheGraph refuses a change of a link, or of a path the graph cannot hold, on either side.
func heldByTheGraph(c *object.Change) error {
	for _, e := range []object.ChangeEntry{c.From, c.To} {
		switch {
		case e.Name == "":
		case e.TreeEntry.Mode != filemode.Regular && e.TreeEntry.Mode != filemode.Executable:
			return fmt.Errorf("the move changes %s, which is not a regular file", e.Name)
		case strings.Contains(e.Name, `\`):
			return fmt.Errorf("the move changes %s, a path the graph cannot hold", e.Name)
		}
	}
	return nil
}

// distinctNames is the non-empty names among a and b, once each.
func distinctNames(a, b string) []string {
	switch {
	case a == "":
		return []string{b}
	case b == "" || a == b:
		return []string{a}
	default:
		return []string{a, b}
	}
}

// commitTree is the tree of a commit the repository holds.
func commitTree(repo *gogit.Repository, commit string) (*object.Tree, error) {
	c, err := repo.CommitObject(plumbing.NewHash(commit))
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", short(commit), err)
	}
	return c.Tree()
}

// shortCommit is how much of a commit's hash a log line names.
const shortCommit = 12

// short is a commit for a log line.
func short(commit string) string {
	if len(commit) > shortCommit {
		return commit[:shortCommit]
	}
	return commit
}

// fetchPushNotice fetches the remote's objects for a push a Git host reported while the branch is
// busy, without resetting the checkout or its local commits, and records where the branch is: a move
// the worker did not push is then pending, for the wake to inspect (closeWindowForPushHint,
// takeReasons). The publication goes on as before: its push, rejected, replays onto the move. The
// checkout lags the remote meanwhile (checkoutLags), which the refresher reads.
func (l *branchWorkerEventLoop) fetchPushNotice(provider *configv1alpha3.GitProvider) {
	w := l.w
	l.pushHinted = true
	hash, err := w.fetchWithoutReset(provider)
	switch {
	case err != nil:
		l.hintFailed = "the push could not be fetched: " + err.Error()
		w.Log.Info("A Git host reported a push; it could not be fetched", "branch", w.Branch, "error", err.Error())
		return
	case hash.IsZero():
		l.hintFailed = "the remote no longer carries the branch"
		return
	case w.inbox.tipIs(hash.String()):
		// The push is one already observed, this worker's own reported late: nothing moved.
		l.pushHinted = false
		return
	}
	w.recordRemoteObservation(hash.String(), ObservedByFetch)
	w.checkoutLags.Store(true)
	if len(l.followed) > 0 {
		// What an edit changes is put on the document of the tip: one that is no change to an older tree can be one there.
		l.commitAgain()
	}
}

// fetchWithoutReset fetches the write branch's objects and returns where the remote has it, zero when
// it does not carry it.
func (w *BranchWorker) fetchWithoutReset(provider *configv1alpha3.GitProvider) (plumbing.Hash, error) {
	auth, err := getAuthFromSecret(w.ctx, w.Client, provider, w.sshHostKeys, w.credentialPolicy)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("get auth: %w", err)
	}
	w.repoMu.Lock()
	defer w.repoMu.Unlock()
	repo, err := gogit.PlainOpen(w.repoPath())
	if errors.Is(err, gogit.ErrRepositoryNotExists) {
		return plumbing.ZeroHash, errors.New("there is no checkout yet")
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	w.recordFetch(fetchReasonInspection)
	return fetchRemoteBranchHashFn(w.ctx, repo, plumbing.NewBranchReferenceName(w.Branch), auth)
}

// closeWindowsForIncoming closes, oldest first, the open windows the moves the inspection is about
// must not stay open beside: those whose edits an affected applier's apply overwrites, and those whose
// touch a move reaches. A window a CommitRequest holds is left to its save. Every window is planned
// against the current revision first; while the worker holds one window at a time, the plans are not
// trusted, and every window closes.
func (l *branchWorkerEventLoop) closeWindowsForIncoming(in *inspection) {
	var open []*openWindow
	for _, window := range l.windows.all() {
		if window.pendingCR == nil {
			open = append(open, window)
		}
	}
	if in.coarse == "" && l.singleWindow {
		in = coarseInspection("the worker holds one commit window at a time, and does not trust their plans")
	}
	if in.coarse == "" {
		l.replanWindows(open)
	}
	for _, window := range open {
		why, closes := in.closes(window.touch)
		if !closes {
			l.w.Log.Info("A Git host reported a push; it leaves the commit window open",
				"window", window.seq, "branch", l.w.Branch, "touch", window.touch.String(),
				"decision", decisionPushSparesWindow)
			continue
		}
		l.w.Log.Info("A Git host reported a push; closing the commit window to publish it before the push is applied",
			"window", window.seq, "branch", l.w.Branch, "why", why, "decision", decisionPushClosesWindow)
		l.finalizeWindow(window, windowFinalizeReasonForeignCommit)
	}
}
