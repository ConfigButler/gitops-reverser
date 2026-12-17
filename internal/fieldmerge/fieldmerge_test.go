// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	sigsyaml "sigs.k8s.io/yaml"
)

// podDeclaration declares what the built-in types declare for the lists and maps used here.
func podDeclaration() *Declaration {
	keyedBy := func(items *Declaration, keys ...Key) *Declaration {
		return &Declaration{List: ListKeyed, Keys: keys, Items: items}
	}
	container := &Declaration{Fields: map[string]*Declaration{
		"env": keyedBy(&Declaration{Fields: map[string]*Declaration{
			"valueFrom": {Fields: map[string]*Declaration{"secretKeyRef": {AtomicMap: true}}},
		}}, Key{Name: "name"}),
		"volumeMounts": keyedBy(nil, Key{Name: "mountPath"}),
		"ports":        keyedBy(nil, Key{Name: "containerPort"}, Key{Name: "protocol", Default: "TCP"}),
	}}
	return &Declaration{Fields: map[string]*Declaration{
		"metadata": {Fields: map[string]*Declaration{"finalizers": {List: ListSet}}},
		"spec": {Fields: map[string]*Declaration{
			"selector":       {AtomicMap: true},
			"cpu":            {Quantity: true},
			"containers":     keyedBy(container, Key{Name: "name"}),
			"initContainers": keyedBy(container, Key{Name: "name"}),
			"volumes":        keyedBy(nil, Key{Name: "name"}),
		}},
	}}
}

// fromYAML is an object as the API machinery decodes one.
func fromYAML(t testing.TB, doc string) map[string]any {
	t.Helper()
	raw, err := sigsyaml.YAMLToJSON([]byte(doc))
	require.NoError(t, err)
	out := map[string]any{}
	require.NoError(t, utiljson.Unmarshal(raw, &out))
	return out
}

func toYAML(t testing.TB, object map[string]any) string {
	t.Helper()
	raw, err := sigsyaml.Marshal(object)
	require.NoError(t, err)
	return string(raw)
}

// mergeCase is one edit, from before to after in the cluster, put on what Git holds.
type mergeCase struct {
	name                     string
	before, after, git, want string
}

func runMergeCases(t *testing.T, cases []mergeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, after, git := fromYAML(t, tc.before), fromYAML(t, tc.after), fromYAML(t, tc.git)
			beforeWas, afterWas, gitWas := toYAML(t, before), toYAML(t, after), toYAML(t, git)

			got := Diff(before, after, podDeclaration()).Apply(after, git)

			assert.Equal(t, toYAML(t, fromYAML(t, tc.want)), toYAML(t, got))
			assert.Equal(t, beforeWas, toYAML(t, before), "the version before is not changed")
			assert.Equal(t, afterWas, toYAML(t, after), "nor the one after")
			assert.Equal(t, gitWas, toYAML(t, git), "nor Git's")
		})
	}
}

func TestMerge_FieldsAndMaps(t *testing.T) {
	runMergeCases(t, []mergeCase{
		{
			name:   "an edit of one field and a push of another are both kept",
			before: `{data: {a: a1, b: b1}}`, after: `{data: {a: a2, b: b1}}`, git: `{data: {a: a1, b: b9}}`,
			want: `{data: {a: a2, b: b9}}`,
		},
		{
			name:   "an edit and a push of one field: the API wins",
			before: `{data: {a: a1}}`, after: `{data: {a: a2}}`, git: `{data: {a: a9}}`,
			want: `{data: {a: a2}}`,
		},
		{
			name:   "an edit that changed nothing undoes no push",
			before: `{data: {a: a1}}`, after: `{data: {a: a1}}`, git: `{data: {a: a9}}`,
			want: `{data: {a: a9}}`,
		},
		{
			name:   "a field a file leaves out, which the cluster fills in, is not written",
			before: `{spec: {replicas: 1, strategy: RollingUpdate}}`,
			after:  `{spec: {replicas: 2, strategy: RollingUpdate}}`,
			git:    `{spec: {replicas: 1}}`,
			want:   `{spec: {replicas: 2}}`,
		},
		{
			name:   "both sides add to a map that was not there",
			before: `{metadata: {name: x}}`, after: `{metadata: {name: x, labels: {mine: "1"}}}`,
			git:  `{metadata: {name: x, labels: {theirs: "1"}}}`,
			want: `{metadata: {name: x, labels: {mine: "1", theirs: "1"}}}`,
		},
		{
			name:   "both sides add to a map that was empty",
			before: `{metadata: {labels: {}}}`, after: `{metadata: {labels: {mine: "1"}}}`,
			git:  `{metadata: {labels: {theirs: "1"}}}`,
			want: `{metadata: {labels: {mine: "1", theirs: "1"}}}`,
		},
		{
			name:   "an empty map the edit adds is written",
			before: `{spec: {}}`, after: `{spec: {policy: {}}}`, git: `{spec: {}}`,
			want: `{spec: {policy: {}}}`,
		},
		{
			name:   "a map Git removed and the edit changed comes back whole",
			before: `{spec: {probe: {path: /, port: 80}}}`,
			after:  `{spec: {probe: {path: /ok, port: 80}}}`,
			git:    `{spec: {}}`,
			want:   `{spec: {probe: {path: /ok, port: 80}}}`,
		},
		{
			name:   "a key Git removed and the edit did not change stays away, also when it was the last",
			before: `{metadata: {labels: {a: "1", b: "1"}}}`, after: `{metadata: {labels: {a: "1", b: "2"}}}`,
			git:  `{metadata: {labels: {}}}`,
			want: `{metadata: {labels: {b: "2"}}}`,
		},
		{
			name:   "a map Git removed and the edit did not change stays away",
			before: `{spec: {n: 1, probe: {port: 80}}}`,
			after:  `{spec: {n: 2, probe: {port: 80}}}`,
			git:    `{spec: {n: 1}}`,
			want:   `{spec: {n: 2}}`,
		},
		{
			name:   "a map the edit removed goes with what was pushed into it",
			before: `{metadata: {name: x, labels: {a: "1"}}}`, after: `{metadata: {name: x}}`,
			git:  `{metadata: {name: x, labels: {a: "1", pushed: "1"}}}`,
			want: `{metadata: {name: x}}`,
		},
		{
			name:   "one key the edit removed goes, and a pushed one beside it stays",
			before: `{metadata: {labels: {a: "1", b: "1"}}}`, after: `{metadata: {labels: {a: "1"}}}`,
			git:  `{metadata: {labels: {a: "1", b: "2", pushed: "1"}}}`,
			want: `{metadata: {labels: {a: "1", pushed: "1"}}}`,
		},
		{
			name:   "a map that is one value is never half of each",
			before: `{spec: {selector: {app: x}}}`, after: `{spec: {selector: {app: x, mine: "1"}}}`,
			git:  `{spec: {selector: {app: x, theirs: "1"}}}`,
			want: `{spec: {selector: {app: x, mine: "1"}}}`,
		},
		{
			name:   "a field Git turned into another type becomes the edit's",
			before: `{spec: {p: {a: 1}}}`, after: `{spec: {p: {a: 2}}}`, git: `{spec: {p: text}}`,
			want: `{spec: {p: {a: 2}}}`,
		},
	})
}

func TestMerge_ListsByItem(t *testing.T) {
	runMergeCases(t, []mergeCase{
		{
			name:   "a push of the image and an edit of an environment variable of one container",
			before: `{spec: {containers: [{name: app, image: "app:1", env: [{name: X, value: "1"}]}]}}`,
			after:  `{spec: {containers: [{name: app, image: "app:1", env: [{name: X, value: "2"}]}]}}`,
			git:    `{spec: {containers: [{name: app, image: "app:2", env: [{name: X, value: "1"}]}]}}`,
			want:   `{spec: {containers: [{name: app, image: "app:2", env: [{name: X, value: "2"}]}]}}`,
		},
		{
			name:   "mounts of one volume are matched by path, not by name",
			before: `{spec: {containers: [{name: app, volumeMounts: [{name: v, mountPath: /a}, {name: v, mountPath: /b}]}]}}`,
			after: `{spec: {containers: [{name: app, volumeMounts: [{name: v, mountPath: /a},
				{name: v, mountPath: /b, readOnly: true}]}]}}`,
			git: `{spec: {containers: [{name: app, volumeMounts: [{name: v, mountPath: /a, subPath: s}, {name: v, mountPath: /b}]}]}}`,
			want: `{spec: {containers: [{name: app, volumeMounts: [{name: v, mountPath: /a, subPath: s},
				{name: v, mountPath: /b, readOnly: true}]}]}}`,
		},
		{
			name:   "a key with a default is not missing from a file that leaves it out",
			before: `{spec: {containers: [{name: app, ports: [{containerPort: 80, protocol: TCP}]}]}}`,
			after:  `{spec: {containers: [{name: app, ports: [{containerPort: 80, protocol: TCP, name: web}]}]}}`,
			git:    `{spec: {containers: [{name: app, ports: [{containerPort: 80, hostPort: 8080}]}]}}`,
			want:   `{spec: {containers: [{name: app, ports: [{containerPort: 80, hostPort: 8080, name: web}]}]}}`,
		},
		{
			name:   "an item the edit removed goes, also when Git changed it",
			before: `{spec: {volumes: [{name: a}, {name: b}]}}`, after: `{spec: {volumes: [{name: a}]}}`,
			git:  `{spec: {volumes: [{name: a}, {name: b, pushed: true}]}}`,
			want: `{spec: {volumes: [{name: a}]}}`,
		},
		{
			name:   "an item Git removed and the edit changed comes back whole",
			before: `{spec: {volumes: [{name: a}, {name: b, size: 1, mode: 7}]}}`,
			after:  `{spec: {volumes: [{name: a}, {name: b, size: 2, mode: 7}]}}`,
			git:    `{spec: {volumes: [{name: a}]}}`,
			want:   `{spec: {volumes: [{name: a}, {name: b, size: 2, mode: 7}]}}`,
		},
		{
			name:   "an item Git removed and the edit did not change stays away",
			before: `{spec: {volumes: [{name: a}, {name: b}]}}`,
			after:  `{spec: {volumes: [{name: a, size: 2}, {name: b}]}}`,
			git:    `{spec: {volumes: [{name: a}]}}`,
			want:   `{spec: {volumes: [{name: a, size: 2}]}}`,
		},
		{
			name:   "an item only Git has stays when the edit removes every item the API had",
			before: `{spec: {volumes: [{name: a}]}}`, after: `{spec: {}}`,
			git:  `{spec: {volumes: [{name: a}, {name: pushed}]}}`,
			want: `{spec: {volumes: [{name: pushed}]}}`,
		},
		{
			name:   "a list that ends up empty is gone when the API left it out",
			before: `{spec: {n: 1, volumes: [{name: a}]}}`,
			after:  `{spec: {n: 1}}`,
			git:    `{spec: {n: 1, volumes: [{name: a}]}}`,
			want:   `{spec: {n: 1}}`,
		},
		{
			name:   "and empty when the API kept it",
			before: `{spec: {volumes: [{name: a}]}}`,
			after:  `{spec: {volumes: []}}`,
			git:    `{spec: {volumes: [{name: a}]}}`,
			want:   `{spec: {volumes: []}}`,
		},
		{
			name:   "an item that gets another key is the old one gone and a new one as the API has it",
			before: `{spec: {volumes: [{name: a, size: 1}]}}`, after: `{spec: {volumes: [{name: z, size: 1}]}}`,
			git:  `{spec: {volumes: [{name: a, size: 9}]}}`,
			want: `{spec: {volumes: [{name: z, size: 1}]}}`,
		},
		{
			name:   "both sides add to a list that was not there",
			before: `{spec: {}}`,
			after:  `{spec: {volumes: [{name: mine}]}}`,
			git:    `{spec: {volumes: [{name: theirs}]}}`,
			want:   `{spec: {volumes: [{name: mine}, {name: theirs}]}}`,
		},
		{
			name:   "both sides add one item",
			before: `{spec: {volumes: []}}`, after: `{spec: {volumes: [{name: a, size: 1}]}}`,
			git:  `{spec: {volumes: [{name: a, size: 9, pushed: true}]}}`,
			want: `{spec: {volumes: [{name: a, size: 1, pushed: true}]}}`,
		},
		{
			name:   "a new item goes after the one it follows in the API",
			before: `{spec: {initContainers: [{name: a}, {name: c}]}}`,
			after:  `{spec: {initContainers: [{name: a}, {name: b}, {name: b2}, {name: c}]}}`,
			git:    `{spec: {initContainers: [{name: a}, {name: pushed}, {name: c}]}}`,
			want:   `{spec: {initContainers: [{name: a}, {name: b}, {name: b2}, {name: pushed}, {name: c}]}}`,
		},
		{
			name:   "a new item with none before it goes first",
			before: `{spec: {initContainers: [{name: a}]}}`,
			after:  `{spec: {initContainers: [{name: first}, {name: a}]}}`,
			git:    `{spec: {initContainers: [{name: pushed}, {name: a}]}}`,
			want:   `{spec: {initContainers: [{name: first}, {name: pushed}, {name: a}]}}`,
		},
		{
			name:   "a new order is an edit, and an item only Git has goes after the one it follows there",
			before: `{spec: {initContainers: [{name: a}, {name: b}]}}`,
			after:  `{spec: {initContainers: [{name: b}, {name: a}]}}`,
			git:    `{spec: {initContainers: [{name: a, image: "9"}, {name: pushed}, {name: b}]}}`,
			want:   `{spec: {initContainers: [{name: b}, {name: a, image: "9"}, {name: pushed}]}}`,
		},
		{
			name:   "an order only Git changed stays",
			before: `{spec: {initContainers: [{name: a}, {name: b}]}}`,
			after:  `{spec: {initContainers: [{name: a, image: "2"}, {name: b}]}}`,
			git:    `{spec: {initContainers: [{name: b}, {name: a}]}}`,
			want:   `{spec: {initContainers: [{name: b}, {name: a, image: "2"}]}}`,
		},
		{
			name:   "a volume whose source the edit replaced keeps nothing of the old source",
			before: `{spec: {volumes: [{name: v, emptyDir: {}}]}}`,
			after:  `{spec: {volumes: [{name: v, configMap: {name: c}}]}}`,
			git:    `{spec: {volumes: [{name: v, emptyDir: {sizeLimit: 1Gi}}]}}`,
			want:   `{spec: {volumes: [{name: v, configMap: {name: c}}]}}`,
		},
		{
			name:   "a reference is one value",
			before: `{spec: {containers: [{name: app, env: [{name: X, valueFrom: {secretKeyRef: {name: s, key: k}}}]}]}}`,
			after:  `{spec: {containers: [{name: app, env: [{name: X, valueFrom: {secretKeyRef: {name: s2, key: k}}}]}]}}`,
			git:    `{spec: {containers: [{name: app, env: [{name: X, valueFrom: {secretKeyRef: {name: s, key: k9}}}]}]}}`,
			want:   `{spec: {containers: [{name: app, env: [{name: X, valueFrom: {secretKeyRef: {name: s2, key: k}}}]}]}}`,
		},
	})
}

func TestMerge_ListsByValueAndListsThatAreOneField(t *testing.T) {
	runMergeCases(t, []mergeCase{
		{
			name:   "a set takes what the edit added and loses what it removed",
			before: `{metadata: {finalizers: [a, b]}}`, after: `{metadata: {finalizers: [b, mine]}}`,
			git:  `{metadata: {finalizers: [a, b, pushed]}}`,
			want: `{metadata: {finalizers: [b, mine, pushed]}}`,
		},
		{
			name:   "an undeclared list both sides changed is the API's",
			before: `{subjects: [{name: a}]}`, after: `{subjects: [{name: a}, {name: mine}]}`,
			git:  `{subjects: [{name: a}, {name: pushed}]}`,
			want: `{subjects: [{name: a}, {name: mine}]}`,
		},
		{
			name:   "an undeclared list only Git changed stays",
			before: `{n: 1, args: [a]}`, after: `{n: 2, args: [a]}`, git: `{n: 1, args: [a, pushed]}`,
			want: `{n: 2, args: [a, pushed]}`,
		},
		{
			name:   "a keyed list is one field when the cluster's items lack their key",
			before: `{spec: {volumes: [{name: a}]}}`, after: `{spec: {volumes: [{name: a}, {size: 1}]}}`,
			git:  `{spec: {volumes: [{name: a}, {name: pushed}]}}`,
			want: `{spec: {volumes: [{name: a}, {size: 1}]}}`,
		},
		{
			name:   "and when Git holds one key twice",
			before: `{spec: {volumes: [{name: a}]}}`, after: `{spec: {volumes: [{name: a, size: 1}]}}`,
			git:  `{spec: {volumes: [{name: a}, {name: a}]}}`,
			want: `{spec: {volumes: [{name: a, size: 1}]}}`,
		},
		{
			name:   "which leaves Git's as it is when the edit did not touch the list",
			before: `{n: 1, spec: {volumes: [{name: a}]}}`, after: `{n: 2, spec: {volumes: [{name: a}]}}`,
			git:  `{n: 1, spec: {volumes: [{name: a}, {name: a}]}}`,
			want: `{n: 2, spec: {volumes: [{name: a}, {name: a}]}}`,
		},
	})
}

// Without a declaration every list is one field, and maps still merge by field.
func TestMerge_WithoutADeclaration(t *testing.T) {
	before := fromYAML(t, `{spec: {n: 1, containers: [{name: a, image: "1"}]}}`)
	after := fromYAML(t, `{spec: {n: 1, containers: [{name: a, image: "2"}]}}`)
	git := fromYAML(t, `{spec: {n: 9, containers: [{name: a, image: "1", pushed: true}]}}`)
	assert.Equal(
		t,
		fromYAML(t, `{spec: {n: 9, containers: [{name: a, image: "2"}]}}`),
		Diff(before, after, nil).Apply(after, git),
	)
}

func TestCompose_IsTheTwoEditsOneAfterTheOther(t *testing.T) {
	cases := []struct{ name, start, first, second, git, want string }{
		{
			name:  "a value set and set back is an edit of it",
			start: `{data: {a: a1}}`, first: `{data: {a: a2}}`, second: `{data: {a: a1}}`, git: `{data: {a: a9}}`,
			want: `{data: {a: a1}}`,
		},
		{
			name:  "an item added and removed again takes a pushed one of its key with it",
			start: `{spec: {volumes: []}}`, first: `{spec: {volumes: [{name: v}]}}`, second: `{spec: {volumes: []}}`,
			git:  `{spec: {volumes: [{name: v, pushed: true}]}}`,
			want: `{spec: {volumes: []}}`,
		},
		{
			name:  "an item removed and added again is the new one alone",
			start: `{spec: {volumes: [{name: v, size: 1}]}}`, first: `{spec: {volumes: []}}`,
			second: `{spec: {volumes: [{name: v, size: 1}]}}`,
			git:    `{spec: {volumes: [{name: v, size: 1, pushed: true}]}}`,
			want:   `{spec: {volumes: [{name: v, size: 1}]}}`,
		},
		{
			name:  "labels removed and added again are the new ones alone",
			start: `{metadata: {labels: {a: "1"}}}`, first: `{metadata: {}}`, second: `{metadata: {labels: {b: "1"}}}`,
			git:  `{metadata: {labels: {a: "1", pushed: "1"}}}`,
			want: `{metadata: {labels: {b: "1"}}}`,
		},
		{
			name:  "an order changed and changed back is the API's order",
			start: `{spec: {volumes: [{name: a}, {name: b}]}}`, first: `{spec: {volumes: [{name: b}, {name: a}]}}`,
			second: `{spec: {volumes: [{name: a}, {name: b}]}}`,
			git:    `{spec: {volumes: [{name: b}, {name: a}]}}`,
			want:   `{spec: {volumes: [{name: a}, {name: b}]}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := podDeclaration()
			start, first, second, git := fromYAML(
				t,
				tc.start,
			), fromYAML(
				t,
				tc.first,
			), fromYAML(
				t,
				tc.second,
			), fromYAML(
				t,
				tc.git,
			)
			one, two := Diff(start, first, d), Diff(first, second, d)
			assert.Equal(t, fromYAML(t, tc.want), two.Apply(second, one.Apply(first, git)), "one after the other")
			assert.Equal(t, fromYAML(t, tc.want), Compose(one, two).Apply(second, git), "as one")
		})
	}
}

// Where an item only Git has goes follows from its neighbors, so it can depend on whether two edits are put on Git as one:
// here the first edit moves the item it stood behind, and the second removes that one. The API's own items are in the
// API's order either way. It takes a push that is not applied yet, a new order and a removal in one commit window.
func TestCompose_WhereAPushedItemGoesCanDependOnTheWindow(t *testing.T) {
	d := podDeclaration()
	start := fromYAML(t, `{spec: {initContainers: [{name: a}, {name: b}]}}`)
	reordered := fromYAML(t, `{spec: {initContainers: [{name: b}, {name: a}]}}`)
	removed := fromYAML(t, `{spec: {initContainers: [{name: b}]}}`)
	git := fromYAML(t, `{spec: {initContainers: [{name: a}, {name: pushed}, {name: b}]}}`)
	one, two := Diff(start, reordered, d), Diff(reordered, removed, d)
	assert.Equal(t, fromYAML(t, `{spec: {initContainers: [{name: b}, {name: pushed}]}}`),
		two.Apply(removed, one.Apply(reordered, git)), "a commit for each")
	assert.Equal(t, fromYAML(t, `{spec: {initContainers: [{name: pushed}, {name: b}]}}`),
		Compose(one, two).Apply(removed, git), "one commit for both")
}

func TestKept_NamesWhatTheClusterNeverHeld(t *testing.T) {
	cases := []struct {
		name, merged, live string
		want               []string
	}{
		{name: "the same object", merged: `{data: {a: "1"}}`, live: `{data: {a: "1"}}`},
		{name: "a field the cluster filled in", merged: `{spec: {}}`, live: `{spec: {dnsPolicy: ClusterFirst}}`},
		{name: "one quantity in two spellings", merged: `{spec: {cpu: 1000m}}`, live: `{spec: {cpu: "1"}}`},
		{name: "a quantity written as a number", merged: `{spec: {cpu: 1}}`, live: `{spec: {cpu: "1"}}`},
		{
			name:   "text that could be one quantity in two spellings",
			merged: `{data: {a: 1000m, b: "1.0"}}`,
			live:   `{data: {a: "1", b: "1"}}`,
			want:   []string{"data.a", "data.b"},
		},
		{
			name:   "two small numbers that one quantity would round to",
			merged: `{spec: {ratio: 2.0e-10}}`, live: `{spec: {ratio: 1.0e-10}}`, want: []string{"spec.ratio"},
		},
		{
			name:   "two large integers that one float would round to",
			merged: `{spec: {id: 9007199254740993}}`, live: `{spec: {id: 9007199254740992}}`, want: []string{"spec.id"},
		},
		{name: "one number in two spellings", merged: `{spec: {ratio: 1.0}}`, live: `{spec: {ratio: 1}}`},
		{
			name:   "the same items in another order",
			merged: `{spec: {initContainers: [{name: b}, {name: a}]}}`,
			live:   `{spec: {initContainers: [{name: a}, {name: b}]}}`,
			want:   []string{"spec.initContainers (order)"},
		},
		{
			name:   "an item that only Git has, between the others",
			merged: `{spec: {volumes: [{name: a}, {name: pushed}, {name: b}]}}`,
			live:   `{spec: {volumes: [{name: a}, {name: b}]}}`,
			want:   []string{"spec.volumes[pushed]"},
		},
		{
			name:   "a set in another order",
			merged: `{metadata: {finalizers: [b, a]}}`, live: `{metadata: {finalizers: [a, b]}}`,
		},
		{
			name:   "another value",
			merged: `{data: {a: "1", b: b9}}`,
			live:   `{data: {a: "1", b: b1}}`,
			want:   []string{"data.b"},
		},
		{name: "a field only Git has", merged: `{spec: {min: 5}}`, live: `{spec: {}}`, want: []string{"spec.min"}},
		{
			name:   "in an item, by its key",
			merged: `{spec: {containers: [{name: app, image: "2"}]}}`,
			live:   `{spec: {containers: [{name: app, image: "1", imagePullPolicy: Always}]}}`,
			want:   []string{"spec.containers[app].image"},
		},
		{
			name:   "an item that only one side has",
			merged: `{spec: {volumes: [{name: pushed}]}}`, live: `{spec: {volumes: [{name: removed}]}}`,
			want: []string{"spec.volumes[pushed]", "spec.volumes[removed]"},
		},
		{
			name:   "every item of a list that Git removed",
			merged: `{spec: {}}`, live: `{spec: {volumes: [{name: removed}]}}`, want: []string{"spec.volumes[removed]"},
		},
		{
			name:   "an undeclared list whose items the cluster filled in",
			merged: `{subjects: [{name: a}]}`, live: `{subjects: [{name: a, apiGroup: rbac}]}`,
		},
		{name: "another undeclared list", merged: `{args: [a, b]}`, live: `{args: [a]}`, want: []string{"args"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Kept(fromYAML(t, tc.merged), fromYAML(t, tc.live), podDeclaration()))
		})
	}
}

// An edit is taken out of an object that somebody else changed since: what they added beside it stays, also in a map or
// an item's map that was not there before the edit.
func TestApply_WithTheVersionBeforeTakesAnEditOut(t *testing.T) {
	keyed := &Declaration{Fields: map[string]*Declaration{"containers": {List: ListKeyed, Keys: []Key{{Name: "name"}}}}}
	for name, tc := range map[string]struct{ before, edited, now, want string }{
		"a field of a new map": {`{}`, `{"data":{"a":"2"}}`, `{"data":{"a":"2","b":"9"}}`, `{"data":{"b":"9"}}`},
		"all of a new map":     {`{}`, `{"data":{"a":"2"}}`, `{"data":{"a":"2"},"x":1}`, `{"x":1}`},
		"a changed field":      {`{"data":{"a":"1"}}`, `{"data":{"a":"2"}}`, `{"data":{"a":"2","b":"9"}}`, `{"data":{"a":"1","b":"9"}}`},
		"a removed field":      {`{"data":{"a":"1"}}`, `{"data":{}}`, `{"data":{"b":"9"}}`, `{"data":{"a":"1","b":"9"}}`},
		"a map in an item": {
			`{"containers":[{"name":"web"}]}`,
			`{"containers":[{"name":"web","resources":{"limits":"1"}}]}`,
			`{"containers":[{"name":"web","resources":{"limits":"1","requests":"9"}},{"name":"new"}]}`,
			`{"containers":[{"name":"web","resources":{"requests":"9"}},{"name":"new"}]}`,
		},
		"an added item": {
			`{"containers":[{"name":"web"}]}`, `{"containers":[{"name":"web"},{"name":"mine"}]}`,
			`{"containers":[{"name":"web","image":"9"},{"name":"mine"}]}`, `{"containers":[{"name":"web","image":"9"}]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			object := func(raw string) map[string]any {
				out := map[string]any{}
				require.NoError(t, json.Unmarshal([]byte(raw), &out))
				return out
			}
			got := Diff(object(tc.before), object(tc.edited), keyed).Apply(object(tc.before), object(tc.now))
			require.Equal(t, object(tc.want), got)
		})
	}
}
