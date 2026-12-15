// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"encoding/json"

	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// holdsField reports whether obj holds a field, named the way server-side apply names it in managedFields: a
// path of fields, of list items by their key, value or index.
func holdsField(obj map[string]any, p fieldpath.Path) bool {
	var cur any = obj
	for _, pe := range p {
		if pe.FieldName != nil {
			m, _ := cur.(map[string]any)
			next, ok := m[*pe.FieldName]
			if !ok {
				return false
			}
			cur = next
			continue
		}
		list, _ := cur.([]any)
		i := itemIndex(list, pe)
		if i < 0 {
			return false
		}
		cur = list[i]
	}
	return true
}

// itemIndex finds the list item a path element names: by key fields, by value, or by index.
func itemIndex(list []any, pe fieldpath.PathElement) int {
	for i, item := range list {
		switch {
		case pe.Index != nil && *pe.Index == i,
			pe.Value != nil && canonical(item) == canonical((*pe.Value).Unstructured()):
			return i
		case pe.Key != nil:
			if m, ok := item.(map[string]any); ok && hasKey(m, pe) {
				return i
			}
		}
	}
	return -1
}

func hasKey(item map[string]any, pe fieldpath.PathElement) bool {
	for _, f := range *pe.Key {
		if canonical(item[f.Name]) != canonical(f.Value.Unstructured()) {
			return false
		}
	}
	return true
}

// canonical is a value's JSON, map keys sorted: two equal values give equal strings.
func canonical(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}
