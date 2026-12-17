// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// The answer is one flat object: yes or no, and what was written.
func TestRun_IsOneFlatAnswer(t *testing.T) {
	raw, err := json.Marshal(Run{
		Operation: Operation{ID: "run-1", Commit: "c0ffee1", Phase: PhaseSucceeded},
		Written: []Write{{Object: ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "web"},
			UID: "u1", Version: "48230"}},
		Deleted: []string{"u2"},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"run-1","commit":"c0ffee1","phase":"Succeeded",`+
		`"written": [{"object": {"apiVersion": "v1", "kind": "ConfigMap", "namespace": "shop", "name": "web"}, "uid": "u1","version":"48230"}],"deleted":["u2"]}`, string(raw))
}

func TestApplierURL_KeepsTheNameOneSegment(t *testing.T) {
	require.Equal(t, "https://host/appliers/team-a/a%2Fb", ApplierURL("https://host/", "team-a", "a/b"))
}
