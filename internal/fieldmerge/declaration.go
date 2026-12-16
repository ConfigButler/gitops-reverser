// SPDX-License-Identifier: Apache-2.0

// Package fieldmerge puts what an edit changed onto another version of the same object, such as the one Git
// holds. Diff says which fields an edit changed, from the object before and after it; Change.Apply puts those
// fields onto an object and leaves every other field as it is. Where both sides changed one field, the edit wins.
//
// How a list or a map merges is what its type declares in the Kubernetes schema (Declaration), as for
// server-side apply. Nothing is guessed from the data: an undeclared list is one field.
// docs/spec/merge-edits-by-field.md describes the rules.
package fieldmerge

import (
	"encoding/json"
)

// ListKind says how a list merges.
type ListKind int

const (
	// ListAtomic is a list that is one field: x-kubernetes-list-type atomic, or not declared.
	ListAtomic ListKind = iota
	// ListKeyed is a list that merges by item, matched on its keys: x-kubernetes-list-type map.
	ListKeyed
	// ListSet is a list that merges by value: x-kubernetes-list-type set.
	ListSet
)

// Key is one key field of a keyed list. Default is the value an item without the field has, nil when the schema
// declares none.
type Key struct {
	Name    string
	Default any
}

// Declaration is how the value at one place in an object merges, as its type declares it. Nil declares nothing: a
// map merges by field, and a list is one field. Declarations of a recursive type point back at themselves.
type Declaration struct {
	// AtomicMap makes a map one value.
	AtomicMap bool
	// List is how a list merges, and Keys its keys when it is ListKeyed.
	List ListKind
	Keys []Key
	// Fields declare the fields of a map, and Values every field Fields does not name.
	Fields map[string]*Declaration
	Values *Declaration
	// Items declares the items of a list.
	Items *Declaration
	// Quantity is a value that can be written in more than one way, such as 1 and 1000m: one declared as a quantity, or
	// with no type, as a custom resource declares its quantities.
	Quantity bool
}

func (d *Declaration) field(name string) *Declaration {
	if d == nil {
		return nil
	}
	if f, ok := d.Fields[name]; ok {
		return f
	}
	return d.Values
}

func (d *Declaration) items() *Declaration {
	if d == nil {
		return nil
	}
	return d.Items
}

func (d *Declaration) atomicMap() bool { return d != nil && d.AtomicMap }

func (d *Declaration) quantity() bool { return d != nil && d.Quantity }

// ordered reports whether the order of a list that merges by item means something. That of a set does not.
func (d *Declaration) ordered() bool { return d.listKind() == ListKeyed }

func (d *Declaration) listKind() ListKind {
	if d == nil {
		return ListAtomic
	}
	return d.List
}

// listItem is an item of a list, by what it is matched on.
type listItem struct {
	key   string
	value any
}

// itemsOf is the items of a list by the declaration's keys, and false when they do not fit it: an item is not a map,
// lacks a key that has no default, or occurs twice. Such a list is one field.
func (d *Declaration) itemsOf(list []any) ([]listItem, bool) {
	out := make([]listItem, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, value := range list {
		key, ok := d.keyOf(value)
		if !ok || seen[key] {
			return nil, false
		}
		seen[key] = true
		out = append(out, listItem{key: key, value: value})
	}
	return out, true
}

func (d *Declaration) keyOf(value any) (string, bool) {
	id := value
	if d.List == ListKeyed {
		item, ok := value.(map[string]any)
		if !ok || len(d.Keys) == 0 {
			return "", false
		}
		values := make([]any, len(d.Keys))
		for i, key := range d.Keys {
			v, held := item[key.Name]
			if !held || v == nil {
				v = key.Default
			}
			if v == nil {
				return "", false
			}
			values[i] = v
		}
		id = values
	}
	raw, err := json.Marshal(id)
	return string(raw), err == nil
}
