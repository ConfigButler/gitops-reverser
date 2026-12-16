// SPDX-License-Identifier: Apache-2.0

package telemetry

import "go.opentelemetry.io/otel/metric"

// ApplyOwnershipConflictsTotal counts objects another applier owns that a branch worker kept out of a
// coordinated folder: a live write not mirrored, or a snapshot object neither upserted
// nor swept (docs/design/applier-echoes.md, F4). Labelled by {gitbranch_*,
// provider_*}. Any non-zero rate is a misconfiguration: another Kustomization or Application applies
// objects into a namespace the folder mirrors, and its log line names both.
//
// Registered in registerCounters (exporter.go) with every other counter.
var ApplyOwnershipConflictsTotal metric.Int64Counter

// StaleSnapshotsTotal counts resync snapshots a branch worker found stale: collected while Git was
// ahead of the cluster, across an apply, or arriving while Git is ahead, so an apply was about to make
// the picture they hold wrong (docs/design/applier-echoes.md, F3). Labelled by {gitbranch_*,
// provider_*, outcome}. outcome is a frozen enum:
//
//	discarded — the snapshot was not decided, and a fresh one of its GitTarget is asked for once Git
//	            is no longer ahead.
//	used      — the GitTarget's snapshots had been held for the limit (five minutes) while an apply
//	            kept failing, so this one was decided anyway. Whatever the unapplied commit changed
//	            in the objects it holds is reverted, as the API-wins rule says. A non-zero rate means
//	            an applier is failing for minutes at a time.
//
// Registered in registerCounters (exporter.go) with every other counter.
var StaleSnapshotsTotal metric.Int64Counter

// EditsPossiblyLostTotal counts the edits an applier wrote over during an apply whose object was edited
// again before a Repair put them back. The second edit carries the whole object, the applier's older value
// included, and is mirrored as it came, so the first edit may be gone from Git and the cluster alike
// (docs/facts/second-edit-before-a-repair.md). Labelled by {gitbranch_*, provider_*}. It counts what can be
// lost, not what was: a second edit that sets the same value again loses nothing, and counts. The worker's
// log line names the object, both authors and both audit IDs.
//
// Registered in registerCounters (exporter.go) with every other counter.
var EditsPossiblyLostTotal metric.Int64Counter
