// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// recordApplyDuration records how long the operation an attempt's report completes took, from its
// request: status.operation's requestedAt to its finishedAt. It is the part of the push hold that
// grows with what the applier has to apply (apply_hold.go). An attempt that asked for no apply records nothing, and
// neither does one that follows an apply somebody else started (followRecorded): it carries no token,
// and its requestedAt is when the applier claim took the applier back.
func recordApplyDuration(state *applierState, attempt *inflightAttempt, outcome ApplyOutcome, now time.Time) {
	if telemetry.ApplyDurationSeconds == nil || !outcome.Operated() || state.operation == nil ||
		state.operationID != attempt.id || state.operation.RequestedAt.IsZero() || state.operation.Token == "" {
		return
	}
	result := "succeeded"
	if outcome == ApplyFailed {
		result = "failed"
	}
	telemetry.ApplyDurationSeconds.Record(context.Background(),
		max(now.Sub(state.operation.RequestedAt.Time), 0).Seconds(), metric.WithAttributes(
			attribute.String("applier_kind", applierKindLabel(state.ref.Kind)),
			attribute.String("claim_namespace", state.ref.ApplierClaim.Namespace),
			attribute.String("claim_name", state.ref.ApplierClaim.Name),
			attribute.String("reason", string(state.operation.Reason)),
			attribute.String("outcome", result),
		))
}

// otherCause is the cause label of a failed apply whose applier has no code for it.
const otherCause = "Other"

// recordApplyFailure counts an apply that ran and failed, once: where the worker takes the end of its attempt.
// An apply somebody else started, which carries no token, is not counted.
func recordApplyFailure(state *applierState, attempt *inflightAttempt, res ApplyResult) {
	if telemetry.ApplyFailuresTotal == nil || res.Outcome != ApplyFailed || state.operation == nil ||
		state.operationID != attempt.id || state.operation.Token == "" {
		return
	}
	cause := res.Cause
	if cause == "" {
		cause = otherCause
	}
	telemetry.ApplyFailuresTotal.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("applier_kind", applierKindLabel(state.ref.Kind)),
		attribute.String("claim_namespace", state.ref.ApplierClaim.Namespace),
		attribute.String("claim_name", state.ref.ApplierClaim.Name),
		attribute.String("reason", string(state.operation.Reason)),
		attribute.String("cause", cause),
	))
}

// applierKindLabel is the applier_kind label of an applier of kind, as apply_requests_total spells it.
func applierKindLabel(kind string) string {
	switch kind {
	case v1alpha3.ApplierKindApplication:
		return "application"
	case v1alpha3.ApplierKindFolderApplier:
		return "folderapplier"
	}
	return "kustomization"
}
