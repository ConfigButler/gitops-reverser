// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
)

// A randomized model of open windows, checked against processing every write in arrival order
// (docs/future/spike-2-0-dependency-graph.md, "Window selection and the window model"). It is the
// gate for window admission from the graph (step 3 of docs/future/dependency-graph-plan-and-backlog.md).
//
// The sweep in window_pair_graph_test.go pairs fixed writes, one per window. The model draws
// three or four windows over a mixed tree, each holding one or two writes, interleaves their writes
// in a random arrival order, and checks three properties:
//
//   - pairs: the graph never skips a pair of windows the reference calls dependent;
//   - three or more windows: when the graph skips every pair of a set, the set may close in any
//     order: each window commits the change it commits alone, and every order deploys what the
//     arrival order deploys. Pairwise independence is all the graph decides, so this is where a
//     pairwise rule could fail to compose;
//   - incoming commits: the graph never skips a commit that influences a window, among commits that
//     change values, remove files, and add the discovery files a read set cannot see.
//
// The writes include no-op intents (the value Git already holds), deletes, recreates after a
// delete, and creates that append to a kustomization. Every scenario is drawn from its seed, so a
// failure names the seed that reproduces it. It runs in the regular suite, 32 scenarios by default;
// DEPGRAPH_MODEL_SCENARIOS raises the count.

// modelWrite is one write a window can hold.
type modelWrite struct {
	name   string
	target pairTarget
	event  Event
}

func modelDelete(namespace, name string) Event {
	e := configMapWrite(namespace, name, nil)
	e.Operation = "DELETE"
	return e
}

// modelAlphabet is every write the model draws from.
func modelAlphabet() []modelWrite {
	cm := func(ns, name, key, value string) Event {
		return configMapWrite(ns, name, map[string]string{key: value})
	}
	image := func(tag string) string { return "ghcr.io/example/podinfo:" + tag }
	return []modelWrite{
		{"team-a settings red", teamATarget, cm("team-a", "settings", "color", "red")},
		{"team-a settings blue (no-op)", teamATarget, cm("team-a", "settings", "color", "blue")},
		{"team-a x red", teamATarget, cm("team-a", "x", "color", "red")},
		{"team-a y green", teamATarget, cm("team-a", "y", "color", "green")},
		{"team-a y blue (no-op)", teamATarget, cm("team-a", "y", "color", "blue")},
		{"team-a create extra", teamATarget, cm("team-a", "extra", "owner", "alice")},
		{"team-a delete settings", teamATarget, modelDelete("team-a", "settings")},
		{"team-b settings green", teamBTarget, cm("team-b", "settings", "color", "green")},
		{"team-b delete settings", teamBTarget, modelDelete("team-b", "settings")},
		{"web one large", webTarget, cm("web", "one", "size", "large")},
		{"web one small (no-op)", webTarget, cm("web", "one", "size", "small")},
		{"web two medium", webTarget, cm("web", "two", "size", "medium")},
		{"web create new-a", webTarget, cm("web", "new-a", "owner", "alice")},
		{"web create new-b", webTarget, cm("web", "new-b", "owner", "bob")},
		{"web delete two", webTarget, modelDelete("web", "two")},
		{"base 6.5.0", frontendBaseTarget, deploymentEventIn("frontend-base", image("6.5.0"))},
		{"base 6.3.0 (no-op)", frontendBaseTarget, deploymentEventIn("frontend-base", image("6.3.0"))},
		{"overlay 6.6.0", frontendOverlayTarget, deploymentEventIn("production", image("6.6.0"))},
		{"overlay 6.3.0", frontendOverlayTarget, deploymentEventIn("production", image("6.3.0"))},
	}
}

// graphModelTree is the mixed tree every scenario starts from: a base and its overlay (the overlay
// pins the tag or not), a kustomize folder of two objects, and two plain folders, one of them
// with a file of two documents.
func graphModelTree(pin string) plannedTree {
	tree := baseOverlayTree(pin)
	maps.Copy(tree, kustomizeWebTree())
	maps.Copy(tree, twoTeamsTree())
	tree["teams/a/all.yaml"] = []byte(configMapDoc("team-a", "x", map[string]string{"color": "blue"}) +
		"---\n" + configMapDoc("team-a", "y", map[string]string{"color": "blue"}))
	return tree
}

var modelTargets = []pairTarget{frontendBaseTarget, frontendOverlayTarget, webTarget, teamATarget, teamBTarget}

// modelScenario is one drawn situation: a tree, windows, and the arrival order of their writes.
// With clusterRoot, clusters/prod includes the production overlay, which is then no root of the
// tree, though its GitTarget's writer builds it on its own.
type modelScenario struct {
	seed        uint64
	pin         string
	clusterRoot bool
	windows     []pairWindow
	queue       []queueStep
}

// tree is the tree the scenario starts from.
func (s modelScenario) tree() plannedTree {
	tree := graphModelTree(s.pin)
	if s.clusterRoot {
		tree["clusters/prod/kustomization.yaml"] = []byte(clusterRootOverOverlay)
	}
	return tree
}

func (s modelScenario) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d, overlay pin %q, cluster root %t:", s.seed, s.pin, s.clusterRoot)
	for i, w := range s.windows {
		fmt.Fprintf(&b, " [%d %s:", i, w.name)
		for _, e := range w.events {
			fmt.Fprintf(&b, " %s %s/%s", e.Operation, e.Object.GetKind(), e.Object.GetName())
		}
		b.WriteString("]")
	}
	fmt.Fprintf(&b, " arrival %v", s.queue)
	return b.String()
}

// drawScenario draws three or four windows. Each window holds one or two writes for one target,
// and its writes arrive interleaved with the others'.
func drawScenario(seed uint64) modelScenario {
	r := rand.New(rand.NewPCG(seed, 0x5eed))
	alphabet := modelAlphabet()
	s := modelScenario{seed: seed, pin: []string{"", "6.4.0"}[r.IntN(2)]}
	for i := range 3 + r.IntN(2) {
		first := alphabet[r.IntN(len(alphabet))]
		w := pairWindow{name: fmt.Sprintf("w%d %s", i, first.name), target: first.target, events: []Event{first.event}}
		if r.IntN(2) == 0 {
			var same []modelWrite
			for _, m := range alphabet {
				if m.target.path == first.target.path && m.name != first.name {
					same = append(same, m)
				}
			}
			second := same[r.IntN(len(same))]
			w.name += " + " + second.name
			w.events = append(w.events, second.event)
		}
		s.windows = append(s.windows, w)
	}
	s.queue = interleave(r, s.windows)
	return s
}

// drawCompositionScenario is drawScenario, for the composition model: on odd seeds its tree has a
// cluster root over the overlay, and one seed in eight is scripted (lostIntentUnderAClusterRoot).
// Both follow the seed, not a draw, so every seed draws the windows it drew before.
func drawCompositionScenario(seed uint64) modelScenario {
	s := drawScenario(seed)
	s.clusterRoot = seed%2 == 1
	if seed%8 == 1 {
		s = lostIntentUnderAClusterRoot(s)
	}
	return s
}

// lostIntentUnderAClusterRoot scripts the scenario so its first two windows are a base edit and an
// overlay write that relies on the base's tag, under a cluster root that includes the overlay: the
// pair depends, through the overlay's own build, which no root of the tree is. Drawn freely, the
// shape is two writes of the alphabet in many under one of two pins, and a run of the default
// scenario count would seldom meet it, so one scenario in eight is this shape, and the floor holds
// at every count.
func lostIntentUnderAClusterRoot(s modelScenario) modelScenario {
	s.pin, s.clusterRoot = "", true
	for _, m := range modelAlphabet() {
		switch m.name {
		case "base 6.5.0":
			s.windows[0] = pairWindow{name: "w0 " + m.name, target: m.target, events: []Event{m.event}}
		case "overlay 6.3.0":
			s.windows[1] = pairWindow{name: "w1 " + m.name, target: m.target, events: []Event{m.event}}
		}
	}
	s.queue = interleave(rand.New(rand.NewPCG(s.seed, 0xc1)), s.windows)
	return s
}

// interleave draws an arrival order that keeps each window's writes in order.
func interleave(r *rand.Rand, windows []pairWindow) []queueStep {
	next := make([]int, len(windows))
	var queue []queueStep
	for {
		var open []int
		for i, w := range windows {
			if next[i] < len(w.events) {
				open = append(open, i)
			}
		}
		if len(open) == 0 {
			return queue
		}
		i := open[r.IntN(len(open))]
		queue = append(queue, queueStep{window: i, event: next[i]})
		next[i]++
	}
}

// subQueue is the arrival order of a subset of windows, renumbered to their place in the subset.
func subQueue(queue []queueStep, windows []int) []queueStep {
	var out []queueStep
	for _, step := range queue {
		if at := slices.Index(windows, step.window); at >= 0 {
			out = append(out, queueStep{window: at, event: step.event})
		}
	}
	return out
}

// modelStats sums what the model found.
type modelStats struct {
	scenarios, refusedWindows                      int
	pairs, skipped, checkedDependent, checkedIndep int
	// dependentUnderClusterRoot counts the pairs the reference calls dependent in a tree whose cluster
	// root includes the overlay.
	dependentUnderClusterRoot int
	sets, setsComposed        int
	incoming, incomingSkipped int
}

func modelScenarioCount(t *testing.T) int {
	n := 32
	if v := os.Getenv("DEPGRAPH_MODEL_SCENARIOS"); v != "" {
		parsed, err := strconv.Atoi(v)
		require.NoError(t, err)
		n = parsed
	}
	return n
}

// Windows the graph lets stay open side by side close in any order with the same result, over drawn
// scenarios of three or four windows; and the graph never skips a dependent pair or an incoming
// commit that changes a window.
func TestWindowPairGraph_SkippedWindowsComposeInEveryOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("plans every pair and every close order of each scenario")
	}
	var stats modelStats
	for seed := range uint64(modelScenarioCount(t)) {
		s := drawCompositionScenario(seed)
		h := newPairHarness(t, modelTargets...)
		base := s.tree()
		s = h.withoutRefusedWindows(base, s, &stats)
		if len(s.windows) < 2 {
			continue
		}
		stats.scenarios++
		skips := h.modelPairs(base, s, &stats)
		h.modelSets(base, s, skips, &stats)
		h.modelIncoming(base, s, &stats)
	}
	t.Logf("scenarios %d (%d windows refused alone and dropped); pairs %d: graph skips %d, checks %d "+
		"dependent and %d independent; sets of three or more the graph skips whole: %d, all composed: %d; "+
		"incoming commit and window: %d, graph skips %d",
		stats.scenarios, stats.refusedWindows, stats.pairs, stats.skipped, stats.checkedDependent,
		stats.checkedIndep, stats.sets, stats.setsComposed, stats.incoming, stats.incomingSkipped)
	assert.Positive(t, stats.skipped, "the model must exercise skips, or it checks nothing")
	assert.Positive(t, stats.sets, "the model must reach a set of three windows the graph skips")
	assert.Positive(t, stats.dependentUnderClusterRoot,
		"the model must reach a dependent pair under a cluster root that includes the overlay")
}

// withoutRefusedWindows drops a window whose writes the writer refuses even alone: neither order
// of a pair can commit it, so the pair property says nothing about it.
func (h pairHarness) withoutRefusedWindows(base plannedTree, s modelScenario, stats *modelStats) modelScenario {
	var keep []int
	for i, w := range s.windows {
		if _, err := h.plan(base, w.target, w.events); err != nil {
			stats.refusedWindows++
			h.t.Logf("seed %d: %s refused alone: %v", s.seed, w.name, err)
			continue
		}
		keep = append(keep, i)
	}
	out := s
	out.windows, out.queue = nil, subQueue(s.queue, keep)
	for _, i := range keep {
		out.windows = append(out.windows, s.windows[i])
	}
	return out
}

// modelPairs checks every pair, and returns which pairs the graph skips.
func (h pairHarness) modelPairs(base plannedTree, s modelScenario, stats *modelStats) map[[2]int]bool {
	skips := map[[2]int]bool{}
	for i := range s.windows {
		for j := i + 1; j < len(s.windows); j++ {
			a, b := s.windows[i], s.windows[j]
			ref := h.pair(base, a, b, subQueue(s.queue, []int{i, j}))
			need, why, _ := h.graphPair(base, a, b)
			stats.pairs++
			switch {
			case !need:
				stats.skipped++
				skips[[2]int{i, j}] = true
			case ref.independent():
				stats.checkedIndep++
			default:
				stats.checkedDependent++
			}
			if s.clusterRoot && !ref.independent() {
				stats.dependentUnderClusterRoot++
			}
			assert.True(h.t, need || ref.independent(),
				"the graph skips a pair the reference calls dependent: windows %d and %d of %s (%v; %v)",
				i, j, s, ref, why)
		}
	}
	return skips
}

// modelSets checks every set of three or more windows whose pairs the graph all skips: each close
// order commits each window's change unchanged and deploys what the arrival order deploys.
func (h pairHarness) modelSets(base plannedTree, s modelScenario, skips map[[2]int]bool, stats *modelStats) {
	for _, set := range subsets(len(s.windows), 3) {
		if !allPairsSkipped(set, skips) {
			continue
		}
		stats.sets++
		windows := make([]pairWindow, len(set))
		for k, i := range set {
			windows[k] = s.windows[i]
		}
		queued, err := h.queued(base, windows, subQueue(s.queue, set))
		require.NoError(h.t, err, "arrival order of %v in %s", set, s)
		ok := true
		for _, order := range permutations(len(set)) {
			if problem := h.closeInOrder(base, windows, order, h.view(queued)); problem != "" {
				ok = false
				assert.Failf(h.t, "a set the graph skips pairwise does not compose",
					"windows %v closed in order %v of %s: %s", set, order, s, problem)
			}
		}
		if ok {
			stats.setsComposed++
		}
	}
}

// closeInOrder commits whole windows one after another, and reports the first way the result
// differs from what each window commits alone and from the arrival order's deployment.
func (h pairHarness) closeInOrder(
	base plannedTree, windows []pairWindow, order []int, want map[string]string,
) string {
	baseView := h.view(base)
	tree := base
	for _, k := range order {
		w := windows[k]
		alone, err := h.plan(base, w.target, w.events)
		require.NoError(h.t, err)
		before := h.view(tree)
		cand, err := h.plan(tree, w.target, w.events)
		if err != nil {
			return fmt.Sprintf("%s refused at position %d: %v", w.name, slices.Index(order, k), err)
		}
		if !maps.Equal(effect(before, h.view(cand.tree)), effect(baseView, h.view(alone.tree))) {
			return fmt.Sprintf("%s commits another change at position %d", w.name, slices.Index(order, k))
		}
		tree = cand.tree
	}
	if !maps.Equal(h.view(tree), want) {
		return "the final tree deploys something other than the arrival order"
	}
	return ""
}

// modelIncoming checks one drawn incoming commit against every window.
func (h pairHarness) modelIncoming(base plannedTree, s modelScenario, stats *modelStats) {
	commits := modelIncomingCommits(base)
	r := rand.New(rand.NewPCG(s.seed, 0x1c0))
	name := slices.Sorted(maps.Keys(commits))[r.IntN(len(commits))]
	after := commits[name]
	for _, w := range s.windows {
		ref := h.incoming(base, after, w)
		need, why := h.graphIncoming(base, after, w)
		stats.incoming++
		if !need {
			stats.incomingSkipped++
		}
		assert.True(h.t, need || !ref.influenced(),
			"the graph skips incoming commit %q that influences %s in %s (%v; %v)", name, w.name, s, ref, why)
	}
}

// modelIncomingCommits are the commits a push can bring, by name: value changes, a removal, and
// the discovery files whose presence alone changes how a folder is read.
func modelIncomingCommits(base plannedTree) map[string]plannedTree {
	kust := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - "
	return map[string]plannedTree{
		"ignore team-a settings": withFile(base, "teams/a/.gittargetignore", "settings.yaml\n"),
		"ignore team-b settings": withFile(base, "teams/b/.gittargetignore", "settings.yaml\n"),
		"team-a kustomization of all.yaml only": withFile(base, "teams/a/kustomization.yaml",
			kust+"all.yaml\n"),
		"team-b new file": withFile(base, "teams/b/extra.yaml",
			configMapDoc("team-b", "extra", map[string]string{"color": "red"})),
		"team-a extra at a path of its own": withFile(base, "teams/a/pushed.yaml",
			configMapDoc("team-a", "extra", map[string]string{"owner": "carol"})),
		"web new-a at a path of its own": withFile(withFile(base, "apps/web/pushed.yaml",
			configMapDoc("web", "new-a", map[string]string{"owner": "carol"})),
			"apps/web/kustomization.yaml", kust+"one.yaml\n  - two.yaml\n  - pushed.yaml\n"),
		"team-a x changed": withFile(base, "teams/a/all.yaml",
			configMapDoc("team-a", "x", map[string]string{"color": "pink"})+"---\n"+
				configMapDoc("team-a", "y", map[string]string{"color": "blue"})),
		"base tag 6.5.0": withFile(base, "apps/frontend/base/deployment.yaml",
			strings.Replace(frontendBaseDeploymentYAML, "6.3.0", "6.5.0", 1)),
		"web two huge": withFile(base, "apps/web/two.yaml",
			configMapDoc("web", "two", map[string]string{"size": "huge"})),
		"web two removed": withoutFile(withFile(base, "apps/web/kustomization.yaml", kust+"one.yaml\n"),
			"apps/web/two.yaml"),
	}
}

// subsets lists every subset of 0..n-1 with at least min members, each sorted.
func subsets(n, minSize int) [][]int {
	var out [][]int
	for mask := range 1 << n {
		var set []int
		for i := range n {
			if mask&(1<<i) != 0 {
				set = append(set, i)
			}
		}
		if len(set) >= minSize {
			out = append(out, set)
		}
	}
	return out
}

func allPairsSkipped(set []int, skips map[[2]int]bool) bool {
	for x := range set {
		for y := x + 1; y < len(set); y++ {
			if !skips[[2]int{set[x], set[y]}] {
				return false
			}
		}
	}
	return true
}

// permutations lists every order of 0..n-1.
func permutations(n int) [][]int {
	if n == 0 {
		return [][]int{{}}
	}
	var out [][]int
	for _, rest := range permutations(n - 1) {
		for at := range n {
			p := append(append(append([]int(nil), rest[:at]...), n-1), rest[at:]...)
			out = append(out, p)
		}
	}
	return out
}

func TestModelHelpers_SubsetsAndPermutations(t *testing.T) {
	assert.Equal(t, [][]int{{0, 1, 2}}, subsets(3, 3))
	assert.Len(t, subsets(4, 3), 5, "four sets of three and one of four")
	assert.Len(t, permutations(3), 6)
	assert.ElementsMatch(t, [][]int{{0, 1}, {1, 0}}, permutations(2))
	assert.True(t, allPairsSkipped([]int{0, 2}, map[[2]int]bool{{0, 2}: true}))
	assert.False(t, allPairsSkipped([]int{0, 1, 2}, map[[2]int]bool{{0, 1}: true, {0, 2}: true}))
}

// A scenario is a function of its seed, and its arrival order keeps each window's writes in order.
func TestModelHelpers_DrawScenario(t *testing.T) {
	a, b := drawScenario(7), drawScenario(7)
	assert.Equal(t, a.String(), b.String())
	assert.NotEqual(t, a.String(), drawScenario(8).String())
	require.GreaterOrEqual(t, len(a.windows), 3)
	next := make([]int, len(a.windows))
	for _, step := range a.queue {
		assert.Equal(t, next[step.window], step.event, "window %d's writes arrive in order", step.window)
		next[step.window]++
	}
	for i, w := range a.windows {
		assert.Equal(t, len(w.events), next[i], "every write of window %d arrives", i)
	}
	assert.Equal(t, []queueStep{{1, 0}, {0, 0}, {1, 1}},
		subQueue([]queueStep{{2, 0}, {0, 0}, {1, 0}, {2, 1}}, []int{0, 2}), "window 2 is the subset's second")
}

// A window keeps the last write of each object, where the object was first written: a delete
// followed by a recreate commits the recreate.
func TestLastWritePerObject(t *testing.T) {
	del := modelDelete("team-b", "settings")
	other := configMapWrite("team-b", "other", map[string]string{"a": "b"})
	re := configMapWrite("team-b", "settings", map[string]string{"color": "green"})
	assert.Equal(t, []Event{re, other}, lastWritePerObject([]Event{del, other, re}))

	h := newPairHarness(t, teamBTarget)
	cand, err := h.plan(twoTeamsTree(), teamBTarget, []Event{del, re})
	require.NoError(t, err)
	assert.Contains(t, string(cand.tree["teams/b/settings.yaml"]), "green", "the recreate is committed in place")
}

// A plain document is keyed by its identity, whatever file of the folder holds it; a rendered
// object keeps its root.
func TestDeployedKey(t *testing.T) {
	assert.Equal(t, "files|ConfigMap.|a|x", deployedKey("teams/a/settings.yaml|ConfigMap.|a|x"))
	assert.Equal(t, "files|ConfigMap.|a|x", deployedKey("teams/a/sub/x.yml|ConfigMap.|a|x"))
	assert.Equal(t, "apps/web|ConfigMap.|web|one", deployedKey("apps/web|ConfigMap.|web|one"))
}

// --- Incoming commits and their appliers (step 5) ---------------------------------------------

// The appliers of the model's tree, as a cluster runs them from it: frontend applies the overlay,
// web its kustomize folder, and teams both teams' folders, so a commit to one team's folder makes it
// overwrite the other's live edits. base, held by no claim, applies the base on its own, and applies
// every revision the moment it arrives. Each is declared in clusters/kind/sync.yaml, and observed at
// the path it applies.
type modelApplier struct {
	name, path string
	held       bool
	// targets are the GitTargets whose renders it applies: the reference's model of what it applies.
	targets []pairTarget
}

var modelAppliers = []modelApplier{
	{name: "frontend", path: "./apps/frontend/overlays/production", held: true,
		targets: []pairTarget{frontendOverlayTarget}},
	{name: "web", path: "./apps/web", held: true, targets: []pairTarget{webTarget}},
	{name: "teams", path: "./teams", held: true, targets: []pairTarget{teamATarget, teamBTarget}},
	{name: "base", path: "./apps/frontend/base", targets: []pairTarget{frontendBaseTarget}},
}

const modelSelfURL = "https://example.org/self.git"

// appliedModelTree is graphModelTree with the appliers declared, and the name of ConfigMap y quoted:
// YAML reads a bare y as a boolean, so Flux's generated build of the teams would fail on it.
func appliedModelTree(pin string) plannedTree {
	tree := quoteY(graphModelTree(pin))
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: self\n"+
		"  namespace: flux-system\nspec:\n  url: %s\n", modelSelfURL)
	for _, a := range modelAppliers {
		fmt.Fprintf(&b, "---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n"+
			"  name: %s\n  namespace: flux-system\nspec:\n  path: %s\n  sourceRef:\n    kind: GitRepository\n"+
			"    name: self\n", a.name, a.path)
	}
	tree["clusters/kind/sync.yaml"] = []byte(b.String())
	return tree
}

// quoteY quotes the name of every ConfigMap named y in tree.
func quoteY(tree plannedTree) plannedTree {
	out := maps.Clone(tree)
	for p, content := range out {
		out[p] = []byte(strings.ReplaceAll(string(content), "  name: y\n", "  name: \"y\"\n"))
	}
	return out
}

// observed is the applier as a claim observes it, for the graph.
func (a modelApplier) observed() depgraph.Applier {
	return depgraph.Applier{Kind: "Kustomization", Namespace: "flux-system", Name: a.name, Path: a.path, Held: a.held}
}

// claim names the claim that holds a held applier.
func (a modelApplier) claim() ApplierClaimRef {
	return ApplierClaimRef{Kind: "FluxClaim", Namespace: pairGraphNamespace, Name: a.name}
}

// appliedViewOver is the view of a tree with the harness's GitTargets and the appliers observed.
func (h pairHarness) appliedViewOver(tree plannedTree, appliers []modelApplier) *treeView {
	opts := graphOptions(h.targets)
	opts.SelfURLs = []string{modelSelfURL}
	for _, a := range appliers {
		opts.Appliers = append(opts.Appliers, a.observed())
	}
	return &treeView{graph: depgraph.New(treeFiles(tree), opts)}
}

// deployedBy is what an applier applies of a tree, by the reference's model of it: the objects its
// GitTargets' renders deploy, each with what it deploys, by identity ("<Kind>.<group>|<ns>|<name>").
func (h pairHarness) deployedBy(tree plannedTree, a modelApplier) map[string]string {
	view := h.view(tree)
	out := map[string]string{}
	for _, target := range a.targets {
		for key, value := range view {
			rest, ok := strings.CutPrefix(key, target.path+"#")
			if !ok {
				continue
			}
			_, identity, _ := strings.Cut(rest, "|")
			kind, objRest, _ := strings.Cut(identity, "|")
			out[strings.TrimSuffix(kind, ".")+"|"+objRest] = value
		}
	}
	return out
}

// deploysAnyOf reports whether an applier deploying deployed writes one of objects: an object it
// deploys without a namespace lands wherever the cluster puts it, so it matches any namespace.
func deploysAnyOf(deployed map[string]string, objects []string) bool {
	for _, id := range objects {
		if _, ok := deployed[id]; ok {
			return true
		}
		kind, rest, _ := strings.Cut(id, "|")
		_, name, _ := strings.Cut(rest, "|")
		if _, ok := deployed[kind+"||"+name]; ok {
			return true
		}
	}
	return false
}

// incomingScenario is a drawn situation for incoming commits: windows open over a checkout that may
// hold a write of the worker's own not pushed yet, and one or two commits of others arriving before
// the worker looks, which it sees as one move.
type incomingScenario struct {
	modelScenario

	local    *modelWrite
	commits  []string
	appliers []modelApplier
}

func (s incomingScenario) String() string {
	local := "none"
	if s.local != nil {
		local = s.local.name
	}
	var appliers []string
	for _, a := range s.appliers {
		appliers = append(appliers, a.name)
	}
	return fmt.Sprintf("%s; local commit %s; incoming %q; appliers %v", s.modelScenario, local, s.commits, appliers)
}

func drawIncomingScenario(seed uint64, commits []string) incomingScenario {
	s := incomingScenario{modelScenario: drawScenario(seed)}
	r := rand.New(rand.NewPCG(seed, 0x1c0de))
	if r.IntN(2) == 0 {
		alphabet := modelAlphabet()
		s.local = &alphabet[r.IntN(len(alphabet))]
	}
	for range 1 + r.IntN(2) {
		s.commits = append(s.commits, commits[r.IntN(len(commits))])
	}
	s.appliers = modelAppliers[:3]
	if r.IntN(2) == 0 {
		s.appliers = modelAppliers
	}
	if seed%8 == 3 {
		s = widenedOverAWindow(s, seed)
	}
	return s
}

// widenedOverAWindow scripts the scenario so a commit widens what an applier applies over a window: the
// window creates an object, and the commit adds the same object at a path of its own in the folder,
// so the create becomes an edit of what the apply writes. Drawn freely, the shape is two commits of
// the alphabet in a hundred, and a window that creates the object besides: a run of the default
// scenario count would seldom meet it, so one scenario in eight is this shape, team-a's and web's in
// turn, and the floor holds at every count.
func widenedOverAWindow(s incomingScenario, seed uint64) incomingScenario {
	shapes := []struct{ create, commit string }{
		{create: "team-a create extra", commit: "team-a extra at a path of its own"},
		{create: "web create new-a", commit: "web new-a at a path of its own"},
	}
	shape := shapes[seed/8%2]
	for _, m := range modelAlphabet() {
		if m.name == shape.create {
			s.windows[0] = pairWindow{name: "w0 " + m.name, target: m.target, events: []Event{m.event}}
		}
	}
	s.queue = interleave(rand.New(rand.NewPCG(seed, 0x9e0)), s.windows)
	s.local, s.commits = nil, []string{shape.commit}
	return s
}

// incomingStats sums what the incoming model found.
type incomingStats struct {
	scenarios, locals, coalesced, coarse                  int
	windows, mustClose, closed, spared, sparedBeyondReach int
	// flushMustClose counts the windows the flush after a move the publication found must close,
	// flushPrunes those only the applier's apply of what it applied last overwrites (it prunes them),
	// and flushGrows those only the move put in what the applier applies.
	flushMustClose, flushPrunes, flushGrows int
}

// An incoming commit closes every window an applier it affects would overwrite, and every window it
// influences; it leaves the others open. The reference is independent of the graph: an applier is
// affected when what it deploys differs between the checkout and the replayed tip (a held one), or
// always (an unheld one), and it overwrites a window that writes an object it deploys before or after
// the replay; a commit influences a window when, replanned over the replayed tree, the window commits
// another change. The checkout may hold a write of the worker's own not pushed yet: the delta is the
// remote's alone, and the replay puts the write back on the new tip. That write mirrors live edits,
// so the cluster runs what the checkout deploys, and a move the write undoes or shadows changes
// nothing it runs. Two commits arriving before the worker looks are one delta.
func TestWindowPairGraph_IncomingCommitsCloseTheWindowsTheirAppliersOverwrite(t *testing.T) {
	if testing.Short() {
		t.Skip("plans every window over every tree of each scenario")
	}
	var stats incomingStats
	for seed := range uint64(modelScenarioCount(t)) {
		h := newPairHarness(t, modelTargets...)
		probe := appliedModelTree("")
		s := drawIncomingScenario(seed, slices.Sorted(maps.Keys(modelIncomingCommits(probe))))
		base := appliedModelTree(s.pin)
		s.modelScenario = h.withoutRefusedWindows(base, s.modelScenario, &modelStats{})
		h.modelIncomingAppliers(base, s, &stats)
	}
	t.Logf("scenarios %d (%d with a local commit, %d with two commits seen as one, %d inspections coarse); "+
		"windows %d: the reference closes %d, the graph closes %d and spares %d (%d of them in reach of an "+
		"applier the commit affects)", stats.scenarios, stats.locals, stats.coalesced, stats.coarse, stats.windows,
		stats.mustClose, stats.closed, stats.spared, stats.sparedBeyondReach)
	assert.Positive(t, stats.spared, "the graph must spare a window, or the model checks nothing")
	assert.Positive(t, stats.sparedBeyondReach, "the graph must spare a window beside an affected applier")
	assert.Positive(t, stats.locals, "the model must reach a local commit")
	assert.Positive(t, stats.coalesced, "the model must reach two commits seen as one")
	t.Logf("a move the publication found: the flush must close %d windows, %d of them pruned, %d of them in "+
		"what the move added to an applier", stats.flushMustClose, stats.flushPrunes, stats.flushGrows)
	assert.Positive(t, stats.flushPrunes, "the model must reach a flush whose apply prunes a window's object")
	// A move widens what an applier applies over a window by adding an object the window creates, at
	// a path of its own: one scenario in eight is that shape (widenedOverAWindow).
	assert.Positive(t, stats.flushGrows, "the model must reach a flush whose apply the move widened over a window")
}

// modelIncomingAppliers checks one scenario: every window the reference closes, the graph closes.
func (h pairHarness) modelIncomingAppliers(base plannedTree, s incomingScenario, stats *incomingStats) {
	after := h.incomingAfter(base, s, stats)
	checkout, replayed := h.withLocalCommit(base, after, s, stats)
	var windows []pairWindow
	for _, w := range s.windows {
		if _, err := h.plan(checkout, w.target, w.events); err == nil {
			windows = append(windows, w)
		}
	}
	if len(windows) == 0 {
		return
	}
	stats.scenarios++
	view := h.appliedViewOver(checkout, s.appliers)
	held, unheld := observedAppliers(s.appliers)
	delta := []incomingDelta{{
		from: depgraph.Diff(treeFiles(after), treeFiles(base)), to: depgraph.Diff(treeFiles(base), treeFiles(after)),
	}}
	in := inspectDeltas(view, delta, held, unheld)
	if in.coarse != "" {
		stats.coarse++
		h.t.Logf("seed %d: the inspection is coarse: %s", s.seed, in.coarse)
	}
	// The same move inspected once the checkout is on the new tip, the replay made: the appliers a
	// ForeignCommit goes to are decided then.
	h.checkAffected(checkout, replayed, s, in,
		inspectDeltas(h.appliedViewOver(replayed, s.appliers), delta, held, unheld))
	moved := map[string]bool{}
	for _, a := range s.appliers {
		moved[a.name] = !a.held || !maps.Equal(h.deployedBy(checkout, a), h.deployedBy(replayed, a))
	}
	for _, w := range windows {
		h.checkIncomingWindow(w, checkout, replayed, s, in, moved, stats)
	}
	h.checkFlushAfterReplay(windows, base, replayed, s, moved, stats)
}

// checkFlushAfterReplay checks the flush that follows when the publication finds the move instead:
// the checkout is replayed onto it, and each held applier the move affects is due for a
// ForeignCommit, last applied at the remote's tip before the move. Its apply of the replayed tip
// overwrites what it deploys there, and prunes what it deployed before the move: the flush's scope
// (the replayed view, and the commit applied last read over it, as flushScopeOf reads it) must close
// every window that writes one of those.
func (h pairHarness) checkFlushAfterReplay(windows []pairWindow, base, replayed plannedTree, s incomingScenario,
	moved map[string]bool, stats *incomingStats,
) {
	view := h.appliedViewOver(replayed, s.appliers)
	applied := view.graph.Candidate(depgraph.Diff(treeFiles(replayed), treeFiles(base)))
	for _, w := range windows {
		if _, err := h.plan(replayed, w.target, w.events); err != nil {
			continue
		}
		objects := eventObjects(lastWritePerObject(w.events))
		touch := h.windowTouch(view, w)
		touch.objects = objects
		for _, a := range s.appliers {
			if !a.held || !moved[a.name] {
				continue
			}
			after, before := deploysAnyOf(h.deployedBy(replayed, a), objects),
				deploysAnyOf(h.deployedBy(base, a), objects)
			if !after && !before {
				continue
			}
			stats.flushMustClose++
			if !after {
				stats.flushPrunes++
			}
			if !before {
				stats.flushGrows++
			}
			scope := scopeOverGraphs(a.name, a.observed(), view.graph, applied)
			what, closes := scope.meets(touch)
			assert.True(h.t, closes,
				"the flush for %s leaves %s open, which its apply overwrites (deployed after the move: %v, "+
					"before: %v), in %s (%s)", a.name, w.name, after, before, s, what)
		}
	}
}

// incomingAfter is the remote's tree once the scenario's commits arrived, one after another.
func (h pairHarness) incomingAfter(base plannedTree, s incomingScenario, stats *incomingStats) plannedTree {
	commits := modelIncomingCommits(base)
	for name, tree := range commits {
		commits[name] = quoteY(tree)
	}
	after := base
	for _, name := range s.commits {
		after = applyChanges(after, depgraph.Diff(treeFiles(base), treeFiles(commits[name])))
	}
	if len(s.commits) > 1 {
		stats.coalesced++
	}
	return after
}

// withLocalCommit is the checkout before the move and the tree its replay leaves after it: with the
// scenario's local write committed on each, when both plan it.
func (h pairHarness) withLocalCommit(base, after plannedTree, s incomingScenario, stats *incomingStats) (
	plannedTree, plannedTree,
) {
	if s.local == nil {
		return base, after
	}
	local, errLocal := h.plan(base, s.local.target, []Event{s.local.event})
	replay, errReplay := h.plan(after, s.local.target, []Event{s.local.event})
	if errLocal != nil || errReplay != nil {
		return base, after
	}
	stats.locals++
	return local.tree, replay.tree
}

// observedAppliers is the scenario's appliers as a worker hands them to an inspection.
func observedAppliers(appliers []modelApplier) (map[ApplierClaimRef]*depgraph.Applier, []depgraph.Applier) {
	held := map[ApplierClaimRef]*depgraph.Applier{}
	var unheld []depgraph.Applier
	for _, a := range appliers {
		observed := a.observed()
		if a.held {
			held[a.claim()] = &observed
		} else {
			unheld = append(unheld, observed)
		}
	}
	return held, unheld
}

// checkAffected checks that each inspection affects every held applier whose deployment the move
// changes: what it deploys in the checkout, whose local commit mirrors live edits the cluster runs
// already, against what it deploys once the replay put that commit on the move. A move whose change
// the local commit undoes, or shadows, asks nothing of the applier.
func (h pairHarness) checkAffected(checkout, replayed plannedTree, s incomingScenario, inspections ...*inspection) {
	for _, a := range s.appliers {
		if !a.held || maps.Equal(h.deployedBy(checkout, a), h.deployedBy(replayed, a)) {
			continue
		}
		for _, in := range inspections {
			assert.True(h.t, in.affects(a.claim()),
				"the graph does not affect %s, whose deployment the commits change, in %s", a.name, s)
		}
	}
}

// checkIncomingWindow checks one window: when the reference closes it, the graph does.
func (h pairHarness) checkIncomingWindow(w pairWindow, checkout, replayed plannedTree, s incomingScenario,
	in *inspection, moved map[string]bool, stats *incomingStats,
) {
	stats.windows++
	objects := eventObjects(lastWritePerObject(w.events))
	var overwrittenBy []string
	for _, a := range s.appliers {
		if moved[a.name] && (deploysAnyOf(h.deployedBy(checkout, a), objects) ||
			deploysAnyOf(h.deployedBy(replayed, a), objects)) {
			overwrittenBy = append(overwrittenBy, a.name)
		}
	}
	ref := h.incoming(checkout, replayed, w)
	must := len(overwrittenBy) > 0 || ref.influenced()
	touch := h.windowTouch(h.appliedViewOver(checkout, s.appliers), w)
	touch.objects = objects
	why, closes := in.closes(touch)
	switch {
	case must:
		stats.mustClose++
	case !closes && len(in.held)+len(in.unheld) > 0:
		stats.sparedBeyondReach++
	}
	if closes {
		stats.closed++
	} else {
		stats.spared++
	}
	assert.True(h.t, closes || !must,
		"the graph leaves %s open, which the reference closes (overwritten by %v; %v) in %s (graph: %s)",
		w.name, overwrittenBy, ref, s, why)
}

// applyChanges is tree with changes made.
func applyChanges(tree plannedTree, changes []depgraph.FileChange) plannedTree {
	out := maps.Clone(tree)
	for _, c := range changes {
		if c.Removed {
			delete(out, c.Path)
			continue
		}
		out[c.Path] = c.Content
	}
	return out
}

// TestWindowPairGraph_AMoveTheLocalCommitUndoesAsksNothingOfItsApplier: a move changes what an
// applier deploys between the remote's two tips, but the worker's local commit, which mirrors a live
// edit the cluster runs already, undoes or shadows that change once it is replayed onto the move.
// What the applier deploys does not differ between the checkout and the replayed tip, so the move
// asks nothing of it, and the reference does not require it. The graph spares the applier where it
// can tell, and affects it otherwise. Both are the shapes the
// model's reference once got wrong by comparing the remote's tips.
func TestWindowPairGraph_AMoveTheLocalCommitUndoesAsksNothingOfItsApplier(t *testing.T) {
	for _, tc := range []struct {
		name, local, commit, applier string
		// spared says the graph sees it too; where it does not, it affects the applier, which costs
		// an apply and is never narrower than the reference.
		spared bool
	}{
		{"a local delete of what the move changes", "web delete two", "web two huge", "web", true},
		{"a local overlay pin over the base tag the move changes", "overlay 6.3.0", "base tag 6.5.0", "frontend",
			false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPairHarness(t, modelTargets...)
			base := appliedModelTree("")
			i := slices.IndexFunc(modelAlphabet(), func(w modelWrite) bool { return w.name == tc.local })
			require.GreaterOrEqual(t, i, 0)
			local := modelAlphabet()[i]
			s := incomingScenario{local: &local, commits: []string{tc.commit}, appliers: modelAppliers[:3]}
			var stats incomingStats
			after := h.incomingAfter(base, s, &stats)
			checkout, replayed := h.withLocalCommit(base, after, s, &stats)
			require.Equal(t, 1, stats.locals, "both trees plan the local write")
			a := modelAppliers[slices.IndexFunc(modelAppliers, func(m modelApplier) bool { return m.name == tc.applier })]

			assert.False(t, maps.Equal(h.deployedBy(base, a), h.deployedBy(after, a)),
				"the move changes what the applier deploys from the remote's tips")
			assert.True(t, maps.Equal(h.deployedBy(checkout, a), h.deployedBy(replayed, a)),
				"and nothing the cluster runs once the local commit is replayed onto it")
			held, unheld := observedAppliers(s.appliers)
			delta := []incomingDelta{{
				from: depgraph.Diff(treeFiles(after), treeFiles(base)),
				to:   depgraph.Diff(treeFiles(base), treeFiles(after)),
			}}
			in := inspectDeltas(h.appliedViewOver(checkout, s.appliers), delta, held, unheld)
			require.Empty(t, in.coarse)
			assert.Equal(t, !tc.spared, in.affects(a.claim()), "whether the graph affects %s", a.name)
		})
	}
}
