// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// Change coverage over the whole corpus: docs/future/spike-2-0-dependency-graph.md, "Change
// coverage over the corpus".
//
// For every fixture and every generated mutation, the output model (simulation_test.go) computes
// what the tree deploys before and after the change, and the graphs of both revisions say what the
// change reaches. Every output that changed must be covered: its own node reached, or a gap
// reached (the caller then checks in full). The model is written apart from the graph, so a
// mistake the graph makes is not repeated by the check.
//
// The same run measures what the graph gives up for that safety: the outputs it would re-check
// although they did not change.

// output is one thing a tree deploys: its value, compared before and after a change.
type output struct {
	value string
}

// outputSet is what one tree deploys, keyed as simulation_test.go describes.
type outputSet map[string]output

// coverNode is the graph node whose reach covers a change to an output: the rendered object, the
// build of a failed render, the object as a deployer applies it, or the deployer that failed. An
// unobserved output has none: only a gap covers it.
func coverNode(key string) string {
	kind, rest, _ := strings.Cut(key, ":")
	switch {
	case kind == "rendered" && strings.HasSuffix(rest, "|!error"):
		return string(KindBuild) + ":" + strings.TrimSuffix(rest, "|!error")
	case kind == "rendered":
		return key
	case kind == "deployed" && strings.HasSuffix(rest, "|!error"):
		return string(KindDeployer) + ":" + strings.TrimSuffix(rest, "|!error")
	case kind == "deployed":
		return string(KindApplied) + ":" + rest
	}
	return ""
}

// producerNodes are the nodes that make an output: its producer (producerNode), and for a
// deployed or unobserved output every deployer above it in its chain. A gap at a deployer is
// about everything deployed beneath it, which the graph may not even name.
func producerNodes(key string) []string {
	p := producerNode(key)
	out := []string{p}
	chain, isDeployer := strings.CutPrefix(p, string(KindDeployer)+":")
	for isDeployer {
		i := strings.LastIndex(chain, " > ")
		if i < 0 {
			break
		}
		chain = chain[:i]
		out = append(out, string(KindDeployer)+":"+chain)
	}
	return out
}

// producerNode is the node that makes an output: the deployer of a deployed or unobserved
// output (an unrendered chart for an unobserved chart), the build of a rendered one. A gap at it
// is about every output it makes, those the graph cannot even name included.
func producerNode(key string) string {
	kind, rest, _ := strings.Cut(key, ":")
	switch kind {
	case "deployed":
		chain, _, _ := strings.Cut(rest, "|")
		return string(KindDeployer) + ":" + chain
	case "rendered":
		dir, _, _ := strings.Cut(rest, "|")
		return string(KindBuild) + ":" + dir
	case "unobserved":
		if strings.HasPrefix(rest, "chart:") {
			return rest
		}
		return string(KindDeployer) + ":" + rest
	}
	return ""
}

// recheckNode is the node whose reach re-checks an output: its cover node, or for an unobserved
// output, its deployer.
func recheckNode(key string) string {
	if chain, ok := strings.CutPrefix(key, "unobserved:"); ok {
		return string(KindDeployer) + ":" + chain
	}
	return coverNode(key)
}

// oracleRenderOptions is how the oracle tells a build file from a Flux Kustomization saved as
// kustomization.yaml: by its apiVersion, the way kustomize-controller would never mistake one.
func oracleRenderOptions() manifestanalyzer.TreeRenderOptions {
	return manifestanalyzer.TreeRenderOptions{NotABuild: func(_ string, content []byte) bool {
		var head struct {
			APIVersion string `json:"apiVersion"`
		}
		_ = yaml.Unmarshal(content, &head)
		return strings.HasPrefix(head.APIVersion, groupFluxKustomize+"/")
	}}
}

func canonical(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "unmarshalable: " + err.Error()
	}
	return string(raw)
}

// coverageClass sorts one mutation's result.
type coverageClass string

const (
	classMissed   coverageClass = "missed"   // a changed output the graph does not cover
	classFallback coverageClass = "fallback" // the change reaches a gap of the tree: the caller checks in full
	classBreaks   coverageClass = "breaks"   // the change opens a gap itself: a build or binding it breaks
	classExact    coverageClass = "exact"    // every output re-checked changed
	classWidened  coverageClass = "widened"  // some output re-checked did not change
	classNone     coverageClass = "none"     // nothing changed and nothing is re-checked
)

// mutationResult is what one mutation of one fixture observed.
type mutationResult struct {
	name  string
	class coverageClass
	// changed are the outputs that changed; rechecked the outputs of the tree before that the
	// graph's reach covers; missed the changed outputs it does not, and no reached gap is about;
	// excused the changed outputs it does not cover that a reached gap is about.
	changed, rechecked, missed, excused []string
	// gap is the first gap a fallback reached: why the graph could not answer.
	gap string
	// updateDiff is how the graph Apply builds from the graph before differs from New's.
	updateDiff []string
	// rootsMissed are the changed rendered outputs whose build RootsSettled does not name while it
	// answers complete: what the writer's render check would not compare.
	rootsMissed []string
	// mispredicted is every object AppliedOf predicts that the model does not deploy as predicted.
	mispredicted []string
}

func (r *mutationResult) extra() int {
	n := 0
	for _, o := range r.rechecked {
		if !slices.Contains(r.changed, o) {
			n++
		}
	}
	return n
}

func (r *mutationResult) unobserved() bool {
	for _, o := range r.changed {
		if strings.HasPrefix(o, "unobserved:") {
			return true
		}
	}
	return false
}

// measureMutation applies one mutation and compares the model's outputs with the graph's reach.
//
// It measures two traversals of the same change: Reach, and Settle, which stops at what the
// re-render shows unchanged. The second result is Settle's.
func measureMutation(g *Graph, before outputSet, beforeFiles []manifestedit.FileContent, m mutation,
	opts Options,
) (mutationResult, mutationResult, bool) {
	tree, ok := m.apply(treeOf(beforeFiles))
	if !ok {
		return mutationResult{}, mutationResult{}, false
	}
	afterFiles := filesOf(tree)
	after := oracleOutputs(afterFiles, opts.SelfURLs)
	gAfter := New(afterFiles, opts)
	changed := changedNodes(beforeFiles, afterFiles)

	reachedIDs, gaps := Reach(changed, g, gAfter)
	r := mutationResult{name: m.name}
	r.compare(before, after, attribute(gaps, g, gAfter), setOf(reachedIDs))
	r.classify(g.GapsReached(reachedIDs), gaps)

	r.updateDiff = graphDiff(g.Apply(Diff(beforeFiles, afterFiles)), gAfter)
	r.mispredicted = checkPredictions(1, scenarioExpect{}, gAfter, after)

	settledIDs, _, settleGaps := Settle(changed, g, gAfter)
	s := mutationResult{name: m.name}
	s.compare(before, after, attribute(settleGaps, g, gAfter), setOf(settledIDs))
	s.classify(g.GapsReached(settledIDs), settleGaps)
	s.rootsMissed = rootsMissed(s.changed, RootsSettled(changed, g, gAfter))
	return r, s, true
}

// rootsMissed are the changed rendered outputs whose build roots does not name. An incomplete
// answer names every root, and misses nothing.
func rootsMissed(changed []string, roots Answer) []string {
	if !roots.Complete() {
		return nil
	}
	var out []string
	for _, key := range changed {
		rest, rendered := strings.CutPrefix(key, "rendered:")
		if !rendered {
			continue
		}
		dir, _, _ := strings.Cut(rest, "|")
		if !slices.Contains(roots.Items, dir) {
			out = append(out, key)
		}
	}
	return out
}

// compare records the outputs that changed, those the traversal does not cover, and those of the
// tree before that it re-checks.
//
// A reached gap means the caller checks in full, but only what the gap is about: a changed output
// the traversal does not cover is excused when a gap is attributed to it (gapAttribution), and
// counted in excused. A gap somewhere else in the repository excuses nothing: the caller's
// fallback is scoped (a GitTarget's roots, one window's admission), not the whole tree.
func (r *mutationResult) compare(before, after outputSet, gaps gapAttribution, reached map[string]struct{}) {
	for _, key := range sortedKeys(mergeOutputKeys(before, after)) {
		b, inBefore := before[key]
		a, inAfter := after[key]
		if inBefore && inAfter && a.value == b.value {
			continue
		}
		r.changed = append(r.changed, key)
		if _, ok := reached[coverNode(key)]; coverNode(key) != "" && ok {
			continue
		}
		if gaps.coversAny(append(producerNodes(key), recheckNode(key))...) {
			r.excused = append(r.excused, key)
			continue
		}
		r.missed = append(r.missed, key)
	}
	for _, key := range sortedKeys(before) {
		if _, ok := reached[recheckNode(key)]; ok {
			r.rechecked = append(r.rechecked, key)
		}
	}
}

// gapAttribution says which outputs the gaps a traversal reached are about.
type gapAttribution struct {
	gapNodes map[string]struct{}
	// downstream is everything the gap nodes reach, in either graph.
	downstream map[string]struct{}
	graphs     []*Graph
}

// attribute prepares the attribution of the gaps a traversal reached over the graphs it walked.
func attribute(gaps []Gap, graphs ...*Graph) gapAttribution {
	a := gapAttribution{gapNodes: map[string]struct{}{}, graphs: graphs}
	var nodes []string
	for _, g := range gaps {
		if _, seen := a.gapNodes[g.Node]; !seen {
			a.gapNodes[g.Node] = struct{}{}
			nodes = append(nodes, g.Node)
		}
	}
	if len(nodes) > 0 {
		down, _ := Reach(nodes, graphs...)
		a.downstream = setOf(down)
	}
	return a
}

// coversAny reports whether a gap is about any of the given nodes.
func (a gapAttribution) coversAny(nodes ...string) bool {
	for _, n := range nodes {
		if a.covers(n) {
			return true
		}
	}
	return false
}

// covers reports whether a gap is about the output whose node is given: the gap's node reaches it
// (an input the graph cannot read feeds it), or it reaches the gap's node (the deployer or build
// that makes it is the one the graph cannot compute).
func (a gapAttribution) covers(node string) bool {
	if node == "" || len(a.gapNodes) == 0 {
		return false
	}
	if _, ok := a.downstream[node]; ok {
		return true
	}
	down, _ := Reach([]string{node}, a.graphs...)
	for _, n := range down {
		if _, ok := a.gapNodes[n]; ok {
			return true
		}
	}
	return false
}

// classify sorts the result: existing are the gaps of the tree before the change that it reaches,
// gaps those of either revision.
func (r *mutationResult) classify(existing, gaps []Gap) {
	switch {
	case len(existing) > 0:
		r.gap = existing[0].Node
	case len(gaps) > 0:
		r.gap = gaps[0].Node
	}
	switch {
	case len(r.missed) > 0:
		r.class = classMissed
	case len(existing) > 0:
		r.class = classFallback
	case len(gaps) > 0:
		r.class = classBreaks
	case len(r.changed) == 0 && len(r.rechecked) == 0:
		r.class = classNone
	case r.extra() == 0:
		r.class = classExact
	default:
		r.class = classWidened
	}
}

func setOf(ids []string) map[string]struct{} {
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

func mergeOutputKeys(a, b outputSet) map[string]struct{} {
	set := map[string]struct{}{}
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	return set
}

// fixtureCoverage is one fixture's results, summed.
type fixtureCoverage struct {
	fixture string
	results []mutationResult
	// settled are the same mutations traversed with Settle.
	settled []mutationResult
}

func (f fixtureCoverage) count(c coverageClass) int {
	n := 0
	for _, r := range f.results {
		if r.class == c {
			n++
		}
	}
	return n
}

func (f fixtureCoverage) changedAny() int {
	n := 0
	for _, r := range f.results {
		if len(r.changed) > 0 {
			n++
		}
	}
	return n
}

func (f fixtureCoverage) extra() (int, int) {
	extra, rechecked := 0, 0
	for _, r := range f.results {
		extra += r.extra()
		rechecked += len(r.rechecked)
	}
	return extra, rechecked
}

// TestCorpusCoverage generates every mutation of every fixture and requires every changed output
// covered. The summary, internal/depgraph/testdata/corpus-coverage.md, is the precision the graph
// gives up.
func TestCorpusCoverage(t *testing.T) {
	if testing.Short() {
		t.Skip("renders every fixture once per mutation")
	}
	root := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts")
	dirs := fixtureDirs(t, root)
	all := make([]fixtureCoverage, len(dirs))
	t.Run("fixtures", func(t *testing.T) {
		for i, dir := range dirs {
			rel, err := filepath.Rel(root, dir)
			require.NoError(t, err)
			rel = filepath.ToSlash(rel)
			files, err := ReadTreeFiles(os.DirFS(dir))
			require.NoError(t, err)
			t.Run(rel, func(t *testing.T) {
				t.Parallel()
				fc := coverFixture(t, rel, files, Options{SelfURLs: corpusSelfURLs})
				all[i] = fc
				for i, r := range fc.results {
					assert.Empty(t, r.missed, "%s: changed outputs the graph does not cover", r.name)
					assert.Empty(t, fc.settled[i].missed, "%s: a node settled although its output changed", r.name)
					assert.Empty(t, fc.settled[i].rootsMissed, "%s: changed outputs in a root not compared", r.name)
					assert.Empty(t, r.updateDiff, "%s: Apply differs from New", r.name)
					assert.Empty(t, r.mispredicted, "%s: a predicted object is not what the model deploys", r.name)
				}
			})
		}
	})
	checkGolden(t, filepath.Join("testdata", "corpus-coverage.md"), corpusCoverageSummary(all))
}

func coverFixture(t *testing.T, rel string, files []manifestedit.FileContent, opts Options) fixtureCoverage {
	t.Helper()
	g := New(files, opts)
	before := oracleOutputs(files, opts.SelfURLs)
	fc := fixtureCoverage{fixture: rel}
	for _, m := range append(generateMutations(treeOf(files)), deployerMutations(files)...) {
		if r, settled, ok := measureMutation(g, before, files, m, opts); ok {
			fc.results = append(fc.results, r)
			fc.settled = append(fc.settled, settled)
		}
	}
	return fc
}

func corpusCoverageSummary(all []fixtureCoverage) []byte {
	var b strings.Builder
	b.WriteString("# Change coverage over the corpus\n\n")
	b.WriteString("Generated by `TestCorpusCoverage`. Every fixture of the\n")
	b.WriteString("[layout corpus](../../../test/fixtures/gitops-layouts/README.md) is changed in every way the\n")
	b.WriteString(
		"generator knows, one change at a time, and the output model computes what the tree deploys before and after.\n",
	)
	b.WriteString("Each mutation is one of:\n\n")
	b.WriteString("- exact: the graph re-checks only outputs that changed;\n")
	b.WriteString("- widened: it also re-checks outputs that did not change, the precision it gives up;\n")
	b.WriteString("- fallback: the change reaches a gap the tree already had, and the caller checks in full;\n")
	b.WriteString("- breaks: the change opens a gap itself, such as a build that no longer builds, and the\n")
	b.WriteString("  caller checks in full;\n")
	b.WriteString("- none: nothing changed and nothing is re-checked;\n")
	b.WriteString("- missed: an output changed that the graph does not cover. The test fails on any.\n\n")
	b.WriteString("Re-checked without change counts outputs, summed over the fixture's mutations. A failing\n")
	b.WriteString("run names each mutation that missed.\n\n")
	b.WriteString("| Fixture | Mutations | Changed an output | Exact | Widened | Fallback | Breaks | None | Missed | " +
		"Unobserved | Re-checked without change |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	var total fixtureCoverage
	for _, fc := range all {
		writeCoverageRow(&b, fmt.Sprintf("[%s](%s.md)", fc.fixture, fc.fixture), fc)
		total.results = append(total.results, fc.results...)
	}
	writeCoverageRow(&b, "**Total**", total)
	var settledTotal fixtureCoverage
	for _, fc := range all {
		settledTotal.results = append(settledTotal.results, fc.settled...)
	}
	writeCoverageRow(&b, "Total, settled by re-rendering", settledTotal)
	b.WriteString("\nThe settled row traverses the same mutations with `Settle`: the reached builds are rendered in\n")
	b.WriteString("both revisions, and the walk stops at every object that came out the same. A settled object\n")
	b.WriteString("whose output changed would be a miss. Unobserved counts the mutations that changed an output\n")
	b.WriteString("the model does not compute (a chart, a ResourceSet): only a fallback may cover those.\n")
	return []byte(b.String())
}

func writeCoverageRow(b *strings.Builder, label string, fc fixtureCoverage) {
	extra, rechecked := fc.extra()
	unobserved := 0
	for _, r := range fc.results {
		if r.unobserved() {
			unobserved++
		}
	}
	fmt.Fprintf(b, "| %s | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d of %d |\n", label, len(fc.results),
		fc.changedAny(), fc.count(classExact), fc.count(classWidened), fc.count(classFallback),
		fc.count(classBreaks), fc.count(classNone), fc.count(classMissed), unobserved, extra, rechecked)
}
