// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Spike 2.0 change coverage: docs/future/spike-2-0-dependency-graph.md, "Change coverage".
// Throwaway with depgraph_spike.go.
//
// The property: mutate one input, render every root before and after, and require every output
// that changed to be reached by the graph from the changed nodes. An output also counts as covered
// when the build that renders it is changed or reached, since rebuilding finds all its outputs. A
// case lists the outputs the graph is KNOWN to miss today; each such list is a gap from the
// branch review (docs/future/spike/dependency-graph-review/README.md). When a fix closes a gap,
// this test fails until the case's knownMissed is emptied.

// coverageCase is one tree and one mutation of it.
type coverageCase struct {
	name, about string
	tree        map[string]string
	// edit is the file the mutation rewrites, and old/new the text replaced in it.
	edit, old, new string
	// knownMissed are the outputs the graph misses today, with the review finding that names it.
	knownMissed []string
	finding     string
}

func coverageConfigMap(name, namespace, color string) string {
	ns := ""
	if namespace != "" {
		ns = "\n  namespace: " + namespace
	}
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + ns + "\ndata:\n  color: " + color + "\n"
}

const coverageKustomization = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"

func coverageCases() []coverageCase {
	return []coverageCase{
		{
			name:  "base-reaches-overlays",
			about: "A base document changes; both overlays built on it re-render it.",
			tree: map[string]string{
				"base/kustomization.yaml":    coverageKustomization + "resources: [settings.yaml]\n",
				"base/settings.yaml":         coverageConfigMap("settings", "", "blue"),
				"staging/kustomization.yaml": coverageKustomization + "namespace: staging\nresources: [../base]\n",
				"prod/kustomization.yaml":    coverageKustomization + "namespace: prod\nresources: [../base]\n",
			},
			edit: "base/settings.yaml", old: "blue", new: "green",
		},
		{
			name:  "sibling-document",
			about: "One of two documents in one file changes; the other document's output does not.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [all.yaml]\n",
				"app/all.yaml": coverageConfigMap("first", "", "blue") + "---\n" +
					coverageConfigMap("second", "", "blue"),
			},
			edit: "app/all.yaml", old: "first\ndata:\n  color: blue", new: "first\ndata:\n  color: green",
		},
		{
			name:  "patch-change",
			about: "A patch file changes the value it patches in.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [cm.yaml]\npatches:\n- path: patch.yaml\n",
				"app/cm.yaml":            coverageConfigMap("settings", "", "blue"),
				"app/patch.yaml":         coverageConfigMap("settings", "", "red"),
			},
			edit: "app/patch.yaml", old: "red", new: "green",
			knownMissed: []string{"rendered:app|ConfigMap||settings"},
			finding:     "Patch changes lose the file dependency",
		},
		{
			name:  "namespace-collision",
			about: "Two documents share kind and name in different namespaces; the second one changes.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [all.yaml]\n",
				"app/all.yaml": coverageConfigMap("settings", "alpha", "blue") + "---\n" +
					coverageConfigMap("settings", "beta", "blue"),
			},
			edit: "app/all.yaml", old: "beta\ndata:\n  color: blue", new: "beta\ndata:\n  color: green",
			knownMissed: []string{"rendered:app|ConfigMap|beta|settings"},
			finding:     "Origin matching confuses documents",
		},
		{
			name:  "prefix-collision",
			about: "namePrefix renders web as prod-web, the name of the other document; web changes.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "namePrefix: prod-\nresources: [all.yaml]\n",
				"app/all.yaml": coverageConfigMap("web", "", "blue") + "---\n" +
					coverageConfigMap("prod-web", "", "blue"),
			},
			edit: "app/all.yaml", old: "web\ndata:\n  color: blue\n---", new: "web\ndata:\n  color: green\n---",
			knownMissed: []string{"rendered:app|ConfigMap||prod-web"},
			finding:     "Origin matching confuses documents",
		},
		{
			name:  "replacement-source",
			about: "A replacements entry copies the source's data.color into the target; the source changes.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [source.yaml, target.yaml]\n" +
					"replacements:\n- source:\n    kind: ConfigMap\n    name: source\n    fieldPath: data.color\n" +
					"  targets:\n  - select:\n      kind: ConfigMap\n      name: target\n    fieldPaths: [data.color]\n",
				"app/source.yaml": coverageConfigMap("source", "", "blue"),
				"app/target.yaml": coverageConfigMap("target", "", "red"),
			},
			edit: "app/source.yaml", old: "blue", new: "green",
			knownMissed: []string{"rendered:app|ConfigMap||target"},
			finding:     "Replacement sources do not reach their targets",
		},
	}
}

// coverageResult is what one case observed.
type coverageResult struct {
	changedNodes, reached, changedOutputs, missed []string
	incomplete                                    []string
}

func TestDepGraphSpike_ChangeCoverage(t *testing.T) {
	var index []string
	for _, c := range coverageCases() {
		t.Run(c.name, func(t *testing.T) {
			before := coverageFiles(c.tree)
			after := coverageFiles(c.mutated(t))
			g := BuildDepGraph(before, DepGraphOptions{})
			r := measureCoverage(t, g, before, after)
			require.NotEmpty(t, r.changedOutputs, "the mutation must change an output, or the case proves nothing")
			assert.Equal(t, c.knownMissed, r.missed,
				"missed outputs differ from the known gaps; update knownMissed and the spike document")
			golden := filepath.Join("testdata", "depgraph-spike", "coverage", c.name+".md")
			checkDepGraphGolden(t, golden, coveragePage(c, g, r))
			verdict := "covered"
			if len(r.missed) > 0 {
				verdict = fmt.Sprintf("**missed %d**", len(r.missed))
			}
			index = append(index, fmt.Sprintf("| [%s](%s.md) | %s | %d | %s |",
				c.name, c.name, c.about, len(r.changedOutputs), verdict))
		})
	}
	checkDepGraphGolden(t, filepath.Join("testdata", "depgraph-spike", "coverage", "README.md"),
		coverageIndex(index))
}

func (c coverageCase) mutated(t *testing.T) map[string]string {
	t.Helper()
	require.Equal(t, 1, strings.Count(c.tree[c.edit], c.old), "the mutation must match exactly once")
	out := make(map[string]string, len(c.tree))
	for p, s := range c.tree {
		out[p] = s
	}
	out[c.edit] = strings.Replace(c.tree[c.edit], c.old, c.new, 1)
	return out
}

func coverageFiles(tree map[string]string) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(tree))
	for _, p := range depKeys(tree) {
		out = append(out, manifestedit.FileContent{Path: p, Content: []byte(tree[p])})
	}
	return out
}

// measureCoverage renders both revisions and compares what changed with what the graph reaches.
func measureCoverage(t *testing.T, g *DepGraph, before, after []manifestedit.FileContent) coverageResult {
	t.Helper()
	r := coverageResult{changedNodes: ChangedNodes(before, after), incomplete: g.Incomplete}
	reached := map[string]struct{}{}
	for _, n := range r.changedNodes {
		reached[n] = struct{}{}
		for _, d := range g.Dependents(n) {
			reached[d] = struct{}{}
		}
	}
	for _, n := range depKeys(reached) {
		if !contains(r.changedNodes, n) {
			r.reached = append(r.reached, n)
		}
	}
	old, cur := renderAllRoots(t, before), renderAllRoots(t, after)
	for _, id := range coverageKeys(old, cur) {
		if old[id] == cur[id] {
			continue
		}
		r.changedOutputs = append(r.changedOutputs, id)
		dir, _, _ := strings.Cut(strings.TrimPrefix(id, "rendered:"), "|")
		_, objectReached := reached[id]
		_, buildReached := reached["build:"+dir]
		if !objectReached && !buildReached {
			r.missed = append(r.missed, id)
		}
	}
	return r
}

// renderAllRoots renders every directory the graph renders, keyed as the graph keys outputs.
func renderAllRoots(t *testing.T, files []manifestedit.FileContent) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range renderTargets(buildDirectives(files)) {
		objects, err := renderRoot(files, dir)
		require.NoError(t, err, dir)
		for _, ro := range objects {
			o := ro.Object
			raw, err := json.Marshal(o.Object)
			require.NoError(t, err)
			out[fmt.Sprintf("rendered:%s|%s|%s|%s", dir, o.GetKind(), o.GetNamespace(), o.GetName())] = string(raw)
		}
	}
	return out
}

func coverageKeys(a, b map[string]string) []string {
	set := map[string]struct{}{}
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	return depKeys(set)
}

func contains(list []string, s string) bool {
	for _, l := range list {
		if l == s {
			return true
		}
	}
	return false
}

// coveragePage draws one case: the tree, the mutation, the result and the graph with the
// traversal marked.
func coveragePage(c coverageCase, g *DepGraph, r coverageResult) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Change coverage: %s\n\n%s\n\n", c.name, c.about)
	b.WriteString("Generated by `TestDepGraphSpike_ChangeCoverage`; see [all cases](README.md) and\n")
	b.WriteString("[how to read the drawing](../README.md).\n\n")
	verdict := "Every output that changed is reached. The graph covers this change."
	if len(r.missed) > 0 {
		verdict = fmt.Sprintf("**The graph misses %d changed output(s)**, and it reports no incomplete\n"+
			"evidence, so nothing falls back to a full check. Review finding: %s.", len(r.missed), c.finding)
	}
	fmt.Fprintf(&b, "%s\n\n## The mutation\n\nIn `%s`, `%s` becomes `%s`.\n", verdict, c.edit,
		strings.ReplaceAll(c.old, "\n", "⏎"), strings.ReplaceAll(c.new, "\n", "⏎"))
	b.WriteString("\n## What happened\n\n```text\n")
	for _, row := range []struct {
		label string
		ids   []string
	}{
		{"changed nodes", r.changedNodes},
		{"graph reaches", r.reached},
		{"outputs that changed", r.changedOutputs},
		{"missed", r.missed},
		{"incomplete", r.incomplete},
	} {
		fmt.Fprintf(&b, "%-21s %s\n", row.label+":", strings.Join(orNone(row.ids), "\n                      "))
	}
	b.WriteString("```\n\nRed: changed. Orange: reached by the graph. Dashed red: changed but not reached.\n\n")
	view := DepGraphView{Changed: r.changedNodes, Reached: r.reached, Missed: r.missed}
	fmt.Fprintf(&b, "```mermaid\n%s```\n\n## The tree before the mutation\n", WriteDepGraphMermaid(g, view))
	for _, p := range depKeys(c.tree) {
		fmt.Fprintf(&b, "\n`%s`:\n\n```yaml\n%s```\n", p, c.tree[p])
	}
	return []byte(b.String())
}

func orNone(ids []string) []string {
	if len(ids) == 0 {
		return []string{"(none)"}
	}
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}

func coverageIndex(rows []string) []byte {
	var b strings.Builder
	b.WriteString("# Change coverage cases\n\n")
	b.WriteString("Generated by `TestDepGraphSpike_ChangeCoverage`. Each case mutates one input, renders every\n")
	b.WriteString("root before and after, and checks that the graph reaches every output that changed. The\n")
	b.WriteString("missed cases reproduce the findings of the\n")
	b.WriteString("[branch review](../../../../../docs/future/spike/dependency-graph-review/README.md).\n\n")
	b.WriteString("| Case | What changes | Outputs changed | Graph |\n| --- | --- | --- | --- |\n")
	for _, r := range rows {
		b.WriteString(r + "\n")
	}
	return []byte(b.String())
}
