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

// EditsPossiblyLostTotal counts the edits an applier wrote over during an apply whose object was edited again before a
// Repair put them back, and was then written as a whole object: one that is encrypted, or whose version before the edit
// was not known. That object carries the applier's older value, so the first edit may be gone from Git and the cluster
// alike (docs/facts/second-edit-before-a-repair.md). An edit that is written by field leaves the first one in Git, and
// does not count. Labelled by {gitbranch_*, provider_*}. It counts what can be lost, not what was: a second edit that
// sets the same value again loses nothing, and counts. The worker's log line names the object, both authors and both
// audit IDs.
//
// Registered in registerCounters (exporter.go) with every other counter.
var EditsPossiblyLostTotal metric.Int64Counter

// ApplyMergedObjectsTotal counts the merged objects: an edit written beside other values that Git held, so the cluster
// never ran the two together. Labelled by {gitbranch_*, provider_*, outcome}. outcome is a frozen enum:
//
//	written   - the merged object was pushed.
//	applied   - an apply of a commit that held it succeeded: the two fit together.
//	fell_back - the API server refused it, and the worker put it back to the version the cluster runs. What was pushed
//	            to the object is gone from Git; the log line and the commit name the fields.
//
// Registered in registerCounters (exporter.go) with every other counter.
var ApplyMergedObjectsTotal metric.Int64Counter

// ApplyPushDroppedTotal counts what a push did not get because of an edit, in a folder that folder-apply applies: each
// object once for each push. Labelled by {gitbranch_*, provider_*, what}. what is a frozen enum:
//
//	field   - the push and an edit changed the same fields, and the edit stayed.
//	object  - the push changed an object that was deleted in the cluster.
//	refused - the API server refused the push and an edit together, and the push to the object was taken back.
//
// Registered in registerCounters (exporter.go) with every other counter.
var ApplyPushDroppedTotal metric.Int64Counter
