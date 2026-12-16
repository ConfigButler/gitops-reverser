// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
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

// An apply somebody else started, such as an external `flux resume`, is followed with its window open,
// but GitOps Reverser asked for nothing: its requestedAt is when the applier claim took the applier back,
// and it has no reason. It is not measured. One this worker asked for before a restart keeps its token,
// and is.
func TestApplyDuration_OnlyAnApplyGitOpsReverserAskedFor(t *testing.T) {
	for name, token := range map[string]string{"started elsewhere": "", "asked for before a restart": "T1"} {
		t.Run(name, func(t *testing.T) {
			reader, err := telemetry.InitTestExporter()
			require.NoError(t, err)
			recorded := recordedOperation(configv1alpha3.ApplyOperationUnresolved)
			recorded.Token = token
			loop, requester := manualLoop(t, applierTestTarget("alpha", true),
				fluxClaim("alpha", recording(recorded, false)))
			loop.followRecordedOperations()
			followed := requester.taken()
			require.Len(t, followed, 1)

			followed[0].Report(ApplyResult{ID: followed[0].ID, Outcome: ApplySucceeded})
			holdApplies(loop)
			loop.serviceAppliers()

			count, _ := telemetry.CollectHistogramCount(reader, "gitopsreverser_apply_duration_seconds",
				map[string]string{"claim_name": onlyApplier(t, loop).ref.ApplierClaim.Name})
			if token == "" {
				assert.Zero(t, count)
				return
			}
			assert.Equal(t, uint64(1), count)
		})
	}
}

// An apply that ran and failed counts once, by its code, and by "Other" when its applier reports none. One
// that succeeded, or never ran, does not count.
func TestApplyFailures_CountEachFailedApplyOnceByItsCause(t *testing.T) {
	for _, tc := range []struct {
		outcome ApplyOutcome
		cause   protocol.Cause
		want    string
	}{
		{ApplyFailed, protocol.CausePruneFailed, "PruneFailed"},
		{ApplyFailed, "", "Other"},
		{ApplySucceeded, "", ""},
		{ApplyRequestFailed, "", ""},
	} {
		t.Run(string(tc.outcome)+"/"+string(tc.cause), func(t *testing.T) {
			reader, err := telemetry.InitTestExporter()
			require.NoError(t, err)
			loop, req := sentAttempt(t)
			res := ApplyResult{ID: req.ID, Outcome: tc.outcome, Cause: string(tc.cause)}
			req.Report(res)
			req.Report(res)
			loop.serviceAppliers()

			state := loop.appliers[applierRef("alpha")]
			labels := map[string]string{"applier_kind": "kustomization", "claim_namespace": "team-a",
				"claim_name": state.ref.ApplierClaim.Name, "reason": string(req.Reason)}
			want := int64(0)
			if tc.want != "" {
				labels["cause"], want = tc.want, 1
			}
			count, _ := telemetry.CollectInt64Sum(reader, "gitopsreverser_apply_failures_total", labels)
			assert.Equal(t, want, count)
		})
	}
}
