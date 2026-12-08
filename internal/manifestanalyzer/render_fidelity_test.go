// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

type renderFidelityWant struct {
	Condition   string `yaml:"condition"`
	Reason      string `yaml:"reason"`
	Divergences []struct {
		Field string `yaml:"field"`
		Token string `yaml:"token"`
	} `yaml:"divergences"`
}

// TestRenderTokenDivergences_Fixtures keeps the render-vs-live contract in an isolated corpus.
// The fixtures deliberately do not use the broader layout corpus: each one owns both the Git
// tree and its sanitized live object, which is the only honest input to this predicate.
func TestRenderTokenDivergences_Fixtures(t *testing.T) {
	root := filepath.Join("testdata", "render-fidelity")
	entries, err := os.ReadDir(root)
	require.NoError(t, err)

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		t.Run(name, func(t *testing.T) {
			fixtureRoot := filepath.Join(root, name)
			want := readRenderFidelityWant(t, filepath.Join(fixtureRoot, "want.yaml"))
			rendered := renderFidelityFixture(t, filepath.Join(fixtureRoot, "git"))
			live := readRenderFidelityObject(t, filepath.Join(fixtureRoot, "live.yaml"))

			got := RenderTokenDivergences(rendered, live)
			if want.Condition == "True" {
				require.Equal(t, "Succeeded", want.Reason)
				require.Empty(t, got)
				return
			}
			require.Equal(t, "False", want.Condition)
			require.Equal(t, "RenderDoesNotMatchLive", want.Reason)
			require.Len(t, got, len(want.Divergences))
			for index, expected := range want.Divergences {
				require.Equal(t, expected.Field, got[index].Field)
				require.Equal(t, expected.Token, got[index].Token)
			}
		})
	}
}

func readRenderFidelityWant(t *testing.T, path string) renderFidelityWant {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	var want renderFidelityWant
	require.NoError(t, yaml.Unmarshal(content, &want))
	return want
}

func renderFidelityFixture(t *testing.T, root string) map[string]interface{} {
	t.Helper()
	files := readYAMLTree(t, root)
	for _, file := range files {
		if filepath.Base(file.Path) != "kustomization.yaml" && filepath.Base(file.Path) != "kustomization.yml" {
			continue
		}
		rendered, err := renderRoot(files, ".")
		require.NoError(t, err)
		require.Len(t, rendered, 1, "each render-fidelity fixture owns exactly one object")
		return rendered[0].Object.Object
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	require.Len(t, files, 1, "a plain render-fidelity fixture has one manifest")
	return readRenderFidelityObject(t, filepath.Join(root, files[0].Path))
}

func readRenderFidelityObject(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	var object map[string]interface{}
	require.NoError(t, yaml.Unmarshal(content, &object))
	return (&unstructured.Unstructured{Object: object}).Object
}

// TestRenderTokenDivergencesPredicted_ATypedSubstitution: Flux substitutes text, so a token can land
// as an integer or a boolean. A live value equal to that prediction is the substitution, whatever Go
// type each side decoded it as; another value is an edit over the token, refused with the prediction.
func TestRenderTokenDivergencesPredicted_ATypedSubstitution(t *testing.T) {
	rendered := map[string]interface{}{"spec": map[string]interface{}{"replicas": "${REPLICAS}"}}
	predicted := map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(3)}}
	live := map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3)}}
	assert.Empty(t, RenderTokenDivergencesPredicted(rendered, live, predicted))
	assert.Equal(t, "${REPLICAS}", live["spec"].(map[string]interface{})["replicas"], "the token is put back")

	edited := map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(4)}}
	got := RenderTokenDivergencesPredicted(rendered, edited, predicted)
	assert.Equal(t, []RenderDivergence{{Field: "spec.replicas", Token: "${REPLICAS}", Predicted: "3",
		Substituted: true}}, got)
}

// TestSameScalar_ComparesNumbersExactly: a live value is the substitution only when it is the
// predicted value exactly. Two integers compare as integers, so adjacent ones past 2^53, which share a
// float64, stay distinct. An integer and a float compare only where a float64 holds every integer:
// past 2^53 the float may be a distinct integer rounded, so the two are not proven equal.
func TestSameScalar_ComparesNumbersExactly(t *testing.T) {
	const big = int64(1) << 53
	for _, tc := range []struct {
		name string
		a, b interface{}
		same bool
	}{
		{name: "an integer and its float", a: int64(3), b: float64(3), same: true},
		{name: "an int and an int64", a: 3, b: int64(3), same: true},
		{name: "adjacent integers past 2^53", a: big, b: big + 1},
		{name: "adjacent negative integers past 2^53", a: -big, b: -big - 1},
		{name: "equal integers past 2^53", a: big + 1, b: big + 1, same: true},
		{name: "2^53 and its float", a: big, b: float64(big), same: true},
		{name: "an integer past 2^53 and the float it rounds to", a: big + 1, b: float64(big + 1)},
		{name: "a float past 2^53 and the integer it holds", a: float64(big) * 2, b: big * 2},
		{name: "an integer and a fraction", a: int64(3), b: 3.5},
		{name: "an integer and NaN", a: int64(0), b: math.NaN()},
		{name: "two floats", a: float32(0.5), b: 0.5, same: true},
		{name: "a number and its text", a: int64(3), b: "3"},
		{name: "two strings", a: "x", b: "x", same: true},
		{name: "two booleans that differ", a: true, b: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.same, sameScalar(tc.a, tc.b))
			assert.Equal(t, tc.same, sameScalar(tc.b, tc.a), "either way round")
		})
	}
}

// TestRenderTokenDivergencesPredicted_ALargeIntegerEditIsRefused: an edit of a token-backed integer
// to the next integer past 2^53 is an edit, refused with the prediction, not taken for the
// substitution and replaced by the token.
func TestRenderTokenDivergencesPredicted_ALargeIntegerEditIsRefused(t *testing.T) {
	rendered := map[string]interface{}{"spec": map[string]interface{}{"limit": "${LIMIT}"}}
	predicted := map[string]interface{}{"spec": map[string]interface{}{"limit": int64(9007199254740992)}}
	edited := map[string]interface{}{"spec": map[string]interface{}{"limit": int64(9007199254740993)}}
	got := RenderTokenDivergencesPredicted(rendered, edited, predicted)
	assert.Equal(t, []RenderDivergence{{Field: "spec.limit", Token: "${LIMIT}", Predicted: "9007199254740992",
		Substituted: true}}, got)
	assert.Equal(t, int64(9007199254740993), edited["spec"].(map[string]interface{})["limit"],
		"the edited value stays")
}
