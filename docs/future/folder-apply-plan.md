# Plan: folder-apply, an applier in a process of its own

Status: **steps 0 to 4 are built, and it is not for production yet.** [Steps](#steps) says what
comes next. Every known defect has a step, and [steps 5 to 11 and 13](#the-release-gate) are the
release gate.

folder-apply is a third kind of applier beside Flux and Argo CD: GitOps Reverser's own. It applies a
plain or kustomize folder with server-side apply, at the commit the branch worker names, and reports
each write it makes. Each folder is a `FolderApplier`. The operator asks it through a
`FolderApplyClaim`, over HTTP: [how the two talk](folder-apply-protocol.md) has the protocol and
diagrams, and [the name](decision-applier-name.md) its reasons.

## Why

- **The report is the gain.** The applier answers with the `uid` and `resourceVersion` of every
  write, so the branch worker knows which writes are the applier's without an audit fact. Applying
  back then works on a cluster that sends no audit events, which
  [what-we-do-not-do.md](../what-we-do-not-do.md) declines today.
- **It applies the exact commit, through our own render.** No artifact to wait for, no suspend and
  resume to own, and no second renderer that can disagree with the graph.
- **It is fast because it sends fewer requests**: 76 for 75 changed `ConfigMap`s, where Flux sends
  225 ([measured](#speed-and-why-the-request-count-decides-it)). The branch holds its pushes while
  an apply runs, so a faster apply shortens that too.
- **It can say what a commit would change.** Plan mode dry-runs a folder and writes nothing.

It uses Flux's own libraries and rules where Flux has them ([what we take from
Flux](#what-we-take-from-flux)). It is not a Flux clone: no sources, no interval, no drift
correction, no Helm, no `dependsOn`, no hooks, no health checks, no notifications. A team that needs
those keeps Flux, behind a `FluxClaim`.

### What it costs

- **A bug now changes the cluster.** Today the worst outcome of a bad decision is a commit. A wrong
  inventory deletes a workload, so prune is the riskiest code here.
- **A second Deployment, a Service, an image and a protocol** to install, secure, version and scan.
- **A third applier to maintain.** The Flux and Argo CD claims stay.
- **Private keys in the applier**, where decryption is turned on. Never in the process that holds
  the Git credentials.

### What it does not solve

- **Two writers on one object.** An edit made while an apply runs is reverted by that apply, and a
  `Repair` puts it back. A second edit to the object before the `Repair` lands carries the reverted
  value of the first.
- **When to apply.** The flush, the hold and the four reasons stay the branch worker's, as for Flux.
- **What can be applied.** The folder rule stays: the applier applies what GitOps Reverser can
  build.

## Decisions

Taken on 2026-12-14 unless dated otherwise.

| | Decision | Why |
| --- | --- | --- |
| 1 | The ground rule narrows: *the operator never deploys and never works out what an object should be; an applier applies a commit when asked, and GitOps Reverser ships one* | [architecture.md](../architecture.md) says Flux or Argo CD deploys. The operator still does not |
| 2 | [Its own Deployment](#where-it-runs), from its own image, in the same chart, off by default | The only option that separates credentials |
| 3 | The request carries the files the build reads | The applier holds no Git credential, and builds exactly what the graph built. Fetching the commit itself would need a second credential per repository |
| 4 | It applies as its own ServiceAccount, one it impersonates, or a kubeconfig | The operator needs no write access to any cluster |
| 5 | [SOPS is decrypted as Flux does](#encrypted-files), age first | Refusing encrypted folders keeps most folders written for Flux out of reach |
| 6 | A run goes on when the operator dies, and is recorded; the operator follows the record | Only when both die is a folder left half applied ([recovery](#recovery-after-a-crash)) |
| 7 | Prune never deletes a `Namespace` or a CRD, and deletes nothing when the build is empty | Either deletes objects the folder never held. An emptied folder is more often a mistake than a wish |
| 8 | The product is folder-apply, its kinds `FolderApplier` and `FolderApplyClaim` | [The name](decision-applier-name.md) |
| 9 | [It lives in this repository](#where-the-code-lives) while the protocol changes | One pull request changes both sides, and one e2e run proves them together |
| 10 | Only Kubernetes decides who may ask: the operator's ServiceAccount token, a `TokenReview`, and RBAC (2026-12-15) | A shared key is one more `Secret` to create and rotate |
| 11 | [One `FolderApplier` applies an object](#one-applier-per-object) (2026-12-15) | Two would overwrite each other, and one's prune would delete the other's |
| 12 | An object changes hands when [Git proves it moved, or a person says so](#one-applier-per-object) (2026-12-15) | A conflict alone does not say whether somebody moved the object or made a mistake |
| 13 | Where Flux has a rule for what an apply does to an object, it is ours too (2026-12-15) | A folder then means the same under either applier, the graph models one behavior, and Flux has met the edge cases |

## What we take from Flux

`fluxcd/pkg/ssa` already gives the order, the stages and the wait. The rest is taken over in the
steps named:

| Question | What Flux does, and we take | Step |
| --- | --- | --- |
| What is a folder without a kustomization? | Generate one that lists its files, and build that ([one build](#one-build)) | 6 |
| Which files are no manifests? | `sourceignore`'s default patterns, `.sops.yaml` among them | 6 |
| Which objects need a fix before they are sent? | `ssa/normalize`: a `Secret`'s `stringData` becomes `data`, and a port gets its protocol | 6 |
| How does a field `kubectl` wrote leave the cluster? | `ssa.PatchReplaceFieldsManagers`, and the flag `--override-manager` ([fields](#a-field-that-leaves-git)) | 5 |
| How much at once? | `--concurrent` folders and `--concurrent-ssa` writes, 4 each ([limits](#limits)) | 8 |
| What is a failure called? | `BuildFailed` and `PruneFailed`, as in a `Kustomization`'s conditions | 7 |
| How is an object left alone? | `prune: disabled` and `reconcile: disabled`, under our own prefix | 12 |
| How is a target cluster reached? | `KubeConfigReference`, and `runtime/client`, which drops an exec plugin | 12 |
| How is a file decrypted? | kustomize-controller's decryptor, ported ([encrypted files](#encrypted-files)) | 11 |

Three rules are our own, because the cluster is mirrored back: every write carries the version read,
an object of another `FolderApplier` is refused, and a crash is recovered before the first snapshot.
Flux's finalizer is left out: it deletes a folder's objects, which deleting a `FolderApplier` never
does, and it would leave the object stuck once folder-apply is uninstalled.

## Where it runs

| | Inside the operator | A subprocess in its pod | Its own Deployment |
| --- | --- | --- | --- |
| Git write credentials and cluster write access | One process | One pod, one ServiceAccount | Separate pods and ServiceAccounts |
| SOPS keys | In the process that pushes | Readable by the operator's ServiceAccount | Readable only by the applier's |
| A crash or running out of memory | Takes the operator down | Takes the child down | Takes the applier down |
| The operator restarts mid-apply | The apply dies with it | The apply dies with the pod | The apply finishes |
| What it adds | Nothing to run | A child to supervise | A Deployment, a Service and a protocol |

Both come from one release and one chart. The protocol still carries a version, since a rollout runs
an old operator beside a new applier for a while. One replica serves every `FolderApplier` of its
cluster.

## Where the code lives

In this repository, as its own binary and image. A repository of its own would need the render made
a public package, two pull requests for a protocol change, a compatibility matrix, and a second copy
of the CI and release work. It wins only on identity, which is worth something once folder-apply has
users without the operator, or the protocol a second implementation.

Its own binary, so the operator's image carries neither the apply code nor the SOPS library. Moving
it later is a copy, not a refactor: only the protocol's package and the judge cross over, and
`depguard` in `.golangci.yml` keeps every other import out, both ways.

## Design

### The two objects

Neither side reads the other's object. Only the [protocol's
calls](folder-apply-protocol.md#the-calls) cross.

**`FolderApplyClaim`**, the operator's, named from `GitTarget.spec.applierClaimRef`:

| Field | Meaning |
| --- | --- |
| `spec.folderApplierRef` | The `FolderApplier` to ask, by name, in the claim's own namespace |
| `status.operation` | The apply asked for, in the shape every claim records |

It names no URL: the operator's token goes with every request, so whoever chose the URL would choose
who receives it. Where folder-apply is served is the installation's to say (`--folder-apply-url`).
The spec is immutable but for `spec.catchUpAfter`, since an apply in flight is followed by asking
its `FolderApplier`.

**`FolderApplier`**, the applier's, which the operator never reconciles:

| Field | Meaning |
| --- | --- |
| `spec.repository`, `spec.branch`, `spec.path` | What it applies. Immutable, and a request for anything else is refused |
| `spec.serviceAccountName`, later `spec.kubeConfig` | Who it applies as; omitted, the applier's own ServiceAccount |
| `spec.prune` | Delete objects that left the folder. Defaults to `false` until step 9 |
| `spec.takeOverFrom`, step 5 | Other `FolderApplier`s whose objects this one may take, as `<namespace>/<name>` ([below](#one-applier-per-object)) |
| `spec.timeout` | How long one apply may take. Defaults to `5m` |
| `spec.decryption`, later | `provider: sops` and a `secretRef`, as on a `Kustomization` |
| `status.operation`, `status.plan`, `status.inventory` | The run in progress or last, what it planned, and what was applied |

### How an apply runs

1. The worker decides and flushes as for any applier. The dispatcher sends the commit, the reason
   and the files the build reads.
2. The applier checks the caller, records the operation as `Running`, and builds the folder in
   memory.
3. It stores the superset of the old inventory and the new build, so a crash from here on forgets
   nothing.
4. It applies in Flux's order and stages (`Namespace`s, CRDs and `ClusterRole`s first, waited for),
   as the field manager `folder-apply`, with force. Per stage: read the metadata of each kind once,
   store the plan, then send the writes at the versions read, four at a time. Step 5 changes the
   [field manager and how an object is created](#one-applier-per-object).
5. If every write succeeded, it [prunes](#prune-and-the-inventory).
6. It stores the new inventory and the outcome, and sends `end`.

A graceful stop waits for a running apply, up to its timeout. `end` says what the run did to the
cluster. It is sent also when storing that outcome failed: describe then answers it from memory, and
it is stored at the next call. Should the process die before, the run is `Interrupted`.

#### One build

A folder with a kustomization is built by the graph's renderer. A plain folder has a reader of its
own, which disagrees with Flux, and so with the graph, which models Flux. From running the applier
and Flux's generator on the same folders:

| In a plain folder | The applier today | Flux |
| --- | --- | --- |
| A `List` | The apply fails | Applies its items |
| A subfolder with a kustomization | The apply fails | Builds it |
| Two documents for one object | Sends both, and either can win | The build fails, and names them |
| A `.json` file | Applies it | Leaves it out |

So that reader goes (step 6). The applier generates the kustomization Flux would, and builds it with
the renderer it has, which expands lists and refuses duplicates by itself. Flux's generator reads
only a disk in the version we use, so ours is a short function, tested against Flux's.

Then, before the first write, `ssa/normalize` runs, an object still encrypted is refused as Flux
refuses it, and the inventory and plan must [fit](#limits). Today the API server refuses an
encrypted `Secret`, when other objects may have been written already.

#### A field that leaves Git

Not built (step 5). Somebody sets `color: red` with `kubectl edit`, it is mirrored, and a later
commit removes `color`. Today the field stays live, because `kubectl-edit` owns it, and the next
snapshot writes it back to Git.

Flux's answer fits. Before an apply, the fields of managers whose name starts with `kubectl` are
handed to the applier's own manager, with one patch of `managedFields` at the version read. The
apply then removes what Git no longer holds. In a trial against an API server `color` was gone, and
a field another controller had set stayed.

- **It costs one request** for each object such a manager wrote since the last apply, reported as
  any write is. The metadata already read says which.
- **`--override-manager` names more managers**, as in Flux, for a team whose own UI writes to the
  API. The fields of a manager that is not listed stay live.
- **Only whole-object writes count**, as in Flux. `kubectl scale` and an autoscaler write through
  the `scale` subresource, so removing `replicas` from Git to hand them to an autoscaler keeps
  working. A rule that removed the field *whoever owns it* would reset them to 1.
- **An edit the commit does not hold yet is reverted too**, when it added a field. That already
  holds for an edit that changes one, and the `Repair` puts both back.
- **Never in `recover` mode**, where an edit made since must win.

### Telling the applier's writes from edits

A version of an object is the applier's when its `(uid, resourceVersion)` was reported, an edit when
it was not, and **held while that is not known**. It is never judged an edit by default. These rules
make the set exact; each has a case in
[`scenarios_test.go`](../../internal/folderapply/scenarios_test.go):

- **Every write to an object that exists carries the version read.** The API server refuses it when
  anything wrote the object since, so a write that lands is the first version after the one read.
  Without it, a person's write in between would be claimed as the applier's. A create has no version
  to carry, and is [sent without force](#one-applier-per-object) instead (step 5).
- **A write that changed nothing is left out.** It makes no version.
- **Hold from the moment of asking, not from the plan line.** The report and the watch are separate
  connections, and an event can overtake the line that announces it. Every object of the applier's
  folders is held, deletions included, since a prune deletes what the build no longer holds. It
  costs nothing: no push goes out while an apply runs.
- **Keep an answer until its event arrives**, not until the apply ends. A relist clears the entries
  of what it lists, since a snapshot is judged as one.
- **Settle only once the run's end is confirmed.** Until then any of its objects can still be
  written. The next request waits for it too.
- **Never write an object that is terminating**, checked after every read. The API server takes the
  write and loses it with the object.
- **A failure never cancels a write in flight.** A canceled write is one whose answer is lost, so a
  failure stops new writes only. `spec.timeout` is the one thing that does cancel, and what it cuts
  off is decided as a lost answer.

With this, applying back needs no audit for this kind. Audit, where there is one, still names an
edit's author.

#### A write whose answer is lost

A write can be stored while its answer never arrives. The applier reads the object again: at the
version it read before, the write did not land, and is sent again. Otherwise **the content
decides**: the first version after the one read that carries every value the write would have left
is the applier's, and any other is an edit.

- **What is compared** is each leaf field the applier's field manager owns in a dry run's answer,
  list items by key. So the API server's defaulting does not look like an edit, and neither does a
  sidecar somebody adds.
- **Where those values come from:** the plan stored before the write, a dry run made after the fact,
  or a plan of the same commit the operator asks for. Until they are there, the object stays held,
  into the next apply if need be.
- **A write sent again changed is planned again first**, and that plan stored. The old plan would
  make the edit in between the applier's, and the write an edit.
- **Values over 64 bytes, and a `Secret`'s, are compared as hashes** keyed with 32 random bytes the
  request carries. The applier never stores the key, so nobody can check a guess against the report
  or the status.

One limit is accepted, and pinned by a test: when the write never landed, and someone wrote exactly
the commit's values in its place, that write is taken for the applier's. Only their changes to other
fields are missed, until the object's next mirror.

#### What is still not decided

Not built (step 7). A read that fails, or a plan that cannot be made, leaves an object undecided
after the run's end, and its edits held. Today nothing says so, and only the next apply settles it,
which without `catchUpAfter` can be days away.

Settling is tried again on a timer, with the worker's backoff, which asks for no apply and no
commit. The gauge `apply_undecided_objects` counts what is left, and the claim names the first few.
An object never times out into an edit: it stays held, and stays visible.

#### A save made during an apply

Not built (step 7). A save waits until the watch has handed the worker every edit made before it,
but the worker can still hold those edits for the report. Reproduced, with two edits and a save
during an apply whose report decides one edit first: the save commits that one under its message,
and the other follows in an automatic commit.

So a save attaches only once the edits of its `GitTarget` that arrived before it are decided. It
loses no time by that, since nothing is pushed while an apply runs, and its `attachTimeout` counts
from then. It does not wait for an object left undecided after the run's end: it goes without it,
and says so on `Ready`, as a save whose barrier timed out does.

#### A report that does not arrive

The stream can break while the applier carries on, or because it died. The operator then asks
describe how the run stands and reads its record (`runs/{id}`). What the record leaves open is
decided as a lost answer.

### Recovery after a crash

**The applier dies.** The report breaks off, the worker resolves what was not reported, and asks
again after its backoff. The operator watched throughout, so edits in between were judged as usual.

**The operator dies.** The applier finishes the run and records it. The new operator resumes holding
before the first live event, and follows the run to its end.

**Both die.** Not built (step 10). The run is `Interrupted`, and the operator's first snapshots
mirror the half that was not reached, so they revert part of the commit in Git. From the code, the
same can happen when only the operator dies and the run it left then fails.

The rule that prevents this exists: no snapshot is used while Git is ahead of the cluster
([F3](../design/applier-echoes.md)). It exempts a collection's initial snapshot, because no applier
is asked for anything before that one is in Git. Recovery is an exception to both halves:

1. On start, the operator reads the claim's recorded operation and asks describe. If the run did not
   end `Succeeded`, it is recovered. Otherwise startup stays as it is.
2. The initial snapshots of the `GitTarget`s that name the applier then wait like any other.
3. One request goes before them: the recorded commit, in `recover` mode, which applies **without
   force**.
4. The snapshots start when that run ends, however it ends.

Without force, because after a forced apply the applier owns every field it set: a field someone
else owns by then was edited since. The API server answers it with a conflict, and the recovery
drops that field and applies the rest. A forced replay would overwrite edits made while both were
down. Its dry runs drop the same fields, so the write is judged by what it sent.

**When recovery cannot run**, because the applier does not answer, keeps failing, or the recorded
commit is gone (a force-push, with the clone lost), the snapshots are used after 5 minutes, which is
F3's limit today. The half not reached is then reverted in Git, in a commit that says so, and
counted in `apply_stale_snapshots_total`. That is what a crash costs today for every applier.

### Prune and the inventory

The inventory is the group, kind, namespace, name and `uid` of each object applied. Prune runs only
after every write of an apply succeeded, on the old inventory minus the new build, in reverse order.
It reads each object first and deletes it only when:

- its `uid` is the one in the inventory, so nobody recreated it;
- it still names this `FolderApplier` as its owner ([below](#one-applier-per-object));
- it carries no mark of Flux or Argo CD. To move a folder from Flux, apply it to a new cluster;
- it is no `Namespace` or CRD, and is not annotated `configbutler.ai/prune: disabled`.

Anything else is dropped from the inventory and reported, and so is an entry that never got a `uid`.
The delete carries the `uid` and version read, so a change in between is checked again. Today a
`uid` can also come from a read whose write was then refused. The owner check stops a prune of that
object, but the inventory claims more than was applied, so from step 5 only the answer to a write
fills it.

A prune is done when the API server accepts the delete, also when a finalizer keeps the object: the
worker already takes a `deletionTimestamp` for the deletion. A commit that brings back an object
still terminating fails until it is gone.

**An adopt** (step 9, not built) records an object the API created, so a later delete in Git prunes
it. It adds the object to the inventory and writes its owner annotation, and nothing else of it.
Without the annotation, prune would leave it.

Deleting a `FolderApplier` deletes nothing in the cluster. A run in progress goes on, so one created
again under its name must not write beside it: from step 5 the lock that allows one run at a time
belongs to the name, and the new one answers `409` until the old run has ended. One process serves
every `FolderApplier` (`replicas: 1`, `Recreate`), so a lock in memory is enough.

### One applier per object

Every object a `FolderApplier` writes names it in the annotation `configbutler.ai/folder-applier`.
An object that names another fails the apply before anything of its stage is written. One that names
nobody is taken: the API created it, and Git adopted it. Only the object itself is read to decide
this, never another `FolderApplier`. The annotation stays out of Git, and out of the values a lost
write is judged by, since the judge sees objects as they are mirrored.

Flux's and Argo CD's marks are left out of this for now: an apply does not look at them.

**An object created after the read** (step 5). A create carries no version, so today it overwrites
an object another `FolderApplier` made a moment earlier, annotation included (reproduced). Two
changes make the API server refuse that by itself, which was tried, and cost no request:

- **Each `FolderApplier` writes as a field manager of its own**, `folder-apply/<namespace>/<name>`,
  cut and hashed past the 128 characters a manager may have. Two that share one never conflict.
- **An object read as absent is applied without force.** The annotation of another `FolderApplier`
  is then always a conflict. After any conflict the object is read again, and the usual rules
  decide.

A `POST` would be as atomic, but it records the fields as an `Update`, which a later apply cannot
remove without one more patch.

**The folder that lost an object stops mirroring it** (step 5). Today the loser's `GitTarget` finds
the winner's write in no report of its own and takes it for an edit, so the winner's values land in
the loser's folder in Git, and a prune by the winner removes the file there (both reproduced in the
worker). For Flux and Argo CD the rule exists: an object another applier owns is left out of the
folder, live and in snapshots. It has to read our annotation too, and to see the owner on a
deletion, which the watch drops today for every kind of applier. The file then stays in the loser's
folder, whose next apply fails and names the new owner.

**An object changes hands in two ways** (step 5), and any other owner is refused, as now. The fields
of the old manager are then taken over as [`kubectl`'s are](#a-field-that-leaves-git).

| What Git shows | Example | What happens |
| --- | --- | --- |
| The old folder no longer holds the object | It moved between two folders of one branch | The operator hands it over in the request |
| Both folders hold it | A shared base, or a mistake | Refused, naming both. Only a change in Git helps |
| Nothing certain | A `FolderApplier` with a new name, or a move from another branch or repository | Refused, until `FolderApplier.spec.takeOverFrom` names the old owner |

- **The operator hands over only what it can prove.** One worker asks every applier of a branch, and
  its graph says what each applies at the commit. An old folder the graph cannot read in full proves
  nothing. The request lists each object with its old owner, in place of `takeOver: true`, and the
  applier checks that the object names that owner.
- **The refusal comes first.** The operator looks at the owners a failed run lists, and asks once
  more at once. When nothing is proven, it retries with its backoff as for any failure.
- **The old folder's prune must wait**, or it deletes what is about to move. When one commit moves
  an object, the folder that gains it is asked first, and the other after that retry at the latest.
- **`takeOverFrom` guards against a mistake.** What a `FolderApplier` may write is RBAC's to say,
  through `spec.serviceAccountName`.

### A failed apply says why

Not built (step 7). Today a failed run carries a sentence, and nothing a program can act on. The
operator counts it in `apply_duration_seconds` without the reason, the alert on
`apply_requests_total` misses it (that counts requests that could not be made), and folder-apply
serves no metrics.

**A code beside the text**, in the `end` event, in describe and in the status:

| Code | The run failed because |
| --- | --- |
| `BuildFailed` | The folder does not build, or holds an object that is still encrypted |
| `TooLarge` | Its inventory and plan do not fit the status |
| `OwnedByAnother` | An object names another `FolderApplier`. The end lists each one and its owner |
| `WriteRefused` | The API server refused a write |
| `PruneFailed` | Every write succeeded, and a delete did not |
| `TimedOut` | `spec.timeout` ran out |
| `StateNotStored` | The plan or inventory could not be stored before a write |
| `Interrupted` | The applier died in the run |

**The metrics**, with the code as the only new label, so no object or message becomes a series:

| Metric | Side | Counts |
| --- | --- | --- |
| `apply_failures_total` | Operator, every applier kind | Applies that ran and failed, by claim, reason asked and `cause`. Flux and Argo CD report `Other` |
| `folder_apply_runs_total`, `folder_apply_run_duration_seconds` | folder-apply | Runs by `FolderApplier`, mode, phase and cause |

The operator counts where the worker takes the end of an attempt, which happens once however the end
was learned. The alert on failing applies moves to `apply_failures_total`.

### Limits

Not built (step 8). One process serves every `FolderApplier`, the chart gives it 512 MiB, and
nothing bounds what it holds: a request of 64 MiB is decoded before anything asks whether its
`FolderApplier` is busy.

- **`--concurrent` runs at once, 4 as in Flux.** Today's `--concurrency`, the writes of one stage
  sent at once, becomes `--concurrent-ssa`, Flux's name for it.
- **A run takes its place before its body is read**, and after RBAC let the caller in: first its
  `FolderApplier`, then one of the four. No place answers `429`, which the operator already retries
  after its backoff. There is no queue to bound. A read deadline keeps a slow body from holding a
  place.
- **A request may be 16 MiB**, so that four of them, decoded and built, fit the 512 MiB. The test
  measures that, and sets the number.
- **One record is kept per `FolderApplier`:** its last apply, which is the only one the operator
  asks for. Plan runs are not kept.
- **Inventory and plan may be 1.25 MiB together**, checked before the first write. etcd takes 1.5
  MiB, and today a folder that is too large can fail after its first stage is written.

### Encrypted files

Not built (step 11). A folder Flux can decrypt, the applier decrypts, with the same
`spec.decryption`, the same Secret layout, the same document shapes and the same opt-out annotation.
kustomize-controller's decryptor is under `internal/`, so it is ported, with its notice. age comes
first, since it is the key a `GitTarget` creates; PGP, cloud KMS, Vault and workload identity follow
on a measured need.

- **The keys stay in the applier's pod.** Read per apply, held in memory, never written to disk or
  cached. Granting the applier's ServiceAccount the key Secret is the installation's consent, and
  the operator needs no access to it. Without `spec.decryption`, an encrypted folder is refused.
- **The applier publishes the recipients.** The write path reads private keys today to find them
  (`recipients.extractFromSecret`). It takes them from describe instead, as [publish age recipients
  as metadata](publish-age-recipients-as-metadata.md) proposes.
- **No plaintext leaves the apply:** not to the checkout, graph, status, events, logs or metrics. An
  API server error about an encrypted object is reported without its message, which can quote the
  value.
- **Decryption must not change which object a document is.** Refused: a hashed generator over an
  encrypted source, whose name would hash the plaintext, and an `encrypted_regex` that covers
  `metadata`.
- **The MAC is not checked**, as in kustomize-controller, because a transformer that adds a label
  breaks it.
- **Checked before any apply, from the cleartext `sops` block:** every document has a recipient
  whose key the Secret holds, and so does everything the write path encrypts to.
- **The `getsops/sops/v3` library, not the binary.** A binary needs the key in its environment or a
  file. The library adds about 39 MB, to the applier's image only.

The write path stays as it is: it encrypts, and never decrypts. A `Secret` that changed in Git is
encrypted again after the operator's next restart, as with Flux.

## Speed, and why the request count decides it

75 `ConfigMap`s, all changed, on the e2e k3d cluster with kustomize-controller's client rate, the
median of five rounds. folder-apply's rows measure the apply engine alone: the HTTP call, the token
check, and storing the run in the `FolderApplier`'s status come on top. The benchmark
([`speed_test.go`](../../internal/folderapply/speed_test.go)) needs a repair to run again, since its
request lacks the `expectKey` that is mandatory now.

| | Time | Requests |
| --- | --- | --- |
| Flux, source already fetched | 424 ms | 225: a read, a dry run and a write each |
| folder-apply, sent the same way | 215 ms | 225 |
| folder-apply, lean: one metadata list, then the writes | 175 ms | 76 |

Flux's row leaves out the fetch, the resume and the suspend. The lean row was measured with one
write at a time; the applier sends four. With a delay added to every request
([`latency_test.go`](../../internal/folderapply/latency_test.go)):

| Added per request | Flux's way, 4 at once | Lean, 1 at a time | Lean, 4 at once | Lean, 16 at once |
| --- | --- | --- | --- | --- |
| none | 141 ms | 115 ms | 36 ms | 24 ms |
| 20 ms | 2.7 s | 1.8 s | 464 ms | 147 ms |
| 50 ms | 5.9 s | 4.0 s | 1.1 s | 327 ms |

- **Lean drops the dry run**, which buys only the plan's changed paths. A write that changes nothing
  is harmless. Plan mode keeps it.
- **The read is metadata only**, and a get when the stage holds one object of a kind: 788 bytes
  instead of 477 KB for one CRD in a cluster of 41.
- **Where requests are limited, the count is the time.** The first adopter waits 45 seconds for
  these 225 requests on kcp. That limit is the client's, not kcp's: Flux sets no rate on a client
  made from a kubeconfig, so it gets client-go's default of 5 a second.
- **kcp with folder-apply was not measured.**

**About 3,000 objects fit one `FolderApplier`**, by what an API server stored of a status with a
`uid` and a plan for each. 3,000 objects with long names fit (names of 42 characters, 1.2 MiB) and
4,000 did not. With short names, 5,000 fit and 6,000 did not.

## Why not run kubectl or kustomize

`kustomize build | kubectl apply --server-side --prune` in a child process loses on the three things
this applier is for (read in `kubectl` v0.36.4):

- **One render.** It is a second renderer at its own version, needs the commit on disk, and is not
  covered by our guard against remote fetches.
- **Knowing which writes are ours.** `kubectl apply -o json` prints its answers only when every
  write succeeded, and sends no version, so they would not be exact.
- **A prune we can bound.** `--prune -l` refuses server-side apply, `--applyset` is off by default,
  and both delete whatever carries a label, by name and without a `uid`.

## Steps

Each is one pull request, in this order. A step is done when [its tests](#what-proves-it) pass.

0. **Done: no remote fetch in a build** (#557).
1. **Done: the `FolderApplyClaim`**, describe and the request.
2. **Done: the spike**, in [`internal/folderapply`](../../internal/folderapply/applier.go).
3. **Done: the report on the operator's side**
   ([`applier_reports.go`](../../internal/git/applier_reports.go)), operator restarts included.
4. **Done: the applier**, its image, chart component and authentication, without decryption, and
   [one applier per object](#one-applier-per-object).
5. **Writes only what is its own**: a field manager per `FolderApplier` and the create without
   force, the owner rule in the operator with deletions, how an object changes hands,
   [a field that leaves Git](#a-field-that-leaves-git), one run per name, and a `uid` taken only from
   an answer.
6. **[One build](#one-build)**: the generated kustomization, the ignore patterns, `ssa/normalize`
   and the check for encrypted objects. Describe answers `prune`, which the graph is told is always
   on.
7. **Nothing fails or waits in silence**: the [codes and metrics](#a-failed-apply-says-why), the
   [undecided objects](#what-is-still-not-decided), and [the save that
   waits](#a-save-made-during-an-apply). The report's `end` also wakes the poll, which today notices
   it up to 2 seconds late while the branch pushes nothing. Describe stays the one answer to whether
   a run ended, so there is no second way to finish an apply.
8. **[Limits](#limits)**, and the speed benchmark repaired, with a row for the deployed applier.
9. **Prune by default**: the [adopt](#prune-and-the-inventory), and then `spec.prune` defaults to
   `true`. It comes after 5, which is what keeps a prune to the applier's own objects.
10. **[Recovery when both die](#recovery-after-a-crash).**
11. **[Decryption](#encrypted-files), age only.**
12. **What the first adopter needs** to replace Flux for folders applied to kcp, with Flux's meaning
    where Flux has it:
    - **`spec.kubeConfig`**, read for each run, with a REST mapper per target. The client must take
      `--kube-api-qps` and `--kube-api-burst`, with a test that fails without them, or it gets 5
      requests a second too. To settle: `applierNamespaces` speaks of the `KubeProvider`'s cluster,
      and the `FolderApplier` is then in another; and the owner annotation must name that cluster
      once appliers of two can write one.
    - **`spec.targetNamespace`**, set in the generated kustomization as Flux does, so that two
      objects that end up with one name are refused by the build.
    - **Leaving things alone**: ignore lines on the `FolderApplier`, the `GitTarget`'s ignored files
      not sent, and `configbutler.ai/reconcile: disabled` on a live object, which stops an apply as
      well as a prune.
13. **Docs**: a `bi-directional-folder-apply.md` guide, [configuration.md](../configuration.md),
    [rbac.md](../rbac.md), [architecture.md](../architecture.md) and
    [definitions.md](../definitions.md).

### The release gate

Steps 3 to 11 and 13 are released together, and until then folder-apply is called not for
production. Step 12 can follow, unless the kcp adopter takes that release: for them all of it is
part of the gate, with its two kcp tests first.

Later, each on a measured need: apply only the objects a commit changed, the other SOPS providers, a
plan shown on a `CommitRequest` or a pull request, waiting for health, and Flux's
`MigrateAPIVersion` for objects whose `managedFields` name a version the CRD no longer has.

Two ideas would change what is promised, and are not decided:

- **Write at the version the commit was made from.** If the request named, per object, the version
  last mirrored to Git, the API server would refuse a write over an edit the commit does not hold,
  and no edit would ever be overwritten. Someone who never stops editing must not block the folder
  for ever. It adds a field to the request, which is cheapest before a release.
- **An adopt that needs no flush**, so a created object does not close everybody else's open commit
  windows.

## What proves it

Done, in the unit tests, envtest and the folder-apply e2e spec: the report, lost answers and broken
reports, both ways of sending a folder, who may ask, the token's one destination, prune but for the
row of step 9 below, and the owner annotation on an object that exists.

Still to prove:

| Step | Claim | Test |
| --- | --- | --- |
| 5 | An object another `FolderApplier` creates between the read and the write is refused, and one a person creates is taken at its version, also when the create's answer is lost | envtest |
| 5 | A write and a prune by one `FolderApplier` change nothing in the folder of another `GitTarget` that watches the object, live or in a snapshot; after it changed hands only the new folder follows it | Worker tests, then e2e with two folders |
| 5 | One commit that moves an object between two folders keeps its `uid`, with prune on; an object both folders hold is refused, however often it is retried | Worker test, then e2e with two folders |
| 5 | An object is taken only from the owner that the request or `takeOverFrom` names, and no field of the old one stays behind | envtest |
| 5 | A field `kubectl` set and Git dropped is removed; a controller's field and a scaled `replicas` stay; an edit that added a field just before the apply is repaired | envtest, worker test |
| 5 | A `FolderApplier` created again during a write of the old one starts no run until that ended; an object read and then refused gets no `uid`, and no prune | envtest |
| 6 | For lists, nested and typed, duplicates across files, a subfolder that builds and a namespace set by a kustomization, the applier builds what Flux's generator and the graph do | Unit test with both as oracles |
| 6 | An encrypted object fails the run before any write; a key dropped from `stringData` is gone from the `Secret`; the graph follows `prune` when it changes | Unit test, envtest |
| 7 | Each code reaches the stream, describe, the status and one count, also when the report broke off | envtest, dispatcher test |
| 7 | An object left undecided is shown, and settles once its read works, with no commit in between | Dispatcher test |
| 7 | Two edits and one save during an apply end in one commit, without an edit made after the save | Worker test |
| 7 | The branch pushes again at once after `end`; an event the watch delivers later is still the applier's | Worker test |
| 8 | With more requests than places, at the largest size, the running applies finish, the rest get `429`, and memory stays under the chart's limit | Process test |
| 8 | A status at the size limit is stored, and a folder over it fails before its first write | envtest |
| 9 | A prune leaves an object with Flux's or Argo CD's mark, and an entry without a `uid`; impersonation is refused without the grant | envtest |
| 9 | An adopt writes the owner annotation alone, and the object is pruned after a delete in Git | Worker test, envtest |
| 9 | Two API edits end at the later value with no extra commit; a delete in Git is pruned; a refused edit is reapplied | e2e |
| 10 | The operator alone, and the applier alone, restarted mid-apply: the run is followed, or asked again (unit tests and envtest cover it today) | e2e |
| 10 | Both restarted mid-apply: an edit made while down is kept, and nothing half applied reaches Git. With the applier gone, or the commit, the snapshots run after the limit | Worker tests, e2e |
| 11 | Each of Flux's document shapes decrypts with the Secret a `GitTarget` creates; a document no key opens names its file | Ported tests, envtest |
| 11 | The operator cannot read a key Secret, and no plaintext reaches status, events, logs, metrics or the report | Chart RBAC test; a marker value searched for after e2e |
| 12 | kcp honors `resourceVersion` and field conflicts on a server-side apply, which the whole report rests on; 75 `ConfigMap`s take under 2 seconds through a kubeconfig | A run on kcp, before the rest of step 12 |
