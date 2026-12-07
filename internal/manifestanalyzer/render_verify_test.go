// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// countingBuilds builds through a TreeRenderer and counts the directories it was asked for.
type countingBuilds struct {
	r     *TreeRenderer
	built map[string]int
}

func (c countingBuilds) Render(dir string) ([]RenderedEvidence, error) {
	c.built[dir]++
	return c.r.Render(dir)
}

func countedBuilds(files []manifestedit.FileContent) countingBuilds {
	return countingBuilds{r: NewTreeRenderer(files, TreeRenderOptions{}), built: map[string]int{}}
}

// verifyTree is two render roots: a and b, one ConfigMap each.
func verifyTree(aColor, bColor string) []manifestedit.FileContent {
	cm := func(name, color string) []byte {
		return []byte(
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  color: " + color + "\n",
		)
	}
	return []manifestedit.FileContent{
		{Path: "a/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		{Path: "a/cm.yaml", Content: cm("a", aColor)},
		{Path: "b/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		{Path: "b/cm.yaml", Content: cm("b", bColor)},
	}
}

// verifyIntent is the write of root a's ConfigMap with the color red.
func verifyIntent(governed bool) WriteIntent {
	const color = "red"
	desired := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "a"},
		"data": map[string]interface{}{"color": color},
	}}
	return WriteIntent{SourcePath: "a/cm.yaml", Kind: "ConfigMap", Name: "a", Desired: desired, Governed: governed}
}

func reachedOnly(roots ...string) func(string) bool {
	return func(root string) bool {
		for _, r := range roots {
			if r == root {
				return true
			}
		}
		return false
	}
}

// A root the write does not reach is not compared: the graph proved its render unchanged. Here the
// tree after changes b without an intent, which a comparison of b would refuse; the check builds b
// only to see that it renders no object an intent checks, and passes. With an unchecked intent
// nothing calls for b at all, and it is never built.
func TestVerifyBatchRenders_ComparesTheReachedRootsOnly(t *testing.T) {
	before, after := verifyTree("blue", "blue"), verifyTree("red", "green")
	require.NoError(t, VerifyBatchRenders(before, after, []WriteIntent{verifyIntent(false)},
		RenderSources{Reached: reachedOnly("a")}, VerifyOptions{}))

	unchecked := verifyIntent(false)
	unchecked.Unchecked, unchecked.Desired = true, nil
	was, now := countedBuilds(before), countedBuilds(after)
	require.NoError(t, VerifyBatchRenders(before, after, []WriteIntent{unchecked},
		RenderSources{Before: was, After: now, Reached: reachedOnly("a")}, VerifyOptions{}))
	assert.Equal(t, map[string]int{"a": 1}, was.built)
	assert.Equal(t, map[string]int{"a": 1}, now.built)
}

// Without an answer from the graph every root is compared, and a change no intent names in
// either root refuses the write.
func TestVerifyBatchRenders_NoAnswerComparesEveryRoot(t *testing.T) {
	before, after := verifyTree("blue", "blue"), verifyTree("red", "green")
	err := VerifyBatchRenders(before, after, []WriteIntent{verifyIntent(false)},
		RenderSources{}, VerifyOptions{})
	var refused *RenderRefusedError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, []string{"the write also changes what render root b renders for ConfigMap/b (from b/cm.yaml), " +
		"which it never set out to write"}, refused.Reasons)
}

// A root that renders an object an intent checks is compared even when the graph says the write
// changes nothing there: an unchanged render is what an overlay shadowing the edited field
// produces, and the object then does not render to the live one. Governed or not, the write is
// refused. An unchecked intent (a field patch, a sensitive document) has nothing to compare, and is
// compared only where the write reaches.
func TestVerifyBatchRenders_ComparesTheRootsAnIntentChecks(t *testing.T) {
	tree := verifyTree("blue", "blue")
	sources := func() RenderSources {
		return RenderSources{Before: countedBuilds(tree), After: countedBuilds(tree), Reached: reachedOnly()}
	}

	for _, governed := range []bool{true, false} {
		err := VerifyBatchRenders(tree, tree, []WriteIntent{verifyIntent(governed)}, sources(),
			VerifyOptions{})
		var refused *RenderRefusedError
		require.ErrorAs(t, err, &refused, "governed: %t", governed)
		assert.Equal(t, []string{"in render root a, ConfigMap/a (from a/cm.yaml) does not render to the live " +
			"object after the write"}, refused.Reasons)
	}

	unchecked := verifyIntent(false)
	unchecked.Unchecked, unchecked.Desired = true, nil
	s := sources()
	require.NoError(t, VerifyBatchRenders(tree, tree, []WriteIntent{unchecked}, s, VerifyOptions{}))
	assert.Empty(t, s.After.(countingBuilds).built, "no root is built for an unchecked intent")
}
