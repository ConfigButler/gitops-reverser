// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// The changed paths of a plan or a write are JSON pointers (RFC 6901): "/spec/replicas",
// "/metadata/labels/app.kubernetes.io~1name", a list as one field. Expected values are named by
// field keys (fieldset.go).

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

// Expected is what an Event's Expect holds: for every leaf field manager owns by Apply in a dry
// run's answer, the value there. Those are the values a write of the applier's leaves, the API
// server's defaulting and normalizing included, named per list item by key. Nil when the answer
// names no fields of manager.
func Expected(dryRun *unstructured.Unstructured, manager string) map[string]string {
	leaves, ok := OwnedLeaves(dryRun, manager)
	if !ok {
		return nil
	}
	secret := IsSecret(dryRun)
	out := map[string]string{}
	leaves.Iterate(func(p fieldpath.Path) {
		if secret {
			// stringData is write-only: the API server moves each key to data.
			p = stringDataAsData(p)
		}
		if v, ok := FieldValue(dryRun.Object, p); ok {
			out[FieldKey(p)] = expectedValue(secret && isSecretData(p), v)
		}
	})
	return out
}

func stringDataAsData(p fieldpath.Path) fieldpath.Path {
	if len(p) == 0 || p[0].FieldName == nil || *p[0].FieldName != "stringData" {
		return p
	}
	data := "data"
	return append(fieldpath.Path{{FieldName: &data}}, p[1:]...)
}

// maxPlainExpect is the longest value Expect holds as it is; a longer one is held as its hash. The
// stored plan holds every expected value of a folder, and the status that stores it has the API
// server's limit on one object: a ConfigMap of config files would fill it.
const maxPlainExpect = 64

// expectedValue is the form Expect holds a value in: its JSON, or a hash of it for a Secret's data
// and for a value longer than maxPlainExpect.
func expectedValue(hashed bool, v any) string {
	c := Canonical(v)
	if hashed || len(c) > maxPlainExpect {
		sum := sha256.Sum256([]byte(c))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return c
}

// Matches reports whether obj carries every expected value: whether this version can be the write
// the expectations describe. Fields of other managers, list items included, are not compared.
func Matches(obj *unstructured.Unstructured, expect map[string]string) bool {
	secret := IsSecret(obj)
	for key, want := range expect {
		p, ok := ParseFieldKey(key)
		if !ok {
			return false
		}
		v, ok := FieldValue(obj.Object, p)
		if !ok || expectedValue(secret && isSecretData(p), v) != want {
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
