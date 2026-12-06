// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"hash/maphash"
	"math/bits"
	"sort"
)

// pmap is a persistent map from strings to values: setting or deleting a key returns a new map
// that shares every part the change left alone, and leaves the map it came from as it was. It is
// what lets Apply return a new graph without copying the old one: an update costs what it
// changes, not what the graph holds, and the graph before stays readable on another goroutine.
//
// It is a hash array mapped trie: each level takes five bits of the key's hash and holds only
// the slots in use, so a lookup or an update touches one node per level. Values are stored as
// given; a caller never changes a value after storing it, and replaces it instead.
type pmap[V any] struct {
	root *hnode[V]
	n    int
}

const (
	hbits     = 5
	hmask     = 1<<hbits - 1
	hmaxDepth = 64 / hbits // below it, keys whose hashes are equal share a bucket
)

//nolint:gochecknoglobals // one seed for the process: every pmap must hash a key the same way
var hseed = maphash.MakeSeed()

func hashOf(key string) uint64 { return maphash.String(hseed, key) }

// hnode is one level of the trie. bitmap says which of the 32 slots are in use; slots holds them
// in slot order. At hmaxDepth a node holds a bucket of leaves instead.
type hnode[V any] struct {
	bitmap uint32
	slots  []hslot[V]
	bucket []hleaf[V]
}

// hslot is a subtrie or one leaf.
type hslot[V any] struct {
	child *hnode[V]
	leaf  hleaf[V]
}

type hleaf[V any] struct {
	hash uint64
	key  string
	val  V
}

// len is the number of keys.
func (m pmap[V]) len() int { return m.n }

// get returns the value of key.
func (m pmap[V]) get(key string) (V, bool) {
	h := hashOf(key)
	n := m.root
	for depth := 0; n != nil; depth++ {
		if depth == hmaxDepth {
			for _, l := range n.bucket {
				if l.key == key {
					return l.val, true
				}
			}
			break
		}
		bit := uint32(1) << ((h >> (depth * hbits)) & hmask)
		if n.bitmap&bit == 0 {
			break
		}
		s := n.slots[bits.OnesCount32(n.bitmap&(bit-1))]
		if s.child == nil {
			if s.leaf.key == key {
				return s.leaf.val, true
			}
			break
		}
		n = s.child
	}
	var zero V
	return zero, false
}

// at returns the value of key, or the zero value.
func (m pmap[V]) at(key string) V {
	v, _ := m.get(key)
	return v
}

// has reports whether key is set.
func (m pmap[V]) has(key string) bool {
	_, ok := m.get(key)
	return ok
}

// set returns the map with key set to val.
func (m pmap[V]) set(key string, val V) pmap[V] {
	root, added := m.root.with(hleaf[V]{hash: hashOf(key), key: key, val: val}, 0)
	if added {
		m.n++
	}
	m.root = root
	return m
}

// del returns the map without key.
func (m pmap[V]) del(key string) pmap[V] {
	root, removed := m.root.without(hashOf(key), key, 0)
	if !removed {
		return m
	}
	m.root = root
	m.n--
	return m
}

// with returns n with the leaf set, path-copied, and whether the key is new.
func (n *hnode[V]) with(l hleaf[V], depth int) (*hnode[V], bool) {
	if n == nil {
		n = &hnode[V]{}
	}
	if depth == hmaxDepth {
		out := &hnode[V]{bucket: append([]hleaf[V](nil), n.bucket...)}
		for i, old := range out.bucket {
			if old.key == l.key {
				out.bucket[i] = l
				return out, false
			}
		}
		out.bucket = append(out.bucket, l)
		return out, true
	}
	bit := uint32(1) << ((l.hash >> (depth * hbits)) & hmask)
	pos := bits.OnesCount32(n.bitmap & (bit - 1))
	out := &hnode[V]{bitmap: n.bitmap, slots: append([]hslot[V](nil), n.slots...)}
	if n.bitmap&bit == 0 {
		out.bitmap |= bit
		out.slots = append(out.slots, hslot[V]{})
		copy(out.slots[pos+1:], out.slots[pos:])
		out.slots[pos] = hslot[V]{leaf: l}
		return out, true
	}
	s := out.slots[pos]
	switch {
	case s.child != nil:
		child, added := s.child.with(l, depth+1)
		out.slots[pos] = hslot[V]{child: child}
		return out, added
	case s.leaf.key == l.key:
		out.slots[pos] = hslot[V]{leaf: l}
		return out, false
	}
	child, _ := (*hnode[V])(nil).with(s.leaf, depth+1)
	child, _ = child.with(l, depth+1)
	out.slots[pos] = hslot[V]{child: child}
	return out, true
}

// without returns n without key, path-copied, and whether it was there. A node left empty is
// nil, and a subtrie left holding one leaf is folded into its parent's slot.
func (n *hnode[V]) without(h uint64, key string, depth int) (*hnode[V], bool) {
	if n == nil {
		return nil, false
	}
	if depth == hmaxDepth {
		return n.withoutInBucket(key)
	}
	bit := uint32(1) << ((h >> (depth * hbits)) & hmask)
	if n.bitmap&bit == 0 {
		return n, false
	}
	pos := bits.OnesCount32(n.bitmap & (bit - 1))
	replacement, removed := n.slots[pos].without(h, key, depth)
	if !removed {
		return n, false
	}
	out := &hnode[V]{bitmap: n.bitmap, slots: append([]hslot[V](nil), n.slots...)}
	if replacement != nil {
		out.slots[pos] = *replacement
		return out, true
	}
	out.bitmap &^= bit
	out.slots = append(out.slots[:pos], out.slots[pos+1:]...)
	if out.bitmap == 0 {
		return nil, true
	}
	return out, true
}

// without is what a slot becomes without key: nil when it empties, and whether key was there.
func (s hslot[V]) without(h uint64, key string, depth int) (*hslot[V], bool) {
	if s.child == nil {
		return nil, s.leaf.key == key
	}
	child, removed := s.child.without(h, key, depth+1)
	if !removed || child == nil {
		return nil, removed
	}
	if leaf, single := child.single(); single {
		return &hslot[V]{leaf: leaf}, true
	}
	return &hslot[V]{child: child}, true
}

// withoutInBucket is a bucket without key.
func (n *hnode[V]) withoutInBucket(key string) (*hnode[V], bool) {
	for i, l := range n.bucket {
		if l.key == key {
			rest := append(append([]hleaf[V](nil), n.bucket[:i]...), n.bucket[i+1:]...)
			if len(rest) == 0 {
				return nil, true
			}
			return &hnode[V]{bucket: rest}, true
		}
	}
	return n, false
}

// single reports a node holding exactly one leaf, and the leaf.
func (n *hnode[V]) single() (hleaf[V], bool) {
	if len(n.bucket) == 1 && n.bitmap == 0 {
		return n.bucket[0], true
	}
	if len(n.slots) == 1 && n.slots[0].child == nil {
		return n.slots[0].leaf, true
	}
	return hleaf[V]{}, false
}

// each calls fn for every key, in no particular order.
func (m pmap[V]) each(fn func(key string, val V)) {
	m.root.each(fn)
}

func (n *hnode[V]) each(fn func(string, V)) {
	if n == nil {
		return
	}
	for _, l := range n.bucket {
		fn(l.key, l.val)
	}
	for _, s := range n.slots {
		if s.child != nil {
			s.child.each(fn)
			continue
		}
		fn(s.leaf.key, s.leaf.val)
	}
}

// keys lists every key, sorted.
func (m pmap[V]) keys() []string {
	out := make([]string, 0, m.n)
	m.each(func(k string, _ V) { out = append(out, k) })
	sort.Strings(out)
	return out
}
