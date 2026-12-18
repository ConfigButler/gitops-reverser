// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"slices"

	"k8s.io/apimachinery/pkg/runtime"
)

// Apply is onto with the fields of c as after, the object after the edit, has them. Neither argument is changed.
//
// What onto does not hold and the edit changed comes back whole, as after has it: a part of it could be invalid. A map
// that is there and empty is held.
//
// With the object before the edit as after, it takes the edit out of onto: a field the edit added goes, and one it
// changed or removed is as it was. Of a map that was not there before, only what the edit added goes.
func (c *Change) Apply(after, onto map[string]any) map[string]any {
	if c == nil {
		return runtime.DeepCopyJSON(onto)
	}
	if c.whole {
		return runtime.DeepCopyJSON(after)
	}
	out := runtime.DeepCopyJSON(onto)
	c.applyFields(after, out)
	return out
}

// applyFields puts the changed fields of after in onto.
func (c *Change) applyFields(after, onto map[string]any) {
	for name, change := range c.fields {
		a, has := after[name]
		o, held := onto[name]
		if value, keep := change.applyValue(a, has, o, held); keep {
			onto[name] = value
		} else {
			delete(onto, name)
		}
	}
}

// applyValue is what one changed value becomes, and whether it is there at all. has and held say whether the object
// after the edit and the one it is put on hold it. onto may be changed.
func (c *Change) applyValue(after any, has bool, onto any, held bool) (any, bool) {
	switch {
	case !c.whole && c.list != nil:
		return c.applyList(after, has, onto, held)
	case !c.whole:
		a, aIsMap := after.(map[string]any)
		o, oIsMap := onto.(map[string]any)
		if (aIsMap || !has) && oIsMap && held {
			c.applyFields(a, o)
			return o, has || len(o) > 0
		}
	}
	if !has {
		return nil, false
	}
	return runtime.DeepCopyJSONValue(after), true
}

// applyList is what a list that merges by item becomes. When the items of either side do not fit the declaration it
// is one field, and the edit's list wins.
func (c *Change) applyList(after any, has bool, onto any, held bool) (any, bool) {
	a, aIsList := listOrNone(after, has)
	o, oIsList := listOrNone(onto, held)
	api, apiFits := c.list.itemsOf(a)
	git, gitFits := c.list.itemsOf(o)
	if !aIsList || !oIsList || !apiFits || !gitFits {
		if !has {
			return nil, false
		}
		return runtime.DeepCopyJSONValue(after), true
	}

	merged := c.mergeItems(api, git)
	if c.order {
		merged = inOrderOf(merged, api, git)
	}
	if len(merged) == 0 {
		// As the API has it: empty, or not there.
		return []any{}, has && len(a) == 0
	}
	out := make([]any, len(merged))
	for i, item := range merged {
		out[i] = item.value
	}
	return out, true
}

// mergeItems is git's items with the changed ones as the API has them: one the edit removed is gone, one it changed is
// merged, and one git does not hold goes after the item that it follows in the API.
func (c *Change) mergeItems(api, git []listItem) []listItem {
	holds := byKey(api)
	var merged []listItem
	for _, item := range git {
		change, changed := c.items[item.key]
		if !changed {
			merged = append(merged, item)
			continue
		}
		if change.whole {
			// Removed, or removed and added again: then it is a new item, and goes where a new one does.
			continue
		}
		a, has := holds[item.key]
		if value, keep := change.applyValue(a, has, item.value, true); keep {
			merged = append(merged, listItem{key: item.key, value: value})
		}
	}
	for i, item := range api {
		if _, changed := c.items[item.key]; !changed || indexOf(merged, item.key) >= 0 {
			continue
		}
		added := listItem{key: item.key, value: runtime.DeepCopyJSONValue(item.value)}
		merged = slices.Insert(merged, afterPredecessor(merged, api[:i]), added)
	}
	return merged
}

// inOrderOf is merged in the API's order. An item only git holds goes after the item that it follows in git.
func inOrderOf(merged, api, git []listItem) []listItem {
	var ordered []listItem
	for _, item := range api {
		if i := indexOf(merged, item.key); i >= 0 {
			ordered = append(ordered, merged[i])
		}
	}
	for i, item := range git {
		at := indexOf(merged, item.key)
		if at < 0 || indexOf(ordered, item.key) >= 0 {
			continue
		}
		ordered = slices.Insert(ordered, afterPredecessor(ordered, git[:i]), merged[at])
	}
	return ordered
}

// afterPredecessor is the place in list after the last of before that list holds, or first when it holds none.
func afterPredecessor(list, before []listItem) int {
	for _, item := range slices.Backward(before) {
		if i := indexOf(list, item.key); i >= 0 {
			return i + 1
		}
	}
	return 0
}

func indexOf(items []listItem, key string) int {
	return slices.IndexFunc(items, func(item listItem) bool { return item.key == key })
}
