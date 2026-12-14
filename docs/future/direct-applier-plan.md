# Plan: a direct applier

Status: **plan**, nothing built. Written against the model of #554 and #556 (audit decides who wrote
a version, no push while an apply runs), which this plan assumes have merged.

A third applier kind beside `FluxClaim` and `ArgoCDClaim`. In this kind, GitOps Reverser applies a
plain or kustomize folder to the source cluster itself, with server-side apply from Go, at the
commit the branch worker just published.

## Conclusion

- **Build it inside GitOps Reverser, in Go, never as a `kubectl` subprocess.** The build is the
  kustomize render GitOps Reverser already runs for its graph
  ([`kustomize_render.go`](../../internal/manifestanalyzer/kustomize_render.go)). The apply is
  Flux's own server-side apply library, `fluxcd/pkg/ssa`, which brings staged ordering, waiting for
  CRDs, skipping unchanged objects and deleting by inventory. A subprocess gives no structured
  error per object and no response per write, and the response is what makes this kind worth
  having (next point). It would also add a second binary to pin.
- **The main gain is knowing which writes are the applier's.** The applier gets the `uid` and
  `resourceVersion` of each of its writes from the API server's answer. So the branch worker can
  tell the applier's writes from edits without an audit fact. Applying back then works on a cluster
  that sends no audit events, which #554 declines in [what-we-do-not-do.md](../what-we-do-not-do.md).
- **Speed is the second gain.** No source fetch, no artifact, no suspend and resume, no polling of
  another controller's status, and a request rate of our own choosing. An apply ends when its last
  write is answered, so the hold on pushes ends at once.
- **The price is that GitOps Reverser becomes a deployer.** That reverses a ground rule, needs
  write credentials in the operator, and makes prune our code. A bug then changes a cluster as well
  as Git. Some cases stay unsupported, but none of these costs is hidden.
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
   its first write, as today. On start, an operation recorded as running is applied again at its
   commit, before the initial snapshots of the `GitTarget`s it covers. This matches what Flux does
   today: edits made to those objects while the operator was down are overwritten, as Flux's
   finished apply would overwrite them.
5. **The name.** Recommended: `DirectApplier`. [definitions.md](../definitions.md#applying-back)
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
| Render fidelity: Flux may substitute `${...}` or patch from the `Kustomization`'s spec, which the folder does not hold | The build the graph checks is the build that is applied, so the folder is all the context there is |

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
3. It applies with `ApplyAllStaged` under the field manager `gitops-reverser-applier`, through a
   client that impersonates the named identity, with its own rate limiter.
4. Every write's answer is reported to the worker as it arrives
   ([next section](#telling-the-appliers-writes-from-edits)).
5. It writes the new inventory, then prunes. It reports `Succeeded` or `Failed`; `Progress` reads
   this from memory, since the apply runs in the process.

A graceful stop waits for a running apply, up to its timeout, before it exits.

### Telling the applier's writes from edits

The applier records the `(uid, resourceVersion)` of every write it sends that is not a dry run. A
watch event is the applier's when its `(uid, resourceVersion)` is in that set. A deletion is the
applier's when its `uid` is one the prune deleted. Everything else is an edit, exactly as today,
and an edit's author still comes from audit when audit is set up.

Three details make the set exact:

- **A write that changed nothing is not recorded.** `fluxcd/pkg/ssa` skips an object whose dry run
  shows no drift. An apply whose answer carries the `resourceVersion` read just before it changed
  nothing and is left out.
- **A person's write between the read and the apply.** If our apply then changes nothing, its
  answer carries the person's version, and the set would claim it. The apply sends the
  `resourceVersion` it read, so the API server answers with a conflict instead, and the apply reads
  again. The spike confirms that server-side apply honors it as a precondition.
- **An event can arrive before the answer.** The worker holds its judgement of an event on an
  object in the attempt's set until the attempt reports that object's write or ends. That is
  milliseconds, against the 3-second audit grace an edit waits today.

With this in place, applying back needs no audit for this kind, and
`ApplierIdentityUnknown` cannot happen.

### Prune and the inventory

- **The inventory lives in the applier's status.** Each entry is group, kind, namespace, name and
  `uid`. Flux keeps its inventory the same way, so the status size limit is the one Flux lives
  with.
- **Prune deletes old inventory minus the new build**, each with a `uid` precondition, so an object
  recreated under the same name is never deleted. The new inventory is written before any delete.
- **An adopt is an inventory update.** The `CatchUp` adopt exists because an applier prunes only
  what it applied. Here the worker's adopt adds the object to the inventory and writes nothing to
  the cluster.
- **Deleting the applier deletes nothing in the cluster.** It stops applying, the way a claim hands
  its applier back.
- **Another applier's objects are not applied.** An object whose live copy carries Flux's owner
  labels or Argo CD's tracking annotation is skipped and reported, as
  [the write path does](../design/apply-trigger.md#another-appliers-objects) for mirroring.

## Steps

Each step is one pull request.

0. **Close the kustomize remote-fetch gap**, at the loader boundary rather than field by field. It
   is a defect today, since the graph build sends requests from inside the cluster. It must be
   closed before a build is ever applied.
1. **Spike, no API.** It measures, in a test against the e2e kcp and k3d clusters:
   - the time to apply 75 `ConfigMap`s, Flux against direct;
   - that every write the applier makes appears in the watch with the `(uid, resourceVersion)` of
     its answer, that an unchanged object makes no version, and that the `resourceVersion`
     precondition conflicts;
   - that prune by inventory with a `uid` precondition works;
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
| Staged apply, the `resourceVersion` precondition, the unchanged skip, prune with a `uid` precondition, impersonation refused without the grant | envtest, against a real API server |
| A write is the applier's exactly when its version is in the set; an event held until the attempt reports it; an edit during the apply asks for a `Repair` | worker unit tests beside the existing applier-writes tests |
| An adopt writes nothing to the cluster and is pruned after a Git-side delete | worker and client unit tests |
| Two API edits end at the later value with no extra commit; a Git-side push is applied; a Git-side delete is pruned; a refused edit is reapplied | e2e, a bi-directional spec for this kind |
| The same on a cluster with no audit route | e2e, a `KubeProvider` without attribution |
| A restart in the middle of an apply finishes the recorded apply before the snapshots | e2e, as the Flux restart-recovery spec does |
| 75 `ConfigMap`s on kcp within the time the spike measured | e2e on kcp |
