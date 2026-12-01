// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// --commit-window-ttl mirrors --commit-request-ttl: 48h by default, 0 keeps the records, and a negative
// age is refused rather than read as "keep everything".
func TestParseFlags_CommitWindowTTL(t *testing.T) {
	cfg, err := parseArgs(t, "--author-attribution=false")
	require.NoError(t, err)
	require.Equal(t, 48*time.Hour, cfg.commitWindowTTL)

	cfg, err = parseArgs(t, "--author-attribution=false", "--commit-window-ttl=0")
	require.NoError(t, err)
	require.Zero(t, cfg.commitWindowTTL)

	_, err = parseArgs(t, "--author-attribution=false", "--commit-window-ttl=-1s")
	require.ErrorContains(t, err, "commit-window-ttl must be >= 0")
}
