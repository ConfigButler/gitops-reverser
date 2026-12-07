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
)

// A randomized model of open windows, checked against processing every write in arrival order
// (docs/future/spike-2-0-dependency-graph.md, "Window selection and the window model"). It is the
// gate for window admission from the graph (step 3 of docs/future/dependency-graph-in-production.md).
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
type modelScenario struct {
	seed    uint64
	pin     string
	windows []pairWindow
	queue   []queueStep
}

func (s modelScenario) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d, overlay pin %q:", s.seed, s.pin)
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
	sets, setsComposed                             int
	incoming, incomingSkipped                      int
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
		s := drawScenario(seed)
		h := newPairHarness(t, modelTargets...)
		base := graphModelTree(s.pin)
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
	out := modelScenario{seed: s.seed, pin: s.pin, queue: subQueue(s.queue, keep)}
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
