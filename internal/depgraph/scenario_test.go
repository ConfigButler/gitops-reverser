// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/tools/txtar"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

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
// "unchanged:" and "unreached:" say different things. "unchanged:" is about the tree: the output
// model sees the output come out the same. "unreached:" is about the graph: the output is not in
// Settle's answer. Settle may still have visited it, rendered it again and stopped there because it
// came out the same (settled), so "unreached:" does not say the walk never visited it; no line
// does.
//
// The file format, with txtar's sections:
//
//	The first line is the title; the rest of the comment says what the scenario is about.
//	-- options --              self: <url> (one line per URL that addresses this tree)
//	                           applier: <Kind> <namespace>/<name> [path=<dir>] [unheld]: an applier
//	                           a cluster is observed to run from this tree (Options.Appliers)
//	-- runs --                 the objects of those appliers as their clusters run them, YAML
//	                           documents (Applier.Declaration), each for the applier of its kind,
//	                           name and path
//	-- <path> --               a file of the tree before the first commit
//	-- commit[ N]: <path> --   the file's content after commit N (1 when omitted)
//	-- delete[ N]: <path> --   the file is deleted in commit N
//	-- expect[ N] --           lines of "changed:", "unchanged:" (the model's answer), "unreached:"
//	                           (Settle's answer), each a substring of an output key, and
//	                           "fallback: yes|no"; about an applier of the options,
//	                           in the graph after the commit (<ns>/<name>@<path> picks one of two
//	                           appliers of one name by the path it was observed applying):
//	                           "bound: <Kind> <ns>/<name> -> <a
//	                           substring of a deployer it binds>", "unbound: <Kind> <ns>/<name>"
//	                           (it binds nothing, and Bind says so), and "applies: <Kind>
//	                           <ns>/<name> <folder> Applied|NotApplied|Unknown"; and about what a
//	                           deployer substitutes: "predicted: <file> <Kind>/<name> yes|no"
//	                           (AppliedOf predicts every deployer that applies the document, or
//	                           not); and about what the commit, as one arriving from the remote,
//	                           does to an applier of the options: "affected: <Kind> <ns>/<name>
//	                           yes|no|unknown" and "overwrites: <Kind> <ns>/<name> <a substring
//	                           of a node of its apply scope>"
//
// Every commit is also checked as an incoming one against the output model: an output that
// changes, deployed by a deployer an applier binds, is applied by an affected applier whose
// scope overwrites the object.

// scenario is one parsed scenario file.
type scenario struct {
	name, title, about string
	self               []string
	appliers           []Applier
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
	// bound, unbound and applies are about the appliers of the options, each line as written.
	bound, unbound, applies []string
	// predicted is about what AppliedOf predicts, each line as written.
	predicted []string
	// affected and overwrites are about what Incoming says of an applier, each line as written.
	affected, overwrites []string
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
		return sc.options(string(f.Data))
	case f.Name == "runs":
		return sc.runs(f.Data)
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

// options reads the options section: the URLs that address the tree, and the observed appliers.
func (sc *scenario) options(text string) error {
	for _, line := range strings.Split(text, "\n") {
		if url, ok := strings.CutPrefix(strings.TrimSpace(line), "self:"); ok {
			sc.self = append(sc.self, strings.TrimSpace(url))
		}
		if spec, ok := strings.CutPrefix(strings.TrimSpace(line), "applier:"); ok {
			a, err := parseApplier(spec)
			if err != nil {
				return err
			}
			sc.appliers = append(sc.appliers, a)
		}
	}
	return nil
}

// runs reads what the clusters run of the appliers named in the options.
func (sc *scenario) runs(text []byte) error {
	for _, doc := range bytes.Split(text, []byte("\n---\n")) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(doc, &obj.Object); err != nil {
			return fmt.Errorf("runs: %w", err)
		}
		ran := Applier{Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName(), Path: appliesDir(obj)}
		i := slices.IndexFunc(sc.appliers, func(a Applier) bool { return a.nodeKey() == ran.nodeKey() })
		if i < 0 {
			return fmt.Errorf("runs: no applier in the options is %s", ran.nodeKey())
		}
		sc.appliers[i].Declaration = DeclarationOf(obj)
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
		lists := map[string]*[]string{
			"changed": &e.changed, "unchanged": &e.unchanged, "unreached": &e.unreached,
			"bound": &e.bound, "unbound": &e.unbound, "applies": &e.applies, "predicted": &e.predicted,
			"affected": &e.affected, "overwrites": &e.overwrites,
		}
		switch {
		case !ok:
			return e, fmt.Errorf("expect line %q: want <key>: <value>", line)
		case lists[key] != nil:
			*lists[key] = append(*lists[key], value)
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
	opts := Options{SelfURLs: sc.self, Appliers: sc.appliers}
	tree := sc.tree
	files := coverageFiles(tree)
	g := New(files, opts)
	// The same tree as the operator reads it, each file named by its blob.
	store := newBlobStore()
	ofBlobs := store.graph(files, opts)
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
		named := store.named(Diff(files, afterFiles))
		if of := ofBlobs.ChangedNodes(named); !slices.Equal(of, changedNodes) {
			fail(n, "ChangedNodes of the blobs differs: %v, not %v", of, changedNodes)
		}
		ofBlobs = ofBlobs.Apply(named)
		if diff := graphDiff(ofBlobs, gAfter); len(diff) > 0 {
			fail(n, "the graph of the blobs differs from New:\n  %s", strings.Join(diff, "\n  "))
		}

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
		problems = append(problems, checkBindings(n, c.expect, gAfter)...)
		problems = append(problems, checkPredictions(n, c.expect, gAfter, after)...)
		problems = append(problems, checkIncoming(n, c.expect, Incoming(settledReach, g, gAfter), s.changed)...)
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

// parseApplier reads "<Kind> <namespace>/<name> [path=<dir>] [unheld]".
func parseApplier(spec string) (Applier, error) {
	fields := strings.Fields(spec)
	if len(fields) < 2 {
		return Applier{}, fmt.Errorf("applier %q: want <Kind> <namespace>/<name>", spec)
	}
	ns, name, ok := strings.Cut(fields[1], "/")
	if !ok {
		return Applier{}, fmt.Errorf("applier %q: want <namespace>/<name>", spec)
	}
	a := Applier{Kind: fields[0], Namespace: ns, Name: name, Held: true}
	for _, f := range fields[2:] {
		switch {
		case strings.HasPrefix(f, "path="):
			a.Path = strings.TrimPrefix(f, "path=")
		case f == "unheld":
			a.Held = false
		default:
			return Applier{}, fmt.Errorf("applier %q: unknown %q", spec, f)
		}
	}
	return a, nil
}

// namesApplier reports whether an expectation's applier, "<Kind> <ns>/<name>[@<path>]", names a: by
// kind, namespace and name, and by the path it was observed applying when the line gives one, which
// tells apart two appliers of one name.
func namesApplier(kind, ref string, a Applier) bool {
	ns, name, _ := strings.Cut(ref, "/")
	name, path, hasPath := strings.Cut(name, "@")
	return a.Kind == kind && a.Namespace == ns && a.Name == name && (!hasPath || cleanPath(a.Path) == cleanPath(path))
}

// checkBindings checks a commit's expectations about the appliers against the graph after it.
func checkBindings(n int, e scenarioExpect, g *Graph) []string {
	var out []string
	applier := func(kind, ref string) Applier {
		for _, a := range g.st.opts.Appliers {
			if namesApplier(kind, ref, a) {
				return a
			}
		}
		ns, name, _ := strings.Cut(ref, "/")
		name, path, _ := strings.Cut(name, "@")
		return Applier{Kind: kind, Namespace: ns, Name: name, Path: path}
	}
	for _, line := range e.bound {
		head, want, _ := strings.Cut(line, "->")
		fields := strings.Fields(head)
		b := g.Bind(applier(fields[0], fields[1]))
		want = strings.TrimSpace(want)
		if !slices.ContainsFunc(b.Deployers, func(d string) bool { return strings.Contains(d, want) }) {
			out = append(out, fmt.Sprintf("commit %d: expected %s to bind a deployer matching %q; it binds %v", n,
				strings.TrimSpace(head), want, b.Deployers))
		}
	}
	for _, line := range e.unbound {
		fields := strings.Fields(line)
		b := g.Bind(applier(fields[0], fields[1]))
		if len(b.Deployers) > 0 || b.Complete() {
			out = append(out, fmt.Sprintf("commit %d: expected %s to bind nothing, and Bind to say so; it binds %v, "+
				"unknown %v", n, line, b.Deployers, b.Unknown))
		}
	}
	for _, line := range e.applies {
		fields := strings.Fields(line)
		got := g.AppliesFolder(applier(fields[0], fields[1]), fields[2])
		if string(got.Verdict) != fields[3] {
			out = append(out, fmt.Sprintf("commit %d: expected %s %s to be %s for %s; it is %s (%s)", n,
				fields[0], fields[1], fields[3], fields[2], got.Verdict, got.Reason))
		}
	}
	return out
}

// checkPredictions checks the commit's "predicted:" lines, and that every object AppliedOf
// predicts is the object the output model deploys: Flux's own substitution decides what lands.
func checkPredictions(n int, e scenarioExpect, g *Graph, model outputSet) []string {
	out := predictionsAgainstModel(n, g, model)
	for _, line := range e.predicted {
		fields := strings.Fields(line)
		if got := predictedAnswer(g, fields[0], fields[1]); got != fields[2] {
			out = append(out, fmt.Sprintf("commit %d: expected %s %s predicted %s; it is %q", n, fields[0], fields[1],
				fields[2], got))
		}
	}
	return out
}

// predictionsAgainstModel lists every predicted object the model does not deploy as predicted.
func predictionsAgainstModel(n int, g *Graph, model outputSet) []string {
	var out []string
	for _, f := range g.FilesUnder("") {
		for i, d := range fragDocs(g, f) {
			for _, a := range g.AppliedOf(f, d.obj, i) {
				if !a.Predicted || boundByObservation(g, a.Deployer) {
					continue // the model knows no applier claims
				}
				if got, ok := modelDeploys(model, a); !ok {
					out = append(out, fmt.Sprintf("commit %d: %s predicts %s as %s; the model deploys %s", n,
						a.Deployer, d.id, canonical(a.Object.Object), got))
				}
			}
		}
	}
	return out
}

// modelDeploys reports whether the model deploys a predicted object as predicted, with what it
// deploys.
func modelDeploys(model outputSet, a Applied) (string, bool) {
	chain := strings.TrimPrefix(a.Deployer, string(KindDeployer)+":")
	key := "deployed:" + chain + "|" + qualifiedKind(a.Object) + "|" + a.Object.GetNamespace() + "|" +
		a.Object.GetName()
	var deployed struct {
		Object map[string]any `json:"object"`
	}
	got, ok := model[key]
	if !ok || json.Unmarshal([]byte(got.value), &deployed) != nil {
		return got.value, false
	}
	return got.value, canonical(deployed.Object) == canonical(a.Object.Object)
}

// predictedAnswer is "yes" when AppliedOf predicts every deployer that applies the document of
// file with the identity "<Kind>/<name>", "no" when it does not, and "" for no such document.
func predictedAnswer(g *Graph, file, identity string) string {
	answer := ""
	for i, d := range fragDocs(g, file) {
		if d.obj.GetKind()+"/"+d.obj.GetName() != identity {
			continue
		}
		applied := g.AppliedOf(file, d.obj, i)
		answer = "yes"
		if len(applied) == 0 || slices.ContainsFunc(applied, func(a Applied) bool { return !a.Predicted }) {
			answer = "no"
		}
	}
	return answer
}

// boundByObservation reports a deployer an observed applier binds.
func boundByObservation(g *Graph, dep string) bool {
	return slices.ContainsFunc(g.inEdges(dep), func(e Edge) bool { return g.Kind(e.From) == KindApplier })
}

// fragDocs is the documents of a file as the graph parsed them, in file order.
func fragDocs(g *Graph, file string) []sourceDoc {
	if f := g.st.frags.at(fragFile + file); f != nil {
		return f.docs
	}
	return nil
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
	"applier-bindings": "which deployers an applier observed on a cluster binds, and whether it applies a " +
		"GitTarget's folder",
	"outside-the-model": "plugins, charts, remote bases, ResourceSets: a change reaching one falls back",
	"sequences":         "several commits in a row, each built from the graph before it",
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

// checkIncoming checks the commit's "affected:" and "overwrites:" lines against what Incoming says
// of the commit as one arriving from the remote, and every changed output a bound deployer deploys
// against the output model: the applier binding that deployer is affected, and its scope overwrites
// the object.
func checkIncoming(n int, e scenarioExpect, incoming []IncomingApplier, changed []string) []string {
	var out []string
	find := func(kind, ref string) (IncomingApplier, bool) {
		for _, in := range incoming {
			if namesApplier(kind, ref, in.Applier) {
				return in, true
			}
		}
		return IncomingApplier{}, false
	}
	for _, line := range e.affected {
		fields := strings.Fields(line)
		in, ok := find(fields[0], fields[1])
		if got := affectedAnswer(in, ok); got != fields[2] {
			out = append(out, fmt.Sprintf("commit %d: expected %s %s affected %s; it is %s (%s)", n, fields[0],
				fields[1], fields[2], got, in.Why))
		}
	}
	for _, line := range e.overwrites {
		fields := strings.Fields(line)
		in, _ := find(fields[0], fields[1])
		nodes := sortedKeys(in.Scope.Nodes)
		if !slices.ContainsFunc(nodes, func(k string) bool { return strings.Contains(k, fields[2]) }) {
			out = append(out, fmt.Sprintf("commit %d: expected %s %s to overwrite a node matching %q; its scope is %v",
				n, fields[0], fields[1], fields[2], nodes))
		}
	}
	return append(out, incomingAgainstModel(n, incoming, changed)...)
}

// affectedAnswer is what an "affected:" line says of an applier Incoming answered for: yes, no or
// unknown.
func affectedAnswer(in IncomingApplier, found bool) string {
	switch {
	case !found:
		return "not an applier of the options"
	case len(in.Unknown) > 0:
		return "unknown"
	case in.Affected:
		return "yes"
	}
	return "no"
}

// incomingAgainstModel lists every changed output a deployer deploys whose applier, bound and
// proven, Incoming does not affect with a scope that overwrites the object.
func incomingAgainstModel(n int, incoming []IncomingApplier, changed []string) []string {
	var out []string
	for _, key := range changed {
		dep, identity, ok := deployedOutput(key)
		if !ok {
			continue
		}
		for _, in := range incoming {
			if !in.boundTo(dep) || len(in.Unknown) > 0 {
				continue
			}
			if !in.Affected || in.Scope.Overwrites(identity) == "" {
				out = append(out, fmt.Sprintf("commit %d: %s changes, and %s %s/%s, which applies it, is affected %t "+
					"with a scope that does not overwrite it", n, key, in.Applier.Kind, in.Applier.Namespace,
					in.Applier.Name, in.Affected))
			}
		}
	}
	return out
}

// deployedOutput reads the deployer node and the object identity off an output key of a deployed
// object, "deployed:<chain>|<Kind.group>|<namespace>|<name>".
func deployedOutput(key string) (string, string, bool) {
	rest, ok := strings.CutPrefix(key, "deployed:")
	if !ok {
		return "", "", false
	}
	parts := strings.Split(rest, "|")
	if len(parts) <= identityParts {
		return "", "", false
	}
	return string(KindDeployer) + ":" + strings.Join(parts[:len(parts)-identityParts], "|"),
		strings.Join(parts[len(parts)-identityParts:], "|"), true
}
