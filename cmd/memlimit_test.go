// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMemoryLimit_FromTheContainerLimit(t *testing.T) {
	cases := []struct {
		name      string
		env       map[string]string
		wantBytes int64
	}{
		{"90% of the container's limit", map[string]string{memoryLimitEnv: "1073741824"}, 966367641},
		{"GOMEMLIMIT wins", map[string]string{memoryLimitEnv: "1073741824", "GOMEMLIMIT": "500MiB"}, 0},
		{"no container limit known", map[string]string{}, 0},
		{"not a number", map[string]string{memoryLimitEnv: "1Gi"}, 0},
		{"zero", map[string]string{memoryLimitEnv: "0"}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, why := memoryLimit(func(k string) string { return c.env[k] })
			assert.Equal(t, c.wantBytes, got)
			assert.NotEmpty(t, why)
		})
	}
}
