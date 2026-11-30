# Design: commit trailers, and saves watched in order with their writes

Status: **proposal, not built.** Steps 0 and 1 of
[commit-window-use-cases.md](../future/commit-window-use-cases.md), which holds the assumptions (A1
no restarts, A2 input order), the three design statements, and the saving direction this page
makes concrete. The tests listed under [what is proven today](#what-is-proven-today) are built
with this page and pass on the current code.

## Why these two first

The saving design rests on two things the worker does not have yet:

- **An account.** Nothing in a commit says which writes it holds. Without that, no one can check
  whether a save held what its client sent, so no later step can be judged. Step 0 adds it, as
  commit trailers, and is the instrument for everything after it.
- **Order.** A save that reaches the branch queue after its writes ends its change exactly (A2).
  Today a save takes a path of its own and is not ordered with the writes. Step 1 puts it on the
  writes' path.

Neither changes how windows are keyed, how footprints are proven, or what a commit contains. The
change key, G1 (proof per document) and dropping `other_target` come after, and are out of scope
here.

## What is proven today

These tests come with this page. Each pins a fact the steps build on, or a failure they address.

| Test | What it proves |
| --- | --- |
| `TestAuthorFactFromEvent_KeepsAClientChosenAuditIDVerbatim` (`internal/queue`) | A client-chosen audit ID (`chg-7f3a.2`, `tenant-acme/save-7f3a:3`) reaches the attribution fact byte for byte, and survives the stream's JSON encoding |
| `TestAuthorResolver_TheMatchedFactCarriesTheClientsAuditID` (`internal/watch`) | The join matches the fact of the write at the event's own version, and that fact holds the client's audit ID. `ResolveAuthor` hands on only the author, so the ID stops there |
| `TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery` (`internal/watch`) | A write still waiting for its audit fact does not hold back a `CommitRequest` whose fact is already there: the save is attributed first |
| `TestSaveOrder_ASaveAfterItsWritesEndsTheChange` (`internal/git`) | Write, write, save (`maxDuration: "0s"`), write: the save's commit holds the two writes before it, and the write after it opens a window of its own |
| `TestSaveOrder_AWriteQueuedAfterItsSaveMissesIt` (`internal/git`) | The same save with one write queued after it, though written before: the save's commit misses it, and it commits alone with the generated message. Only the order differs |
| `TestSaveOrder_AnotherAuthorsWriteBeforeTheSaveStaysOut` (`internal/git`) | Another author's write queued before the save stays in their own window; the save holds only its author's writes |

Together: the client's audit ID is already in hand at the join (step 0 only has to carry it), and
once a save is in order with its writes, today's worker already gives it the right membership (step
1 only has to deliver the order).

## Step 0: the audit ID on every event, and commit trailers

Decided in [commit-window-use-cases.md](../future/commit-window-use-cases.md#commit-trailers): on
by default. They are template data, not a switch of their own: the default templates end with them,
and a `GitTarget` that writes its own template decides whether and how to include them.

### Carry the audit ID onto the event

`attachAuthor` ([target_watch.go](../../internal/watch/target_watch.go)) asks the resolver for the
author and stamps `event.UserInfo`. The resolver has the matched fact, with its `AuditID`, and
returns only a `git.UserInfo` built from it.

- `ResolveAuthor` also returns the matched fact's audit ID, and `attachAuthor` stamps it on a new
  `Event.AuditID`, next to `ResourceVersion`: provenance, captured at the seam, never content.
- Only a resolved outcome carries one. An unresolved or not-attempted event has none.
- Every tier carries the ID of the fact that named the author: the write at that version (exact),
  the delete that removed the object (a removal's tiers), the `deletecollection` request (the
  collection tiers). Each is the request that caused the event.

### Keep every collected write's audit ID in its window

A window keeps the latest event per object (`openWindow.pathToEvent`); an earlier write of the same
object is replaced. Its content is in the later version, so the client that sent it should find it
in the commit's account. The window keeps, next to each path, the audit IDs of every write it
collected for that path, in arrival order and without repeats. A pending write carries them into
the commit. This is the one place this step departs from gitops-api's ask #46, which lists only the
write whose version the commit holds: listing every collected write answers "did my write land
here?" for each write the client sent.

### The trailers are template data

A commit's message is already the `GitTarget`'s to shape, through `liveTemplate` and
`requestTemplate`. The trailers are part of that message, so they come to the templates as data,
and the templates decide where they go. There is no separate field to turn them on or off.

The template context (`LiveCommitMessageData`, shared by both templates) gains:

| Field | What it holds |
| --- | --- |
| `.Trailers` | The ready-made block in the form `git interpret-trailers` reads: the `Audit-ID` lines, the `Commit-Request` line, and the cap. Empty when there is nothing to say |
| `.CommitRequest` | The namespace, name and UID of the save that gave the message; empty fields when none did |
| `.Resources[].AuditIDs` | Per resource, the audit IDs of the writes the window collected for it, in arrival order |

The block is what most templates want: it keeps the format right (the last paragraph of the
message, one key per line, the cap applied), so a template only says where it goes. The fields are
for a template that wants its own form, such as an audit ID next to each resource in the body.

```text
fix(shop): cart limit

Audit-ID: chg-7f3a.1
Audit-ID: chg-7f3a.2
Commit-Request: team-a/save-7f3a 3c9e2d1a-...
```

- **`Audit-ID`**: one line per collected write with an audit ID, in the order the window collected
  them. A write whose audit fact never matched has no line, and its absence is the evidence. An
  HTTP header cannot hold a line break, so a client-chosen ID cannot forge a line of its own.
- **`Commit-Request`**: the request's namespace, name and UID, when a save gave the message. A name
  can be reused; the UID cannot.
- **A cap** of 100 `Audit-ID` lines, then `Audit-ID-Omitted: <count>`, so an apply of a thousand
  objects does not write a thousand-line message. The cap applies to `.Trailers`; the per-resource
  fields are complete.

### The defaults include them

| Template | Default today | Default with this step |
| --- | --- | --- |
| `liveTemplate` | `chore: sync N resources`, then the resource list | The same, then `{{with .Trailers}}` and the block after a blank line |
| `requestTemplate` | Empty: the save's message, verbatim | `{{.RequestMessage}}{{with .Trailers}}`, then the block after a blank line. The message still reaches the commit byte for byte; only the trailers follow it |
| `reconcileTemplate` | Unchanged | Unchanged: a resync has no audit facts |

What follows from making them template data:

- **A custom template has no trailers until it asks for them.** The
  [commit-window example](../demo/commit-window.md) and
  [framing a save message](../commit-messages.md#framing-a-save-message) add `{{.Trailers}}` to the
  templates they show, so a copied template keeps them.
- **A template that fails to render** falls back as today, to the save's message, and appends the
  default block: the fallback exists so a broken template never costs a save, and it should not cost
  the account either.
- **An empty commit made for a save** (`whenNothingToCommit: CommitEmpty`) renders `requestTemplate`
  with no resources, so its block holds the `Commit-Request` line alone.
- **The reverser relies on none of it.** Nothing it decides reads a trailer back (restart recovery,
  which could, is out of scope under A1). A consumer that relies on them, such as gitops-api,
  relies on the templates of the `GitTargets` it owns.
- **Validation checks the new fields.** The `GitTarget`'s templates are rendered against sample
  windows when it is validated (`Validated=False` with `InvalidConfig` on a failure); the samples
  gain `.Trailers`, `.CommitRequest` and `.Resources[].AuditIDs`, so a template that uses them is
  accepted and a misspelled field is refused.
- **A save's message no longer replaces the template by default.** Today an empty `requestTemplate`
  commits the message verbatim, a row of its own in the precedence table of
  [commit-messages.md](../commit-messages.md). With a default `requestTemplate`, every save is
  framed, and that row and the "replaces the template" paragraph change with it. The rule that a
  `requestTemplate` must render `.RequestMessage` stays, and the default passes it.

The lines are evidence only in a signed commit; the [commit signing](../commit-signing.md) page gets
one sentence saying so.

### Tests with the build

- `attachAuthor` stamps the audit ID for each tier, and none for unresolved and not-attempted.
- A window collects the IDs of coalesced writes of one object, in order and without repeats.
- Rendering: the default templates end with the block; a custom template without `.Trailers`
  has none; `.Resources[].AuditIDs` and `.CommitRequest` in a custom template; the cap and the
  omitted count apply to the block only; an empty commit; no line for a write without an ID;
  nothing for a resync; a failing `requestTemplate` falls back with the default block.
- Validation: a template that uses the new fields is valid, and a misspelled field gives
  `Validated=False`.
- The reference model checks every commit's `Audit-ID` lines against the writes its window
  collected.
- e2e, in the attribution suite: a write sent with an `Audit-ID` header (a client-go transport that
  sets it) lands in a commit whose trailers name that ID.

## Step 1: the `CommitRequest` on the writes' path

### Today

A `CommitRequest` reaches the worker on a path of its own (`internal/controller/commitrequest_core.go`):

1. The control-cluster reconciler, or the `CommitRequestServer`'s watch of a source cluster, hands
   it to `commitRequestCore`.
2. `creator` waits for its audit fact, within the same grace as a write's.
3. The owner **claims** it by writing its first status (the author, `Ready=Unknown`) and only then
   attaches (rule 3 in that file).
4. The finalizer sends `Attach` to the branch worker's FIFO.

The writes take another path: one stream per watched type, the audit wait inline, then the event
router into the same FIFO. Nothing orders the two, and the claim's status write adds an API round
trip in front of the save.

### The change

On a source cluster, and on the control cluster when it is also the source (the in-cluster
`KubeProvider`), a `CommitRequest` is watched and queued like a write:

- **The same path.** Its watch event goes through the same handling as a write: the audit wait
  (`attachAuthor`, a creation query by UID), the producer gate, and the event router, which turns
  it into an `Attach` entry on the branch FIFO. It is not mirrored to Git.
- **The attach before the claim.** The status write no longer stands in front of the attach. The
  worker answers a re-sent attach for a UID it already holds with its first decision
  (`TestAttach_IdempotentReSendKeepsFirstDeadline` pins that today), so the owner's claim can follow
  the attach instead of gating it. The controller keeps ownership, the owner rule (the path the
  `GitTarget`'s `KubeProvider` picks), and every status write; it decides nothing the worker
  decides.
- **Finished requests stay where they are.** A relist serves finished requests from the listed
  object (#490, #495); that is status projection and stays in the controller.

The control-cluster path for a remote source cluster stays as it is, on its timers (decided
2026-11-30): it is on another API server than its writes, so A2 does not hold for it.

A client then writes and saves, in that order, with `maxDuration: "0s"` (or a short
`idleTimeout`): the save ends its window at its place in the queue. The defaults do not change.

### The ordering risk

Within one type a wait keeps order: a stream handles its events one at a time, the audit wait
inline. Across types it does not (`TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery`): a `ConfigMap`
write still waiting for its fact can be overtaken by the `CommitRequest` that follows it, when the
save's fact arrives first. The save then misses that write, as
`TestSaveOrder_AWriteQueuedAfterItsSaveMissesIt` shows, and the trailers show the miss.

A fix exists: hold a save while a write of its author on its branch is still in the audit wait.
It is not part of step 1. Step 0's trailers measure how often the overtaking happens, and the fix
is built only if it matters.

### Tests with the build

- A watch-level test: a `ConfigMap` event and a `CommitRequest` event of one author, through the
  real handling with a fake resolver, reach the FIFO as write, then attach.
- The `TestSaveOrder_` tests through that path instead of calling the loop directly.
- The claim follows the attach: a re-sent attach, a relist, and a second observer each leave one
  decision and one status.
- e2e: a person writes two `ConfigMap`s and then creates a `CommitRequest` with `maxDuration: "0s"`;
  the commit holds both writes, carries the message, and its trailers name both writes and the
  request.

## Open questions

1. Should the default `liveTemplate` keep the resource list in the body now that the trailers list
   the writes, or is one of the two enough?
2. Whether the in-cluster case needs its own watch of `CommitRequest`s, or the watch the
   `CommitRequestServer` keeps for source clusters serves it too.
3. Whether the claim's status write moves after the attach for every path, or only for the watched
   one.
