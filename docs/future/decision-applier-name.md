# Decision: GitOps Reverser's own applier is called folder-apply

Status: **decided and built 2026-12-15.** The product is `folder-apply`. Its object is a
`FolderApplier`, and GitOps Reverser asks it to apply through a `FolderApplyClaim`. The first versions
of the code said `DirectApplier` and `DirectClaim`, and no release had those names. The
[folder-apply plan](folder-apply-plan.md) holds the design.

folder-apply runs in the cluster and serves one `FolderApplier` per folder. It applies when its caller
asks, and reports each write.

## The names

| Surface | Name | Before |
|---|---|---|
| Product | `folder-apply` | GitOps Reverser's own applier |
| The object for one folder | `FolderApplier` | `DirectApplier` |
| How GitOps Reverser asks it | `FolderApplyClaim` | `DirectClaim` |
| API group of both kinds | `configbutler.ai` | `configbutler.ai` |
| Image | `ghcr.io/configbutler/folder-apply` | `ghcr.io/configbutler/gitops-reverser-applier` |
| Helm chart, while the code is here | `gitops-reverser`, under the values key `folderApply` | `gitops-reverser`, under `directApplier` |
| Helm chart, once it has its own | `folder-apply`, at `oci://ghcr.io/configbutler/charts/folder-apply` | none |
| Deployment, Service and ServiceAccount | `<release>-folder-apply` | `<release>-applier` |
| Field manager and token audience | `folder-apply` | `gitops-reverser-applier` |
| Command | `cmd/folder-apply` | `cmd/applier` |
| Repository, if it moves | `ConfigButler/folder-apply` | none: the code is in `ConfigButler/gitops-reverser` |

A product and its resources do not need the same prefix. Each name has its own job, as it does for the
other two integrations:

| Product | What it applies | Applier claim |
|---|---|---|
| Flux | `Kustomization` | `FluxClaim` |
| Argo CD | `Application` | `ArgoCDClaim` |
| folder-apply | `FolderApplier` | `FolderApplyClaim` |

## What the name has to do

- **Stand beside `FluxClaim` and `ArgoCDClaim`.** Both name a product, so the third claim should too.
- **Leave "applier" and "applier claim" alone.** [`definitions.md`](../definitions.md) uses both as
  general terms: a Flux `Kustomization` and an Argo CD `Application` are appliers, and a `FluxClaim`
  is an applier claim. `GitTarget.spec.applierClaimRef` and the `ApplierClaimReady` condition build on
  that.
- **Survive a move to its own repository.** Renaming a kind breaks every manifest that uses it. The
  field manager is recorded on every object the applier writes. `NativeApplier` fails here: it is
  native to nothing once it stands alone.
- **Promise only what it does.** It applies and prunes one folder when asked, and reports each write.
  It has no sources, schedule, dependency ordering between folders, or health assessment.

## Product names considered

| Name | For | Against | Verdict |
|---|---|---|---|
| Direct (`DirectApplier`) | The first name in the code. Requests go straight to the applier. | Suggests the operator applies by itself, when the separate process and its separate credentials are the point. Names no product. | Replaced |
| Native (`NativeApplier`) | Says it ships with the project. | Reads as "Kubernetes-native", which these docs already use for credentials. As relative as "Direct". | Rejected |
| Flux Lite | Credits Flux. | Promises a smaller Flux. It does not run Flux, and it has a different API and behavior. | Rejected |
| ConfigButler Apply | Clear, and names the owner. | ConfigButler is the company. The API group already carries it. | Rejected |
| ConfigButler Relay | Easy to remember. | It applies and prunes. These docs use "relay" for webhook forwarders. | Rejected |
| Butler (`ButlerApplier`) | Short, and sounds like a product. | The company name again, this time inside a kind. | Rejected |
| Applier | The simplest word. | Already the general term here, so a kind `ApplierClaim` would be one of several applier claims. Hard to search for. | Rejected |
| `krm-applier` | Fits `krm-foyer` and `krm-stream`. | `krm-apply` fits them better and stays further from the general term. | Superseded |
| `krm-deploy` | Fits the same family. | "Deploy" promises rollouts and health, and invites confusion with the `Deployment` kind. | Rejected |
| `krm-apply` | Fits the family, echoes `kubectl apply`, and says Kubernetes. | Puts `KRM` in the kinds, where it adds little: every Kubernetes object follows the Kubernetes Resource Model. | Runner-up |
| `local-folder-apply` | Hints that it fetches nothing: GitOps Reverser sends it the files. | The folder is not local: it is a Git folder that arrives in a request. Sounds like a laptop tool, and `local` is already the chart's name for the operator's own cluster. Gives `LocalFolderApplyClaim`. | Rejected |
| `folder-apply` | Says what it does in words this project already defines. Same word on every surface. | Does not say Kubernetes, and sits outside the `krm-` family. | **Chosen** |

A GitHub search by repository name on 2026-12-15 found no `krm-applier`, `krm-apply` or
`folder-apply`. `kube-applier` is taken by Box. Package registries and trademarks were not checked.

## Why `folder-apply` over `krm-apply`

- **Folder is already the right word.** `definitions.md` defines it as the Git directory one
  `GitTarget` owns. That is exactly what one `FolderApplier` applies.
- **It is ordinary language.** A reader who has never heard of the Kubernetes Resource Model
  understands it.
- **The claim needs no acronym.** The kinds with `krm-apply` would have been `FolderApplier` and
  `KRMApplyClaim`. That pair works too, so this is a preference.

The case for `krm-apply` is real, and it was the closest alternative:

- It says Kubernetes, and it belongs visibly with `krm-foyer` and `krm-stream`.
- `folder-apply` sounds like a command that works on a local directory. The product is a service in the
  cluster that receives files and reports writes.
- It would be easier to recognize for someone who does not run GitOps Reverser.

`folder-apply` wins because most people meet the name inside a GitOps Reverser setup, where "folder"
is a defined word. The repository description and the first line of the README have to supply the rest:
Kubernetes, and in the cluster. `settings-image` already relies on its description in the same way.

## Kinds considered

- **The object is an applier, so its kind ends in `Applier`.** A kind called `FolderApply` or
  `KRMApply` would read as a single run, because "an apply" already means one run in these docs. The
  object stays and represents one folder.
- **The program is "the applier process".** One process serves many `FolderApplier` objects. No prefix
  resolves that, so prose has to keep the two apart.
- **The claim carries the product name.** `ApplyClaim` was considered and is too close to "applier
  claim".
- **Capitals are normal in kinds.** `CSIDriver`, `HTTPRoute`, `OCIRepository` and `ArgoCDClaim` all
  write the acronym in capitals, so `KRMApplier` would be correct and `KrmApplier` unusual. The case
  against `KRM` is that it says little.
- **"Claim" is a loose fit.** A `FluxClaim` holds its applier and hands it back. This one holds
  nothing, because its applier acts only when asked. The word stays so that all three kinds work the
  same way from a `GitTarget`.

## Credit to Flux

The applier uses Flux's server-side apply library, `fluxcd/pkg/ssa`, for ordering and waiting. The
way it sends writes and reports them is its own, and no Flux controller is involved. "Wraps Flux" is
therefore not accurate, but the credit belongs at the top of its README:

> folder-apply is a service in your cluster that applies a folder of Kubernetes manifests on request
> and reports each write. Its caller sends the files and decides when to apply. It is built on the
> server-side apply library from [Flux](https://fluxcd.io).

The text describes who does what, and does not send readers to Flux instead. Someone who runs
folder-apply with GitOps Reverser is in the right place.

## Where the code lives

It stays in this repository for now. The protocol is still changing, and one pull request can change
and test both sides. It moves when it has users who do not run the operator, when a second
implementation of the protocol exists, or when it needs its own release rhythm. The
[plan](folder-apply-plan.md#where-the-code-lives) has the full comparison.

**A move changes no API.** `FolderApplier` stays in the `configbutler.ai` group when its code leaves,
and `FolderApplyClaim` stays with GitOps Reverser. The image, the field manager and the token audience
already have their final names. What changes for a user is the chart that installs it.

## Resetting an experimental installation

The rename lands before the first release that contains these kinds, so there is no migration. An
installation made from a development build needs a reset, because two things outlive the rename:

- **The inventory is in the old object's status.** A new `FolderApplier` starts with an empty one, so it
  never prunes what the `DirectApplier` applied.
- **The old field manager still owns its fields.** A field that later leaves the folder stays on the
  object, because `gitops-reverser-applier` still claims it.

The simplest reset is a new cluster. In an existing one, delete the objects the `DirectApplier`
applied, then the `DirectClaim` and `DirectApplier` objects, and then their two CRDs, which Helm does
not remove.
