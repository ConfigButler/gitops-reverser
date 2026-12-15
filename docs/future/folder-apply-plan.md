# Plan: folder-apply, an applier in a process of its own

Status: **steps 0 to 4 are built, and it is not for production yet.** [Steps](#steps) says what
comes next, and [what is left before a release](#what-is-left-before-a-release) lists the open
findings.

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

It is not a Flux clone: no sources, no interval, no drift correction, no Helm, no `dependsOn`, no
hooks, no health checks, no notifications. A team that needs those keeps Flux, behind a `FluxClaim`.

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
| `spec.prune` | Delete objects that left the folder. Defaults to `false` until step 6 |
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
   store the plan, then send the writes at the versions read, four at a time.
5. If every write succeeded, it [prunes](#prune-and-the-inventory).
6. It stores the new inventory and the outcome, and sends `end`.

A graceful stop waits for a running apply, up to its timeout.

### Telling the applier's writes from edits

A version of an object is the applier's when its `(uid, resourceVersion)` was reported, an edit when
it was not, and **held while that is not known**. It is never judged an edit by default. These rules
make the set exact; each has a case in
[`scenarios_test.go`](../../internal/folderapply/scenarios_test.go):

- **Every write carries the version read.** The API server refuses it when anything wrote the object
  since, so a write that lands is the first version after the one read. Without it, a person's write
  in between would be claimed as the applier's.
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
- **Never cancel a write in flight.** A canceled write is one whose answer is lost. A failure stops
  new writes only.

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

#### A report that does not arrive

The stream can break while the applier carries on, or because it died. The operator then asks
describe how the run stands and reads its record (`runs/{id}`). What the record leaves open is
decided as a lost answer.

### Recovery after a crash

**The applier dies.** The report breaks off, the worker resolves what was not reported, and asks
again after its backoff. The operator watched throughout, so edits in between were judged as usual.

**The operator dies.** The applier finishes the run and records it. The new operator resumes holding
before the first live event, and follows the run to its end.

**Both die.** Not built (step 7). The run is `Interrupted`. Today the operator's snapshots then run
first, mirror the half that was not reached, and so revert part of the commit in Git. The plan, on
start:

1. Ask each applier to describe itself. An `Interrupted` run is recovered; any other leaves the
   startup as it is.
2. Hold back the snapshots of the `GitTarget`s that name it, for at most `spec.timeout`.
3. Ask again at the recorded commit, in `recover` mode, which applies **without force**.
4. Start the snapshots when that run ends, however it ends.

Without force, because after a forced apply the applier owns every field it set: a field someone
else owns by then was edited since. The API server answers it with a conflict, and the recovery
drops that field and applies the rest. A forced replay would overwrite edits made while both were
down. Its dry runs drop the same fields, so the write is judged by what it sent.

When the recorded commit is gone (a force-push, with the clone lost), the half not reached is
reverted in Git, in a commit that says so. That is what a crash costs today for every applier.

### Prune and the inventory

The inventory is the group, kind, namespace, name and `uid` of each object applied. Prune runs only
after every write of an apply succeeded, on the old inventory minus the new build, in reverse order.
It reads each object first and deletes it only when:

- its `uid` is the one in the inventory, so nobody recreated it;
- it still names this `FolderApplier` as its owner ([below](#one-applier-per-object));
- it carries no mark of Flux or Argo CD. To move a folder from Flux, apply it to a new cluster;
- it is no `Namespace` or CRD, and is not annotated `configbutler.ai/prune: disabled`.

Anything else is dropped from the inventory and reported, and so is an entry that never got a `uid`.
The delete carries the `uid` and version read, so a change in between is checked again.

A prune is done when the API server accepts the delete, also when a finalizer keeps the object: the
worker already takes a `deletionTimestamp` for the deletion. A commit that brings back an object
still terminating fails until it is gone.

**An adopt** (step 6, not built) records an object the API created, so a later delete in Git prunes
it. It adds the object to the inventory and writes its owner annotation, and nothing else of it.
Without the annotation, prune would leave it.

Deleting a `FolderApplier` deletes nothing in the cluster.

### One applier per object

Every object a `FolderApplier` writes names it in the annotation `configbutler.ai/folder-applier`.
An object that names another fails the apply before anything of its stage is written. One that names
nobody is taken: the API created it, and Git adopted it. Only the object itself is read to decide
this, never another `FolderApplier`.

A request with `takeOver: true` takes the object, so it moves between folders without being deleted
and created. The old owner's prune then leaves it alone. The annotation stays out of Git, and out of
the values a lost write is judged by, since the judge sees objects as they are mirrored.

Flux's and Argo CD's marks are left out of this for now: an apply does not look at them.

**One retry takes over** (decided 2026-12-15, not built). When an apply fails because objects name
another `FolderApplier`, the worker asks once more with `takeOver`. No setting turns it on.

- **Only for that failure, and once per commit asked for.** After that it is the ordinary backoff,
  without `takeOver`.
- **Never on the first request**, so every object that changes hands was refused first, and counted.
- **Visible:** the run reports each object it took and from whom, which is counted and named in an
  Event.

Two folders that both keep one object then take it from each other, each at its own next apply, and
the last one wins. No timer drives it, so it does not loop. But the loser's `GitTarget`, where it
watches that object, finds the winner's write in no report of its own, takes it for an edit, and
mirrors the winner's values into the loser's folder in Git. A prune's delete would go the same way.
That was read in the code, not reproduced, and **must be tested before the retry is built**.

### A failed apply says why

Not built. Today a failed run carries a sentence, and nothing a program can act on. The operator
counts it in `apply_duration_seconds` without the reason, the alert on `apply_requests_total` misses
it (that counts requests that could not be made), and folder-apply serves no metrics.

**A code beside the text**, in the `end` event, in describe and in the status:

| Code | The run failed because |
| --- | --- |
| `OwnedByAnother` | An object names another `FolderApplier`. The end lists each one and its owner |
| `BuildFailed` | The folder does not build |
| `WriteRefused` | The API server refused a write |
| `PruneFailed` | Every write succeeded, and a delete did not |
| `TimedOut` | `spec.timeout` ran out |
| `StateNotStored` | The plan or inventory could not be stored before a write |
| `Interrupted` | The applier died in the run |

**The metrics**, with the code as the only new label, so no object or message becomes a series:

| Metric | Side | Counts |
| --- | --- | --- |
| `apply_failures_total` | Operator, every applier kind | Applies that ran and failed, by claim, reason asked and `cause`. Flux and Argo CD report `Other` |
| `apply_takeovers_total` | Operator | Objects a retry took over, by claim |
| `folder_apply_runs_total`, `folder_apply_run_duration_seconds` | folder-apply | Runs by `FolderApplier`, mode, phase and cause |

The alert on failing applies moves to `apply_failures_total`. A second one fires on take-overs that
keep rising for one claim: a single one is a move, a rising count is two folders holding one object.

### Encrypted files

Not built (step 8). A folder Flux can decrypt, the applier decrypts, with the same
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
median of five rounds ([`speed_test.go`](../../internal/folderapply/speed_test.go)):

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

The status holds about 137 bytes of inventory and 135 bytes of plan per object, so about 5,000
objects fit one `FolderApplier` ([`size_test.go`](../../internal/folderapply/size_test.go)).

## Why not run kubectl or kustomize

`kustomize build | kubectl apply --server-side --prune` in a child process loses on the three things
this applier is for (read in `kubectl` v0.36.4):

- **One render.** The graph builds with the kustomize linked into the operator. A binary is a second
  renderer at its own version, needs the commit on disk, and is not covered by our guard against
  remote fetches.
- **Knowing which writes are ours.** `kubectl apply -o json` prints its answers after the last
  object, and only when every write succeeded. After a partial failure, when they matter most, there
  are none. It also sends no version, so the answers would not be exact.
- **A prune we can bound.** `--prune -l` refuses server-side apply and deletes whatever matches a
  label. `--applyset` is off by default, and deletes whatever carries its label. Neither checks the
  live object, and both delete by name with no `uid`. Flux checks its owner label, and deletes by
  name too.

It also does not wait for CRDs. We copy what `kubectl` and Flux get right: prune only after every
write succeeded, and keep the old inventory until the prune is done.

## Steps

0. **Done: no remote fetch in a build** (#557).
1. **Done: the `FolderApplyClaim`**, describe and the request.
2. **Done: the spike**, in [`internal/folderapply`](../../internal/folderapply/applier.go).
3. **Done: the report on the operator's side**
   ([`applier_reports.go`](../../internal/git/applier_reports.go)), operator restarts included.
4. **Done: the applier**, its image, chart component and authentication, without decryption, and
   [one applier per object](#one-applier-per-object) without the retry.
5. **Failures**: in this order, the test of what a take-over does to the other folder's Git, the
   [code](#a-failed-apply-says-why), the metrics, and [the retry](#one-applier-per-object).
6. **Inventory and prune**: the adopt, a `uid` taken only from the answer to a write, and a deleted
   `FolderApplier` whose run ends before another takes its name. Then `spec.prune` can default to
   `true`.
7. **Recovery when both die** ([above](#recovery-after-a-crash)).
8. **Decryption, age only** ([above](#encrypted-files)).
9. **What the first adopter needs** to replace Flux for folders applied to kcp, with Flux's meaning
   where Flux has it:
   - **`spec.kubeConfig`**, read for each run, with a REST mapper per target. The client must take
     `--kube-api-qps` and `--kube-api-burst`, with a test that fails without them, or it gets 5
     requests a second too. To settle: `applierNamespaces` speaks of the `KubeProvider`'s cluster,
     and the `FolderApplier` is then in another; and the owner annotation must name that cluster
     once appliers of two can write one.
   - **`spec.targetNamespace`**, refusing two objects that end up with one name.
   - **Leaving things alone**: ignore lines on the `FolderApplier`, the `GitTarget`'s ignored files
     not sent, and an annotation on a live object that stops an apply as well as a prune.
10. **Docs**: a `bi-directional-folder-apply.md` guide, [configuration.md](../configuration.md),
    [rbac.md](../rbac.md), [architecture.md](../architecture.md) and
    [definitions.md](../definitions.md).

Steps 3 to 8 and 10 are released together. Step 9 can follow, unless the adopter takes that release.

Later, each on a measured need: apply only the objects a commit changed, the other SOPS providers, a
plan shown on a `CommitRequest` or a pull request, and waiting for health.

### What is left before a release

Open findings that no step covers. All were checked against the code but the one marked.

| Finding | What to do |
| --- | --- |
| **An edit can stay held, and nothing says so.** The list of objects the dispatcher could not decide is dropped. The next apply mostly settles them, which without `catchUpAfter` can be days | A gauge, a condition that names them, and a retry on a timer |
| **A field `kubectl` wrote cannot be removed from Git.** Flux takes over `kubectl`'s fields; folder-apply does not, so it stays live, and a snapshot can write it back | Remove a field the previous commit set and this one does not, whoever owns it. To design |
| **The end is noticed up to 2 seconds late**, and the branch pushes nothing until then | Use the report's `end`, not the poll |
| **No limit on runs at once.** A request may be 64 MiB, and the chart gives the one process 512 MiB | Limit the runs, and the bytes they hold |
| **A plain folder has a second reader.** The graph expands a `List`, the applier sends the list itself, and of two documents for one object either can win | One reader for both; refuse the duplicate |
| **A save of several objects during an apply can be split** (not checked): its barrier counts a held edit as delivered | Check it; then hold the barrier until the edits are decided |
| **The graph is told the applier prunes**, whatever `spec.prune` says | Have describe answer it |
| **An object only read gets a `uid` in the inventory.** The owner annotation stops its prune; no test covers it | A test now, the fix in step 6 |

Two ideas would change what is promised, and are not decided:

- **Write at the version the commit was made from.** If the request named, per object, the version
  last mirrored to Git, the API server would refuse a write over an edit the commit does not hold,
  and no edit would ever be overwritten. Someone who never stops editing must not block the folder
  for ever. It adds a field to the request, which is cheapest before a release.
- **An adopt that needs no flush**, so a created object does not close everybody else's open commit
  windows.

## What proves it

Done, in the unit tests, envtest and the folder-apply e2e spec: the report, lost answers and broken
reports, both ways of sending a folder, who may ask, the token's one destination, prune but for
the first row below, the owner annotation and `takeOver`.

Still to prove:

| Claim | Test | Step |
| --- | --- | --- |
| A prune leaves an object with Flux's or Argo CD's mark, and an entry without a `uid`; impersonation is refused without the grant | envtest | 6 |
| What a take-over, and a prune, do to the folder of a second `GitTarget` that watches the same object | Worker test, then e2e | 5 |
| A failure for an owner is retried once with `takeOver`, any other without; both are counted with their cause | Worker and dispatcher tests, then e2e | 5 |
| An adopt writes the owner annotation alone, and the object is pruned after a delete in Git | Worker test, envtest | 6 |
| Two API edits end at the later value with no extra commit; a delete in Git is pruned; a refused edit is reapplied | e2e | 6 |
| The operator alone, and the applier alone, restarted mid-apply: the run is followed, or asked again (unit tests and envtest cover it today) | e2e | 7 |
| Both restarted mid-apply: an edit made while down is kept, nothing half applied reaches Git, and a commit that is gone fails cleanly | e2e | 7 |
| Each of Flux's document shapes decrypts with the Secret a `GitTarget` creates; a document no key opens names its file | Ported tests, envtest | 8 |
| The operator cannot read a key Secret, and no plaintext reaches status, events, logs, metrics or the report | Chart RBAC test; a marker value searched for after e2e | 8 |
| kcp honors `resourceVersion` on a server-side apply, which the whole report rests on; 75 `ConfigMap`s take under 2 seconds through a kubeconfig | A run on kcp, before the rest of step 9 | 9 |
