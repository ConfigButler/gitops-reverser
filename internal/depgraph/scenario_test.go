// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/tools/txtar"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Described scenarios: testdata/scenarios/<category>/<name>.txtar.
//
// A scenario is a tree, one or more commits to it, and what a reader expects each commit to do,
// written by hand. The output model (simulation_test.go) says what each commit actually changes;
// the graph says what it reaches. A scenario passes when all three agree:
//
//   - every "changed:" line names an output the model sees change, and no "unchanged:" line does:
//     the scenario tests what it says it tests, and the model agrees with the reader;
//   - every output that changed is covered by Reach and by Settle, or the commit reaches a gap;
//   - "fallback: yes" or "fallback: no" holds, and no output on an "unreached:" line is
//     re-checked by Settle: the precision the scenario promises;
//   - the graph Apply builds from the commit before equals the one New builds.
//
// The file format, with txtar's sections:
//
//	The first line is the title; the rest of the comment says what the scenario is about.
//	-- options --              self: <url> (one line per URL that addresses this tree)
//	-- <path> --               a file of the tree before the first commit
//	-- commit[ N]: <path> --   the file's content after commit N (1 when omitted)
//	-- delete[ N]: <path> --   the file is deleted in commit N
//	-- expect[ N] --           lines of "changed:", "unchanged:", "unreached:" (a substring of an
//	                           output key) and "fallback: yes|no"

// scenario is one parsed scenario file.
type scenario struct {
	name, title, about string
	self               []string
	tree               map[string]string
	commits            []scenarioCommit
}

type scenarioCommit struct {
	files   map[string]string
	deletes []string
	expect  scenarioExpect
	// about names a generated commit's mutation.
	about string
}

type scenarioExpect struct {
	changed, unchanged, unreached []string
	fallback                      string
}

// parseScenario reads one scenario file.
func parseScenario(name string, raw []byte) (scenario, error) {
	ar := txtar.Parse(raw)
	about := strings.TrimSpace(string(ar.Comment))
	title, rest, _ := strings.Cut(about, "\n")
	sc := scenario{
		name:  name,
		title: strings.TrimSpace(title),
		about: strings.TrimSpace(rest),
		tree:  map[string]string{},
	}
	for _, f := range ar.Files {
		if err := sc.section(f); err != nil {
			return sc, fmt.Errorf("%s: %w", name, err)
		}
	}
	if len(sc.commits) == 0 {
		return sc, fmt.Errorf("%s: no commit", name)
	}
	return sc, nil
}

// section reads one section of a scenario file into the scenario.
func (sc *scenario) section(f txtar.File) error {
	head, arg, hasArg := strings.Cut(f.Name, ":")
	kind, num, _ := strings.Cut(head, " ")
	n := 1
	if num != "" {
		var err error
		if n, err = strconv.Atoi(num); err != nil {
			return fmt.Errorf("section %q: %w", f.Name, err)
		}
	}
	arg = strings.TrimSpace(arg)
	switch {
	case f.Name == "options":
		for _, line := range strings.Split(string(f.Data), "\n") {
			if url, ok := strings.CutPrefix(strings.TrimSpace(line), "self:"); ok {
				sc.self = append(sc.self, strings.TrimSpace(url))
			}
		}
	case kind == "commit" && hasArg:
		sc.commit(n).files[arg] = string(f.Data)
	case kind == "delete" && hasArg:
		c := sc.commit(n)
		c.deletes = append(c.deletes, arg)
	case kind == "expect":
		e, err := parseExpect(string(f.Data))
		if err != nil {
			return err
		}
		sc.commit(n).expect = e
	default:
		sc.tree[f.Name] = string(f.Data)
	}
	return nil
}

// commit is commit n of the scenario, made when it is new.
func (sc *scenario) commit(n int) *scenarioCommit {
	for len(sc.commits) < n {
		sc.commits = append(sc.commits, scenarioCommit{files: map[string]string{}})
	}
	return &sc.commits[n-1]
}

func parseExpect(text string) (scenarioExpect, error) {
	var e scenarioExpect
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch {
		case !ok:
			return e, fmt.Errorf("expect line %q: want <key>: <value>", line)
		case key == "changed":
			e.changed = append(e.changed, value)
		case key == "unchanged":
			e.unchanged = append(e.unchanged, value)
		case key == "unreached":
			e.unreached = append(e.unreached, value)
		case key == "fallback" && (value == "yes" || value == "no"):
			e.fallback = value
		default:
			return e, fmt.Errorf("expect line %q: unknown", line)
		}
	}
	return e, nil
}

// commitResult is what one commit of a scenario observed.
type commitResult struct {
	changed, missed, rechecked, settled []string
	gaps                                []Gap
	class                               coverageClass
}

// runScenario plays a scenario and returns every way it fails, with what each commit observed.
func runScenario(sc scenario) ([]string, []commitResult) {
	var problems []string
	var results []commitResult
	fail := func(n int, format string, args ...any) {
		about := ""
		if c := sc.commits[n-1]; c.about != "" {
			about = " (" + c.about + ")"
		}
		problems = append(problems, fmt.Sprintf("commit %d%s: ", n, about)+fmt.Sprintf(format, args...))
	}
	opts := Options{SelfURLs: sc.self}
	tree := sc.tree
	files := coverageFiles(tree)
	g := New(files, opts)
	before := oracleOutputs(files, sc.self)
	for i, c := range sc.commits {
		n := i + 1
		tree = applyCommit(tree, c)
		afterFiles := coverageFiles(tree)
		after := oracleOutputs(afterFiles, sc.self)
		gAfter := New(afterFiles, opts)
		if diff := graphDiff(g.Apply(Diff(files, afterFiles)), gAfter); len(diff) > 0 {
			fail(n, "Apply differs from New:\n  %s", strings.Join(diff, "\n  "))
		}
		changedNodes := changedNodes(files, afterFiles)

		reached, reachGaps := Reach(changedNodes, g, gAfter)
		var r mutationResult
		r.compare(before, after, attribute(reachGaps, g, gAfter), setOf(reached))
		for _, m := range r.missed {
			fail(n, "Reach misses %s", m)
		}

		settledReach, settled, gaps := Settle(changedNodes, g, gAfter)
		var s mutationResult
		s.compare(before, after, attribute(gaps, g, gAfter), setOf(settledReach))
		s.classify(g.GapsReached(settledReach), gaps)
		for _, m := range s.missed {
			fail(n, "Settle misses %s", m)
		}
		results = append(results, commitResult{changed: s.changed, missed: s.missed, rechecked: s.rechecked,
			settled: settled, gaps: gaps, class: s.class})
		problems = append(problems, checkExpect(n, c.expect, s, len(gaps) > 0)...)
		g, files, before = gAfter, afterFiles, after
	}
	return problems, results
}

func checkExpect(n int, e scenarioExpect, s mutationResult, fallback bool) []string {
	var out []string
	match := func(keys []string, sub string) bool {
		return slices.ContainsFunc(keys, func(k string) bool { return strings.Contains(k, sub) })
	}
	for _, sub := range e.changed {
		if !match(s.changed, sub) {
			out = append(
				out,
				fmt.Sprintf("commit %d: expected a changed output matching %q; changed: %v", n, sub, s.changed),
			)
		}
	}
	for _, sub := range e.unchanged {
		if match(s.changed, sub) {
			out = append(out, fmt.Sprintf("commit %d: expected no changed output matching %q", n, sub))
		}
	}
	for _, sub := range e.unreached {
		if match(s.rechecked, sub) {
			out = append(
				out,
				fmt.Sprintf("commit %d: Settle re-checks an output matching %q, which must stay unreached", n, sub),
			)
		}
	}
	if e.fallback == "yes" && !fallback {
		out = append(out, fmt.Sprintf("commit %d: expected the commit to reach a gap", n))
	}
	if e.fallback == "no" && fallback {
		out = append(out, fmt.Sprintf("commit %d: expected no gap, the graph falls back", n))
	}
	return out
}

func applyCommit(tree map[string]string, c scenarioCommit) map[string]string {
	out := make(map[string]string, len(tree)+len(c.files))
	for p, s := range tree {
		out[p] = s
	}
	for p, s := range c.files {
		out[p] = s
	}
	for _, p := range c.deletes {
		delete(out, p)
	}
	return out
}

// graphDiff lists how two graphs differ: nodes, edges, gaps and fingerprints.
func graphDiff(a, b *Graph) []string {
	var out []string
	for _, id := range sortedKeys(mergeKinds(a.Nodes(), b.Nodes())) {
		if a.Nodes()[id] != b.Nodes()[id] {
			out = append(out, fmt.Sprintf("node %s: %q vs %q", id, a.Nodes()[id], b.Nodes()[id]))
		}
		if a.st.content.at(id) != b.st.content.at(id) {
			out = append(out, fmt.Sprintf("fingerprint of %s", id))
		}
	}
	ae, be := map[Edge]struct{}{}, map[Edge]struct{}{}
	for _, e := range a.Edges() {
		ae[e] = struct{}{}
	}
	for _, e := range b.Edges() {
		be[e] = struct{}{}
	}
	for e := range ae {
		if _, ok := be[e]; !ok {
			out = append(out, fmt.Sprintf("edge only incremental: %v", e))
		}
	}
	for e := range be {
		if _, ok := ae[e]; !ok {
			out = append(out, fmt.Sprintf("edge only fresh: %v", e))
		}
	}
	if fmt.Sprint(a.Gaps()) != fmt.Sprint(b.Gaps()) {
		out = append(out, fmt.Sprintf("gaps: %v vs %v", a.Gaps(), b.Gaps()))
	}
	slices.Sort(out)
	if len(out) > 20 {
		out = append(out[:20], fmt.Sprintf("... and %d more", len(out)-20))
	}
	return out
}

func mergeKinds(a, b map[string]NodeKind) map[string]struct{} {
	out := map[string]struct{}{}
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

// loadScenarios reads every scenario file under testdata/scenarios.
func loadScenarios(t testing.TB) []scenario {
	t.Helper()
	root := filepath.Join("testdata", "scenarios")
	var out []scenario
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".txtar" {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		sc, err := parseScenario(strings.TrimSuffix(filepath.ToSlash(rel), ".txtar"), raw)
		if err != nil {
			return err
		}
		out = append(out, sc)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// scenarioFolders says what each folder of scenarios is about. A scenario in a folder this does not
// describe fails TestScenarios.
var scenarioFolders = map[string]string{
	"kustomize-overlays":   "editing a base, an overlay, a patch or a transformer of a kustomize build",
	"kustomize-generators": "configMapGenerator and secretGenerator inputs, and generators that merge",
	"kustomize-replacements": "replacements copying one object's value into another, through overlays " +
		"and components",
	"flux-kustomization": "what a Flux Kustomization applies from its path, and what decides it",
	"flux-substitution":  "postBuild substitution: inline variables, sources in the tree, Flux's expressions",
	"flux-bootstrap":     "a cluster root that applies itself, its source and its targetNamespace",
	"argo-directory":     "an Argo CD directory source: which files it applies, and when it fails",
	"argo-source-type":   "how Argo CD decides whether a folder is a directory, a kustomization or a chart",
	"argo-app-of-apps":   "Applications that apply Applications",
	"outside-the-model":  "plugins, charts, remote bases, ResourceSets: a change reaching one falls back",
	"sequences":          "several commits in a row, each built from the graph before it",
}

// TestScenarios plays every described scenario, and writes what each commit did to
// internal/depgraph/testdata/scenarios/README.md.
func TestScenarios(t *testing.T) {
	scenarios := loadScenarios(t)
	if len(scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	results := make([][]commitResult, len(scenarios))
	for i, sc := range scenarios {
		folder, _, _ := strings.Cut(sc.name, "/")
		assert.Contains(t, scenarioFolders, folder, "%s: describe its folder in scenarioFolders", sc.name)
		t.Run(sc.name, func(t *testing.T) {
			problems, r := runScenario(sc)
			results[i] = r
			for _, p := range problems {
				t.Error(p)
			}
		})
	}
	checkGolden(t, filepath.Join("testdata", "scenarios", "README.md"), scenarioReport(scenarios, results))
}

// scenarioReport is the readable record of every scenario: what it is about, and per commit,
// what changed, what Settle re-checks, and whether the graph fell back.
func scenarioReport(scenarios []scenario, results [][]commitResult) []byte {
	var b strings.Builder
	b.WriteString("# Described scenarios\n\n")
	b.WriteString("Generated by `TestScenarios` from the `.txtar` files beside it. Each scenario is a tree, one or\n")
	b.WriteString("more commits, and a hand-written expectation; the output model says what each commit changes\n")
	b.WriteString("and the graph what it reaches. See `scenario_test.go` for the format and the rules.\n\n")
	b.WriteString("Per commit: the outputs that changed, the outputs `Settle` re-checks without a change (the\n")
	b.WriteString("precision given up), and the class (`exact`, `widened`, `fallback` when a gap the tree had is\n")
	b.WriteString("reached, `breaks` when the commit opens one, `none`).\n\n")
	b.WriteString("The scenarios are grouped by what a repository does:\n\n")
	for _, folder := range sortedKeys(scenarioFolders) {
		fmt.Fprintf(&b, "- `%s/`: %s\n", folder, scenarioFolders[folder])
	}
	b.WriteString("\n")
	b.WriteString("| Scenario | What it is about | Commit | Changed | Re-checked without change | Class |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- |\n")
	for i, sc := range scenarios {
		for n, r := range results[i] {
			name, title := "", ""
			if n == 0 {
				name = fmt.Sprintf("[%s](%s.txtar)", sc.name, sc.name)
				title = sc.title
			}
			extra := 0
			for _, o := range r.rechecked {
				if !slices.Contains(r.changed, o) {
					extra++
				}
			}
			fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %s |\n", name, title, n+1, len(r.changed), extra, r.class)
		}
	}
	return []byte(b.String())
}

// scenarioFiles turns a scenario's tree into files, for the other tests that play scenarios.
func scenarioFiles(tree map[string]string) []manifestedit.FileContent { return coverageFiles(tree) }
