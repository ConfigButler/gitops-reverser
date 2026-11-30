# How the save barrier works

Status: **built**: the barrier in #498, deletions in #500. This page explains the mechanism and the
API server behavior it rests on. The design and its tests are in
[commit-trailers-and-watched-saves.md](commit-trailers-and-watched-saves.md#step-1-a-save-waits-for-the-writes-before-it).

## The problem

A person edits Deployment `a`, deletes Deployment `b`, and files a save. The API server accepts the
three requests in that order and gives each a resourceVersion:

| Request | resourceVersion |
| --- | --- |
| `PATCH deployments/a` | 21 |
| `DELETE deployments/b` | 25 |
| `CREATE commitrequests/save` | 30 |

GitOps Reverser sees them on separate watches: one for Deployments, one for CommitRequests. Each
watch delivers in its own time, and each event first waits for its own audit fact to name its
author. Nothing makes the save arrive after the edit and the deletion. When it arrives first and
its window closes at once (`maxDuration: "0s"`), the edit and the deletion commit later, alone, under
the generated message.

The barrier holds the save until every watch stream of its `GitTarget` has handed the branch worker
everything the API server accepted before the save. From then on, the worker's queue has the save
behind its writes, in the API server's order.

## What the API server gives back

The barrier uses only what a list and a watch return. Each row is measured or documented.

| Fact | What the barrier does with it | Source |
| --- | --- | --- |
| Every write gets a new resourceVersion, a delete included: the `DELETED` event carries one newer than the object's last | A deletion is an event the stream handles like any other | Mutation lab corpus: `configmap/deletion-intent-actor`, `configmap/finalizer-delete`, `configmap/deletecollection` |
| A list shows each object once, at its newest version. A deleted object is absent; one held by a finalizer is present, with a newer version | The newest listed version not past the save is the write to wait for (the mark) | [API concepts](https://kubernetes.io/docs/reference/using-api/api-concepts/#efficient-detection-of-changes); corpus `configmap/finalizer-delete` |
| A list's own `metadata.resourceVersion` is the revision it was read at, and every page of a paged list shares it | The UIDs a list shows are the collection at that one revision | [API concepts](https://kubernetes.io/docs/reference/using-api/api-concepts/#retrieving-large-results-sets-in-chunks), `test/mutationlab/corpus/CLUSTER.md` |
| A watch delivers one collection in order: `ADDED`, `MODIFIED`, `DELETED`, `BOOKMARK`. Two watches are not ordered against each other | A stream that has handled version N has handed on everything before N in its collection. A save on another watch can overtake | [kubernetes-watch-options.md](../facts/kubernetes-watch-options.md), `TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery` |
| A label-selected watch sends `DELETED` when an object stops matching, at the version of the write that relabeled it, and `ADDED` when it starts | Leaving the selection is a removal the stream hands on, like a deletion | Corpus: `configmap/selector-membership` |
| Bookmarks carry only a resourceVersion, and ordinary ones have no guaranteed frequency | A quiet stream may not pass the list's revision for a minute or more, so the barrier never waits for that | [kubernetes-watch-options.md](../facts/kubernetes-watch-options.md) |
| The audit event of a plain delete carries no resourceVersion, only the UID | The barrier uses no audit facts: it works with attribution off | Corpus: `configmap/owner-ref-cascade` |

One comparison goes beyond the API contract. resourceVersions are opaque, and versions of two
different types may not be compared ([resource-versions.md](../facts/resource-versions.md)). The
barrier compares the save's version, a CommitRequest's, with each collection's object versions,
once, to find the mark. On an etcd-backed API server every type takes its versions from the same
revision counter, so this works in practice; it is assumption A2 of
[commit-window-use-cases.md](../future/commit-window-use-cases.md). Every other comparison is
within one type, which the contract allows. A type stored in a separate etcd
(`--etcd-servers-overrides`) has its own counter, and for it the mark means nothing: the barrier
waits for a write it did not need to, or for none. Neither breaks the save; the 10-second limit
bounds the first.

## What each stream keeps

A stream is one `GitTarget` watching one collection: a group and resource, a namespace, and a label
selector. Each keeps, in memory (`streamProgress` in `internal/watch/apply_barrier.go`):

| Field | What it is | Written when |
| --- | --- | --- |
| `seen` | The newest resourceVersion the stream has handled: an event or a bookmark | After the event was routed to the worker |
| `held` | Every object the worker holds from this stream, by UID, with the version it was taken at | A routed create or update adds it, a routed delete removes it, and an enqueued snapshot replaces the set |
| `leaving` | Objects a snapshot left out, until the worker settles that snapshot | When the snapshot is enqueued; cleared once the worker settles it: applied, refused, failed, or no answer |
| `waiting` | The barriers waiting on this stream | When a barrier registers; answered on the stream's next step that lets it through |

So yes: per stream, GitOps Reverser keeps the current set of objects the worker holds, but as
identity and position, never content. It costs one map entry per mirrored object. The stream's
change filter keeps a content hash per UID beside it, for a different job: dropping status-only
updates.

The barrier still lists the collection for every save. The stream knows what it has handed on;
only the API server knows what exists now. The list answers what the stream has not handed on yet.

## The barrier, step by step

1. **The request's author.** With attribution on, the claim first waits for the request's own
   audit fact, as it did before the barrier.
2. **One list per stream.** For each running stream of the `GitTarget`, the barrier lists the
   collection now, with the stream's selector, 500 objects a page. From the list it takes:
   - **the mark**: the newest object version that is not past the save's version;
   - **the removals**: every UID the stream holds, taken at or before the list's own version, that
     the list does not show.
3. **The stream answers** once `seen` has reached the mark and none of the removals is held any
   more. It answers from its own step, right after it routed an event, so everything it routed is on
   the worker's queue first.
4. **The claim and the attach** follow once every stream answered, or after 10 seconds in all, lists
   included. A request that did not wait says so on its `Ready` message.

The example above, with a list taken at version 31:

| Moment | `seen` | `held` | Barrier |
| --- | --- | --- | --- |
| Save at 30. List at 31 shows `a` at 21; `b` is gone | 12 | `a`@12, `b`@15 | mark 21, removals {`b`} |
| Stream routes `MODIFIED a`@21 | 21 | `a`@21, `b`@15 | mark reached, `b` still held: waits |
| Stream routes `DELETED b`@25 | 25 | `a`@21 | answered: the edit and the deletion are queued before the save |

## Why each rule is there

- **The mark stops at the save.** A mark at the newest write overall held a save for the edits made
  after it, the very edits a person files a save and then makes. The source-cluster e2e caught it.
- **The mark is an object's version, not the list's.** Every listed object's version is a write the
  stream has seen or will see. The list's own version may only be passed on a bookmark.
- **A removal was taken at or before the list.** An object created after the list cannot be in it.
  Without the rule, a create landing while the barrier lists would look like a deletion that never
  comes, and hold the save for the full 10 seconds.
- **A left-out object stays held until its snapshot settles.** After a gap, a stream relists and
  enqueues a snapshot; the objects it leaves out are removed when the worker applies it. The worker
  can discard a snapshot that an apply made stale, and asks for a fresh one. Releasing the objects
  at enqueue would let a save through before their removal.
- **One code path for applies.** An apply window's barrier uses the same list and the same wait,
  without the cap at the save, so an apply that pruned an object waits for that removal too.

## What it does not promise

- **The 10-second limit.** A stream that stopped, or a list that hangs, lets the request attach
  without the barrier, and its timers bound the rest.
- **An object written before the save and again after it.** The list shows only the later version,
  so the earlier write can still reach the worker after the attach.
- **An object created and deleted before the save, before the stream handled either.** It was never
  held and is in no list, so nothing waits for it. Git never held it, and the two events leave Git
  as it was.
- **A deletion after the save, before the list.** It has no version to compare with the save's, so
  it is waited for too and reaches the worker before the save. With `attach: Next`, it is in the
  window `Next` closes; a client deletes after `Ready` reports `WaitingForWindow`.
- **Versions that are not numbers.** A list whose object versions are not numbers fails the
  barrier. A list whose own version is not a number waits for no removal.

## What it changes for timing

Before the barrier, a save leaned on timers to catch writes still in flight: a generous
`maxDuration`, or filing the save first with `attach: Next`. Now the order comes from the API
server's own counter. A save waits until what came before it is on the worker's queue, and no
longer, so write-then-save with `maxDuration: "0s"` commits exactly what was written before the save.
The timers stay, as the bound for when an assumption fails.

The cost is one list per stream per save, and the same per apply window: a `GitTarget` that watches
five collections lists five times for each save.
