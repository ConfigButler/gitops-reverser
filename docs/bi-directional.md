# Bi-directional GitOps

GitOps Reverser writes live cluster state to Git. Flux, Argo CD and folder-apply apply Git to the
cluster. This page covers the one setup where the two meet on the same folder, so that a resource can be changed
from either side: who decides what, which states the system moves through, and what stays exposed.
The complete setups are [bi-directional GitOps with Flux](bi-directional-flux.md),
[with Argo CD](bi-directional-argocd.md), and
[with folder-apply](bi-directional-folder-apply.md), GitOps Reverser's own applier.

## Do you need any of this?

Only when Flux, Argo CD or folder-apply applies a folder that GitOps Reverser also writes. Every other setup is
ordinary GitOps and needs nothing from this page.

| Your setup | What you configure |
| --- | --- |
| GitOps Reverser mirrors a folder that nothing applies: an audit trail, a backup, the start of a repository | A `GitTarget` and its watch rules |
| Flux or Argo CD applies other folders or other repositories, next to GitOps Reverser | Nothing. Flux and Argo CD stay exactly as they are |
| Flux or Argo CD applies a folder that GitOps Reverser writes | An applier claim, as this page describes |

```mermaid
flowchart TD
    Q1{"Does Flux or Argo CD apply a folder<br/>that GitOps Reverser writes?"}
    Q1 -->|no| ONEWAY["One-way. Mirror only, or GitOps as usual beside it.<br/>Nothing on this page applies"]
    Q1 -->|yes| Q2{"Does the GitTarget name an applier claim?"}
    Q2 -->|yes| BI["Coordinated folder.<br/>GitOps Reverser decides when it applies"]
    Q2 -->|no| EXPOSED["Uncoordinated shared folder.<br/>Works, and the applier can revert live edits"]

    style ONEWAY fill:#e8f5e9,stroke:#43a047
    style BI fill:#e8f5e9,stroke:#43a047
    style EXPOSED fill:#fff3e0,stroke:#ff9800
```

Everything bi-directional is opt-in and off by default: the applier claims, the push receiver,
`onRefusal: Reapply`, the chart's `applierAccess` grants, and the `KubeProvider`'s
`allowedApplierClaims`, which an applier claim needs to hold an applier at all, with `applierNamespaces`
naming where it may live, such as `flux-system` or `argocd`. A `GitTarget` without `spec.applierClaimRef` never reads,
patches or syncs anything of Flux's or Argo CD's, and neither does an applier claim no `GitTarget` names, so
a `Kustomization` keeps its interval and an `Application` keeps automated sync.

Naming an applier claim makes the `GitTarget`'s folder
[coordinated](definitions.md#applying-back). This describes the setup; `ApplierClaimReady`
reports whether the applier claim is ready.

**An uncoordinated shared folder works, and is exposed.** The applier keeps its own schedule,
and that schedule cannot see the edits GitOps Reverser has not pushed yet
([why](#why-the-applier-cannot-decide-for-itself)). An apply at the wrong moment reverts a live edit,
and GitOps Reverser then commits the revert as the applier's change. With Argo CD's
`selfHeal: true`, a live edit is reverted within a second, before it can reach Git at all. If you
run a shared folder this way, keep [controller bookkeeping out of Git](#keep-controller-bookkeeping-out-of-git),
and consider [split ownership](#the-split-ownership-alternative) for the fields both sides change.

## How it works

GitOps Reverser decides when the cluster is applied from Git. Flux or Argo CD keeps fetching,
rendering, applying, pruning and reporting health, and applies when GitOps Reverser asks. Three
things set that up:

1. **An applier claim holds the applier.** A `FluxClaim` holds a Flux `Kustomization`, an
   `ArgoCDClaim` an Argo CD `Application`, a `FolderApplyClaim` asks a `FolderApplier`, and the
   `GitTarget` names the applier claim in `spec.applierClaimRef`. An applier claim acts only while an
   eligible `GitTarget` names it: one in its namespace, admitted by its `KubeProvider`s, that writes the
   repository and branch the applier applies.
2. **The applier's own schedule is off.** The `FluxClaim` keeps its `Kustomization` suspended;
   the `ArgoCDClaim` keeps its `Application`'s automated sync off. A `FolderApplier` has none.
3. **The Git host's push webhook reaches GitOps Reverser**, so a Git-side push is applied in
   seconds. See [telling GitOps Reverser that somebody else pushed](#telling-gitops-reverser-that-somebody-else-pushed).
4. **The source cluster sends its audit events**, at `RequestResponse` level for the types the folder
   holds. They say who made each write, and which writes are the applier's. Until the first one arrives on the `KubeProvider`'s
   route, the `GitTarget` is `ApplierClaimReady=False`, reason `AuditRequired`, and nothing is applied.
   See [applying a folder back needs `RequestResponse`](attribution-setup-guide.md#applying-a-folder-back-needs-requestresponse).

![Bi-directional setup: a GitTarget mirrors the cluster into a branch, and an ArgoCDClaim (or a
FluxClaim) holds the Argo CD Application that applies the same folder, so it syncs only when GitOps
Reverser asks; a GitReceiver picks up pushes made in Git](images/config-bi-directional.excalidraw.svg)

```mermaid
flowchart LR
    subgraph CLUSTER["Kubernetes cluster"]
        API["Kubernetes API"]
        REV["GitOps Reverser"]
        APP["Applier<br/>Flux Kustomization<br/>or Argo CD Application"]
    end
    GIT[("Git branch")]
    HUMAN(["Somebody pushes to Git"])

    API -->|"watch event"| REV
    REV -->|"commit, then compare-and-swap push"| GIT
    HUMAN --> GIT
    GIT -->|"push webhook"| REV
    REV ==>|"apply request"| APP
    APP -->|"fetch and apply"| API

    style REV fill:#e8f4fd,stroke:#2196f3
    style APP fill:#fff3e0,stroke:#ff9800
```

The two appliers get the same contract by different means:

| | Flux | Argo CD |
| --- | --- | --- |
| Held by | A `FluxClaim` | An `ArgoCDClaim` |
| Kept from applying on its own by | `spec.suspend`, which the applier claim owns | `spec.syncPolicy.automated.enabled: false`, which the applier claim owns, unless the `ApplicationSet` that generated the `Application` owns it |
| One apply is | A resume for one reconcile, then a suspend | A sync operation pinned to the commit |
| When it is asked to apply | [The same four reasons](#when-gitops-reverser-asks-for-an-apply), `CatchUp` included | The same four reasons |
| The tool's own push webhook | Removed: GitOps Reverser's receiver replaces it | May stay: with automated sync off it only compares |
| A human override | `flux resume` applies once; it is suspended again within a minute | Sync applies; GitOps Reverser waits for it to end. Automated sync switched on is switched off again within a minute |
| Handing it back | Delete the applier claim, or stop naming it from every `GitTarget`: the `Kustomization` is resumed, or stays suspended if it was before | Delete the applier claim, or stop naming it from every `GitTarget`: automated sync is as it was before, unless an `ApplicationSet` or another field manager owns the switch by then, which keeps their value |
| Complete setup | [Bi-directional GitOps with Flux](bi-directional-flux.md) | [Bi-directional GitOps with Argo CD](bi-directional-argocd.md) |

**folder-apply needs no holding.** A `FolderApplier` applies only when a `FolderApplyClaim` asks, so there is
no schedule to switch off, no override by hand, and nothing to hand back. It gets the commit's files in the
request, and its answer lists what it wrote, which tells its writes from edits. The reasons to apply, the
flush before one and the hold during one are the same. See
[bi-directional GitOps with folder-apply](bi-directional-folder-apply.md).

## Why the applier cannot decide for itself

An apply is safe only when nothing live is missing from the commit it applies. Between an edit and
its push, the edit is live in the cluster and absent from Git: it sits in an open commit window or
in the branch worker's pending writes. An apply at that moment writes Git's older value over it,
GitOps Reverser mirrors that revert faithfully, and the edit is gone.

Only GitOps Reverser can see the pending edits, so every trigger the applier runs by itself is an
apply nobody checked:

- **A Git-host webhook into the applier** fires on every push, GitOps Reverser's own included. Two
  API edits a few seconds apart are enough for the first commit to be applied over the second edit.
- **Argo CD's automated sync** syncs every commit it has not synced yet, and every push GitOps
  Reverser makes is one. Two to three minutes after each push (`timeout.reconciliation`, 120s plus
  jitter), the `Application` is synced over whatever is pending. `selfHeal: false` does not change
  that.
- **Flux's intervals** apply on every reconcile, whatever woke it: on the interval, on a new
  artifact, on a controller restart.

None of these can be filtered from outside. They are switched off, and GitOps Reverser makes the
requests instead.

## Flush, then apply

Every apply GitOps Reverser asks for goes out after a **flush**. When an apply comes due, the branch
worker closes the open commit windows whose edits the apply would overwrite, so their edits become
decided writes, and takes the **flush mark**: the last write decided so far. A window holds edits the
apply overwrites when the applier applies an object it writes, in the tip or in the commit it applied
last: a pruning apply deletes what that commit held and the tip no longer does. The repository's
dependency graph says which objects each applier applies. A window of a folder the applier does not
apply stays open. When the graph cannot say (the repository does not declare the applier, what it
applies reaches something the graph does not model, or the commit it applied last is not known or
cannot be read), every window closes. It publishes the writes up to the mark at once, without
waiting for the push cooldown, and asks for the tip that publication produced. Every edit decided
before the apply is therefore in the commit it applies. When that publication is rejected and lands
on a commit from outside, the tip changes, and so can what the apply overwrites: the windows the
flush left open are looked at again before the apply goes.

Every applier with an apply due is asked in one **round**, for that one tip. Until each of them
reports that its apply ended, the branch worker **holds**: it pushes nothing to the branch. Commit
windows still close and commit into the checkout, and a commit somebody else pushes is still fetched;
both wait, and so does the next round. So nothing GitOps Reverser writes reaches the branch while an
apply runs, and an edit made meanwhile is never in the commit the applier applies. A hold ends after
5 minutes at the latest, when an operation is `Unresolved`; that applier is then asked for nothing more
until its apply ends, and the pushes resume. A `CommitRequest` made during an apply is reported
`Committed` after it, once its commit is pushed.

folder-apply is asked before any of this when somebody pushed, and needs no flush: it writes over no edit
([the promise of each applier](#what-each-applier-does-with-an-edit)). With Flux or Argo CD on the same branch, the order
is folder-apply, the flush, and then the others.

With Flux and Argo CD, an edit decided after the mark does not hold the apply back. It stays open, so the applier's write
over it is not mirrored, and asks for a `Repair` ([the life of an apply](#the-life-of-an-apply)). A
user who keeps editing therefore never holds a Git-side change back for as long as they type.

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Due: a reason is pending, past its backoff
    Due --> Flushing: the open commit window is closed, the flush mark taken
    Flushing --> Sent: the writes up to the mark are published
    Sent --> [*]: the operation is followed to its end; nothing is pushed until then
    note right of Flushing
        An edit decided after the mark stays open
        until an apply that holds it ends; it does not hold the send
    end note
```

Three states still hold an apply back, because in them no flush can be made: a commit window a
[`CommitRequest`](configuration.md#commitrequest) holds (a save defines its own commit boundary, and
the apply waits for it), a missing parent branch being recovered, and a checkout a failed write left
dirty. In the last two the branch worker cannot say what is published.

A foreign commit is applied after the same flush. A push webhook makes the branch worker fetch the
commit at once, without touching its checkout, and ask the dependency graph what it changes: the
appliers whose deployers it reaches are asked to apply it, and so is every applier no claim holds,
which applies every revision the moment it arrives. What an applier applies comes from its declaration
in the repository, or, when the repository declares none, from the object its applier claim read in the
cluster. When that object changed since its last apply, the next apply prunes what the object before
applied, which no commit records, so it closes every window. The open windows whose edits one of those
appliers would overwrite, before the commit or after it, close at once, and so do the windows whose
plan the commit changes; the others stay open. A commit that cannot be fetched or that the graph
cannot follow closes every window and asks every applier. Without a webhook, the flush's own push is
rejected and its fetch finds the commit: the appliers it reaches are asked the same way, and the
flush closes the windows their applies overwrite, in the new tip or in the commit each applied last.
Either way the pending writes are applied onto the foreign commit and pushed, and each applier is
asked once, for the commit that holds both sides. It is never asked for the foreign commit on its own
first. The applied commit holds the API side's values, so applying it reverts nothing:

```mermaid
sequenceDiagram
    actor Bob as Git-side author
    participant Git
    participant Rev as GitOps Reverser
    participant App as Applier
    participant API as Kubernetes API

    Note over Rev,API: Alice's edit W is live, in an open commit window
    Bob->>Git: push F
    Git-->>Rev: push webhook: the branch is at F
    Rev->>Rev: fetch F, close the windows F's applier would overwrite, replay W onto F
    Rev->>Git: compare-and-swap push F + W
    Rev->>App: apply request: commit F + W, reason ForeignCommit
    App->>API: apply F + W
    Note over API: W's objects already hold W's values,<br/>so only Bob's change lands
```

## What each applier does with an edit

| | folder-apply | Flux and Argo CD |
| --- | --- | --- |
| Somebody pushes while an edit waits for its commit | The push is applied first, merged with the edit in the cluster. Then the edit goes to Git | The edit goes to Git first, merged with the push there. Then the commit is applied |
| An edit is made during an apply | It stays, also for a moment | The apply can write the older value over it, until the `Repair` |
| The API server refuses a push and an edit together | Git never holds the two together: the push to that object is taken back, and the edit follows | Git holds the two together until the apply fails, and then the object goes back to the version in the cluster |
| A push deletes an object with an edit that is not in Git | The object stays and its file comes back ([why](future/merge-while-applying-plan.md#a-push-deletes-an-object-that-somebody-edited)) | The object is deleted |
| A `Secret` | The same as any other object | Written whole, so an edit or a push can be lost |

The exceptions for folder-apply are [in the spec](spec/merge-edits-by-field.md#what-folder-apply-can-still-write-over).

## When GitOps Reverser asks for an apply

| Reason | When | Which applier |
| --- | --- | --- |
| `ForeignCommit` | The branch gained a commit GitOps Reverser did not push | The appliers whose deployers the commit reaches; every applier when the commit cannot be followed |
| `Refusal` | An edit was refused and the target has `onRefusal: Reapply` | The refusing target's applier |
| `Repair` | An apply by Flux or Argo CD reverted an API edit made after the flush; Git kept the edit | That applier |
| `CatchUp` | To **adopt**: the API created an object in a folder the applier applies, or a resync added an object to Git. To **converge**: once when the operator starts, once when a `GitTarget` first names the applier claim, and, only when the applier claim sets `spec.catchUpAfter`, that long after a push of GitOps Reverser's own | To adopt, that folder's applier; to converge, every applier on the branch at start, the newly named one, or the one left behind |

The same rule holds for a Flux `Kustomization` and an Argo CD `Application`. The two differ only in
how an apply is carried out, never in when one is asked for. folder-apply needs no `Repair`. It adopts an object once
that is in Git, where the others are asked when its creation is seen.

**An API edit asks for no apply.** The cluster already runs the edit, and the object keeps the owner
labels or tracking annotation an earlier apply stamped on it. GitOps Reverser's own pushes leave
nothing pending either.

Only the applier's own state stays behind: a `Kustomization`'s `status.lastAppliedRevision`, or an
`Application`'s last sync, names the commit before the push. If something reads that, such as a
commit status or a step that publishes what was applied, set `spec.catchUpAfter` on the applier claim.
Otherwise leave it at `0s`: every apply closes the open commit windows it could overwrite, so
somebody's save can lose its message, and an edit made while it runs is reverted until the repair.

**A create is adopted.** An applier prunes only what it applied: Flux deletes only objects that
carry its owner labels and are in its inventory, and Argo CD prunes only objects that carry its
tracking annotation. Only an apply stamps them. An object the API created carries neither, even when
its content equals what Git holds, so when Git later deletes its file the applier leaves it running,
and a later resync writes it back into Git. A live create (an `ADDED` event whose newest field
managers are not an applier's) in a folder an applier applies therefore leaves a `CatchUp` pending,
and so does deleting an object and creating it again under the same name. An adopt is never skipped
as already applied, because applying the same commit again is what stamps the object. A burst of
creates is one apply: a pending `CatchUp` is one flag, and one attempt per applier is out at a time.

**A converge asks nothing when it is already done.** The branch worker keeps, for each applier, the
commit its last successful operation applied, and recovers it on restart from the applier claim's
`status.operation`. A converge of that commit asks nothing.

**No apply before every initial snapshot is published.** An applier is asked for nothing, for any
reason, until every resource collection of every `GitTarget` it covers has a settled snapshot
(applied, refused or failed) and the branch worker holds no resync of that `GitTarget` still to
publish. At startup that is the moment the edits made while the operator was down are in Git; for a
`GitTarget` that newly names the applier claim, the moment its folder holds the cluster. An earlier apply
would revert what is not mirrored yet. A `GitTarget` with no collection planned yet (its
`WatchRule` not resolved, or a CRD not discovered) and one whose watch is `Blocked` hold their
applier back the same way. A reason that comes due before stays pending, and so does one while the
remote does not carry the branch, because there is no commit to apply.

**The folder exists before it is applied.** A resync of a `GitTarget` that names an applier claim, into a
folder the branch does not hold yet, commits the folder's bootstrap files (`README.md`, and
`.sops.yaml` with encryption) even when there is no object to write: Argo CD
retries a sync of a missing path for minutes, and Flux fails it. The bootstrap files are never
deleted, so the folder outlives its last resource.

Several `GitTarget`s may name one applier claim, for a `Kustomization` or `Application` whose path covers
several folders: the applier is asked once for all of them.

## Objects another applier owns

A coordinated folder belongs to its applier. An object that another applier owns
is not mirrored into it: a live change to it is not mirrored, and a resync neither writes it nor
removes its document, even under `prune.mode: Always`. Mirrored, it would be applied by this applier
too, and two appliers applying one object fight each other.

The owner is read from the object before its bookkeeping is stripped: folder-apply's
`configbutler.ai/folder-applier` annotation, or else Flux's `kustomize.toolkit.fluxcd.io/name` and
`kustomize.toolkit.fluxcd.io/namespace` labels, or else Argo CD's `argocd.argoproj.io/tracking-id`
annotation. Each excluded object is logged once and counted in
`apply_ownership_conflicts_total`. An object no applier owns, or one the folder's own applier owns,
is mirrored as usual. A folder with no applier claim excludes nothing: mirroring another applier's objects
one way is what such a folder can exist for.

## The life of an apply

An apply is an **operation**, recorded on the applier claim's `status.operation` before the applier is
asked, so a restarted operator finds it and follows it to its end:

```mermaid
stateDiagram-v2
    [*] --> Due: ForeignCommit, Refusal, Repair or CatchUp
    Due --> Due: held back, or the tip moved before the request, decide again
    Due --> Requested: flushed, decision still holds, operation recorded
    Requested --> Running: the applier is seen working on it
    Running --> Settling: Flux only, applied and suspended again
    Running --> Succeeded
    Running --> Failed
    Settling --> Succeeded
    Settling --> Failed
    Requested --> Unresolved: not completed in 5 minutes
    Running --> Unresolved
    Settling --> Unresolved
    Unresolved --> Succeeded
    Unresolved --> Failed
    Failed --> Due: after the applier's backoff
    Succeeded --> Due: the applier wrote over an edit it did not hold (Repair)
    Succeeded --> [*]
```

`Due` lives only in the branch worker's memory: an apply it means to ask for, and nothing shows it
until it is asked. It is held back by the applier's backoff, by the
[initial-snapshot rule](#when-gitops-reverser-asks-for-an-apply), and by the three states in which
[no flush can be made](#flush-then-apply). Every other state is `status.operation.phase`. While an
operation is in flight (`Requested`, `Running`, `Settling` or `Unresolved`), the applier is asked
nothing else.

- **Just before it asks, GitOps Reverser checks the decision again**: the commit is still the branch
  tip, each `GitTarget` still names this applier claim on this branch, is still admitted by its
  `KubeProvider`s, and, for a `Refusal`, still consents; and the applier claim still holds the applier.
  When any of that changed, it asks nothing and decides again, after a new flush. It never asks for
  something weaker than what it was told.
- **Nothing is pushed while it runs.** The branch worker holds the branch's pushes from the round's
  request until every applier in it reports the end of its apply, for 5 minutes at most
  ([flush, then apply](#flush-then-apply)).
- **A write by the applier is never mirrored.** The audit fact of each write names who made it. A
  write whose fact was joined on the object's own uid and version (uid alone for a create or a
  delete), and names the user the applier writes as, is the applier's: its content is from a commit
  Git holds already. Mirrored, it would carry the applied commit's values onto a newer tip and
  revert a Git-side push. A fact found any other way (by version alone, by name, or by a
  collection's scope) names the author of the commit, and the write is mirrored. So is a write whose
  fact did not arrive within the attribution grace.
- **An edit the apply writes over is repaired, with Flux and Argo CD.** An edit made while an apply runs is not in the
  commit it applies, so the applier writes the older value over it on the cluster. GitOps Reverser
  sees the order: an edit, then a write by the applier, in that object's watch. Git keeps the edit,
  and a `Repair` applies the tip that holds it, once the hold ends. An edit stays open until an
  apply of a commit that holds it has ended, so a write by the applier that the watch delivers late
  still asks for a `Repair`: it costs one apply too many at most, never an edit.
- **A second edit to the same object before the `Repair` keeps the first.** Somebody edits field
  `a` while an apply runs, the applier writes the old `a` back, and somebody edits field `b` before
  the `Repair` has written the object. That event carries the old `a`, and only `b` changed in it, so Git
  gets `b` beside the new `a`, and the `Repair` applies both. Two edits of one field are another matter: the
  second wins, and a list that does not merge by item, such as `args`, is one field. An object that is
  written whole, such as an encrypted `Secret`, loses the first edit: the log line `An edit may be lost`
  names the object and both authors, and `apply_edits_possibly_lost_total` counts it
  ([why audit cannot save it](facts/second-edit-before-a-repair.md)).
- **A failed operation is decided again from scratch**, after that applier's own backoff (2 seconds
  doubling to 5 minutes), after a flush, at the tip as it is then.
- **An operation still in flight after 5 minutes is `Unresolved`.** It is still followed, nothing
  ends it by timer, and nothing more is asked of that applier until it completes.

A request asks; it never reports that the apply happened. Requests run off the publication path,
and a failed one never fails a publication that succeeded. Read the applier's own status for what
it applied.

## Telling GitOps Reverser that somebody else pushed

GitOps Reverser learns that the branch moved in four ways, and each feeds the same decision:

| Signal | Latency | Configure |
| --- | --- | --- |
| A push webhook from the Git host | Seconds | A `GitReceiver`, which wakes every `GitProvider` whose `spec.url` a delivery names |
| A rejected compare-and-swap push | At the next publication | Nothing: it is how every push works |
| A Flux `GitRepository` that fetched another commit than the one asked for | At the next apply attempt | Nothing: the branch worker then looks at the remote, as for a push webhook |
| The periodic refresh | Within `--git-refresh-interval` (`10m`) plus the 5-minute reconcile tick | Nothing: on by default |

To serve the receiver:

1. Set the chart's `servers.receiver.enabled: true`, which passes `--receiver-bind-address=:9292`
   (`servers.receiver.bindAddress`). The chart adds a `<release>-receiver` `Service`. The listener is
   plain HTTP; expose it to your Git host with an Ingress or Gateway route that terminates TLS, the
   way Flux's `webhook-receiver` is exposed.
2. Create a Secret with the webhook secret under the key `token`. It is the key a Flux `Receiver`
   Secret uses, so an existing one can be copied over.
3. Create a `GitReceiver` in the Secret's namespace, naming the Secret and the host's `type`:
   `github`, `gitlab`, `gitea`, or `generic-hmac` for a relay of your own. No `GitProvider` names
   it: a delivery wakes every provider, in any namespace, whose `spec.url` names the repository the
   delivery reports, so a GitHub App or an organization webhook needs one `GitReceiver`.
4. Read the path from the `GitReceiver`'s `status.webhookPath` and register
   `https://<your route><path>` as a push webhook with the same secret:

   ```bash
   kubectl get gitreceiver platform -n team-a -o jsonpath='{.status.webhookPath}'
   # /git-push/3f9a…c41e
   ```

   The path is derived from the token, as a Flux `Receiver` path is. A wrong path and a wrong
   secret both answer `404`; the operator's log says which. Rotating the token moves the path.
5. Push, and check the `GitBranch`: `status.lastPushNoticeAt` is set once a delivery reached
   it, even if the look it caused could not read the remote. Still absent means the host does not
   reach the receiver, the delivery names the repository by a URL other than the provider's
   `spec.url` (such as an SSH alias), or no branch worker writes the branch because no `GitTarget`
   references the `GitBranch`; the [delivery metric](configuration.md#gitreceiver) tells these apart.

A delivery is only a hint. It wakes the branch worker of each `GitProvider` whose repository and
branch it names, and GitOps Reverser reads the branch's ref advertisement and
decides from what the remote says, so a late delivery, a duplicate, or one for its own push applies
nothing it should not. When it cannot tell whether a commit is its own, it treats it as foreign. The
[configuration reference](configuration.md#gitreceiver) has every field.

**A push never triggers a cluster snapshot.** The cluster still holds the values from before the
push, so a snapshot would publish them over the incoming change.

## When both sides edit the same object

**Both changes stay, and where both sides changed one field, the API side wins.** In a folder that is applied back,
a write carries the fields its author changed: the difference between the object before and after the edit, as the
watch delivered both. Every other field stays as Git has it.

When a push is rejected because somebody else pushed first, the branch worker fetches the new tip, puts every pending
write onto it again, and pushes. An edit that changed nothing writes nothing.

When the API server refuses the two changes together, such as a pushed `minReplicas: 5` and an edit to
`maxReplicas: 3`, the object goes back to the version in the cluster, in a commit that names the fields it dropped.
`apply_merged_objects_total` counts that. It needs an applier that names the object it could not write, and a
`GitTarget` that may be written: while one is suspended, Git keeps the refused object, and its applies fail until
somebody corrects it or the `GitTarget` is resumed
([every case](spec/merge-edits-by-field.md#when-the-api-server-refuses-the-two-together)).

The whole object is still written, and wins over a push that was not applied yet, when GitOps Reverser does not know
the version before the edit (after a start, or for a new object), for an encrypted object, and in a folder that is only
mirrored. [How an edit merges](spec/merge-edits-by-field.md) has the rules for lists and maps, and the full list of
exceptions.

### What a write does to the file

The writer edits fields in place within the existing document, so what matters is which fields
change rather than which files:

| In the file | What a write does to it |
| --- | --- |
| A field the edit changed or added | Set to the live value |
| A field the edit removed | Removed, with everything in it |
| Any other field | Left as Git has it. Where the whole object is written: set to the live value, or removed when the live object does not have it |
| Comments, key order, other documents in the file | Preserved |
| An edit that cannot be placed safely | Refused, and the file is left untouched |

In a kustomize layout, the edit is projected back through the build first, and only the fields that
document is responsible for are touched. An edit the projection cannot place is refused.

**An example.** Alice changes `replicas` through the API while Bob changes `image` in Git on the same object. Git gets
Alice's `replicas` beside Bob's `image`, and the apply of that commit brings both to the cluster.

### The split-ownership alternative

Hand a field to one side instead. Argo CD's `ignoreDifferences` with `RespectIgnoreDifferences=true`
in `syncOptions`, and Flux's `Kustomization.spec.ignore` (kustomize-controller `v1.9.0` and later),
make the applier leave that field alone. The cost is that the field stops being Git-driven on an
existing object: Git seeds it at creation, and later Git edits to it do not reach the object. It
protects no other field from the whole-object replay. The
[source review](facts/gitops-apply-and-field-ignore.md) has the code paths.

## There are no timing guarantees

Committing and pushing takes on the order of a second at best, and the Kubernetes API accepts a
great many changes in a second. Treat a live edit as a change you observe arriving, not a save that
returns a confirmation. Two edits inside one commit window produce one commit holding the later
value, so Git history records the states the worker captured, with gaps between them. When a
specific change has to be confirmed in Git, use a [`CommitRequest`](configuration.md#commitrequest).

## Keep controller bookkeeping out of Git

Argo CD stamps `argocd.argoproj.io/tracking-id` on every non-CRD object it applies, Flux stamps
`kustomize.toolkit.fluxcd.io/` labels and annotations, and a client-side apply writes
`kubectl.kubernetes.io/last-applied-configuration`. None of it is user intent. If it reached Git,
the live object would stop matching the committed file, and every apply would produce a commit.

GitOps Reverser strips all of it before writing, along with `argocd.argoproj.io/installation-id`,
`kro.run/`, `applyset.kubernetes.io/`, `kcp.io/cluster`, and kustomize's build provenance
(`config.kubernetes.io/origin`, `alpha.config.kubernetes.io/transformations`), which Flux requests
for a `kustomization.yaml` with no `resources:`; the rules and reasons are in
[`internal/sanitize/types.go`](../internal/sanitize/types.go). Under `argocd.argoproj.io/` only the
exact tracking keys go: `sync-wave`, `sync-options` and `hook` are user intent that belongs in Git.
That is also why the loop settles: an applied commit GitOps Reverser wrote matches the live object,
so the watch event it produces commits nothing.

**Leave Argo CD on its default `annotation` resource tracking for mirrored paths.** The `label` and
`annotation+label` methods stamp `app.kubernetes.io/instance`, the same label Helm and Kustomize set
for application reasons, so GitOps Reverser cannot strip it, and Argo CD's bookkeeping would reach
your commits.

## Choosing `spec.onRefusal`

A refused edit has no legal destination in Git, so nothing is committed for it, and it stays live
until something applies Git over it.

| Policy | Response to a refused edit | Trade |
| --- | --- | --- |
| `Ignore` (default) | Report the refusal | Recovery is left to a human or a later apply |
| `Reapply` | Ask the target's applier to apply the tip, after a flush | The refused edit is reverted; nothing still waiting to be published is |

`Reapply` needs an applier claim. It fires only for an edit to a document the folder already holds,
never for a write that removes one, and a reverted edit does not clear the refusal: the target
returns to `Ready=True` only after a resync covering the refused scope. The eligibility rules are in
[reverting a refused edit](configuration.md#reverting-a-refused-edit-speconrefusal).

## What is still exposed, and what it costs

Nothing of this section holds for folder-apply, which has [its own list](spec/merge-edits-by-field.md#what-folder-apply-can-still-write-over).

- **An edit made after the flush, while a requested apply runs,** is reverted on the cluster until
  the `Repair`. It keeps its value in Git. It can happen only during an apply GitOps Reverser asked
  for: after a foreign push, a refusal with `Reapply`, a `Repair`, or a `CatchUp`.
- **A `Secret` edited again before that `Repair`** loses the first edit, in Git and on the cluster, and so does any
  other object that is [written whole](spec/merge-edits-by-field.md#when-the-whole-object-is-still-written). GitOps
  Reverser logs and counts it, and does not prevent it
  ([a second edit before a `Repair`](facts/second-edit-before-a-repair.md)).
- **A push that does not fit an edit** is dropped for that object when the API server refuses the two together. The
  object goes back to the version in the cluster, and `apply_merged_objects_total{outcome="fell_back"}` counts it.
  When the applier does not name the object, or the `GitTarget` is suspended, the refused object stays in Git and the
  applies of the folder keep failing: the applier's own status says why.
- **Pushes wait for the apply.** A save made during an apply is committed and reported `Committed`
  only after the apply ends and its commit is pushed.
- **A write whose audit fact is late or missing is mirrored.** If it was the applier's, Git gets a
  commit of what the applier applied, under an unknown author, where the attribution metrics show it.
- **A human** running `flux resume` or pressing Sync applies whenever they do. GitOps Reverser
  suspends a resumed `Kustomization` again within a minute.
- **GitOps Reverser becomes the only path to a deployment.** While it is down, the shared folders
  wait: a push reaches the cluster only through a manual sync or `flux resume`. A graceful stop
  suspends a `Kustomization` it had resumed; after a crash, the apply that was running finishes,
  and the next process suspends it. Monitor the operator the way you monitor the applier.
- **An applier claim may hold any applier its grant reaches.** A grant in `allowedApplierClaims` lets
  every namespace it admits hold a `Kustomization` or `Application` in its `applierNamespaces` whose
  source is the repository its `GitProvider` names. That
  is a delegation by the provider's owner: nothing proves the namespace owns the applier, or may
  write to the repository, since the binding compares URLs.
- **Pending writes live in worker memory.** They do not survive a restart; recovery is a resync of
  the cluster as it is then.
- **Round trips to the Git host are the seconds you wait through.** A foreign push costs a fetch, a
  replay and one push. If your workload is mostly Git-side edits with occasional live changes, you
  are using the tool against its grain. The measured numbers are in
  [`git-roundtrip-ledger.golden`](../internal/git/testdata/git-roundtrip-ledger.golden).

## What the tests prove

Each tool guide lists what its unit and end-to-end tests cover:
[Flux](bi-directional-flux.md#what-the-tests-prove),
[Argo CD](bi-directional-argocd.md#what-the-tests-prove) and
[folder-apply](bi-directional-folder-apply.md#what-the-tests-prove). The bi-directional corner runs against
deployed Flux and Argo CD, each configured as those guides say; `task test-e2e-bi-directional` runs
it, and the [corner specification](spec/e2e-bi-directional-corner.md) describes the setup.

**No spec tests simultaneous writes to one field from both sides**, because the outcome depends on
an arrival order the corner does not control. The replay is covered, and so is the fixed rule that the API
wins; there is [no other policy to choose](what-we-do-not-do.md#choose-who-wins-when-git-and-the-cluster-change-one-field-together).
