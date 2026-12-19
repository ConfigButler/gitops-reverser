# Bi-directional GitOps with folder-apply

This page is for a folder that GitOps Reverser writes and folder-apply, GitOps Reverser's own applier,
applies. [Bi-directional GitOps](bi-directional.md) explains the model; this page is the complete
setup: install it, let audit events arrive, apply a first folder, decrypt, apply to another cluster, and
move a folder or an object.

folder-apply is `kubectl apply -k` behind one HTTP call. GitOps Reverser sends a commit's files, and
folder-apply answers once the apply has ended: whether it succeeded, and what it wrote. It applies only
when asked. Each folder is a `FolderApplier`, and a `FolderApplyClaim` is how a `GitTarget` asks one.

## Flux or folder-apply?

folder-apply does what a Flux `Kustomization` does for a folder that GitOps Reverser writes, and no more.

| | Flux | folder-apply |
| --- | --- | --- |
| Gets the files from | Its own fetch of the repository | The request, so it holds no Git credential |
| Between applies | Is held suspended by the `FluxClaim` | Does nothing |
| Builds, orders, applies, decrypts | Yes | The same way, with age keys only |
| Prunes | Yes | The same way, except [where Flux deletes more](#where-flux-deletes-more) |
| Applies to another cluster, with a kubeconfig | Yes | Yes |
| Helm, `dependsOn`, `postBuild`, health checks, notifications | Yes | No |
| Applies folders that nobody mirrors | Yes | No: it never applies on its own |
| Needs the cluster's audit events | Yes | Yes |

Take Flux when you already run it. Take folder-apply when the folders GitOps Reverser writes are all you
apply, and you would install Flux for them alone.

### Where Flux deletes more

Three defaults differ from Flux, for safety. GitOps Reverser writes the folder too, so a mistake on either
side reaches the other, and folder-apply leaves what nobody clearly asked to delete:

- **Deleting a `FolderApplier` leaves its objects.** Deleting a `Kustomization` with `prune` deletes them.
- **A `Namespace` or a CRD is never pruned.** Flux deletes it, with everything in it.
- **`spec.ignore` adds to the files left out by default.** In a Flux `GitRepository` it replaces them, and
  `.sops.yaml` is then a file of the source.

**An emptied folder is no exception.** When no object is left in it, everything it applied is deleted, as with
Flux. A folder that is removed as a whole is made again by GitOps Reverser, from what the cluster runs
([what is sent](../cmd/folder-apply/README.md#what-is-sent)).

[If you know Flux](../cmd/folder-apply/README.md#if-you-know-flux) has the reason for each, how to delete
those objects yourself, and the smaller differences, such as the names of the annotations.

## Install it

folder-apply is a Deployment of its own in the GitOps Reverser chart, off by default. It holds the write
access to the cluster, and GitOps Reverser's pod holds the Git credentials. cert-manager mints its
certificate.

```yaml
# values.yaml
folderApply:
  enabled: true
attribution:
  enabled: true                # applying a folder back needs audit
queue:
  redis:
    addr: valkey.gitops-reverser.svc:6379
kubeProvider:                  # team-a mirrors team-a, and has it applied back
  allowedGitTargets:
    - consumerNamespaces: {from: Names, names: [team-a]}
      sourceNamespaces: ["{consumer.namespace}"]
  allowedApplierClaims:
    - consumerNamespaces: {from: Names, names: [team-a]}
      applierNamespaces: ["{consumer.namespace}"]
```

**What it may write is your choice, and nothing by default.** There are two ways:

- **A ServiceAccount per team,** which the example below uses. `spec.serviceAccountName` names one in the
  `FolderApplier`'s namespace, and folder-apply impersonates it for every read and write of an apply. A
  folder then holds what that team may write, and no more.
- **One ClusterRole for folder-apply itself,** with `folderApply.clusterRole.create: true`. Its default
  rules write every resource. A `FolderApplier` without `spec.serviceAccountName` can then write in any
  namespace, so whoever may create one can too. Use it on a cluster that one team owns.

## Let the audit events arrive

Audit has to work, as for Flux and Argo CD. It names who made each edit, and GitOps Reverser asks for no
apply until the first fact arrives.

Set up [the API server's audit webhook](attribution-setup-guide.md), at `RequestResponse` level for the
types the folder holds. Then check that the facts arrive:

```bash
kubectl get kubeprovider local -n gitops-reverser
# The FactsReceived column says True.
```

Without them the `GitTarget` is `ApplierClaimReady=False`, reason `AuditRequired`, and nothing is applied.
folder-apply is no way around that:
[what we do not do](what-we-do-not-do.md#apply-a-folder-back-on-a-cluster-that-sends-no-audit-events) says why.

## A complete example

One folder, `apps/checkout` on branch `main` of `github.com/acme/platform`. A unit test holds every object
below to the API types and to each other ([what the tests prove](#what-the-tests-prove)).

The applier side: what to apply, as whom, and with which key. The first `Role` is what the folder may
hold, and the second is what folder-apply itself needs in this namespace.

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: FolderApplier
metadata:
  name: checkout
  namespace: team-a
spec:
  repository: https://github.com/acme/platform
  branch: main
  path: apps/checkout
  serviceAccountName: deployer
  decryption:
    provider: sops
    secretRef:
      name: sops-age
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: deployer
  namespace: team-a
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: deployer
  namespace: team-a
rules:
  - apiGroups: ["", apps]
    resources: [configmaps, secrets, services, deployments]
    verbs: [get, list, watch, create, update, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: deployer
  namespace: team-a
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: deployer}
subjects:
  - {kind: ServiceAccount, name: deployer, namespace: team-a}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: folder-apply
  namespace: team-a
rules:
  - apiGroups: [""]
    resources: [serviceaccounts]
    resourceNames: [deployer]
    verbs: [impersonate]
  - apiGroups: [""]
    resources: [secrets]
    resourceNames: [sops-age]
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: folder-apply
  namespace: team-a
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: folder-apply}
subjects:
  - {kind: ServiceAccount, name: gitops-reverser-folder-apply, namespace: gitops-reverser}
```

The GitOps Reverser side: the repository, the folder, what it mirrors, and the claim that asks the
`FolderApplier`. The chart declares the `local` `KubeProvider` with the values above.

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitProvider
metadata:
  name: platform
  namespace: team-a
spec:
  url: git@github.com:acme/platform.git
  secretRef:
    name: platform-git
---
apiVersion: configbutler.ai/v1alpha3
kind: GitBranch
metadata:
  name: platform-main
  namespace: team-a
spec:
  gitProviderRef:
    name: platform
  branch: main
---
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: checkout
  namespace: team-a
spec:
  gitBranchRef:
    name: platform-main
  kubeProviderRef:
    name: local
    namespace: gitops-reverser
  path: apps/checkout
  encryption:
    provider: sops
    age:
      enabled: true
      recipients:
        publicKeys: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]
  applierClaimRef:
    kind: FolderApplyClaim
    name: checkout
---
apiVersion: configbutler.ai/v1alpha3
kind: FolderApplyClaim
metadata:
  name: checkout
  namespace: team-a
spec:
  kubeProviderRef:             # the cluster the FolderApplier applies to
    name: local
    namespace: gitops-reverser
  folderApplierRef:
    name: checkout
---
apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: checkout
  namespace: team-a
spec:
  gitTargetRef:
    name: checkout
  rules:
    - apiGroups: ["", apps]
      resources: [configmaps, secrets, services, deployments]
      objectSelector:
        matchLabels:
          app.kubernetes.io/part-of: checkout
```

**The label selector keeps the key out of Git.** Without it the rule would mirror every `Secret` of
`team-a`: the Git credential, and the private age key itself. Both would be committed, encrypted. Give
the folder's own objects that label, or an edit of them is not seen.

To have a push applied within seconds, point [the Git host's push webhook](push-webhook.md) at GitOps
Reverser too.

## Apply a first folder

1. Make the age key, and store its private half where only folder-apply reads it. Keep a copy outside the
   cluster: nothing can open the files without it.

   ```bash
   age-keygen -o checkout.agekey
   kubectl create secret generic sops-age -n team-a --from-file=checkout.agekey
   ```

2. Put the public key it printed in the `GitTarget`'s `publicKeys`, and apply the objects of
   [the example](#a-complete-example).
3. Check that the applier is found, and that the folder is bound to it:

   ```bash
   kubectl get folderapplier,folderapplyclaim,gittarget -n team-a
   ```

   The `FolderApplyClaim` is `Ready`, and the `FolderApplier` shows the commit of its first apply as
   `Succeeded`: a newly named applier is asked to apply the tip once.
4. Push a change to `apps/checkout`. The next apply brings it to the cluster, and the claim says which
   commit it was, and why:

   ```bash
   kubectl get folderapplyclaim checkout -n team-a -o jsonpath='{.status.operation}{"\n"}'
   ```

5. Change the same object with `kubectl edit`. GitOps Reverser commits the edit, with you as its author.
   No apply follows, since the cluster already runs it.

## Files that are not manifests

A `configMapGenerator` turns plain files into a `ConfigMap`. Those files are sent with the folder, an image or a
file of a shared base included, and an edit of the `ConfigMap` lands in the file it came from.
[The README](../cmd/folder-apply/README.md#files-that-are-not-manifests) says what works in both directions, what
is only applied, and what to know when you build a product on it.

## Encrypted files

folder-apply opens what SOPS encrypted as Flux does: `spec.decryption` has the same fields, and the
`Secret` the same layout, so one written for a `Kustomization` works as it is. Every entry whose name ends
in `.agekey` holds private age keys. [What is decrypted](configuration.md#encrypted-files-specdecryption)
is listed with the field.

**Only folder-apply reads the private key,** at each apply that meets an encrypted file. GitOps Reverser
needs the public key alone. It sends an encrypted file as Git holds it, and encrypts an edit made with
`kubectl` for `publicKeys` before it commits it. Two things can undo that separation:

- A `GitTarget` that takes its recipients from the same `Secret` (`extractFromSecret`) has GitOps Reverser
  read it. `publicKeys`, as in the example, does not.
- GitOps Reverser's ServiceAccount can `get` any `Secret` by name
  ([what `selected` does not remove](rbac.md#what-selected-does-not-remove)). It does not read this one,
  and RBAC does not stop it.

**Without a working key nothing is written.** The apply fails with `BuildFailed`, and the reason names the
file:

```text
apps/checkout/db.sops.yaml (v1/Secret/team-a/db): no age key of Secret team-a/sops-age opens it
```

**A decrypted value stays out of every status and log.** An API server can quote a value it refuses. For a
`Secret`, and for anything decrypted, the reason says which field was refused, and leaves the message out.

Only `Secret`s, and the types in [`--additional-sensitive-resources`](sops-age-guide.md), are written
encrypted. An encrypted object of another kind is applied, and an edit of it is not mirrored. An edit of an
object that an encrypted patch changes is refused, as GitOps Reverser cannot see what the patch holds.

## Apply to another cluster

folder-apply can apply to a cluster it does not run in, such as a [kcp workspace](kcp-workspaces.md) for each
customer. Nothing has to run in that cluster. It must send its audit events, as any cluster a folder is applied
back to.

1. Connect the cluster with a `KubeProvider`
   ([for kcp](kcp-workspaces.md#1-connect-each-workspace)). Let it admit the claim too:

   ```yaml
   # KubeProvider team-shop/shop-workspace
   spec:
     allowedApplierClaims:
       - consumerNamespaces: {from: Same}
         applierNamespaces: ["{consumer.namespace}"]
   ```

2. Store a second kubeconfig for that cluster, with the rights to write what the folder holds, in the
   `FolderApplier`'s namespace. Give folder-apply's ServiceAccount `get` on that `Secret`, as for the
   decryption key.
3. Create the `FolderApplier`, and name the `KubeProvider` of that cluster in the claim and in the
   `GitTarget`:

   ```yaml
   apiVersion: configbutler.ai/v1alpha3
   kind: FolderApplier
   metadata:
     name: shop
     namespace: team-shop
   spec:
     repository: https://github.com/acme/shop
     branch: main
     kubeConfig:
       secretRef:
         name: shop-workspace-applier
     targetNamespace: storefront   # whatever namespace the files name
     ignore: |                     # YAML files that are not to be applied
       /docs/
   ```

With `targetNamespace`, set `serializeNamespace: false` on the `GitTarget`: GitOps Reverser then writes no
namespace into the files, so the folder stays one that can be applied anywhere. And let the `WatchRule` name the
namespace in that cluster with `sourceNamespace`. A file in the folder that names another namespace refuses the
folder (`GitPathAccepted=False`, reason `DocumentInOtherNamespace`): `targetNamespace` would give it and the file
GitOps Reverser writes for its object the same identity, and the build would fail.

A kubeconfig that impersonates a user (`as`) applies as that user, as in Flux, unless `serviceAccountName`
says who instead.

To keep the folder from changing one object of the cluster, annotate it `configbutler.ai/reconcile: disabled`:
it is neither written nor deleted. [The reference](configuration.md#another-cluster-speckubeconfig) has the
details of each field.

## Move a folder to another namespace

`spec.targetNamespace` can change, as in Flux. GitOps Reverser mirrors the namespace its `WatchRule` names, so
that one has to follow. To move a folder from `storefront` to `storefront-eu`:

1. **Prepare.** The new namespace has to exist, or be in the folder, and whoever the `FolderApplier` applies as
   needs its rights in both. When the `GitTarget` sets `prune.mode: Always`, set it to `OnEvent` until you are
   done: a resync of the namespace that was just emptied would otherwise remove the files from Git.
2. **Change `spec.targetNamespace`** of the `FolderApplier`. Nothing moves yet.
3. **Push a commit to the folder.** GitOps Reverser asks for an apply when Git changes, and not when a
   `FolderApplier` does. The apply creates the objects in the new namespace, and then deletes them from the
   old one. Those deletions are its own, so no file leaves Git.
4. **Point the `WatchRule` at the new namespace,** with `sourceNamespace`. Until then an edit made there does
   not reach Git.

**Only what Git holds is moved.** A `PersistentVolumeClaim` starts empty in the new namespace, and the old one
is deleted with its data when the volume's reclaim policy is `Delete`. Annotate it
`configbutler.ai/prune: disabled` before step 3 to keep the old one. A cluster-scoped object of the folder stays
as it is, and the old `Namespace` stays too.

The `kubeConfig` cannot change: the inventory names the objects of one cluster. Create a new `FolderApplier`
for the other one. What the old one applied stays until you delete it.

## Move an object to another folder

Each object folder-apply writes names its `FolderApplier`, in the annotation
`configbutler.ai/folder-applier`. One `FolderApplier` never takes another's object by itself: that apply
fails with `OwnedByAnother`, and names the owner. So the owner has to let go of the object first, and
removing the annotation does that.

To move `Deployment` `worker` from `apps/checkout` to `apps/jobs`:

1. **Prepare one commit** that takes `worker.yaml` out of `apps/checkout` and adds it to `apps/jobs`. Do not
   push it yet.
2. **Remove the annotation** from the running object:

   ```bash
   kubectl annotate deployment worker -n team-a configbutler.ai/folder-applier-
   ```

3. **Check that it is still gone, and push the commit:**

   ```bash
   kubectl get deployment worker -n team-a \
     -o jsonpath='{.metadata.annotations.configbutler\.ai/folder-applier}{"\n"}'
   # an empty line
   ```

The apply of `jobs` takes the object as its own, and the prune of `checkout` leaves it alone, whichever of the
two comes first. The object keeps its `uid`, so nothing restarts. The annotation is never in Git, so removing
it makes no commit.

**An apply of the old folder in between puts the annotation back.** Until the move is in Git, `worker` is
still in `apps/checkout`, and any other commit can have that folder applied. That is why step 3 checks it just
before the push.

**Without step 2 the move deletes the object and creates it again.** `jobs` is refused until the prune of
`checkout` has deleted the object, and then creates a new one. What that costs:

| What moves | What is lost |
| --- | --- |
| A `Deployment` or `StatefulSet` | Every pod stops at once, and the service is down until new ones are ready |
| A `PersistentVolumeClaim` | Its data, when the volume's reclaim policy is `Delete`, as it is for most storage classes |
| A `Service` of type `LoadBalancer` | Its address, and whatever points at it |
| A custom resource | Whatever its controller deletes with it: a database, a bucket, a certificate |

To keep one object from ever being pruned, annotate it `configbutler.ai/prune: disabled`.

## When an apply fails

`status.operation` of the `FolderApplier` says why, as a `cause` and in words. The claim repeats the words.
GitOps Reverser asks again after a backoff, of 5 minutes at most, so a fix needs no other step.

| `cause` | What to do |
| --- | --- |
| `KubeConfigInvalid` | Check the `Secret` of `spec.kubeConfig`, its key, and folder-apply's `get` on it. The kubeconfig must hold its credentials itself |
| `BuildFailed` | Build the folder with `kustomize build`. For an encrypted file, check the key in `spec.decryption`'s `Secret` and folder-apply's `get` on it |
| `BeforeNotBuilt` | Nothing. The folder of the commit applied last no longer builds, for instance after a new decryption key. GitOps Reverser pushes the edits that wait and has the whole folder written ([why](spec/merge-edits-by-field.md#what-a-push-is-compared-with)) |
| `WriteRefused` | Read the reason: an invalid object, a kind the cluster does not serve, a missing permission of the ServiceAccount, or an object still being deleted. When it says `dry run`, nothing of that object's stage was written |
| `OwnedByAnother` | [Move the object](#move-an-object-to-another-folder), or drop it from one of the two folders |
| `PruneFailed` | Every write succeeded. Look at what refuses the delete |
| `TimedOut` | Raise `spec.timeout`, or look at the `Namespace` or CRD that does not become ready |
| `TooLarge` | Split the folder, with a `FolderApplier` for each part: one holds about 7,000 objects |
| `NoAnswer`, `StateNotStored`, `Interrupted` | Nothing, when it passes: the API server or folder-apply was away |

### A commit is refused over a field that is not in it

The reason says, for instance, that `valueFrom` "may not be specified when `value` is not empty", while the commit
holds no `value`. It takes three steps to get there:

1. Somebody sets a field with `kubectl edit`, such as the `value` of an `env` entry. GitOps Reverser commits it.
2. No apply of the folder follows for a while. None is needed, since the cluster runs the edit already.
3. A commit replaces that field with one that cannot stand beside it, here `valueFrom`.

Kubernetes remembers that `kubectl` set the field, and keeps it until somebody takes it over. Each apply does
that, but only after its dry run, and the dry run meets both fields. Flux refuses such a commit in the same way.

**To get past it,** make the change of the commit once with `kubectl edit`, and the next apply succeeds. An apply
between step 1 and step 3 prevents it, so it is rare in a folder that is applied often.

| Condition | Cause | Fix |
| --- | --- | --- |
| `GitTarget` `ApplierClaimReady=False`, `AuditRequired` | No audit fact has arrived on the `KubeProvider`'s route | [Let the audit events arrive](#let-the-audit-events-arrive) |
| `FolderApplyClaim` `Configured=False`, `FolderApplyNotInstalled` | The chart does not run folder-apply | Set `folderApply.enabled` |
| `FolderApplyClaim` `Configured=False`, `DescribeRefused` | No such `FolderApplier` in this namespace, or RBAC does not let GitOps Reverser ask it | Create it, or keep `folderApply.allowOperator` on |
| `GitTarget` `ApplierClaimReady=False`, `SourceMismatch` | The `FolderApplier` applies another repository or branch | Create a `FolderApplier` with the right ones; they are immutable |

## What to know before you rely on it

[Where Flux deletes more](#where-flux-deletes-more) has what folder-apply leaves in the cluster. The limits
here are ones Flux has too, or are listed in [what we do not do](what-we-do-not-do.md).

- **An edit is never written over, and a push to the same field loses.** When somebody pushes, folder-apply puts the push
  in the objects as they are in the cluster, with the edits in them. Only then do the edits go to Git. Where both changed
  one field, the edit stays. The log names the field, and `apply_push_dropped_total` counts it.
- **A push can be taken back.** When the API server refuses a push and an edit of one object together, GitOps Reverser
  takes the push to that object back in a commit, `Take back the push to ...`, which names the fields. Make the push
  again in a form that fits the edit.
- **A deletion can be too late.** An object with an edit that is not in Git yet stays, and its file comes back in a
  commit `Keep ...`. Delete it once more to have it gone. `folder_apply_not_deleted_total{reason="edited"}` counts it.
- **[A few cases](spec/merge-edits-by-field.md#what-folder-apply-can-still-write-over) are still written as Git has them,**
  such as a type that no `WatchRule` watches.
- **A folder can be too large.** A request holds at most 5.4 MiB of files, and 32 MiB in all. A larger one is not sent,
  and `status.operation` of the claim says so.
- **Nothing recovers an apply after a crash.** When folder-apply stops in one, GitOps Reverser asks again.
  When GitOps Reverser starts on a cluster where an apply stopped half way, it mirrors what it finds, so
  the part of the commit that was not applied can be reverted in Git. The commit stays in the history.
- **One replica serves every `FolderApplier`,** 4 applies at once. A restart waits for a running apply.
- **A change of a `FolderApplier` waits for the next apply,** and so for the next commit. Flux reconciles at
  once.

## What the tests prove

| Covered | Where |
| --- | --- |
| The [complete example](#a-complete-example) decodes strictly, its objects name each other, and its `Role`s hold what folder-apply needs | [`folder_apply_guide_test.go`](../internal/applier/folder_apply_guide_test.go) |
| Without audit facts the `GitTarget` is `AuditRequired`, and no apply is asked for | [`gittarget_applier_claim_test.go`](../internal/controller/gittarget_applier_claim_test.go), [`applier_claim_test.go`](../internal/git/applier_claim_test.go), [Manager folder-apply](../test/e2e/folder_apply_e2e_test.go) |
| What Flux decrypts is decrypted; a missing or wrong key names the file and writes nothing; no reason holds a decrypted value, when SOPS, kustomize or the API server quotes one | [`decrypt_test.go`](../internal/folderapply/decrypt_test.go) |
| An object whose annotation was removed moves in one commit and keeps its `uid`, whichever folder is applied first; an apply of the old folder in between puts the annotation back | [`ownership_test.go`](../internal/folderapply/ownership_test.go) |
| One refused object keeps its stage from being written; a commit over a field `kubectl` set is refused only when no apply came in between | [`dry_run_test.go`](../internal/folderapply/dry_run_test.go) |
| An emptied folder has everything deleted; one that is removed from Git is made again first | [`scenarios_test.go`](../internal/folderapply/scenarios_test.go), [`applier_folder_apply_test.go`](../internal/git/applier_folder_apply_test.go) |
| A commit is applied and its writes do not come back to Git; an edit is committed by the person who made it, also one made during an apply; a refused commit says why; an object that leaves Git leaves the cluster | Manager folder-apply |
| The first push after GitOps Reverser restarts takes a field out of the cluster, also when the snapshot at the start committed an edit made while it was down | [`applier_push_test.go`](../internal/git/applier_push_test.go), [folder-apply across a restart](../test/e2e/folder_apply_restart_e2e_test.go) |
| An encrypted `Secret` is applied and its write does not come back; an edit of it is committed encrypted, and the cluster keeps it | Manager folder-apply |
| A folder is applied, changed and pruned in the cluster of a kubeconfig, at the process's request rate, as the user that kubeconfig impersonates; one that reaches into the pod is refused | [`target_test.go`](../internal/folderapply/target_test.go) |
| A `ConfigMap` generated from a plain file is applied, and an edit of it is committed to that file | Manager folder-apply |
| A folder that gets another namespace is created there and deleted where it was, and keeps its cluster-scoped objects; Git keeps every file | `target_test.go`, [folder-apply into a kcp workspace](../test/e2e/folder_apply_kcp_e2e_test.go) |
| Each default that differs from Flux | [the list](../cmd/folder-apply/README.md#work-on-it) |
| `targetNamespace` does what it does in Flux; an object annotated `configbutler.ai/reconcile: disabled` is left as it is | [`build_test.go`](../internal/folderapply/build_test.go), [`disabled_test.go`](../internal/folderapply/disabled_test.go) |
| A request carries the files the folder is built from, without what `ignore` and `.sourceignore` name, and the dependency graph draws the same; a build the graph cannot finish, for an encrypted patch, still has all its files | [`source_files_test.go`](../internal/depgraph/source_files_test.go) |
| The root of a repository is applied into a kcp workspace, in a `targetNamespace`; an edit made there is committed by the person who made it, and kept by the next apply | [folder-apply into a kcp workspace](../test/e2e/folder_apply_kcp_e2e_test.go) |

`E2E_LABEL_FILTER=folder-apply task test-e2e` runs the Manager folder-apply rows, and prints what Git
and the cluster hold after each step.
