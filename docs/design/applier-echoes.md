# Applier echoes: the applier's own writes, and applying while editing

> **design**: proposed and built 2026-10-20, on the `design-applier-echoes` branch (PR #425), and
> released as one change. Since #554, who wrote a version is decided by its audit fact, and GitOps
> Reverser pushes nothing while an apply runs: the apply window, its `managedFields` judging, its
> barrier and the record of reverted fields are gone, and this page keeps what still holds. See
> [audit decides who wrote a version](../architecture.md#audit-decides-who-wrote-a-version) in the
> architecture. The plan below is kept as it was argued, in the present tense of the code it was
> read from; where the build departs from it, [Decided while building](#decided-while-building) says
> how. Index: [`../INDEX.md`](../INDEX.md). Builds on [`apply-trigger.md`](apply-trigger.md)
> (`Repair`, `CatchUp`, and the quiet-branch rule this replaces), which now describes the built
> system, [`gittarget-branch-worker-pending-writes.md`](gittarget-branch-worker-pending-writes.md)
> (decide, `advance`, materialize, replay) and
> [`../spec/reconcile-via-watchlist-mark-and-sweep.md`](../spec/reconcile-via-watchlist-mark-and-sweep.md)
> (the resync).

When GitOps Reverser asks Flux or Argo CD to apply a commit, the applier's write to each object
comes back through the watch. Today that write is mirrored like an API edit, and a mirrored write is
re-planned from the live object onto whatever tip the branch has when it is published. An echo of an
older commit, published after a Git-side push, **reverts that push**, in Git and then on the cluster.

The fix rests on two ideas:

- **A write that changes nothing in Git does not exist.** The writer already follows it for a
  whole write; this design follows it for every object.
- **A pending write carries the actions decided on its tree, not a picture of the cluster.** Replay
  applies those actions to a newer tip. It never plans a stale picture again.

| | Change |
| --- | --- |
| **F1** | A write by the applier is not mirrored |
| **F2** | A write is a list of actions decided once, on its tree: an unchanged object is no action, a resync is explicit upserts and deletes, a save keeps its objects |
| **F3** | A resync never decides from a snapshot collected while Git was ahead of the cluster, or across an apply |
| **F4** | An object another applier owns is not mirrored into a folder a trigger applies |
| **S1** | Flush, then apply, instead of waiting for a quiet branch |
| **S2** | `CatchUp` only to adopt objects the API created and to converge, the same for Flux and Argo CD, decided in the branch worker; no apply before every initial snapshot is published; `quietPeriod` goes |

The parts depend on each other: S1 removes a wait that the others make unnecessary, so they are
built and released together.

## Decisions taken

1. **The applier is recognized by the user its audit fact names** (since #554; the plan read
   `managedFields`, which a removal, an undo and a write in the same second as another could not
   tell apart). Who the applier writes as is read from it and its configuration
   ([`applier_writers.go`](../../internal/git/applier_writers.go)).

2. **Only an exact join counts.** A fact joined on the object's uid and version, or uid for a create
   or a delete, makes a write the applier's. A fact found any other way names the author, and the
   write is mirrored.

3. **Trust, not defense.** A write the audit names as the applier's is the applier's. Whoever can
   write as Flux or Argo CD already controls what is deployed.

4. **Writes to one object from Git and from the API within seconds are rare, so they are defined
   rather than prevented.** Each collision left open is listed with how close the two writes must be,
   what it does, and whether it heals.

5. **Git is applied as fast as it can be.** No wait for a quiet branch: the flush publishes what is
   pending, and the apply goes.

6. **Incoming Git changes are applied after the replay, in one apply with the worker's own writes.**
   Never on their own first.

7. **Flux and Argo CD are kept in line by one rule, decided in the branch worker.** The two appliers
   differ only in how an apply is carried out (resume and suspend a `Kustomization`, sync an
   `Application`), never in when one is asked for. This reverses two decisions in
   [`apply-trigger.md`](apply-trigger.md): that an `Application` is never asked to catch up, and that
   a newly bound `Application` waits for the next push. A sync, hooks included, on an API create or on
   binding is rare, and one rule for both appliers is worth it.

8. **A folder a trigger applies belongs to that trigger's applier** (F4).

9. **A save is the strongest API intent, and is never trimmed.** A `CommitRequest` keeps every object
   it captured, and its outcome is settled by the push, as the
   [CommitRequest contract](../spec/commitrequest-design.md) says. Re-asserting a save over a
   concurrent Git-side change of the same object is the "API wins" rule.

## The race

The regression spec pushes A, waits until the applier made A live, and pushes B at once. Argo CD
fails it, deterministically:

```mermaid
sequenceDiagram
    autonumber
    participant G as Gitea (main)
    participant W as Branch worker
    participant A as Argo CD
    participant K as ConfigMap (live)

    Note over W: 07:32:38 last push of its own, PushCooldown (5s) runs until 07:32:43
    G->>W: push A lands, refresh finds it (07:32:41)
    W->>A: ForeignCommit: sync commit A
    A->>K: apply A
    K-->>W: watch event, managers argocd-controller (07:32:42)
    Note over W: the echo was mirrored (before F1)<br/>decided on A: nothing to commit<br/>it stays pending for the push, which waits for the cooldown
    G->>G: test pushes B (07:32:41.9)
    W->>G: 07:32:43 push, expecting tip A
    G-->>W: rejected: "Remote branch not in expected state"
    Note over W: replayOntoRemote: reset to B, re-plan the pending write<br/>from the live object (still A) onto B
    W->>G: commit "[UPDATE] bi-timing" says A: B is reverted
    W->>A: ForeignCommit: sync the revert
```

Flux passes the same spec only when its echo lands after the push cooldown.

**The root cause is ordering.** An API edit is a decision in the worker's queue: decided after older
writes, replayed after them, so it wins. A Git-side push is not a decision. It becomes the tree the
queue is replayed onto, so every pending decision lands *after* it, and each is re-planned from its
picture of the cluster: a decision taken from an older picture overwrites what the push changed. A
stale picture reaches a commit in six ways, and each change closes one:

| A stale picture, held as | Closed by |
| --- | --- |
| the applier's own write, mirrored as an edit | F1 |
| an object that changed nothing, kept in a pending write and replayed | F2 |
| a resync's full membership, swept again on a newer tip that added an object | F2 |
| a resync snapshot collected before, or across, the apply that changed what it saw | F3 |
| an edit made around the flush, overwritten by the apply and never repaired | S1 |
| an initial snapshot that has not yet captured edits made while the operator was down | S2 |

## F1: a write by the applier is not mirrored

A write whose audit fact names the applier, joined exactly, is never mirrored, whenever it arrives
([`applier_writes.go`](../../internal/git/applier_writes.go)). An edit stays open until an apply of a
commit that holds it has ended; the applier's write over an open edit asks for a `Repair`. GitOps
Reverser pushes nothing while an apply runs ([`apply_hold.go`](../../internal/git/apply_hold.go)), so
an edit made meanwhile is never in the commit it applies, and the order of the watch alone says what
was reverted.

## F2: a write is a list of actions decided once, on its tree

When a write is decided, the writer plans it against the tree it is decided on. F2 makes the result
of that plan, not the picture it was planned from, what the write carries until it is published:

- **An upsert** for each object whose plan changes the tree, with the object's desired content.
- **A delete** for each document the plan removes.
- **Nothing** for an object whose plan changes nothing. It is dropped from the write then.

A write with no action left settles at once. On replay, onto a newer tip after a rejected push, the
write's actions are applied again: an upsert is planned onto the new tree, a delete removes its
document if it is still there. Nothing else is planned again, so nothing that changed nothing, and
nothing a newer tip added, is touched.

```mermaid
stateDiagram-v2
    [*] --> Decided
    Decided --> Planned: planned once, on the write's tree
    Planned --> Settled: no action
    Planned --> Committed: upserts and deletes
    Committed --> Published: push accepted
    Committed --> Replayed: push rejected, remote moved
    Replayed --> Committed: the same actions applied on the new tip
    Settled --> [*]
    Published --> [*]
```

How each kind of write follows it:

- **A commit window's write** carries an upsert or a delete per live event that changed the tree.
  Today an unchanged object inside a write that changed something is replayed with it; F2 drops it.
- **A resync** uses its snapshot's full membership once, to decide: which objects to upsert, and
  which managed documents are orphans the sweep removes under the target's `prune.mode`. The write
  then carries those upserts and those deletes, by identity. Replay applies exactly them and never
  runs the sweep again, so a document a newer tip added (a Git-side addition the snapshot could not
  know about) survives the replay. Today a replayed resync folds its whole membership over the new
  tree, so under `prune.mode: Always` it deletes that addition: F2 closes that too.
- **A save** (a write carrying a `CommitRequest`) keeps an upsert for every object it captured,
  unchanged ones included, and its outcome is settled by the push: `AlreadyPresent` when the push
  confirms there was nothing to add, `Committed` when a replay produced a commit. That is today's
  contract, kept on purpose (decision 9). A save cannot carry an echo: it attaches to a person's commit
  window, and with F1 an applier opens none.

Today the "changes nothing" rule exists for whole resync writes only (`PendingWrite.retained`,
[`commit_executor.go`](../../internal/git/commit_executor.go)). F2 makes it per object, for windows
and resyncs, and leaves saves as they are.

## F3: a resync never decides from a snapshot collected while Git was ahead, or across an apply

A resync mirrors a snapshot of live state, collected at one resource version
(`ResyncRequest.Desired`). When Git is ahead of the cluster, a commit pushed and not yet applied, a
snapshot holds the old state of every object that commit changes. A snapshot whose collection
overlaps an apply holds a mix. Either is a stale picture once the apply has run.

- **Git is ahead of the cluster** while an applier on the branch has a `ForeignCommit`, `Repair` or
  `Refusal` pending, a converge it may be asked for (past S2's initial-snapshot barrier), or an
  attempt out.
- **The apply epoch** is a counter on the branch worker, raised at every send of an attempt and at
  every completion of one.
- **When the watch side starts collecting a snapshot**, it reads both from the worker: whether Git is
  ahead, and the epoch. The `ResyncRequest` carries them.
- **A snapshot is used only if** Git was not ahead when its collection started and the epoch is still
  the one it started at when the worker decides it. Otherwise it is discarded, and a fresh one is
  requested for the same `GitTarget` and scope once Git is no longer ahead (the re-anchor
  `RequestRecheckForGitTarget` drives). The new snapshot is collected after the apply, so it never
  overtakes a live event either.
- **The resync's own fetch is checked too.** A resync fetches the remote before it is planned. When
  that fetch finds a commit the worker did not push, the snapshot is discarded and re-requested after
  that commit is applied.
- **A heal resync that would steal a commit window** (today parked while a window is open) is
  discarded and re-requested once the window is idle. No snapshot is ever parked.
- **A `CatchUp` to adopt does not count as Git being ahead**: it applies objects the cluster already
  runs.
- **A branch with no trigger never waits**: nothing applies its commits.
- **A `GitTarget`'s initial snapshots are exempt**: the first snapshot of each collection it
  watches, until one of it settles (applied, refused or failed). They are the startup baseline,
  and S2 asks no applier for anything before they are in Git, so holding them for an apply would
  wait on itself
  ([decided while building](#decided-while-building), 3).
- **A `GitTarget`'s snapshots are held for at most 5 minutes**, from its first discard. Then a fresh
  snapshot is asked for and used, logged and counted (`stale_snapshots_total{outcome="used"}`), and C2's
  policy applies to what the unapplied commit changed
  ([decided while building](#decided-while-building), 2).
- **Per worker.** Whether Git is ahead, and the epoch, are this worker's own: the applies due on a
  sibling writing the same branch are not consulted
  ([decided while building](#decided-while-building), 1).

A resync is reconciliation, not latency-critical, and with S1 Git is ahead of the cluster for seconds
at a time.

## F4: an object another applier owns is not mirrored into a triggered folder

A folder a trigger applies belongs to that trigger's applier. An object another applier applies
(another `Kustomization`, another `Application`), mirrored into the folder, would then be applied by
this applier too, and two appliers applying one object fight each other.

- **The watch side reads the owner from the raw object**, before sanitize strips it: Flux's owner
  labels (`kustomize.toolkit.fluxcd.io/name` and `/namespace`), Argo CD's tracking annotation
  (`argocd.argoproj.io/tracking-id`, which names its `Application`). It stamps the owner on the live
  event and on each snapshot item.
- **The worker compares it with the applier of the event's `GitTarget`'s trigger.** An object owned by
  another applier is excluded on both paths: a live event is not mirrored, and a snapshot item is
  neither upserted nor treated as missing, so the sweep leaves its document alone.
- **Excluded objects are counted and logged**, so the misconfiguration is seen.
- **An object with no owner, or owned by this folder's applier, is mirrored as usual.**
- **A folder with no trigger excludes nothing**: mirroring another applier's objects one way is what
  such a folder can exist for.

## S1: flush, then apply

Today an attempt goes out only on a quiet branch: no open commit window and no pending writes, on
this worker and every sibling writing the same branch. That kept an apply from reverting an edit not
yet published, and it starves: a user who keeps editing holds back a Git-side change for as long as
they type. S1 replaces the wait with a flush:

1. **When an apply is due, the open commit window is closed**, so its edits become a decided write.
2. **Then the worker takes the flush mark**: the last write decided so far, which now includes the
   window's.
3. **An edit decided after the mark stays open.** It is not in the commit the apply carries, so the
   applier's write over it is not mirrored (F1), and a `Repair` puts it back.
4. **The writes up to the mark are published.** Writes decided after it do not hold the send, so
   continuous editing cannot starve an apply.
5. **The apply is sent for the tip that publication produced.** At sending, it checks only that the
   remote is still at that commit.

Every edit is therefore either published before the send, so the apply includes it, or stays open,
so the applier's write over it is not mirrored and a `Repair` puts it back. Nothing is pushed until the
apply ended.

Two states still hold an apply back, as they do today: a commit window held by a `CommitRequest` is
never closed early (a save defines its own commit boundary, and the apply waits for it), and the
worker does not apply while it recovers a missing parent or its checkout is not clean, the two states
in which it cannot say what is published.

```mermaid
sequenceDiagram
    autonumber
    participant U as Person (API)
    participant W as Branch worker
    participant G as Gitea
    participant F as Applier
    participant K as Object (live)

    Note over W: an apply is due
    W->>W: close the open commit window (edit E0 in it), then take the flush mark
    U->>K: edit E1, just after the mark
    K-->>W: E1: an edit, kept open
    W->>G: publish the writes up to the mark (E0), tip C
    W->>F: apply C, which holds E0; push nothing until it ends
    U->>K: edit E2, during the apply
    K-->>W: E2: an edit, kept open
    F->>K: the apply writes C over E1 and E2
    K-->>W: the applier's writes, by its audit facts: not mirrored, Repair pending
    F-->>W: operation completed
    W->>G: E1 and E2 published
    W->>F: flush, then Repair: apply the tip, which holds E1 and E2
    F->>K: E1 and E2 are back
```

### When incoming Git changes are applied

A Git-side push usually reaches the worker through the flush itself, when its push is rejected:

```mermaid
sequenceDiagram
    autonumber
    participant W as Branch worker
    participant G as Gitea
    participant F as Applier

    Note over G: someone pushes B
    W->>G: push the pending writes, expecting the old tip
    G-->>W: rejected: the remote moved
    W->>G: fetch: tip B, a commit the worker did not push, so ForeignCommit is pending
    W->>W: apply the pending writes' actions onto B
    W->>G: push: tip B+1 holds B and the API edits
    W->>F: ForeignCommit: apply B+1
```

The applier is asked once, for the tip that holds both sides (`applyInbox.observe` marks the fetch as
foreign; `sendAttempt` puts `ForeignCommit` before every other reason). Applying B on its own first
would revert the pending API edits on the cluster, need a second apply for the `Repair`, and show a
flicker in between: a `Deployment` whose template an edit touched rolls out to B's value and back.
Waiting costs one push. F1 and F2 make sure the actions applied in step 4 are only the API's, never a
stale picture that reverts B.

## S2: `CatchUp` only to adopt and to converge, the same for both appliers

With the flush guarding the cluster, an apply after every push of the worker's own protects nothing.
What is left is ownership: **an applier prunes only what it applied.** Flux deletes only objects that
carry its owner labels and are in its inventory; Argo CD prunes only objects that carry its tracking
annotation. Both are stamped by an apply. An object the API creates in an applied folder has neither,
so when Git later deletes its file, the applier leaves it on the cluster, and a later resync writes
it back into Git.

| The API... | Does the applier need an apply? |
|---|---|
| edited an object the applier applied | no: the cluster runs the edit, and the object keeps its owner labels or tracking annotation |
| deleted an object | no: the object is gone, and the next apply prunes nothing |
| **created an object**, including deleting one and creating it again under the same name | **yes**: the new object carries no owner labels and no tracking annotation, even when its content equals what Git holds |

- **Adopt.** A `CatchUp` is pending for an applier when the worker observes a live create (an
  `ADDED` event) in a folder that applier applies, whose newest managers are not an applier's and
  that no other applier owns (F4). It is pending whether or not the create changed Git: a delete and a
  create of the same object in one commit window change nothing in Git and still leave an object no
  applier owns. An object a resync adds to Git (an existing object a new `WatchRule` starts mirroring)
  counts too.
- **Converge.** A `CatchUp` is pending once when the worker starts, and once when a `GitTarget` first
  names the trigger (per `GitTarget` incarnation, by uid).
- **No apply before every initial snapshot is published.** An applier is asked for nothing, for any
  reason (`ForeignCommit`, `Refusal`, `Repair` or `CatchUp`), until every resource collection of
  every `GitTarget` it covers has completed its initial events and the resync they produced is
  published or settled (a refused or failed initial snapshot counts as settled). At startup that is
  the moment the edits made while the operator was down are in Git; for a `GitTarget` that newly
  names the trigger it is the moment its folder holds the cluster. An earlier apply would destroy
  what is not yet mirrored. A `GitTarget` whose watch is `Blocked` holds its applier's requests
  until it is `Streaming`. A reason that comes due before stays pending.
- **Already applied, from the worker's own record.** The worker follows every operation and keeps,
  per applier, the commit the last one that succeeded applied (`status.operation.appliedRevision`,
  recovered on restart). A converge of that commit asks nothing. **An adopt is never skipped** that
  way: the applier may be at the tip and still not own the new object, and re-applying the same commit
  is what stamps it.
- **An empty tip asks nothing**: when the remote does not carry the branch there is no commit to
  apply, and the source reports the missing branch itself. The reason stays pending until there is
  one.
- **Batched by itself.** A pending `CatchUp` is one flag, and one attempt per applier is out at a
  time, so a burst of creates is one apply. `quietPeriod` goes.

```mermaid
flowchart TD
    L["live ADDED event in a folder an applier applies"] --> W{"newest managers an applier's,<br/>or owned by another applier?"}
    W -- yes --> X["not an API create: nothing pending"]
    W -- no --> AD["CatchUp pending: adopt"]
    R["a resync adds an object to Git"] --> AD
    N["the worker starts, or a GitTarget first names the trigger"] --> CV["CatchUp pending: converge"]
    AD --> B{"every initial snapshot of every<br/>covered GitTarget published?"}
    CV --> B
    O["ForeignCommit, Refusal or Repair pending"] --> B
    B -- not yet --> P["stays pending"]
    B -- yes --> K{"converge only, and the applier<br/>already applied the tip?"}
    K -- yes --> NO["asks nothing"]
    K -- no --> F["flush, then apply the tip (S1)"]
```

## Collisions this leaves open

Each needs the **same object** written from two sides within seconds. The **interval** is how close
the two writes must be; the **recovery** is how long the wrong state lasts once it happened.

| | Collision | Interval | Effect | Recovery | Seen |
|---|---|---|---|---|---|
| C1 | An API edit to an object while an apply of it runs | the apply | the cluster runs the applied value; Git is right | heals: `Repair`, seconds | `Repair` on the claim's `status.operation` |
| C2 | An API edit or a save, and a Git-side push to the same object, before the edit is published | until the edit's push | the edit's upsert lands on the push: the API wins for every field of that object, including ones only Git changed | does not heal: the repository's "API wins" rule | the commit |
| C3 | A write by the applier whose audit fact is late or joined other than exactly | the attribution grace | mirrored as an edit under its author, or an unknown one; its content can revert a newer tip's change to the object | does not heal | the attribution metrics |
| C4 | A second edit to the same object before the `Repair` of the first | until the `Repair` | the second event carries the reverted value of the first, and is mirrored as it came: the first edit is lost on both sides | does not heal; Git matches the cluster | the commit |
| C5 | A prune by the applier, decided after the worker learned of a newer tip that adds the object back | the apply | the delete is mirrored and applied onto the re-add | does not heal | the commit |
| C6 | A mutating webhook or defaulting adds fields during an apply that Git does not hold | none | not mirrored (F1); a later resync mirrors them | not needed: the cluster runs them | the resync's commit |
| C7 | A server-side apply that sends an unchanged object, just after a person wrote it | the apply | the API server answers with the person's version, its fact names the applier, and the person's edit can be taken for the applier's write | does not heal | not distinguishable |
| C8 | A resync's sweep deletes a document whose object is gone from the cluster, and a Git-side push edits that document before the delete is published | until the delete's push | the delete is applied onto the edit: the cluster's state wins, as `prune.mode` asks | does not heal | the commit |

C2 and C8 are policies, not races. C3, C4, C5 and C7 each need a coincidence on one object around an
apply.

## What it promises

- **P1.** A write by the applier never reverts a Git-side push: F1 keeps it out, and F2 drops an
  object that changes nothing. The exceptions are a write whose fact is late or weakly joined (C3)
  and a prune racing a re-add (C5).
- **P2.** A resync never decides from a snapshot collected while Git was ahead of the cluster, or
  across an apply (F3).
- **P3.** A replay applies only the actions its write decided: it never sweeps again, so a document a
  newer tip added survives it (F2).
- **P4.** An API edit is mirrored, except an edit to an object another applier owns (F4), and one an
  unchanged server-side apply's fact takes over (C7).
- **P5.** An API edit an apply overwrote is put back on the cluster by a `Repair`: every edit is
  either in the commit the apply carries, or stays open until one that holds it ended (S1). A late
  write of the applier's costs at most one apply too many.
- **P6.** An object the API creates in a folder an applier applies, or deletes and creates again, is
  adopted by that applier, Flux and Argo CD alike, so a later Git-side delete prunes it (S2).
- **P7.** No applier is asked for anything before every initial snapshot of the `GitTarget`s it
  covers is published, so edits made while the operator was down are mirrored first (S2).
- **P8.** An object another applier owns is never mirrored into a folder a trigger applies (F4).
- **P9.** A save's outcome is settled by the push, as the CommitRequest contract says (decision 9).

## Decided while building

The build departed from the plan above in thirteen places, decided between 2026-10-20 and 2026-10-28.
The three that judged writes by `managedFields` or kept a record of reverted fields no longer hold
since #554, and are left out:

1. **Siblings do not count for F3.** Whether Git is ahead, and the apply epoch, are per worker: an
   apply due on another worker writing the same branch does not hold this worker's resyncs. This
   settles the first question the plan left open.
2. **F3 holds off a `GitTarget`'s resyncs for at most 5 minutes**, from the first snapshot it
   discarded. Then the next snapshot is used, logged and counted
   (`stale_snapshots_total{outcome="used"}`), and C2's policy, API wins, applies to what the
   unapplied commit changed. A resync asked for again forever would leave drift unmirrored for as
   long as an apply fails. This settles the second open question.
3. **A collection's initial snapshot is exempt from F3.** The
   plan counted a pending converge as Git being ahead, while S2's barrier held every apply,
   converge included, until the initial snapshots were published: each waited for the other, at
   startup and when a `GitTarget` first names a trigger. The initial snapshots are the startup
   baseline, so they are decided as they arrive. The exemption is tracked per collection on the
   watch side: a snapshot is initial until a snapshot of its collection settles (applied, refused or
   failed; a discarded or superseded one does not settle), and the barrier is every collection of
   the `GitTarget` settled with no resync of it left to publish. A latch per `GitTarget`, read from
   whether its streams were `Streaming`, counted a `GitTarget` declared before its `WatchRule`'s
   collection was planned as done; its real initial snapshot was then discarded, and never asked
   for again while the converge it waited on could not complete.
4. **The prefetch is removed**, with `FluxTrigger` `status.source.prefetch`. The plan kept it only
   if it still shortened the flush; it does not.
5. **A held `GitTarget` is asked for a fresh snapshot when the 5 minutes run out**, on the applier
   timer, rather than when the next stale snapshot happens to arrive.
6. **A folder an applier applies is created before it is applied.** The plan's converge on first
   naming asked Argo CD to sync a folder nothing had been mirrored into yet; Argo CD retried the
   missing path for minutes, which held every later apply of that `Application`. A resync of a
   `GitTarget` naming a trigger, into a folder the branch does not hold, commits the bootstrap
   files even with no object. Whether the folder exists is read from HEAD's tree; nothing parses
   its content.
7. **A `GitTarget` with no planned collection has not settled its initial snapshots.** It counted as
   settled with nothing to deliver, so a converge went out before its `WatchRule`'s collection was
   planned (a CRD not discovered yet). It now holds its applier, as a `Blocked` watch does.
8. **A Flux source that fetched another commit is a hint to look.** With no receiver, a converge
    decided before a Git-side push kept asking for a commit the `GitRepository` no longer served,
    backing off, until the worker's own push or the refresher found the move. The `RequestFailed`
    now carries the revision the source holds, and the worker looks at the remote as at a push
    notice.
9. **There is no heal resync.** The plan discarded a heal that would close an open window, and
    asked for it again once the window was idle. Nothing produces one: every resync the watch plane
    sends is a replay, which finalizes the window. The `Heal` flag, its discard and its window-idle
    re-request are removed, with the tests that drove a heal by hand.
10. **The flush covers the sibling workers** (superseded: one worker now writes a repository
    branch, through one `GitProvider`, so there are no sibling workers; see
    [`architecture.md`](../architecture.md#git-write-architecture)). The plan removed sibling quietness, and S1
    flushed only the sending worker. A sibling sharing the trigger then kept its unpublished edit while the apply
    reverted it on the cluster, and mirrored the revert, having sent nothing and holding no apply
    window (found in review). When an apply comes due, the worker asks each sibling to flush up to a
    mark of its own and sends once all have; workers share what they observe of the branch, so the
    attempt is sent for the tip that holds the siblings' writes. A sibling's push is foreign to the
    others, as it was when they found it by a fetch: its appliers may apply another cluster. A
    sibling's edit made while the apply runs stays unprotected, as it was before this change.

## References

- [`apply-trigger.md`](apply-trigger.md): `Repair`, `CatchUp`, the flush, and the
  startup baseline.
- [`gittarget-branch-worker-pending-writes.md`](gittarget-branch-worker-pending-writes.md): decide,
  `advance`, materialize, and replay.
- [`../spec/commitrequest-design.md`](../spec/commitrequest-design.md): the save contract F2 keeps.
- [`../spec/reconcile-via-watchlist-mark-and-sweep.md`](../spec/reconcile-via-watchlist-mark-and-sweep.md):
  the resync and its sweep.
- [`internal/git/applier_writes.go`](../../internal/git/applier_writes.go): who wrote a version, and
  the `Repair` rule.
- [`internal/git/apply_hold.go`](../../internal/git/apply_hold.go): no push while an apply runs.
- [`internal/git/commit_executor.go`](../../internal/git/commit_executor.go): planning a write.
- [`internal/git/resync_flush.go`](../../internal/git/resync_flush.go): the resync.
- [`internal/git/apply_trigger.go`](../../internal/git/applier_claim.go): the flush and `CatchUp`.
- [`internal/git/apply_epoch.go`](../../internal/git/apply_epoch.go): stale snapshots (F3).
- [`internal/git/apply_ownership.go`](../../internal/git/apply_ownership.go): another applier's
  objects (F4), and adopt.
- [`internal/git/branch_worker.go`](../../internal/git/branch_worker.go): `PushCooldown`,
  `afterFailedPush`, `replayOntoRemote`.
- [`test/e2e/bi_directional_push_race_e2e_test.go`](../../test/e2e/bi_directional_push_race_e2e_test.go):
  scenario E1.
