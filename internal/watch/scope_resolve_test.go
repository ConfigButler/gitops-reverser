// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var configMapGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}

// streamedCM is an unstructured ConfigMap a replay fold would carry, used across the
// scope-resolution tests.
func streamedCM(namespace, name, rv string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": name, "namespace": namespace},
		"data":       map[string]interface{}{"k": "v"},
	}}
	u.SetResourceVersion(rv)
	return u
}

func TestDesiredFromObject(t *testing.T) {
	live := streamedCM("default", "app", "3")
	live.SetUID("uid-1")
	dr, ok := desiredFromObject(configMapGVR, live)
	require.True(t, ok)
	assert.Equal(t, "configmaps", dr.Resource.Resource)
	assert.Equal(t, "app", dr.Resource.Name)
	assert.Equal(t, "default", dr.Resource.Namespace)
	assert.Equal(t, "uid-1", dr.UID)
	assert.Equal(t, "3", dr.ResourceVersion)
	assert.Empty(t, dr.Object.GetUID(), "the version is beside the object, which is what Git holds")
	assert.Empty(t, dr.Object.GetResourceVersion())

	_, ok = desiredFromObject(configMapGVR, (*unstructured.Unstructured)(nil))
	assert.False(t, ok, "a nil object is not a desired entry")
}
