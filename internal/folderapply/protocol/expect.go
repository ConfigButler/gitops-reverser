// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"crypto/hmac"
	"crypto/rand"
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

// KeyBytes is the length of the key a request carries for the hashes of its expected values.
const KeyBytes = 32

// NewKey makes a random key for one request's hashes.
func NewKey() ([]byte, error) {
	key := make([]byte, KeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return key, nil
}

// Expected is what an Event's Expect holds: for every leaf field manager owns by Apply in a dry
// run's answer, the value there. Those are the values a write of the applier's leaves, the API
// server's defaulting and normalizing included, named per list item by key. Nil when the answer
// names no fields of manager. A value Expect holds as a hash is keyed with key, the request's.
func Expected(dryRun *unstructured.Unstructured, manager string, key []byte) map[string]string {
	leaves, ok := OwnedLeaves(dryRun, manager)
	if !ok {
		return nil
	}
	return ExpectedAt(dryRun, leaves, key)
}

// ExpectedAt is what an Event's Expect holds for the fields of obj a set names: a version that carries
// them is one obj's values were left in. A field obj does not hold is left out, and so is
// OwnerAnnotation.
func ExpectedAt(obj *unstructured.Unstructured, fields *fieldpath.Set, key []byte) map[string]string {
	secret := IsSecret(obj)
	out := map[string]string{}
	owner := fieldpath.MakePathOrDie("metadata", "annotations", OwnerAnnotation)
	fields.Iterate(func(p fieldpath.Path) {
		if p.Equals(owner) {
			return
		}
		if secret {
			// stringData is write-only: the API server moves each key to data.
			p = stringDataAsData(p)
		}
		if v, ok := FieldValue(obj.Object, p); ok {
			field := FieldKey(p)
			out[field] = expectedValue(key, identity(obj, field), secret && isSecretData(p), v)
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

// hashPrefix marks an expected value held as its hash.
const hashPrefix = "hmac-sha256:"

// expectedValue is the form Expect holds a value in: its JSON, or for a Secret's data and for a
// value longer than maxPlainExpect an HMAC of it, keyed with the request's key, over the field's
// identity and the value. The key is never stored or reported, so neither the report nor the
// stored plan lets anyone check a guess at a value; the identity keeps two fields that hold one
// value from showing it.
func expectedValue(key []byte, identity string, hashed bool, v any) string {
	c := Canonical(v)
	if !hashed && len(c) <= maxPlainExpect {
		return c
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(identity))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(c))
	return hashPrefix + hex.EncodeToString(mac.Sum(nil))
}

// Hashed reports whether expect holds any value as its hash: such values can be checked only with
// the key of the request that made them.
func Hashed(expect map[string]string) bool {
	for _, v := range expect {
		if strings.HasPrefix(v, hashPrefix) {
			return true
		}
	}
	return false
}

// identity names one field of one object for its hash: kind, namespace, name and field key.
func identity(obj *unstructured.Unstructured, field string) string {
	return obj.GetKind() + "/" + obj.GetNamespace() + "/" + obj.GetName() + "/" + field
}

// Matches reports whether obj carries every expected value: whether this version can be the write
// the expectations describe. key is the request's that made them. Fields of other managers, list
// items included, are not compared.
func Matches(obj *unstructured.Unstructured, expect map[string]string, key []byte) bool {
	secret := IsSecret(obj)
	for field, want := range expect {
		p, ok := ParseFieldKey(field)
		if !ok {
			return false
		}
		v, ok := FieldValue(obj.Object, p)
		if !ok || expectedValue(key, identity(obj, field), secret && isSecretData(p), v) != want {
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
