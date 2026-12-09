// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// Which generator entry filled which object, decided without the graph: every configMapGenerator
// and secretGenerator entry of the tree gains a literal of its own (its dye), every render target is
// built again with kustomize, and the dyes an object carries name the entries that filled it. The
// graph's generator → rendered edges are held to it:
//
//   - an edge is sound: the object carries the entry's dye;
//   - an entry its kustomization holds alone, of its kind and making objects, is drawn at every
//     root that renders it: nothing can make its attribution uncertain. An entry makes the objects
//     that carry its kustomization as their origin: it creates them, or it replaces a base's (a
//     merge entry keeps the base's origin, a replace entry does not).
//
// It shares no rule with the graph: it reads the kustomizations as plain YAML and never asks
// GeneratorEntryOf.

// dyeEntry is one entry the dye marked: where it is declared and what it is.
type dyeEntry struct {
	dir, kind, namespace, name string
	// alone says the entry is the only one of its kind in its kustomization that makes objects.
	alone bool
}

// generatorNodeID is the graph's node for the entry, to compare edges by.
func (e dyeEntry) generatorNodeID() string {
	return fmt.Sprintf("%s:%s|%s|%s|%s", KindGenerator, e.dir, e.kind, e.namespace, e.name)
}

// dyedTree is the tree with a dye literal appended to every generator entry, and the entries by dye
// key. A kustomization that does not parse as YAML is left as it is.
func dyedTree(tree map[string]string) (map[string]string, map[string]dyeEntry) {
	out := make(map[string]string, len(tree))
	entries := map[string]dyeEntry{}
	for _, p := range sortedKeys(tree) {
		out[p] = tree[p]
		if isKustomizationFile(p) {
			if dyed, ok := dyeKustomization(p, tree[p], entries); ok {
				out[p] = dyed
			}
		}
	}
	return out, entries
}

// dyeKustomization appends a dye literal to every generator entry of one kustomization, recording
// each entry under its dye key. ok is false when it holds no entry, or does not parse.
func dyeKustomization(p, content string, entries map[string]dyeEntry) (string, bool) {
	var k map[string]any
	if err := yaml.Unmarshal([]byte(content), &k); err != nil || k == nil {
		return "", false
	}
	dyed := false
	for _, field := range []struct{ name, kind string }{
		{"configMapGenerator", "ConfigMap"}, {"secretGenerator", "Secret"},
	} {
		var list []map[string]any
		raw, _ := k[field.name].([]any)
		for _, item := range raw {
			if m, ok := item.(map[string]any); ok {
				list = append(list, m)
			}
		}
		making := 0
		for _, m := range list {
			if makesObject(m) {
				making++
			}
		}
		for _, m := range list {
			key := fmt.Sprintf("zzdye%d", len(entries))
			literals, _ := m["literals"].([]any)
			m["literals"] = append(literals, key+"=1")
			ns, _ := m["namespace"].(string)
			name, _ := m["name"].(string)
			entries[key] = dyeEntry{dir: slashDir(p), kind: field.kind, namespace: ns, name: name,
				alone: making == 1 && makesObject(m)}
			dyed = true
		}
	}
	raw, err := yaml.Marshal(k)
	return string(raw), dyed && err == nil
}

// makesObject reports an entry with behavior create, none, or replace.
func makesObject(m map[string]any) bool {
	b, _ := m["behavior"].(string)
	return b == "" || b == "create" || b == "replace"
}

// hashSuffix is kustomize's name hash at the end of a generated name.
var hashSuffix = regexp.MustCompile(`-[a-z0-9]{10}$`)

// dyedObjectKey is a rendered object's key with any name hash taken off: the dye changes the hash.
func dyedObjectKey(dir, kind, namespace, name string) string {
	return dir + "|" + kind + "|" + namespace + "|" + hashSuffix.ReplaceAllString(name, "")
}

// dyesOf is, per render target and object (dyedObjectKey), the dye keys the object carries. An
// object whose key two objects share is left out: the dye cannot tell them apart.
func dyesOf(tree map[string]string) map[string][]string {
	dyed, _ := dyedTree(tree)
	files := make([]manifestedit.FileContent, 0, len(dyed))
	for _, p := range sortedKeys(dyed) {
		files = append(files, manifestedit.FileContent{Path: p, Content: []byte(dyed[p])})
	}
	r := manifestanalyzer.NewTreeRenderer(files, oracleRenderOptions())
	out := map[string][]string{}
	seen := map[string]int{}
	for _, root := range r.RenderTargets() {
		objects, err := r.Render(root)
		if err != nil {
			continue
		}
		for _, ro := range objects {
			key := dyedObjectKey(root, qualifiedKind(ro.Object), ro.Object.GetNamespace(), ro.Object.GetName())
			seen[key]++
			out[key] = dyeKeys(ro.Object)
		}
	}
	for key, n := range seen {
		if n > 1 {
			delete(out, key)
		}
	}
	return out
}

// dyeKeys are the dye keys among an object's data keys.
func dyeKeys(obj *unstructured.Unstructured) []string {
	data, _, _ := unstructured.NestedMap(obj.Object, "data")
	var out []string
	for k := range data {
		if strings.HasPrefix(k, "zzdye") {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// generatorAttributionProblems holds the graph's generator edges of one tree to its dyed render.
func generatorAttributionProblems(name string, tree map[string]string, g *Graph) []string {
	_, entries := dyedTree(tree)
	byNode := map[string]string{}
	for key, e := range entries {
		if _, dup := byNode[e.generatorNodeID()]; dup {
			byNode[e.generatorNodeID()] = "" // two entries of one identity: the dye cannot say which
			continue
		}
		byNode[e.generatorNodeID()] = key
	}
	dyes := dyesOf(tree)
	out, drawn := unsoundEdges(name, g, byNode, dyes)
	out = append(out, missingEdges(name, g, entries, byNode, dyes, drawn)...)
	slices.Sort(out)
	return out
}

// renderedDyes are the dyes the object of a rendered node carries, and whether the dyed render
// holds it.
func renderedDyes(id string, dyes map[string][]string) ([]string, bool) {
	parts := strings.Split(strings.TrimPrefix(id, string(KindRendered)+":"), "|")
	carried, ok := dyes[dyedObjectKey(parts[0], parts[1], parts[2], parts[3])]
	return carried, ok
}

// unsoundEdges lists every generator → rendered edge whose object does not carry the entry's dye,
// and returns every such edge drawn, as "<generator> <rendered>".
func unsoundEdges(name string, g *Graph, byNode map[string]string, dyes map[string][]string,
) ([]string, map[string]struct{}) {
	drawn := map[string]struct{}{}
	var out []string
	for _, e := range g.Edges() {
		if e.Kind != EdgeProduces || g.Kind(e.From) != KindGenerator || g.Kind(e.To) != KindRendered {
			continue
		}
		drawn[e.From+" "+e.To] = struct{}{}
		carried, rendered := renderedDyes(e.To, dyes)
		if dye := byNode[e.From]; rendered && dye != "" && !slices.Contains(carried, dye) {
			out = append(out, fmt.Sprintf("%s: %s produces %s, which the render fills from %v", name, e.From, e.To,
				carried))
		}
	}
	return out, drawn
}

// missingEdges lists every object of a root an entry alone in its kustomization fills that the
// graph does not draw it producing.
func missingEdges(name string, g *Graph, entries map[string]dyeEntry, byNode map[string]string,
	dyes map[string][]string, drawn map[string]struct{},
) []string {
	var out []string
	for _, root := range g.roots() {
		f := g.st.frags.at(fragRender + root)
		if f == nil {
			continue
		}
		for _, id := range f.ids {
			carried, _ := renderedDyes(id, dyes)
			for _, dye := range carried {
				e := entries[dye]
				_, ok := drawn[e.generatorNodeID()+" "+id]
				if e.alone && byNode[e.generatorNodeID()] == dye && !ok {
					out = append(out, fmt.Sprintf("%s: %s, alone in its kustomization, fills %s and does not "+
						"produce it", name, e.generatorNodeID(), id))
				}
			}
		}
	}
	return out
}

// attributionProblems holds every described scenario's generator edges to its dyed render, before
// and after each commit.
func attributionProblems(t testing.TB) []string {
	var out []string
	for _, sc := range loadScenarios(t) {
		tree := sc.tree
		trees := []map[string]string{tree}
		for _, c := range sc.commits {
			tree = applyCommit(tree, c)
			trees = append(trees, tree)
		}
		for i, tr := range trees {
			if !holdsGenerator(tr) {
				continue
			}
			g := New(scenarioFiles(tr), Options{SelfURLs: sc.self, Appliers: sc.appliers})
			out = append(out, generatorAttributionProblems(fmt.Sprintf("%s (commit %d)", sc.name, i), tr, g)...)
		}
	}
	return out
}

// holdsGenerator reports a tree whose kustomizations may declare a generator.
func holdsGenerator(tree map[string]string) bool {
	for p, content := range tree {
		if isKustomizationFile(p) && strings.Contains(content, "Generator") {
			return true
		}
	}
	return false
}

func TestGeneratorAttribution_EveryEdgeIsTheEntryTheDyedRenderNames(t *testing.T) {
	for _, p := range attributionProblems(t) {
		t.Error(p)
	}
}
