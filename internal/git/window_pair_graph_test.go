// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Which pairs of open windows need a replan, decided by the dependency graph and held to the
// replanning reference (docs/future/spike-2-0-dependency-graph.md, "Window selection and the window
// model"). This is the decision window admission is to take from the graph (step 3 of
// docs/future/dependency-graph-in-production.md).
//
// The reference (window_pair_test.go) replans each window over the tree the other leaves
// and calls a pair independent when each commits the same change in both orders and both orders
// deploy what the queue order deploys. The graph check decides, from the base tree's dependency
// graph and each window's plan alone, whether that replan is needed at all:
//
//   - what a window touches: the documents (or, failing that, the files) its plan changes, the
//     objects its events name as the base tree deploys them, and the identities of those events;
//   - what a window reaches: what it touches plus everything the graph says a change to its changed
//     nodes can affect.
//
// The check is needed when either window reaches what the other touches. The safety property is the
// one the proposal names: the graph never skips a pair the reference calls dependent. The cost of
// a wrong "check" is only the replan the reference would have done anyway.

// graphTouch is what one window (or an incoming commit) touches and reaches in the base graph,
// and the gaps its reach runs into: where the graph has no complete answer.
type graphTouch struct {
	changed, touched, reaches map[string]struct{}
	gaps                      []depgraph.Gap
}

// touchOf reads one window's plan alone (base -> after) against the base tree's graph and the
// graph of the tree the plan leaves: a structure change can create a dependency only the later
// revision holds, and an object the plan re-renders unchanged is settled, so the window does not
// reach through it (depgraph.Settle).
func touchOf(g *depgraph.Graph, opts depgraph.Options, base, after plannedTree, target *pairTarget,
	events []Event,
) graphTouch {
	out := graphTouch{
		changed: map[string]struct{}{},
		touched: map[string]struct{}{},
		reaches: map[string]struct{}{},
	}
	changed := g.ChangedNodes(depgraph.Diff(treeFiles(base), treeFiles(after)))
	for _, n := range changed {
		out.changed[n] = struct{}{}
		// "Everything under a directory" is an address for a consumer that may read any file there
		// (an Argo CD plugin), not something a write touches: every change names file:./**.
		if !strings.HasSuffix(n, "/**") {
			out.touched[n] = struct{}{}
		}
	}
	reached, _, gaps := depgraph.Settle(changed, g, depgraph.New(treeFiles(after), opts))
	for _, n := range reached {
		out.reaches[n] = struct{}{}
	}
	out.gaps = gaps
	if target != nil {
		// A window depends on how its target reads its folder: a commit adding a .gittargetignore
		// or a file there reaches the target node.
		out.touched["target:"+target.path] = struct{}{}
	}
	for _, e := range events {
		// The intent's identity stays touched even when the plan alone changes nothing: an empty
		// candidate keeps its dependencies (the #505 lost-intent case).
		id := fmt.Sprintf("event:%s/%s/%s", e.Object.GetKind(), e.Object.GetNamespace(), e.Object.GetName())
		out.touched[id] = struct{}{}
		out.reaches[id] = struct{}{}
		if target == nil {
			continue
		}
		for _, n := range objectNodes(g, target.path, e) {
			out.touched[n] = struct{}{}
			out.reaches[n] = struct{}{}
		}
	}
	return out
}

// objectNodes are the graph nodes that stand for the object an event names, as the GitTarget at
// path deploys it: a rendered object of a build under path, or a document of a file under path.
// A namespace on either side must agree; a document without one (a namespace-free base) matches.
func objectNodes(g *depgraph.Graph, targetPath string, e Event) []string {
	kind, ns, name := qualifiedKind(e.Object.GetAPIVersion(), e.Object.GetKind()), e.Object.GetNamespace(),
		e.Object.GetName()
	var out []string
	for id, k := range g.Nodes() {
		scope, nk, nns, nname, ok := objectIdentity(id, k)
		if ok && nk == kind && nname == name && (nns == "" || nns == ns) && pathWithin(scope, targetPath) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// objectIdentity reads the scope (build directory or file), kind, namespace and name off a
// rendered or document node ID.
func objectIdentity(id string, k depgraph.NodeKind) (string, string, string, string, bool) {
	if k == depgraph.KindRendered {
		parts := strings.Split(strings.TrimPrefix(id, "rendered:"), "|")
		if len(parts) != 4 {
			return "", "", "", "", false
		}
		return parts[0], parts[1], parts[2], parts[3], true
	}
	if k != depgraph.KindDocument {
		return "", "", "", "", false
	}
	file, rest, _ := strings.Cut(strings.TrimPrefix(id, "doc:"), "#")
	parts := strings.Split(rest, "/")
	if len(parts) == 2 {
		return file, parts[0], "", parts[1], true
	}
	if len(parts) == 3 {
		return file, parts[0], parts[1], parts[2], true
	}
	return "", "", "", "", false
}

// qualifiedKind is the kind as the graph keys it: "Deployment.apps", or "ConfigMap" for core.
func qualifiedKind(apiVersion, kind string) string {
	if group, _, ok := strings.Cut(apiVersion, "/"); ok {
		return kind + "." + group
	}
	return kind
}

// graphCheckNeeded reports whether either side reaches what the other touches, and where. A side
// whose reach runs into a gap is always checked: the graph cannot prove what it leaves alone.
func graphCheckNeeded(a, b graphTouch) (bool, []string) {
	var why []string
	for _, gap := range append(append([]depgraph.Gap(nil), a.gaps...), b.gaps...) {
		why = append(why, "gap: "+gap.Reason)
	}
	for n := range a.reaches {
		if _, ok := b.touched[n]; ok {
			why = append(why, n)
		}
	}
	for n := range b.reaches {
		if _, ok := a.touched[n]; ok {
			why = append(why, n)
		}
	}
	slices.Sort(why)
	return len(why) > 0, slices.Compact(why)
}

func treeFiles(tree plannedTree) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(tree))
	for _, p := range slices.Sorted(maps.Keys(tree)) {
		out = append(out, manifestedit.FileContent{Path: p, Content: tree[p]})
	}
	return out
}

// graphPair is the graph check for two windows over base, with the time it took (the graph build
// and both traversals; each window's plan alone is what a window keeps cached anyway).
func (h pairHarness) graphPair(base plannedTree, a, b pairWindow) (bool, []string, time.Duration) {
	h.t.Helper()
	candA, err := h.plan(base, a.target, a.events)
	require.NoError(h.t, err)
	candB, err := h.plan(base, b.target, b.events)
	require.NoError(h.t, err)
	start := time.Now()
	opts := graphOptions(h.targets)
	g := depgraph.New(treeFiles(base), opts)
	need, why := graphCheckNeeded(
		touchOf(g, opts, base, candA.tree, &a.target, a.events),
		touchOf(g, opts, base, candB.tree, &b.target, b.events))
	return need, why, time.Since(start)
}

// graphIncoming is the graph check for an incoming commit (before -> after) and one window.
func (h pairHarness) graphIncoming(before, after plannedTree, w pairWindow) (bool, []string) {
	h.t.Helper()
	cand, err := h.plan(before, w.target, w.events)
	require.NoError(h.t, err)
	opts := graphOptions(h.targets)
	g := depgraph.New(treeFiles(before), opts)
	return graphCheckNeeded(touchOf(g, opts, before, after, nil, nil),
		touchOf(g, opts, before, cand.tree, &w.target, w.events))
}

// selectionCase is one pair of windows, with the graph's expected selection when it is pinned.
type selectionCase struct {
	name       string
	targets    []pairTarget
	base       plannedTree
	a, b       pairWindow
	queue      []queueStep
	wantGraph  *bool // nil: only the safety property is checked
	wantRefInd *bool
}

func ptr(b bool) *bool { return &b }

// graphOptions names the harness's GitTargets to the graph, each by its path.
func graphOptions(targets []pairTarget) depgraph.Options {
	var opts depgraph.Options
	for _, t := range targets {
		opts.Targets = append(opts.Targets, depgraph.Target{Name: t.path, Path: t.path})
	}
	return opts
}

// namedSelectionCases are the pairs window_pair_test.go describes one by one, with what the graph
// selects for each.
func namedSelectionCases() []selectionCase {
	allYAML := plannedTree{"teams/a/all.yaml": []byte(
		configMapDoc("team-a", "x", map[string]string{"color": "blue"}) + "---\n" +
			configMapDoc("team-a", "y", map[string]string{"color": "blue"}))}
	oneResource := plannedTree{
		"apps/web/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"resources:\n  - one.yaml\n"),
		"apps/web/one.yaml": []byte(configMapDoc("web", "one", map[string]string{"size": "small"})),
	}
	q := []queueStep{{0, 0}, {1, 0}}
	return []selectionCase{
		{
			name:    "plain files, two GitTargets",
			targets: []pairTarget{teamATarget, teamBTarget},
			base:    twoTeamsTree(),
			a: pairWindow{
				"alice",
				teamATarget,
				[]Event{configMapWrite("team-a", "settings", map[string]string{"color": "red"})},
			},
			b: pairWindow{
				"bob",
				teamBTarget,
				[]Event{configMapWrite("team-b", "settings", map[string]string{"color": "green"})},
			},
			queue:      q,
			wantGraph:  ptr(false),
			wantRefInd: ptr(true),
		},
		{
			name:    "two files under one kustomization (G2)",
			targets: []pairTarget{webTarget},
			base:    kustomizeWebTree(),
			a: pairWindow{
				"alice",
				webTarget,
				[]Event{configMapWrite("web", "one", map[string]string{"size": "large"})},
			},
			b: pairWindow{
				"bob",
				webTarget,
				[]Event{configMapWrite("web", "two", map[string]string{"size": "medium"})},
			},
			queue:      q,
			wantGraph:  ptr(false),
			wantRefInd: ptr(true),
		},
		{
			name:    "two documents of one file (G1)",
			targets: []pairTarget{teamATarget},
			base:    allYAML,
			a: pairWindow{
				"alice",
				teamATarget,
				[]Event{configMapWrite("team-a", "x", map[string]string{"color": "red"})},
			},
			b: pairWindow{
				"bob",
				teamATarget,
				[]Event{configMapWrite("team-a", "y", map[string]string{"color": "green"})},
			},
			queue:      []queueStep{{1, 0}, {0, 0}},
			wantGraph:  ptr(false),
			wantRefInd: ptr(true),
		},
		{
			name:    "base and overlay, the overlay pins the tag",
			targets: []pairTarget{frontendBaseTarget, frontendOverlayTarget},
			base:    baseOverlayTree("6.4.0"),
			a: pairWindow{
				"alice (base)",
				frontendBaseTarget,
				[]Event{deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")},
			},
			b: pairWindow{
				"bob (overlay)",
				frontendOverlayTarget,
				[]Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.6.0")},
			},
			queue:      q,
			wantGraph:  ptr(false), // settled: the overlay re-renders unchanged
			wantRefInd: ptr(true),
		},
		{
			name:    "base and overlay, lost intent (#505)",
			targets: []pairTarget{frontendBaseTarget, frontendOverlayTarget},
			base:    baseOverlayTree(""),
			a: pairWindow{
				"alice (base)",
				frontendBaseTarget,
				[]Event{deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")},
			},
			b: pairWindow{
				"bob (overlay)",
				frontendOverlayTarget,
				[]Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.3.0")},
			},
			queue:      q,
			wantGraph:  ptr(true),
			wantRefInd: ptr(false),
		},
		{
			name:    "two creates under one kustomization",
			targets: []pairTarget{webTarget},
			base:    oneResource,
			a: pairWindow{
				"alice",
				webTarget,
				[]Event{configMapWrite("web", "new-a", map[string]string{"owner": "alice"})},
			},
			b: pairWindow{
				"bob",
				webTarget,
				[]Event{configMapWrite("web", "new-b", map[string]string{"owner": "bob"})},
			},
			queue:      q,
			wantGraph:  ptr(true),
			wantRefInd: ptr(true),
		},
	}
}

// sweepSelectionCases pairs every write of a mixed tree with every other: a base and its overlay
// (with and without a pinned tag) beside a kustomize folder of two objects, each write alone in
// its window. It is a small model, not the randomized one: its job is to find a pair the graph
// would skip and the reference calls dependent.
func sweepSelectionCases() []selectionCase {
	type write struct {
		name   string
		target pairTarget
		event  Event
	}
	writes := []write{
		{"base 6.5.0", frontendBaseTarget, deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")},
		{"overlay 6.3.0", frontendOverlayTarget, deploymentEventIn("production", "ghcr.io/example/podinfo:6.3.0")},
		{"overlay 6.6.0", frontendOverlayTarget, deploymentEventIn("production", "ghcr.io/example/podinfo:6.6.0")},
		{"web one", webTarget, configMapWrite("web", "one", map[string]string{"size": "large"})},
		{"web two", webTarget, configMapWrite("web", "two", map[string]string{"size": "medium"})},
		{"web create", webTarget, configMapWrite("web", "new-a", map[string]string{"owner": "alice"})},
	}
	var out []selectionCase
	for _, pin := range []string{"", "6.4.0"} {
		base := baseOverlayTree(pin)
		maps.Copy(base, kustomizeWebTree())
		for i := range writes {
			for j := i + 1; j < len(writes); j++ {
				a, b := writes[i], writes[j]
				out = append(out, selectionCase{
					name:    fmt.Sprintf("sweep pin=%q: %s | %s", pin, a.name, b.name),
					targets: []pairTarget{frontendBaseTarget, frontendOverlayTarget, webTarget},
					base:    base,
					a:       pairWindow{a.name, a.target, []Event{a.event}},
					b:       pairWindow{b.name, b.target, []Event{b.event}},
					queue:   []queueStep{{0, 0}, {1, 0}},
				})
			}
		}
	}
	return out
}

// The graph never skips a pair of windows the reference calls dependent, over the described pairs and
// the sweep; and it skips some, or it buys nothing.
func TestWindowPairGraph_SkipsOnlyIndependentPairs(t *testing.T) {
	var rows []string
	var skipped, checkedDependent, checkedIndependent int
	var refTime, graphTime time.Duration
	for _, c := range append(namedSelectionCases(), sweepSelectionCases()...) {
		h := newPairHarness(t, c.targets...)
		start := time.Now()
		ref := h.pair(c.base, c.a, c.b, c.queue)
		refTime += time.Since(start)
		need, why, took := h.graphPair(c.base, c.a, c.b)
		graphTime += took

		switch {
		case !need:
			skipped++
		case ref.independent():
			checkedIndependent++
		default:
			checkedDependent++
		}
		rows = append(rows, fmt.Sprintf("%-62s reference independent=%-5t graph check=%-5t %v",
			c.name, ref.independent(), need, why))

		assert.True(t, need || ref.independent(),
			"%s: the graph skips a pair the reference calls dependent (%v)", c.name, ref)
		if c.wantGraph != nil {
			assert.Equal(t, *c.wantGraph, need, "%s: graph selection (%v)", c.name, why)
		}
		if c.wantRefInd != nil {
			assert.Equal(t, *c.wantRefInd, ref.independent(), "%s: reference verdict (%v)", c.name, ref)
		}
	}
	t.Logf("pairs: %d; graph skips %d (all independent by the reference); checks %d dependent and %d "+
		"independent; reference %s, graph %s", len(rows), skipped, checkedDependent, checkedIndependent,
		refTime.Round(time.Millisecond), graphTime.Round(time.Millisecond))
	for _, r := range rows {
		t.Log(r)
	}
	assert.Positive(t, skipped, "the graph must avoid some replans, or it buys nothing")
}

// The graph never skips an incoming commit (G6) the reference says changes the window, over the
// commits window_pair_test.go describes and the discovery cases below.
func TestWindowPairGraph_SkipsOnlyCommitsThatLeaveTheWindowAlone(t *testing.T) {
	baseImage := func(tag string) string { return strings.Replace(frontendBaseDeploymentYAML, "6.3.0", tag, 1) }
	cases := []incomingCase{
		{
			"another GitTarget's folder",
			[]pairTarget{teamATarget, teamBTarget},
			twoTeamsTree(),
			withFile(twoTeamsTree(), "teams/b/settings.yaml",
				configMapDoc("team-b", "settings", map[string]string{"color": "red"})),
			pairWindow{
				"alice",
				teamATarget,
				[]Event{configMapWrite("team-a", "settings", map[string]string{"color": "green"})},
			},
			false,
		},
		{
			"another file of the window's kustomize folder", []pairTarget{webTarget}, kustomizeWebTree(),
			withFile(kustomizeWebTree(), "apps/web/two.yaml",
				configMapDoc("web", "two", map[string]string{"size": "huge"})),
			pairWindow{"alice", webTarget, []Event{configMapWrite("web", "one", map[string]string{"size": "large"})}},
			false,
		},
		{
			"the base, under an overlay that pins the tag",
			[]pairTarget{frontendBaseTarget, frontendOverlayTarget},
			baseOverlayTree("6.4.0"),
			withFile(baseOverlayTree("6.4.0"), "apps/frontend/base/deployment.yaml", baseImage("6.5.0")),
			pairWindow{
				"bob (overlay)",
				frontendOverlayTarget,
				[]Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.6.0")},
			},
			false, // settled: the overlay re-renders unchanged
		},
		{
			"the base, under an overlay write that relies on it",
			[]pairTarget{frontendBaseTarget, frontendOverlayTarget},
			baseOverlayTree(""),
			withFile(baseOverlayTree(""), "apps/frontend/base/deployment.yaml", baseImage("6.5.0")),
			pairWindow{
				"bob (overlay)",
				frontendOverlayTarget,
				[]Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.3.0")},
			},
			true,
		},
		{
			"the object the window holds",
			[]pairTarget{teamATarget},
			twoTeamsTree(),
			withFile(twoTeamsTree(), "teams/a/settings.yaml",
				configMapDoc("team-a", "settings", map[string]string{"color": "blue", "size": "large"})),
			pairWindow{
				"alice",
				teamATarget,
				[]Event{configMapWrite("team-a", "settings", map[string]string{"color": "green"})},
			},
			true,
		},
	}
	cases = append(cases, discoveryIncomingCases()...)
	for _, c := range cases {
		h := newPairHarness(t, c.targets...)
		ref := h.incoming(c.before, c.after, c.w)
		need, why := h.graphIncoming(c.before, c.after, c.w)
		t.Logf("%-50s reference influenced=%-5t readsChanged=%-5t graph check=%-5t %v",
			c.name, ref.influenced(), ref.readsChanged, need, why)
		assert.True(t, need || !ref.influenced(), "%s: the graph skips a commit that influences the window", c.name)
		assert.Equal(t, c.wantGraph, need, "%s: graph selection (%v)", c.name, why)
	}
}

// incomingCase is one incoming commit and one open window, with the graph's expected selection.
type incomingCase struct {
	name          string
	targets       []pairTarget
	before, after plannedTree
	w             pairWindow
	wantGraph     bool
}

// discoveryIncomingCases are commits whose effect comes from a file being there or not: the
// cases a read set cannot see (docs/future/spike-2-0-dependency-graph.md, "Window selection and the
// window model").
func discoveryIncomingCases() []incomingCase {
	alice := pairWindow{
		"alice", teamATarget, []Event{configMapWrite("team-a", "settings", map[string]string{"color": "green"})},
	}
	webAlice := pairWindow{
		"alice", webTarget, []Event{configMapWrite("web", "one", map[string]string{"size": "large"})},
	}
	kustomization := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - one.yaml\n"
	return []incomingCase{
		{
			"a .gittargetignore hiding the window's file", []pairTarget{teamATarget, teamBTarget},
			twoTeamsTree(), withFile(twoTeamsTree(), "teams/a/.gittargetignore", "settings.yaml\n"), alice, true,
		},
		{
			"a .gittargetignore in another GitTarget's folder", []pairTarget{teamATarget, teamBTarget},
			twoTeamsTree(), withFile(twoTeamsTree(), "teams/b/.gittargetignore", "settings.yaml\n"), alice, false,
		},
		{
			"a kustomization.yaml in the window's plain folder", []pairTarget{teamATarget, teamBTarget},
			twoTeamsTree(), withFile(twoTeamsTree(), "teams/a/kustomization.yaml",
				"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - settings.yaml\n"),
			alice, true,
		},
		{
			"a new file in another GitTarget's folder", []pairTarget{teamATarget, teamBTarget},
			twoTeamsTree(), withFile(twoTeamsTree(), "teams/b/extra.yaml",
				configMapDoc("team-b", "extra", map[string]string{"color": "red"})),
			alice, false,
		},
		{
			"a file removed from the window's kustomize folder", []pairTarget{webTarget},
			kustomizeWebTree(), withoutFile(withFile(kustomizeWebTree(), "apps/web/kustomization.yaml", kustomization),
				"apps/web/two.yaml"),
			webAlice, true,
		},
		{
			// The open observation of the knowledge file: the window still edits settings.yaml,
			// which the new kustomization no longer lists, so its write deploys nothing.
			"a kustomization.yaml that leaves out the window's file", []pairTarget{teamATarget},
			withFile(twoTeamsTree(), "teams/a/other.yaml",
				configMapDoc("team-a", "other", map[string]string{"color": "blue"})),
			withFile(withFile(twoTeamsTree(), "teams/a/other.yaml",
				configMapDoc("team-a", "other", map[string]string{"color": "blue"})),
				"teams/a/kustomization.yaml",
				"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - other.yaml\n"),
			alice, true,
		},
		{
			"a file no GitTarget or build reads", []pairTarget{teamATarget},
			withFile(twoTeamsTree(), "loose/x.yaml", configMapDoc("loose", "x", map[string]string{"a": "b"})),
			withFile(twoTeamsTree(), "loose/x.yaml", configMapDoc("loose", "x", map[string]string{"a": "c"})),
			alice, true,
		},
	}
}

func withoutFile(tree plannedTree, p string) plannedTree {
	out := maps.Clone(tree)
	delete(out, p)
	return out
}
