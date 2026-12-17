// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi/openapitest"
)

// servedBy is the document an API server serves for a group version: client-go carries real ones.
func servedBy(t testing.TB, path string) []byte {
	t.Helper()
	paths, err := openapitest.NewEmbeddedFileClient().Paths()
	require.NoError(t, err)
	require.Contains(t, paths, path)
	document, err := paths[path].Schema("application/json")
	require.NoError(t, err)
	return document
}

func deploymentDeclaration(t testing.TB) *Declaration {
	t.Helper()
	declared, err := FromOpenAPI(servedBy(t, "apis/apps/v1"))
	require.NoError(t, err)
	d := declared[schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}]
	require.NotNil(t, d)
	return d
}

// at walks a declaration: a name is a field, and [] the items of a list.
func (d *Declaration) at(path ...string) *Declaration {
	for _, step := range path {
		if step == "[]" {
			d = d.items()
		} else {
			d = d.field(step)
		}
	}
	return d
}

func TestFromOpenAPI_ReadsWhatTheBuiltInTypesDeclare(t *testing.T) {
	d := deploymentDeclaration(t)
	pod := d.at("spec", "template", "spec")
	container := pod.at("containers", "[]")

	for _, tc := range []struct {
		name string
		list *Declaration
		keys []Key
	}{
		{"containers", pod.at("containers"), []Key{{Name: "name"}}},
		{"init containers", pod.at("initContainers"), []Key{{Name: "name"}}},
		{"volumes", pod.at("volumes"), []Key{{Name: "name"}}},
		{"environment variables", container.at("env"), []Key{{Name: "name"}}},
		{"volume mounts", container.at("volumeMounts"), []Key{{Name: "mountPath"}}},
		{"container ports", container.at("ports"), []Key{{Name: "containerPort"}, {Name: "protocol", Default: "TCP"}}},
	} {
		assert.Equal(t, ListKeyed, tc.list.listKind(), tc.name)
		assert.Equal(t, tc.keys, tc.list.Keys, tc.name)
	}
	assert.Equal(t, ListSet, d.at("metadata", "finalizers").listKind())
	assert.Equal(t, ListAtomic, container.at("args").listKind())
	assert.Equal(t, ListAtomic, pod.at("tolerations").listKind())
	assert.True(t, d.at("spec", "selector").atomicMap(), "a label selector is one value")
	assert.True(t, container.at("env", "[]", "valueFrom", "secretKeyRef").atomicMap(), "and so is a reference")
	assert.False(t, d.at("metadata", "labels").atomicMap())
	assert.True(t, container.at("resources", "limits", "cpu").quantity(), "1 and 1000m are one value")
	for name, text := range map[string]*Declaration{
		"image": container.at("image"), "args": container.at("args", "[]"), "env": container.at("env", "[]", "value"),
		"annotations": d.at("metadata", "annotations", "example.com/a"),
	} {
		assert.False(t, text.quantity(), "%s is text", name)
	}
}

// A custom resource declares its own keys, and a type can refer to itself.
func TestFromOpenAPI_ReadsWhatACustomResourceDeclares(t *testing.T) {
	declared, err := FromOpenAPI([]byte(`{"openapi":"3.0.0","info":{"title":"t","version":"v"},"components":{"schemas":{
		"shop.v1.Order":{
			"type":"object",
			"x-kubernetes-group-version-kind":[{"group":"shop.example.com","version":"v1","kind":"Order"}],
			"properties":{"spec":{"type":"object","properties":{
				"lines":{"type":"array","x-kubernetes-list-type":"map","x-kubernetes-list-map-keys":["sku"],
					"items":{"type":"object","properties":{"sku":{"type":"string"},"name":{"type":"string"},"count":{"type":"integer"}}}},
				"weight":{"anyOf":[{"type":"integer"},{"type":"string"}],"x-kubernetes-int-or-string":true,
					"pattern":"` + strings.ReplaceAll(quantityPattern, `\`, `\\`) + `"},
				"port":{"anyOf":[{"type":"integer"},{"type":"string"}],"x-kubernetes-int-or-string":true},
				"any":{"x-kubernetes-preserve-unknown-fields":true},
				"code":{"type":"string"},
				"notes":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"}}}},
				"tree":{"$ref":"#/components/schemas/shop.v1.Node"}
			}}}
		},
		"shop.v1.Node":{"type":"object","properties":{
			"children":{"type":"array","x-kubernetes-list-type":"map","x-kubernetes-list-map-keys":["id"],
				"items":{"$ref":"#/components/schemas/shop.v1.Node"}},
			"id":{"type":"string"}
		}}
	}}}`))
	require.NoError(t, err)
	order := declared[schema.GroupVersionKind{Group: "shop.example.com", Version: "v1", Kind: "Order"}]
	require.NotNil(t, order)

	assert.Equal(t, []Key{{Name: "sku"}}, order.at("spec", "lines").Keys)
	assert.Equal(t, ListAtomic, order.at("spec", "notes").listKind(), "a field called name declares nothing")
	assert.True(t, order.at("spec", "weight").quantity(), "how a CRD declares a quantity")
	for _, name := range []string{"port", "any", "code"} {
		assert.False(t, order.at("spec", name).quantity(), "%s is not declared as one", name)
	}
	deep := order.at("spec", "tree", "children", "[]", "children", "[]", "children")
	assert.Equal(t, []Key{{Name: "id"}}, deep.Keys, "a recursive type declares the same at every depth")

	before := fromYAML(t, `{spec: {lines: [{sku: a, name: same, count: 1}, {sku: b, name: same, count: 1}]}}`)
	after := fromYAML(t, `{spec: {lines: [{sku: a, name: same, count: 1}, {sku: b, name: same, count: 2}]}}`)
	git := fromYAML(t, `{spec: {lines: [{sku: a, name: same, count: 9}, {sku: b, name: same, count: 1}]}}`)
	assert.Equal(t, fromYAML(t, `{spec: {lines: [{sku: a, name: same, count: 9}, {sku: b, name: same, count: 2}]}}`),
		Diff(before, after, order).Apply(after, git))
}

func TestFromOpenAPI_RefusesWhatItCannotRead(t *testing.T) {
	_, err := FromOpenAPI([]byte(`not json`))
	require.Error(t, err)
	declared, err := FromOpenAPI([]byte(`{"openapi":"3.0.0"}`))
	require.NoError(t, err)
	assert.Empty(t, declared)
}

// The API server fills in a default that is empty like any other, and a file in Git can leave it out. A required key has
// none: the zero value that a type of Kubernetes itself carries for it is never filled in.
func TestFromOpenAPI_ReadsAnEmptyDefaultOfAKey(t *testing.T) {
	declared, err := FromOpenAPI([]byte(`{"openapi":"3.0.0","info":{"title":"t","version":"v"},"components":{"schemas":{
		"shop.v1.Order":{
			"type":"object",
			"x-kubernetes-group-version-kind":[{"group":"shop.example.com","version":"v1","kind":"Order"}],
			"properties":{"lines":{"type":"array","x-kubernetes-list-type":"map","x-kubernetes-list-map-keys":["sku","size"],
				"items":{"type":"object","required":["sku"],"properties":{
					"sku":{"type":"string","default":""},"size":{"type":"string","default":""},"count":{"type":"integer"}}}}}
		}
	}}}`))
	require.NoError(t, err)
	order := declared[schema.GroupVersionKind{Group: "shop.example.com", Version: "v1", Kind: "Order"}]
	require.NotNil(t, order)
	assert.Equal(t, []Key{{Name: "sku"}, {Name: "size", Default: ""}}, order.at("lines").Keys)

	before := fromYAML(t, `{lines: [{sku: a, size: "", count: 1}, {sku: b, size: "", count: 1}]}`)
	after := fromYAML(t, `{lines: [{sku: a, size: "", count: 1}, {sku: b, size: "", count: 2}]}`)
	git := fromYAML(t, `{lines: [{sku: a, count: 9}, {sku: b, count: 1}]}`)
	assert.Equal(t, fromYAML(t, `{lines: [{sku: a, count: 9}, {sku: b, count: 2}]}`),
		Diff(before, after, order).Apply(after, git))
}
