# folder-apply

folder-apply is GitOps Reverser's own applier. It is `kubectl apply -k` behind one HTTP call: GitOps
Reverser sends it the files of a folder at one commit, and it applies them, deletes what left the folder,
and answers whether that succeeded and what it wrote.

It is for a folder that people change from both sides, in Git and in the cluster. It is not a replacement
for Flux: it does what a Flux `Kustomization` does for such a folder, and no more.

- **To use it,** follow [Bi-directional GitOps with folder-apply](../../docs/bi-directional-folder-apply.md):
  installing it, a complete example, decryption, another cluster, and what to do when an apply fails.
- **If you know Flux,** read [what is different](#if-you-know-flux) first.

## How it works

```mermaid
flowchart LR
  git[(Git)] -- commit --> gr[GitOps Reverser]
  gr -- "1. the files of the folder" --> fa[folder-apply]
  fa -- "2. server-side apply, then prune" --> k8s[Kubernetes API]
  fa -- "3. succeeded or not, and what it wrote" --> gr
  k8s -- "edits people make" --> gr
  gr -- "commits those edits" --> git
```

Each folder is a `FolderApplier`. It says what to apply (`repository`, `branch`, `path`, `ignore`), where
(`kubeConfig`, `targetNamespace`), and as whom (`serviceAccountName`). Its status holds the last apply and
the inventory, which is the list of objects it applied.

- **It applies only when asked.** A commit in Git is what makes GitOps Reverser ask. Between two applies it
  does nothing: an edit made in the cluster goes to Git, and is not reverted.
- **It builds and applies as Flux does:** the same kustomize build, order, server-side apply, and SOPS
  decryption (age keys only).
- **It checks before it writes.** Namespaces, CRDs and cluster roles come first, then classes, then the rest.
  Each of these stages starts with a dry run of all its objects, and when the API server refuses one,
  nothing of that stage is written.
- **It writes only what would change,** as Flux does. An edit somebody makes after the dry run stays, unless the
  commit changes that same object. Then the apply can overwrite the edit, and GitOps Reverser puts it back.
- **The answer lists every version it wrote.** GitOps Reverser uses that to tell the applier's writes from
  edits people make, so an apply never comes back as a commit.
- **It holds no Git credential,** and GitOps Reverser needs no write access to the cluster.

## What is sent

**Every request holds all the files the build reads at that commit,** also those outside the folder, such as
a shared base. It is never a diff. folder-apply keeps no copy of the folder: it builds what it is sent, and
compares the result with its inventory.

So **a missing file means its objects are deleted.** When GitOps Reverser cannot read the list of files, it
sends nothing and tries again. folder-apply refuses a request without its files, or for another repository,
branch or folder than its own.

**An emptied folder has everything it applied deleted,** with the checks of any prune, as with Flux. That is a
folder with `resources: []`, or with only a `README.md` left. A `Namespace` and a CRD stay.

**The folder itself is always there.** GitOps Reverser owns it, and no apply goes while it is missing from the
branch. For a new `GitTarget` it commits the folder with a `README.md`. When somebody removes a whole folder, it
makes it again from what the cluster runs. The objects the `WatchRule` mirrors are then back in Git. The others
are not, so the next apply deletes them.

## If you know Flux

Most of a `Kustomization` carries over: `path`, `prune`, `targetNamespace`, `serviceAccountName`,
`kubeConfig` with a Secret, `decryption` with age keys, and `timeout` mean what they mean in Flux.

### Three defaults that were chosen for safety

In each of these cases Flux deletes or applies something, and folder-apply does not. GitOps Reverser writes
the folder too, and people edit it from the cluster, so a mistake on either side reaches the other. Where
Flux's default can delete objects that nobody meant to delete, folder-apply leaves them for a person to
decide.

| | Flux | folder-apply | Why |
| --- | --- | --- | --- |
| You delete the applier's object | Deletes every object the `Kustomization` applied, when `prune` is on | **Leaves them all** | Some fields can only be changed by deleting the `FolderApplier` and creating it again. That must not take the workloads down |
| A `Namespace` or a CRD leaves the folder | Deletes it | **Leaves it, always** | Everything inside goes with it: each object of the namespace, or each custom resource of the type, also those that were never in Git |
| You set `spec.ignore`, or add a `.sourceignore` | Replaces the default exclusions | **Adds to them** | `.sops.yaml` and CI files such as `.github/` are not manifests. Otherwise the first line you write makes them part of a folder that has no `kustomization.yaml` |

None of these is a setting. To get what Flux does, do it by hand:

- **To remove everything a `FolderApplier` applied,** read its inventory before you delete it, and delete
  those objects yourself:

  ```bash
  kubectl get folderapplier checkout -n team-a \
    -o jsonpath='{range .status.inventory[*]}{.kind}{"\t"}{.namespace}{"\t"}{.name}{"\n"}{end}'
  ```

- **To remove a `Namespace` or a CRD,** take it out of Git, and then delete it with `kubectl delete`.

### What else is different

| | Flux | folder-apply |
| --- | --- | --- |
| A change of the spec takes effect | At once | With the next apply, so with the next commit |
| Drift in the cluster | Is reverted every `interval` | Is an edit: it goes to Git |
| To keep one object from being pruned | `kustomize.toolkit.fluxcd.io/prune: disabled` | `configbutler.ai/prune: disabled`. Flux's annotation has no effect |
| To leave one object as it is | `kustomize.toolkit.fluxcd.io/reconcile: disabled` | `configbutler.ai/reconcile: disabled`. Flux's annotation has no effect |
| Two appliers with the same object | Take it from each other | The apply fails with `OwnedByAnother`, until [the other one lets go of it](../../docs/bi-directional-folder-apply.md#move-an-object-to-another-folder) |
| `path`, `kubeConfig` and the source | Can change | Are immutable: create a new `FolderApplier`. `targetNamespace` can change |
| Helm, `postBuild`, `patches`, `dependsOn`, health checks | Yes | No |

### Change the target namespace

`targetNamespace` can change, as in Flux. The next apply creates the objects in the new namespace, and then
deletes them from the old one. A cluster-scoped object stays as it is. What an object holds is not copied, so
a `PersistentVolumeClaim` starts empty in the new namespace.
[Move a folder to another namespace](../../docs/bi-directional-folder-apply.md#move-a-folder-to-another-namespace)
has the steps, since the `WatchRule` has to follow.

## Files that are not manifests

A folder can keep configuration as plain files, and let kustomize turn them into a `ConfigMap`:

```yaml
# apps/site/kustomization.yaml
configMapGenerator:
  - name: site
    files: [nginx.conf, logo.png]
    envs: [site.env]
generatorOptions:
  disableNameSuffixHash: true
```

`nginx.conf`, `logo.png` and `site.env` are **generator inputs**: no Kubernetes manifest, and yet what the
cluster runs. Nothing has to be declared for them. folder-apply has no checkout, so GitOps Reverser sends
every file the build reads along with the kustomization, also one outside the folder, such as a shared base.

**It works in both directions.** A commit that changes only `nginx.conf` is applied, and changes the
`ConfigMap`. An edit of the `ConfigMap` in the cluster is committed to `nginx.conf`, by the person who made
it, and no manifest of the `ConfigMap` is written beside it.

What is applied is more than what can be edited back. The second column is about a kustomization in the
folder of the `GitTarget`:

| In the kustomization | folder-apply | The folder of a `GitTarget` |
| --- | --- | --- |
| `configMapGenerator`, name hash off | Applies it | Edits land in the input file, the env line or the literal ([the rules](../../docs/spec/gittarget-folder-rule.md#generator-inputs)) |
| `configMapGenerator`, name hash on | Applies it | Refused: the object gets a new name with each change |
| `secretGenerator`, its inputs encrypted or not | Applies it, decrypted | Refused |
| `generators`, `transformers`, `validators` | Applies what is built into kustomize. Nothing is run or fetched | Refused |

**If you build a product on this,** a page that lets people edit a `ConfigMap` for instance, four things are
good to know:

- **The commit shows the plain file.** Someone who edits the `ConfigMap` `site` finds `nginx.conf` in the
  diff, so show that name with the change.
- **Keep the name hash off** in the folders you create. With it on, `GitTarget` refuses the folder, and says
  so.
- **Images work.** `logo.png` is sent when a kustomization names it, where a Flux `GitRepository` leaves out
  `*.png` by default and the build then fails. An edit of a binary value in the cluster is not written back.
- **Size counts.** One apply carries about 5 MiB of files, and an input over 1 MiB (10 MiB for YAML and JSON)
  is refused in the folder of a `GitTarget`.

**When a file is missing, the apply fails** with `BuildFailed` and deletes nothing. `spec.ignore` can cause
that, by naming an input. So can a patch that SOPS encrypted as a whole, its `kind` and `name` included: GitOps
Reverser has no key, so it cannot build that folder, and sends what the kustomizations and their generator and
transformer configurations name. With `encrypted_regex: '^(data|stringData)$'` it can build the folder, and
knows the files exactly.

## Who it applies as

| `kubeConfig` | `serviceAccountName` | Applies as |
| --- | --- | --- |
| omitted | omitted | folder-apply's own ServiceAccount |
| omitted | set | That ServiceAccount, in folder-apply's own cluster |
| set | omitted | The user of the kubeconfig. When that kubeconfig impersonates a user (`as`), the one it impersonates |
| set | set | That ServiceAccount, in the other cluster. It replaces a user the kubeconfig impersonates |

Flux does the same. What differs is that a kubeconfig that runs a command, names a file or skips TLS
verification is refused with `KubeConfigInvalid`: it has to hold its credentials itself.

## Work on it

| What | Where |
| --- | --- |
| The process: flags, TLS, probes | This folder. `go run ./cmd/folder-apply --help` lists the flags |
| The build, the apply, the prune, the HTTP server | [`internal/folderapply`](../../internal/folderapply/) |
| What crosses the wire | [`internal/folderapply/protocol`](../../internal/folderapply/protocol/), described in [the protocol](../../docs/future/folder-apply-protocol.md) |
| The `FolderApplier` type | [`folderapplier_types.go`](../../api/v1alpha3/folderapplier_types.go) |
| Why it is built this way | [The plan](../../docs/future/folder-apply-plan.md) |

Neither package imports the operator's code, and the linter checks that, so folder-apply can move to a
repository of its own.

```bash
go test ./internal/folderapply/... ./cmd/folder-apply/    # a real API server, no cluster
E2E_LABEL_FILTER=folder-apply task test-e2e               # with GitOps Reverser, in k3d
SOURCE_CLUSTER_LABEL_FILTER='folder-apply && source-cluster' task test-e2e-source-cluster   # into kcp
```

Each default above, and each claim about what is sent, has a test that fails when it changes:

| What | Test |
| --- | --- |
| Deleting the `FolderApplier` leaves its objects | `TestProcess_DeletingAFolderApplierLeavesItsObjects` in [`flux_differences_test.go`](../../internal/folderapply/flux_differences_test.go) |
| A CRD is left | `TestScenario_ACustomResourceDefinitionThatLeavesTheFolderIsLeftBehind`, in the same file |
| A `Namespace` is left | `TestScenario_ANamespaceThatLeavesTheFolderIsLeftBehind` in [`scenarios_test.go`](../../internal/folderapply/scenarios_test.go) |
| An emptied folder has everything deleted | `TestScenario_AnEmptiedFolderIsPruned`, in the same file |
| A folder that is removed from Git is made again | `TestFolderApply_AFolderRemovedFromGitIsMadeAgainBeforeItIsApplied` in [`applier_folder_apply_test.go`](../../internal/git/applier_folder_apply_test.go) |
| One refused object keeps its stage from being written | `TestScenario_OneBadObjectAmongGoodOnesWritesNothingOfItsStage` in [`dry_run_test.go`](../../internal/folderapply/dry_run_test.go) |
| An object the commit does not change is not written, and an edit of it stays | `TestScenario_AnEditAfterTheDryRunStaysWhenTheCommitDoesNotChangeTheObject` in [`unchanged_test.go`](../../internal/folderapply/unchanged_test.go) |
| `spec.ignore` adds to the default exclusions | `TestSourceFiles_KeepOutWhatFluxLeavesOutByDefaultWithAnIgnoreToo` in [`source_files_test.go`](../../internal/depgraph/source_files_test.go) |
| Every file a generator reads is sent, also when GitOps Reverser cannot finish the build | `TestSourceFiles_OfABuildThatStopsAtAnEncryptedPatchHoldWhatAGeneratorReads`, in the same file, against what kustomize reads |
| A generated `ConfigMap` is applied, and an edit lands in its file | [`folder_apply_e2e_test.go`](../../test/e2e/folder_apply_e2e_test.go) |
