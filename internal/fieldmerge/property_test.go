// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/kube-openapi/pkg/schemaconv"
	"k8s.io/kube-openapi/pkg/spec3"
	smdschema "sigs.k8s.io/structured-merge-diff/v6/schema"
	"sigs.k8s.io/structured-merge-diff/v6/typed"
)

// The properties here hold for every object, so they are checked over many Deployments and changes of them, with the
// declarations of a real API server.

// deploymentChanges makes a Deployment, and changes of one.
type deploymentChanges struct {
	*rand.Rand

	// only, when set, keeps to adding and changing: nothing is removed or put in another order.
	only bool
}

func (r deploymentChanges) value() string { return fmt.Sprintf("v%d", r.IntN(1000)) }

func (r deploymentChanges) deployment(t testing.TB) map[string]any {
	items := func(n int, item func(i int) string) string {
		out := make([]string, n)
		for i := range out {
			out[i] = item(i)
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	return decoded(
		t,
		fmt.Sprintf(
			`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"d","labels":{"a":%q,"b":%q}},
		"spec":{"replicas":%d,"selector":{"matchLabels":{"a":%q}},"template":{"spec":{"containers":%s,"volumes":%s}}}}`,
			r.value(),
			r.value(),
			r.IntN(5),
			r.value(),
			items(1+r.IntN(3), func(i int) string {
				return fmt.Sprintf(
					`{"name":"c%d","image":%q,"args":[%q],"env":%s,"ports":[{"containerPort":80,"protocol":"TCP"}]}`,
					i,
					r.value(),
					r.value(),
					items(
						1+r.IntN(3),
						func(i int) string { return fmt.Sprintf(`{"name":"E%d","value":%q}`, i, r.value()) },
					),
				)
			}),
			items(
				1+r.IntN(3),
				func(i int) string { return fmt.Sprintf(`{"name":"vol%d","configMap":{"name":%q}}`, i, r.value()) },
			),
		),
	)
}

func decoded(t testing.TB, raw string) map[string]any {
	t.Helper()
	out := map[string]any{}
	require.NoError(t, utiljson.Unmarshal([]byte(raw), &out))
	return out
}

// changed is object after a few changes.
func (r deploymentChanges) changed(object map[string]any) map[string]any {
	out := runtime.DeepCopyJSON(object)
	for range 1 + r.IntN(3) {
		pod := out["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		switch r.IntN(5) {
		case 0:
			out["spec"].(map[string]any)["replicas"] = int64(r.IntN(100))
		case 1:
			labels := out["metadata"].(map[string]any)["labels"].(map[string]any)
			name := string(rune('a' + r.IntN(5)))
			if _, held := labels[name]; held && !r.only && r.IntN(2) == 0 {
				delete(labels, name)
			} else {
				labels[name] = r.value()
			}
		case 2:
			pod["volumes"] = r.changedItems(pod["volumes"].([]any), func(name string) map[string]any {
				return map[string]any{"name": "vol" + name, "configMap": map[string]any{"name": r.value()}}
			}, func(item map[string]any) { item["configMap"].(map[string]any)["name"] = r.value() })
		default:
			pod["containers"] = r.changedItems(pod["containers"].([]any), func(name string) map[string]any {
				return map[string]any{"name": "c" + name, "image": r.value()}
			}, r.changeContainer)
		}
	}
	return out
}

func (r deploymentChanges) changeContainer(item map[string]any) {
	switch r.IntN(3) {
	case 0:
		item["image"] = r.value()
	case 1:
		item["args"] = []any{r.value(), r.value()}
	case 2:
		env, _ := item["env"].([]any)
		item["env"] = r.changedItems(env, func(name string) map[string]any {
			return map[string]any{"name": "E" + name, "value": r.value()}
		}, func(item map[string]any) { item["value"] = r.value() })
	}
}

// changedItems is a list with an item added, changed, removed, or the items in another order.
func (r deploymentChanges) changedItems(
	items []any, add func(name string) map[string]any, change func(map[string]any),
) []any {
	kinds := 4
	if r.only {
		kinds = 2
	}
	kind := r.IntN(kinds)
	if len(items) == 0 {
		kind = 0
	}
	switch kind {
	case 0:
		item := add(strconv.Itoa(r.IntN(6)))
		if slices.ContainsFunc(items, func(i any) bool { return i.(map[string]any)["name"] == item["name"] }) {
			return items
		}
		return slices.Insert(items, r.IntN(len(items)+1), any(item))
	case 1:
		change(items[r.IntN(len(items))].(map[string]any))
	case 2:
		if len(items) > 1 { // a Deployment keeps one container
			i := r.IntN(len(items))
			return slices.Delete(items, i, i+1)
		}
	case 3:
		r.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	}
	return items
}

// unordered is an object with every list of named items sorted by name: what it holds, whatever the order.
func unordered(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, field := range v {
			out[name] = unordered(field)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = unordered(v[i])
		}
		slices.SortStableFunc(out, func(a, b any) int {
			x, _ := a.(map[string]any)
			y, _ := b.(map[string]any)
			return slices.Compare([]byte(fmt.Sprint(x["name"])), []byte(fmt.Sprint(y["name"])))
		})
		return out
	}
	return value
}

func asJSON(t testing.TB, value any) string {
	t.Helper()
	raw, err := json.MarshalIndent(value, "", " ")
	require.NoError(t, err)
	return string(raw)
}

// A commit window keeps its edits as one, and each edit may also have had a commit of its own. Git holds the same either
// way. Only the place of an item can differ, when Git has items or an order of its own: with no such push, that is the
// same as well.
func TestProperty_EditsAsOneGiveWhatTheyGiveOneByOne(t *testing.T) {
	d := deploymentDeclaration(t)
	for seed := range uint64(4000) {
		r := deploymentChanges{Rand: rand.New(rand.NewPCG(seed, 1))}
		start := r.deployment(t)
		git, pushed := start, r.IntN(3) > 0
		if pushed {
			git = r.changed(start)
		}

		oneByOne, version := git, start
		var all *Change
		for range 2 + r.IntN(4) {
			next := r.changed(version)
			if r.IntN(4) == 0 {
				next = runtime.DeepCopyJSON(start) // set back
			}
			edit := Diff(version, next, d)
			oneByOne, all, version = edit.Apply(next, oneByOne), Compose(all, edit), next
		}
		asOne := all.Apply(version, git)

		require.Equal(t, asJSON(t, unordered(oneByOne)), asJSON(t, unordered(asOne)), "seed %d", seed)
		if !pushed {
			require.Equal(t, asJSON(t, version), asJSON(t, asOne), "seed %d: Git was the cluster, and is again", seed)
		}
	}
}

// Whatever was pushed, an edit leaves Git with the edit's values and the push's: every field is the one or the other.
func TestProperty_APushAndAnEditApartAreBothKept(t *testing.T) {
	d := deploymentDeclaration(t)
	for seed := range uint64(2000) {
		r := deploymentChanges{Rand: rand.New(rand.NewPCG(seed, 2))}
		start := r.deployment(t)
		git, after := r.changed(start), r.changed(start)

		merged := Diff(start, after, d).Apply(after, git)
		require.Nil(t, Diff(after, merged, d).overlap(Diff(start, after, d)), "seed %d: the edit is in Git", seed)
		require.Equal(
			t,
			asJSON(t, git),
			asJSON(t, Diff(start, start, d).Apply(start, git)),
			"seed %d: no edit, no change",
			seed,
		)
		require.Equal(t, asJSON(t, after), asJSON(t, Diff(start, after, d).Apply(after, start)),
			"seed %d: with no push, Git is the cluster", seed)
	}
}

// overlap is a place both changes name, as one replaced value, nil when there is none.
func (c *Change) overlap(other *Change) []string {
	if c == nil || other == nil {
		return nil
	}
	if c.whole && other.whole {
		return []string{"."}
	}
	for _, pair := range [][2]map[string]*Change{{c.fields, other.fields}, {c.items, other.items}} {
		for name, change := range pair[0] {
			if path := change.overlap(pair[1][name]); path != nil {
				return append([]string{name}, path...)
			}
		}
	}
	return nil
}

// The library behind server-side apply is an independent check where the rules are the same: a push and an edit that add
// and change, and remove nothing. It puts a new item last, so the places of items are not compared.
func TestProperty_AgreesWithServerSideApplyWhereTheRulesAreTheSame(t *testing.T) {
	var document spec3.OpenAPI
	require.NoError(t, json.Unmarshal(servedBy(t, "apis/apps/v1"), &document))
	types, err := schemaconv.ToSchemaFromOpenAPI(document.Components.Schemas, false)
	require.NoError(t, err)
	name := "io.k8s.api.apps.v1.Deployment"
	deployment := typed.ParseableType{Schema: types, TypeRef: smdschema.TypeRef{NamedType: &name}}
	require.True(t, deployment.IsValid())
	typedOf := func(object map[string]any) *typed.TypedValue {
		v, err := deployment.FromUnstructured(runtime.DeepCopyJSON(object))
		require.NoError(t, err)
		return v
	}

	d := deploymentDeclaration(t)
	for seed := range uint64(2000) {
		r := deploymentChanges{Rand: rand.New(rand.NewPCG(seed, 3)), only: true}
		start := r.deployment(t)
		git, after := r.changed(start), r.changed(start)

		comparison, err := typedOf(start).Compare(typedOf(after))
		require.NoError(t, err)
		edited := typedOf(after).ExtractItems(
			comparison.Added.Union(comparison.Modified).Leaves(), typed.WithAppendKeyFields())
		want, err := typedOf(git).Merge(edited)
		require.NoError(t, err)

		got := Diff(start, after, d).Apply(after, git)
		require.Equal(
			t,
			asJSON(t, unordered(want.AsValue().Unstructured())),
			asJSON(t, unordered(got)),
			"seed %d",
			seed,
		)
	}
}
