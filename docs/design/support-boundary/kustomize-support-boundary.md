# Kustomize support boundary

> **Current design and implementation record.** The verdicts in
> [support-contract.md](support-contract.md) are authoritative; this document explains the
> Kustomize-specific reasoning and the narrow route to future expansion.

Kustomize is safe to reverse only when a change has one writable expression in the
repository. We use Kustomize to verify a proposal; we do not try to invert its entire
language.

## 1. Field taxonomy

| Class | Fields | Boundary |
|---|---|---|
| Editable declarations | local `resources`/`bases`, `namespace`, `images`, `replicas` | supported where the layout provides one write home |
| Editable inputs | `configMapGenerator` with `disableNameSuffixHash: true` and no `behavior: merge`/`replace` | an edit lands in the `files:` file, on the `envs:` line or in the `literals:` item it came from; a new or removed key follows the [generator-input rules](../../spec/gittarget-folder-rule.md#generator-inputs); a delete removes the entry |
| Tolerated build context | `patches:` with local strategic-merge `path:` documents | rendered and retained, never edited; the one patch authored is a `$patch: delete` for an object an overlay inherits |
| Planned authoring surface | scalar strategic-merge patch for an inherited field | see [patch authoring](patch-authoring.md) |
| Refused | inline/JSON6902/deprecated patches, `secretGenerator`, a hash-suffixed `configMapGenerator` or one with `behavior: merge`/`replace`, `components`, `namePrefix`/`nameSuffix`, remote bases, `helmCharts`, plugins (`generators`, `transformers`, `validators`), `replacements`, `vars` | no safe or owned inverse in the current model |
| Refused for editor safety | `configurations`, `openapi`, `crds` | they alter merge semantics that the writer must not guess |

`labels`, `commonLabels`, and `commonAnnotations` are not field-authoring channels.
The source-form projection keeps render-supplied values out of source bytes when the
source already renders to the live value. That avoids transformer leakage without making
these fields a general reverse-edit feature.

## 2. Accepted layouts

| Layout | Status | Write rule |
|---|---|---|
| Plain manifest folder | Shipped | edit its KRM documents in place |
| Self-contained Kustomize root | Shipped | edit a local document or declared `images`/`replicas` entry |
| External-base overlay | Shipped, narrow | read the base as context; write only inside the selected overlay |

An external-base overlay can edit an existing overlay-local document and a declared
image/replica entry. Its shared base is read-only. Creating a new overlay-local resource
and adding its `resources:` entry is **shipped**, and so is **authoring a missing
`images:`/`replicas:` entry** when a base-supplied image or replica count is changed in one
environment — the writer creates the entry (and the section, if absent) in the overlay's own
kustomization, verified by re-render, rather than writing the base. A **`$patch: delete`** is
also authored for an object the overlay inherits from its base. A strategic-merge patch that
**edits a field** of a base-owned object is *not* authored — it stays read-only build context —
and that field-patch authoring is the one remaining overlay gap. `scan-repo` now adopts
external-base overlays too (a `kustomize-overlay` candidate is reported accepted).

```mermaid
flowchart LR
    B[base: read-only context] --> O1[overlay test]
    B --> O2[overlay production]
    O1 -->|one writable home| W[write only under test]
    O2 -->|one writable home| P[write only under production]
    B --> X[never write base through an overlay]

    classDef yes fill:#dfd,stroke:#3a3,color:#111
    classDef no fill:#fdd,stroke:#c33,color:#111
    class W,P yes
    class X no
```

## 3. The invariant

The write contract has one home in
[GitTarget granularity §1](gittarget-granularity-and-cross-environment-edits.md):

1. **L1: write scope.** A write never leaves the target's `spec.path`.
2. **L2: fan-in.** A file reached by more than one render root is never edited in place.

Reads may include a shared base so we can build the selected overlay; writes may not. A
violation aborts the whole flush before any commit and reports `WriteBoundaryRefused`.
This makes an inherited base field (an env var, resource limit, or argument) deliberately
unwritable until patch authoring supplies an overlay-local expression.

## 4. Rendering and verification

The operator embeds the real `sigs.k8s.io/kustomize/api` implementation. It is a
verification renderer, not a deployment engine: Flux, Argo CD, or another controller still
deploys the repository.

For every planned batch, [`VerifyBatchRenders`](../../../internal/manifestanalyzer/render_verify.go)
rebuilds the affected root in an in-memory filesystem. A write is permitted only if the
edited object equals the requested live object and every other rendered object is unchanged.
The filesystem is the jail; `LoadRestrictionsNone` is needed to match Flux's valid
out-of-root local references. Plugins are disabled, and a build is refused as soon as kustomize
reads a kustomization that names a URL or a Git repository in any field it would load: a base, a
patch, a generator input, a plugin's configuration. So an in-memory build cannot fetch or execute
user code.

This proof lets us tolerate a local strategic-merge patch as context: an image or replica
entry can remain editable even when a patch exists. It does not make patch authoring safe by
itself. A field owned by a patch remains refused until the proposal, attribution, and proof
described in [patch authoring](patch-authoring.md) exist.

## 5. Deliberate non-goals

- No chart inflation or remote-base resolution.
- No plugin execution or controller-side transform emulation.
- No write-through to a shared base or another environment.
- No generic inversion of patches, name references, or merge keys, and no generator beyond a
  hash-disabled `configMapGenerator`.

The fixture corpus under [`test/fixtures/gitops-layouts/`](../../../test/fixtures/gitops-layouts/)
is the executable evidence for these verdicts. The more detailed history of the renderer and
overlay implementation lives in [render-root scoping](render-root-scoping.md).
