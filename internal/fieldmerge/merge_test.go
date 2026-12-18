// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A merge names each field that both sides changed to another value, and what the draft wanted there.
func TestMerge_NamesWhatBothSidesChanged(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		base, draft, live, want string
		lost                    []Conflict
	}{
		{
			name: "two fields", base: `{spec: {a: 1, b: 1}}`, draft: `{spec: {a: 1, b: 9}}`, live: `{spec: {a: 2, b: 1}}`,
			want: `{spec: {a: 2, b: 9}}`,
		},
		{
			name: "one field", base: `{spec: {a: 1, b: 1}}`, draft: `{spec: {a: 9, b: 9}}`, live: `{spec: {a: 2, b: 1}}`,
			want: `{spec: {a: 2, b: 9}}`, lost: []Conflict{{"spec.a", int64(9)}},
		},
		{
			name: "one field, to the same value", base: `{spec: {a: 1}}`, draft: `{spec: {a: 2}}`, live: `{spec: {a: 2}}`,
			want: `{spec: {a: 2}}`,
		},
		{
			name: "one quantity, written in two ways", base: `{spec: {cpu: 2}}`, draft: `{spec: {cpu: 1000m}}`,
			live: `{spec: {cpu: 1}}`, want: `{spec: {cpu: 1}}`,
		},
		{
			name: "a field the draft removed", base: `{spec: {a: 1, b: 1}}`, draft: `{spec: {b: 1}}`,
			live: `{spec: {a: 2, b: 1}}`, want: `{spec: {a: 2, b: 1}}`, lost: []Conflict{{"spec.a", nil}},
		},
		{
			name: "a map live replaced", base: `{spec: {volumes: [{name: v, emptyDir: {}}]}}`,
			draft: `{spec: {volumes: [{name: v, emptyDir: {sizeLimit: 1Gi}}]}}`,
			live:  `{spec: {volumes: [{name: v, configMap: {name: c}}]}}`,
			want:  `{spec: {volumes: [{name: v, configMap: {name: c}}]}}`,
			lost:  []Conflict{{"spec.volumes[v].emptyDir", map[string]any{"sizeLimit": "1Gi"}}},
		},
		{
			name:  "a reference, which is one value",
			base:  `{spec: {containers: [{name: c, env: [{name: E, valueFrom: {secretKeyRef: {name: s, key: k}}}]}]}}`,
			draft: `{spec: {containers: [{name: c, env: [{name: E, valueFrom: {secretKeyRef: {name: s9, key: k}}}]}]}}`,
			live:  `{spec: {containers: [{name: c, env: [{name: E, valueFrom: {secretKeyRef: {name: s, key: k2}}}]}]}}`,
			want:  `{spec: {containers: [{name: c, env: [{name: E, valueFrom: {secretKeyRef: {name: s, key: k2}}}]}]}}`,
			lost: []Conflict{{"spec.containers[c].env[E].valueFrom.secretKeyRef",
				map[string]any{"name": "s9", "key": "k"}}},
		},
		{
			name:  "an item live removed",
			base:  `{spec: {containers: [{name: a, image: "1"}, {name: b, image: "1"}]}}`,
			draft: `{spec: {containers: [{name: a, image: "1"}, {name: b, image: "9"}]}}`,
			live:  `{spec: {containers: [{name: a, image: "1"}]}}`, want: `{spec: {containers: [{name: a, image: "1"}]}}`,
			lost: []Conflict{{"spec.containers[b]", map[string]any{"name": "b", "image": "9"}}},
		},
		{
			name:  "every item the draft removed, where live added one",
			base:  `{spec: {volumes: [{name: a}]}}`,
			draft: `{spec: {}}`, live: `{spec: {volumes: [{name: a}, {name: b}]}}`, want: `{spec: {volumes: [{name: b}]}}`,
		},
		{
			name:  "the order of a list",
			base:  `{spec: {initContainers: [{name: a}, {name: b}, {name: c}]}}`,
			draft: `{spec: {initContainers: [{name: b}, {name: a}, {name: c}]}}`,
			live:  `{spec: {initContainers: [{name: a}, {name: c}, {name: b}]}}`,
			want:  `{spec: {initContainers: [{name: a}, {name: c}, {name: b}]}}`,
			lost: []Conflict{{"spec.initContainers (order)", []any{
				map[string]any{"name": "b"}, map[string]any{"name": "a"}, map[string]any{"name": "c"}}}},
		},
		{
			name: "a list that is one value", base: `{spec: {args: [a]}}`, draft: `{spec: {args: [a, b]}}`,
			live: `{spec: {args: [c]}}`, want: `{spec: {args: [c]}}`,
			lost: []Conflict{{"spec.args", []any{"a", "b"}}},
		},
		{
			name: "a list by value", base: `{metadata: {finalizers: [a]}}`, draft: `{metadata: {finalizers: [a, b]}}`,
			live: `{metadata: {finalizers: [c]}}`, want: `{metadata: {finalizers: [c, b]}}`,
		},
		{
			name: "an object that both made", base: `{}`, draft: `{data: {a: "9", b: "9"}}`,
			live: `{data: {a: "2", c: "2"}}`, want: `{data: {a: "2", b: "9", c: "2"}}`,
			lost: []Conflict{{"data.a", "9"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, draft, live := fromYAML(t, tc.base), fromYAML(t, tc.draft), fromYAML(t, tc.live)
			before := toYAML(t, base) + toYAML(t, draft) + toYAML(t, live)

			got, lost := Merge(base, draft, live, podDeclaration())

			assert.Equal(t, toYAML(t, fromYAML(t, tc.want)), toYAML(t, got))
			assert.Equal(t, tc.lost, lost)
			assert.Equal(t, before, toYAML(t, base)+toYAML(t, draft)+toYAML(t, live), "an argument was changed")
		})
	}
}

// Whatever both sides change, the merge has everything live changed, and it has everything the draft changed unless it
// names a conflict. Putting one side's changes on the merge once more shows it: that changes nothing when they are in
// it.
func TestProperty_AMergeHasBothSidesButTheConflictsItNames(t *testing.T) {
	d := deploymentDeclaration(t)
	conflicts := 0
	for seed := range uint64(5000) {
		r := deploymentChanges{Rand: rand.New(rand.NewPCG(seed, 4))}
		base := r.deployment(t)
		draft, live := r.changed(base), r.changed(base)

		merged, lost := Merge(base, draft, live, d)

		require.Equal(t, asJSON(t, merged), asJSON(t, Diff(base, live, d).Apply(live, merged)),
			"seed %d: what live changed is in it", seed)
		var fields []Conflict
		for _, c := range lost {
			if !strings.HasSuffix(c.Path, orderMark) {
				fields = append(fields, c)
			}
		}
		again := Diff(base, draft, d).Apply(draft, merged)
		hasAll := asJSON(t, unordered(merged)) == asJSON(t, unordered(again))
		require.Equal(t, len(fields) == 0, hasAll, "seed %d: conflicts %v\nmerged %s\nagain %s", seed, fields,
			asJSON(t, merged), asJSON(t, again))
		if len(fields) > 0 {
			conflicts++
		}
	}
	require.Greater(t, conflicts, 500)
}
