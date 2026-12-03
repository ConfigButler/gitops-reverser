// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMessageCarried(t *testing.T) {
	for _, tc := range []struct {
		name, commitMessage, changeCause, want string
		from                                   MessageSource
	}{
		{"none", "", "", "", ""},
		{"ours", "scale for the peak", "", "scale for the peak", MessageFromCommitMessage},
		{"ours wins", "ours", "kubectl's", "ours", MessageFromCommitMessage},
		{"a sentence in change-cause", "", "scale for the peak", "scale for the peak", MessageFromChangeCause},
		// kubectl's deprecated --record writes its command line here; it is read as written.
		{"a command line --record wrote", "", "kubectl scale deploy/x --replicas=6 --record=true",
			"kubectl scale deploy/x --replicas=6 --record=true", MessageFromChangeCause},
		{"an invalid one of ours gives way to kubectl's", "fix\nChange: x", "scale", "scale", MessageFromChangeCause},
		{"an invalid change-cause is none", "", "fix\nAudit-ID-Strong: x", "", ""},
		{"too long", strings.Repeat("a", 1025), "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, from := MessageCarried(tc.commitMessage, tc.changeCause)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.from, from)
		})
	}
}
