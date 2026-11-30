# Design: commit trailers, and saves ordered after their writes

Status: **built** (#498). Steps 0 and 1 of
[commit-window-use-cases.md](../future/commit-window-use-cases.md), which holds the assumptions (A1
no restarts, A2 input order), the three design statements, and the saving direction this page
makes concrete. Step 0 as built is [commit-account.md](commit-account.md), which replaced the
first version described below; step 1 is built as described here, best effort as that page says.
[What was proven first](#what-was-proven-first) lists the tests written against the code before
either step, and each step lists the tests that came with it.

## Why these two first

The saving design rests on two things the worker does not have yet:

- **An account.** Nothing in a commit says which writes it holds. Without that, no one can check
  whether a save held what its client sent, so no later step can be judged. Step 0 adds it, as
  commit trailers, and is the instrument for everything after it.
- **Order.** A save that reaches the branch queue after its writes ends its change exactly (A2).
  A save took a path of its own and was not ordered with the writes. Step 1 holds it until the
  writes before it are queued.

Neither changes how windows are keyed, how footprints are proven, or what a commit contains. The
change key, G1 (proof per document) and dropping `other_target` come after, and are out of scope
here.

## What was proven first

These tests were written against the code before either step. Each pins a fact the steps build on,
or a failure they address.

| Test | What it proves |
| --- | --- |
| `TestAuthorFactFromEvent_KeepsAClientChosenAuditIDVerbatim` (`internal/queue`) | A client-chosen audit ID (`chg-7f3a.2`, `tenant-acme/save-7f3a:3`) reaches the attribution fact byte for byte, and survives the stream's JSON encoding |
| `TestAuthorResolver_TheMatchedFactCarriesTheClientsAuditID` (`internal/watch`) | The join matches the fact of the write at the event's own version, and that fact holds the client's audit ID. Before step 0 `ResolveAuthor` handed on only the author, so the ID stopped there |
| `TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery` (`internal/watch`) | A write still waiting for its audit fact does not hold back a `CommitRequest` whose fact is already there: the save is attributed first. Still true; step 1's barrier is what keeps the save from attaching first |
| `TestSaveOrder_ASaveAfterItsWritesEndsTheChange` (`internal/git`) | Write, write, save (`maxDuration: "0s"`), write: the save's commit holds the two writes before it, and the write after it opens a window of its own |
| `TestSaveOrder_AWriteQueuedAfterItsSaveMissesIt` (`internal/git`) | The same save with one write queued after it, though written before: the save's commit misses it, and it commits alone with the generated message. Only the order differs |
| `TestSaveOrder_AnotherAuthorsWriteBeforeTheSaveStaysOut` (`internal/git`) | Another author's write queued before the save stays in their own window; the save holds only its author's writes |

Together: the client's audit ID was already in hand at the join (step 0 only had to carry it), and
once a save is in order with its writes, the worker already gives it the right membership (step 1
only had to deliver the order).

## Step 0: the audit ID on every event, and commit trailers

> A design review of this step found that it overstates the evidence: weak attribution matches read
> like exact ones, a save's message can carry invented trailers, and an absent ID was called proof.
> [commit-account.md](commit-account.md) replaced it, with one record per observed request, before
> #498 shipped. This section is kept as the first version's record; the keys and fields it names
> are not the built ones.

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

### Tests that came with it

- `ResolveAuthor` hands on the matched fact's audit ID, and none for an unresolved outcome
  (`internal/watch/author_resolver_audit_id_test.go`); a routed event carries it
  (`TestDesiredStateChangeFilter_AReplayedStatusUpdateStaysOutOfAnotherAuthorsWindow`).
- `internal/git/commit_trailers_test.go`: the block's order and its one line per ID, the cap and
  the omitted count, an ID with a line break left out, the message kept byte for byte, a coalesced
  write keeping the IDs it replaced, a save's commit naming its writes and itself, the default
  `liveTemplate`, a custom template with and without `.Trailers`, the unframed save, and the
  fallback.
- Every empty commit for a save carries the `Commit-Request` line alone
  (`requirePushedEmptyCommit`).
- The reference model gives each write an audit ID and checks every commit's trailers against the
  writes its window collected, coalescing included.
- e2e (`commit_request_e2e_test.go`): git itself parses the save commit's trailers, the
  `Commit-Request` line names the request by namespace, name and UID, and the attributed write has
  an `Audit-ID` line.

## Step 1: a save waits for the writes before it

### Before

A `CommitRequest` reached the worker on a path of its own (`internal/controller/commitrequest_core.go`):

1. The control-cluster reconciler, or the `CommitRequestServer`'s watch of a source cluster, hands
   it to `commitRequestCore`.
2. `creator` waits for its audit fact, within the same grace as a write's.
3. The owner claims it by writing its first status, then attaches it to the branch worker's FIFO.

The writes take another path: one stream per watched type, each waiting for its own events' audit
facts, then the event router into the same FIFO. Nothing ordered the two
(`TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery`), so a save whose fact arrived first could attach
before a write made before it, and miss it (`TestSaveOrder_AWriteQueuedAfterItsSaveMissesIt`).

### The barrier

Before the claim, the request waits until every running watch stream of its `GitTarget` has handled
every write the API server accepted before the request (`commitRequestCore.awaitEarlierWrites`,
`watch.Manager.SaveBarrier`). It reuses the machinery of the apply barrier
(`internal/watch/apply_barrier.go`): a stream records how far it has got after it routed an event,
so once it answers, every write it handled is on the worker's queue ahead of anything sent after.

- **The mark.** Per stream, the request's own `resourceVersion`, or the newest write its collection
  holds when that is older. A quiet collection whose last write came before the save has nothing
  more to deliver and answers at once, instead of holding the save until a bookmark.
- **The audit wait is inside it.** A stream blocked waiting for an event's audit fact has not handled
  that event, so it holds the save. That is the overtaking the test above shows, closed.
- **Bounded.** A stream that stopped never answers. The barrier's list calls and its wait run under
  one `saveBarrierLimit` (10 seconds); past it the request attaches as it did before, and its
  `Ready` message says it timed out. A source whose `resourceVersion`s are not numbers fails the
  barrier, and the request attaches without it, saying so on `Ready`.
- **One API server.** The barrier compares a request's `resourceVersion` with its writes'. That is
  sound only on one API server, and every request that is served is on its writes' one: the
  control-cluster path owns a request only for an in-cluster `KubeProvider`, and a source-cluster
  path only for its own (`commitRequestCore.owns`). A control-cluster request for a remote source
  cluster is refused only when that `KubeProvider` serves no `CommitRequest`s, with "create the
  CommitRequest there"; otherwise the control path leaves it to that provider's own path, which
  serves the requests on its own cluster.

### What it does not cover

- **Deletions.** A deletion made just before the save is in no list, so no mark waits for it. The
  apply barrier has the same limit. A client team hits this: their editor stages deletes, so with
  write-then-save a staged delete can reach the worker after the save and commit alone under the
  generated message. Until the proposal below is built, a save that includes a delete files first
  (`attach: Next`). A change key does not help: a keyed write that arrives after its change closed
  opens a window of its own.
- **The assumption itself.** Kubernetes leaves `resourceVersion`s opaque; comparing them as numbers
  is what every etcd-backed API server allows in practice, not a promise. That is A2's own status:
  likely enough to build on, with timers as the bound.

The barrier replaces the plan this page first proposed: routing a `CommitRequest` through the
writes' watch handling and attaching before the claim. That plan would have shortened the save's
path, which is the direction that makes overtaking more likely, and it still left two streams
unordered. The barrier orders them, keeps the existing claim and ownership rules, and reuses
machinery that is already proven for applies.

### Proposal: a deletion just before the save

Not built; a follow-up to #498.

**What is recorded.** The mutation lab corpus (`test/mutationlab/corpus`, k3s v1.36 and v1.37.1)
measured what a delete leaves behind:

| Observation | Recorded in |
| --- | --- |
| A delete gets its own resourceVersion, newer than the object's last one: the watch `DELETED` event carries it | `configmap/deletion-intent-actor/watch.deleted.yaml`, `pod/graceful-delete`, `configmap/finalizer-delete` (`<rv-3>` after `<rv-2>`) |
| A `deletecollection` of three objects gives three `DELETED` events, each with a new resourceVersion (`<rv-4>` to `<rv-6>`), after the items' `<rv-1>` to `<rv-3>` | `configmap/deletecollection/watch.deleted.cm-*.yaml` |
| A delete held by a finalizer first stamps a new resourceVersion on the object, which a list still shows, then gets a newer one when it goes | `deletion_intent_actor_test.go`, `docs/spec/attribution.md` |
| The audit event of a plain delete carries no resourceVersion: a `Status` with the UID | `configmap/owner-ref-cascade/audit.delete.cm-parent.yaml` |
| A `deletecollection` response's list resourceVersion varies between runs on 1.37.1 | `test/mutationlab/corpus/CLUSTER.md` |

So a delete does move the type forward, and the stream handles it as an event of its own. What the
barrier lacks is a way to know there is one to wait for. Not recorded, and not needed below: whether
a list's own `metadata.resourceVersion` moves on a delete, and how often a quiet watch gets a
bookmark.

**The idea: the list shows what exists; the stream knows what it holds.** A stream already keeps,
per object UID, what the worker accepted (`desiredStateChangeFilter`), and drops a UID once the
worker accepted its removal. The barrier's list is taken after the save was created. So a UID the
stream holds that the list does not show was deleted, before the save or just after it, and its
removal has not reached the worker yet. The barrier waits for exactly those:

1. `collectionMark` returns the UIDs the list shows, beside the newest resourceVersion.
2. When the barrier registers on a stream, the stream compares them with the UIDs it holds. The
   pending removals are the held UIDs the list lacks.
3. The stream answers once its progress reached the mark, as today, **and** it has accepted the
   removal of every pending UID, or adopted a snapshot that no longer holds it (a relist after a
   gap).

**Why the measured shapes make it sound.**

- A plain delete and every object of a `deletecollection` get their own `DELETED` event. The stream
  handles each, and the UID leaves its set. No audit fact is needed, so it works with attribution
  off, where the facts of a plain delete would not help anyway: they carry no resourceVersion.
- A delete held by a finalizer is already covered: its deletion stamp is a new version the list
  shows, so the mark waits for it, and the reverser treats it as the removal.
- A recreate under the same name has a new UID. The list shows the new one and the stream holds the
  old one, so the barrier waits for the old one's removal, which comes first.

**What it changes.**

- The stream keeps its held UIDs where the barrier can read them: the filter's map is the stream
  goroutine's alone, and an object whose content cannot be hashed has no entry in it. A held-UID
  set beside the filter, under the progress lock, written where the filter accepts and adopts,
  covers both.
- The list call already returns every item; keeping their UIDs costs one set per stream for the
  barrier's life.

**Its limits, and what keeps them bounded.**

- A deletion made just after the save, but before the list, is waited for too. That is the
  direction the barrier already allows (a save can hold a later write): the deletion then reaches
  the worker before the save, and joins its window when it is the save author's.
- A removal still waiting for its audit fact holds the barrier, as a write does today. The 10-second
  limit bounds it, and a timeout says so on `Ready`.
- An object the stream holds but its list no longer selects (a label change took it out of the
  `WatchRule`) is a removal the stream handles too, so it is waited for, correctly.

**Tests.** A fake stream that holds a UID the list lacks answers only once that removal is accepted,
and at once when the list holds every UID; a relist that drops the UID answers it; a recreate under
the same name waits for the old UID. In the e2e: delete an object, save at once with `attach:
CurrentOrNext` and `maxDuration: "0s"`, and expect the deletion in the save's commit, which today
fails some of the time.

### Tests that came with it

- `internal/watch/save_barrier_test.go`: a stream answers once it passed the save, and not for a
  write after it; a quiet collection does not hold the save; a non-numeric `resourceVersion` fails.
- `internal/controller/commitrequest_barrier_test.go`: the claim and the attach wait for every
  stream, for the request's own `GitTarget` and `resourceVersion`; a failed barrier holds nothing;
  an unanswered one is passed at its limit; a slow list is bounded by the same limit; a barrier that
  timed out or could not be established says so on `Ready`, through to a committed request.
- The `TestSaveOrder_` tests pin what the order then gives: the save holds the writes queued before
  it.

## Open questions

1. Should the default `liveTemplate` keep the resource list in the body now that the trailers list
   the writes, or is one of the two enough?
2. ~~Should a save that passed its barrier only at the limit say so on its `Ready` message?~~ Yes:
   decided in [commit-account.md](commit-account.md#ordering-the-barrier-is-best-effort), and built.
