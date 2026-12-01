# Idea: a CommitWindow for every commit window

Status: **built.** Agreed and built on 2026-12-01 (#501). The follow-up gave every change to a
record one owner, and bound each record to the `GitTarget` that opened its window. This page keeps
the decisions and why they were made. What a record holds and how it behaves is in the guides:

- [Commit window records](../configuration.md#commit-window-records): the fields, the outcomes,
  retention, and the read rule a team needs.
- [The `CommitWindow` section of the status conditions guide](../spec/status-conditions-guide.md):
  the conditions, and why a record's status may move with the workload.
- [`commit_window_record_writes_total`](../interpreting-metrics.md): the writer's metric.

## The goal

Make commit windows visible. Before records, a window lived only in the branch worker's memory: it
opened on a write, collected, closed for one of a dozen reasons, and became a commit, or nothing.
When a person asked "why did my edit land in that commit, and not with the other one?", there was no
object to look at. A record answers that, **including when the window ended without a commit**: the
case people most need to debug, and the one Git keeps no trace of.

## Where each concept lives

Each concept has one home, and a new field goes where its concept lives:

| Concept | Lives in | Answers |
|---|---|---|
| A write, and the change it belongs to | The API request, with its change key | What changed, and as part of which change |
| How windows usually close and read | `GitTarget.spec.commit`: timers and message templates | The defaults for every window of the target |
| The end of a change | `CommitRequest`: a save | When and how to finish, and the message |
| What the worker did with a window | `CommitWindow`: a record | What it collected, why it closed, what it published |
| What was published | The commit, with its trailers | The permanent account |

A `CommitRequest` is the signal that finishes a change, with a message. Every field it has is
about that end: its timers (how long to keep collecting before finishing), `attach` and
`attachTimeout` (which window to finish, and how long to wait for one), `message`,
`whenNothingToCommit`, `catchUp` (what happens after), and later `changeKey` (which change). The
test for a new field: if it says when, how or what to finish, it belongs on the `CommitRequest`; if
it says what a window collects, it belongs on the write or the `GitTarget`. A `CommitWindow` only
reports.

`attach: Next` fits the same reading. It never opens a window: it finishes the author's open window
now, under its generated message, and registers to finish the next one a write opens.

## Decisions

- **A window stays within one `GitTarget`**, so a `CommitWindow` references one `GitTarget`, and
  never crosses clusters ([why](decision-commit-windows-per-gittarget.md)).
- **`CommitRequest` and `CommitWindow` stay two kinds.** A window collects; a save finishes. Only
  the operator writes a `CommitWindow` ([why, and what was considered](decision-commitrequest-and-commitwindow.md)).
- **No restarts**, as everywhere in commit windows for now
  ([commit-window-use-cases.md](commit-window-use-cases.md)).
- **Every window gets a record, with no switch.** A record is best effort: a window the writer
  gave up before its record was first created, while the API server was away, has none. A save no
  window reached (`CommitEmpty`) gets none, and neither do resyncs, snapshots, reconcile and
  bootstrap commits: they have no window.
- **No count cap for now.** Retention bounds the records.

## What it is not

- **Not a command.** Nobody creates or edits a `CommitWindow`.
- **Not the audit trail.** A record expires; the commit's trailers stay, and stay in the default
  templates.
- **Not persistence.** The operator writes records from memory and never reads one back to
  recover.
- **Not on source clusters.** It lives on the control cluster, beside its `GitTarget`.
- **Not a new way to group writes.** It shows the grouping the worker does.
- **Not on the commit's path.** The branch worker never waits for it.
- **Not a metrics source.** Metrics stay the place for rates and totals.

## Why this shape

- **One object per window, owned by its `GitTarget`.** Deleting the target deletes its windows, and
  the team that owns the target can be given read access in its own namespace.
- **The worker names the window when it opens.** It can then refer to the record, and a
  `CommitRequest` can name it, without waiting for the API server. The name carries the opening
  millisecond and random characters, so it is unique for as long as records are kept, which the
  request's link by name needs. A UUID on the record backs the name up: two windows can draw one
  name, never one ID, so a name another window holds is given up, never written over.
- **The spec is only `gitTargetRef`.** Everything else is the operator's observation, written
  through the status subresource, so no field has two owners.
- **Linked both ways with the `CommitRequest`.** The request says what the person asked for, the
  window what the worker did; each names the other, so either one leads to both answers.

### Conditions

The record changes while the window collects and while its commit waits for the push, and readers
ask progress and completion questions of it (`kubectl wait`, kstatus tools), so it carries the
kstatus trio, monotonic as a `Job`'s, as `CommitRequest` does. `outcome` stays the historical
result, because it names what happened, where the conditions only say whether it succeeded. The
first cut had `outcome` alone; a review of the built PR added the conditions.

## How it is written, and why

The branch worker already decides everything a record shows: a window opens, a write joins, a
request attaches, it closes, its pending write is built or dropped, its commit is pushed or refused.
The record is a projection of those decisions (design statement 1 in
[commit-window-use-cases.md](commit-window-use-cases.md)), handed to a writer without waiting, so a
slow API server never holds a commit back.

- **One owner for every change to a record.** One loop makes every API call: the record writes, and
  the sweep that deletes expired records and marks orphaned ones `Interrupted`, a page at a time
  between write passes. The first build ran the sweep as a second goroutine, and the two paths met at
  eviction, retry backoff and the protection of an outcome; most of that PR's review findings came
  from where they met. With one owner, a record the writer holds can't be swept mid-write, and
  one it no longer holds is never held again.
- **Every write is still conditional on the record's resourceVersion.** One owner inside the
  process isn't the only writer: a person may edit a record, or remove its `delete-after` to keep it,
  and an earlier leader may not have stopped yet.
- **An outcome is final.** A write that finds the record with an outcome already touches nothing:
  its own outcome means an earlier write landed with its answer lost, and another outcome won first.
  Without this, a retry could write an open window's state back over `Interrupted`.
- **`delete-after` is stamped before the outcome.** A failure between the two leaves a record
  without an outcome, which the next write or sweep finishes. So a record with an outcome and no
  `delete-after` is one somebody kept on purpose, never one the operator forgot.
- **A record is bound to the `GitTarget` that opened its window.** The worker reads the target's UID
  with its timers. A record waiting to be created again belongs to the target that opened its
  window, never to a target recreated under the same name since, which would otherwise own a window
  from before it existed. When that read fails, the window carries no UID, and the record goes to
  whichever `GitTarget` holds the name when it is created, as before.
- **Memory grows with windows, never with updates.** The writer holds the latest state per window,
  so a burst of writes is one API write. Past a limit it gives up the oldest windows that ended,
  and counts each, because an unbounded backlog behind a dead API server would cost the operator
  itself.

## Retention

Records are deleted `--commit-window-ttl` after their outcome (48 hours by default, and `0` keeps
them), as finished `CommitRequest`s are after `--commit-request-ttl`, with the same
`configbutler.ai/delete-after` annotation: one mechanism for both, and one way to keep a record.
The two share [`internal/retention`](../../internal/retention/retention.go): reading the annotation,
writing it, and the delete conditional on the version judged. Which objects are done, and when to
look again, stay with each kind's owner. A cleanup loop shared by both kinds would be a second writer
on objects their owners already write.

## Around it

- **Excluded from mirroring**, next to `commitrequests` in
  [`resource_policy.go`](../../internal/watch/resource_policy.go), or a `WatchRule` would mirror
  each record, which commits, which opens a window.
- **No viewer roles shipped.** The project ships none for any kind, so the guide shows the rule a
  team needs.
- **Lists are cut, counts stay exact,** so one huge window can't make its record too large for the
  API server.
- **Audit IDs out of Git** become possible as a side effect, since the record carries the account. A
  `GitTarget` that wants it uses templates without the `Audit-ID-*` lines, as custom templates
  already can.

## Keyed writes and keyed saves

Built. The records were the first step: they give a change that splits into several windows
something to show. A write carries a change key (in `Audit-ID`, as `chg-<key>.<n>`), windows are
keyed by `GitTarget`, author and key, and a `CommitRequest` names the key it finishes in
`spec.changeKey`. Each window of a key is a `CommitWindow` with `status.changeKey` and the label
`configbutler.ai/change-key`, so a frontend watches the windows of its key and ends the change with
a save. Nothing about the record's shape changes beyond that field: it still only reports.

What is built, what that step holds, and what is open is in
[where this stands](commit-window-use-cases.md#where-this-stands). The lifecycle (one change,
several windows, which one a save finishes) is in
[changes, windows and saves](commit-window-use-cases.md#changes-windows-and-saves).
