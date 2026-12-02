// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// kubectl's --record writes the program's base name, the arguments, then every flag given as
// " --name=value", --record among them (parseCommandArguments in cli-runtime v0.36.4). These are
// the values kubectl v1.37.2 writes for the e2e suite's commands.
func TestIsRecordedCommand(t *testing.T) {
	for _, recorded := range []string{
		"kubectl set image deploy/checkout app=shop:1.4.2 --record=true",
		"kubectl scale deploy/checkout --as=alice --as-group=system:masters --namespace=shop --record=true --replicas=6",
		"oc patch deploy/x --patch={} --record=true",
		"kubectl-1.37 apply --filename=x.yaml --record=1",
	} {
		assert.True(t, IsRecordedCommand(recorded), recorded)
	}
	for _, sentence := range []string{
		"scale checkout for the peak (INC-4211)",
		"kubectl scale deploy/checkout --replicas=6",
		"--record=true",
		"see --record in the docs",
	} {
		assert.False(t, IsRecordedCommand(sentence), sentence)
	}
}

func TestMessageCarried(t *testing.T) {
	for _, tc := range []struct {
		name, commitMessage, changeCause, want string
		from                                   MessageSource
	}{
		{"none", "", "", "", ""},
		{"ours", "scale for the peak", "", "scale for the peak", MessageFromCommitMessage},
		{"ours wins", "ours", "kubectl's", "ours", MessageFromCommitMessage},
		{"a sentence in change-cause", "", "scale for the peak", "scale for the peak", MessageFromChangeCause},
		{"a recorded command", "", "kubectl scale deploy/x --record=true", "kubectl scale deploy/x --record=true",
			MessageFromRecordedCommand},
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

// A message's key is a change key, the same for the same sentence, and another for another.
func TestChangeKeyFromMessage(t *testing.T) {
	key := ChangeKeyFromMessage("scale for the peak")
	assert.True(t, ValidChangeKey(key), key)
	assert.Len(t, key, len("msg-")+16)
	assert.Equal(t, key, ChangeKeyFromMessage("scale for the peak"))
	assert.NotEqual(t, key, ChangeKeyFromMessage("scale for the peak."))
}

func TestFrameMessage(t *testing.T) {
	assert.Equal(t, "chore: kubectl scale deploy/x --record=true",
		frameMessage("kubectl scale deploy/x --record=true", MessageFromRecordedCommand))
	assert.Equal(t, "scale for the peak", frameMessage("scale for the peak", MessageFromChangeCause))
	assert.Equal(t, "scale for the peak", frameMessage("scale for the peak", ""))
}
