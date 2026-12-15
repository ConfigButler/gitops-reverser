# Plan: folder-apply, an applier in a process of its own

Status: **steps 0 to 7 are built.** The [guide](../bi-directional-folder-apply.md) is how to use it, and an e2e
spec [shows it](#seeing-it-work). Next is [step 8](#step-8-the-first-adopter-on-kcp).

folder-apply is GitOps Reverser's own applier, beside Flux and Argo CD. Think of it as
`kubectl apply -k` behind one HTTP call: the operator sends a folder, and the answer says whether the
apply succeeded, and which versions it wrote. Each folder is a `FolderApplier`. The operator asks it
through a `FolderApplyClaim` ([protocol](folder-apply-protocol.md), [name](decision-applier-name.md)).

## The bar is Flux

**folder-apply does what Flux does for a folder, and no more.** Where Flux has a rule, it is ours.
Where Flux accepts a limit, so do we. It exists for two reasons:

- **It applies the exact commit, through our own render.** There is no artifact to wait for, and
  nothing to suspend and resume.
- **It sends fewer requests**, so the branch holds its pushes for a shorter time.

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
| 3 | The request carries the files the build reads | The applier needs no Git credential, and builds what the graph built |
| 4 | It applies as its own ServiceAccount, or one it impersonates | The operator needs no write access to any cluster |
| 5 | The operator's ServiceAccount token, a `TokenReview` and RBAC decide who may ask | There is no key to create or rotate |
| 6 | [One answer, when the apply has ended](#the-answer), lists what it wrote. Everything else is an edit | One rule, one comparison, and no stream to follow |
| 7 | [One `FolderApplier` per object](#one-applier-per-object), and `spec.takeOverFrom` is the only exception | A person decides when an object changes hands |
| 8 | [No recovery after a crash](#recovery-after-a-crash) | The same limit as for Flux and Argo CD |
| 9 | Encrypted files are decrypted as Flux does, age first | Folders written for Flux keep working |
| 10 | Audit is required, and the list of what an apply wrote stays | Audit names who made an edit. The list decides which writes are the applier's, so nobody has to know who it writes as |

## Design

### The two objects

Neither side reads the other's object. Only the protocol's calls cross.

| Object | Owned by | Says |
| --- | --- | --- |
| `FolderApplyClaim` | The operator | Which `FolderApplier` to ask, in its own namespace. `status.operation` records the apply asked for |
| `FolderApplier` | folder-apply | What to apply (`repository`, `branch`, `path`), as whom (`serviceAccountName`), `prune`, `takeOverFrom` and `timeout`. Its status holds the last operation and the inventory |

### How an apply runs

1. The branch worker flushes, holds its pushes, and sends the commit with its files.
2. The applier builds the folder and stores the objects it is about to apply in its inventory.
3. It applies in Flux's order and stages. Each write carries the version read, so the owner that was
   checked is still the owner when the write lands.
4. When every write succeeded, it [prunes](#prune-and-the-inventory) and stores the inventory.
5. It answers, and the branch worker pushes again.

#### A field that leaves Git

As in Flux, the fields that `kubectl` managers hold are taken over before the apply, so a field
removed from Git also leaves the cluster. `--override-manager` names more managers. The patch that
takes them over makes a version of its own, and is listed in the answer like any other write.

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

The list is there for one case. Somebody edits an object during an apply, and the apply then writes the
older value over it. The watch delivers both. Without the list, the older value would be mirrored, and the
edit would be gone from Git.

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
again. Otherwise the run fails with `NoAnswer`, and the operator asks again after its backoff.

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
`configbutler.ai/prune: disabled`, one that Flux or Argo CD marks, and anything at all when the folder
is empty. Deleting a `FolderApplier` deletes nothing in the cluster.

### One applier per object

Every object folder-apply writes names its `FolderApplier` in the annotation
`configbutler.ai/folder-applier`. An apply that meets an object of another `FolderApplier` fails with
`OwnedByAnother`, names the owner, and writes nothing of that stage. The operator does not try to
solve it.

In a folder that is applied back, an object another applier owns is not mirrored. That rule exists for
Flux and Argo CD, and must read our annotation too. It must also hold for a deletion, whose event
carries the object's last version: otherwise the old folder's prune removes the file from the new
folder in Git. The event says everything needed, so nothing is remembered about the object.

**To move an object to another folder**, a person does it in two commits:

1. Add it to the new folder, with the old owner in the new `FolderApplier`'s `spec.takeOverFrom`. The
   new folder takes the object. The old folder's applies may fail until the next step.
2. Remove it from the old folder. Its prune sees another owner, and leaves the object alone.

Then remove the name from `takeOverFrom`. A move in one commit can delete the object and create it
again: that is downtime for a `Deployment`, and can lose the data of a `PersistentVolumeClaim`
([the guide](../bi-directional-folder-apply.md#move-an-object-to-another-folder)).

### Limits

- 4 runs at once, with 4 writes each, as in Flux. A fifth run is answered `429`, and asked again.
- A request may be 8 MiB, and the inventory 1.25 MiB, which is about 7,000 objects.
- One replica serves every `FolderApplier`.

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

75 changed `ConfigMap`s take folder-apply 76 requests and 75 ms, and Flux 225 requests and 430 ms
([`speed_test.go`](../../internal/folderapply/speed_test.go)). folder-apply reads the metadata of a
stage once and sends no dry run. On a cluster that limits requests, the count is the time.

## Where the code lives

`cmd/folder-apply` and `internal/folderapply` are folder-apply's side, with their own binary and
image. `depguard` keeps the operator's packages out of them, so they can move to a repository of their
own later. One small package is used by both sides: the protocol.

## Steps

Each step is one pull request.

**Steps 0 to 7 are built.** The last three made it what it is: folder-apply's own side (step 5), the one answer
with the operator's side of it (step 6), and the audit gate, decryption and
[the guide](../bi-directional-folder-apply.md) (step 7).

### Seeing it work

One e2e spec is also the demo. It runs the operator and folder-apply on a real cluster whose audit events
arrive, and prints each step, with the author of each commit:

| Do | See |
| --- | --- |
| Push a `ConfigMap` to Git | The cluster has it |
| Edit it with `kubectl` | Git has the edit, in one commit by the person who made it |
| Edit it while an apply of an older value runs | Git has the edit, and the cluster ends with it |
| Push something the API server refuses | The claim says `Failed` and why. The next good commit is applied |
| Remove its file from Git | The cluster no longer has it |
| Push an encrypted `Secret`, without a key and then with one | The apply fails and names the file. Then the cluster has the `Secret`, and no commit follows |
| Edit that `Secret` with `kubectl` | Git has the edit, encrypted, and the next apply keeps it |
| Do all this on a cluster whose audit events do not arrive | The `GitTarget` says `AuditRequired`, and nothing is applied |

```bash
E2E_LABEL_FILTER=folder-apply task test-e2e
```

### Step 8: the first adopter, on kcp

Audit has to work there too, and it does: the events of a workspace reach the audit route of its
`KubeProvider` ([kcp workspaces](../kcp-workspaces.md)), which an e2e spec proves for Flux. So this step
needs no exception.

**First, a test that kcp honors `resourceVersion` and field conflicts** on a server-side apply. Every write
depends on it. If kcp does not, this step stops there.

Then these, each with the meaning it has in Flux:

| Field | What it needs beyond the field |
| --- | --- |
| `spec.kubeConfig` | [A client for each target cluster](#a-client-for-each-target-cluster) |
| `spec.targetNamespace` | Describe answers it, and the operator's dependency graph draws it. Otherwise the graph expects every object in the namespace its file names |
| `spec.ignore`, and the repository's `.sourceignore` | [One list of files](#one-list-of-files) |
| `configbutler.ai/reconcile: disabled` on a live object | Nothing: the read before a write already has the annotations |

#### One list of files

The graph and the request do not agree today on which files a folder is built from:

- **The request** carries every file of the folder, a `README.md` and a picture included. Only for files
  outside the folder does it ask the graph. They all count for the 8 MiB.
- **folder-apply** builds a folder without a `kustomization.yaml` from every YAML file below it, less Flux's
  default exclusions, `.sops.yaml` among them.
- **The graph** knows no exclusions. GitOps Reverser writes a `.sops.yaml` in each folder it encrypts, so for
  such a folder without a `kustomization.yaml` the graph says that the build fails, and that what the
  applier applies is not known. Every apply of it then closes every open commit window on the branch.

So the operator makes the list once for each commit, and the graph and the request both use it:

1. Leave out Flux's default exclusions, and what `.sourceignore` and `spec.ignore` name. Describe answers
   `spec.ignore`.
2. With a `kustomization.yaml`, take the files its build reads. Without one, take every YAML file that is
   left, and what the builds below the folder read.
3. When the graph cannot finish the build, take every file that is left. folder-apply can succeed where the
   graph cannot, since it decrypts first, and otherwise its error is the one to show.

The graph alone cannot replace `spec.ignore`. In a folder without a `kustomization.yaml` every YAML file is a
manifest to apply, and a CRD that is kept there as a copy looks like any other.

This is for a `FolderApplier` only. What a Flux source leaves out stays in
[the graph's backlog](dependency-graph-plan-and-backlog.md).

#### A client for each target cluster

- The kubeconfig is read for each run, so a renewed one is used at once.
- Each cluster has its own list of served types. Two kcp workspaces serve different ones.
- `--kube-api-qps` and `--kube-api-burst` hold for it too. A client made from a kubeconfig otherwise falls back
  to 5 requests a second, which is what makes Flux slow on kcp.
- The decryption key and the `FolderApplier`'s status stay in the cluster folder-apply runs in.

#### Done when

- An e2e spec applies a folder into a kcp workspace and mirrors an edit back, in `spec.targetNamespace`.
- An encrypted folder without a `kustomization.yaml` closes no window of another folder when it is applied.
- A folder at the root of a repository leaves out what `spec.ignore` names, and no request carries a file that
  no build reads, unless the graph could not finish the build.
- A test fails when the client for a kubeconfig loses its request rate.

## Not planned

- What Flux does beyond applying a folder: sources, intervals, drift correction, Helm, `dependsOn`,
  hooks and notifications. Use Flux with a `FluxClaim`.
- What Flux does not do either: recovering a half-applied folder, moving an object between folders by
  itself, finding out who made a write whose answer was lost, or refusing to overwrite a concurrent edit.
