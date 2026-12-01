// SPDX-License-Identifier: Apache-2.0

package telemetry

import "go.opentelemetry.io/otel/metric"

// How long a change takes to reach Git: a save end to end and by stage, the save barrier and its
// lists, and an edit's way from the API server to a pushed commit. docs/interpreting-metrics.md
// ("How long until a change is in Git?") reads them together.
//
// Each is registered in registerHistograms (exporter.go), with its buckets there.

// CommitRequestBarrierDurationSeconds records how long a save's barrier held the request before its
// claim: its lists and its wait for every watch stream of its GitTarget to hand the branch worker the
// writes accepted before the save (docs/design/save-barrier.md). Labelled by {outcome}, a frozen enum:
//
//	waited          — every stream answered; the request was claimed after the writes before it.
//	timed_out       — the 10-second limit ended it, in its lists or its wait; the request attached
//	                  without the barrier, and its Ready message says so.
//	not_established — a list failed, or a resourceVersion was not a number; the request attached
//	                  without the barrier, and its Ready message says so.
//
// One observation per barrier taken: a claim that is retried takes the barrier again. A request
// with no barrier configured, or whose step was canceled, records nothing.
var CommitRequestBarrierDurationSeconds metric.Float64Histogram

// BarrierListDurationSeconds records how long one stream's list took for a barrier, labelled by
// {barrier, list}. barrier is `save` or `apply`; list is a frozen enum of how the list was served:
//
//	none         — no list: the stream had already handled a version past the save (a save only).
//	               Observed as zero, so the shortcut's share is a ratio of counts.
//	at_save      — metadata only, as the collection stood at the save's resourceVersion.
//	now          — metadata only, as the collection is now: every apply barrier, and a save whose
//	               collection refused the list at its resourceVersion.
//	at_save_full — in full at the save's resourceVersion: the collection refused metadata-only lists.
//	now_full     — in full, as the collection is now.
//
// The duration is every attempt the list took, the refused ones included: a fallback's cost is in the
// list that served it. A list that failed outright records nothing here; its save's barrier is
// not_established.
var BarrierListDurationSeconds metric.Float64Histogram

// CommitRequestDurationSeconds records a CommitRequest from when this process first saw it to the
// terminal outcome the controller decided for it: for a committed save, after its commit reached the
// remote, which is what the client waiting on the request's Ready condition sees. Labelled by
// {outcome}, the frozen enum of commit_requests_total, observed at the same site with the same
// counting semantics. The API server's delivery of the request to the watch comes before it, and is
// not in it. A restart forgets when a request was first seen: one served across a restart is
// measured from the restart.
var CommitRequestDurationSeconds metric.Float64Histogram

// CommitRequestStageDurationSeconds splits a committed save's commit_request_duration_seconds into
// its stages, labelled by {stage}, a frozen enum, in order:
//
//	claim   — first seen until the attach was sent: the wait for the request's own audit fact, the
//	          save barrier, and the claim's status write.
//	attach  — the attach sent until the request was attached to a window: the worker's queue, and the
//	          wait for a window under attachTimeout.
//	window  — attached until its window closed, on the request's own timers or another write.
//	publish — the window closed until its commit reached the remote: the commit, the push cooldown,
//	          and the push with its retries.
//	report  — reached the remote until the controller decided the outcome: the controller's poll.
//
// The five stages of one save add up to its commit_request_duration_seconds. Only committed saves
// are split; a stage this process did not see whole (across a restart) splits nothing.
var CommitRequestStageDurationSeconds metric.Float64Histogram

// GitWriteToPushSeconds records, for each object a pushed commit changed, how long its change took to
// reach the remote: from its start to the push that put the commit there. Labelled by
// {gittarget_namespace, gittarget_name, start}. start is a frozen enum naming what it is measured
// from:
//
//	accepted — the API server's own time for the request that made the change: the stage timestamp of
//	           the audit event a strong attribution match linked to it. Watch and audit delivery are
//	           inside. It is the API server's clock against this process's, so a skew between them
//	           shifts it; a negative value is recorded as zero.
//	watched  — when the watch stream took the event: no strong match carried a time, which is every
//	           change with author attribution off. Watch delivery, and the wait behind an earlier event
//	           of the same stream, are not inside.
//
// An object changed several times in one window is measured from its first change there. Snapshots
// and resyncs carry no change of their own and record nothing, and neither does an object whose
// commit left it unchanged.
var GitWriteToPushSeconds metric.Float64Histogram
