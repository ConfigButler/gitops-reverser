// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Generated structures: trees composed at random from the building blocks the scenarios use one
// at a time, then changed by a random sequence of commits. The corpus is a fixed set of layouts;
// more seeds over it explore combinations of the same structure. This explores structure itself:
// nesting depth, sharing, transforms at every level, deployers that apply deployers.
//
// Every sequence is played as a scenario (runScenario), so it is held to the same rules: nothing
// missed by Reach or Settle, and Apply equal to New after every commit. A failure is shrunk to the
// fewest files that still fail, and printed as a scenario file; with DEPGRAPH_SAVE_FAILURES set,
// it is also written to testdata/scenarios/generated/, where TestScenarios keeps it.

const genSelf = "https://example.org/self.git"

// treeGen composes one tree.
type treeGen struct {
	r    *rand.Rand
	tree map[string]string
	// builds are the directories a deployer may apply: bases, overlays and plain folders.
	builds, comps []string
}

func generateTree(seed uint64) map[string]string {
	g := &treeGen{r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), tree: map[string]string{}}
	for i := range 1 + g.r.IntN(2) {
		g.base(i)
	}
	for i := range g.r.IntN(4) {
		g.component(i)
	}
	for i := range 1 + g.r.IntN(3) {
		g.overlay(i)
	}
	if g.r.IntN(2) == 0 {
		g.plain()
	}
	g.flux()
	if g.r.IntN(2) == 0 {
		g.argo()
	}
	return g.tree
}

func (g *treeGen) pick(from []string) string { return from[g.r.IntN(len(from))] }

// color is a value, or one of the expressions Flux's envsubst evaluates, or $color, which it does
// not.
func (g *treeGen) color() string {
	return g.pick([]string{"blue", "red", "${color}", "${shade:=grey}", "${color/purple/red}", "${color:1}", "$color"})
}

func (g *treeGen) base(i int) {
	dir := fmt.Sprintf("base-%d", i)
	resources := []string{"source.yaml", "target.yaml"}
	g.tree[dir+"/source.yaml"] = coverageConfigMap("source", "", g.color())
	g.tree[dir+"/target.yaml"] = coverageConfigMap("target", "", g.color())
	if g.r.IntN(2) == 0 {
		g.tree[dir+"/deploy.yaml"] = coverageDeployment("web", "source")
		resources = append(resources, "deploy.yaml")
	}
	k := coverageKustomization + "resources: [" + strings.Join(resources, ", ") + "]\n"
	if g.r.IntN(3) == 0 {
		k += g.generator(dir)
	}
	g.tree[dir+"/kustomization.yaml"] = k
	g.builds = append(g.builds, dir)
}

// generator is a base's configMapGenerator entry: literals, and a files: input, an envs: input,
// both or neither, which the commits edit line by line (appendLine); its name hash on or off.
func (g *treeGen) generator(dir string) string {
	entry := "- name: generated\n  literals: [size=" + strconv.Itoa(g.r.IntN(9)) + "]\n"
	inputs := g.r.IntN(4)
	if inputs&1 != 0 {
		g.tree[dir+"/banner.txt"] = "welcome " + g.pick([]string{"home", "back"}) + "\n"
		entry += "  files: [banner.txt]\n"
	}
	if inputs&2 != 0 {
		g.tree[dir+"/settings.env"] = "SHADE=" + g.pick([]string{"dark", "light"}) + "\n"
		entry += "  envs: [settings.env]\n"
	}
	if g.r.IntN(2) == 0 {
		entry += "  options:\n    disableNameSuffixHash: true\n"
	}
	return "configMapGenerator:\n" + entry
}

// component is one Component with one feature, perhaps including an earlier component.
func (g *treeGen) component(i int) {
	dir := fmt.Sprintf("comp-%d", i)
	k := "apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\n"
	switch g.r.IntN(3) {
	case 0:
		k += coverageReplacement
	case 1:
		k += "labels:\n- pairs:\n    comp: c" + strconv.Itoa(i) + "\n"
	default:
		g.tree[dir+"/extra.yaml"] = coverageConfigMap("extra-"+strconv.Itoa(i), "", g.color())
		k += "resources: [extra.yaml]\n"
	}
	if len(g.comps) > 0 && g.r.IntN(2) == 0 {
		k += "components: [../" + g.pick(g.comps) + "]\n"
	}
	g.tree[dir+"/kustomization.yaml"] = k
	g.comps = append(g.comps, dir)
}

// overlay builds on a base or an earlier overlay, with transforms.
func (g *treeGen) overlay(i int) {
	dir := fmt.Sprintf("overlay-%d", i)
	var parents []string
	for _, b := range g.builds {
		if strings.HasPrefix(b, "base-") || strings.HasPrefix(b, "overlay-") {
			parents = append(parents, b)
		}
	}
	k := coverageKustomization + "resources: [../" + g.pick(parents) + "]\n"
	if g.r.IntN(2) == 0 {
		k += "namespace: ns-" + strconv.Itoa(i) + "\n"
	}
	if g.r.IntN(3) == 0 {
		k += "namePrefix: p" + strconv.Itoa(i) + "-\n"
	}
	switch g.r.IntN(4) {
	case 0:
		k += "patches:\n- target:\n    kind: ConfigMap\n    name: target\n  patch: |-\n    - op: replace\n" +
			"      path: /data/color\n      value: " + g.color() + "\n"
	case 1:
		g.tree[dir+"/patch.yaml"] = coverageConfigMap("target", "", g.color())
		k += "patches:\n- path: patch.yaml\n"
	case 2:
		k += coverageReplacement
	}
	if len(g.comps) > 0 && g.r.IntN(2) == 0 {
		k += "components: [../" + g.pick(g.comps) + "]\n"
	}
	if g.r.IntN(4) == 0 {
		g.tree[dir+"/config.yaml"] = "commonLabels:\n- path: data\n  create: true\n  kind: ConfigMap\n"
		k += "commonLabels:\n  team: t" + strconv.Itoa(i) + "\nconfigurations: [config.yaml]\n"
	}
	g.tree[dir+"/kustomization.yaml"] = k
	g.builds = append(g.builds, dir)
}

func (g *treeGen) plain() {
	g.tree["plain/a.yaml"] = coverageConfigMap("plain-a", "", g.color())
	g.tree["plain/b.yaml"] = coverageConfigMap("plain-b", "", g.color())
	if g.r.IntN(2) == 0 {
		g.tree["plain/c.json"] = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"plain-c"},` +
			`"data":{"color":"` + g.color() + `"}}` + "\n"
	}
	g.builds = append(g.builds, "plain")
}

// flux writes a cluster root applied by hand, with Kustomizations over random builds; one may be a
// parent that applies a child Kustomization.
func (g *treeGen) flux() {
	repo := "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: self\n" +
		"  namespace: flux-system\nspec:\n  url: " + genSelf + "\n"
	g.tree["clusters/c/repo.yaml"] = repo
	resources := []string{"repo.yaml"}
	if g.r.IntN(2) == 0 {
		data := []string{"data: {}\n", "data:\n  color: purple\n", "data:\n  shade: dark\n"}[g.r.IntN(3)]
		g.tree["clusters/c/vars.yaml"] = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: vars\n" +
			"  namespace: flux-system\n" + data
		resources = append(resources, "vars.yaml")
	}
	for i := range 1 + g.r.IntN(2) {
		name := "ks-" + strconv.Itoa(i)
		g.tree["clusters/c/"+name+".yaml"] = g.fluxKS(name, g.pick(g.builds), "flux-system")
		resources = append(resources, name+".yaml")
	}
	if g.r.IntN(2) == 0 {
		g.tree["children/kustomization.yaml"] = coverageKustomization + "resources: [child.yaml]\n"
		g.tree["children/child.yaml"] = g.fluxKS("child", g.pick(g.builds), "flux-system")
		g.tree["clusters/c/parent.yaml"] = g.fluxKS("parent", "children", "flux-system")
		resources = append(resources, "parent.yaml")
	}
	g.tree["clusters/c/kustomization.yaml"] = coverageKustomization + "resources: [" + strings.Join(
		resources,
		", ",
	) + "]\n"
}

func (g *treeGen) fluxKS(name, path, namespace string) string {
	spec := "  path: ./" + path + "\n  sourceRef:\n    kind: GitRepository\n    name: self\n    namespace: flux-system\n"
	if g.r.IntN(2) == 0 {
		spec += "  targetNamespace: " + []string{"alpha", "beta", "flux-system"}[g.r.IntN(3)] + "\n"
	}
	if len(g.comps) > 0 && path != "plain" && g.r.IntN(3) == 0 {
		spec += "  components: [" + relativeTo(path, g.pick(g.comps)) + "]\n"
	}
	spec += g.postBuild()
	return "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: " + name +
		"\n  namespace: " + namespace + "\nspec:\n" + spec
}

// postBuild is a Flux postBuild, if any: variables set inline, read from the cluster root's vars
// ConfigMap, or both, perhaps with substituteStrategy Always.
func (g *treeGen) postBuild() string {
	_, vars := g.tree["clusters/c/vars.yaml"]
	switch n := g.r.IntN(4); {
	case n == 0:
		return ""
	case n == 1 || !vars:
		return "  postBuild:\n    substitute:\n      color: " + g.pick([]string{"red", "green", "${color}"}) + "\n"
	default:
		out := "  postBuild:\n"
		if g.r.IntN(3) == 0 {
			out += "    substituteStrategy: Always\n"
		}
		if n == 3 {
			out += "    substitute:\n      shade: light\n"
		}
		return out + "    substituteFrom:\n    - kind: ConfigMap\n      name: vars\n"
	}
}

// relativeTo is the path of dir as a kustomization in from names it.
func relativeTo(from, dir string) string {
	rel, err := filepath.Rel(from, dir)
	if err != nil {
		return dir
	}
	return filepath.ToSlash(rel)
}

// argo writes a bootstrap build applied by hand with an Application, perhaps patched to another
// path, perhaps with components, and perhaps a loose Application over a plain directory, which
// may render through a plugin.
func (g *treeGen) argo() {
	app := func(name, path string) string {
		return "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: " + name +
			"\n  namespace: argocd\nspec:\n  source:\n    repoURL: " + genSelf + "\n    path: " + path +
			"\n  destination:\n    namespace: shop\n"
	}
	target := g.pick(g.builds)
	g.tree["bootstrap/app.yaml"] = app("app", target)
	if target != "plain" && len(g.comps) > 0 && g.r.IntN(3) == 0 {
		g.tree["bootstrap/app.yaml"] = strings.Replace(g.tree["bootstrap/app.yaml"], "    path: "+target+"\n",
			"    path: "+target+"\n    kustomize:\n      components: ["+relativeTo(target, g.pick(g.comps))+"]\n", 1)
	}
	k := coverageKustomization + "resources: [app.yaml]\n"
	if g.r.IntN(2) == 0 {
		k += "patches:\n- target:\n    kind: Application\n  patch: |-\n    - op: replace\n      path: /spec/source/path\n" +
			"      value: " + g.pick(
			g.builds,
		) + "\n"
	}
	g.tree["bootstrap/kustomization.yaml"] = k
	if slices.Contains(g.builds, "plain") && g.r.IntN(2) == 0 {
		g.tree["loose.yaml"] = app("loose", "plain")
		if g.r.IntN(4) == 0 {
			g.tree["loose.yaml"] = strings.Replace(g.tree["loose.yaml"], "    path: plain\n",
				"    path: plain\n    plugin:\n      name: render\n", 1)
			g.tree["plain/settings.txt"] = "blue\n"
		}
	}
}

// commitOf is the commit that turns one tree into another.
func commitOf(before, after map[string]string) scenarioCommit {
	c := scenarioCommit{files: map[string]string{}}
	for p, s := range after {
		if before[p] != s {
			c.files[p] = s
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			c.deletes = append(c.deletes, p)
		}
	}
	slices.Sort(c.deletes)
	return c
}

func stringTree(files []manifestedit.FileContent) map[string]string {
	out := make(map[string]string, len(files))
	for _, f := range files {
		out[filepathToSlash(f.Path)] = string(f.Content)
	}
	return out
}

// generatedScenario is one generated tree and a random sequence of commits to it.
func generatedScenario(seed uint64, commits int) scenario {
	tree := generateTree(seed)
	sc := scenario{name: fmt.Sprintf("generated/seed-%d", seed), title: fmt.Sprintf("Generated tree, seed %d", seed),
		self: []string{genSelf}, tree: tree}
	r := rand.New(rand.NewPCG(seed, 7))
	cur := tree
	for range commits {
		files := coverageFiles(cur)
		// Half the commits change a deployer or what it substitutes from: there are few such
		// mutations against many edits to documents, and they decide the most.
		ms := generateMutations(treeOf(files))
		if deployer := deployerMutations(files); len(deployer) > 0 && (len(ms) == 0 || r.IntN(2) == 0) {
			ms = deployer
		}
		if len(ms) == 0 {
			break
		}
		m := ms[r.IntN(len(ms))]
		next, ok := m.apply(treeOf(files))
		if !ok {
			continue
		}
		after := stringTree(filesOf(next))
		c := commitOf(cur, after)
		c.about = m.name
		sc.commits = append(sc.commits, c)
		cur = after
	}
	return sc
}

// shrink removes files from a failing scenario's tree while it still fails.
func shrink(sc scenario) scenario {
	for changed := true; changed; {
		changed = false
		for _, p := range sortedKeys(sc.tree) {
			candidate := sc
			candidate.tree = make(map[string]string, len(sc.tree))
			for k, v := range sc.tree {
				if k != p {
					candidate.tree[k] = v
				}
			}
			if problems, _ := runScenario(candidate); len(problems) > 0 {
				sc, changed = candidate, true
			}
		}
	}
	return sc
}

// formatScenario writes a scenario in the file format TestScenarios reads.
func formatScenario(sc scenario, problems []string) string {
	var b strings.Builder
	b.WriteString(sc.title + "\nShrunk from a generated sequence. It failed with:\n")
	for _, p := range problems {
		b.WriteString("  " + strings.ReplaceAll(p, "\n", "\n  ") + "\n")
	}
	b.WriteString("-- options --\nself: " + genSelf + "\n")
	for _, p := range sortedKeys(sc.tree) {
		fmt.Fprintf(&b, "-- %s --\n%s", p, sc.tree[p])
	}
	for i, c := range sc.commits {
		for _, p := range sortedKeys(c.files) {
			fmt.Fprintf(&b, "-- commit %d: %s --\n%s", i+1, p, c.files[p])
		}
		for _, p := range c.deletes {
			fmt.Fprintf(&b, "-- delete %d: %s --\n", i+1, p)
		}
	}
	return b.String()
}

// generatedSeeds is how many generated sequences a run plays: DEPGRAPH_GEN_SCENARIOS, or 40.
func generatedSeeds() int {
	if n, err := strconv.Atoi(os.Getenv("DEPGRAPH_GEN_SCENARIOS")); err == nil && n > 0 {
		return n
	}
	return 40
}

// generatedProblems plays generated sequences and returns the first failure, shrunk when asked.
func generatedProblems(seeds int, shrinkFailure bool) []string {
	for seed := range uint64(seeds) {
		sc := generatedScenario(seed+1, 3)
		problems, _ := runScenario(sc)
		if len(problems) == 0 {
			continue
		}
		if !shrinkFailure {
			return append([]string{fmt.Sprintf("seed %d fails", seed+1)}, problems...)
		}
		small := shrink(sc)
		smallProblems, _ := runScenario(small)
		if dir := os.Getenv("DEPGRAPH_SAVE_FAILURES"); dir != "" {
			_ = os.MkdirAll(filepath.Join("testdata", "scenarios", "generated"), 0o755)
			_ = os.WriteFile(filepath.Join("testdata", "scenarios", "generated", fmt.Sprintf("seed-%d.txtar", seed+1)),
				[]byte(formatScenario(small, smallProblems)), 0o600)
		}
		return append([]string{fmt.Sprintf("seed %d fails; shrunk:\n%s", seed+1, formatScenario(small, smallProblems))},
			problems...)
	}
	return nil
}

// TestGeneratedStructures plays generated trees and commit sequences under the scenario rules.
func TestGeneratedStructures(t *testing.T) {
	if testing.Short() {
		t.Skip("plays generated sequences")
	}
	for _, p := range generatedProblems(generatedSeeds(), true) {
		t.Error(p)
	}
}

// generatedBlocks are what the generator composes, each a string a tree holding it contains.
var generatedBlocks = []string{"kind: Component", "components:", "replacements:", "namePrefix:",
	"configurations:", "substitute:", "kind: Application", "path: /spec/source/path", "child.yaml",
	"files: [banner.txt]", "envs: [settings.env]", "disableNameSuffixHash: true"}

// The generator composes what it says: every block appears over a range of seeds, and every
// generated tree builds.
func TestGenerateTree_Variety(t *testing.T) {
	seen := map[string]bool{}
	for seed := range uint64(60) {
		tree := generateTree(seed)
		all := strings.Join(mapValues(tree), "\n")
		for _, block := range generatedBlocks {
			if strings.Contains(all, block) {
				seen[block] = true
			}
		}
		if g := New(coverageFiles(tree), Options{SelfURLs: []string{genSelf}}); len(g.Nodes()) == 0 {
			t.Errorf("seed %d: an empty graph", seed)
		}
	}
	for _, block := range generatedBlocks {
		if !seen[block] {
			t.Errorf("no generated tree holds %q", block)
		}
	}
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, k := range sortedKeys(m) {
		out = append(out, m[k])
	}
	return out
}
