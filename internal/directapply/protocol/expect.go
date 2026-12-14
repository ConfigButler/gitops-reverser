// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Field paths are JSON pointers (RFC 6901): "/spec/replicas", "/metadata/labels/app.kubernetes.io~1name".
// A list is one field: its items are compared as a whole, since the API server can default fields
// inside each item, and a list has no stable key in general.

// EscapePointer escapes one segment of a JSON pointer.
func EscapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

func unescapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
}

// PointerSegments splits a JSON pointer into its unescaped segments.
func PointerSegments(pointer string) []string {
	segs := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	for i, s := range segs {
		segs[i] = unescapePointer(s)
	}
	return segs
}

// ValueAt returns the value at a JSON pointer, and whether it is there.
func ValueAt(obj map[string]any, pointer string) (any, bool) {
	var cur any = obj
	for _, seg := range PointerSegments(pointer) {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[seg]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// IsSecret reports whether obj is a core Secret, whose values the report never carries.
func IsSecret(obj *unstructured.Unstructured) bool {
	return obj.GetAPIVersion() == "v1" && obj.GetKind() == "Secret"
}

// ExpectedValue is the form an Event's Expect holds a value in: its JSON, or for a Secret's data
// a hash of that JSON.
func ExpectedValue(secret bool, path string, v any) string {
	c := Canonical(v)
	if secret && (strings.HasPrefix(path, "/data/") || path == "/data") {
		sum := sha256.Sum256([]byte(c))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return c
}

// Matches reports whether obj carries every expected value: whether this version can be the write
// the expectations describe.
func Matches(obj *unstructured.Unstructured, expect map[string]string) bool {
	secret := IsSecret(obj)
	for path, want := range expect {
		v, ok := ValueAt(obj.Object, path)
		if !ok || ExpectedValue(secret, path, v) != want {
			return false
		}
	}
	return true
}

// Canonical is a value's JSON, map keys sorted: two equal values give equal strings.
func Canonical(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}
