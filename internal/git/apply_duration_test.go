// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// An apply is measured from its request to its end, whatever its result, once. An attempt that asked the
// applier for nothing, or whose apply still runs, measures nothing.
func TestApplyDuration_IsFromTheRequestToTheEndOfTheApply(t *testing.T) {
	const asked = 40 * time.Second
	for outcome, result := range map[ApplyOutcome]string{
		ApplySucceeded: "succeeded", ApplyFailed: "failed",
		ApplyRequested: "", ApplyRunning: "", ApplySettling: "", ApplyUnresolved: "",
		ApplyRequestFailed: "", ApplyRejected: "", ApplyStale: "", ApplyDropped: "",
	} {
		t.Run(string(outcome), func(t *testing.T) {
			reader, err := telemetry.InitTestExporter()
			require.NoError(t, err)
			loop, req := sentAttempt(t)
			state := loop.appliers[applierRef("alpha")]
			state.operation.RequestedAt = metav1.NewTime(time.Now().Add(-asked))

			report(req, outcome)
			loop.serviceAppliers()

			labels := map[string]string{"applier_kind": "kustomization", "claim_namespace": "team-a",
				"claim_name": state.ref.ApplierClaim.Name, "reason": string(req.Reason)}
			if result != "" {
				labels["outcome"] = result
			}
			count, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_apply_duration_seconds", labels)
			sum, _ := telemetry.CollectHistogramSum(reader, "gitopsreverser_apply_duration_seconds", labels)
			if result == "" {
				assert.Zero(t, count)
				return
			}
			assert.Equal(t, uint64(1), count)
			assert.InDelta(t, asked.Seconds(), sum, 5)
		})
	}
}
