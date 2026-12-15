// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"bytes"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// A field is named the way server-side apply names it in managedFields: a path of elements, each a
// field ("f:spec"), a list item by its key ("k:{"name":"web"}"), a set member ("v:"a"") or an index
// ("i:0"). Naming list items by key is what makes a comparison exact: a sidecar someone adds to a
// list the folder sets is another item, not a change to the folder's items.
//
// A FieldKey is such a path as one string: its elements escaped as JSON pointer segments ("~" as
// "~0", "/" as "~1") and joined with "/".

// FieldKey is the string form of a field path.
func FieldKey(p fieldpath.Path) string {
	var b strings.Builder
	for _, pe := range p {
		s, err := fieldpath.SerializePathElement(pe)
		if err != nil {
			return ""
		}
		b.WriteString("/" + EscapePointer(s))
	}
	return b.String()
}

// ParseFieldKey reads a FieldKey back into a path.
func ParseFieldKey(key string) (fieldpath.Path, bool) {
	var out fieldpath.Path
	for _, seg := range PointerSegments(key) {
		pe, err := fieldpath.DeserializePathElement(seg)
		if err != nil {
			return nil, false
		}
		out = append(out, pe)
	}
	return out, true
}

// OwnedLeaves are the leaf fields a manager owns in obj by Apply, from its managedFields.
func OwnedLeaves(obj *unstructured.Unstructured, manager string) (*fieldpath.Set, bool) {
	set := &fieldpath.Set{}
	found := false
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager != manager || entry.Operation != metav1.ManagedFieldsOperationApply ||
			entry.FieldsV1 == nil || entry.Subresource != "" {
			continue
		}
		s := &fieldpath.Set{}
		if err := s.FromJSON(bytes.NewReader(entry.FieldsV1.GetRawBytes())); err != nil {
			return nil, false
		}
		set, found = set.Union(s), true
	}
	return set.Leaves(), found
}

// OthersLeaves are the leaf fields every manager but one owns in obj, on the main resource.
func OthersLeaves(obj *unstructured.Unstructured, manager string) *fieldpath.Set {
	set := &fieldpath.Set{}
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager == manager || entry.FieldsV1 == nil || entry.Subresource != "" {
			continue
		}
		s := &fieldpath.Set{}
		if err := s.FromJSON(bytes.NewReader(entry.FieldsV1.GetRawBytes())); err == nil {
			set = set.Union(s)
		}
	}
	return set.Leaves()
}

// FieldValue is the value at a field path in an object, and whether it is there.
func FieldValue(obj map[string]any, p fieldpath.Path) (any, bool) {
	var cur any = obj
	for _, pe := range p {
		next, ok := step(cur, pe)
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// RemoveField deletes the field at a path: a map entry, or a list item. It reports whether the
// field was there.
func RemoveField(obj map[string]any, p fieldpath.Path) bool {
	if len(p) == 0 {
		return false
	}
	parent, ok := FieldValue(obj, p[:len(p)-1])
	if !ok {
		return false
	}
	last := p[len(p)-1]
	if last.FieldName != nil {
		m, ok := parent.(map[string]any)
		if !ok {
			return false
		}
		if _, there := m[*last.FieldName]; !there {
			return false
		}
		delete(m, *last.FieldName)
		return true
	}
	list, ok := parent.([]any)
	if !ok {
		return false
	}
	i := itemIndex(list, last)
	if i < 0 {
		return false
	}
	trimmed := make([]any, 0, len(list)-1)
	trimmed = append(trimmed, list[:i]...)
	trimmed = append(trimmed, list[i+1:]...)
	grand, ok := FieldValue(obj, p[:len(p)-2])
	if m, isMap := grand.(map[string]any); ok && isMap && p[len(p)-2].FieldName != nil {
		m[*p[len(p)-2].FieldName] = trimmed
		return true
	}
	return false
}

func step(cur any, pe fieldpath.PathElement) (any, bool) {
	if pe.FieldName != nil {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := m[*pe.FieldName]
		return v, ok
	}
	list, ok := cur.([]any)
	if !ok {
		return nil, false
	}
	if i := itemIndex(list, pe); i >= 0 {
		return list[i], true
	}
	return nil, false
}

// itemIndex finds the list item a path element names: by key fields, by value, or by index.
func itemIndex(list []any, pe fieldpath.PathElement) int {
	switch {
	case pe.Index != nil:
		if *pe.Index < len(list) {
			return *pe.Index
		}
	case pe.Value != nil:
		want := Canonical((*pe.Value).Unstructured())
		for i, item := range list {
			if Canonical(item) == want {
				return i
			}
		}
	case pe.Key != nil:
		for i, item := range list {
			m, ok := item.(map[string]any)
			if ok && keyMatches(m, pe) {
				return i
			}
		}
	}
	return -1
}

func keyMatches(item map[string]any, pe fieldpath.PathElement) bool {
	for _, f := range *pe.Key {
		if Canonical(item[f.Name]) != Canonical(f.Value.Unstructured()) {
			return false
		}
	}
	return true
}

// isSecretData reports whether a path is under a Secret's data.
func isSecretData(p fieldpath.Path) bool {
	return len(p) > 0 && p[0].FieldName != nil && *p[0].FieldName == "data"
}
