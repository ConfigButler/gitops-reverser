// SPDX-License-Identifier: Apache-2.0

package telemetry

import "go.opentelemetry.io/otel/metric"

// ApplyDurationSeconds records how long each apply GitOps Reverser asked for took, from the request
// until its operation was seen to complete: status.operation's requestedAt to finishedAt. Labelled by
// {applier_kind, claim_namespace, claim_name, reason, outcome}. applier_kind and reason are those of
// ApplyRequestsTotal; outcome is "succeeded" or "failed".
//
// It is how long people's edits are exposed: one made meanwhile to what the applier applies is reverted
// on the cluster until a Repair, which is an apply as well. It holds the applier's fetch of the commit,
// its check of every object and its health checks, so it grows with the folder, and with a limit on the
// applier's requests (docs/bi-directional-flux.md, "How long an apply takes").
//
// Progress is read every two seconds, so a short apply reads up to two seconds long. An operation
// still out is not in it: apply_operations_unresolved counts one that is overdue.
//
// Registered in registerHistograms (exporter.go), with its buckets there.
var ApplyDurationSeconds metric.Float64Histogram
