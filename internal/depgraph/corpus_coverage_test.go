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

// Change coverage over the whole corpus: docs/future/spike-2-0-dependency-graph.md, Next items 1
// and 2.
//
// For every fixture and every generated mutation, the oracle renders the tree before and after
// the change, and the graph of the tree before it says what the change reaches. Every output that
// changed must be covered: reached itself, or through the build or the deployer that produces it,
// or through a gap (the caller then checks in full). The oracle is written apart from the graph:
// it renders every build kustomize can build, and models what each deployer applies
// (deployer_oracle_test.go), so a mistake the graph makes is not repeated by the check.
//
// The same run measures what the graph gives up for that safety: the outputs it would re-check
// although they did not change.

// output is one thing a tree deploys, with the graph nodes whose reach covers a change to it.
type output struct {
	value string
	// covers are nodes any of which, reached, covers a change to this output: the rendered object
	// itself, the build that renders it, the document a deployer applies.
	covers []string
	// deployer is the deployer that applies it, when one does; reaching the deployer's own
	// definition (not merely what it applies) covers it too.
	deployer string
}

// outputSet is what one tree deploys, keyed "rendered:<dir>|<kind>|<ns>|<name>" for what a build
// produces and "applied:<deployer>|<kind>|<ns>|<name>" for what a deployer applies. A build that
// fails is one output, "rendered:<dir>|!error", whose value is the error.
type outputSet map[string]output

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

// oracleOutputs renders every build target of the tree, and what every deployer applies.
func oracleOutputs(files []manifestedit.FileContent, selfURLs []string) outputSet {
	out := outputSet{}
	r := manifestanalyzer.NewTreeRenderer(files, oracleRenderOptions())
	builds := map[string][]renderedObject{}
	render := func(dir string) []renderedObject {
		if objs, done := builds[dir]; done {
			return objs
		}
		objs := oracleRender(r, dir, out)
		builds[dir] = objs
		return objs
	}
	for _, dir := range r.RenderTargets() {
		render(dir)
	}
	addDeployerOutputs(files, selfURLs, r.Builds(), render, out)
	return out
}

// renderedObject is an object a build produced, with its key.
type renderedObject struct {
	key   string
	value map[string]any
}

// oracleRender renders one directory into out and returns its objects. A build that fails adds
// its error as an output.
func oracleRender(r *manifestanalyzer.TreeRenderer, dir string, out outputSet) []renderedObject {
	build := string(KindBuild) + ":" + dir
	objects, err := r.RenderWith(dir, nil)
	if err != nil {
		out[string(KindRendered)+":"+dir+"|!error"] = output{value: err.Error(), covers: []string{build}}
		return nil
	}
	objs := make([]renderedObject, 0, len(objects))
	for _, ro := range objects {
		key := string(KindRendered) + ":" + renderedKey(dir, ro.Object)
		out[key] = output{value: canonical(ro.Object.Object), covers: []string{key, build}}
		objs = append(objs, renderedObject{key: key, value: ro.Object.Object})
	}
	return objs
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
	// graph's reach covers; missed the changed outputs it does not.
	changed, rechecked, missed []string
	// gap is the first gap a fallback reached: why the graph could not answer.
	gap string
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

// measureMutation applies one mutation and compares the oracle's outputs with the graph's reach.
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
	changed := ChangedNodes(beforeFiles, afterFiles)

	reachedIDs, gaps := Reach(changed, g, gAfter)
	reached := setOf(reachedIDs)
	spec := definitionsReached(reached, g, gAfter)
	r := mutationResult{name: m.name}
	r.compare(before, after, len(gaps) > 0, func(o output) bool { return o.coveredBy(reached, spec) })
	r.classify(g.GapsReached(reachedIDs), gaps)

	settledIDs, _, settleGaps := Settle(changed, g, gAfter)
	settledReach := setOf(settledIDs)
	settledSpec := definitionsReached(settledReach, g, gAfter)
	known := func(id string) bool { _, a := g.Nodes[id]; _, b := gAfter.Nodes[id]; return a || b }
	s := mutationResult{name: m.name}
	s.compare(before, after, len(settleGaps) > 0, func(o output) bool {
		return o.coveredSettled(settledReach, settledSpec, known)
	})
	s.classify(g.GapsReached(settledIDs), settleGaps)
	return r, s, true
}

// coveredSettled is coveredBy after the re-render rule. A build's outputs were each compared, so
// reaching the build covers an output only when the graphs hold no node for the output itself;
// otherwise the output's own node must be reached, and not settled.
func (o output) coveredSettled(reached, spec map[string]struct{}, known func(string) bool) bool {
	ownNode := false
	for _, c := range o.covers {
		if !strings.HasPrefix(c, string(KindBuild)+":") && known(c) {
			ownNode = true
		}
	}
	for _, c := range o.covers {
		if strings.HasPrefix(c, string(KindBuild)+":") && ownNode {
			continue
		}
		if _, ok := reached[c]; ok {
			return true
		}
	}
	if o.deployer != "" {
		if _, ok := spec[o.deployer]; ok {
			return true
		}
	}
	return false
}

// compare records the outputs that changed, those the traversal does not cover, and those of the
// tree before that it re-checks. With a gap reached, nothing is missed: the caller checks in full.
func (r *mutationResult) compare(before, after outputSet, fallback bool, covered func(output) bool) {
	for _, key := range sortedKeys(mergeOutputKeys(before, after)) {
		b, inBefore := before[key]
		a, inAfter := after[key]
		if inBefore && inAfter && a.value == b.value {
			continue
		}
		r.changed = append(r.changed, key)
		o := b
		if !inBefore {
			o = a
		}
		if !fallback && !covered(o) {
			r.missed = append(r.missed, key)
		}
	}
	for _, key := range sortedKeys(before) {
		if covered(before[key]) {
			r.rechecked = append(r.rechecked, key)
		}
	}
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

// coveredBy reports whether a change to the output is covered by what the graph reaches: any of
// its cover nodes, or the definition of the deployer that applies it.
func (o output) coveredBy(reached, spec map[string]struct{}) bool {
	for _, c := range o.covers {
		if _, ok := reached[c]; ok {
			return true
		}
	}
	if o.deployer != "" {
		if _, ok := spec[o.deployer]; ok {
			return true
		}
	}
	return false
}

// definitionsReached lists the deployers whose definition the change reaches: the document that
// declares one (or that document as a build renders it), or an input it reads, such as its
// source or a cluster object. A deployer reached only through what it applies, or through a build
// or a directory it applies, has changed content, not a changed definition: what it applies is
// then covered object by object, never wholesale.
func definitionsReached(reached map[string]struct{}, graphs ...*Graph) map[string]struct{} {
	out := map[string]struct{}{}
	for _, g := range graphs {
		for _, e := range g.Edges {
			if g.Nodes[e.To] != KindDeployer || (e.Kind != EdgeProduces && e.Kind != EdgeReads) {
				continue
			}
			if _, ok := reached[e.From]; ok {
				out[e.To] = struct{}{}
			}
		}
	}
	return out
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
// covered. One export per fixture lists each mutation's result, and a summary beside them,
// internal/depgraph/testdata/coverage/corpus.md, is the precision the graph gives up.
func TestCorpusCoverage(t *testing.T) {
	if testing.Short() {
		t.Skip("renders every fixture once per mutation")
	}
	root := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts")
	dirs := dirsAtDepth(t, root, 2)
	all := make([]fixtureCoverage, len(dirs))
	structure := make([]fixtureCoverage, len(dirs))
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
				}
				checkGolden(t, filepath.Join("testdata", "coverage", "corpus", rel+".txt"), mutationExport(fc))
			})
			// The graph without renders must be as safe, if less precise.
			t.Run(rel+"/structure-only", func(t *testing.T) {
				t.Parallel()
				fc := coverFixture(t, rel, files, Options{SelfURLs: corpusSelfURLs, StructureOnly: true})
				structure[i] = fc
				for _, r := range fc.results {
					assert.Empty(t, r.missed, "%s: changed outputs the structure-only graph does not cover", r.name)
				}
			})
		}
	})
	checkGolden(t, filepath.Join("testdata", "coverage", "corpus.md"), corpusCoverageSummary(all, structure))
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

// mutationExport lists one fixture's mutations, one line each, with what each changed and what
// the graph re-checks.
func mutationExport(fc fixtureCoverage) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# change coverage: %s\n", fc.fixture)
	b.WriteString("# class changed rechecked extra | settled: class rechecked extra | mutation\n")
	for i, r := range fc.results {
		s := fc.settled[i]
		fmt.Fprintf(&b, "%-8s %7d %9d %5d | %-8s %9d %5d | %s\n", r.class, len(r.changed), len(r.rechecked),
			r.extra(), s.class, len(s.rechecked), s.extra(), r.name)
		if r.gap != "" {
			fmt.Fprintf(&b, "  gap at: %s\n", r.gap)
		}
		for _, m := range append(r.missed, s.missed...) {
			fmt.Fprintf(&b, "  missed: %s\n", m)
		}
	}
	return []byte(b.String())
}

func corpusCoverageSummary(all, structure []fixtureCoverage) []byte {
	var b strings.Builder
	b.WriteString("# Change coverage over the corpus\n\n")
	b.WriteString("Generated by `TestCorpusCoverage`. Every fixture of the\n")
	b.WriteString("[layout corpus](../../../../test/fixtures/gitops-layouts/README.md) is changed in every way the\n")
	b.WriteString("generator knows, one change at a time, and every root and deployer is rendered before and after.\n")
	b.WriteString("Each mutation is one of:\n\n")
	b.WriteString("- exact: the graph re-checks only outputs that changed;\n")
	b.WriteString("- widened: it also re-checks outputs that did not change, the precision it gives up;\n")
	b.WriteString("- fallback: the change reaches a gap the tree already had, and the caller checks in full;\n")
	b.WriteString("- breaks: the change opens a gap itself, such as a build that no longer builds, and the\n")
	b.WriteString("  caller checks in full;\n")
	b.WriteString("- none: nothing changed and nothing is re-checked;\n")
	b.WriteString("- missed: an output changed that the graph does not cover. The test fails on any.\n\n")
	b.WriteString("Re-checked without change counts outputs, summed over the fixture's mutations. Each fixture's\n")
	b.WriteString("mutations are listed in [corpus/](corpus/).\n\n")
	b.WriteString("| Fixture | Mutations | Changed an output | Exact | Widened | Fallback | Breaks | None | Missed | " +
		"Re-checked without change |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	var total fixtureCoverage
	for _, fc := range all {
		writeCoverageRow(&b, fmt.Sprintf("[%s](corpus/%s.txt)", fc.fixture, fc.fixture), fc)
		total.results = append(total.results, fc.results...)
	}
	writeCoverageRow(&b, "**Total**", total)
	var settledTotal fixtureCoverage
	for _, fc := range all {
		settledTotal.results = append(settledTotal.results, fc.settled...)
	}
	writeCoverageRow(&b, "Total, settled by re-rendering", settledTotal)
	var structureTotal fixtureCoverage
	for _, fc := range structure {
		structureTotal.results = append(structureTotal.results, fc.results...)
	}
	writeCoverageRow(&b, "Total, structure-only graph", structureTotal)
	b.WriteString("\nThe settled row traverses the same mutations with `Settle`: the reached builds are rendered in\n")
	b.WriteString("both revisions, and the walk stops at every object that came out the same. A settled object\n")
	b.WriteString("whose output changed would be a miss. The last row is the same run over graphs built with\n")
	b.WriteString("`Options.StructureOnly`: no renders, so every document reaches the whole build that reads it.\n")
	b.WriteString("Neither may miss anything.\n")
	return []byte(b.String())
}

func writeCoverageRow(b *strings.Builder, label string, fc fixtureCoverage) {
	extra, rechecked := fc.extra()
	fmt.Fprintf(b, "| %s | %d | %d | %d | %d | %d | %d | %d | %d | %d of %d |\n", label, len(fc.results),
		fc.changedAny(), fc.count(classExact), fc.count(classWidened), fc.count(classFallback),
		fc.count(classBreaks), fc.count(classNone), fc.count(classMissed), extra, rechecked)
}
