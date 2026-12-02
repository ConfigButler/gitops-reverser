// SPDX-License-Identifier: Apache-2.0

package queue

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// These tests pin what step 0 of docs/design/commit-trailers-and-watched-saves.md builds on: the
// audit ID a client chose for its own request reaches the attribution fact unchanged, and survives
// the fact's trip through the stream (JSON, as Valkey stores it). kube-apiserver takes a client-sent
// Audit-ID header as the event's auditID, so whatever the client sent is what arrives here.

// TestAuthorFactFromEvent_KeepsAClientChosenAuditIDVerbatim feeds a structured, client-chosen ID
// (a change key plus a per-request suffix) and requires it on the fact byte for byte: no
// normalization, no lower-casing, no UUID check. Only the chg-<key>.<n> shape carries a change key.
func TestAuthorFactFromEvent_KeepsAClientChosenAuditIDVerbatim(t *testing.T) {
	for id, key := range map[string]string{
		"0b7c9a2e-5c0f-4c8e-9a51-6d1f3e2b7a10": "",     // the API server's own shape
		"chg-7f3a.2":                           "7f3a", // a change key and a per-request suffix
		"tenant-acme/save-7f3a:3":              "",     // slashes and colons a client may use
	} {
		t.Run(id, func(t *testing.T) {
			event := mutationEvent("update", "uid-7", "101", "bob")
			event.AuditID = k8stypes.UID(id)

			fact, _, ok := AuthorFactFromEvent(t.Context(), event, 0)
			require.True(t, ok)
			require.Equal(t, id, fact.AuditID)

			raw, err := json.Marshal(fact)
			require.NoError(t, err)
			var stored AuthorFact
			require.NoError(t, json.Unmarshal(raw, &stored))
			require.Equal(t, id, stored.AuditID, "the ID survives the stream encoding")
			require.Equal(t, key, git.ChangeKeyFromAuditID(stored.AuditID), "and the change key it carries")
		})
	}
}

// The change.configbutler.ai policy's audit annotations reach the fact, and survive the stream: a
// write's key, its message and kubectl's change-cause (docs/design/change-carriers.md). An event the
// policy annotated nothing on carries none.
func TestAuthorFactFromEvent_CarriesTheChangeAnnotations(t *testing.T) {
	event := mutationEvent("patch", "uid-7", "101", "alice")
	event.Annotations = map[string]string{
		ChangeKeyAuditAnnotation:        "checkout-limits",
		CommitMessageAuditAnnotation:    "scale checkout for the peak",
		ChangeCauseAuditAnnotation:      "kubectl scale deploy/checkout --replicas=6 --record=true",
		"authorization.k8s.io/decision": "allow",
	}
	fact, _, ok := AuthorFactFromEvent(t.Context(), event, 0)
	require.True(t, ok)
	raw, err := json.Marshal(fact)
	require.NoError(t, err)
	var stored AuthorFact
	require.NoError(t, json.Unmarshal(raw, &stored))
	require.Equal(t, "checkout-limits", stored.ChangeKey)
	require.Equal(t, "scale checkout for the peak", stored.CommitMessage)
	require.Equal(t, "kubectl scale deploy/checkout --replicas=6 --record=true", stored.ChangeCause)

	plain, _, ok := AuthorFactFromEvent(t.Context(), mutationEvent("patch", "uid-7", "102", "alice"), 0)
	require.True(t, ok)
	raw, err = json.Marshal(plain)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "change", "a fact without them costs nothing on the wire")
}
