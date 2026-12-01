# Design: commit trailers, and saves ordered after their writes

Status: **built** (#498). Steps 0 and 1 of
[commit-window-use-cases.md](../future/commit-window-use-cases.md), which holds the assumptions (A1
no restarts, A2 input order), the three design statements, and the saving direction this page
makes concrete. Step 0 is built as [commit-account.md](commit-account.md) specifies; step 1 is built
as described here, deletions included, and is best effort.
[What was proven first](#what-was-proven-first) lists the tests written against the code before
either step, and each step lists the tests that came with it.

## Why these two first

The saving design rests on two things the worker does not have yet:

- **An account.** Nothing in a commit said which writes it holds. Without that, no one can check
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
| `TestAuthorResolver_TheMatchedFactCarriesTheClientsAuditID` (`internal/watch`) | The join matches the fact of the write at the event's own version, and that fact holds the client's audit ID. Before step 0 `ResolveAuthor` handed on only the author, so the ID stopped there; it now hands on the whole match |
| `TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery` (`internal/watch`) | A write still waiting for its audit fact does not hold back a `CommitRequest` whose fact is already there: the save is attributed first. Still true; step 1's barrier is what keeps the save from attaching first |
| `TestSaveOrder_ASaveAfterItsWritesEndsTheChange` (`internal/git`) | Write, write, save (`maxDuration: "0s"`), write: the save's commit holds the two writes before it, and the write after it opens a window of its own |
| `TestSaveOrder_AWriteQueuedAfterItsSaveMissesIt` (`internal/git`) | The same save with one write queued after it, though written before: the save's commit misses it, and it commits alone with the generated message. Only the order differs |
| `TestSaveOrder_AnotherAuthorsWriteBeforeTheSaveStaysOut` (`internal/git`) | Another author's write queued before the save stays in their own window; the save holds only its author's writes |

Together: the client's audit ID was already in hand at the join (step 0 only had to carry it), and
once a save is in order with its writes, the worker already gives it the right membership (step 1
only had to deliver the order).

## Step 0: every commit carries its account

Built as [commit-account.md](commit-account.md), which holds the contract, the record and its
fields, and the review findings it answers. A first version, with one bare audit ID per write and a
cap of 100 trailer lines, was replaced before #498 shipped: it wrote weak matches like exact ones,
let a save's message carry invented trailers, and called an absent ID evidence. This section says
what the build does and where; [commit-messages.md](../commit-messages.md#commit-trailers) is the
reference for users.

Decided in [commit-window-use-cases.md](../future/commit-window-use-cases.md#commit-trailers): on
by default. The account is template data, not a switch of its own: the default templates end with
it, and a `GitTarget` that writes its own template decides whether and how to include it.

### A record on every event

`attachAuthor` ([target_watch.go](../../internal/watch/target_watch.go)) asks the resolver for the
author. `ResolveAuthor` hands on the match with it (`queue.AuthorResolution`: the tier and the
matched fact), and `attachAuthor` stamps one record on the event (`Event.Requests`,
[observed_request.go](../../internal/git/observed_request.go)): the audit ID, the tier, the verb and
stage timestamp from the fact, and the version's UID, `resourceVersion` and source `KubeProvider`.
Nothing matched gives an `absent` record; attribution off gives a `not_attempted` one. Like
`ResourceVersion`, it is provenance and never reaches a manifest.

A record links a request to a version; it does not claim the request made it. A no-op `PATCH` that
returned an existing version links to it as strongly as the write that made it.

### Records in the window

A window keeps the latest event per object (`openWindow.pathToEvent`). When a later event replaces
an earlier one, it takes over the earlier records, no longer retained, before its own. A record is
identified by UID, version and audit ID, so a repeated observation is one record. Both requests
were linked to an object the commit writes, so the client that sent either finds it in the account.

Records are charged to the window's retained-byte budget as they are kept, a client-supplied ID at
its full length, and released with their event. That budget is what bounds the trailer block: it
has no cap of its own.

When the commit is made, records of an object it does not write are dropped, with a debug log
naming the audit ID. A save keeps every object it captured, so the records of an object its window
left unchanged stay, none retained; the empty commit of `whenNothingToCommit: CommitEmpty` carries
its window's records that way.

### The trailers are template data

The template context (`LiveCommitMessageData`, shared by `liveTemplate` and `requestTemplate`)
has:

| Field | What it holds |
| --- | --- |
| `.Trailers` | The ready-made block, empty when there is nothing to say |
| `.Requests` | Every record of the commit, each with its `.Resource` |
| `.Resources[].Requests` | Per resource, its records in arrival order |
| `.Account` | Record counts (`.Observed`, `.Strong`, `.Weak`, `.Unattributed`) and `.AllObservedStrong` |
| `.CommitRequest` | The namespace, name and UID of the save attached to the commit, with a message or not; empty fields when none is |

`.Requests`, `.Account` and `.Trailers` are computed from the records each time, so a template's own
rendering and the block cannot disagree.

```text
fix(shop): cart limit

Audit-ID-Strong: chg-7f3a.1 (uid_version)
Audit-ID-Strong: chg-7f3a.2 (delete_uid)
Audit-ID-Weak: chg-7f3a.3 (name_only)
Audit-Strong-Count: 2
Audit-Weak-Count: 1
Audit-Unattributed-Count: 0
Commit-Request: team-a/save-7f3a 3c9e2d1a-...
```

Each match has a strength: strong (an exact version, or the deletion of the UID) or weak; a write
with no request has none and is unattributed. The table of matches is in
[commit-messages.md](../commit-messages.md#matches-and-their-strength). The keys follow the
strengths:

- **`Audit-ID-Strong: <id> (<match>)`**: once for each distinct ID and match of a strong record.
- **`Audit-ID-Weak: <id> (<match>)`**: the same for a weak record, so a reader of
  `Audit-ID-Strong` gets the strong links alone.
- **`Audit-Strong-Count`**, **`Audit-Weak-Count`** and **`Audit-Unattributed-Count`**: record
  counts, always written, zero included. They are the only lines that make a claim, and only about
  the requests the reverser observed; an absent ID proves nothing.
- **`Commit-Request`**: the request's namespace, name and UID, when a save is attached, whether or
  not it set the message.

With attribution off, or no record at all, there is no `Audit-*` line. A resync commit has no block.

### Where the block appears

| Template | Built default |
| --- | --- |
| `liveTemplate` | `chore: sync N resources`, the resource list, then `{{with .Trailers}}` and the block after a blank line |
| `requestTemplate` | Still empty: the save's message, byte for byte, then the block after a blank line |
| `reconcileTemplate` | Unchanged: a resync has no block |

- **A custom template has no trailers until it asks for them.** The
  [commit-window example](../demo/commit-window.md) and
  [framing a save message](../commit-messages.md#framing-a-save-message) render `{{.Trailers}}`, so
  a copied template keeps them.
- **A `requestTemplate` that fails to render** falls back to the save's message, followed by the
  block: the fallback exists so a broken template never costs a save, and it does not cost the
  account either.
- **The reverser relies on none of it.** Nothing it decides reads a trailer back. A consumer that
  relies on them relies on the templates of the `GitTargets` it owns.
- **Validation checks the new fields.** The `GitTarget`'s templates are rendered against sample
  windows when it is validated. The samples hold a strong record that replaced a weak one, an
  unattributed write and a deletion, so a template reading the records is accepted and a
  misspelled field is refused.

### A save's message cannot carry the keys

The block is always the message's last paragraph, after the save's words. A line of the save's own
that git reads as one of these keys would pass for the account, so `spec.message` refuses a line
starting with any `Audit-` key or `Commit-Request` followed by a colon, in any case and with spaces
before the colon. A CEL rule on the `CommitRequest` refuses it at
creation, and `ValidateLiteralCommitMessage` refuses it again before the commit; one test keeps the
two patterns equal. Both refuse git's scissors line too: git reads no trailer past one, whatever
`--no-divider` says, so the block after it would not be read at all. Readers that ignore a `---` in the body are named in
[commit-messages.md](../commit-messages.md#reading-the-trailers).

### Tests that came with it

- `internal/watch/author_resolver_audit_id_test.go`: the resolver hands on the tier and the matched
  fact; `attachAuthor` builds an exact, a weak, an absent and a `not_attempted` record; a no-op
  `PATCH` after a create links strongly and names the `patch`.
- `internal/git/commit_trailers_test.go`: the strength of each match; the identity table (a
  collection delete of several objects, a repeated observation, several unattributed writes, a
  reused audit ID, a no-op write); the block's lines and counts for strong, weak, unattributed and
  attribution-off commits, uncapped; a weak ID kept per tier and read back whole; `.Retained` across
  an overwrite; the charge of a long ID; the records of unchanged objects; the `CommitEmpty`
  commit's records; a save's commit, the default `liveTemplate`, custom templates, the unframed save
  and the fallback.
- `internal/git/literal_message_test.go`: every refused spelling of the keys and the look-alikes
  that are kept; the CEL rule equals the Go pattern; with a `---` line, both documented readers
  return the block, and plain `git interpret-trailers --parse` does not.
- `internal/controller/commitrequest_message_apiserver_test.go`: the API server refuses the forged
  messages.
- The reference model draws a match for every write, checks every commit's block against the records
  its window kept, and checks the charge, records included, after every step.
- e2e: the save specs read, with git's own parser, weak and unattributed counts of zero, and a
  `CommitRequest` with an `Audit-ID-Strong:` line in its message is refused by the API server.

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

- **The mark.** Per stream, the newest write its collection holds that is not past the request's
  own `resourceVersion`. The barrier lists the collection as it stood at that `resourceVersion`
  (`resourceVersionMatch=Exact`), metadata only, so the list shows nothing after the save. A stream
  that has handled the mark has every earlier write on the queue, and a write after the save does
  not hold it, unless its collection refused that list (below). A stream that has already handled
  a version past the save answers without a list. The first version marked at the save itself,
  which a stream quiet since before the save could pass only by handling a later write: a person
  who filed a save and then made the edit it was for had that edit queued, and with a short window committed alone,
  before the save attached. The source-cluster e2e caught it on every run.
- **The audit wait is inside it.** A stream blocked waiting for an event's audit fact has not handled
  that event, so it holds the save. That is the overtaking the test above shows, closed.
- **Deletions.** A deletion is in no list, so no mark covers it. The stream knows what the worker
  holds from it, though: every object whose create or update the worker took, and whose removal it
  has not, by UID, with the `resourceVersion` it was taken at (`streamProgress.held`, written where
  the stream's change filter records what the worker took, and replaced by an accepted snapshot). An
  object the stream holds, taken no later than the list's own `resourceVersion` (the save's), that
  the list does not show was deleted, or left the collection's selection, before the save. The request waits until
  the stream has handed the worker each of those removals too (`streamProgress.await`). An object
  taken after the list is no removal: the list could not have shown it. A recreate under the same
  name has a new UID, so the save waits for the old one's removal, which comes first. A delete held
  by a finalizer first stamps a new version the list shows, so the mark covers it. The apply barrier
  uses the same list, so an apply that pruned an object waits for that removal as well.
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

- **A collection that refuses the list at the save.** The barrier lists each collection as it
  stood at the save's `resourceVersion`, so an object written again after the save shows its earlier
  write, and an object deleted after the save is still listed. A collection that refuses that list,
  such as one served by another API server, is listed as it is now, and both gaps return for it: the
  earlier write can reach the worker after the save attached, and a deletion after the save but
  before the list is waited for ([how the save barrier works](save-barrier.md#assumptions)).
- **The assumption itself.** Kubernetes leaves `resourceVersion`s opaque; comparing them as numbers
  is what every etcd-backed API server allows in practice, not a promise. That is A2's own status:
  likely enough to build on, with timers as the bound. A list whose own `resourceVersion` is not a
  number cannot tell a removal from a later create, so the barrier then waits for no removal.

The barrier replaces the plan this page first proposed: routing a `CommitRequest` through the
writes' watch handling and attaching before the claim. That plan would have shortened the save's
path, which is the direction that makes overtaking more likely, and it still left two streams
unordered. The barrier orders them, keeps the existing claim and ownership rules, and reuses
machinery that is already proven for applies.

### What a delete leaves behind

The mutation lab corpus (`test/mutationlab/corpus`, k3s v1.36 and v1.37.1) recorded the shapes the
deletion rule rests on:

| Observation | Recorded in |
| --- | --- |
| A delete gets its own resourceVersion, newer than the object's last one: the watch `DELETED` event carries it | `configmap/deletion-intent-actor/watch.deleted.yaml`, `pod/graceful-delete`, `configmap/finalizer-delete` (`<rv-3>` after `<rv-2>`) |
| A `deletecollection` of three objects gives three `DELETED` events, each with a new resourceVersion (`<rv-4>` to `<rv-6>`), after the items' `<rv-1>` to `<rv-3>` | `configmap/deletecollection/watch.deleted.cm-*.yaml` |
| A delete held by a finalizer first stamps a new resourceVersion on the object, which a list still shows, then gets a newer one when it goes | `deletion_intent_actor_test.go`, `docs/spec/attribution.md` |
| The audit event of a plain delete carries no resourceVersion: a `Status` with the UID | `configmap/owner-ref-cascade/audit.delete.cm-parent.yaml` |

So every deleted object reaches the stream as an event of its own, and the rule needs no audit fact:
it works with attribution off, where a plain delete's fact would not help anyway.

### Tests that came with it

- `internal/watch/save_barrier_test.go`: a stream answers once it handled the newest write before
  the save, and a write after the save does not hold it; a quiet collection does not hold the save;
  a non-numeric `resourceVersion` fails. A deletion just before the save holds it until the stream
  hands that removal on; an object taken after the list does not; an accepted snapshot without the
  object answers; a recreate waits for the old UID; a routed delete releases the object. An apply
  that pruned an object waits for that removal too (`apply_barrier_test.go`).
- `internal/controller/commitrequest_barrier_test.go`: the claim and the attach wait for every
  stream, for the request's own `GitTarget` and `resourceVersion`; a failed barrier holds nothing;
  an unanswered one is passed at its limit; a slow list is bounded by the same limit; a barrier that
  timed out or could not be established says so on `Ready`, through to a committed request, across
  separate reconciles.
- The `TestSaveOrder_` tests pin what the order then gives: the save holds the writes queued before
  it.
- e2e (`commit_request_deletion_e2e_test.go`): an edit, a deletion, and a save filed at once with
  `maxDuration: "0s"` land in the save's one commit, and nothing commits after it.

## Open questions

1. Should the default `liveTemplate` keep the resource list in the body now that the trailers list
   the writes, or is one of the two enough?
2. ~~Should a save that passed its barrier only at the limit say so on its `Ready` message?~~ Yes:
   decided in [commit-account.md](commit-account.md#ordering-the-barrier-is-best-effort), and built.
