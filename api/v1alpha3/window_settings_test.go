// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Only spec.commit.window.otherAuthors "Join" shares windows. Every other shape of the commit spec,
// from no window block at all to a block of timers alone, keeps a window per person: "Separate" is
// the default, and omitting the field must never read as anything else.
func TestGitTarget_SharedWindows_OnlyJoinShares(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		spec string
		want bool
	}{
		{name: "no commit spec", spec: `{}`},
		{name: "no window block", spec: `{"commit":{}}`},
		{name: "an empty window block", spec: `{"commit":{"window":{}}}`},
		{name: "timers alone", spec: `{"commit":{"window":{"idleTimeout":"5s","maxDuration":"1m"}}}`},
		{name: "Separate", spec: `{"commit":{"window":{"otherAuthors":"Separate"}}}`},
		{name: "Join", spec: `{"commit":{"window":{"otherAuthors":"Join"}}}`, want: true},
		{
			name: "Join beside timers",
			spec: `{"commit":{"window":{"idleTimeout":"2s","otherAuthors":"Join"}}}`,
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var target GitTarget
			require.NoError(t, strictDecode(tt.spec, &target.Spec))
			assert.Equal(t, tt.want, target.SharedWindows())
		})
	}
	assert.False(t, (*GitTarget)(nil).SharedWindows(), "a nil GitTarget shares nothing")
}

// A save never changes who joins a window, so a CommitRequest's window has no otherAuthors: a client
// that sends one has it refused under strict field validation, never silently kept.
func TestCommitRequestWindow_HasNoOtherAuthors(t *testing.T) {
	t.Parallel()

	err := strictDecode(`{"window":{"otherAuthors":"Join"}}`, &CommitRequestSpec{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "otherAuthors")
}

// strictDecode decodes data into out, refusing any field out does not have, as the API server does
// for a client that asks for strict field validation.
func strictDecode(data string, out any) error {
	decoder := json.NewDecoder(bytes.NewBufferString(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out)
}
