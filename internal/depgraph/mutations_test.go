// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Generated mutations: docs/future/spike-2-0-dependency-graph.md, "Change coverage over the corpus".
//
// The hand-written coverage cases each change one tree in one way. The generator below changes
// every fixture of the layout corpus in every way it knows, one change at a time, so a rule that
// holds for the hand-written cases is also held to trees nobody wrote with the rule in mind.
// Every change is deterministic, so a miss reproduces from its name alone.

// mutation is one generated change to a tree.
type mutation struct {
	// name says what changes, and where: "value doc a.yaml#ConfigMap/x".
	name string
	// apply returns the changed tree, or false when the change does not apply to this tree.
	apply func(tree map[string][]byte) (map[string][]byte, bool)
}

// mutationMarker is the text every generated value carries, so a reader can find it in a diff.
const mutationMarker = "mutated"

// generateMutations lists every change the generator makes to one tree, sorted by name.
func generateMutations(tree map[string][]byte) []mutation {
	var out []mutation
	dirs := map[string]struct{}{}
	for _, p := range sortedKeys(tree) {
		content := tree[p]
		out = append(out, fileMutations(p)...)
		switch {
		case isKustomizationFile(p) && !isFluxKustomizationCR(content):
			out = append(out, kustomizationMutations(p)...)
		case holdsDocuments(p, content):
			dirs[slashDir(p)] = struct{}{}
			out = append(out, appendDocument(p), breakFile(p), repairFile(p))
			for i, body := range splitBodies(content) {
				obj, ok := parseObject(body)
				if !ok {
					continue
				}
				out = append(out, documentMutations(p, i, docLabel(p, obj, i))...)
			}
		case isInputFile(p):
			out = append(out, appendLine(p))
		}
	}
	for _, dir := range sortedKeys(dirs) {
		out = append(out, addFile(dir))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// isInputFile is a file a generator reads line by line: an env or properties file.
func isInputFile(p string) bool {
	switch path.Ext(p) {
	case ".env", ".properties", ".txt":
		return true
	}
	return false
}

func docLabel(p string, obj *unstructured.Unstructured, i int) string {
	return docKey(p, obj, i)
}

// splitBodies is every document body of a file, empty ones included, in order: the same
// indexes manifestedit.DocumentBody uses.
func splitBodies(content []byte) []string {
	var out []string
	for _, body := range documentBodies(content) {
		out = append(out, string(body))
	}
	return out
}

func parseObject(body string) (*unstructured.Unstructured, bool) {
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(body), &obj.Object); err != nil || obj.GetKind() == "" {
		return nil, false
	}
	return obj, true
}

// joinBodies writes documents back into one file, each ending in a newline.
func joinBodies(bodies []string) []byte {
	var parts []string
	for _, b := range bodies {
		if strings.TrimSpace(b) == "" {
			continue
		}
		if !strings.HasSuffix(b, "\n") {
			b += "\n"
		}
		parts = append(parts, b)
	}
	return []byte(strings.Join(parts, "---\n"))
}

func cloneTree(tree map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(tree))
	for p, c := range tree {
		out[p] = c
	}
	return out
}

// fileMutations delete a file, and rename it within its directory.
func fileMutations(p string) []mutation {
	return []mutation{
		{name: "delete file " + p, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
			out := cloneTree(tree)
			delete(out, p)
			return out, true
		}},
		{name: "rename file " + p, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
			renamed := path.Join(slashDir(p), "renamed-"+path.Base(p))
			if _, taken := tree[renamed]; taken {
				return nil, false
			}
			out := cloneTree(tree)
			out[renamed] = out[p]
			delete(out, p)
			return out, true
		}},
	}
}

// documentMutations change one document of a file: a value, an annotation, a label, its name,
// or the document itself going away.
func documentMutations(p string, index int, label string) []mutation {
	edit := func(kind string, change func(obj *unstructured.Unstructured) bool) mutation {
		return editDocument(kind+" doc "+label, p, index, change)
	}
	return []mutation{
		edit("first value", func(obj *unstructured.Unstructured) bool { return mutateLeaf(obj.Object, false) }),
		edit("last value", func(obj *unstructured.Unstructured) bool { return mutateLeaf(obj.Object, true) }),
		edit("annotate", func(obj *unstructured.Unstructured) bool {
			annotations := obj.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations["depgraph.test/"+mutationMarker] = "true"
			obj.SetAnnotations(annotations)
			return true
		}),
		edit("label", func(obj *unstructured.Unstructured) bool {
			labels := obj.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels["depgraph-test"] = mutationMarker
			obj.SetLabels(labels)
			return true
		}),
		edit("add data key", func(obj *unstructured.Unstructured) bool {
			if obj.GetKind() != "ConfigMap" {
				return false
			}
			return unstructured.SetNestedField(obj.Object, "x", "data", "depgraph_"+mutationMarker) == nil
		}),
		edit("rename", func(obj *unstructured.Unstructured) bool {
			if obj.GetName() == "" {
				return false
			}
			obj.SetName(obj.GetName() + "-" + mutationMarker)
			return true
		}),
		{name: "remove doc " + label, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
			bodies := splitBodies(tree[p])
			bodies = slices.Delete(bodies, index, index+1)
			out := cloneTree(tree)
			if content := joinBodies(bodies); len(content) > 0 {
				out[p] = content
			} else {
				delete(out, p)
			}
			return out, true
		}},
	}
}

// editDocument is a mutation that rewrites one document of a file and leaves the others' bytes.
func editDocument(name, p string, index int, change func(obj *unstructured.Unstructured) bool) mutation {
	return mutation{name: name, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
		bodies := splitBodies(tree[p])
		if index >= len(bodies) {
			return nil, false
		}
		obj, ok := parseObject(bodies[index])
		if !ok || !change(obj) {
			return nil, false
		}
		raw, err := yaml.Marshal(obj.Object)
		if path.Ext(p) == ".json" {
			raw, err = json.Marshal(obj.Object)
		}
		if err != nil {
			return nil, false
		}
		bodies[index] = string(raw)
		out := cloneTree(tree)
		out[p] = joinBodies(bodies)
		return out, true
	}}
}

// mutateLeaf changes the first (or the last) scalar of an object outside apiVersion, kind and
// metadata, walking keys in sorted order: a string gains a suffix, a number grows by one, a
// boolean flips. It reports false when the object has no such scalar.
func mutateLeaf(obj map[string]any, last bool) bool {
	keys := sortedKeys(obj)
	if last {
		slices.Reverse(keys)
	}
	for _, k := range keys {
		if k == "apiVersion" || k == "kind" || k == "metadata" {
			continue
		}
		if v, ok := mutateValue(obj[k], last); ok {
			obj[k] = v
			return true
		}
	}
	return false
}

func mutateValue(v any, last bool) (any, bool) {
	switch x := v.(type) {
	case string:
		return x + "-" + mutationMarker, true
	case int:
		return x + 1, true
	case int64:
		return x + 1, true
	case float64:
		return x + 1, true
	case bool:
		return !x, true
	case map[string]any:
		return mutateMap(x, last)
	case []any:
		return mutateList(x, last)
	}
	return nil, false
}

func mutateMap(m map[string]any, last bool) (any, bool) {
	keys := sortedKeys(m)
	if last {
		slices.Reverse(keys)
	}
	for _, k := range keys {
		if nv, ok := mutateValue(m[k], last); ok {
			m[k] = nv
			return m, true
		}
	}
	return nil, false
}

func mutateList(list []any, last bool) (any, bool) {
	order := make([]int, len(list))
	for i := range list {
		order[i] = i
	}
	if last {
		slices.Reverse(order)
	}
	for _, i := range order {
		if nv, ok := mutateValue(list[i], last); ok {
			list[i] = nv
			return list, true
		}
	}
	return nil, false
}

// generatedConfigMap is the object the generator adds: in a new file, or appended to one.
func generatedConfigMap(name string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  state: " + mutationMarker + "\n"
}

func appendDocument(p string) mutation {
	return mutation{name: "append doc " + p, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
		if path.Ext(p) == ".json" {
			return nil, false // one object per JSON file
		}
		bodies := append(splitBodies(tree[p]), generatedConfigMap("depgraph-appended"))
		out := cloneTree(tree)
		out[p] = joinBodies(bodies)
		return out, true
	}}
}

// breakFile makes a manifest file one a reader cannot decode whole: a JSON file cut short, a YAML
// file given a document that is not an object after the ones it holds.
func breakFile(p string) mutation {
	return mutation{name: "break file " + p, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
		out := cloneTree(tree)
		if path.Ext(p) == ".json" {
			out[p] = append(bytes.Clone(bytes.TrimRight(tree[p], "}\n")), ',')
			return out, true
		}
		out[p] = joinBodies(append(splitBodies(tree[p]), "- broken by "+mutationMarker+"\n"))
		return out, true
	}}
}

// repairFile drops every document of a file that does not decode to an object with a kind: the
// way back from breakFile, and from a broken file the tree started with.
func repairFile(p string) mutation {
	return mutation{name: "repair file " + p, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
		if path.Ext(p) == ".json" {
			return nil, false
		}
		var kept []string
		for _, body := range splitBodies(tree[p]) {
			if _, ok := parseObject(body); ok {
				kept = append(kept, body)
			}
		}
		repaired := joinBodies(kept)
		if bytes.Equal(repaired, tree[p]) || len(kept) == 0 {
			return nil, false
		}
		out := cloneTree(tree)
		out[p] = repaired
		return out, true
	}}
}

func addFile(dir string) mutation {
	p := path.Join(dir, "zz-depgraph-added.yaml")
	return mutation{name: "add file " + p, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
		if _, taken := tree[p]; taken {
			return nil, false
		}
		out := cloneTree(tree)
		out[p] = []byte(generatedConfigMap("depgraph-added"))
		return out, true
	}}
}

func appendLine(p string) mutation {
	return mutation{name: "append line " + p, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
		out := cloneTree(tree)
		content := string(tree[p])
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		out[p] = []byte(content + "depgraph_" + mutationMarker + "=1\n")
		return out, true
	}}
}

// kustomizationMutations change a build file: one more common annotation, its last resource
// dropped, and a namespace set or changed.
func kustomizationMutations(p string) []mutation {
	edit := func(kind string, change func(k map[string]any) bool) mutation {
		return mutation{name: kind + " " + p, apply: func(tree map[string][]byte) (map[string][]byte, bool) {
			var k map[string]any
			if err := yaml.Unmarshal(tree[p], &k); err != nil || k == nil || !change(k) {
				return nil, false
			}
			raw, err := yaml.Marshal(k)
			if err != nil {
				return nil, false
			}
			out := cloneTree(tree)
			out[p] = raw
			return out, true
		}}
	}
	return []mutation{
		edit("common annotation", func(k map[string]any) bool {
			annotations, _ := k["commonAnnotations"].(map[string]any)
			if annotations == nil {
				annotations = map[string]any{}
			}
			annotations["depgraph.test/"+mutationMarker] = "true"
			k["commonAnnotations"] = annotations
			return true
		}),
		edit("drop last resource", func(k map[string]any) bool {
			resources, _ := k["resources"].([]any)
			if len(resources) == 0 {
				return false
			}
			k["resources"] = resources[:len(resources)-1]
			return true
		}),
		edit("namespace", func(k map[string]any) bool {
			k["namespace"] = "depgraph-" + mutationMarker
			return true
		}),
	}
}

// treeOf and filesOf convert between the generator's map and the graph's file list.
func treeOf(files []manifestedit.FileContent) map[string][]byte {
	return contentByPath(files)
}

func filesOf(tree map[string][]byte) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(tree))
	for _, p := range sortedKeys(tree) {
		out = append(out, manifestedit.FileContent{Path: p, Content: tree[p]})
	}
	return out
}

func (m mutation) String() string { return fmt.Sprintf("mutation(%s)", m.name) }

// deployerMutations change what a deployer does rather than what it reads: a Flux
// targetNamespace, every substitution variable the tree uses set inline, and an Argo CD
// destination namespace and directory recursion. A ConfigMap a Kustomization substitutes from is
// emptied, or given a variable no object uses: either can switch the substitution on or off.
func deployerMutations(files []manifestedit.FileContent) []mutation {
	vars := envsubstNames(files)
	sources := substitutionSourceNames(files)
	var out []mutation
	for _, f := range files {
		p := filepathToSlash(f.Path)
		if !isYAMLPath(p) {
			continue
		}
		for i, body := range splitBodies(f.Content) {
			obj, ok := parseObject(body)
			if !ok {
				continue
			}
			label := docKey(p, obj, i)
			group, _, _ := strings.Cut(obj.GetAPIVersion(), "/")
			switch {
			case group == groupFluxKustomize && obj.GetKind() == "Kustomization":
				out = append(out, fluxMutations(p, i, label, vars)...)
			case group == groupArgo && (obj.GetKind() == "Application" || obj.GetKind() == "ApplicationSet"):
				out = append(out, argoMutations(p, i, label, obj.GetKind() == "ApplicationSet")...)
			case obj.GetKind() == "ConfigMap" && slices.Contains(sources, obj.GetName()):
				out = append(out, sourceMutations(p, i, label)...)
			}
		}
	}
	return out
}

// sourceMutations empty a substitution source, or give it a variable no object uses.
func sourceMutations(p string, i int, label string) []mutation {
	return []mutation{
		editDocument("empty substitution source doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			_, had := obj.Object["data"]
			obj.Object["data"] = map[string]any{}
			return had
		}),
		editDocument("unused variable in doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			return unstructured.SetNestedField(obj.Object, "x", "data", "unused_"+mutationMarker) == nil
		}),
	}
}

// substitutionSourceNames are the ConfigMaps some Kustomization substitutes from.
func substitutionSourceNames(files []manifestedit.FileContent) []string {
	set := map[string]struct{}{}
	for _, f := range files {
		for _, body := range splitBodies(f.Content) {
			obj, ok := parseObject(body)
			if !ok || obj.GetKind() != "Kustomization" {
				continue
			}
			refs, _, _ := unstructured.NestedSlice(obj.Object, "spec", "postBuild", "substituteFrom")
			for _, r := range refs {
				if ref, ok := r.(map[string]any); ok && ref["kind"] == "ConfigMap" {
					name, _ := ref["name"].(string)
					set[name] = struct{}{}
				}
			}
		}
	}
	return sortedKeys(set)
}

func fluxMutations(p string, i int, label string, vars []string) []mutation {
	out := []mutation{editDocument("target namespace doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
		return unstructured.SetNestedField(obj.Object, "depgraph-"+mutationMarker, "spec", "targetNamespace") == nil
	})}
	if len(vars) > 0 {
		out = append(out, editDocument("substitute inline doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			inline, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "postBuild", "substitute")
			if inline == nil {
				inline = map[string]string{}
			}
			for _, v := range vars {
				inline[v] = "depgraph-" + mutationMarker
			}
			return unstructured.SetNestedStringMap(obj.Object, inline, "spec", "postBuild", "substitute") == nil
		}))
	}
	return out
}

func argoMutations(p string, i int, label string, set bool) []mutation {
	spec := []string{"spec"}
	if set {
		spec = []string{"spec", "template", "spec"}
	}
	field := func(f ...string) []string { return append(append([]string(nil), spec...), f...) }
	return []mutation{
		editDocument("destination namespace doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			return unstructured.SetNestedField(obj.Object, "depgraph-"+mutationMarker,
				field("destination", "namespace")...) == nil
		}),
		editDocument("directory include doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			if _, found, _ := unstructured.NestedMap(obj.Object, field("source")...); !found {
				return false
			}
			return unstructured.SetNestedField(obj.Object, "{*.json,*-a.yaml,source.yaml}",
				field("source", "directory", "include")...) == nil
		}),
		editDocument("directory recurse doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			if _, found, _ := unstructured.NestedMap(obj.Object, field("source")...); !found {
				return false
			}
			recurse, _, _ := unstructured.NestedBool(obj.Object, field("source", "directory", "recurse")...)
			return unstructured.SetNestedField(obj.Object, !recurse, field("source", "directory", "recurse")...) == nil
		}),
	}
}
