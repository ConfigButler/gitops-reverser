// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// Field paths are JSON pointers, as in package protocol.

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

// removeAt deletes the field at a JSON pointer, and the maps it leaves empty.
func removeAt(obj map[string]any, pointer string) bool {
	segs := protocol.PointerSegments(pointer)
	var walk func(m map[string]any, i int) bool
	walk = func(m map[string]any, i int) bool {
		key := segs[i]
		if i == len(segs)-1 {
			_, ok := m[key]
			delete(m, key)
			return ok
		}
		next, ok := m[key].(map[string]any)
		if !ok {
			return false
		}
		removed := walk(next, i+1)
		if removed && len(next) == 0 {
			delete(m, key)
		}
		return removed
	}
	return walk(obj, 0)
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
	out := make([]string, 0, len(changed))
	for p := range changed {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// expectedValues maps each field the folder sets to the value the dry run left there: what a
// write of the applier's leaves in the object, the API server's defaulting and normalizing
// included. A Secret's values are hashed: the report never carries them. A Secret's stringData is
// write-only, so its keys are expected under data, where the API server moves them.
func expectedValues(desired, dryRun *unstructured.Unstructured) map[string]string {
	secret := protocol.IsSecret(desired)
	out := map[string]string{}
	leaves("", desired.Object, func(path string, _ any) {
		if path == "/apiVersion" || path == "/kind" || isServerOwned(path) {
			return
		}
		if secret && strings.HasPrefix(path, "/stringData/") {
			path = "/data/" + strings.TrimPrefix(path, "/stringData/")
		}
		v, ok := protocol.ValueAt(dryRun.Object, path)
		if !ok {
			return
		}
		out[path] = protocol.ExpectedValue(secret, path, v)
	})
	return out
}

// fieldPathToPointer turns the field path a server-side apply conflict names (".data.a",
// ".spec.replicas") into a JSON pointer into obj. The path prints map keys unescaped, so a key with
// a dot in it (".metadata.labels.app.kubernetes.io/name") is resolved against the keys obj has. A
// path into a list item (`[name="web"]`) has no pointer: it is refused, and the conflict stands.
func fieldPathToPointer(obj map[string]any, fieldPath string) (string, bool) {
	if !strings.HasPrefix(fieldPath, ".") || strings.ContainsAny(fieldPath, "[]") {
		return "", false
	}
	var walk func(m map[string]any, rest string) (string, bool)
	walk = func(m map[string]any, rest string) (string, bool) {
		found, pointer := 0, ""
		for k, v := range m {
			switch {
			case rest == k:
				found, pointer = found+1, "/"+protocol.EscapePointer(k)
			case strings.HasPrefix(rest, k+"."):
				child, ok := v.(map[string]any)
				if !ok {
					continue
				}
				if p, ok := walk(child, strings.TrimPrefix(rest, k+".")); ok {
					found, pointer = found+1, "/"+protocol.EscapePointer(k)+p
				}
			}
		}
		return pointer, found == 1
	}
	return walk(obj, strings.TrimPrefix(fieldPath, "."))
}
