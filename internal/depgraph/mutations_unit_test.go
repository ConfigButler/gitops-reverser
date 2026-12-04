// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of the mutation generator: every mutation must change the tree it names, and leave the
// rest of it alone, or the corpus coverage proves less than it claims.

func TestMutateLeaf(t *testing.T) {
	obj := map[string]any{
		"apiVersion": "v1", "kind": "X", "metadata": map[string]any{"name": "keep"},
		"data": map[string]any{"a": "one", "z": int64(1)},
		"spec": map[string]any{"list": []any{false, "tail"}},
	}
	require.True(t, mutateLeaf(obj, false))
	assert.Equal(t, "one-mutated", obj["data"].(map[string]any)["a"], "first: data.a, keys in order")
	require.True(t, mutateLeaf(obj, true))
	assert.Equal(t, "tail-mutated", obj["spec"].(map[string]any)["list"].([]any)[1], "last: the list's tail")
	assert.Equal(t, "keep", obj["metadata"].(map[string]any)["name"], "metadata is never a value")

	assert.False(t, mutateLeaf(map[string]any{"kind": "X", "metadata": map[string]any{}}, false))
	v, ok := mutateValue(true, false)
	assert.True(t, ok)
	assert.Equal(t, false, v)
	v, _ = mutateValue(2, false)
	assert.Equal(t, 3, v)
}

func TestSplitAndJoinBodies(t *testing.T) {
	content := []byte(coverageConfigMap("a", "", "blue") + "---\n---\n" + coverageConfigMap("b", "", "blue"))
	bodies := splitBodies(content)
	require.Len(t, bodies, 3, "the empty document keeps its index")
	joined := string(joinBodies(bodies))
	assert.Equal(t, 1, strings.Count(joined, "---"), "the empty document is dropped on the way back")
	assert.Equal(t, []string{"doc:x.yaml#ConfigMap/a", "doc:x.yaml#ConfigMap/b"},
		docIDs(parseDocuments("x.yaml", []byte(joined))))
}

func docIDs(docs []sourceDoc) []string {
	var out []string
	for _, d := range docs {
		out = append(out, d.id)
	}
	return out
}

// Every generated mutation changes the tree, and a document edit changes only its document.
func TestGenerateMutations(t *testing.T) {
	tree := map[string][]byte{
		"app/kustomization.yaml": []byte(coverageKustomization + "resources: [all.yaml]\n"),
		"app/all.yaml": []byte(coverageConfigMap("first", "", "blue") + "---\n" +
			coverageConfigMap("second", "", "blue")),
		"app/config.env": []byte("KEY=value\n"),
	}
	mutations := generateMutations(tree)
	var names []string
	for _, m := range mutations {
		names = append(names, m.name)
		after, ok := m.apply(tree)
		if !ok {
			continue
		}
		assert.NotEqual(t, tree, after, m.name)
	}
	for _, want := range []string{
		"add file app/zz-depgraph-added.yaml",
		"append doc app/all.yaml",
		"append line app/config.env",
		"common annotation app/kustomization.yaml",
		"drop last resource app/kustomization.yaml",
		"first value doc app/all.yaml#ConfigMap/first",
		"namespace app/kustomization.yaml",
		"remove doc app/all.yaml#ConfigMap/second",
		"rename doc app/all.yaml#ConfigMap/second",
		"rename file app/config.env",
	} {
		assert.Contains(t, names, want)
	}
	assert.IsIncreasing(t, names, "sorted and distinct, so the export is stable")

	for _, m := range mutations {
		if m.name != "first value doc app/all.yaml#ConfigMap/second" {
			continue
		}
		after, ok := m.apply(tree)
		require.True(t, ok)
		changed := ChangedNodes(filesOf(tree), filesOf(after))
		assert.Equal(t, []string{"doc:app/all.yaml#ConfigMap/second", "file:./**", "file:app/**"}, changed,
			"the sibling document is untouched")
	}
}

// The deployer mutations set a Flux targetNamespace and every variable the tree uses inline.
func TestDeployerMutations(t *testing.T) {
	files := coverageFiles(fluxTree(nil))
	var names []string
	for _, m := range deployerMutations(files) {
		names = append(names, m.name)
		if !strings.HasPrefix(m.name, "substitute inline") {
			continue
		}
		after, ok := m.apply(treeOf(files))
		require.True(t, ok)
		assert.Contains(t, string(after["clusters/prod/sync.yaml"]), "color: depgraph-mutated")
	}
	decl := "doc clusters/prod/sync.yaml#Kustomization.kustomize.toolkit.fluxcd.io/flux-system/app"
	assert.Equal(t, []string{"target namespace " + decl, "substitute inline " + decl}, names)
}
