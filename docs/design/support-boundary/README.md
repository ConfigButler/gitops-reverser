# Support boundary

> **Current status:** [support-contract.md](support-contract.md) is the single source of
> truth. This page is the short map: it separates shipped behavior, active design work,
> and historical implementation records.

GitOps Reverser edits the Git document that a careful human would edit. The target
boundary refuses controller-expanded output, shared source context, machine-written paths,
and a construct whose change cannot be expressed in one owned document. Provenance and
machine-writer enforcement are still planned; the contract labels those rows explicitly.

```mermaid
flowchart LR
    G[Git intent] --> R[rendered live object]
    R -->|one writable home| W[write back]
    R -->|no home, shared home,<br/>or machine writer| X[refuse]

    classDef yes fill:#dfd,stroke:#3a3,color:#111
    classDef no fill:#fdd,stroke:#c33,color:#111
    class W yes
    class X no
```

## Start here

- [Support contract](support-contract.md): current verdicts for every supported and
  refused construct.
- [Kustomize support boundary](kustomize-support-boundary.md): field taxonomy and
  accepted layouts.
- [Render-root scoping](render-root-scoping.md): how an external-base overlay is
  rendered safely while the base remains read-only.
- [GitTarget granularity](gittarget-granularity-and-cross-environment-edits.md): the
  sole definition of the L1 filesystem and L2 fan-in write boundary.

## What is implemented

| Shape | Current behavior |
|---|---|
| Plain KRM and higher-level KRM documents | Editable in place, preserving document form where possible. A `HelmRelease`, `Application`, KRO resource, or Crossplane claim is ordinary intent-layer KRM. |
| Self-contained Kustomize | Local `resources`, `namespace`, `images`, and `replicas` are supported. Image and replica changes write to their declaring entry. |
| External-base overlay | The overlay may read `../../base` as context, but writes remain inside the target overlay. Existing overlay-local documents and declared image/replica entries are editable; a brand-new object is created as an overlay-local file registered in the overlay's own `resources:`; and changing a base-supplied image/replica in one environment **authors a new `images:`/`replicas:` entry** in the overlay. Other base-owned fields are refused. |
| Path-based strategic-merge patch | The render is accepted and a patch that **edits a field** is read-only context: never authored or edited. The one authored patch is **`$patch: delete`** for an object an overlay inherits from its base (a patch file plus a `patches:` entry), verified by re-render. |
| ConfigMap generator with hash disabled | Live data edits write through to `files:`, `envs:`, or `literals:` inputs. Input files are read regardless of ignore patterns. See the [generator-input contract](../../spec/gittarget-folder-rule.md#generator-inputs). |
| Helm chart directory | Read-only chart material; a target rooted inside a chart is refused. |
| Render verification | A proposed batch is built with kustomize before any bytes are written. Mismatch or blast-radius change refuses the flush. |
| Write boundary | Writes never leave `spec.path`, and a file read by more than one render root is never edited in place. |
| Foreign-content boundary | A GitTarget subtree is operator-exclusive: files without a recognized role or ignore match refuse the folder, as do symlinks. Documentation (`*.md`), a license, and `.gitignore`/`.gitattributes`/`.gitkeep` are ignored by default patterns, which a `spec.ignoredFiles` entry can negate (`!*.md`). Anything else is named in `spec.ignoredFiles`. |

Three overlay capabilities are now shipped and verified by re-render: creating a **new object**
(an overlay-local file plus its `resources:` entry); **authoring a missing `images:`/`replicas:`
entry** when a base-supplied image or replica count is changed in one environment; and
**`$patch: delete`** for an object the overlay inherits from its base. Editing a specific
environment adds the override, or the deletion, for you. The remaining overlay gap is a
strategic-merge patch for a base-owned *field* that is not an image, replica, or whole-object
delete. `scan-repo` now adopts external-base overlays too, matching the runtime: it reports a
`kustomize-overlay` candidate as accepted and lets its `editable` count show how much the
overlay owns (a pure passthrough overlay is adopted yet `editable: 0`).

## Active design work

| Question | Design record |
|---|---|
| Operator-authored patches for base-owned fields | [Patch authoring](patch-authoring.md) |
| Out-of-folder Flux/Argo render context | [Render fidelity](render-fidelity.md) |
| Controller-expanded resources and provenance | [Expansion boundary](expansion-boundary-and-corpus-organisation.md), [orchestrator knowledge](orchestrator-knowledge-boundary.md) |
| Git-authored Helm values and ConfigMap-backed content | [Values-content architecture](values-content-architecture.md), [values-file projection](values-file-projection.md) |
| Kpt packages and KRM functions | [Kpt and KRM functions](kpt-and-krm-functions.md) |
| Secrets and other document capabilities | [Resource capability model](resource-capability-model.md), [write-only encrypted secrets](write-only-encrypted-secrets.md) |

## Current refusals

The writer refuses Helm inflation, Kustomize plugins, remote bases, `secretGenerator`, and
ConfigMap generators with a name hash. Supported ConfigMap edits go back to the generator inputs.
Paths with another writer and controller-generated children are also target refusals, but their
provenance/ownership enforcement remains planned. The support contract
distinguishes those planned gates from the permanent construct boundary.

## Next work and deferred proposals

The [dependency-graph backlog](../../future/dependency-graph-plan-and-backlog.md) owns the next
adoption check and the sequence toward Helm input modeling. The
[Helm-light proposal](helm-light-support-boundary.md) remains deferred; generator write-through
provides no proof that a Helm-rendered field can be mapped back to a values key.

## Reference library

- [Render attribution](render-attribution.md): implementation history and remaining attribution
  questions. Current graph integration is in
  [the write-path specification](../../spec/dependency-graph-on-the-write-path.md).
- [Repository discovery](repo-discovery-and-onboarding-scan.md): read-only onboarding report.
- [Renderer abstraction](renderer-abstraction-idea.md) and
  [Kustomize token writeback](kustomize-token-writeback-explained.md): exploratory and
  teaching records.
- [Values-content architecture](values-content-architecture.md): why a values file is a
  Git content surface rather than a field to copy into an `Application` or `HelmRelease`, and
  the staged design for safely editing it.
- [Git write preflight](../git-write-preflight.md): an unimplemented admission-check proposal.
  The runtime folder acceptance gate already exists; admission preflight is a separate decision.
- [Admission consent](admission-consent.md): a deferred extension. Reverting a refused edit on the
  cluster is opt-in, through `onRefusal: Reapply` and [the apply trigger](../apply-trigger.md);
  preflight itself promises no automatic rollback.
- Historical implementation records: [image/replica edit-through](finished/images-and-replicas-edit-through.md)
  and [higher-level KRM support](support-contract.md).
- [Fixture corpus](../../../test/fixtures/gitops-layouts/): executable evidence; its
  generated `support-today.md` is a scanner report, not the runtime contract.
