// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// Change coverage: docs/future/spike-2-0-dependency-graph.md, "Where the graph was wrong".
//
// The property: change the tree, render every root before and after, and require every output
// that changed to be reached by the graph from the changed nodes. An output also counts as covered
// when the build that renders it is reached, since rebuilding finds all its outputs, or when the
// change reaches a gap, since the caller then falls back to a full check. This needs no windows
// and no reference, so it also catches an error the graph and the window reference share.
//
// Coverage alone would pass a graph that reaches everything. A case therefore also names outputs
// the change must NOT reach (wantUnreached): the precision the graph exists to keep.

// coverageCase is one tree and one change to it.
type coverageCase struct {
	name, about string
	tree        map[string]string
	// edit is the file the change rewrites, and old/new the text replaced in it once.
	edit, old, new string
	// files replaces whole files after the edit: new content, or "" to delete the file.
	files map[string]string
	// wantUnreached are outputs the change must not reach.
	wantUnreached []string
	// rule names what makes the graph reach the changed outputs.
	rule string
}

func coverageConfigMap(name, namespace, color string) string {
	ns := ""
	if namespace != "" {
		ns = "\n  namespace: " + namespace
	}
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + ns + "\ndata:\n  color: " + color + "\n"
}

// coverageDeployment is a Deployment reading the ConfigMap named ref.
func coverageDeployment(name, ref string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n" +
		"      containers:\n      - name: app\n        image: app:1\n        envFrom:\n        - configMapRef:\n" +
		"            name: " + ref + "\n"
}

const coverageKustomization = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"

const (
	ruleProvenance  = "provenance: the document is the origin of the output"
	ruleReadContent = "a file read as a patch is read for its content: its documents reach the build"
	ruleTrace       = "a traced origin: several candidates, settled by a dyed render"
	ruleCrossObject = "a cross-object build: its resources reach the whole build"
	ruleIdentity    = "an identity change is a structure change: the file reaches the build"
	ruleNoOrigin    = "an output without an origin makes the build cross-object"
)

func coverageCases() []coverageCase {
	return append(precisionCases(), reviewCases()...)
}

// precisionCases change one document where the graph must stay precise.
func precisionCases() []coverageCase {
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
			rule: ruleProvenance,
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
			wantUnreached: []string{"rendered:app|ConfigMap||second"},
			rule:          ruleProvenance,
		},
		{
			name: "per-object-transformers",
			about: "A build with namespace, namePrefix, labels and a patch of another object; one " +
				"resource changes.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "namespace: prod\nnamePrefix: prod-\n" +
					"labels:\n- pairs:\n    team: a\nresources: [first.yaml, second.yaml]\npatches:\n- path: patch.yaml\n",
				"app/first.yaml":  coverageConfigMap("first", "", "blue"),
				"app/second.yaml": coverageConfigMap("second", "", "blue"),
				"app/patch.yaml":  coverageConfigMap("second", "", "red"),
			},
			edit: "app/first.yaml", old: "blue", new: "green",
			wantUnreached: []string{"rendered:app|ConfigMap|prod|prod-second"},
			rule:          ruleProvenance,
		},
		{
			name: "merging-generator",
			about: "A configMapGenerator merges into a resource ConfigMap. Kustomize keeps the " +
				"resource's name, so the Deployment that refers to it does not change.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [settings.yaml, app.yaml]\n" +
					"configMapGenerator:\n- name: settings\n  behavior: merge\n  literals: [extra=1]\n",
				"app/settings.yaml": coverageConfigMap("settings", "", "blue"),
				"app/app.yaml":      coverageDeployment("app", "settings"),
			},
			edit: "app/settings.yaml", old: "blue", new: "green",
			wantUnreached: []string{"rendered:app|Deployment.apps||app"},
			rule:          ruleProvenance,
		},
	}
}

// reviewCases are the branch review's findings, and the other ways the same gaps open.
func reviewCases() []coverageCase {
	return []coverageCase{
		{
			name:  "patch-change",
			about: "A patch file changes the value it patches in. Review finding 1.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [cm.yaml]\npatches:\n- path: patch.yaml\n",
				"app/cm.yaml":            coverageConfigMap("settings", "", "blue"),
				"app/patch.yaml":         coverageConfigMap("settings", "", "red"),
			},
			edit: "app/patch.yaml", old: "red", new: "green",
			rule: ruleReadContent,
		},
		{
			name: "namespace-collision",
			about: "Two documents share kind and name in different namespaces; the second one changes. " +
				"Review finding 2.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [all.yaml]\n",
				"app/all.yaml": coverageConfigMap("settings", "alpha", "blue") + "---\n" +
					coverageConfigMap("settings", "beta", "blue"),
			},
			edit: "app/all.yaml", old: "beta\ndata:\n  color: blue", new: "beta\ndata:\n  color: green",
			wantUnreached: []string{"rendered:app|ConfigMap|alpha|settings"},
			rule:          ruleTrace,
		},
		{
			name: "prefix-collision",
			about: "namePrefix renders web as prod-web, the name of the other document; web changes. " +
				"Review finding 2.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "namePrefix: prod-\nresources: [all.yaml]\n",
				"app/all.yaml": coverageConfigMap("web", "", "blue") + "---\n" +
					coverageConfigMap("prod-web", "", "blue"),
			},
			edit: "app/all.yaml", old: "web\ndata:\n  color: blue\n---", new: "web\ndata:\n  color: green\n---",
			wantUnreached: []string{"rendered:app|ConfigMap||prod-prod-web"},
			rule:          ruleTrace,
		},
		{
			name: "replacement-source",
			about: "A replacements entry copies the source's data.color into the target; the source " +
				"changes. Review finding 3.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [source.yaml, target.yaml]\n" +
					coverageReplacement,
				"app/source.yaml": coverageConfigMap("source", "", "blue"),
				"app/target.yaml": coverageConfigMap("target", "", "red"),
			},
			edit: "app/source.yaml", old: "blue", new: "green",
			rule: ruleCrossObject,
		},
		{
			name:  "replacement-in-overlay",
			about: "The overlay's replacements copy a base document's value into another base document.",
			tree: map[string]string{
				"base/kustomization.yaml": coverageKustomization + "resources: [source.yaml, target.yaml]\n",
				"base/source.yaml":        coverageConfigMap("source", "", "blue"),
				"base/target.yaml":        coverageConfigMap("target", "", "red"),
				"prod/kustomization.yaml": coverageKustomization + "resources: [../base]\n" + coverageReplacement,
			},
			edit: "base/source.yaml", old: "blue", new: "green",
			rule: ruleCrossObject,
		},
		{
			name:  "component-replacement",
			about: "A component the build includes carries the replacements.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [source.yaml, target.yaml]\n" +
					"components: [../copy]\n",
				"app/source.yaml": coverageConfigMap("source", "", "blue"),
				"app/target.yaml": coverageConfigMap("target", "", "red"),
				"copy/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\n" +
					coverageReplacement,
			},
			edit: "app/source.yaml", old: "blue", new: "green",
			rule: ruleCrossObject,
		},
		{
			name: "origin-stripped",
			about: "A patch removes an object's annotations, and with them kustomize's origin: " +
				"no document is known to produce the object.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [all.yaml]\npatches:\n" +
					"- target:\n    kind: ConfigMap\n    name: first\n  patch: |-\n    - op: remove\n" +
					"      path: /metadata/annotations\n",
				"app/all.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first\n  annotations:\n" +
					"    owner: alice\ndata:\n  color: blue\n---\n" + coverageConfigMap("second", "", "blue"),
			},
			edit: "app/all.yaml", old: "color: blue\n---", new: "color: green\n---",
			rule: ruleNoOrigin,
		},
		{
			name:  "document-added",
			about: "A third document is appended to a file the build reads.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "resources: [all.yaml]\n",
				"app/all.yaml": coverageConfigMap("first", "", "blue") + "---\n" +
					coverageConfigMap("second", "", "blue"),
			},
			files: map[string]string{
				"app/all.yaml": coverageConfigMap("first", "", "blue") + "---\n" +
					coverageConfigMap("second", "", "blue") + "---\n" + coverageConfigMap("third", "", "blue"),
			},
			rule: ruleIdentity,
		},
		{
			name: "rename-under-prefix",
			about: "namePrefix rewrites a Deployment's reference to a ConfigMap; renaming the ConfigMap " +
				"changes the Deployment.",
			tree: map[string]string{
				"app/kustomization.yaml": coverageKustomization + "namePrefix: prod-\n" +
					"resources: [settings.yaml, app.yaml]\n",
				"app/settings.yaml": coverageConfigMap("settings", "", "blue"),
				"app/app.yaml":      coverageDeployment("app", "settings"),
			},
			edit: "app/settings.yaml", old: "name: settings", new: "name: config",
			rule: ruleIdentity,
		},
	}
}

const coverageReplacement = "replacements:\n- source:\n    kind: ConfigMap\n    name: source\n" +
	"    fieldPath: data.color\n  targets:\n  - select:\n      kind: ConfigMap\n      name: target\n" +
	"    fieldPaths: [data.color]\n"

// coverageResult is what one case observed.
type coverageResult struct {
	changedNodes, reached, changedOutputs, missed []string
	gaps                                          []Gap
}

func TestChangeCoverage(t *testing.T) {
	var index []string
	for _, c := range coverageCases() {
		t.Run(c.name, func(t *testing.T) {
			before := coverageFiles(c.tree)
			after := coverageFiles(c.changed(t))
			g := New(before, Options{})
			r := measureCoverage(t, g, before, after)
			require.NotEmpty(t, r.changedOutputs, "the change must change an output, or the case proves nothing")
			assert.Empty(t, r.missed, "changed outputs the graph does not reach")
			assert.Empty(t, r.gaps, "the case must be decided by edges, not by a fallback")
			for _, o := range c.wantUnreached {
				assert.NotContains(t, r.reached, o, "the graph loses precision")
				assert.NotContains(t, r.changedOutputs, o, "the case is wrong: this output changes")
			}
			checkGolden(t, filepath.Join("testdata", "coverage", c.name+".md"), coveragePage(c, g, r))
			index = append(index, fmt.Sprintf("| [%s](%s.md) | %s | %d | %d | %s |",
				c.name, c.name, c.about, len(r.changedOutputs), len(c.wantUnreached), c.rule))
		})
	}
	checkGolden(t, filepath.Join("testdata", "coverage", "README.md"), coverageIndex(index))
}

func (c coverageCase) changed(t *testing.T) map[string]string {
	t.Helper()
	out := make(map[string]string, len(c.tree))
	for p, s := range c.tree {
		out[p] = s
	}
	if c.edit != "" {
		require.Equal(t, 1, strings.Count(c.tree[c.edit], c.old), "the edit must match exactly once")
		out[c.edit] = strings.Replace(c.tree[c.edit], c.old, c.new, 1)
	}
	for p, s := range c.files {
		if s == "" {
			delete(out, p)
			continue
		}
		out[p] = s
	}
	return out
}

func (c coverageCase) describe() string {
	var parts []string
	if c.edit != "" {
		parts = append(parts, fmt.Sprintf("In `%s`, `%s` becomes `%s`.", c.edit,
			strings.ReplaceAll(c.old, "\n", "⏎"), strings.ReplaceAll(c.new, "\n", "⏎")))
	}
	for _, p := range sortedKeys(c.files) {
		if c.files[p] == "" {
			parts = append(parts, fmt.Sprintf("`%s` is deleted.", p))
			continue
		}
		parts = append(parts, fmt.Sprintf("`%s` becomes:\n\n```yaml\n%s```", p, c.files[p]))
	}
	return strings.Join(parts, "\n\n")
}

func coverageFiles(tree map[string]string) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(tree))
	for _, p := range sortedKeys(tree) {
		out = append(out, manifestedit.FileContent{Path: p, Content: []byte(tree[p])})
	}
	return out
}

// measureCoverage renders both revisions and compares what changed with what the graph reaches.
func measureCoverage(t *testing.T, g *Graph, before, after []manifestedit.FileContent) coverageResult {
	t.Helper()
	r := coverageResult{changedNodes: ChangedNodes(before, after)}
	reached := map[string]struct{}{}
	for _, n := range r.changedNodes {
		reached[n] = struct{}{}
		for _, d := range g.Dependents(n) {
			reached[d] = struct{}{}
		}
	}
	for _, n := range sortedKeys(reached) {
		if !slices.Contains(r.changedNodes, n) {
			r.reached = append(r.reached, n)
		}
	}
	r.gaps = g.GapsReached(sortedKeys(reached))
	old, cur := renderAllRoots(t, before), renderAllRoots(t, after)
	for _, id := range sortedKeys(mergeKeys(old, cur)) {
		if old[id] == cur[id] {
			continue
		}
		r.changedOutputs = append(r.changedOutputs, id)
		dir, _, _ := strings.Cut(strings.TrimPrefix(id, "rendered:"), "|")
		_, objectReached := reached[id]
		_, buildReached := reached["build:"+dir]
		if !objectReached && !buildReached && len(r.gaps) == 0 {
			r.missed = append(r.missed, id)
		}
	}
	return r
}

// renderAllRoots renders every directory the graph renders, keyed as the graph keys outputs.
func renderAllRoots(t *testing.T, files []manifestedit.FileContent) map[string]string {
	t.Helper()
	out := map[string]string{}
	r := manifestanalyzer.NewTreeRenderer(files, manifestanalyzer.TreeRenderOptions{})
	for _, dir := range r.RenderTargets() {
		objects, err := r.Render(dir)
		require.NoError(t, err, dir)
		for _, ro := range objects {
			raw, err := json.Marshal(ro.Object.Object)
			require.NoError(t, err)
			out["rendered:"+renderedKey(dir, ro.Object)] = string(raw)
		}
	}
	return out
}

func mergeKeys(a, b map[string]string) map[string]struct{} {
	set := map[string]struct{}{}
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	return set
}

// coveragePage draws one case: the change, the result and the graph with the traversal marked.
func coveragePage(c coverageCase, g *Graph, r coverageResult) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Change coverage: %s\n\n%s\n\n", c.name, wrap(c.about))
	b.WriteString("Generated by `TestChangeCoverage`; see [all cases](README.md) and\n")
	b.WriteString("[how to read the drawing](../README.md).\n\n")
	fmt.Fprintf(&b, "%s\n\n", wrap("Every output that changed is reached. What reaches it: "+c.rule+"."))
	fmt.Fprintf(&b, "## The change\n\n%s\n", c.describe())
	b.WriteString("\n## What happened\n\n```text\n")
	for _, row := range []struct {
		label string
		ids   []string
	}{
		{"changed nodes", r.changedNodes},
		{"graph reaches", r.reached},
		{"outputs that changed", r.changedOutputs},
		{"must stay unreached", c.wantUnreached},
	} {
		fmt.Fprintf(&b, "%-21s %s\n", row.label+":", strings.Join(orNone(row.ids), "\n                      "))
	}
	b.WriteString("```\n\nRed: changed. Orange: reached by the graph.\n\n")
	view := View{Changed: r.changedNodes, Reached: r.reached, Missed: r.missed}
	fmt.Fprintf(&b, "```mermaid\n%s```\n\n## The tree before the change\n", WriteMermaid(g, view))
	for _, p := range sortedKeys(c.tree) {
		fmt.Fprintf(&b, "\n`%s`:\n\n```yaml\n%s```\n", p, c.tree[p])
	}
	return []byte(b.String())
}

// wrap breaks prose at 100 columns, the docs' convention.
func wrap(text string) string {
	const width = 100
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && len(line)+1+len(word) > width {
			lines = append(lines, line)
			line = word
			continue
		}
		line = strings.TrimSpace(line + " " + word)
	}
	return strings.Join(append(lines, line), "\n")
}

func orNone(ids []string) []string {
	if len(ids) == 0 {
		return []string{"(none)"}
	}
	out := append([]string(nil), ids...)
	slices.Sort(out)
	return out
}

func coverageIndex(rows []string) []byte {
	var b strings.Builder
	b.WriteString("# Change coverage cases\n\n")
	b.WriteString("Generated by `TestChangeCoverage`. Each case changes the tree, renders every root before and\n")
	b.WriteString("after, and checks that the graph reaches every output that changed, and none of the outputs\n")
	b.WriteString("listed as must stay unreached. The review cases reproduce the findings of the\n")
	b.WriteString("[branch review](../../../../docs/future/spike/dependency-graph-review/README.md); all of them\n")
	b.WriteString("are now covered.\n\n")
	b.WriteString("| Case | What changes | Outputs changed | Must stay unreached | What reaches the change |\n")
	b.WriteString("| --- | --- | --- | --- | --- |\n")
	for _, r := range rows {
		b.WriteString(r + "\n")
	}
	return []byte(b.String())
}
