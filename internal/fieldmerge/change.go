// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
)

// Change is which fields an edit changed: their places, not their values. The values are in the object after the
// edit, which Apply takes beside it. Nil is an edit that changed nothing.
//
// It names places rather than comparing two versions again later, so an edit that sets a value back to what it was
// is still an edit of that field (Compose).
type Change struct {
	// whole is a value the edit replaced, or removed, as one: a scalar, an atomic list or map, or one that is gone.
	whole bool
	// fields are the changed fields of a map.
	fields map[string]*Change
	// list declares the list the change is of, nil for a map. items are its changed items by key, and order says the
	// edit changed the order of the items that were there before and after.
	list  *Declaration
	items map[string]*Change
	order bool
}

// Diff is what an edit changed between before and after, two versions of one object whose type declares d.
func Diff(before, after map[string]any, d *Declaration) *Change {
	return diffMap(before, after, d)
}

func diffMap(before, after map[string]any, d *Declaration) *Change {
	if d.atomicMap() {
		if equality.Semantic.DeepEqual(before, after) {
			return nil
		}
		return &Change{whole: true}
	}
	fields := map[string]*Change{}
	for name, b := range before {
		a, has := after[name]
		if c := diffValue(b, true, a, has, d.field(name)); c != nil {
			fields[name] = c
		}
	}
	for name, a := range after {
		if _, had := before[name]; !had {
			if c := diffValue(nil, false, a, true, d.field(name)); c != nil {
				fields[name] = c
			}
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return &Change{fields: fields}
}

// diffValue is what an edit changed in one value. had and has say whether the object held it before and after.
func diffValue(before any, had bool, after any, has bool, d *Declaration) *Change {
	if had && has && equality.Semantic.DeepEqual(before, after) {
		return nil
	}
	// The API server can leave out a list that became empty, so one that is gone is an empty one.
	oldList, oldIsList := listOrNone(before, had)
	newList, newIsList := listOrNone(after, has)
	if d.listKind() != ListAtomic && oldIsList && newIsList {
		return diffList(oldList, newList, d)
	}
	return diffMapValue(before, had, after, has, d)
}

// diffMapValue is diffValue for a value that is a map, or is one field.
func diffMapValue(before any, had bool, after any, has bool, d *Declaration) *Change {
	a, aIsMap := after.(map[string]any)
	b, bIsMap := before.(map[string]any)
	if !has || !aIsMap || (had && !bIsMap) || d.atomicMap() {
		return &Change{whole: true}
	}
	if c := diffMap(b, a, d); c != nil || had {
		return c
	}
	// Nothing became an empty map.
	return &Change{}
}

// listOrNone is a value as a list, an absent one as an empty list, and false for any other value.
func listOrNone(value any, held bool) ([]any, bool) {
	if !held || value == nil {
		return nil, true
	}
	list, ok := value.([]any)
	return list, ok
}

// diffList is what an edit changed in a list that merges by item. When the items do not fit d, the list is one field.
func diffList(before, after []any, d *Declaration) *Change {
	b, bFits := d.itemsOf(before)
	a, aFits := d.itemsOf(after)
	if !bFits || !aFits {
		return &Change{whole: true}
	}
	held := byKey(b)
	holds := byKey(a)
	c := &Change{list: d, items: map[string]*Change{}}
	for _, item := range b {
		if _, kept := holds[item.key]; !kept {
			c.items[item.key] = &Change{whole: true}
		}
	}
	for _, item := range a {
		old, had := held[item.key]
		if d.List == ListSet {
			if !had {
				c.items[item.key] = &Change{}
			}
			continue
		}
		if change := diffValue(old, had, item.value, true, d.items()); change != nil {
			c.items[item.key] = change
		}
	}
	// The order of a set means nothing.
	c.order = d.List == ListKeyed && !slices.Equal(commonKeys(b, holds), commonKeys(a, held))
	if len(c.items) == 0 && !c.order {
		return nil
	}
	return c
}

func byKey(items []listItem) map[string]any {
	out := make(map[string]any, len(items))
	for _, item := range items {
		out[item.key] = item.value
	}
	return out
}

// commonKeys is the keys of items that in holds too, in order.
func commonKeys(items []listItem, in map[string]any) []string {
	var out []string
	for _, item := range items {
		if _, ok := in[item.key]; ok {
			out = append(out, item.key)
		}
	}
	return out
}

// Compose is the two edits first and then second as one, for two edits with no other write between them: applied
// with the object after second, it does what applying one after the other does. A field that second set back to
// what it was before first is in it, since first changed it.
func Compose(first, second *Change) *Change {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	case first.whole || second.whole || (first.list == nil) != (second.list == nil):
		return &Change{whole: true}
	}
	return &Change{
		list:   second.list,
		order:  first.order || second.order,
		fields: composeAll(first.fields, second.fields),
		items:  composeAll(first.items, second.items),
	}
}

func composeAll(first, second map[string]*Change) map[string]*Change {
	if len(first) == 0 {
		return second
	}
	out := make(map[string]*Change, len(first)+len(second))
	for name, c := range first {
		out[name] = c
	}
	for name, c := range second {
		out[name] = Compose(out[name], c)
	}
	return out
}
