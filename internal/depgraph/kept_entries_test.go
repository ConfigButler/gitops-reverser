// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// What is kept does not depend on the order the entries are looked at in, and an entry is only dropped
// for one that is kept.
func TestKeptEntries_AnEntryIsDroppedOnlyForAKeptOne(t *testing.T) {
	for name, tc := range map[string]struct {
		applies map[string][]string
		kept    []string
	}{
		"a chain, top first":           {map[string][]string{"a": {"b"}, "b": {"c"}}, []string{"a", "c"}},
		"a chain, top last":            {map[string][]string{"c": {"b"}, "b": {"a"}}, []string{"a", "c"}},
		"the top applies the whole":    {map[string][]string{"a": {"b", "c"}, "b": {"c"}}, []string{"a"}},
		"two that apply each other":    {map[string][]string{"a": {"b", "c"}, "b": {"a", "c"}}, []string{"a", "b"}},
		"a ring of three":              {map[string][]string{"a": {"b"}, "b": {"c"}, "c": {"a"}}, []string{"a", "c"}},
		"one that applies itself only": {map[string][]string{"a": {"a"}}, []string{"a", "b", "c"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := emptyState()
			b := &builder{s: s}
			var entries []*frag
			for _, e := range []string{"a", "b", "c"} {
				entries = append(entries, &frag{ref: fragEntry + e})
				for _, applied := range tc.applies[e] {
					b.addCover(coverRec{key: b.coverKey(applied), entry: e, chain: e})
				}
			}
			var kept []string
			got := b.keptEntries(entries)
			for _, e := range sortedKeys(got) {
				if got[e] {
					kept = append(kept, e)
				}
			}
			assert.Len(t, got, len(entries), "every entry is decided")
			assert.Equal(t, tc.kept, kept)
		})
	}
}
