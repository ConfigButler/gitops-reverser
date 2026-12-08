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
// model"). This is the decision window admission takes from the graph (step 3 of
// docs/future/dependency-graph-plan-and-backlog.md): the tests ask the production query
// (window_touch.go), over a view of the tree they plan on.
//
// The reference (window_pair_test.go) replans each window over the tree the other leaves
// and calls a pair independent when each commits the same change in both orders and both orders
// deploy what the queue order deploys. The graph check decides, from the base tree's dependency
// graph and each window's plan alone, whether that replan is needed at all: whether either window
// reaches what the other touches (dependenceOf).
//
// The safety property is the one the proposal names: the graph never skips a pair the reference
// calls dependent. The cost of a wrong "check" is only the replan the reference would have done
// anyway.

// pairGraphNamespace is the namespace the harness's GitTargets are named in, in the graph and in
// the metadata a plan reads.
const pairGraphNamespace = "pairs"

// metadata is the GitTarget a pair target stands for, as a plan reads it.
func (t pairTarget) metadata() ResolvedTargetMetadata {
	return ResolvedTargetMetadata{
		Name: t.path, Namespace: pairGraphNamespace, Path: t.path,
		Placement: t.opts.policy, Namespaces: t.opts.namespaces, PruneMode: t.opts.pruneMode,
	}
}

// viewOver is the view of a tree with the harness's GitTargets, as a branch worker's view holds it.
func (h pairHarness) viewOver(tree plannedTree) *treeView {
	return &treeView{graph: depgraph.New(treeFiles(tree), graphOptions(h.targets))}
}

// windowTouch is what one window touches and reaches over view, planned as the worker plans it: one
// write per object, the last.
func (h pairHarness) windowTouch(view *treeView, w pairWindow) *touch {
	return h.w.planTouch(view, w.target.metadata(), lastWritePerObject(w.events), viewRevision{})
}

// dependent reports whether two touches depend on each other, and why.
func dependent(a, b *touch) (bool, []string) {
	dep, ok := dependenceOf(a, b)
	if !ok {
		return false, nil
	}
	return true, []string{string(dep.reason) + ": " + dep.why}
}

func treeFiles(tree plannedTree) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(tree))
	for _, p := range slices.Sorted(maps.Keys(tree)) {
		out = append(out, manifestedit.FileContent{Path: p, Content: tree[p]})
	}
	return out
}

// graphPair is the graph check for two windows over base, with the time it took (the graph build
// and both plans and traversals).
func (h pairHarness) graphPair(base plannedTree, a, b pairWindow) (bool, []string, time.Duration) {
	h.t.Helper()
	_, err := h.plan(base, a.target, a.events)
	require.NoError(h.t, err)
	_, err = h.plan(base, b.target, b.events)
	require.NoError(h.t, err)
	start := time.Now()
	view := h.viewOver(base)
	need, why := dependent(h.windowTouch(view, a), h.windowTouch(view, b))
	return need, why, time.Since(start)
}

// graphIncoming is the graph check for an incoming commit (before -> after) and one window.
func (h pairHarness) graphIncoming(before, after plannedTree, w pairWindow) (bool, []string) {
	h.t.Helper()
	_, err := h.plan(before, w.target, w.events)
	require.NoError(h.t, err)
	view := h.viewOver(before)
	incoming := changeTouch(view.graph, depgraph.Diff(treeFiles(before), treeFiles(after)))
	return dependent(incoming, h.windowTouch(view, w))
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

// graphOptions names the harness's GitTargets to the graph, as a branch worker names its own.
func graphOptions(targets []pairTarget) depgraph.Options {
	var opts depgraph.Options
	for _, t := range targets {
		opts.Targets = append(opts.Targets, depgraph.Target{Name: targetName(t.metadata()), Path: t.path})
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
			name:    "base and an overlay a cluster root includes, lost intent",
			targets: []pairTarget{frontendBaseTarget, frontendOverlayTarget},
			base:    baseOverlayUnderClusterTree(""),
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

// TestWindowTouch_AnOverlayAClusterRootIncludesReadsItsBaseForEveryTouch: clusters/prod includes the
// production overlay, so the overlay is no root of the tree, yet its writer builds it on its own, and
// that build reads the base. Alice's base edit then depends on the overlay's window whichever way
// its touch is taken: planned, coarse for a write the checkout cannot plan yet, or for a resync.
func TestWindowTouch_AnOverlayAClusterRootIncludesReadsItsBaseForEveryTouch(t *testing.T) {
	h := newPairHarness(t, frontendBaseTarget, frontendOverlayTarget)
	view := h.viewOver(baseOverlayUnderClusterTree(""))
	alice := h.windowTouch(view, pairWindow{"alice (base)", frontendBaseTarget,
		[]Event{deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")}})
	bob := []Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.3.0")}
	md := frontendOverlayTarget.metadata()
	for name, touch := range map[string]*touch{
		"planned": h.windowTouch(view, pairWindow{"bob (overlay)", frontendOverlayTarget, bob}),
		"coarse":  coarseWriteTouch(view, md, bob, viewRevision{}, "the checkout does not hold every decided write yet"),
		"resync":  folderTouch(view, md, viewRevision{}, "a resync of the folder", true),
	} {
		need, why := dependent(alice, touch)
		assert.True(t, need, "%s: alice's base edit reaches what the overlay's own build renders", name)
		t.Logf("%s: %v", name, why)
	}
}
