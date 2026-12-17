// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"fmt"
	"math/big"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
)

// orderMark follows the path of a list whose items are the same and in another order.
const orderMark = " (order)"

// Kept is the places where merged holds another value than live, the object as the cluster has it: what a merge kept
// of the other side, by path and sorted. An object for which it names any was never in the cluster in that form.
//
// A field that merged does not hold is not named, since a file usually leaves out what the API server fills in. An
// item of a list that merges by item is: the API server adds none. Where such a list holds its items in another order
// than live, which can change what runs, it is named with orderMark.
func Kept(merged, live map[string]any, d *Declaration) []string {
	var paths []string
	keptInMap(merged, live, d, "", &paths)
	slices.Sort(paths)
	return paths
}

func keptInMap(merged, live map[string]any, d *Declaration, path string, paths *[]string) {
	for name, m := range merged {
		at := name
		if path != "" {
			at = path + "." + name
		}
		l, has := live[name]
		keptInValue(m, l, has, d.field(name), at, paths)
	}
	for name, l := range live {
		// A keyed list that merged does not hold lacks every item the cluster has.
		if _, held := merged[name]; !held && d.field(name).listKind() != ListAtomic {
			at := strings.TrimPrefix(path+"."+name, ".")
			keptInValue([]any{}, l, true, d.field(name), at, paths)
		}
	}
}

func keptInValue(merged, live any, has bool, d *Declaration, path string, paths *[]string) {
	if sameValue(merged, live, d) {
		return
	}
	switch m := merged.(type) {
	case map[string]any:
		l, isMap := live.(map[string]any)
		if isMap || (!has && len(m) == 0) {
			keptInMap(m, l, d, path, paths)
			return
		}
	case []any:
		l, isList := listOrNone(live, has)
		if isList && d.listKind() != ListAtomic {
			if keptInItems(m, l, d, path, paths) {
				return
			}
		}
		if isList && len(m) == len(l) {
			for i := range m {
				keptInValue(m[i], l[i], true, d.items(), fmt.Sprintf("%s[%d]", path, i), paths)
			}
			return
		}
	}
	*paths = append(*paths, path)
}

// keptInItems is keptInValue for a list that merges by item, and false when the items do not fit d.
func keptInItems(merged, live []any, d *Declaration, path string, paths *[]string) bool {
	m, mFits := d.itemsOf(merged)
	l, lFits := d.itemsOf(live)
	if !mFits || !lFits {
		return false
	}
	holds, held := byKey(l), byKey(m)
	if d.ordered() && !slices.Equal(commonKeys(m, holds), commonKeys(l, held)) {
		*paths = append(*paths, path+orderMark)
	}
	for _, item := range m {
		at := fmt.Sprintf("%s[%s]", path, describeKey(item.key))
		other, has := holds[item.key]
		if !has {
			*paths = append(*paths, at)
			continue
		}
		keptInValue(item.value, other, true, d.items(), at, paths)
	}
	for _, item := range l {
		if _, ok := held[item.key]; !ok {
			*paths = append(*paths, fmt.Sprintf("%s[%s]", path, describeKey(item.key)))
		}
	}
	return true
}

// describeKey is an item's key as a path shows it: app, or 80,TCP.
func describeKey(key string) string {
	return strings.NewReplacer(`"`, "", "[", "", "]", "").Replace(key)
}

// sameValue reports whether two values of a field that d declares are one to the API server: equal, one number, or one
// quantity written in two ways. A field that is not declared as a quantity is compared as it is: in a ConfigMap, "1" and
// "1000m" are two values.
func sameValue(a, b any, d *Declaration) bool {
	if equality.Semantic.DeepEqual(a, b) {
		return true
	}
	if !d.quantity() {
		// Not as quantities, which round what is smaller than a billionth.
		m, n := number(a), number(b)
		return m != nil && n != nil && m.Cmp(n) == 0
	}
	x, xOK := quantity(a)
	y, yOK := quantity(b)
	return xOK && yOK && x.Cmp(y) == 0
}

// number is the exact value of a number, and nil for anything else. A float64 does not hold every int64.
func number(value any) *big.Float {
	switch n := value.(type) {
	case int64:
		return new(big.Float).SetInt64(n)
	case float64:
		return big.NewFloat(n)
	}
	return nil
}

func quantity(value any) (resource.Quantity, bool) {
	switch value.(type) {
	case string, int64, float64:
		q, err := resource.ParseQuantity(fmt.Sprint(value))
		return q, err == nil
	}
	return resource.Quantity{}, false
}
