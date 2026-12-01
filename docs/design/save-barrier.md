# How the save barrier works

Status: **built**: the barrier in #498, deletions in #500. This page explains the mechanism and the
API server behavior it rests on. The design and its tests are in
[commit-trailers-and-watched-saves.md](commit-trailers-and-watched-saves.md#step-1-a-save-waits-for-the-writes-before-it).

## The problem

A person edits Deployment `a`, deletes Deployment `b`, and files a save. The API server accepts the
three requests in that order and gives each a resourceVersion:

| Request | resourceVersion |
| --- | --- |
| `PATCH deployments/a` | 3120 |
| `DELETE deployments/b` | 3141 |
| `CREATE commitrequests/save` | 3153 |

A resourceVersion is not a count of one type's writes. Within one type it only goes up: a newer
write to a Deployment always has a bigger number than an older one. On an etcd-backed API server,
every write in the cluster, of any type, takes the next number from one shared counter. Leases,
Events and the status updates of everything else take the numbers in between, which is why the
three numbers above are far apart. An object nobody has touched keeps the number of its last write,
so a Deployment left alone for a week can sit far below a CommitRequest created now, and two types'
numbers can look unrelated. The API contract promises less than etcd does: see
[Assumptions](#assumptions).

GitOps Reverser sees the three requests on separate watches: one for Deployments, one for
CommitRequests. Each watch delivers in its own time, and each event first waits for its own audit
fact to name its author. Nothing makes the save arrive after the edit and the deletion. When it
arrives first and its window closes at once (`maxDuration: "0s"`), the edit and the deletion commit
later, alone, under the generated message.

```mermaid
flowchart TB
  subgraph api["API server: one order"]
    direction LR
    w1["PATCH a<br/>3120"] --> w2["DELETE b<br/>3141"] --> w3["CREATE save<br/>3153"]
  end
  subgraph dep["Deployment watch: delivers late"]
    direction LR
    d1["MODIFIED a<br/>3120"] --> d2["DELETED b<br/>3141"]
  end
  subgraph cr["CommitRequest watch: delivers early"]
    direction LR
    c1["ADDED save<br/>3153"]
  end
  subgraph nob["Worker queue without the barrier"]
    direction LR
    n1["save<br/>window closes at once"] --> n2["a<br/>commits alone"] --> n3["b<br/>commits alone"]
  end
  subgraph bar["Worker queue with the barrier"]
    direction LR
    b1["a"] --> b2["b"] --> b3["save<br/>commits a and b"]
  end
  api ~~~ dep ~~~ cr ~~~ nob ~~~ bar
  classDef save fill:#fde68a,stroke:#b45309,color:#000
  class w3,c1,n1,b3 save
```

The barrier holds the save until every watch stream of its `GitTarget` has handed the branch worker
everything the API server accepted before the save. From then on, the worker's queue has the save
behind every write it covers. Each stream keeps its own collection's order; the writes of two
collections can reach the queue in either order, but all of them come before the save. It does
that by asking the API server for each collection as it stood at the save's own resourceVersion,
and waiting for each stream to catch up with that list.

## What the API server gives back

The barrier uses only what a list and a watch return. Each row is measured or documented. "Measured"
links the lab's golden file, written by `TestListPositionsAcrossTypes`
([`list_positions_test.go`](../../test/mutationlab/e2e/list_positions_test.go)); its IDs (F1 to F6)
are the file's.

| Fact | What the barrier does with it | Source |
| --- | --- | --- |
| Writes to different types, made one after another, get increasing resourceVersions: ConfigMaps, Secrets and a custom resource share one counter | The save's version places it among a Deployment's writes | F1, [measured](../../test/mutationlab/corpus/list/positions-across-types/measured.yaml) |
| Every write gets a new resourceVersion, a delete included: the `DELETED` event carries one newer than the object's last | A deletion is an event the stream handles like any other | F1, [measured](../../test/mutationlab/corpus/list/positions-across-types/measured.yaml); corpus `configmap/deletion-intent-actor`, `configmap/finalizer-delete`, `configmap/deletecollection` |
| A plain list's own `metadata.resourceVersion` is the cluster's revision: at or past later writes of other types, and past the newest object of the listed type | The barrier never waits for a stream to reach a list's own version | F2, [measured](../../test/mutationlab/corpus/list/positions-across-types/measured.yaml) |
| A list at a resourceVersion R of another type, with `resourceVersionMatch=Exact`, is the collection as it stood at R, and reports R: an object written again after R shows its earlier write, one deleted after R is listed, one created after R is not. A label selector does not change that | The newest listed version is the write to wait for (the mark). A listed object is no removal | F3, [measured](../../test/mutationlab/corpus/list/positions-across-types/measured.yaml); [API concepts](https://kubernetes.io/docs/reference/using-api/api-concepts/#semantics-for-get-and-list) |
| That list answers at once for a quiet collection, whose own watch saw nothing at or past R | A save does not wait for a quiet collection to catch up | F3b, [measured](../../test/mutationlab/corpus/list/positions-across-types/measured.yaml) |
| Every page of a paged list reports the same resourceVersion. A continue page names neither `resourceVersion` nor `resourceVersionMatch`: the API server refuses one that repeats them | The UIDs of all pages are the collection at that one revision | F4, [measured](../../test/mutationlab/corpus/list/positions-across-types/measured.yaml) |
| A metadata-only list (`PartialObjectMetadataList`) shows the same UIDs, object versions and list version as the full list | The barrier lists names and versions, never content | F5, [measured](../../test/mutationlab/corpus/list/positions-across-types/measured.yaml); [metadata-only fetches](https://kubernetes.io/docs/reference/using-api/api-concepts/#metadata-only-fetches) |
| A list at a resourceVersion the storage has not reached fails `504 Timeout`, "Too large resource version", after about 43 seconds | The barrier bounds that list at 2 seconds, then lists as the collection is now | F6, [measured](../../test/mutationlab/corpus/list/positions-across-types/measured.yaml) |
| A watch delivers one collection in order: `ADDED`, `MODIFIED`, `DELETED`, `BOOKMARK`. Two watches are not ordered against each other | A stream that has handled version N has handed on everything up to N in its collection. A save on another watch can overtake | [kubernetes-watch-options.md](../facts/kubernetes-watch-options.md), `TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery` |
| A label-selected watch sends `DELETED` when an object stops matching, at the version of the write that relabeled it, and `ADDED` when it starts | Leaving the selection is a removal the stream hands on, like a deletion | Corpus: `configmap/selector-membership` |
| Bookmarks carry only a resourceVersion, and ordinary ones have no guaranteed frequency | A quiet stream may not pass the save's version for a minute or more, so the barrier waits for the mark instead | [kubernetes-watch-options.md](../facts/kubernetes-watch-options.md), corpus `configmap/watch-bookmark` |
| The audit event of a plain delete carries no resourceVersion, only the UID | The barrier uses no audit facts: it works with attribution off | Corpus: `configmap/owner-ref-cascade` |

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
2. **One list per stream.** A stream that has already handled a version past the save's, with no
   snapshot still settling, answers at once. For every other running stream of the `GitTarget`, the
   barrier lists the collection as it stood at the save's version (`resourceVersion=<save's>`,
   `resourceVersionMatch=Exact`), with the stream's selector, metadata only, 500 objects a page.
   From the list it takes:
   - **the mark**: the newest object version in it, which is never past the save's;
   - **the removals**: every UID the stream holds, taken at or before the save, that the list does
     not show.
3. **The stream answers** once `seen` has reached the mark and none of the removals is held any
   more as it was taken then. It answers from its own step, right after it routed an event, so everything it routed is on
   the worker's queue first.
4. **The claim and the attach** follow once every stream answered, or after 10 seconds in all, lists
   included. A request that did not wait says so on its `Ready` message.

The example above. Before the edit, the worker held `a` and `b` at the versions of their last
writes, 2870 and 2904:

| Moment | `seen` | `held` | Barrier |
| --- | --- | --- | --- |
| Save at 3153. The list at 3153 shows `a` at 3120; `b` is gone | 2904 | `a`@2870, `b`@2904 | mark 3120, removals {`b`} |
| Stream routes `MODIFIED a`@3120 | 3120 | `a`@3120, `b`@2904 | mark reached, `b` still held: waits |
| Stream routes `DELETED b`@3141 | 3141 | `a`@3120 | answered: the edit and the deletion are queued before the save |

The same, in time:

```mermaid
sequenceDiagram
  participant B as Barrier for save 3153
  participant K as API server
  participant S as Deployment stream
  participant W as Branch worker queue
  B->>K: list deployments exactly at 3153, metadata only
  K-->>B: list at 3153 shows a at 3120, b absent
  Note over B: mark 3120, removals b (held at 2904, at or before 3153)
  B->>S: register, wait for seen 3120 and b no longer held
  S->>W: MODIFIED a 3120
  Note over S: seen 3120, mark reached, b still held, no answer
  S->>W: DELETED b 3141
  Note over S: seen 3141, b released
  S-->>B: answered, from the stream's own step
  B->>W: claim and attach the save
  Note over W: queue holds a, b, then the save
```

## Why each rule is there

- **The list stands at the save.** The first barrier marked each stream at the save itself, which
  held a save for the edits made after it, the very edits a person files a save and then makes. The
  source-cluster e2e caught it. The second listed the collection now and capped the mark at the
  save, which lost the earlier write of an object written again after the save: the list showed only
  the later one. A list at the save's version shows neither the later edit nor the later deletion,
  and shows the earlier write:

  ```mermaid
  flowchart LR
    a1["a<br/>3120"] --> b["b deleted<br/>3141"] --> s["save<br/>3153"] --> c["c created<br/>3156"] --> a2["a again<br/>3160"] --> d["b2 deleted<br/>3166"]
    s -.-> list["list at 3153:<br/>a at 3120, b2,<br/>no b, no c"]
    classDef save fill:#fde68a,stroke:#b45309,color:#000
    classDef after fill:#e5e7eb,stroke:#6b7280,color:#000,stroke-dasharray: 4 3
    class s,list save
    class c,a2,d after
  ```

- **The mark is an object's version, not the list's.** Every listed object's version is a write the
  stream has seen or will see. The list's own version, the save's, is a CommitRequest's write, which
  the Deployment stream never sees: it may pass it only on a bookmark.
- **A removal was taken at or before the list.** An object created after the save cannot be in the
  list. Without the rule, a create landing before the barrier lists would look like a deletion that
  never comes, and hold the save for the full 10 seconds.
- **A left-out object stays held until its snapshot settles.** After a gap, a stream relists and
  enqueues a snapshot; the objects it leaves out are removed when the worker applies it. The worker
  can discard a snapshot that an apply made stale, and asks for a fresh one. Releasing the objects
  at enqueue would let a save through before their removal. An object the stream takes again after
  the list, before that snapshot settles, is no longer a removal the save waits for: its event rides
  the worker's queue behind the snapshot.
- **A stream past the save answers at once.** A watch hands on one collection in order, so a stream
  that has handled a version past the save's has handed on every write and removal before it. A
  snapshot that is still settling holds removals the stream cannot date, so it lists then.
- **Metadata only.** The barrier reads each object's UID and version, never its content, so it asks
  for `PartialObjectMetadata`: a list of Secrets costs their names, not their data.
- **A refused list falls back, and is remembered.** A collection that refuses the list at the save's
  version is listed as it is now, with every object past the save left out of the mark, as the
  barrier did before. One that refuses metadata-only lists is listed in full, still at the save's
  version. When the refusal is the API server's answer about the collection, the stream remembers
  it, so the next save does not wait for the same refusal again. An answer about the moment is not
  remembered: an expired version, `429`, `503`, a timeout other than the storage's "Too large
  resource version", a `500` other than etcd's "required revision is a future revision", or a
  dropped connection. Such a list falls back for that barrier only, and the controller logs it.
- **One code path for applies.** An apply window's barrier uses the same wait. It has no save to
  list at, so it lists the collection as it is now, metadata only, and an apply that pruned an object
  waits for that removal too.

## What it does not promise

- **The 10-second limit.** A stream that stopped, or a list that hangs, lets the request attach
  without the barrier, and its timers bound the rest.
- **A collection that refuses the list at the save.** It is listed as it is now. There, an object
  written before the save and again after it shows only its later version, so the earlier write can
  reach the worker after the attach; and a deletion after the save but before the list has no
  version to compare with the save's, so it is waited for and reaches the worker before the save.
- **An object created and deleted before the save, before the stream handled either.** It was never
  held and is in no list, so nothing waits for it. Git never held it, and the two events leave Git
  as it was.
- **A later write.** Where the list at the save served, the barrier does not wait for a write after
  the save; where the collection refused it, a deletion after the save but before the list is
  waited for, as above. Either way, a later write that reaches the worker before the save attaches
  joins its window, a deletion included.
- **Versions that are not numbers.** A list whose object versions are not numbers fails the
  barrier. A list whose own version is not a number waits for no removal.

## Assumptions

The barrier rests on more than the API contract promises. Each assumption below says what the
contract says, what was measured, where the barrier uses it, and what happens to a save when it does
not hold. The measurements ran on k3s v1.37.1 twice: with kine on sqlite, the lab's datastore, and
with embedded etcd (`--cluster-init`). The golden file came out byte-identical on both
([CLUSTER.md](../../test/mutationlab/corpus/CLUSTER.md)). They were not run on a managed control
plane, an aggregated API server, kcp, or an API server older than 1.34.

### A1. One counter across types

**The contract:** resourceVersions are opaque. Versions of one resource may be ordered; versions of
two different resources must not be compared ([resource-versions.md](../facts/resource-versions.md)).

**Measured:** F1. Writes to ConfigMaps, Secrets and a custom resource get one increasing sequence.
An etcd-backed API server takes every version from etcd's single revision counter, and kine keeps
that counter. This is assumption A2 of [commit-window-use-cases.md](../future/commit-window-use-cases.md).

**Used:** in three places, each comparing the save's version, a CommitRequest's, with a collection
of another type: the list at the save's version (the API server compares); the cap that leaves
objects past the save out of the mark; and the shortcut for a stream that has handled a version past
the save's.

**When it fails:** a type the API server keeps in another etcd (`--etcd-servers-overrides`), or one
an aggregated API server serves, counts on its own. Its storage has usually not reached the save's
version, so the list at the save times out (A2) and the barrier lists as the collection is now. The
mark then means nothing: the barrier waits for a write it did not need to, bounded by the 10-second
limit, or for none. Where that type's counter is ahead of the save's, the shortcut lets the save
through at once. Neither breaks the save; the order is then what it was before the barrier.

The e2e suite saves beside such a collection: the wardle sample API server, which keeps flunders in
an etcd of its own, refuses the list at the save's version at once ("required revision is a future
revision"). The spec mirrors Deployments and flunders, and checks that each save still holds the
Deployment edit made before it, and that its barrier waited ([`aggregated_save_barrier_e2e_test.go`](../../test/e2e/aggregated_save_barrier_e2e_test.go)).

### A2. A list at another type's version is the collection at that moment

**The contract:** `resourceVersionMatch=Exact` returns data at exactly the given resourceVersion
([API concepts](https://kubernetes.io/docs/reference/using-api/api-concepts/#semantics-for-get-and-list)).
The documentation does not say what that means for a version of another type; with A1 it is the
collection as it stood at the revision that wrote the save.

**Measured:** F3, F3b and F4: the earlier write of an object written again, the object deleted later
still listed, the object created later absent, the list reporting the save's version on every page,
and an answer at once for a quiet collection. In kube-apiserver v0.37.2 the watch cache serves it from
its newest snapshot at or below the version (`GetLessOrEqual` in `pkg/storage/cacher/store`) when
`ListFromCacheSnapshot` is on, beta and on by default since 1.34. A snapshot it no longer holds, or a
cache without the feature, sends the list to etcd as a read at that revision.

**When it fails:** a save older than etcd's compaction, about five minutes, gets `410 Expired`: the
barrier lists as the collection is now for that save only. A version the storage has not reached
waits about 43 seconds before `504 Timeout` (F6). The barrier gives the list 2 seconds, lists as the
collection is now, and remembers the refusal for the stream's life, so the next save does not wait
again. A slow API server that runs past those 2 seconds is remembered the same way, which costs that
stream the earlier-write case until it restarts. Either way, the barrier then promises what it did
before: an object written again after the save shows only its later write, and a deletion after the
save but before the list is waited for.

### A3. A metadata-only list shows what the full list shows

**The contract:** content negotiation for `PartialObjectMetadataList` is documented for every
built-in and custom resource; an aggregated API server may not support it
([metadata-only fetches](https://kubernetes.io/docs/reference/using-api/api-concepts/#metadata-only-fetches)).

**Measured:** F5, plain and at a version.

**When it fails:** a collection that refuses it is listed in full, still at the save's version, and
the refusal is remembered.

### A4. A stream that has handled version N has handed on everything up to N

**The contract:** a watch delivers one collection's events in order, and a bookmark at N means every
event up to N was sent ([kubernetes-watch-options.md](../facts/kubernetes-watch-options.md)). The
stream records a version only after it routed the event, and a snapshot's version only after it
enqueued the snapshot.

**Used:** the mark, and the shortcut for a stream past the save. A snapshot still settling holds
removals the stream cannot date, so a stream with one does not take the shortcut.

### A5. The save and its writes are on one API server

**Not a Kubernetes property:** the product makes it true. The control-cluster path serves a request
only for an in-cluster `KubeProvider`, and a source-cluster path only for its own
([the barrier's ownership](commit-trailers-and-watched-saves.md#the-barrier)). Versions from two API
servers would compare as numbers and mean nothing, as in A1's failure.

### A6. The stream's held set is in memory

**Not a Kubernetes property:** after a restart, a stream starts from a snapshot, and what it holds
is that snapshot's objects. A deletion made before the restart and before the snapshot is not held,
so no save waits for it; the snapshot itself removes it. This follows the product's standing choice
to keep restart recovery in memory.

## What it changes for timing

Before the barrier, a save leaned on timers to catch writes still in flight: a generous
`maxDuration`, or filing the save first with `attach: Next`. Now the order comes from the API
server's own counter. A save waits until what came before it is on the worker's queue, and no
longer, so write-then-save with `maxDuration: "0s"` commits what was written before the save, plus
any later write that reached the worker before the save attached
([what it does not promise](#what-it-does-not-promise)). The timers stay, as the bound for when an
assumption fails.

The cost is one metadata-only list per stream per save, none for a stream already past the save,
and one per stream per apply window: a `GitTarget` that watches five quiet collections lists five
times for each save, reading names and versions only.

Both costs are measured: `commit_request_barrier_duration_seconds` times each barrier by how it
ended, and `barrier_list_duration_seconds` times each stream's list by how it was served: `at` the
save or `now`, and `metadata` or `full` `objects`. A stream already past the save lists nothing and
records nothing there. A save's whole time, and its `claim` stage that holds the
barrier, are `commit_request_duration_seconds` and `commit_request_stage_duration_seconds`
([how long until a change is in Git](../interpreting-metrics.md#how-long-until-a-change-is-in-git)).
