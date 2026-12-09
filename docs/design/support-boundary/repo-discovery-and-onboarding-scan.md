# Repo discovery and onboarding scan

> A read-only capability of the `manifest-analyzer` CLI and the public
> `pkg/manifestanalyzer` library. It ships **no operator code**: the operator never
> discovers anything.
>
> Status: **first cut shipped 2026-07-09**. The engine it needs was already shipped;
> this adds a new entry point plus a report contract. See
> [First cut (shipped)](#first-cut-shipped-2026-07-09) for what actually landed and where
> it refines the sketch below.
> The next step, a CLI that takes the `GitTarget` and asks the dependency graph, is
> [onboarding-cli-improvements.md](../onboarding-cli-improvements.md) (2026-12-09).
> Captured: 2026-07-09
> Related:
> [README.md](README.md),
> [kustomize-support-boundary.md](kustomize-support-boundary.md),
> [finished/images-and-replicas-edit-through.md](finished/images-and-replicas-edit-through.md),
> [support-contract.md](support-contract.md),
> [../manifest/file-agnostic-placement.md](../../layout/new-file-placement-rules.md),
> [../../finished/current-manifest-support-review.md](../../spec/current-manifest-support-review.md)

## Why this exists

Between "here is a repository" and "here is a `GitTarget` that edits one folder of
it" sits an **onboarding** step the operator deliberately does **not** perform:

- Which folders in this repo can become `GitTarget`s?
- What **layout** is each (plain per-env folder, single-context kustomize,
  base + overlays)?
- Which are **supported today**, which are **refused**, and *why*?
- What namespace does each resolve to, and what `GitTarget`/`WatchRule` would
  express it?

None of this is the operator's job, and it must stay that way. This doc designs
the discovery capability as an extension of the existing `manifest-analyzer`
CLI + its shared `internal/manifestanalyzer` engine, and defines the
machine-readable report a tool built on top of the operator consumes.

## The boundary this respects: the operator never discovers

The operator is intentionally the opposite of Argo/Flux — it does not scan a
repo to find apps. A `GitTarget` is told **exactly one** subtree:
`spec.path` is required, `MinLength=1`, has no default, and is immutable
(`api/v1alpha3/gittarget_types.go`); every scan is hard-scoped to
`spec.path` (`scanSubtree`, `internal/git/tree_view.go`); and overlap between `GitTarget`s is actively
refused to preserve one-owner-per-folder (`checkForConflicts`,
`internal/controller/gittarget_path_overlap.go`).

Repo-wide target discovery is therefore a **new axis**, not a new operator
feature. Putting it in the operator would fight both the simplicity goal and the
one-owner invariant. It belongs in the CLI/library, and anything built on top of the
operator consumes its report — exactly the division already recorded in
[file-agnostic-placement.md](../../layout/new-file-placement-rules.md) and the
[README](README.md) responsibilities table:

| Layer | Owns | Gains repo-wide discovery? |
|---|---|---|
| **GitOps Reverser (operator)** | watch live state, edit one subtree, push a branch, expose `CommitRequest` status | **No.** Unchanged. One `GitTarget` = one subtree. |
| **`manifest-analyzer` CLI + `internal/manifestanalyzer` library** | folder walk, acceptance gate, placement, refusal reasons — already shared with the operator | **Yes.** New repo-wide entry point + report. Read-only, writes nothing, needs no cluster. |
| **A tool built on top of the operator** | repo access, CR generation, PR creation | Consumes the report → generates `GitProvider`/`GitTarget`/`WatchRule` → opens PRs. Still no operator Git-host knowledge. |

### Why walking a whole repo does not re-open Pandora's box: discovery ≠ support

Scanning every folder sounds like it re-opens every kustomize question. It does not,
because **discovery is broad and read-only while the write contract stays narrow and
principled** — they are deliberately different jobs. scan-repo classifies what a folder
*is*; it never widens what the operator will *write*. The write boundary is not a
hand-maintained feature allowlist but a **consequence of one rule**: every edit must have a
single writable Git destination that round-trips
([boundary §1–§4](kustomize-support-boundary.md)). Anything that creates
resources or mutates identity (generators, patches, `components`, `namePrefix`/`nameSuffix`,
Helm inflation, `replacements`) has no source document to write an edit into, so it is
refused *structurally* — not "unimplemented," but non-invertible.

That is the escape from the "support every kustomize feature" trap: a repo may use
constructs the operator will never write, and discovery's only job is to **say so, honestly,
per folder**. You onboard a kustomize repo without supporting kustomize writes. The refusal
reasons are the honesty surface — "here is exactly what we will not touch, and why" — not a
gap to apologise for.

## The engine is already there

The discovery pass is mostly reuse. The CLI and the live reconciler already
share one engine (`Scan` is documented as "the one planner shared by the
manifest-analyzer CLI and the controller's scan path",
`internal/manifestanalyzer/scan.go`), and `manifest-analyzer` already scans a
**single** folder read-only with no cluster:
`ScanDir(ctx, dir, nil, nil, policy)` (`--mode scan-folder`).

The building blocks a repo-wide pass needs all exist:

| Need | Existing symbol |
|---|---|
| Walk a tree, classify each entry | `collectFiles` (`analyzer.go`), `ClassifyEntry` (`gittargetignore.go`) — roles `ManagedYAML` / `OperatorArtifact` (kustomizations recognized) / `Foreign` (refused) |
| Enumerate render roots | `renderRoots` (`overrides.go`) — "kustomization directories no other kustomization references" |
| Run the adoption gate | `Accept` / `AcceptStructureOnly` (`acceptance.go`), refusal reasons `AcceptanceRefusedError` / `RefusalError` (`acceptance_refusal.go`) |
| Resolve namespaces / variants | `resolveNamespaceContext`, `NamespaceSource` (`Explicit`/`Kustomize`/`None`) (`store.go`) — variant→namespace is free when overlays set `namespace:` |
| Detect target overlap | mirror `checkForConflicts` (`gittarget_path_overlap.go`) so no two proposed targets overlap |

What is genuinely new: **a whole-repo pass** (today's `ScanDir` is subtree-only),
**candidate enumeration**, **layout classification**, and the **report
contract**.

## The discovery algorithm

```mermaid
flowchart TD
    A[Walk whole repo once<br/>skip .git, default ignore patterns] --> B[Build kustomization graph<br/>across the repo]
    B --> C[Enumerate candidate subtrees]
    C --> C1[render roots<br/>renderRoots]
    C --> C2[plain leaf KRM folders<br/>no kustomization]
    C1 --> D{Per candidate:<br/>run acceptance gate}
    C2 --> D
    D --> E[classify layout +<br/>namespace/variants +<br/>refusal reasons]
    E --> F[Detect overlap / nesting<br/>between candidates]
    F --> G[Emit report:<br/>text + JSON + exit code]
```

1. **Walk the whole repo once.** Reuse `collectFiles` semantics but over the
   full tree rather than a single subtree; skip `.git`; apply the default
   ignore patterns only, since `spec.ignoredFiles` belongs to a `GitTarget` the scan does not
   have yet; never follow symlinks (matches `ScanDir`).
2. **Build the kustomization graph** across the repo and compute render roots
   (`renderRoots`). A render root reached by no other kustomization is a natural
   target unit; its inferred `namespace:` (when set) is the variant identity.
3. **Enumerate candidates:** every render root, plus every plain leaf folder of
   KRM documents that no kustomization owns (many GitOps tools apply a directory
   of manifests directly — the common "one plain folder per environment" layout).
4. **Run the same acceptance gate the operator runs** per candidate, scoped to
   the candidate subtree plus the read-only context it reaches (bases via
   `../../base`). This yields, per candidate: accepted?, refusal reasons, layout
   class, inferred namespace(s)/variants, KRM vs non-KRM document counts.
5. **Detect overlap/nesting** between candidates (mirroring
   `gittarget_path_overlap`) so a caller never proposes two `GitTarget`s that
   would be mutually refused.
6. **Emit** the report (below).

### Layout classification

Discovery reports the layout and its **scanner classification** as two distinct truths.
The narrow external-base overlay runtime has shipped, and this scanner now matches it: it
runs the same adoption gate over the overlay's render scope rather than blanket-refusing.

| `layout` | Meaning | Scanner output today |
|---|---|---|
| `plain` | Directory of KRM docs, explicit namespaces, no kustomization | ✅ supported today |
| `kustomize-single` | One render root; `namespace` + `resources`/`images`/`replicas` | ✅ supported today |
| `kustomize-overlay` | Base + N overlay roots, one namespace per overlay | ✅ adopted today; the render scope passes the gate and `editable` shows how much the overlay owns (a pure passthrough overlay is adopted yet `editable: 0`). Base-owned fields and new overlay objects stay write-time-planned |
| `refused-structural` | Helm inflation, generators with hash suffixes, `components`, `namePrefix`/`nameSuffix`, remote bases, `configurations`/`openapi`/`crds` | ⛔ permanent — the support contract |
| `refused-fleet-root` | `clusters/` + `apps/` + `infra/` cluster-root repo (a `GitTarget` points at an app subtree, never a cluster root) | ⛔ never shipped as a layout, and the repo-level flag that stood in for it is gone |
| `refused-out-of-band` | Namespace/transform injected outside the folder (Flux `postBuild`/`targetNamespace`, Argo Application-level overrides) | ⛔ permanent — round-trip cannot hold |

> **Shipped reconciliation (first cut).** Two rows above are *not* per-candidate
> layouts in practice. `refused-fleet-root` shipped as a **repo-level** flag
> (`summary.fleetRoot`) and has since been **removed**: a cluster root is one because
> a cluster points at it, which no scan of the repository can see, so the flag was a
> directory-name guess nothing read. Nothing replaces it — the repo root is not a
> candidate either way, and leaf app folders surface as normal candidates. The honest
> form is a per-folder judgement from the documents it holds (a `FluxInstance`, a
> `flux-system` bootstrap `Kustomization`), designed as `NotAnEditingTarget` in
> [orchestrator-knowledge-boundary.md](orchestrator-knowledge-boundary.md).
> `refused-out-of-band` is **not detected**:
> a structure-only folder walk cannot see a transform injected by a Flux `Kustomization`
> or Argo `Application`. Those CRs are themselves KRM documents in the repo, so detecting
> out-of-band overrides later means parsing the fleet CRs and cross-referencing the app
> subtree they target — a bounded future capability, already flagged as a "much-later
> feature" in [boundary §2](kustomize-support-boundary.md). The first
> cut therefore ships four candidate layouts: `plain`, `kustomize-single`,
> `kustomize-overlay`, `refused-structural`.

The distinction between an **adopted** `kustomize-overlay` and a **permanently refused**
`refused-structural` render root stays load-bearing: the first is a bounded supported layout
the operator renders through render-root scoping, the second is the permanent boundary.
Discovery must never collapse them — an overlay must not be reported as a hopeless structural
refusal, and helm inflation must not be reported as an adoptable overlay. The former
`overlay-fan-out-unsupported` reason is retired now that the scanner matches the runtime.

## The report contract

Two renderings, matching the existing `--format text|json` split. JSON is the interface a
tool built on top consumes. The shape below is what the
[first cut](#first-cut-shipped-2026-07-09) emits, per candidate — **except `proposedGitTarget`,
which is the eventual goal and is
not emitted yet** (CR proposal is deferred). Do not copy `proposedGitTarget` as if it
were live output. (The block is fenced `jsonc` because it carries an explanatory
comment — the shipped report is strict JSON.)

```jsonc
{
  "path": "apps/podinfo/overlays/test",
  "layout": "kustomize-overlay",
  "acceptedByOperator": false,
  "refusalReasons": [
    { "code": "overlay-fan-out-unsupported", "detail": "base \"apps/podinfo/base\" is read from outside this folder's subtree and is shared by 3 render root(s); render-root scoping required" }
  ],
  "renderRoot": true,
  "readScope": ["apps/podinfo/base"],
  "inferredNamespace": "podinfo-test",
  "resources": { "rendered": 4, "editable": 0, "nonKrm": 0 },

  "proposedGitTarget": {                          // FUTURE — not emitted by the first cut
    "spec": {
      "gitProviderRef": { "name": "<from onboarding config>" },
      "branch": "<provider default allowedBranch>",
      "path": "apps/podinfo/overlays/test"
    }
  }
}
```

`resources` replaces the earlier `documents: { krm, nonKrm }` sketch with the shipped
`{ rendered, editable, nonKrm }` split (see [First cut](#first-cut-shipped-2026-07-09) for
why rendered and editable diverge for overlays). Plus a repo-level summary:
`candidatesByLayout`, `accepted`/`refused` counts, `overlapConflicts`, `readEdges`, and
`unsupportedConstructs` (so a caller can say "this repo uses Helm inflation in `infra/`,
which the operator does not manage").

**Exit codes** reuse the CLI convention (`exitOK=0`, `exitRefused=1`,
`exitUsage=2`). The eventual design: `--policy report` always exits 0 (pure report);
`--policy refuse` exits 1 when **zero** candidates are acceptable — i.e. "is this repo
onboardable at all?", the useful CI/onboarding gate. **The first cut does not yet apply
`--policy` in scan-repo mode** — it always exits 0 (or 2 on an I/O error); the refuse
gate is deferred.

## CLI surface

A new mode on `manifest-analyzer` (shipped form):

```bash
manifest-analyzer --mode scan-repo --format json <repo-root>
```

Naming note: the modes are named after the question they answer, matching the
public [`pkg/manifestanalyzer`](../../../pkg/manifestanalyzer) entry points —
`scan-folder` asks "may **this folder** become a GitTarget?" (`ScanFolder`) and
`scan-repo` asks "which folders under **this repo root** could?" (`ScanRepo`). The first
cut shipped these as `scan` and `repo-walker`; both were renamed when the package became
a supported contract, with no back-compat aliases. `repo-walker` named an internal
traversal phase rather than a contract, and a bare `scan` was asymmetric once a
repo-level scan existed.

The existing `--mode discovery` is **Kubernetes API discovery** (a served-GVR dump
against a kubeconfig), unrelated to repo discovery; renaming it to `--mode api-discovery`
so "discovery" is not overloaded remains a possible follow-up. `--policy` is accepted for
symmetry but the repo-level refuse gate is deferred (see
[First cut](#first-cut-shipped-2026-07-09)).

The report should also be exposed as a **library function**, with the CLI mode as the thin
wrapper + CI gate. Library-first keeps a caller from shelling out and re-parsing JSON.

## First cut (shipped 2026-07-09)

A lean first slice landed on 2026-07-09. It **reports**; it does not yet **propose**.
Library-first, as recommended above.

**Surface.** `ScanRepo(ctx, root) (RepoReport, error)` in
`internal/manifestanalyzer/scan_repo.go`, with `--mode scan-repo <root>`
(`--format text|json`) as a thin CLI wrapper. Read-only, no cluster, symlinks never
followed — the same posture as `ScanDir`, over the whole tree. It reuses `collectFiles`,
`parseKustomizations`/`renderRoots`, the `Scan`/acceptance gate, and mirrors
`gittarget_path_overlap` for nesting.

A tool consuming this from Go imports [`pkg/manifestanalyzer`](../../../pkg/manifestanalyzer)
— `ScanRepo` and `ScanFolder` — rather than exec'ing the binary. That package is the
supported, versioned projection of the reports below; the engine above stays internal and
free to move.

**Report shape as shipped**, refining the sketch above. The document is a KRM envelope:
`apiVersion: manifestanalyzer.configbutler.ai/v1alpha1`, `kind: RepoReport`, the scan request
in `spec` (`root`, `mode`) and everything found in `status` (`generator`, `candidates`,
`summary`). The candidate blocks below live under `status.candidates`. Per candidate: `path`,
`layout`, `acceptedByOperator`, `refusalReasons[]` (`{code, detail, solvable, actor}`),
`renderRoot`, `readScope[]`, `readBy[]`, `inferredNamespace`, `resources`, `renderedTypes`,
`overlapsWith[]`.

- **`readScope`, `readBy` and `summary.readEdges` are one relation, three projections** —
  the repository's folder dependency graph. An edge means *this candidate's build renders
  documents that live in that directory, which it does not own*. Two of the report's most
  confusing outcomes are edges, and neither is legible without them. An overlay accepted
  with `editable: 0` is not a puzzle once `readScope` says where its documents live. And
  `overlapConflicts` answers "are these two candidates nested?", while the neighbouring
  question — *is this folder one other folders render from?* — is `readBy`, and it decides
  whether adopting it is merely wrong or actively disruptive.

  The relation is the directory projection of **the files the build reads**, as the dependency
  graph records them from kustomize itself, the same files the scoped acceptance gate renders
  from, and that is the point: a build reads a folder through a base directory, through a
  `resources: ../shared/deployment.yaml`, through a component, and through a
  `patches: [{path: ../../shared/patch.yaml}]`, and only the first is a kustomize base. Any
  second enumeration of "what does this build load" would drift from the one the writer
  obeys — an external patch was invisible to a first version of this graph for exactly that
  reason (corpus fixture `supported/external-patch`).

  The edges are **reach, not direct reference**: a root reaching a base through another base
  gets an edge to each, and a directory nested under one the same root already reads is
  folded into its parent. They answer "which folders does this build depend on", not "who
  references whom, in what order".

  The graph's nodes are two classes, which is why `readBy` alone would not have been enough.
  A folder some kustomization references is never a render root — being referenced is
  exactly what disqualifies it — so it is a node the candidate list never mentions, and
  **most edges end at one**. The report does not publish those separately: they are the edge
  targets absent from `status.candidates`, a set difference a consumer can take without
  knowing any render rule, and a published index of them would be a second thing to keep
  true (an earlier cut called them `readOnlyBases`, which was also wrong twice over — a
  patch directory is neither a base nor read-only in any sense the name implies).

  `readBy` is non-empty in the remaining case: a plain folder holding a file some distant
  kustomization lists under `resources:` is a candidate another folder genuinely depends on
  (corpus fixture `supported/shared-file-reference`).

  What this is NOT: the Flux dependency graph. `Kustomization.spec.dependsOn`, `sourceRef`
  and `HelmRelease.spec.dependsOn` are document semantics, not folder structure, and some of
  them are not answerable from a repository at all — Flux 2.9's `ArtifactGenerator` assembles
  an artifact from copy globs, so a `spec.path` may point inside a generated tarball that
  only resolves against a running cluster. Same boundary as the deleted `fleetRoot`: the scan
  answers what the tree can answer.

- **`renderedTypes` says what is IN a candidate, not just how much** — which type lands in
  which namespace, as the folder RENDERS. For a render root it is read off the real
  kustomize build the scan already runs, so a base outside the subtree is included and a
  `namespace:` transformer is already applied; for a plain folder the documents are the
  render. A consumer can scan `apiVersion`/`kind` headers itself, but the moment a layout
  transform is involved the two answers diverge silently — and in the direction of
  provisioning something the writer then refuses.

  ```yaml
  renderedTypes:
    byNamespace:
      storefront: [apps/v1/Deployment, v1/Service, v1/ConfigMap]
      payments:   [apps/v1/Deployment, v1/Service]
    namespaceUndeclared: [v1/ConfigMap]
  ```

  **The pairing is the contract, and a union would not do.** A set of types beside a set of
  namespaces reads as every combination of the two: a folder rendering a Deployment into
  `storefront` and a Service into `payments` would describe four pairs, two of which exist
  in no repository, and a tool generating one watch rule per pair would authorize watches
  that match nothing. `byNamespace` has only the real pairs.

  Types are canonical GVK strings — `group/version/kind`, or `version/kind` for the core
  group. It is [`GVK.String`](../../../internal/manifestanalyzer/analyzer.go) and the
  spelling `summary.byGvk` already uses.

  **`namespaceUndeclared` is not "cluster-scoped".** It is every type that renders WITHOUT a
  namespace, which is two facts this scan cannot separate: a genuinely cluster-scoped type,
  and a namespaced type relying on whatever the applier defaults to. Deciding between them
  needs API discovery, and a structure-only scan has none, so the honest reading is "we do
  not know where these land". A scan that does have discovery can split them — in a field
  added at that point, not a name reserved now for a shape nobody has designed.

  These gate steps that are not cheap to undo. A type the destination does not serve fails
  the forward apply with `no matches for kind` and waits for the next resync rather than
  degrading, so the schema has to be installed before the folder is picked. And naming a
  GitTarget's allowed source namespaces, or one WatchRule rule per (type, namespace), needs
  the exact pairs — `inferredNamespace` is one name, and a folder can render into several.
- **`solvable` says whether anyone can make the candidate acceptable with this release**,
  and `actor` (`repository-author`, `platform-operator`) names who. It is decided by the
  check that raised the refusal, because the same code answers differently depending on the
  branch: `unsupported-kustomize` is solvable for a build file the author broke and not for
  a generator or a remote base. It describes the release you are running and promises
  nothing about the future. See
  [analyzer-consumer-contract-asks.md](../../finished/analyzer-consumer-contract-asks.md).
- **`status.generator`** names the build that produced the report, so a document that
  outlives the process that made it still says which release decided its contents.

- **`resources` splits the KRM two ways** instead of the sketch's single `documents.krm`:
  `{ rendered, editable, nonKrm }`. `rendered` counts the documents the candidate actually
  renders — for a kustomize candidate that is the **resources graph** (files the
  kustomization lists, following bases), *not* parked YAML a kustomization does not
  reference; for a plain folder it is the whole directory. `editable` counts only the
  rendered source physically in the candidate's own subtree. They are equal for plain /
  self-contained kustomize candidates and **diverge for an overlay** (e.g. `rendered: 2,
  editable: 0`) — the overlay renders a base it cannot edit, which makes the overlay gap
  legible at a glance.
- Repo summary: `candidatesByLayout`, `accepted`, `refused`, `overlapConflicts[]`,
  `unsupportedConstructs[]`.
- `proposedGitTarget` is **not** emitted yet — CR proposal is deferred.

**Fidelity to the operator.** `acceptedByOperator` runs the live writer's own gate per
candidate — `Scan` with `WriterAllowlist` (kustomize build directives **plus** the
operator's `.sops.yaml` bootstrap config), so a folder the writer would adopt is not
falsely reported refused. A refused plain / self-contained candidate carries the gate's
issues as `refusalReasons` (`{code, detail, solvable, actor}` — duplicate identity, non-KRM YAML, a foreign
file, an unsupported nested kustomization, …), never a bare `false`. The structural gate
refuses `openapi`/`crds` alongside `configurations`, matching the
[support boundary §1](kustomize-support-boundary.md).

**Classification findings.**

- The overlay discriminator that marks a render root `kustomize-overlay` is precisely **the
  base escaping the render root's own subtree** (`../../base` resolves outside the candidate).
  A base nested *within* the subtree keeps the root `kustomize-single`. Both are adopted; the
  distinction is only that an overlay renders — and cannot edit — an out-of-subtree base, so
  its `editable` count can be lower than `rendered`. Acceptance of the overlay comes from
  running the same gate the live writer runs over the overlay's **render scope** (the overlay
  subtree plus the exact base files its graph reaches), so the report cannot drift from the
  runtime; the former `overlay-fan-out-unsupported` reason is retired.
- `refused-fleet-root` shipped as a repo-summary flag (`fleetRoot: true`) rather than a
  per-candidate layout, and that flag has since been removed as an unreadable guess (see
  the note above): the repo root is not a candidate regardless, and leaf app folders
  surface normally. `refused-out-of-band` is not detected yet — a structure-only
  scan sees no out-of-band namespace/transform signal to refuse on.
- Namespace inference is purely structural (no cluster): a render root's `namespace:`
  transformer, else the single explicit `metadata.namespace` on a plain folder's
  documents (none/ambiguous → empty).

**Deferred** (unchanged from the non-goals): `proposedGitTarget`/CR + `WatchRule`
generation, the `--mode discovery` rename, and the repo-level `--policy refuse` exit gate
(exit codes stay simple — `exitOK`, or `exitUsage` on an I/O error).

**Corpus.** Golden reports under
`internal/manifestanalyzer/testdata/scan-repo/{supported,unsupported}/<fixture>/` with a
sibling `<fixture>.golden.json` each (regenerate with `UPDATE_GOLDEN=1`), covering
plain-per-env, kustomize-single, base+overlays, HelmRelease document vs. helm inflation,
unsupported kustomize (incl. `openapi`/`crds`), fleet-root, overlapping, no-krm, and
regression fixtures for the counting/acceptance edges — an overlay whose base pulls in a
nested base (deduped `rendered`), an overlay base holding parked YAML (excluded from
`rendered`), a plain folder the gate refuses (issues surfaced as `refusalReasons`), and two
read-graph fixtures: `shared-file-reference` carries both node classes at once (an accepted
overlay reading a base nobody is offered, plus a file inside an accepted plain candidate —
the only shape in which `readBy` is non-empty), and `external-patch` pins the edge to a
folder reached only through a `patches:` entry.

## Boundaries and non-goals

- **Not deploy discovery.** We are the reverse of Argo/Flux; this finds *editing*
  targets, never "apps to deploy."
- **Writes nothing, no Git-host calls, no cluster required.** Structure-only,
  read-only, symlinks never followed — same posture as `ScanDir`.
- **Proposes, never creates.** The CLI/library emits candidate `GitTarget`s; a tool
  built on top decides, renders the actual manifests (naming, labels, ownerRefs),
  and opens PRs. CR generation stays out of the operator.
- **Moves no boundary.** Discovery only reports. It cannot widen the runtime;
  its overlay follow-up is a classification correction for already-shipped narrow
  render-root support.
- **`WatchRule` proposal is optional (open question).** Discovery can suggest
  `WatchRule`s from the kinds present in a folder, but watch selection is about
  *which cluster resources flow*
  ([higher-level KRM documents](support-contract.md)),
  orthogonal to the Git path — it may be cleaner to stop at `GitTarget` and leave
  watch scoping to the user.

## Relationship to the operator

- **It ships no operator code.** Everything discovery depends on is already
  shipped — the acceptance gate, render-root computation
  ([images/replicas edit-through](finished/images-and-replicas-edit-through.md)),
  and namespace inference. Discovery is additive tooling on top of the shared engine.
- **Overlay support changed discovery's *output*, not the operator.** An external-base
  overlay candidate now reports `acceptedByOperator: true` (its render scope passes the same
  gate the live writer runs) with an `editable` count that shows how much it owns — a pure
  passthrough overlay is adopted yet `editable: 0`. New overlay object creation and base-owned
  field edits stay write-time-planned; the scan reports folder adoption, not write capability.

## Test plan

- A **discovery corpus**: repo fixtures of each shape — plain-per-env, single
  kustomize, base+overlays, fleet-root (`clusters/`+`apps/`+`infra/`),
  Helm-hybrid, and nested/overlapping candidates — each with a golden JSON
  report.
- Assertions: render-root enumeration, layout classification, refusal-reason
  codes (especially `overlay-fan-out-unsupported` vs `refused-structural`), overlap
  detection, namespace/variant inference, and proposed `GitTarget` paths.
- Reuse existing corpora where they fit
  (`internal/manifestanalyzer/testdata/contextual-namespace`, the `ambiguous-*`
  folders) rather than duplicating fixtures.
- A **descriptive** corpus of real-world layouts lives at
  [`test/fixtures/gitops-layouts/`](../../../test/fixtures/gitops-layouts/): Argo CD plain
  directories, App of Apps, both ApplicationSet generators, kustomize overlays, Helm charts
  and per-environment values, the Flux monorepo and `HelmRelease` shapes,
  repo-per-environment, a cluster×app matrix, SOPS, committed rendered manifests, Flux image
  automation, and a hostile mixed folder. It records **no verdicts** — it is the input to
  deciding them. When a layout there graduates into a decision, it gains a golden report
  under `scan-repo/` above.
- Two of those fixtures raise a question this design does not yet answer: **the repository has
  other writers.** Flux's `ImageUpdateAutomation` and Argo CD Image Updater both commit to the
  same branch a `GitTarget` writes, and both depend on constructs a naive rewrite destroys — a
  `# {"$imagepolicy": ...}` setter comment on the image line, and a hidden
  `.argocd-source-<app>.yaml` that outranks the kustomization. Comment-preserving in-place
  editing is necessary but may not be sufficient; concurrent writers need a story of their own.

## Open questions

1. **Mode naming / the `discovery` collision** — *partly settled:* the repo mode is
   `scan-repo` and the folder mode is `scan-folder`, mirroring `ScanRepo` / `ScanFolder`
   (no collision). Whether to also rename the K8s-API mode to `api-discovery` is still
   open.
2. **Stop at `GitTarget`, or also propose `WatchRule`s?** — moot for now: the first cut
   proposes neither (reports only).
3. **Read-scope depth for overlays the operator refuses today** — how far up the tree to
   follow `../../base` when the operator would still refuse the folder. *First cut:*
   `readScope` is the **minimal** set of out-of-subtree directories the build reads (a base
   nested under another reached base is folded into its parent, so the rendered-document
   count never double-counts a shared nested base). It covers every build input outside the
   subtree — base directories, individually referenced resource files, and patch files
   alike. How many levels a caller should *display* remains a presentation choice. Since the
   edges are reported repo-wide (`summary.readEdges`) the caller can also walk them itself.
4. **Library vs. CLI as the integration point** — *settled:* library-first
   (`ScanRepo`), CLI (`--mode scan-repo`) as the thin wrapper + CI gate.
5. **`overlay-fan-out-unsupported` naming** — *moot: retired.* Render-root scoping shipped and
   the scanner now adopts external-base overlays, so this reason is no longer emitted. The
   public `pkg/manifestanalyzer` constant is kept (deprecated) for source compatibility; the
   naming debate is closed because the code is gone from the output.
6. **Repo-level `--policy refuse` gate** — the eventual "zero acceptable candidates → exit
   1" onboarding gate (see [Exit codes](#the-report-contract)) is **deferred**: the first
   cut always exits 0 (or 2 on an I/O error) and `--policy` is not applied in scan-repo
   mode. Open: implement it as the CI/onboarding gate when a caller needs it.
