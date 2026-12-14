# Plan: a direct applier

Status: **plan**, nothing built. Written against `main` after #554 and #556: audit decides who
wrote a version, pushes are held while an apply runs, and the render-fidelity gate is gone.

A third applier kind beside `FluxClaim` and `ArgoCDClaim`. In this kind, GitOps Reverser applies a
plain or kustomize folder to the source cluster itself, with server-side apply from Go, at the
commit the branch worker last published.

## Conclusion

- **Build it inside GitOps Reverser, in Go, not by running `kubectl` or `kustomize`.** The build
  is the kustomize render GitOps Reverser already runs for its graph
  ([`kustomize_render.go`](../../internal/manifestanalyzer/kustomize_render.go)). The apply is
  Flux's server-side apply library, `fluxcd/pkg/ssa`, which brings staged ordering, waiting for
  CRDs and skipping unchanged objects. The client we hand that library records the API server's
  answer to every write. [Why not the binaries](#why-not-run-kubectl-or-kustomize) explains the
  choice, prune included.
- **The main gain is knowing which writes are the applier's.** The applier gets the `uid` and
  `resourceVersion` of each of its writes from the API server's answer. So the branch worker can
  tell the applier's writes from edits without an audit fact. Applying back then works on a cluster
  that sends no audit events, which [what-we-do-not-do.md](../what-we-do-not-do.md) declines today.
- **Speed is the second gain.** No source fetch, no artifact, no suspend and resume, no polling of
  another controller's status, and a request rate of our own choosing. An apply ends when its last
  write is answered, so the hold on pushes ends at once.
- **The price is that GitOps Reverser becomes a deployer.** That reverses a ground rule, needs
  write credentials in the operator, and makes prune our code. A bug then changes a cluster as well
  as Git. Prune gets its own guards, stricter than `kubectl`'s and Flux's
  ([prune](#prune-and-the-inventory)).
- **Start with a spike that measures, before any API.** It needs no new kind: one folder of 75
  `ConfigMap`s, built and applied into a kcp workspace and into k3d. See [steps](#steps).

## Decisions to make first

Each changes what gets built. The recommendation is first.

1. **The ground rule.** [architecture.md](../architecture.md) says "GitOps Reverser writes Git;
   Flux or Argo CD deploys", and fixing the cluster has been Flux's and Argo CD's job alone. The
   proposal narrows the rule instead of dropping it: *the branch worker never works out what an
   object should be; an applier applies a commit, and the direct applier is one, applying the build
   of a commit verbatim.* If the rule must stay as written, stop here.
2. **Whose credentials an apply uses.** Recommended: the applier names a `ServiceAccount` to
   impersonate, or a kubeconfig `Secret` (for kcp, or a cluster reached by client certificate), and
   one of the two is required. Never the operator's own identity: [rbac.md](../rbac.md) promises a
   reverser that runs "without trusting it with the cluster", and an applier that writes as the
   operator breaks that promise for every install.
3. **Encrypted files.** Recommended for the first version: a folder that holds a SOPS-encrypted
   document is refused (`Configured=False`). Today the write path never holds a private age key.
   Decrypting means reading one, as Flux does with `spec.decryption.secretRef`, inside the process
   that also holds every Git credential. That is a later, separate decision.
4. **A crash in the middle of an apply.** Flux finishes an apply the operator was waiting on, so
   the cluster ends at the asked commit. A direct apply dies with the process and leaves the folder
   half applied. Then the startup snapshots would mirror the half that was not reached, which
   reverts part of the commit in Git. Recommended: the operation is recorded on the applier before
   its first write, as the claims record it today. On start, an operation recorded as running is
   applied again at its commit, before the initial snapshots of the `GitTarget`s it covers. This
   matches what Flux does today: edits made to those objects while the operator was down are
   overwritten, as Flux's finished apply would overwrite them.
5. **What prune may delete.** Recommended for the first version: everything that left the folder,
   except `Namespace`s and `CustomResourceDefinition`s, which are reported as left behind; and
   nothing at all when the build holds no object while the inventory does. Deleting a `Namespace`
   deletes every object in it, and deleting a CRD deletes every custom resource of that type in the
   cluster, so either reaches objects the folder never held. Flux and `kubectl` both delete them.
6. **The name.** Recommended: `DirectApplier`. [definitions.md](../definitions.md#applying-back)
   calls the object that applies a folder an *applier*, and this kind is one, so no claim exists.
   `GitTarget.spec.applierClaimRef` would then name something that is not a claim. Recommended:
   keep the field and add the kind to its enum, and rename it only if a fourth kind comes.

## What gets faster

The time an apply takes is also the time the branch holds its pushes, so every row here shortens
the hold too.

| Step | Flux today | Direct |
| --- | --- | --- |
| Get the commit | The `GitRepository` fetches it; the dispatcher waits for an artifact that holds it | The worker has it; the build reads blobs by hash ([`blob_source.go`](../../internal/git/blob_source.go)) |
| Start | Record, resume the `Kustomization` with a token, wait for kustomize-controller to pick it up | Record, then apply |
| Apply | kustomize-controller's client and rate; an adopter on kcp sees about 5 requests a second per kind, so 75 `ConfigMap`s take about 45 seconds | Our own client and rate; later, only the objects the commit changed ([steps](#steps), later work) |
| End | Poll for the handled token, suspend again, wait for that suspend to be handled | The last write is answered |

## What gets simpler

None of these mechanisms exists for a direct applier. The Flux and Argo CD kinds keep them.

| Today | Direct |
| --- | --- |
| Holding a `Kustomization` suspended: `spec.suspend` ownership, `SuspendOwnedElsewhere`, an external resume suspended again, `Held` and `InControl`, hand-back on delete | Nothing to hold: it applies only when the worker asks |
| A fetched artifact that is not the asked commit (`errStale`), shared sources taking turns, the residual race between the artifact recheck and the reconcile | The commit is applied by its hash |
| An Argo CD sync somebody else started, sync windows, hooks on every sync, `ServerSideApply=true` refused | None |
| Restart recovery of an apply another controller is still running | No apply runs outside the process ([decision 4](#decisions-to-make-first)) |
| `CatchUp` adopt as a full apply, so Flux records an object it can later prune | An update to the inventory, with no write to the cluster ([prune](#prune-and-the-inventory)) |
| `${...}` tokens: Flux may substitute them from the `Kustomization`'s `postBuild`, so a write over a rendered token is refused (`GitPathAccepted`) | Nothing substitutes: the build the graph checks is the build that is applied, tokens included |

Assumptions 4, 6 and 10 in [architecture.md](../architecture.md) (an applier sends no unchanged
object, a held applier applies only when asked, our render is the applier's) hold by construction
for this kind instead of being taken as given.

## What does not go away

- **Two writers on one object.** An edit made while an apply runs is reverted by that apply, and a
  `Repair` puts it back. A faster apply shrinks that time; it does not remove it. The limit stays:
  a second edit to the same object before the `Repair` lands carries the reverted value of the
  first.
- **The flush, the hold and the four reasons.** The branch worker decides when to apply, exactly as
  for Flux and Argo CD. Only the dispatcher's client is new.
- **The folder rule.** The applier applies what GitOps Reverser can build. Remote bases stay
  refused, and generators, patches and overlays are applied as kustomize renders them, which the
  write path already handles.

## What it costs

- **A bug now changes the cluster.** Today the worst outcome of a bad decision is a commit. With
  this kind, a wrong inventory deletes a workload. Prune is the riskiest code in the plan, and the
  only part with no counterpart in GitOps Reverser today.
- **Write access in the operator.** Even through impersonation, the operator needs `impersonate`
  on the named `ServiceAccount`s, and the reach of those accounts becomes the reach of a bug or a
  compromise of the operator. It ships as its own opt-in `ClusterRole`, as the Flux and Argo CD
  applier roles do.
- **Building and applying tenant content in the shared process.** The graph already builds every
  folder in-process, so the build is no new exposure. Applying the result is: the remote-fetch gap
  (a kustomization field other than `resources:` that names a URL is fetched) must be closed first,
  or fetched content could reach a cluster.
- **No health, no `dependsOn`, no hooks.** An apply ends when its writes are answered. Waiting for
  health, ordering between appliers and hooks are not offered. Appliers asked in one round run side
  by side.
- **No tooling.** No `flux get`, no Argo CD UI. The applier's status is the only view.
- **One replica.** The apply runs in the leader. A leader change in the middle of an apply is the
  crash of [decision 4](#decisions-to-make-first).
- **Something to keep current.** `fluxcd/pkg/ssa` and its `fluxcd/cli-utils` fork become direct
  dependencies.

## Why not run kubectl or kustomize

The obvious alternative is `kustomize build <path> | kubectl apply --server-side --prune -f -`,
run as a child process. It is the command a person would type, and its prune is not our code. It
loses on all three things this applier exists for: one render, knowing which writes are ours, and a
prune we can bound. Everything below was read in the source of `kubectl` v0.36.4 and
`fluxcd/pkg/ssa` v0.77.0, the versions in this repository's module cache.

### The build: a second kustomize is a second render

- **Two renderers can disagree.** The graph builds every folder with `sigs.k8s.io/kustomize/api`
  v0.21.2, linked into the operator. A `kustomize` binary, or `kubectl apply -k` (which embeds
  kustomize v0.21.1 in `kubectl` v0.36.4), is a second renderer at its own version. #556 removed
  the render-fidelity gate because the only renders left that differ from ours are `${...}`
  substitutions. A second renderer brings back a gap the graph cannot see: the write path would
  judge edits against one render and apply another.
- **A binary reads a directory.** It needs the commit checked out on disk. The in-process build
  reads blobs by hash from the commit the worker published, so it never opens the worker's
  checkout while the worker writes to it.
- **The remote-fetch gap moves out of reach.** Step 0 closes it at our loader boundary. A
  `kustomize` binary has no such boundary: its own loader fetches what a kustomization names.

### The apply: kubectl's answers come too late, or not at all

- **No answer when any write fails.** `kubectl apply -o json` prints the server's answers as one
  `List` after the last object, and only when every write succeeded: a failed write returns before
  the print. The applier must know its writes after a partial failure most of all, because those
  are the writes the worker has to tell from edits. Without `-o`, `kubectl` prints a line per
  object (`configmap/a serverside-applied`) with no `uid` or `resourceVersion`.
- **No answer while it runs.** The worker holds its judgement of an event until the applier
  reports that object's write. With `kubectl`, that report comes when the process exits, so the
  hold lasts the whole apply instead of one round trip.
- **No precondition.** The answer is only exact if each write carries the `resourceVersion` it was
  computed from ([telling the writes apart](#telling-the-appliers-writes-from-edits)). `kubectl`
  reads nothing first and sends no version, unless we write one into each manifest, which means
  reading every object first: the work `fluxcd/pkg/ssa` already does.
- **No waiting for CRDs.** `kubectl` applies in file order and does not wait for a CRD to be
  established. A folder that holds a CRD and its custom resources fails on its first apply.
  `ApplyAllStaged` applies CRDs, `Namespace`s and `ClusterRole`s first and waits for them.
- **One more thing to ship.** A `kubectl` binary in the image, pinned and scanned, a kubeconfig
  written to disk for each impersonated identity, and the built YAML on disk as well.

### Would kubectl make prune safer?

No. It moves the prune into code we cannot change, with fewer guards than this plan needs. The
risk of a prune sits in four places, and `kubectl` takes over only the last:

1. **What the folder holds now.** That is the build, ours in every design.
2. **What the applier owned before.** That is the inventory: which objects are candidates at all.
3. **The check before a delete.** Whether the live object is still the one the applier applied.
4. **The delete call itself.**

`kubectl` has two prune modes, and neither fits:

- **`--prune -l <selector>`** refuses server-side apply in v0.36.4 ("`--prune` is in alpha and
  doesn't currently work on objects created by server-side apply"). It prunes only objects that
  carry the client-side `last-applied-configuration` annotation. Its inventory is a label
  selector: any object of an allowlisted type that matches, in a namespace this apply wrote to, is
  deleted, whoever made it. An object in a namespace this apply no longer writes to is never
  pruned.
- **`--applyset`** is behind the `KUBECTL_APPLYSET` environment variable, off by default. Its
  inventory is a label, `applyset.kubernetes.io/part-of`, on every member, plus a parent object
  that lists the group-kinds and namespaces. Membership is whatever carries the label, so a copied
  manifest, or a person adding a label, puts an object in the set to be pruned.

Neither mode checks the live object before deleting, and both delete by name with no `uid`
precondition: an object deleted and recreated under the same name between the list and the delete
is deleted. Flux's `DeleteAll` is closer: it reads the object first and skips it unless it carries
the owner labels Flux put on it, or when it is annotated `kustomize.toolkit.fluxcd.io/prune:
disabled`. It also deletes by name with no precondition.

| | `kubectl --prune -l` | `kubectl --applyset` | Flux `DeleteAll` | This plan |
| --- | --- | --- | --- | --- |
| Status | Refuses server-side apply | Off by default | Used by every Flux install | New code |
| Inventory | A label selector, at prune time | A label on each object | The `Kustomization`'s status | The applier's status, with `uid`s |
| Check before delete | Last-applied annotation | None | Owner labels, opt-out annotation | `uid`, other appliers, field manager, opt-out annotation |
| Precondition on delete | None | None | None | `uid` and `resourceVersion` |
| After a failed write | No prune | No prune | No prune | No prune |
| Crash between apply and prune | Found by label next run | Superset kept | Old inventory kept | Superset kept |
| `Namespace` or CRD | Deleted | Deleted | Deleted | Reported, not deleted |

`kubectl` and Flux each get rules right that this plan copies: prune only after every write
succeeded, and keep the old inventory until the prune finishes, so a crash leaves the candidates
known instead of forgetting them. Flux fixed a leak in exactly that step (kustomize-controller
issue #1664: a failed delete dropped the object from the inventory). Those are rules to copy, not
code worth a subprocess.

### What a subprocess would give

- **Crash isolation.** A build or apply that runs out of memory kills the child, not the operator.
  The graph already builds in-process, so the build adds no new exposure; the spike measures the
  memory of a large folder.
- **A command a person can rerun.** `kustomize build | kubectl apply` is easy to reproduce by hand.
  The applier's status names the commit it applied, so `kustomize build` at that commit piped to
  `kubectl diff --server-side` shows a person what the next apply would change.

Neither outweighs an apply whose answers arrive too late to tell our writes from edits, and a
prune whose guards we cannot add to.

## Design

### The kind

`DirectApplier`, namespaced, named from `GitTarget.spec.applierClaimRef` with
`kind: DirectApplier`.

| Field | Meaning |
| --- | --- |
| `spec.kubeProviderRef` | The cluster it applies to, behind that provider's `accessFrom`, as for the claims |
| `spec.path` | The folder it builds, in the repository and branch of the `GitTarget`s that name it, as a `Kustomization`'s `spec.path` |
| `spec.serviceAccountName` or `spec.kubeConfig.secretRef` | Who it applies as; exactly one, enforced by CEL ([decision 2](#decisions-to-make-first)) |
| `spec.prune` | Delete objects that left the folder. Defaults to `true` |
| `spec.timeout` | How long one apply may take before it fails. Defaults to `5m` |
| `status.operation` | The `ApplyOperation` the claims record, so the worker's recovery reads one shape |
| `status.lastAppliedCommit` | The commit of the last apply that succeeded |
| `status.inventory` | What it applied, by group, kind, namespace, name and `uid` |

Its reconciler answers `Configured`: the identity can be impersonated (a `SelfSubjectAccessReview`
for `impersonate`), and the folder holds no encrypted document. The binding check that gives
`SourceMismatch` for a claim becomes: every `GitTarget` naming it writes the same branch, inside
`spec.path`.

### How an apply runs

1. The worker decides and flushes as for any applier. For the attempt it hands over the commit and
   that commit's tree (path to blob), read on the worker's goroutine.
2. The dispatcher's new client, `internal/applier/direct.go`, records the operation (`Requested`).
   Then it builds `spec.path` from the tree, reading blobs by hash, and never opens the checkout.
3. It writes the superset of the old inventory and the new build to `status.inventory`.
4. It applies with `ApplyAllStaged` under the field manager `gitops-reverser-applier`, through a
   recording client ([next section](#telling-the-appliers-writes-from-edits)) that impersonates
   the named identity, with its own rate limiter.
5. Every write's answer is reported to the worker as it arrives.
6. If every write succeeded, it prunes ([prune](#prune-and-the-inventory)) and writes the new
   inventory. It reports `Succeeded` or `Failed`; `Progress` reads this from memory, since the
   apply runs in the process.

A graceful stop waits for a running apply, up to its timeout, before it exits.

### Telling the applier's writes from edits

The applier records the `(uid, resourceVersion)` of every write it sends that is not a dry run. A
watch event is the applier's when its `(uid, resourceVersion)` is in that set. A deletion is the
applier's when its `uid` is one the prune deleted. Everything else is an edit, exactly as today,
and an edit's author still comes from audit when audit is set up.

`fluxcd/pkg/ssa` does not hand back the server's answers: it applies a deep copy of each object
and returns only an action per object (`Created`, `Configured`, `Unchanged`). So the answers are
taken one layer down. `ssa.NewResourceManager` takes a controller-runtime `client.Client`; the
applier passes a recording client that wraps the impersonating one. Its `Patch` calls the inner
client, which fills the object with the server's answer, and reports the answer when the patch is
not a dry run.

Three details make the set exact:

- **A write that changed nothing is not recorded.** `fluxcd/pkg/ssa` skips an object whose dry run
  shows no drift, so no patch is sent. A patch whose answer carries the `resourceVersion` the
  recording client read before sending it changed nothing and is left out.
- **A person's write between the read and the apply.** If our apply then changes nothing, its
  answer carries the person's version, and the set would claim it. The recording client keeps the
  `resourceVersion` of its last read of each object and sends it with the apply, so the API server
  answers with a conflict instead. On a conflict it reads again and applies once more at the new
  version. The spike confirms that server-side apply honors the version as a precondition.
- **An event can arrive before the answer.** The worker holds its judgement of an event on an
  object in the attempt's set until the attempt reports that object's write or ends. That is
  milliseconds, against the 3-second audit grace an edit waits today.

With this in place, applying back needs no audit for this kind, and
`ApplierIdentityUnknown` cannot happen.

### Prune and the inventory

The inventory lives in the applier's status: group, kind, namespace, name and `uid` of each
object. Flux keeps its inventory the same way, so the status size limit is the one Flux lives with.

**When prune runs.** Only after every write of the attempt succeeded; a failed write fails the
attempt and deletes nothing. Never when the build holds no object while the inventory does
([decision 5](#decisions-to-make-first)): an emptied folder is more often a mistake than a wish
to delete everything, and refusing it loses nothing. The objects stay, and the applier reports
why.

**What is a candidate.** The old inventory minus the new build, by group, kind, namespace and name.
Because step 3 of an apply wrote the superset first, a crash before the prune leaves the
candidates in the inventory, and the next apply prunes them.

**The check before each delete.** The applier reads the live object and deletes it only if all of
these hold. Otherwise the object is dropped from the inventory and reported, never deleted.

- Its `uid` is the one in the inventory, so it was not deleted and recreated by someone else.
- It is not in another direct applier's inventory on the same cluster. Two folders can hold the
  same object through a shared base, and one folder's delete must not remove the other's object.
- It carries no other applier's marks: Flux's owner labels or Argo CD's tracking annotation, as
  [the write path checks](../design/apply-trigger.md#another-appliers-objects) for mirroring.
- The field manager `gitops-reverser-applier` still owns a field of it, so nobody took the whole
  object over.
- It is not a `Namespace` or a CRD, and has no `configbutler.ai/prune: disabled` annotation.

**The delete.** It carries `uid` and `resourceVersion` preconditions from that read, so a change
made between the check and the delete makes the API server refuse it; the applier then reads and
checks again. Deletes run in the reverse of the apply order, with background propagation, as
Flux's do.

**An adopt is an inventory update.** The `CatchUp` adopt exists because an applier prunes only
what it applied. Here the worker's adopt adds the object, with its `uid`, to the inventory and
writes nothing to the cluster.

**Deleting the applier deletes nothing in the cluster.** It stops applying, the way a claim hands
its applier back.

**Another applier's objects are not applied either.** An object whose live copy carries Flux's
owner labels or Argo CD's tracking annotation is skipped and reported.

## Steps

Each step is one pull request.

0. **Close the kustomize remote-fetch gap**, at the loader boundary rather than field by field. It
   is a defect today, since the graph build sends requests from inside the cluster. It must be
   closed before a build is ever applied.
1. **Spike, no API.** It measures, in a test against the e2e kcp and k3d clusters:
   - the time to apply 75 `ConfigMap`s, Flux against direct;
   - that the recording client sees every write `ApplyAllStaged` sends, that every such write
     appears in the watch with the `(uid, resourceVersion)` of its answer, that an unchanged
     object makes no version, and that the `resourceVersion` precondition conflicts;
   - that prune by inventory with `uid` and `resourceVersion` preconditions works;
   - the memory of a build and apply of a large folder.

   The numbers decide whether step 2 happens. They go in the PR body and in this page.
2. **The applier**, one commit per part: the kind and its reconciler, the client, the worker
   judging writes from the version set, the inventory and prune, the opt-in `ClusterRole`, then e2e
   and docs. The docs are a `bi-directional-direct.md` guide, [configuration.md](../configuration.md),
   [rbac.md](../rbac.md), the ground rule in [architecture.md](../architecture.md), and
   [definitions.md](../definitions.md).

Later, each on a measured need: apply only the objects a commit changed (a converge still applies
all), SOPS decryption ([decision 3](#decisions-to-make-first)), and waiting for health, which a
`CommitRequest` that finishes when healthy would use.

## What proves it

| Claim | Test |
| --- | --- |
| Staged apply, the `resourceVersion` precondition, the unchanged skip, impersonation refused without the grant | envtest, against a real API server |
| The recording client reports every answer of a non-dry-run patch, and a conflict reads again | client unit tests, then envtest |
| Prune skips a recreated object, another direct applier's object, a Flux or Argo CD object, an object taken over, a `Namespace`, a CRD and an annotated object; a change between check and delete is refused | envtest, one case each |
| No prune after a failed write or for an empty build; a crash before the prune leaves the superset, and the next apply prunes it | client unit tests |
| A write is the applier's exactly when its version is in the set; an event held until the attempt reports it; an edit during the apply asks for a `Repair` | worker unit tests beside the existing applier-writes tests |
| An adopt writes nothing to the cluster and is pruned after a Git-side delete | worker and client unit tests |
| Two API edits end at the later value with no extra commit; a Git-side push is applied; a Git-side delete is pruned; a refused edit is reapplied | e2e, a bi-directional spec for this kind |
| The same on a cluster with no audit route | e2e, a `KubeProvider` without attribution |
| A restart in the middle of an apply finishes the recorded apply before the snapshots | e2e, as the Flux restart-recovery spec does |
| 75 `ConfigMap`s on kcp within the time the spike measured | e2e on kcp |
