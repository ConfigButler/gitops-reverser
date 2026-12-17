# Plan: folder-apply, an applier in a process of its own

Status: **built.** The [guide](../bi-directional-folder-apply.md) is how to use it, and an e2e
spec [shows it](#seeing-it-work). Next is its first adopter, gitops-api, which applies into kcp workspaces.

folder-apply is GitOps Reverser's own applier, beside Flux and Argo CD. Think of it as
`kubectl apply -k` behind one HTTP call: the operator sends a folder, and the answer says whether the
apply succeeded, and which versions it wrote. Each folder is a `FolderApplier`. The operator asks it
through a `FolderApplyClaim` ([protocol](folder-apply-protocol.md), [name](decision-applier-name.md)).

## The bar is Flux

**folder-apply does what Flux does for a folder, and no more.** Where Flux has a rule, it is ours, except
for [three defaults](../../cmd/folder-apply/README.md#three-defaults-that-were-chosen-for-safety) that leave
objects in the cluster. Where Flux accepts a limit, so do we. It exists for two reasons:

- **It applies the exact commit, through our own render.** There is no artifact to wait for, and
  nothing to suspend and resume.
- **It sends fewer requests**, so the branch holds its pushes for a shorter time: a third fewer for a commit that
  changes every object, and [half as many](#speed-and-why-the-request-count-decides-it) for one that changes a
  single object.

**Audit has to work, as for Flux and Argo CD.** It names who made an edit. Until the cluster's audit facts
arrive, the `GitTarget` says `AuditRequired` and no apply is asked for. folder-apply is no way around that
([what we do not do](../what-we-do-not-do.md#apply-a-folder-back-on-a-cluster-that-sends-no-audit-events)).

Three rules from [architecture.md](../architecture.md) decide every question below:

1. **The Kubernetes API is the source of truth.** What the API shows is mirrored. Nothing is kept out
   of Git because we are unsure who wrote it.
2. **Nobody restarts in the middle of an apply** (assumption 8). When it happens anyway, the next
   snapshot mirrors what the cluster holds.
3. **An object belongs to one applier.** Nothing changes hands by itself.

A change that needs a list of doubtful objects, a retry of a decision, or a status field to explain
either is outside this plan.

## Decisions

| | Decision | Why |
| --- | --- | --- |
| 1 | The operator never deploys. An applier applies a commit when asked, and GitOps Reverser ships one | The ground rule stays true for the operator |
| 2 | Its own Deployment and image, in the same chart, off by default | Git write credentials and cluster write access stay in separate pods |
| 3 | The request carries [the files the folder is built from](#one-list-of-files), and no other | The applier needs no Git credential, and builds what the graph built |
| 4 | It applies as its own ServiceAccount, one it impersonates, or the user of [a kubeconfig](#another-cluster) | The operator needs no write access to any cluster |
| 5 | The operator's ServiceAccount token, a `TokenReview` and RBAC decide who may ask | There is no key to create or rotate |
| 6 | [One answer, when the apply has ended](#the-answer), lists what it wrote. Everything else is an edit | One rule, one comparison, and no stream to follow |
| 7 | [One `FolderApplier` per object](#one-applier-per-object), until a person removes its annotation from the object | A person decides when an object changes hands |
| 8 | [No recovery after a crash](#recovery-after-a-crash) | The same limit as for Flux and Argo CD |
| 9 | Encrypted files are decrypted as Flux does, age first | Folders written for Flux keep working |
| 10 | Audit is required, and the list of what an apply wrote stays | Audit names who made an edit. The list decides which writes are the applier's, so nobody has to know who it writes as |

## Design

### The two objects

Neither side reads the other's object. Only the protocol's calls cross.

| Object | Owned by | Says |
| --- | --- | --- |
| `FolderApplyClaim` | The operator | Which `FolderApplier` to ask, in its own namespace. `status.operation` records the apply asked for |
| `FolderApplier` | folder-apply | What to apply (`repository`, `branch`, `path`, `ignore`), where (`kubeConfig`, `targetNamespace`), as whom (`serviceAccountName`), `prune` and `timeout`. Its status holds the last operation and the inventory |

### How an apply runs

1. The branch worker flushes, holds its pushes, and sends the commit with its files.
2. The applier builds the folder and stores the objects it is about to apply in its inventory.
3. It applies in Flux's order and stages. Each stage starts with [a dry run](#a-dry-run-for-each-stage) of all
   its objects, and then writes [those that would change](#only-what-would-change). Each write carries the version
   read, so the owner that was checked is still the owner when the write lands.
4. When every write succeeded, it [prunes](#prune-and-the-inventory) and stores the inventory.
5. It answers, and the branch worker pushes again.

#### A dry run for each stage

Every object of a stage is sent as a dry run before anything of that stage is written. When the API server
refuses one, the run fails and the stage is left as it was. The stages before it stay applied: a custom resource
can only be checked once its CRD is in the cluster. `ssa.ApplyAll` does the same for Flux.

A dry run follows the rules of the write it stands for: the owner, the version read, and the objects that are
left alone. It makes no version, so it is never in the answer.

#### Only what would change

The answer of the dry run is compared with the object as it was read, by Flux's rule: the labels, the annotations,
and the rest without `metadata` and `status`. When nothing differs, no write is sent. Always written are an object
that does not exist yet, and one whose fields were just [taken over](#a-field-that-leaves-git). An object that is
left unwritten stays in the inventory, so it is still pruned once it leaves the folder.

**An edit made after the dry run, to an object the commit does not change, therefore stays.** An edit to an object
the commit does change, or whose fields are taken over, can still be overwritten, as with Flux, and is then
[put back](#telling-the-appliers-writes-from-edits).

#### A field that leaves Git

As in Flux, the fields that `kubectl` managers hold are taken over before the apply, so a field
removed from Git also leaves the cluster. `--override-manager` names more managers. The patch that
takes them over makes a version of its own, and is listed in the answer like any other write.

That patch is a write, so it comes after the dry run. A commit that is only valid without a field `kubectl` set is
then refused, when no apply came between the edit and it, as with Flux
([an example](../bi-directional-folder-apply.md#a-commit-is-refused-over-a-field-that-is-not-in-it)).

### The answer

```json
{
  "id": "2026-12-15T10:07:40.12Z",
  "commit": "c0ffee1",
  "phase": "Succeeded",
  "written": [{"uid": "6d0c…", "version": "48230"}],
  "deleted": ["91ab…"]
}
```

`phase` is the yes or no. A `Failed` run adds its `cause`, and a `reason` in words, and lists what it
wrote before it failed. An object the apply left unchanged is not listed, since no version was made.

The status code comes at once, so a refusal is known at once. The body comes when the apply has ended.
If the connection breaks before that, the operator asks for `runs/{id}`, which is the same answer, until
the run has ended. The applier keeps the lists of its last run in memory only.

### Telling the applier's writes from edits

The list is there for one case. Somebody edits an object during an apply whose commit changes that object too, and
the apply then writes the older value over it. The watch delivers both. Without the list, the older value would be
mirrored, and the edit would be gone from Git.

1. **While an apply runs, the worker holds the events of that applier's folders.** This delays
   nothing, because no push goes out during an apply.
2. **When the answer is in, each held event is decided.** A version in `written`, or an object in
   `deleted`, is the applier's, and is dropped. Every other event is an edit, and is mirrored. An edit
   the applier wrote over is applied again, as with Flux.
3. **Nothing is held after that.** The wait ends with the answer, or after the 5 minutes the push hold
   already allows. An event that comes later is decided when it arrives, by the same comparison.

A listed version is remembered until its event arrives or a relist covers its object, since the answer
can be faster than the watch.

#### A write whose answer is lost

The applier reads the object again. At the version it read before, the write did not land, and is sent
again. Otherwise the run fails with `NoAnswer`, and the operator asks again after its backoff. An answer of
`500` is treated the same way, since such a write can have landed. One that gets it on every try, and changed
nothing, was refused: `WriteRefused`.

If that write did land, it is not in the list, so it is mirrored. Normally that changes nothing, since it
holds what the commit holds. **The accepted cost:** when somebody edited the same object during that
apply, and the lost write reverted the edit, Git gets the reverted value. A missing audit fact costs
the same with Flux
([what we do not do](../what-we-do-not-do.md#keep-an-applys-edits-safe-when-an-audit-fact-does-not-arrive)).

#### A save made during an apply

A `CommitRequest` filed during an apply waits for the apply to end, because the edits made before it
are still held. It then attaches as usual, and its `attachTimeout` counts from there. It may include an
edit made shortly after it.

### Recovery after a crash

There is none.

- **The applier stops:** the run is `Interrupted`, its lists are gone, and the operator asks again after
  its backoff. What it wrote is mirrored, and holds what the commit holds.
- **The operator stops:** the applier finishes its run. The new operator starts from fresh snapshots.
- **The cluster is left half applied, and the operator starts then:** its first snapshot mirrors the
  cluster, which can revert in Git the part of the commit that was not applied. The commit is still in
  the history. This is documented, and not guarded against.

### Prune and the inventory

The inventory lists each applied object with its `uid`. After an apply whose writes all succeeded, an
object that left the folder is deleted when its `uid` is unchanged and it still names this
`FolderApplier` as its owner. Never deleted are a `Namespace`, a CRD, an object annotated
`configbutler.ai/prune: disabled` or `configbutler.ai/reconcile: disabled`, and one that Flux or Argo CD marks.
Deleting a `FolderApplier` deletes nothing in the cluster. Flux
deletes more here, and [the README](../../cmd/folder-apply/README.md#if-you-know-flux) says why we do not.

**An emptied folder has everything that was applied from it deleted,** as with Flux. The operator sends an empty
list for it. It sends none for a folder the commit does not hold, since that would look the same. The operator owns
the folder, so a missing one is made again by its `GitTarget`'s resync before any apply goes,
[as for every applier](../bi-directional.md#when-gitops-reverser-asks-for-an-apply).

An object the apply just wrote or read is never deleted, whatever name the inventory has for it. kustomize
puts a namespace on a cluster-scoped custom resource it does not know, so after a change of the namespace the
same object is in the inventory under its old name. Its `uid` is what tells, and the inventory keeps it under
the new name, so the object is still pruned when it leaves the folder.

### One applier per object

Every object folder-apply writes names its `FolderApplier` in the annotation
`configbutler.ai/folder-applier`. An apply that meets an object of another `FolderApplier` fails with
`OwnedByAnother`, names the owner, and writes nothing of that stage. The operator does not try to
solve it.

In a folder that is applied back, an object another applier owns is not mirrored. That rule exists for
Flux and Argo CD, and must read our annotation too. It must also hold for a deletion, whose event
carries the object's last version: otherwise the old folder's prune removes the file from the new
folder in Git. The event says everything needed, so nothing is remembered about the object.

**To move an object to another folder**, a person removes that annotation with `kubectl`, and then moves the
object in one commit. An object without an owner is anyone's to apply, and no prune deletes it, so the order in
which the two folders are applied does not matter. Without removing it, the move deletes the object and creates
it again: that is downtime for a `Deployment`, and can lose the data of a `PersistentVolumeClaim`
([the guide](../bi-directional-folder-apply.md#move-an-object-to-another-folder)).

### Limits

- 4 runs at once, with 4 writes each, as in Flux. A fifth run is answered `429`, and asked again.
- The files of a request may hold 5.4 MiB, the whole request 32 MiB, and the inventory 1.25 MiB, which is about 7,000 objects.
- 4 runs of the largest requests fit the chart's 768 MiB, with the objects they read. A run keeps its objects as
  JSON until it sends them, since decoded they take ten times the memory.
- One replica serves every `FolderApplier`.

### One list of files

The operator lists the files a folder is built from once for each commit
([`source_files.go`](../../internal/depgraph/source_files.go)). The request carries those files, and the
dependency graph draws what is applied from the same rules, so the two cannot disagree:

1. Leave out what `.sourceignore` and `spec.ignore` name.
2. With a `kustomization.yaml`, take the files its build reads. Without one, take every YAML file that is
   left, less Flux's default exclusions, and what the builds below the folder read.
3. When the graph cannot finish the build, take the files its kustomizations name too, with those named in
   their generator and transformer configurations, and every file that is left in the folder. folder-apply can
   succeed where the graph cannot, since it decrypts first, and otherwise its error is the one to show.

A file that is missing from the list is an object that is pruned. So the list is read from the commit the
request names and from no other: when that tree cannot be read, nothing is sent, and the attempt is tried again.

The graph alone cannot replace `spec.ignore`: in a folder without a `kustomization.yaml` every YAML file is a
manifest to apply, and a CRD that is kept there as a copy looks like any other. What a Flux source leaves out
stays in [the graph's backlog](dependency-graph-plan-and-backlog.md).

### Another cluster

- The kubeconfig is read for each run, so a renewed one is used at once. It is checked as a
  `KubeProvider`'s is, with the same code.
- Each run has a REST mapper of its own, since each cluster serves its own types, and two kcp workspaces serve
  different ones.
- `--kube-api-qps` and `--kube-api-burst` hold for it too. A client made from a kubeconfig otherwise falls back
  to 5 requests a second, which is what makes Flux slow on kcp: 75 `ConfigMap`s then take 13 seconds.
- The decryption key and the `FolderApplier`'s status stay in the cluster folder-apply runs in.
- A kubeconfig that impersonates a user keeps doing so, unless `serviceAccountName` names who to apply as.
- `kubeConfig` is immutable, as the folder is: the inventory names the objects of one cluster. `targetNamespace`
  can change, as in Flux, since each entry names its namespace.

kcp honors `resourceVersion` and field conflicts on a server-side apply, which every write depends on. The e2e
spec tests that first. One thing differs: the first write after a create makes a version there even when it changes
nothing, as kcp then stores its `kcp.io/cluster` annotation. folder-apply does not send
[such a write](#only-what-would-change).

### Encrypted files

folder-apply decrypts what Flux can decrypt, with the same `spec.decryption` and the same Secret layout.
kustomize-controller's decryptor is ported, with its notice, and only age is supported.

- The private key is read per apply by folder-apply alone. The operator sends the files encrypted.
- No plaintext reaches a status, event, log, metric or the answer. SOPS, kustomize and the API server can
  all quote a value in an error, so about a decrypted object their words are left out.
- Without `spec.decryption`, or with a missing or wrong key, the apply fails with `BuildFailed` and writes
  nothing.
- As in Flux, the MAC of a file is not checked, since a kustomization may change a field beside the
  encrypted ones.

## Speed, and why the request count decides it

On a cluster that limits requests, the count is the time. For a folder of 75 `ConfigMap`s:

| The commit changes | folder-apply | Flux |
| --- | --- | --- |
| All 75 | 151 requests, 107 ms | 225 requests, 436 ms |
| One of them | 77 requests, 52 ms | 151 requests, 291 ms |

Both send a dry run of each object, and a write for each that would change. The gain is in the read: Flux reads each
object by itself, and folder-apply reads all objects of a kind in a namespace with one list, 100 at a time.

That list also carries the objects beside the folder. A folder of 75 small `ConfigMap`s, next to 20 of 32 KB that are
not in it, reads 706 KB. Only the folder's own objects are kept, until each is compared with its dry run.

The counts are pinned by `TestApply_SendsADryRunForEachObjectAndAWriteForEachThatChanges`. The times are medians of
five rounds of [`speed_test.go`](../../internal/folderapply/speed_test.go), on one machine.

## Where the code lives

`cmd/folder-apply` and `internal/folderapply` are folder-apply's side, with their own binary and
image. `depguard` keeps the operator's packages out of them, so they can move to a repository of their
own later. One small package is used by both sides: the protocol.

## Steps

Each step is one pull request.

1. **folder-apply for its own cluster: built.** The process, its protocol, the operator's side, the audit gate and
   [the guide](../bi-directional-folder-apply.md).
2. **Decryption: built.** [Encrypted files](#encrypted-files), with age keys.
3. **Another cluster, and choosing what is applied: built.** `spec.kubeConfig` and `spec.targetNamespace`, for a
   kcp workspace, and leaving files and objects alone. Each has the meaning it has in Flux.

### Seeing it work

One e2e spec is also the demo. It runs the operator and folder-apply on a real cluster whose audit events
arrive, and prints each step, with the author of each commit:

| Do | See |
| --- | --- |
| Push a `ConfigMap` to Git | The cluster has it |
| Edit it with `kubectl` | Git has the edit, in one commit by the person who made it |
| Edit it while an apply of an older value runs | Git has the edit, and the cluster ends with it |
| Push something the API server refuses | The claim says `Failed` and why, and nothing beside it is applied. The next good commit is |
| Remove its file from Git | The cluster no longer has it |
| Push an encrypted `Secret`, without a key and then with one | The apply fails and names the file. Then the cluster has the `Secret`, and no commit follows |
| Edit that `Secret` with `kubectl` | Git has the edit, encrypted, and the next apply keeps it |
| Do all this on a cluster whose audit events do not arrive | The `GitTarget` says `AuditRequired`, and nothing is applied |

```bash
E2E_LABEL_FILTER=folder-apply task test-e2e
```

A second spec does it on kcp: it applies a repository into a workspace, mirrors an edit made there, and deletes
there what leaves Git.

```bash
SOURCE_CLUSTER_LABEL_FILTER='folder-apply && source-cluster' task test-e2e-source-cluster
```

## Not planned

- What Flux does beyond applying a folder: sources, intervals, drift correction, Helm, `dependsOn`,
  hooks and notifications. Use Flux with a `FluxClaim`.
- What Flux does not do either: recovering a half-applied folder, moving an object between folders by
  itself, finding out who made a write whose answer was lost, or refusing to overwrite a concurrent edit.
