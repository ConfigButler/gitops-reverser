# Bi-directional GitOps with folder-apply

This page is for a folder that GitOps Reverser writes and folder-apply, GitOps Reverser's own applier,
applies. [Bi-directional GitOps](bi-directional.md) explains the model; this page is the complete
setup: install it, let audit events arrive, apply a first folder, and move an object between
folders.

folder-apply is `kubectl apply -k` behind one HTTP call. GitOps Reverser sends a commit's files, and
folder-apply answers once the apply has ended: whether it succeeded, and what it wrote. It applies only
when asked. Each folder is a `FolderApplier`, and a `FolderApplyClaim` is how a `GitTarget` asks one.

## Flux or folder-apply?

folder-apply does what a Flux `Kustomization` does for a folder that GitOps Reverser writes, and no more.

| | Flux | folder-apply |
| --- | --- | --- |
| Gets the files from | Its own fetch of the repository | The request, so it holds no Git credential |
| Between applies | Is held suspended by the `FluxClaim` | Does nothing |
| Builds, orders, applies | Yes | The same way |
| Opens files that SOPS encrypted | Yes | No: [such a folder is refused](#encrypted-files) |
| Prunes | Yes | The same way, except [where Flux deletes more](#where-flux-deletes-more) |
| Helm, `dependsOn`, `postBuild`, health checks, notifications, remote clusters | Yes | No |
| Applies folders that nobody mirrors | Yes | No: it never applies on its own |
| Needs the cluster's audit events | Yes | Yes |

Take Flux when you already run it. Take folder-apply when the folders GitOps Reverser writes are all you
apply, and you would install Flux for them alone.

### Where Flux deletes more

Three defaults differ from Flux, for safety. GitOps Reverser writes the folder too, so a mistake on either
side reaches the other, and folder-apply leaves what nobody clearly asked to delete:

- **Deleting a `FolderApplier` leaves its objects.** Deleting a `Kustomization` with `prune` deletes them.
- **A `Namespace` or a CRD is never pruned.** Flux deletes it, with everything in it.
- **A folder that no longer holds any object prunes nothing.** Flux deletes everything it had applied.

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

The applier side: what to apply, and as whom. The first `Role` is what the folder may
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
    resources: [configmaps, services, deployments]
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
      resources: [configmaps, services, deployments]
      objectSelector:
        matchLabels:
          app.kubernetes.io/part-of: checkout
```

**The rule leaves out `secrets`.** GitOps Reverser writes each `Secret` encrypted, and folder-apply
[opens no encrypted file](#encrypted-files). The label selector keeps the objects of `team-a` that are not the
folder's out of Git. Give the folder's own objects that label, or an edit of them is not seen.

To have a push applied within seconds, point [the Git host's push webhook](push-webhook.md) at GitOps
Reverser too.

## Apply a first folder

1. Apply the objects of [the example](#a-complete-example).
2. Check that the applier is found, and that the folder is bound to it:

   ```bash
   kubectl get folderapplier,folderapplyclaim,gittarget -n team-a
   ```

   The `FolderApplyClaim` is `Ready`, and the `FolderApplier` shows the commit of its first apply as
   `Succeeded`: a newly named applier is asked to apply the tip once.
3. Push a change to `apps/checkout`. The next apply brings it to the cluster, and the claim says which
   commit it was, and why:

   ```bash
   kubectl get folderapplyclaim checkout -n team-a -o jsonpath='{.status.operation}{"\n"}'
   ```

4. Change the same object with `kubectl edit`. GitOps Reverser commits the edit, with you as its author.
   No apply follows, since the cluster already runs it.

## Files that are not manifests

A `configMapGenerator` turns plain files into a `ConfigMap`. Those files are sent with the folder, an image or a
file of a shared base included, and an edit of the `ConfigMap` lands in the file it came from.
[The README](../cmd/folder-apply/README.md#files-that-are-not-manifests) says what works in both directions, what
is only applied, and what to know when you build a product on it.

## Encrypted files

folder-apply opens no file that SOPS encrypted. An apply of a folder that holds an encrypted object fails with
`BuildFailed`, names the file, and writes nothing. GitOps Reverser writes each `Secret` encrypted, and so each type
in [`--additional-sensitive-resources`](sops-age-guide.md): leave those out of the `WatchRule`, as the example does.

**A `Secret` that Git holds in plain text is applied,** and its values stay out of every status. The API
server can quote a value it refuses, so the reason says which field was refused, and leaves the message out.

## Move an object to another folder

Each object folder-apply writes names its `FolderApplier`, in the annotation
`configbutler.ai/folder-applier`. One `FolderApplier` never takes another's object by itself: that apply
fails with `OwnedByAnother`, and names the owner. So a person moves an object, in two commits.

To move `Deployment` `worker` from `apps/checkout` to `apps/jobs`:

1. **Add it to the new folder.** First let the new `FolderApplier` take from the old one:

   ```yaml
   # FolderApplier team-a/jobs
   spec:
     takeOverFrom: [team-a/checkout]
   ```

   Then commit `worker.yaml` to `apps/jobs`, and leave it in `apps/checkout`. The apply of `jobs` takes
   the running object over. From then on the applies of `checkout` fail with `OwnedByAnother`.
2. **Remove it from the old folder,** in a second commit, once `worker` names its new owner:

   ```bash
   kubectl get deployment worker -n team-a \
     -o jsonpath='{.metadata.annotations.configbutler\.ai/folder-applier}{"\n"}'
   # team-a/jobs
   ```

   The prune of `checkout` sees the other owner, and leaves the object alone.

Then empty `takeOverFrom`. The object keeps its `uid` throughout, so nothing restarts.

**A move in one commit can delete the object and create it again.** Without the name in `takeOverFrom` it
always does: `jobs` is refused until the prune of `checkout` has deleted the object, and then creates a new
one. With the name, it depends on which of the two folders is applied first. What that costs:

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
| `BuildFailed` | Build the folder with `kustomize build`. Take an encrypted file that the reason names out of the folder |
| `WriteRefused` | Read the reason: an invalid object, a missing permission of the ServiceAccount, or an object still being deleted |
| `OwnedByAnother` | [Move the object](#move-an-object-to-another-folder), or drop it from one of the two folders |
| `PruneFailed` | Every write succeeded. Look at what refuses the delete |
| `TimedOut` | Raise `spec.timeout`, or look at the `Namespace` or CRD that does not become ready |
| `TooLarge` | Split the folder, with a `FolderApplier` for each part: one holds about 7,000 objects |
| `NoAnswer`, `StateNotStored`, `Interrupted` | Nothing, when it passes: the API server or folder-apply was away |

| Condition | Cause | Fix |
| --- | --- | --- |
| `GitTarget` `ApplierClaimReady=False`, `AuditRequired` | No audit fact has arrived on the `KubeProvider`'s route | [Let the audit events arrive](#let-the-audit-events-arrive) |
| `FolderApplyClaim` `Configured=False`, `FolderApplyNotInstalled` | The chart does not run folder-apply | Set `folderApply.enabled` |
| `FolderApplyClaim` `Configured=False`, `DescribeRefused` | No such `FolderApplier` in this namespace, or RBAC does not let GitOps Reverser ask it | Create it, or keep `folderApply.allowOperator` on |
| `GitTarget` `ApplierClaimReady=False`, `SourceMismatch` | The `FolderApplier` applies another repository or branch | Create a `FolderApplier` with the right ones; they are immutable |

## What to know before you rely on it

[Where Flux deletes more](#where-flux-deletes-more) has what folder-apply leaves in the cluster. The limits
here are ones Flux has too, or are listed in [what we do not do](what-we-do-not-do.md).

- **An edit made during an apply can be reverted on the cluster for a moment.** Git gets the edit, and a
  `Repair` puts it back ([the life of an apply](bi-directional.md#the-life-of-an-apply)).
- **Nothing recovers an apply after a crash.** When folder-apply stops in one, GitOps Reverser asks again.
  When GitOps Reverser starts on a cluster where an apply stopped half way, it mirrors what it finds, so
  the part of the commit that was not applied can be reverted in Git. The commit stays in the history.
- **One replica serves every `FolderApplier`,** 4 applies at once. A restart waits for a running apply.
- **It applies to the cluster it runs in.**
- **A change of a `FolderApplier` waits for the next apply,** and so for the next commit. Flux reconciles at
  once.

## What the tests prove

| Covered | Where |
| --- | --- |
| The [complete example](#a-complete-example) decodes strictly, its objects name each other, and its `Role`s hold what folder-apply needs | [`folder_apply_guide_test.go`](../internal/applier/folder_apply_guide_test.go) |
| Without audit facts the `GitTarget` is `AuditRequired`, and no apply is asked for | [`gittarget_applier_claim_test.go`](../internal/controller/gittarget_applier_claim_test.go), [`applier_claim_test.go`](../internal/git/applier_claim_test.go), [Manager folder-apply](../test/e2e/folder_apply_e2e_test.go) |
| An encrypted object is refused, and its file named | [`build_test.go`](../internal/folderapply/build_test.go) |
| No value of a `Secret` is in a reason or in the stored state | [`scenarios_test.go`](../internal/folderapply/scenarios_test.go) |
| A move in two commits keeps the object's `uid`; after one in a single commit the object exists | [`ownership_test.go`](../internal/folderapply/ownership_test.go) |
| A commit is applied and its writes do not come back to Git; an edit is committed by the person who made it, also one made during an apply; a refused commit says why; an object that leaves Git leaves the cluster | Manager folder-apply |
| A `ConfigMap` generated from a plain file is applied, and an edit of it is committed to that file | Manager folder-apply |
| A folder that gets another namespace is created there and deleted where it was, and keeps its cluster-scoped objects | [`namespace_test.go`](../internal/folderapply/namespace_test.go) |
| Each default that differs from Flux | [the list](../cmd/folder-apply/README.md#work-on-it) |
| A request carries the files the folder is built from, and the dependency graph draws the same | [`source_files_test.go`](../internal/depgraph/source_files_test.go) |

`E2E_LABEL_FILTER=folder-apply task test-e2e` runs the Manager folder-apply rows, and prints what Git
and the cluster hold after each step.
