# Idea: a CommitWindow for every commit window

Status: **built.** The shape was agreed on 2026-12-01 and built the same day. A review of the
built PR changed one choice: the record carries the kstatus conditions beside `outcome`
([conditions](#conditions)). The user-facing description is
[commit window records](../configuration.md#commit-window-records).

## The goal

Make commit windows visible. Today a window lives only in the branch worker's memory: it opens on
a write, collects, closes for one of a dozen reasons, and becomes a commit, or nothing. When a
person asks "why did my edit land in that commit, and not with the other one?", there is no object
to look at.

A `CommitWindow` is that object. The operator creates one for every window it opens, keeps it
current while the window collects, and records how it ended, **including when it ended without a
commit**: the case people most need to debug, and the one Git keeps no trace of.

## Where each concept lives

Each concept has one home, and a new field goes where its concept lives:

| Concept | Lives in | Answers |
|---|---|---|
| A write, and the change it belongs to | The API request, with its change key (later) | What changed, and as part of which change |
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
- **Choices of 2026-12-01:** every window gets a record, with no switch; a save no window reached
  (`CommitEmpty`) gets none; records are deleted 48 hours after their outcome; no count cap for now;
  the writer keeps at most 1,000 unwritten windows. First decided without conditions; after review,
  `Ready`, `Reconciling` and `Stalled` beside `outcome` ([conditions](#conditions)).

## What it is not

- **Not a record per commit.** Commits without a window get none: resyncs, snapshots, reconcile
  and bootstrap commits, and the empty commit of a save no window reached.
- **Not a command.** Nobody creates or edits a `CommitWindow`; users get read access only.
- **Not across `GitTarget`s.** One window, one `GitTarget`, one cluster.
- **Not the audit trail.** A `CommitWindow` expires; the commit's trailers stay, and stay in the
  default templates.
- **Not persistence.** The operator writes `CommitWindow`s from memory and never reads one back.
- **Not on source clusters.** It lives on the control cluster, beside its `GitTarget`.
- **Not a new way to group writes.** It shows the grouping the worker does.
- **Not synchronous.** The branch worker never waits for it, and a failed record write never holds
  a commit.
- **Not complete for huge windows.** Counts are exact; lists are cut to fit the API server's object
  size limit, and say so.
- **Not mirrored to Git, and not a metrics source.**

## The shape

### One object per window

- A `CommitWindow` lives in its `GitTarget`'s namespace, owned by the `GitTarget`: deleting the
  target deletes its windows, and the team that owns the target can read them.
- The worker names it when the window opens, `<gittarget>-<opening time in base-36 milliseconds><5
  random characters>`, so it can refer to it without waiting for the API server. Two windows share a
  name only when they opened on one `GitTarget` in the same millisecond and drew the same characters,
  so a name is unique for as long as records are kept, which a `CommitRequest`'s link by name needs.
  As a backstop the window also draws a UUID, written on the record as the
  `configbutler.ai/commit-window-id` annotation when it is created: the writer writes a record only
  when it carries its window's ID, so a name another window holds is given up, never written over.
- `spec.gitTargetRef` is the whole spec, immutable. Everything else is status, written only by the
  operator through the status subresource. `observedGeneration` is set for the kstatus readers; the
  spec never changes, so it stays 1.

### The link with `CommitRequest`

- `CommitRequest.status.commitWindow` names the window the request attached to (name and
  namespace, on the control cluster; a request on a source cluster carries it too).
- `CommitWindow.status.commitRequest` names the request (namespace, name, UID; the cluster is the
  `GitTarget`'s). A window holds at most one request.

Every request that attached has the reference, whatever happened afterwards: committed,
`AlreadyPresent`, or failed later. A request that never attached has none (`NoOpenWindow`,
`WindowMismatch`, `SaveInProgress`, `AuthorUnresolved`, refusals before the claim); its `Ready`
condition says why.

### What it shows

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: CommitWindow
metadata:
  name: shop-apps-7k2xq
  namespace: shop
  ownerReferences: [{kind: GitTarget, name: shop-apps, ...}]
spec:
  gitTargetRef: {name: shop-apps}
status:
  branch: main
  author:
    username: jane@example.com
    attribution: Resolved
  openedAt: "2026-12-01T10:15:02Z"
  openedBy: {resource: deployments, namespace: shop, name: web, auditID: 0b7c9a2e-...}
  timers:
    idleTimeout: {value: 2s, source: CommitRequest}   # or GitTarget, Default
    maxDuration: {value: 2s, source: CommitRequest}
    closesAt: "2026-12-01T10:15:06Z"
  writeCount: 3
  objectCount: 2
  requestCount: 2
  objects:
    - group: apps
      resource: deployments
      namespace: shop
      name: web
      uid: 1c2d...
      operation: Update
      path: shop/deployments/web.yaml
      retainedVersion: "48211"
      requests:
        - {auditID: 0b7c9a2e-..., match: uid_version, strength: Strong, resourceVersion: "48211"}
    - {group: "", resource: configmaps, namespace: shop, name: web-config, ...}
  truncated: {objects: false, requests: false}
  commitRequest: {namespace: shop, name: save-web, uid: 4f1e...}
  closedAt: "2026-12-01T10:15:04Z"
  closeReason: AttachNext
  outcome: Committed
  message: ""
  commit: 9f3c2d1...
  pushedAt: "2026-12-01T10:15:05Z"
```

| Field | Meaning |
|---|---|
| `author` | Established from the opening write's audit fact, never asserted |
| `timers` | The timers in force, each with its source. An attached `CommitRequest` replaces the whole set; an `idleTimeout` it omits means no idle close. When the idle timeout exceeds the maximum, the maximum fires first: not an error |
| `writeCount` | Watch events the window took, before coalescing |
| `objectCount`, `objects` | Distinct Kubernetes objects. Several can share one Git path, so an object is never identified by its path |
| `requestCount`, `objects[].requests` | Distinct audit IDs, and the requests observed per object, as in the [commit account](../design/commit-account.md) |
| `retainedVersion` | The version the commit holds, told apart from the requests observed |
| `truncated` | Which lists were cut to keep the object under 512 KiB: requests first, then objects. Counts stay exact |
| `closeReason` | The reasons `git_commit_windows_total` counts, in PascalCase: `IdleTimeout`, `MaxDuration`, `AttachNext`, `PathConflict`, `UnprovenFootprint`, `OtherTarget`, `SingleWindow`, `FootprintFallback`, `BufferLimit`, `ResyncBeforeApply`, `ForeignCommit`, `ApplyDue`, `Shutdown` |
| `commit`, `pushedAt` | Set once pushed: before that, a replay can rebuild the commit with another hash, or to nothing |

| `outcome` | Meaning |
|---|---|
| (empty) | Still collecting, or closed and waiting for its commit to be published |
| `Committed` | Its commit reached the remote |
| `NoChange` | Its writes already matched Git: no commit |
| `Dropped` | No commit: its `GitTarget` was gated (render fidelity not established, suspended) or gone, or the pending write could not be built; `message` says which |
| `Refused` | Its commit was built and then refused, for example by a replay onto a moved branch |
| `Interrupted` | The outcome was never recorded: the commit may or may not have been pushed |

### Conditions

The record changes while the window collects and while its commit waits for the push, and
consumers ask progress and completion questions of it, so it carries the kstatus trio, monotonic as
a `Job`'s, as `CommitRequest` does. `outcome` stays the historical result.

| Window | Ready | Reconciling | Stalled | Reason |
|---|---|---|---|---|
| Collecting writes | Unknown | True | False | `CollectingWindow` |
| Closed, waiting for the push | Unknown | True | False | `WaitingForPush` |
| `Committed`, `NoChange` | True | False | False | the outcome |
| `Dropped`, `Refused`, `Interrupted` | False | False | True | the outcome |

`Ready=False` with `Interrupted` means the record cannot show the window succeeded, not that Git
refused the commit. There is one condition per type, never one per outcome, and they are written in
the status writes the record makes anyway.

Printer columns: Author, Outcome, Reason, Writes, Commit, Age. `kubectl get commitwindows -n shop`
reads as the target's recent commit activity, including the windows that changed nothing.

### How it is written

The branch worker already decides everything a `CommitWindow` shows: a window opens, a write joins,
a request attaches, it closes, its pending write is built or dropped, its commit is pushed or
refused. Each decision is handed, without blocking, to a writer off the worker's loop. The record
is a projection of the branch queue's decisions (design statement 1 in
[commit-window-use-cases.md](commit-window-use-cases.md)).

- **Latest state per window.** A burst of writes becomes one API write, at most about once a
  second while the window is open.
- **A terminal state is kept until it is written,** retried with backoff.
- **An outcome is final.** Whichever write finds the record with an outcome already (the create
  that finds it there, the `delete-after` stamp, the status write) touches nothing more: its own
  outcome means an earlier write landed, and another, such as the sweep's `Interrupted`, wins. A
  `delete-after` somebody removed to keep the record stays removed.
- **Memory grows with windows, never with updates.** Over its limit of 1,000 unwritten windows, the
  writer gives up the oldest terminal states first, counts each in a metric, and logs it.
- **Unknown outcomes are said so.** At startup and every minute, a sweep marks each `CommitWindow`
  without an outcome that is not open in memory `Interrupted`: the outcome is unknown, and the
  commit may have reached the remote anyway. The same sweep deletes the expired ones. It can mark
  only a record that exists: a window given up before its record was created has none, so a missing
  record does not prove that no window opened.

### Retention

Deleted 48 hours after their outcome, `Interrupted` included, as finished `CommitRequest`s are: a
`--commit-window-ttl` flag (default `48h`, zero keeps them) and the same
`configbutler.ai/delete-after` annotation. Open windows are never deleted. No count cap for now.

### Around it

- **Mirroring:** `commitwindows` joins `commitrequests` in the default exclusion
  ([`resource_policy.go`](../../internal/watch/resource_policy.go)), or a `WatchRule` would mirror
  each window, which commits, which opens a window.
- **RBAC:** the operator creates, updates and deletes `commitwindows`. The project ships no viewer
  roles, so the docs show the rule a team needs to read its windows.
- **Size:** lists are cut so the serialized object stays under 512 KiB, a third of the API
  server's default request limit.
- **Audit IDs out of Git:** possible as a side effect, since the record carries the account. A
  `GitTarget` that wants it uses templates without the `Audit-ID-*` lines, as custom templates
  already can.

### Write rate and status rules

The status rule in [status-conditions-guide.md](../spec/status-conditions-guide.md) bounds a
configuration object's status by configuration changes, never by workload. A `CommitWindow` is not
a configuration object: like a Kubernetes `Event` or a `Job`, it is one object per occurrence, and
the occurrence is a window. Its cost is still bounded:

- **Per window:** a create, at most one status write a second while it collects, one at its close,
  one at its outcome, and the deletion. A busy controller costs a handful of writes per window.
- **No feedback loop:** nothing in the operator watches `CommitWindow`s; the sweep lists them once a
  minute, and they are excluded from mirroring.
- **Conditions move once each:** collecting, waiting for the push, then the outcome, within the
  writes above. The conditions guide has a section on this kind.
- **Retention survives a partial write:** a window's `delete-after` time is stamped before its
  outcome, so a failure between the two leaves a record without an outcome, which the writer or the
  sweep finishes. A record with an outcome and no `delete-after` was kept on purpose.
- **The sweep reads a page at a time** (100 records), so its memory is bounded by a page, not by
  how many records retention keeps.

## Next: keyed writes and keyed saves

After the records: a write carries a change key (in `Audit-ID`), windows are keyed by `GitTarget`,
author, attribution outcome and key, and a `CommitRequest` names the key it finishes in
`spec.changeKey`. Each window of a key is a `CommitWindow` with `status.changeKey`, so a frontend
watches the windows of its key and ends the change with a save. The lifecycle (one change, several
windows, which one a save finishes) is in
[changes, windows and saves](commit-window-use-cases.md#changes-windows-and-saves).

## API changes

All additive: no manifest changes, and a cluster without the new CRD keeps committing, with no
records.

- **Go type.** `CommitWindow`, the timers under `GitTarget.spec.commit.window`, is renamed
  `CommitWindowTimers`; the name goes to the new kind. The YAML stays as it is.
- **`CommitRequest`.** `status.commitWindow` is new; the schema revision goes to 4, the floor stays
  at 2.
- **New kind** `CommitWindow`.

## To do

1. **Free the name.** Rename the Go type to `CommitWindowTimers` and nothing else: the generated
   CRD must not change beyond descriptions.
2. **Add the kind.** The `commitwindows` CRD with the status subresource and printer columns, the
   worker's decision hand-off and the writer, the sweep (`Interrupted` and expiry), the operator's
   RBAC, the Helm chart, and `--commit-window-ttl` (chart value `commitWindowTTL: 48h`).
3. **Link the request.** `CommitRequest.status.commitWindow`, schema revision 4. A source cluster
   still on revision 3 prunes the field.
4. **Keep it out of the mirror** in `resource_policy.go`.
5. **Document it:** the kind and the read rule in [configuration.md](../configuration.md), the word
   in [definitions.md](../definitions.md), the writer's metric in
   [interpreting-metrics.md](../interpreting-metrics.md), and a "CommitWindow (record)" section in
   [status-conditions-guide.md](../spec/status-conditions-guide.md).

## Tests

- Unit: each worker decision produces the right update through a fake writer; the writer keeps the
  latest state and the terminal one until written; a slow or failing API never blocks the loop; over
  its limit it gives up the oldest terminal states and counts them; the sweep marks `Interrupted`;
  the size guard cuts lists and keeps counts exact.
- The window reference model (`window_model_test.go`): every window ends with exactly one outcome,
  and every attached request and its window name each other.
- e2e: a save and its window name each other, with the commit; a write that already matches Git
  leaves a `NoChange` window; a controller's write leaves a window with no request.

## Open questions

Before keyed saves: settle [changes, windows and saves](commit-window-use-cases.md#changes-windows-and-saves).
