// SPDX-License-Identifier: Apache-2.0

package manifestedit

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDocumentObject_ReadsValuesAsTheToolsThatApplyTheFileDo(t *testing.T) {
	object, ok := DocumentObject([]byte("a: b\n---\n"+
		"date: 2026-01-01\nyes: yes\noff: Off\nquoted: \"yes\"\ntagged: !!str no\nnumber: 8080\nfraction: 1.5\n"+
		"8080: port\nnothing:\nlist: [on, 1]\n"), 1)
	require.True(t, ok)
	assert.Equal(t, map[string]any{
		"date": "2026-01-01", "yes": true, "off": false, "quoted": "yes", "tagged": "no", "number": int64(8080),
		"fraction": 1.5, "8080": "port", "nothing": nil, "list": []any{true, int64(1)},
	}, object)
}

func TestDocumentObject_ResolvesAliasesAndMergeKeys(t *testing.T) {
	object, ok := DocumentObject([]byte("base: &b {x: 1}\nuse:\n  <<: *b\n  y: 2\n"), 0)
	require.True(t, ok)
	assert.Equal(t, map[string]any{"x": int64(1), "y": int64(2)}, object["use"])
}

func TestDocumentObject_IsNoneForWhatHoldsNoObject(t *testing.T) {
	for name, content := range map[string]string{
		"a list": "- a\n", "text": "just text\n", "nothing": "# a comment\n", "no YAML": "a: [\n",
	} {
		_, ok := DocumentObject([]byte(content), 0)
		assert.False(t, ok, name)
	}
	_, ok := DocumentObject([]byte("a: b\n"), 3)
	assert.False(t, ok, "no such document")
}
