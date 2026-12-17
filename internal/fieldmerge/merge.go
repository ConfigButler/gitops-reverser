// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
)

// Conflict is a field that the draft and live both changed, each to another value.
type Conflict struct {
	// Path is where the field is, as Kept writes it.
	Path string
	// Lost is the value of the draft, which the merge does not have. Nil when the draft removed the field.
	Lost any
}

// Merge is a three-way merge of one object: what the draft changed since base, put in live. Where both changed one
// field, live wins, and the conflicts say what the draft wanted there, sorted by path. A value that both set alike is
// no conflict. No argument is changed.
//
// It is the merge krm-stream makes of a form and the object on the server, with the other side winning
// (docs/facts/krm-stream-and-fieldmerge.md).
func Merge(base, draft, live map[string]any, d *Declaration) (map[string]any, []Conflict) {
	merged := Diff(base, live, d).Apply(live, draft)
	var lost []Conflict
	// What the draft changed and the merge has otherwise was changed by live too: the merge is the draft in every field
	// that live did not change.
	Diff(base, draft, d).lostIn(merged, true, draft, true, d, "", &lost)
	slices.SortFunc(lost, func(a, b Conflict) int { return cmp.Compare(a.Path, b.Path) })
	return merged, lost
}

// lostIn adds the places of c where merged has another value than draft. has and wanted say whether either holds the
// value at path. A map, a list or an item that one of them does not hold is one conflict.
func (c *Change) lostIn(
	merged any, has bool, draft any, wanted bool, d *Declaration, path string, lost *[]Conflict,
) {
	if c == nil || (!has && !wanted) || (has && wanted && sameValue(merged, draft, d)) {
		return
	}
	if c.list != nil && c.lostInItems(merged, has, draft, wanted, d, path, lost) {
		return
	}
	if c.list == nil && !c.whole && c.lostInFields(merged, draft, d, path, lost) {
		return
	}
	if !wanted {
		draft = nil
	}
	*lost = append(*lost, Conflict{Path: path, Lost: runtime.DeepCopyJSONValue(draft)})
}

// lostInFields is lostIn for a map that merges by field, and false when either side has another value there.
func (c *Change) lostInFields(merged, draft any, d *Declaration, path string, lost *[]Conflict) bool {
	m, mIsMap := merged.(map[string]any)
	w, wIsMap := draft.(map[string]any)
	if !mIsMap || !wIsMap {
		return false
	}
	for name, change := range c.fields {
		mv, mHas := m[name]
		wv, wHas := w[name]
		at := strings.TrimPrefix(path+"."+name, ".")
		change.lostIn(mv, mHas, wv, wHas, d.field(name), at, lost)
	}
	return true
}

// lostInItems is lostIn for a list that merges by item, and false when the items do not fit d. A list that is not there
// is an empty one.
func (c *Change) lostInItems(
	merged any, has bool, draft any, wanted bool, d *Declaration, path string, lost *[]Conflict,
) bool {
	mList, mIsList := listOrNone(merged, has)
	wList, wIsList := listOrNone(draft, wanted)
	m, mFits := c.list.itemsOf(mList)
	w, wFits := c.list.itemsOf(wList)
	if !mIsList || !wIsList || !mFits || !wFits {
		return false
	}
	holds, wants := byKey(m), byKey(w)
	for key, change := range c.items {
		mv, mHas := holds[key]
		wv, wHas := wants[key]
		change.lostIn(mv, mHas, wv, wHas, d.items(), fmt.Sprintf("%s[%s]", path, describeKey(key)), lost)
	}
	if c.order && !slices.Equal(commonKeys(m, wants), commonKeys(w, holds)) {
		*lost = append(*lost, Conflict{Path: path + orderMark, Lost: runtime.DeepCopyJSONValue(draft)})
	}
	return true
}
