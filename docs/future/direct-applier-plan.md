# Plan: a direct applier

Status: **plan**, nothing built. The decision asked now is the spike only
([steps](#steps)); the applier itself waits for its results. Written against `main` after #554
and #556: audit decides who wrote a version, pushes are held while an apply runs, and the
render-fidelity gate is gone.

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
  Applying the exact commit through our own render also removes artifact freshness, suspend and
  resume ownership, and render differences.
- **That gain holds only if no write of the applier's can become an edit.** A write can land while
  its answer is lost, an event can arrive late, and the process can die mid-apply. The plan treats
  each as a protocol question ([unknown outcomes](#a-write-whose-answer-is-lost),
  [recovery](#recovery-after-a-crash)), and the spike injects each before any API exists.
- **Speed is a side gain, not the argument.** No source fetch, no artifact, no suspend and resume,
  no polling of another controller's status. A modest speedup with exact classification is worth
  building; a large one with writes that can silently become edits is not.
- **Encrypted folders are read the Flux way.** A folder Flux can decrypt, the direct applier
  decrypts, with the same Secret. The write path keeps encrypting to public recipients only
  ([encrypted files](#encrypted-files)).
- **The price is that GitOps Reverser becomes a deployer.** That reverses a ground rule, needs
  write credentials in the operator, makes prune our code, and adds a third applier to maintain. A
  bug then changes a cluster as well as Git. Prune gets its own guards, stricter than `kubectl`'s
  and Flux's ([prune](#prune-and-the-inventory)).
- **Next: close the remote-fetch gap, and run the spike.** The spike needs no new kind. It measures
  Flux against direct on equal terms and injects lost answers, late events, partial failures and
  crashes. The applier is built only if every injected case is classified exactly or fails safe.
  See [steps](#steps).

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
3. **Encrypted files.** Recommended: decrypt SOPS as kustomize-controller does, with the same
   `spec.decryption` field, the same Secret layout and the same document shapes, starting with
   age. It is opt-in twice: the applier names the Secret, and the installation lists the applier,
   as it lists a `KubeProvider` that may use `inCluster`. The price is that an install that turns
   it on has one process holding both Git write credentials and private keys; see
   [encrypted files](#encrypted-files). The alternative, refusing every encrypted folder, keeps
   most folders written for Flux out of reach.
4. **A crash in the middle of an apply.** A direct apply dies with the process and leaves the
   folder half applied; the startup snapshots would then mirror the half not reached, which
   reverts part of the commit in Git. Recommended: on start, a recorded operation is finished with
   a server-side apply *without force*, before the initial snapshots of the `GitTarget`s it covers
   are taken. A field someone changed while the operator was down conflicts instead of being
   overwritten, so downtime edits are kept and mirrored. This changes the startup contract; see
   [recovery](#recovery-after-a-crash), which also covers a commit that is gone or cannot apply.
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
| Restart recovery of an apply another controller is still running | No apply runs outside the process; a crash in our own has [its own recovery](#recovery-after-a-crash) |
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
- **The watch and status machinery.** The direct applier is judged by the same streams, snapshots
  and settle rules as the claims, so it removes none of their failure modes. Work on watch and
  status convergence goes on beside the spike, and is not paused for it.

## What it costs

- **A bug now changes the cluster.** Today the worst outcome of a bad decision is a commit. With
  this kind, a wrong inventory deletes a workload. Prune is the riskiest code in the plan, and the
  only part with no counterpart in GitOps Reverser today.
- **Write access in the operator.** Even through impersonation, the operator needs `impersonate`
  on the named `ServiceAccount`s, and the reach of those accounts becomes the reach of a bug or a
  compromise of the operator. It ships as its own opt-in `ClusterRole`, as the Flux and Argo CD
  applier roles do.
- **Private keys in the operator, where decryption is turned on.** kustomize-controller holds
  decryption keys and only read access to Git. An install that lets a direct applier decrypt has
  one process with both. Installs and appliers that do not decrypt keep the guarantee of
  [write-only encrypted secrets](../design/support-boundary/write-only-encrypted-secrets.md): the
  operator cannot decrypt, because it never holds a key.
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
- **A third applier to maintain.** The direct kind is simpler for its users than a claim, but the
  claims stay, so the total code to keep correct grows.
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
| Check before delete | Last-applied annotation | None | Owner labels, opt-out annotation | `uid`, other appliers, opt-out annotation |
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
| `spec.decryption` | `provider: sops` and a `secretRef` in the applier's namespace, as on a `Kustomization` ([encrypted files](#encrypted-files)) |
| `status.operation` | The `ApplyOperation` the claims record, so the worker's recovery reads one shape |
| `status.lastAppliedCommit` | The commit of the last apply that succeeded |
| `status.inventory` | What it applied, by group, kind, namespace, name and `uid` |

Its reconciler answers `Configured`: the identity can be impersonated (a `SelfSubjectAccessReview`
for `impersonate`), and every encrypted document in the folder can be decrypted
([the checks](#checks-made-without-decrypting)). The binding check that gives
`SourceMismatch` for a claim becomes: every `GitTarget` naming it writes the same branch, inside
`spec.path`.

### How an apply runs

1. The worker decides and flushes as for any applier. For the attempt it hands over the commit and
   that commit's tree (path to blob), read on the worker's goroutine.
2. The dispatcher's new client, `internal/applier/direct.go`, records the operation (`Requested`).
   Then it builds `spec.path` from the tree, reading blobs by hash, and never opens the checkout.
3. It writes the superset of the old inventory and the new build to `status.inventory`. An object
   the build adds and the cluster does not hold yet has no `uid` there.
4. It applies with `ApplyAllStaged` under the field manager `gitops-reverser-applier`, with force,
   through a recording client ([next section](#telling-the-appliers-writes-from-edits)) that
   impersonates the named identity, with its own rate limiter.
5. Every write's answer is reported to the worker as it arrives.
6. If every write succeeded, it prunes ([prune](#prune-and-the-inventory)). It then writes the new
   inventory, every entry with its `uid`, and reports `Succeeded`; otherwise `Failed`. `Progress`
   reads this from memory, since the apply runs in the process.

A graceful stop waits for a running apply, up to its timeout, before it exits.

### Telling the applier's writes from edits

Each version of an object is one of three: the applier's, an edit, or unknown for now. The
applier records the `(uid, resourceVersion)` of every write it sends that is not a dry run. A watch
event is the applier's when its `(uid, resourceVersion)` is in that set. A version the set cannot
decide yet is held, never judged an edit by default. Everything else is an edit, exactly as today,
and an edit's author still comes from audit when audit is set up.

`fluxcd/pkg/ssa` does not hand back the server's answers: it applies a deep copy of each object
and returns only an action per object (`Created`, `Configured`, `Unchanged`). So the answers are
taken one layer down. `ssa.NewResourceManager` takes a controller-runtime `client.Client`; the
applier passes a recording client that wraps the impersonating one. Its `Patch` calls the inner
client, which fills the object with the server's answer, and reports the answer when the patch is
not a dry run.

Four details make the set exact:

- **A write that changed nothing is not recorded.** `fluxcd/pkg/ssa` skips an object whose dry run
  shows no drift, so no patch is sent. A patch whose answer carries the `resourceVersion` the
  recording client read before sending it changed nothing and is left out.
- **A person's write between the read and the apply.** If our apply then changes nothing, its
  answer carries the person's version, and the set would claim it. The recording client keeps the
  `resourceVersion` of its last read of each object and sends it with the apply, so the API server
  answers with a conflict instead. On a conflict it reads again and applies once more at the new
  version. So a write of the applier's that lands is always the first version after the one it
  read. The spike confirms that server-side apply honors the version as a precondition; if it does
  not, the set is not exact and the plan stops there.
- **An event can arrive before the answer.** The worker holds its judgement of an event on an
  object in the attempt's set until the attempt reports that object's write or ends. That is
  milliseconds, against the 3-second audit grace an edit waits today.
- **An answer can arrive before the event.** A recorded version stays in the set until the worker
  sees it, not until the attempt ends. A relist of the collection clears the object's entries,
  since a relist is a snapshot and is judged as one.

#### A write whose answer is lost

A write can be stored by the API server while its answer never reaches the client: the connection
breaks, or the request times out after the store. The client then knows nothing about the version
the write made, and a rule of "not in the set, so an edit" would mirror the applier's overwrite
and cancel the `Repair` of the edit it reverted. That is the loss this applier exists to prevent.

So a patch that ends in anything but an answer from the API server (a transport error, a timeout,
a `5xx` that does not say whether it was stored) makes the object *unknown* for the attempt. The
recording client knows the version it read before the write. The worker holds every later version
of that object, and the client resolves the write:

1. It reads the object again. If the version is still the one it read, the write did not land,
   and it applies again as usual. Nothing was ambiguous.
2. Otherwise something landed. With an audit route, the audit fact of each held version decides,
   as it does today.
3. Without one, the content decides. A write of the applier's that landed carries the values the
   dry run returned for every field the folder sets, and because of the precondition it is the
   first version after the one read. (A create has no version to send, so a person's create of
   the same name can come first; it differs, and is judged an edit.) The first held version that
   carries those values is the applier's; one that differs on any such field is an edit, certain.
   Versions after the applier's are judged as usual.

The content rule fails toward the safe side. It can mistake an edit for the applier's write only
when a person set every field of the commit's change, to the commit's values, in the same
milliseconds. Then the fields the folder sets are as the commit has them, and only that person's
changes to other fields (a label added by hand) are missed. They stay in the cluster, and Git gets
them with the object's next mirror. A `Repair` that was pending for the object is kept either way.
The dry run's values, not the build's, are compared, so the API server's defaulting and
normalizing cannot make the applier's own write look like an edit. The spike checks that.

A read that cannot be made before the attempt's timeout fails the attempt, and the rule judges the
versions the watch delivered until then.

#### Deletions

A deletion is the applier's when its `uid` is one the prune deleted. Getting it wrong costs
nothing in Git: the commit being applied has already removed the file, so a deletion judged an
edit writes nothing. A deletion whose answer is lost is resolved by reading the object, as above.

With all of this in place, applying back needs no audit for this kind, and
`ApplierIdentityUnknown` cannot happen.

### Recovery after a crash

Today the initial snapshots gate applying: no applier is asked before a `GitTarget`'s initial
snapshots are in Git ([`apply_state.go`](../../internal/watch/apply_state.go)). A direct applier
whose process died mid-apply reverses that order for the `GitTarget`s it covers: if their
snapshots ran first, they would mirror the half that was not reached and revert part of the commit
in Git.

The startup path:

1. On start, the worker reads `status.operation` of each direct applier it serves. An operation
   recorded as `Requested` or `Running` is recovered; any other leaves the startup as it is today.
2. The `GitTarget`s that name a recovering applier start no collection until the recovery ends.
   The recovery is bounded by `spec.timeout`, so their snapshots wait no longer than that.
3. The recovery builds the recorded commit and applies it with server-side apply *without* force.
4. It prunes as an apply does, and records `Succeeded` or `Failed`. Then the snapshots start.

Why without force: a forced apply makes the applier the owner of every field it sets, so after a
successful apply every such field is the applier's. A field someone else owns at recovery time
was changed after that, by an edit. Without force, the API server answers such a field with a
conflict instead of overwriting it. The recovery drops the conflicting fields from its apply,
applies the rest, and the snapshots then mirror the edited fields as edits. Fields the applier
still owns and that differ from the commit are the half not reached, and they get the commit's
values.

This keeps every edit made while the operator was down. Flux does not quite: it applies once
during the downtime, so an edit made before Flux's apply is overwritten, and one made after it is
kept. A forced replay of the whole folder would be worse than both, since it overwrites downtime
edits on objects the first attempt had already finished.

Two limits:

- **The recorded commit is gone.** The worker's clone was lost with the pod, and the remote no
  longer has the commit (a force-push). The operation is marked `Failed` with a reason, and the
  snapshots start: the half not reached is reverted in Git, in a commit that says so. That is what
  a crash costs today for every applier ([architecture.md](../architecture.md), assumption 8).
- **The commit cannot apply.** An object the API server refuses stays as it is, and the recovery
  ends `Failed` at the timeout at the latest. The snapshots then mirror those objects as they are
  live.

An object adopted into the inventory and not yet applied has fields the applier never owned, so a
recovery leaves its part of the commit unapplied, as a conflict. The spike measures whether that
case needs its own rule.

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

**An entry without a `uid`.** Step 3 writes entries for objects the apply is about to create,
before their `uid`s exist; step 6 fills them in. A crash in between leaves them without one. The
recovery applies the recorded commit, whose build holds every such entry, so its answers fill
them in. An entry still without a `uid` when it becomes a candidate (only possible when the
recovery could not run) is never deleted: it is dropped from the inventory and reported.

**The check before each delete.** The applier reads the live object and deletes it only if all of
these hold. Otherwise the object is dropped from the inventory and reported, never deleted.

- Its `uid` is the one in the inventory, so it was not deleted and recreated by someone else.
- It is not in another direct applier's inventory on the same cluster. Two folders can hold the
  same object through a shared base, and one folder's delete must not remove the other's object.
- It carries no other applier's marks: Flux's owner labels or Argo CD's tracking annotation, as
  [the write path checks](../design/apply-trigger.md#another-appliers-objects) for mirroring.
- It is not a `Namespace` or a CRD, and has no `configbutler.ai/prune: disabled` annotation.

Field ownership is deliberately not checked. Two managers that apply the same value share the
field, so ownership does not show a takeover reliably. And an adopted object (below) has fields
the applier never wrote, so the check would refuse to prune exactly the objects an adopt exists to
make prunable.

**The delete.** It carries `uid` and `resourceVersion` preconditions from that read, so a change
made between the check and the delete makes the API server refuse it; the applier then reads and
checks again. Deletes run in the reverse of the apply order, with background propagation, as
Flux's do.

**When a prune is done.** When the API server accepted the delete, not when the object is gone. A
finalizer can keep an object present for as long as its controller needs. The answer to the
delete is either the object, now carrying a `deletionTimestamp`, or a status that says it is gone.
Accepted is enough for Git: the worker already treats the first version with a
`deletionTimestamp` as the deletion, and snapshots leave terminating objects out
([`scope_resolve.go`](../../internal/watch/scope_resolve.go)), so a lingering object never returns
to Git, across a restart included. The `uid` stays in the pruned set until its `DELETED` event
arrives or a relist no longer lists it, so every later version of it, a controller removing its
finalizer included, is the applier's. The applier's status lists objects whose deletion was
accepted and that are still present, so a stuck finalizer is visible. A commit that adds back an
object still terminating fails that object's apply until it is gone, and the attempt is retried.

**An adopt is an inventory update.** The `CatchUp` adopt exists because an applier prunes only
what it applied. Here the worker's adopt adds the object, with its `uid`, to the inventory and
writes nothing to the cluster.

**Deleting the applier deletes nothing in the cluster.** It stops applying, the way a claim hands
its applier back.

**Another applier's objects are not applied either.** An object whose live copy carries Flux's
owner labels or Argo CD's tracking annotation is skipped and reported.

### Encrypted files

A folder that Flux's kustomize-controller can decrypt, the direct applier decrypts, with the same
Secret and the same result. GitOps Reverser already speaks half of Flux's format: the Secret named
by `GitProvider.spec.encryption.secretRef` holds `*.agekey` entries, the key a `GitTarget` creates
when asked is written there, and the bi-directional e2e hands that same Secret to Flux as its
decryption key. The direct applier reads it from the other side. The write path stays as it is: it
encrypts to public recipients and never holds a private key
([write-only encrypted secrets](../design/support-boundary/write-only-encrypted-secrets.md)).

#### What is taken from Flux

| Part | Flux's | The direct applier's |
| --- | --- | --- |
| The field | `Kustomization.spec.decryption`: `provider: sops`, `secretRef`, `serviceAccountName` | The same field, same names, on `DirectApplier` |
| The Secret | `*.agekey`, `*.asc`, `sops.aws-kms`, `sops.azure-kv`, `sops.gcp-kms`, `sops.vault-token` | The same layout, so one Secret serves the write path, Flux and the direct applier |
| A whole encrypted document | Any kind with a `sops` block, decrypted after the build | The same |
| A `Secret` whose `data` entries are SOPS files | Each entry decrypted after the build | The same |
| `secretGenerator` sources (`envs`, `files`) | Decrypted before the build | The same, with a limit ([one render](#one-render-with-decryption)) |
| Opting a document out | `kustomize.toolkit.fluxcd.io/decrypt: disabled` | The same annotation, so a folder written for Flux means the same thing |

The code is taken too. kustomize-controller's decryptor lives under `internal/`, so it cannot be
imported. It is ported, with its license notice (Apache-2.0, as this repository), onto
`getsops/sops/v3`, the library Flux uses.

#### One render, with decryption

Decryption changes values only. With the usual `encrypted_regex: ^(data|stringData)$`, kind,
name, namespace and key names stay plaintext, so the objects the graph checks are still the objects
that are applied, and only their values differ. Two cases would break that, and are refused:

- **A hashed generator over an encrypted source.** Flux decrypts the source first, so the
  generated name's suffix is a hash of the plaintext. The graph never decrypts, so it would hash
  the ciphertext and name a different object. Allowed only with the hash disabled, which
  [the folder rule](../spec/gittarget-folder-rule.md) already asks of every generator.
- **An `encrypted_regex` that encrypts identity.** A rule that encrypts `metadata` hides which
  object a document is, from the graph and from prune.

How SOPS's message authentication code (MAC) treats a kustomize transformer that changes an
encrypted document's cleartext fields (a common label, a namespace) is checked in the spike. The
target is whatever Flux does with the same build.

#### Where the key and the plaintext may be

- **Opt-in twice.** An applier with no `spec.decryption` refuses an encrypted folder
  (`Configured=False`). One with it decrypts only if the installation lists it
  (`decryptingDirectAppliers`, exact `namespace/name` entries), the way the chart lists the
  `KubeProvider`s that may use `inCluster`. Unlisted, it reports `DecryptionNotAuthorized`.
- **The key, per apply.** The Secret is read when an apply starts, held in memory for that apply,
  and dropped. It is never written to disk and never cached between applies.
- **The plaintext, between the decrypt and the apply.** Never in the checkout, the graph, status,
  events, logs or metrics. An API server error about an encrypted object is reported with its
  field path and without its message, which can quote the value. For the
  [lost-answer content rule](#a-write-whose-answer-is-lost), an encrypted object's dry-run values
  are kept as hashes.
- **The write path cannot reach the decryptor.** A `depguard` rule in `.golangci.yml` forbids
  `internal/git` and `internal/manifestanalyzer` from importing it. "The write path holds no key"
  then fails the build when broken, rather than relying on review.

#### Checks made without decrypting

SOPS keeps each document's recipients in cleartext in its `sops` block, so the reconciler checks
these before any apply, and names the file when one fails:

- **Every encrypted document can be decrypted.** At least one of its recipients has a key in the
  decryption Secret. An age key gives its recipient directly (`filippo.io/age` is already a
  dependency). For a cloud KMS or Vault, only the key identifiers can be compared.
- **What the write path writes, the applier can read.** The recipients the write path encrypts to
  for the folder (`.sops.yaml`, `GitProvider.spec.encryption`) all have a key in the decryption
  Secret. Otherwise a `Secret` mirrored from the cluster would be committed in a form that this
  applier cannot apply. With `recipients.extractFromSecret` on the same Secret, this holds by
  construction.

#### Library or binary

The image already runs the `sops` binary to encrypt. Decryption is a pure function of bytes and a
key, so the arguments against `kubectl` (late answers, a second render, prune) do not apply here.
The choice is about the key:

| | `sops` binary | `getsops/sops/v3` library |
| --- | --- | --- |
| The private key | In the child's environment (`SOPS_AGE_KEY`, readable from `/proc` by the same user) or in a file | In process memory only |
| Flux's decryptor | Rewritten around a subprocess | Ported nearly as is |
| Cloud KMS by workload identity | Credentials handed to the child | As Flux does it |
| Dependencies | None new | The AWS, GCP, Azure and Vault client libraries: a larger image and more for the scan gate |

Recommended: the library. Later, the encryptor moves onto it too, so one version of SOPS encrypts
and decrypts, and the binary leaves the image.

#### Providers, in order

age comes first: it is the key a `GitTarget` creates, and the only kind `GitProvider` encryption
resolves. Then, each on a measured need: PGP (`*.asc`; Flux imports these into a temporary GnuPG
home), cloud KMS and Vault credentials held in the Secret, and workload identity through
`spec.decryption.serviceAccountName`.

#### What does not change

The write path encrypts, stamps each encrypted file with the version it was written from, and never
decrypts ([how unchanged Secrets are kept](../sops-age-guide.md#unchanged-secrets-are-not-rewritten)).
When the direct applier applies a `Secret` that changed in Git, the live version moves past the
stamp, so the file is encrypted again after the next restart, exactly as it is with Flux today.
The applier could avoid that by comparing plaintext, but only if the write path asked a key holder.
That is declined, to keep the write path without a key.

## Steps

Each step is one pull request. Only steps 0 and 1 are proposed now.

0. **Close the kustomize remote-fetch gap**, at the loader boundary rather than field by field. It
   is a defect today, since the graph build sends requests from inside the cluster, so it goes
   ahead whatever the spike shows. It must be closed before a build is ever applied.
1. **Spike, no API.** A test against the e2e kcp and k3d clusters, with the apply in a child
   process so it can be killed. It answers:
   - **Speed, on equal terms.** 75 `ConfigMap`s, Flux against direct, with kustomize-controller's
     `--kube-api-qps` and `--kube-api-burst` set to the direct client's rate, and the same end for
     both: every write answered and seen in the watch.
   - **The set.** The recording client sees every write `ApplyAllStaged` sends; every such write
     appears in the watch with the `(uid, resourceVersion)` of its answer; an unchanged object
     makes no version; the `resourceVersion` precondition conflicts.
   - **Lost answers.** A proxy between the client and the API server forwards a write and drops
     its answer. The write is resolved by the read or by the content rule, and the content rule
     never takes the applier's write for an edit, defaulted and normalized fields included.
   - **Late events.** The watch delivers events late, before and after the answers.
   - **Partial failure.** One object refused by the API server in the middle of a folder: the
     attempt fails, nothing is pruned, and every write that landed is in the set.
   - **Crashes.** A kill after the superset write, after a create and before its `uid` is stored,
     in the middle of a prune, and while a finalizer holds a pruned object. Each recovery, without
     force, ends where [recovery](#recovery-after-a-crash) says, and keeps an edit made while the
     process was down.
   - **Memory** of a build and apply of a large folder, and the image size with
     `getsops/sops/v3` linked in.
   - **Decryption.** One document of each shape, decrypted by the ported decryptor with the Secret
     a `GitTarget` creates; and how a kustomize transformer over an encrypted document fares
     against SOPS's MAC, next to Flux on the same build.

   The applier is built only if every injected case is classified exactly or fails safe, and
   every recovery ends in a defined state. The results go in the PR body and in this page.
2. **The apply client, no API**: build, staged apply and the recording client with unknown
   outcomes, in `internal/applier`, tested against envtest.
3. **Inventory and prune**, still no API, against envtest.
4. **The kind**: `DirectApplier`, its reconciler, the opt-in `ClusterRole`, and the dispatcher
   wiring.
5. **The worker's judgement** from the version set, holding unknown versions, with the
   bi-directional e2e spec for the kind, with and without an audit route.
6. **Recovery at startup**, with its e2e restart spec.
7. **Decryption, age only**: `spec.decryption`, the ported decryptor, the installation's list,
   the recipient checks and the `depguard` rule, with an e2e spec that applies a folder holding a
   SOPS `Secret` written by the mirror.
8. **Docs**: a `bi-directional-direct.md` guide, [configuration.md](../configuration.md),
   [rbac.md](../rbac.md), the ground rule in [architecture.md](../architecture.md), and
   [definitions.md](../definitions.md).

Steps 2 to 8 follow only if the spike passes, and are released together.

Later, each on a measured need: apply only the objects a commit changed (a converge still applies
all), the other SOPS providers ([providers](#providers-in-order)), and waiting for health, which a
`CommitRequest` that finishes when healthy would use.

## What proves it

| Claim | Test |
| --- | --- |
| Staged apply, the `resourceVersion` precondition, the unchanged skip, impersonation refused without the grant | envtest, against a real API server |
| The recording client reports every answer of a non-dry-run patch, a conflict reads again, and a write with no answer makes its object unknown | client unit tests, then envtest |
| A lost answer is resolved by the read, by audit, or by the content rule, and the content rule never judges the applier's write an edit | spike, then client and worker unit tests |
| Prune skips a recreated object, another direct applier's object, a Flux or Argo CD object, a `Namespace`, a CRD, an annotated object and an entry without a `uid`; a change between check and delete is refused | envtest, one case each |
| No prune after a failed write or for an empty build; a crash before the prune leaves the superset, and the next apply prunes it | client unit tests |
| A prune is done when the delete is accepted; later versions of a terminating object are the applier's; a stuck finalizer shows in status | envtest and worker unit tests |
| A write is the applier's exactly when its version is in the set; an event held until the attempt reports it; an answer kept until its event arrives; an edit during the apply asks for a `Repair` | worker unit tests beside the existing applier-writes tests |
| An adopt writes nothing to the cluster and is pruned after a Git-side delete | worker and client unit tests |
| Two API edits end at the later value with no extra commit; a Git-side push is applied; a Git-side delete is pruned; a refused edit is reapplied | e2e, a bi-directional spec for this kind |
| The same on a cluster with no audit route | e2e, a `KubeProvider` without attribution |
| A restart in the middle of an apply finishes it without force before the snapshots, keeps an edit made while down, and fails cleanly when the commit is gone | e2e, as the Flux restart-recovery spec does |
| Each of Flux's three document shapes decrypts with the Secret a `GitTarget` creates, and a document opted out stays as it is | ported decryptor tests, then envtest |
| An applier without `spec.decryption`, or not on the installation's list, refuses an encrypted folder; a document no key can open, or a write-path recipient the Secret lacks, names its file | reconciler unit tests |
| No plaintext reaches status, events, logs or metrics, and the write path cannot import the decryptor | a marker value searched for after an e2e run; `task lint` |
| A `Secret` edited in the cluster is mirrored encrypted, and a Git-side change to it is applied decrypted | e2e, the bi-directional spec with a SOPS `Secret` |
| 75 `ConfigMap`s on kcp within the time the spike measured | e2e on kcp |
