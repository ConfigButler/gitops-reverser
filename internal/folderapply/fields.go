// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Field paths are JSON pointers, as in package protocol.

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// leaves calls fn for every leaf of obj: every value that is not a map, lists included.
func leaves(prefix string, obj any, fn func(path string, value any)) {
	m, ok := obj.(map[string]any)
	if !ok || len(m) == 0 {
		fn(prefix, obj)
		return
	}
	for k, v := range m {
		leaves(prefix+"/"+protocol.EscapePointer(k), v, fn)
	}
}

// isServerOwned reports whether the API server writes path on every version, never the folder: it
// says nothing about what an apply changed.
func isServerOwned(path string) bool {
	for _, p := range []string{
		"/metadata/resourceVersion", "/metadata/managedFields", "/metadata/generation", "/metadata/uid",
		"/metadata/creationTimestamp", "/metadata/selfLink", "/status",
	} {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// changedPaths are the leaf paths whose values differ between before and after, the server's own
// bookkeeping left out. before is nil for an object that does not exist yet.
func changedPaths(before, after *unstructured.Unstructured) []string {
	values := map[string]string{}
	if before != nil {
		leaves("", before.Object, func(path string, v any) {
			if !isServerOwned(path) {
				values[path] = protocol.Canonical(v)
			}
		})
	}
	changed := map[string]bool{}
	leaves("", after.Object, func(path string, v any) {
		if isServerOwned(path) {
			return
		}
		if old, ok := values[path]; !ok || old != protocol.Canonical(v) {
			changed[path] = true
		}
		delete(values, path)
	})
	for path := range values {
		changed[path] = true
	}
	return sortedKeys(changed)
}
