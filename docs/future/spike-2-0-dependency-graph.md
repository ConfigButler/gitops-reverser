# Spike 2.0: a dependency graph for influence and editing

Status: proposed follow-up to the
[planned-output spike](commit-window-use-cases.md#first-results-2026-12-03).
This document describes a design to investigate. The graph and the additional editing capabilities
below are not implemented by this proposal. Steps 1 to 4 of
[What Spike 2.0 must demonstrate](#what-spike-20-must-demonstrate) have run as experimental code in
the package [internal/depgraph](../../internal/depgraph/graph.go), which nothing on the production
path calls yet: see [Progress](#progress), the [First results](#first-results-2026-12-04), and
[Continuing this spike](#continuing-this-spike) for where the code lives and how to pick it up.

**Where it stands (2026-12-04).** The graph explains influence across the whole layout corpus, and
every graph it builds can be [looked at](#what-the-graph-looks-like). Thirteen hand-written change
coverage cases hold it to the rules in
[How the graph decides what a change reaches](#how-the-graph-decides-what-a-change-reaches),
including the gaps a [branch review](spike/dependency-graph-review/README.md) found. A generator
then changes every fixture of the corpus in 1,739 ways, renders every root and every deployer
before and after, and finds every changed output covered
([Change coverage over the corpus](#change-coverage-over-the-corpus)). A randomized model of three
or four windows found no unsafe skip in 200 scenarios ([Model tests](#model-tests)), and the
graph of 1,808 files builds in 134 ms without renders and 1.2 s with them
([Performance](#performance)). Settling by re-rendering removes two thirds of the outputs the
graph re-checked without need ([Settling by re-rendering](#settling-by-re-rendering)). No rule lets
the graph skip work yet: that is
[step 5](#what-spike-20-must-demonstrate), which the plan's gating items no longer hold back
([Next](#next)). What the spike learned along the way, including the assumptions it had to
correct, is in [the knowledge file](spike/dependency-graph-knowledge.md).

## The proposal

Build a traversable map of how Git content, rendered objects, pending writes, and appliers relate.
Use it to find which work a change can influence, explain that influence, and identify the source
that an edit would need to change.

The first spike establishes useful independence cases by planning windows in both orders and
comparing their rendered effects with processing the writes in arrival order. Repeating that work
for every pair is expensive. A dependency graph could select the affected work before planning,
and preserve cached results whose dependencies have not changed.

The same map could support more editing cases. Knowing which source supplies a rendered value,
which other outputs consume that source, and where writes are allowed gives the planner evidence
for choosing an editable source. Each new editing operation still needs its own tested contract.

## The map

The graph connects several kinds of facts. Each edge has a meaning; traversals select the edge
types relevant to their question.

```mermaid
flowchart TD
    F["Files and source documents"] -->|resources and bases| R["Render roots and transformations"]
    P["Patches and generator inputs"] -->|inputs| R
    R -->|produces| O["Rendered objects"]
    O -->|applied by| A["Appliers"]

    W["Window intents, including no-op writes"] -->|planned using| L["Write plan"]
    F -->|existing content| L
    R -->|placement and field attribution| L
    C["Target configuration, ignore rules,<br/>directory membership"] -->|controls| L
    L -->|changes| F
```

This is a relationship map across planning and application. The loop through the write plan
describes producing a new revision. Dependency queries operate on an identified revision; they
must not follow that loop as though a planned write were already committed.

The supported vocabulary is bounded, even though repositories can combine its relationships in
many ways:

| Relationship | Meaning | Example query |
| --- | --- | --- |
| Contains | A file holds a document or entry | Which buffer must this edit update? |
| Reads | A build or plan consumes an input | What needs revalidation after this input changes? |
| Supplies | A source supplies a particular rendered value | Where could this value be edited? |
| May influence | An input can affect an output, without precise attribution | Which render must be checked? |
| Targets | A window holds intent for an object | Which pending edits must survive? |
| Writes | A candidate changes a document, entry, or file | Which other plans can it invalidate? |
| Applies | An applier consumes an output scope | Which live edits can an apply overwrite? |
| Controls discovery | Configuration or directory membership changes interpretation | Which graph region must be rebuilt? |

Store both directions of these relationships. Forward traversal finds dependents; reverse traversal
finds sources. An edge should carry its evidence and revision so an explanation can name the
resource reference, observed supplier, or conservative assumption behind it.

**Provenance is not dependency.** Two kinds of edge answer different questions. Provenance says
where an output came from: kustomize's origin annotation names the document an object was read
from, and the dye names the `images:` entry that set a tag. Dependency says what could change the
output, which includes everything the build did on the way: patches, replacements, generators,
name references. A provenance edge can narrow a dependency only when there is proof that nothing
else in the build reads the source. Without that proof, the broader dependency stays
([How the graph decides what a change reaches](#how-the-graph-decides-what-a-change-reaches)).

## What the graph looks like

The spike's output is the graph itself, and every graph it builds is drawn. The tests write two
exports per fixture of the [layout corpus](../../test/fixtures/gitops-layouts/README.md):

- a drawing, indexed in [corpus.md](../../internal/depgraph/testdata/corpus.md),
  with a [legend](../../internal/depgraph/testdata/README.md#how-to-read-a-drawing);
- a text export listing every edge with the field it was drawn from, which the tests compare.

Start with these drawings:

| Drawing | What it shows |
| --- | --- |
| [kustomize-overlays](../../internal/depgraph/testdata/2-rendered/kustomize-overlays.md) | A base read by two overlays; the overlays' transformers and their `images:` and `replicas:` supplies; a remote base marked incomplete |
| [flux-cluster-inputs](../../internal/depgraph/testdata/3-expanded/flux-cluster-inputs.md) | A Flux bootstrap chain; substitution sources outside the tree that reach one object by value and all three by existence |
| [flux-monorepo](../../internal/depgraph/testdata/1-desired-state/flux-monorepo.md) | Two clusters' folders in one tree, the largest graph (86 nodes), where the deployment context is missing |
| [argocd-applicationset-directories](../../internal/depgraph/testdata/3-expanded/argocd-applicationset-directories.md) | A directory generator: a folder controls which Applications exist |

A traversal is drawn on top in the
[change coverage cases](#how-the-graph-decides-what-a-change-reaches). This is the
smallest one: one base document changes, and both overlays that build on it render a different
object. Red is the changed node, orange what the graph reaches. The case is
[base-reaches-overlays](../../internal/depgraph/testdata/coverage/base-reaches-overlays.md).

```mermaid
flowchart LR
  classDef file fill:#f1f5f9,stroke:#64748b,color:#0f172a
  classDef doc fill:#ffffff,stroke:#64748b,color:#0f172a
  classDef build fill:#dbeafe,stroke:#2563eb,color:#0f172a
  classDef rendered fill:#dcfce7,stroke:#16a34a,color:#0f172a
  classDef changed fill:#dc2626,stroke:#7f1d1d,stroke-width:3px,color:#ffffff
  classDef reached fill:#fb923c,stroke:#9a3412,stroke-width:2px,color:#0f172a
  subgraph git["Git tree: files and the documents they hold"]
    n4["base/kustomization.yaml"]:::file
    subgraph n5["base/settings.yaml"]
      n3["ConfigMap settings"]:::doc
    end
    n6["prod/kustomization.yaml"]:::file
    n7["staging/kustomization.yaml"]:::file
  end
  subgraph builds["Builds and charts"]
    n0["kustomize build<br/>base"]:::build
    n1["kustomize build<br/>prod"]:::build
    n2["kustomize build<br/>staging"]:::build
  end
  subgraph output["Output: what gets applied"]
    subgraph o0["rendered by prod"]
      n8["ConfigMap prod/settings"]:::rendered
    end
    subgraph o1["rendered by staging"]
      n9["ConfigMap staging/settings"]:::rendered
    end
  end
  n0 -->|"reads: resources"| n1
  n0 -->|"reads: resources"| n2
  n1 -->|"produces<br/>transforms: Namespace"| o0
  n2 -->|"produces<br/>transforms: Namespace"| o1
  n3 -->|"produces"| n8
  n3 -->|"produces"| n9
  n4 -.->|"defines"| n0
  n5 -->|"reads: resources"| n0
  n6 -.->|"defines"| n1
  n7 -.->|"defines"| n2
  class n3 changed
  class n8 reached
  class n9 reached
```

Read it from left to right. The file `base/settings.yaml` is a box because it holds a document.
The box's arrow says the base build reads the whole file. The document's own arrows are
provenance: kustomize reports this document as the origin of both overlay objects. `ChangedNodes`
compared the two revisions and named the changed document. `Dependents` followed the
document's arrows to both objects. Rendering both overlays before and after confirms that exactly
those two objects changed, so the graph covers this change.

The traversal reached the outputs only through the document's provenance arrows, not through the
build. In this case the two agree. In the
[patch-change](../../internal/depgraph/testdata/coverage/patch-change.md) case they do not: the
patch is the origin of nothing, and the change reaches the object through the build.

## Sharing storage and sharing influence

Two documents in `all.yaml` share a write buffer. Editing one document need not change the other
document's deployed object. A traversal that treats containment as value influence would preserve
today's unnecessary serialization.

Two new objects under one kustomization share its `resources:` list. Their plans must coordinate
that list, but the first spike shows a case where either close order deploys the same objects.
The planner can rebuild each write against the current tree while preserving both entries.

An overlay consuming a base has a different relationship. A base image change can reach the
overlay's rendered object. If a supported override supplies the tag, attribution may establish
that this particular base tag change leaves the overlay's tag unchanged. Other base fields can
still influence the overlay. Keep the broader dependency and record any narrower proof with its
conditions; removing the whole base-to-overlay relationship would be incorrect.

The graph also retains intents that currently produce no diff. In the first spike's lost-intent
case, an overlay write asks for the existing base tag. After another window changes the base, that
intent needs an explicit overlay override. An empty candidate must retain its dependencies.

## Traversing a change

Start from changed source nodes and invalidate their dependents before making an admission or
commit decision.

1. Identify changed documents, entries, paths, and configuration. If only a file diff is available,
   begin with the containing file and refine the affected documents when parsing permits it.
   Refining must not drop the file's consumers. A build that reads the file still depends on each
   of its documents, unless the build is shown to use the document only as the origin of its own
   outputs. A patch, a replacement source, or a generator input is used for more than that.
2. Detect changes to graph structure. Added or removed files, resource references, ignore rules,
   and placement configuration can create dependencies that the old graph does not contain.
3. Traverse the affected region to find dependent plans, rendered outputs, and open windows.
4. Reuse results outside that region only when dependency coverage is complete and current.
5. Replan affected candidates. Use rendered comparisons where the graph cannot establish the
   required independence, and close conservatively when the result remains unknown.
6. Validate against the current revision before committing. A cached admission decision cannot
   authorize a write after its inputs or accepted intents have changed.

For `unproven_footprint`, the graph could narrow the candidate windows and render roots needing
the first spike's expensive comparison. Existing cheap footprint proofs remain useful. Same-object
serialization, explicit serial policy, and the final footprint check retain their own roles.

An incoming commit can use the same traversal to find potentially affected appliers and windows.
This requires a proven binding to each applier's source and path. A `GitTarget` path alone does not
establish what an applier consumes. Deciding when to close a window or hold an apply remains a
separate scheduling policy.

## Reuse the analyzer's evidence

The current analyzer already computes parts of this map:

- [ManifestStore](../../internal/manifestanalyzer/store.go) indexes files, document identities,
  kustomizations, generator inputs, and rendered inventory.
- [Resource reachability](../../internal/manifestanalyzer/render_scope.go) identifies files read
  by multiple render roots.
- [Render scope resolution](../../internal/git/render_scope.go) follows references outside a
  target's write scope.
- [Rendered attribution](../../internal/manifestanalyzer/overrides_attribution.go) records which
  supported override supplies an image component or replica count.

Expose these facts through one queryable model. Preserve the existing
[render-attribution approach](../design/support-boundary/render-attribution.md): the renderer
establishes transformation behavior. A small vocabulary of edge types does not justify a second
implementation of Kustomize semantics.

Unknown attribution produces a conservative dependency. Cycles, failed builds, unresolved source
bindings, and unsupported features remain visible as incomplete evidence. No path between two
nodes proves independence only when the relevant graph region is complete.

## Editing additional sources

The graph could make an otherwise refused edit possible by establishing its writable source and
every relevant consumer. Dependency tracking answers who might be affected. A supported edit rule
must also answer how to express the requested change in that source.

| Editing case | Evidence the graph contributes | Additional requirement |
| --- | --- | --- |
| Separate documents in one file | Document identity and shared buffer | Preserve both documents during replanning |
| A value supplied by an override | Supplier and downstream consumers | A supported edit-through operation and render verification |
| A generated object's source input | Generator binding and input consumers | An unambiguous inverse operation for the supported generator |
| A free-standing values file | Repository, revision, path, and release consumers | An explicit Git authoring surface and authorization |
| A base shared across environments | Every dependent render root | An environment-local edit route, or a separately designed shared-edit policy |

For example, a values file could become editable when a binding proves its exact Git location and
consumer. The user edits the source content through an explicit authoring surface, and the normal
GitOps reconciler applies the resulting commit. This extends the
[values-content architecture](../design/support-boundary/values-content-architecture.md), including
its proposed `ContentArtifact` and `InputBinding` concepts. A matching filename alone is insufficient
proof of the deployed source.

The graph does not make arbitrary transformations reversible. A chart-rendered `Deployment` can
combine defaults, templates, and several values sources. Its changed field does not identify a
unique values-file edit. Such an edit remains refused unless a separate supported operation can
establish the mapping. Direct authoring of a proven values input avoids that ambiguity.

Before enabling an additional edit, require a proven writable location, a defined operation,
complete consumer coverage, and validation appropriate to that operation. Preserve the target's
write boundary and existing shared-source restrictions. Where a local overlay can express the
intent, verify its rendered effect and check that other consumers remain unchanged. Graph
reachability alone does not grant permission to modify a shared base.

## Revisions and invalidation

Graph facts and cached plans belong to explicit inputs. Identify repository and tree revision,
target UID and generation, resolved planning configuration, and the window's ordered intents.
Changes in namespace resolution, resource mapping, or other configuration used by the planner must
also invalidate dependent facts.

Represent absence and membership where they affect decisions. Adding `.gittargetignore` or a new
`kustomization.yaml` can change interpretation without touching any previously read YAML file.
The initial implementation can invalidate a whole relevant scope for these changes; narrower
invalidation requires evidence of its own.

Object keys include API group and deployment context so distinct objects cannot overwrite each
other in the comparison. Duplicate or unresolved identities make the affected proof unavailable.
Keep structural file and document identities separate from rendered identities that transforms
can rename or move between namespaces.

## What Spike 2.0 must demonstrate

The first deliverable is a graph that explains influence and never omits an affected output in the
tested support boundary. Additional edit routes follow once that foundation is established.

1. Extract the existing relationships and provide forward and reverse queries with explanations.
   Include a diagnostic graph export so a failed decision can be inspected.
2. Run graph-selected checks alongside the full planned-output reference. Compare results before
   letting graph traversal skip work. Fix the reference comparison's identity and invalidation
   gaps before treating it as the correctness oracle. Beside the window reference, check change
   coverage directly: mutate one input, render every relevant root before and after, and require
   every output that changed to be reached by the graph or covered by incomplete evidence. This
   check needs no windows, so it also catches an error shared by the graph and the reference.
3. Extend the model tests with interleaved writes, three or more windows, no-op intents,
   delete/recreate, configuration changes, and graph-structure changes. Check rendered results
   and attribution against processing accepted writes in arrival order.
4. Measure graph construction, incremental updates, traversal, retained memory, and full admission
   latency. Include shared bases and increasing window counts. A graph may reduce which roots
   need rendering without reducing the cost of rendering one affected root.
5. Enable selective revalidation for proven G1 and G2 cases, with bounded computation and the
   existing conservative fallback. Measure avoided renders and avoided early closes.
6. Select one additional editing case and prove its source binding, operation, consumer coverage,
   and write-boundary behavior. Keep the graph's existence separate from support for that edit.

Success means a change can be traced to the work it affects, unaffected work stays reusable, and
every supported edit has an explainable source and a checked effect. The first spike remains the
reference for window independence while this spike determines how much of that checking can be
avoided safely.

### Progress

| Step | State (2026-12-04) | Where |
| --- | --- | --- |
| 1. Relationships, queries, explanations, export | Done for the layout corpus, with a drawing per fixture | [What the graph looks like](#what-the-graph-looks-like) |
| 2. Graph-selected checks beside the reference | Ran on the first spike's pairs, a 30-pair sweep and eleven incoming commits; the reference now replans every incoming commit | [Step 2](#step-2-graph-selected-checks-beside-the-reference) |
| 2. Change coverage | Thirteen hand-written cases, five checking precision, and 1,739 generated over the corpus, deployer renders included; all covered | [How the graph decides what a change reaches](#how-the-graph-decides-what-a-change-reaches), [Change coverage over the corpus](#change-coverage-over-the-corpus) |
| 3. Model tests | 200 random scenarios of three or four windows: no unsafe skip, and every set the graph skips pairwise composes | [Model tests](#model-tests) |
| 4. Measurements | Build, retained memory, update and traversal, structure only and rendered, up to 1,808 files | [Performance](#performance) |
| 5. Selective revalidation | Not started; G1 and G2 are the proven candidates | [A repository graph kept in memory](#a-repository-graph-kept-in-memory) |
| 6. One additional editing case | Not started | [Editing additional sources](#editing-additional-sources) |

## First results (2026-12-04)

A graph builder now runs over every fixture in
[gitops-layouts](../../test/fixtures/gitops-layouts/README.md). It is the package
[internal/depgraph](../../internal/depgraph/graph.go), nothing on the production path calls it,
and a drawing and a text export per fixture under
[testdata/](../../internal/depgraph/testdata/README.md) are the diagnostic graph export of step 1.
It reaches the analyzer only through `manifestanalyzer.TreeRenderer`, so the renderer, not the
graph, decides what kustomize does. Deleting the package and that seam removes the spike.

### What the builder does

It reuses the analyzer instead of modeling Kustomize. Each render root is built with the
analyzer's renderer. The `config.kubernetes.io/origin` and transformations annotations give
`produces` and `may-influence` edges, and the dye attribution gives `supplies` edges for
`images:` and `replicas:` entries. Flux and Argo CD objects are read with unstructured lookups:
Kustomization, HelmRelease, the source kinds, image automation, ResourceSet, Application and
ApplicationSet. Every reference the tree does not hold becomes a `cluster:` or `external:` node,
and every edge records the field it was drawn from.

Two node kinds were needed beyond the table above. `expanded:` stands for output a controller
materialises with no file: a chart release, the Applications a generator creates, a
ResourceSet's objects. `cluster:` and `external:` stand for inputs no commit controls. The edge
vocabulary needed one addition, `produces`, from a source or build to what it renders.

All 21 fixtures build in at most 24 ms each, including both kustomize builds per root (plain and
dyed). The largest graph, `flux-monorepo`, has 86 nodes and 166 edges.

The findings below each name a fixture; its drawing in
[corpus.md](../../internal/depgraph/testdata/corpus.md) shows the
relationships the finding describes.

### Findings

**Containment is not influence, and the graph shows it.** The shared sources each export lists
are the files whose content more than one build renders or more than one deployer consumes. They
are the bases under overlays, a chart and common values file read by two Applications, and an
`ImagePolicy` whose marker rewrites a file another build renders. Sibling documents in one file
never appear there.

**The deployment context is the missing key.** In `flux-monorepo`, `clusters/staging` and
`clusters/production` declare objects with the same kind, namespace and name. Resolving
`sourceRef: flux-system` by name bound the staging Kustomizations to production's
GitRepository. The spike now resolves a reference to the candidate nearest in the tree, which is
a heuristic. Cluster nodes still carry no context: `cluster:Secret/flux-system/flux-system` merges
two clusters' Secrets, and `cluster:Kubernetes version` is one node for every destination. A
correct graph keys deployed objects and cluster inputs by the cluster they live on. The bootstrap
chain can derive that context: the top-level Kustomization that applies a deployer names its
cluster, and an Argo CD destination names one directly.

**Bindings must come from outside the tree.** The spike binds a deployer to the tree when its
source URL is one the caller names. In `flux-image-automation` the GitRepository is not
committed, so nothing binds. The path from `ImagePolicy` to the deployment file it rewrites
exists, but no deployer is known to consume that file. The operator's own claim objects
(`FluxClaim`, `ArgoCDClaim`) are the binding a production graph would use instead of URLs.

**A cluster input has two kinds of influence.** A `substituteFrom` source `reads` into its
Kustomization, because a missing, non-optional source fails the whole apply. It `supplies` only
the objects carrying a token it can fill. An inline `postBuild.substitute` variable overrides
every `substituteFrom` source (kustomize-controller's `pkg/kustomize/kustomize_varsub.go`). So in
`flux-helmrelease` neither out-of-band source can change any object, because the only token,
`${cluster_domain}`, is set inline. The non-optional `cluster-vars` can still stop the apply. In
`flux-cluster-inputs` the Secret's values reach only the Deployment, while its existence reaches
all three objects.

**Expanded output is opaque.** A HelmRelease, a chart-backed Application, a ResourceSet and a
generated Application each end in one `expanded:` node. Attributing a field inside them would need
a Helm render, which the analyzer does not perform. That matches the editing table above: the
graph can name every input of a chart release, but not which input supplies a given field.

**Name collisions need content checks.** The hostile fixture saves a Flux Kustomization custom
resource as `kustomization.yaml`. The analyzer's parse treats it as a build file and the build
fails. The spike reads its `apiVersion` and treats it as a document.

### Inputs outside the tree

The deployed result depends on these inputs, and no commit to the tree controls them. The last
column names the fixture that exercises each class.

| Class | Examples | Enters through | Fixture |
| --- | --- | --- | --- |
| Cluster objects a deployer reads | Substitution ConfigMap or Secret, `valuesFrom`, SOPS key, source credentials | Flux `postBuild.substituteFrom`, `valuesFrom`, `decryption`, `secretRef` | flux-helmrelease, flux-cluster-inputs, sops-encrypted |
| Objects created with the cluster | Provisioner's `cluster-info`, Cluster API kubeconfig | The same fields; `kubeConfig.secretRef` also changes the deployment context | flux-cluster-inputs |
| Secrets declared in Git, filled outside | ExternalSecret, SealedSecret | The declared Secret name; data from a store or a controller key | flux-cluster-inputs |
| Registered clusters | Argo CD cluster Secrets, their labels and annotations | `destination.name`, clusters generator template values | argocd-cluster-inputs (not committed), argocd-multicluster-matrix (committed) |
| Live state at render time | Helm `lookup`, `.Capabilities.APIVersions`, `.Capabilities.KubeVersion`, `$KUBE_VERSION` | The chart render against the target or destination cluster | flux-cluster-inputs, argocd-cluster-inputs |
| Deployer environment | `$ARGOCD_APP_NAME`, `targetNamespace`, destination namespace | Values the deployer sets on its own output | argocd-cluster-inputs, flux-helmrelease |
| Repositories and registries | Chart repositories, version ranges, OCI semver, remote bases, image tags | Source objects and generators | argocd-external-helm, helm-chart, kustomize-overlays, flux-image-automation |
| Input sets from an API | Pull request generator, `ResourceSetInputProvider` | Generators that enumerate at reconcile time | flux-resourceset-pull-requests |

[flux-cluster-inputs](../../test/fixtures/gitops-layouts/3-expanded/flux-cluster-inputs/README.md)
and [argocd-cluster-inputs](../../test/fixtures/gitops-layouts/3-expanded/argocd-cluster-inputs/README.md)
are new with this round. The corpus had no case for objects created with the cluster, Secrets
filled from a store, uncommitted cluster registrations, render-time cluster state, or the Argo CD
build environment.

Three influences stay outside a render graph on purpose. Mutating admission and defaulting change
the live object after the apply; the render-versus-live comparison covers them. Runtime
references, such as `envFrom` naming a ConfigMap no commit holds, change behavior but not what is
applied. Argo CD `ignoreDifferences` and Flux's `kustomize.toolkit.fluxcd.io/ssa: IfNotPresent`
decide whether a Git change reaches the live object at all. That is a condition on the `applies`
edge, which the spike does not model.

One observation for the writer, recorded rather than acted on: the baseline accepts
`flux-cluster-inputs/apps/frontend` as a kustomize folder although its Deployment carries
`${region}`. A live Deployment shows the substituted region. Only the render-versus-live fence
keeps that value from being written back over the token, and no test covers that case yet.

### Step 2: graph-selected checks beside the reference

[depgraph_selection_spike_test.go](../../internal/git/depgraph_selection_spike_test.go) runs a
graph check beside the planned-output reference of
[the first spike](commit-window-use-cases.md#first-results-2026-12-03), on the same pairs and
incoming commits, and on a sweep that pairs six writes of a mixed tree with each other, with and
without a pinned overlay tag. The graph is built over the base tree, and each window's plan alone
is the input a window keeps anyway.

A window **touches** the documents its plan changes (a whole file only when no document changed,
as for a build file or a new file), the objects its events name as its `GitTarget` deploys them,
and the identities of those events. The identities stay touched when the plan alone changes
nothing, so the #505 window that asks for the base's current tag keeps its dependency. A window
**reaches** what it touches plus every node a change to its changed nodes can affect, in the graph
of the base tree and in the graph of the tree its plan leaves (`Reach`, rule 6 below). The replan
is needed when either window reaches what the other touches; otherwise the graph skips it. `ChangedNodes` in [graph.go](../../internal/depgraph/graph.go)
compares two revisions document by document, which is step 1 of [Traversing a change](#traversing-a-change).

| | Pairs | Graph skips | Graph checks, reference dependent | Graph checks, reference independent |
| --- | --- | --- | --- | --- |
| The first spike's six pairs | 6 | 4 | 1 | 1 |
| Sweep, overlay unpinned | 15 | 10 | 3 | 2 |
| Sweep, overlay pins the tag | 15 | 12 | 1 | 2 |
| **Total** | **36** | **26** | **5** | **5** |

The graph never skipped a pair the reference calls dependent, and it skipped 26 of 36 replans,
with the traversal that settles by re-rendering
([Settling by re-rendering](#settling-by-re-rendering)); without it, 23. The plain-file pair, the
two files under one kustomization (G2), the two documents of one file (G1) and the base under an
overlay that pins the tag are skipped. A read set keeps G1 and G2 serial, because the scan reads
the whole render scope. Of the five original incoming commits, the graph skips the commit to
another file of the window's kustomize folder, which the read set sends to a replan, and the base
commit under the pinned overlay, and checks the three that touch what the window deploys.

The graph's own time was 249 ms for all 36 pairs, against 1.6 s for the reference. It builds three
graphs per pair: the base tree's and the tree each window's plan leaves; before the second
revision joined the traversal it was 76 ms. A graph build renders each root twice (plain and
dyed), so it is about the cost of one candidate. The graph's timer starts after both windows'
candidates are planned, assuming the plans are cached. The reference's time includes that
planning. The ratio is therefore not an end-to-end speedup.

"Never skipped a dependent pair" holds against the reference on these pairs, which edit no patch,
no replacement source and no colliding name. It does not prove the graph complete; the change
coverage cases under
[How the graph decides what a change reaches](#how-the-graph-decides-what-a-change-reaches) are
the second, independent check.

Before settling, the graph checked eight pairs the reference did not need, in two groups:

- **A shadowed field.** A base image change reached the overlay's Deployment, although the overlay
  pins the tag. Settling removes all three: the overlay re-renders unchanged, and the walk stops
  there. The base-to-overlay edge stays, as
  [Sharing storage and sharing influence](#sharing-storage-and-sharing-influence) asks; the
  re-render is the narrower proof recorded beside it.
- **Two windows of one folder, one of them a create.** These five remain. A create appends to
  `resources:` and adds a file. Settling shows the append changes no existing object, but both
  windows of the two-creates pair write the same `kustomization.yaml`, and a new file in a
  `GitTarget`'s folder reaches the target, which every window of that target touches. Skipping
  them needs a rule that two appends to one list merge, and that a new plain file changes how the
  target reads only its own object.

The step also fixed two identity gaps in the reference itself.
[RenderedView](../../internal/manifestanalyzer/rendered_view.go) keyed objects by kind without the
API group, so a Flux `Kustomization` and another group's `Kustomization` of the same name
overwrote each other. It also let one object deployed from two files or two roots overwrite itself
silently. Keys now carry the group, a duplicate identity makes the view an error, and a document
without a kind is no longer an object.

Three more gaps in the reference are closed since:

- **It compared only the named `GitTarget`s.** A third render root reading a changed file went
  unseen. The harness's view now also holds the whole tree's view, every render root of it
  (`TestPlannedOutputSpike_ViewHoldsUnnamedRoots`).
- **It deployed files that no build lists.** The view counted a YAML file no render root reads
  as deployed on its own, also inside a kustomize directory that does not list it, and so it
  counted every patch file as an object. Flux and Argo CD build such a directory and apply only
  what it lists. Such a file is no longer deployed. This settles the open question of a commit
  adding a `kustomization.yaml` that leaves out the file a window edits: the window's edit then
  deploys nothing, so the commit influences the window
  (`TestPlannedOutputSpike_IncomingKustomizationLeavesOutTheFile`).
- **It lost the last document of a file holding an empty one.** `manifestedit.DocumentCount`
  skips empty documents while `DocumentBody` indexes them, and a loop bounded by the count
  stopped short. The graph's own parse had the same loop.

### How the graph decides what a change reaches

The graph follows a change from the nodes `ChangedNodes` names to everything their edges reach. The
edges below decide what that includes; rules 1 to 5 are in
[routing.go](../../internal/depgraph/routing.go) and [sources.go](../../internal/depgraph/sources.go),
rule 6 is `Reach` in [graph.go](../../internal/depgraph/graph.go), and rule 7 is in
[deployers.go](../../internal/depgraph/deployers.go).
How they came about, including the branch review's findings and the assumptions they replaced, is
in [the spike's knowledge file](spike/dependency-graph-knowledge.md).

1. *Provenance.* A document reaches the objects kustomize names it the origin of. When the origin
   file holds one document of the object's kind and API group, that is the origin. When it holds
   several, the build is rendered again with each candidate annotated with its own node ID, and the
   annotation on each output names its document (`origin (traced)`). When that cannot settle it,
   every candidate is linked (`origin (ambiguous: every candidate)`).
2. *A file read for its content.* When a build reads a file as anything other than a resource (a
   patch, a replacement source file, a generator input, a CRD schema), every document in it reaches
   that build, and so every output of the build.
3. *Pass-through, or the whole build.* A document read as a resource keeps only its provenance
   while every build on its way to a root changes each object from that object alone. The known
   per-object fields are listed in `perObjectFields` (`namespace`, `namePrefix`, `labels`,
   `images`, `replicas`, `patches`, generators and the rest). Any other field, including one the
   list does not know, makes the build cross-object: `replacements`, `vars`, plugins, or a
   component carrying one of them. So does an output kustomize reports without an origin. The
   document then reaches the first cross-object build above it.
4. *Structure changes.* When a file appears or goes away, `ChangedNodes` names the file and every
   directory above it. When a file's set of document identities changes (a document added,
   removed or renamed), it names the file as well. Directories are read by a GitTarget the caller
   names (`Options.Targets`), by a Flux path without a kustomization, and by Argo CD directory
   sources and ApplicationSet generators. A GitTarget is also reached by its root
   `.gittargetignore`, and not by a value change of a document in its folder, so two windows of
   one folder stay apart. A build that another kustomization includes is not a root; the
   including file's directory reaches it, so removing that file, which makes the build a root of
   its own, reaches it.
5. *Gaps.* Missing evidence is a gap anchored at the node where it runs out: a failed build, an
   unresolved binding, an input set the tree cannot enumerate, a file no build, deployer or
   GitTarget reads. `GapsReached` tells a caller that its change has no complete answer, and the
   caller checks in full.
6. *Both revisions.* A structure change can create a dependency only the later tree holds: a
   renamed deployer applies its objects under a name the earlier graph does not know, and a new
   kustomization takes over a build that was a root. `Reach` walks the graph before the change
   and the graph after it as one, so a node either revision reaches continues through the edges
   of both. Building the second graph is the cost of rule 6.
7. *A deployer's definition is not its content.* A deployer is reached by what it applies, and its
   own transforms (a Flux `targetNamespace`, inline `postBuild` variables, `patches`) start at the
   document that declares it and at that document as a build renders it, never at the deployer
   node. Otherwise a change to one object it applies reached every other one through the
   deployer. A change that reaches the declaration, or an input the deployer reads (its source, a
   substitution object whose absence fails the apply), can change everything `AppliedBy` lists.

[coverage_test.go](../../internal/depgraph/coverage_test.go) holds the graph to these rules. Each
case changes a tree, renders every root before and after, and requires every output that changed
to be reached: directly, through its build, or by reaching a gap. Coverage alone would pass a
graph that reaches everything, so five cases also name outputs that must stay unreached. Each
case writes a drawing with the traversal marked; the
[case index](../../internal/depgraph/testdata/coverage/README.md) links all thirteen.

| Case | What changes | What reaches it |
| --- | --- | --- |
| [base-reaches-overlays](../../internal/depgraph/testdata/coverage/base-reaches-overlays.md) | A base document | Rule 1 |
| [sibling-document](../../internal/depgraph/testdata/coverage/sibling-document.md) | One of two documents in a file; the other's output stays unreached | Rule 1 |
| [per-object-transformers](../../internal/depgraph/testdata/coverage/per-object-transformers.md) | One resource of a build with `namespace`, `namePrefix`, `labels` and a patch of another object; the other stays unreached | Rule 1 |
| [merging-generator](../../internal/depgraph/testdata/coverage/merging-generator.md) | A resource a `configMapGenerator` merges into; the Deployment referring to it stays unreached | Rule 1 |
| [namespace-collision](../../internal/depgraph/testdata/coverage/namespace-collision.md) | `beta/settings` beside `alpha/settings`; alpha stays unreached | Rule 1, traced |
| [prefix-collision](../../internal/depgraph/testdata/coverage/prefix-collision.md) | `web`, rendered as `prod-web` beside a document named `prod-web` | Rule 1, traced |
| [patch-change](../../internal/depgraph/testdata/coverage/patch-change.md) | A patch's value | Rule 2 |
| [replacement-source](../../internal/depgraph/testdata/coverage/replacement-source.md) | A `replacements` source | Rule 3 |
| [replacement-in-overlay](../../internal/depgraph/testdata/coverage/replacement-in-overlay.md) | A base document an overlay's `replacements` copy | Rule 3 |
| [component-replacement](../../internal/depgraph/testdata/coverage/component-replacement.md) | A source whose `replacements` live in an included component | Rule 3 |
| [origin-stripped](../../internal/depgraph/testdata/coverage/origin-stripped.md) | A document whose annotations, and with them its origin, a patch removes | Rule 3 |
| [document-added](../../internal/depgraph/testdata/coverage/document-added.md) | A third document appended to a file | Rule 4 |
| [rename-under-prefix](../../internal/depgraph/testdata/coverage/rename-under-prefix.md) | A renamed ConfigMap that a Deployment refers to under a `namePrefix` | Rule 4 |

The selection test applies rules 4 and 5 to incoming commits. The reference replans every
incoming commit, so it does not share the graph's view of what was read:

| Incoming commit | Reference | Read set saw it | Graph |
| --- | --- | --- | --- |
| A `.gittargetignore` hiding the window's file | Influenced: the write is refused | No | Checks: reaches the target |
| A `.gittargetignore` in another GitTarget's folder | Not influenced | No | Skips |
| A `kustomization.yaml` added to the window's plain folder | Influenced | No | Checks: reaches the target |
| A new file in another GitTarget's folder | Not influenced | No | Skips |
| A file removed from the window's kustomize folder | Not influenced | Yes | Checks: the build changed |
| A `kustomization.yaml` that leaves out the window's file | Influenced: the edit deploys nothing | No | Checks: reaches the target |
| A change to a file no GitTarget or build reads | Not influenced | No | Checks: a gap |

Rules 1 to 7 leave step 2's pair results as they were: 23 of 36 pairs skipped. Settling raises it to
26, all independent by the reference.

### Change coverage over the corpus

The hand-written cases each change one tree in one way.
[corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go) changes every fixture
of the corpus in every way [the generator](../../internal/depgraph/mutations_test.go) knows, one
change at a time: two values, an annotation, a label and the name of every document; every
document removed and one appended; every file deleted, renamed, and a new one added in each
directory; every kustomization's last resource dropped, an annotation and a namespace added; a line
appended to every generator input; and, for every deployer, a Flux `targetNamespace`, every
substitution variable the tree uses set inline, an Argo CD destination namespace and directory
recursion.

The oracle renders every kustomize root before and after, and models what each deployer applies
([deployer_oracle_test.go](../../internal/depgraph/deployer_oracle_test.go)): a Flux path with or
without a kustomization, `targetNamespace` and inline substitution, an Argo CD directory source with
`recurse`, `include` and `exclude`, a destination namespace, and the Applications of a directory
generator. It is written apart from the graph, from the controllers' documented behavior, so a
mistake in the graph is not repeated by the check. It renders no Helm chart and no Flux `patches`
or `images`, and substitutes no value from a cluster object: what a commit cannot change through
those, it cannot miss.

The first run found three misses, each now a rule: a renamed or moved deployer (rule 6), a build
that becomes a root when the kustomization including it is deleted (rule 4), and the
deployer-as-content conflation (rule 7, found as precision, not as a miss). With them, all 1,739
mutations are covered. The [summary](../../internal/depgraph/testdata/coverage/corpus.md) and one
export per fixture list the result of every mutation:

| | Mutations | Share |
| --- | --- | --- |
| Changed an output | 965 | 55% |
| Exact: re-checks only outputs that changed | 337 | 19% |
| Widened: re-checks some unchanged outputs too | 486 | 28% |
| Fallback: reaches a gap the tree already had | 358 | 21% |
| Breaks: opens a gap itself, such as a build that no longer builds | 287 | 17% |
| Neither changes nor re-checks anything | 271 | 16% |
| Missed | 0 | |

Summed over all mutations, 3,603 of the 6,554 outputs re-checked did not change. Four causes
account for the widening of value changes; structure changes widen to the whole build by rule:

- **A deployer's definition is one node.** An annotation on a Flux `Kustomization` or its
  `GitRepository` re-checks everything it applies. Only a field-level change set can tell an
  annotation from a `path`.
- **A patch is read whole** (rule 2). A patch's value change re-checks every output of its build.
- **A shadowed field.** A base value an overlay overrides reaches the overlay's object.
- **A cluster input's existence.** An `ExternalSecret` materialises a Secret a deployer reads, and
  that deployer's whole apply depends on the Secret existing.

Every re-checked output that did not change is one a re-render would settle: render the reached
builds of the later tree, compare object by object, and stop where they agree. That is
[Settling by re-rendering](#settling-by-re-rendering), below.

Nine fixtures give the oracle no output that changes. Seven end in Helm releases or ResourceSets,
which it does not render. `repo-per-environment` holds no deployer, so every file is a gap.
`mixed-and-hostile` binds its one Flux `Kustomization` to a repository the tree does not name.
Coverage there holds only for what the graph itself draws.

### Settling by re-rendering

`Settle` in [graph.go](../../internal/depgraph/graph.go) is `Reach` with an early cutoff, as a build
system stops at an artifact that rebuilt to the same bytes. The graph of each revision keeps a
digest of every document and every rendered object. The walk follows the edges of both revisions
from the changed nodes, and stops at a node that both revisions hold with the same digest: the
change reached it, the build re-rendered it, and it came out the same, so nothing downstream of it
can change through it. A changed node never settles, and a build that fails in either revision
renders nothing to compare and reports its gap.

The cutoff costs nothing beyond the two graphs `Reach` already needs, because each graph renders
every root. An incremental graph would pay it as the render of the roots the change reaches, which
the measurements put at about 3 ms per root.

Coverage holds it to a stricter rule than `Reach`. A reached build no longer covers its outputs
wholesale, since each was compared; an output is covered only when its own node is reached and not
settled. A node that settles while its output changed is a miss, so the corpus run is also the
soundness check of the cutoff:

| Traversal | Exact | Widened | Fallback | Breaks | Missed | Unchanged outputs re-checked |
| --- | --- | --- | --- | --- | --- | --- |
| `Reach` | 337 | 486 | 358 | 287 | 0 | 3,603 of 6,554 |
| `Settle` | 560 | 248 | 350 | 288 | 0 | 1,227 of 4,178 |
| `Reach`, structure only | 240 | 594 | 353 | 281 | 0 | 4,108 of 7,059 |

Settling removes two thirds of the unneeded re-checks, and no miss. What is left is mostly a
deployer's definition: an annotation or a label on a Flux `Kustomization` or its `GitRepository`
still re-checks everything the deployer applies, because the graph renders kustomize builds and not
what a deployer does with them. Settling there needs a render of the deployer itself, with Flux's
own build and substitution code (`fluxcd/pkg/kustomize`) rather than a model of it. Structure
changes (a rename, a removal) widen by nature: they change the identity of what is rendered.

In step 2, settling removes the three shadowed-field checks (26 of 36 pairs skipped, from 23). In
the model's 200 scenarios it skips 533 pairs and 435 incoming checks, from 531 and 429, and every
skip is still safe.

### Model tests

[depgraph_model_spike_test.go](../../internal/git/depgraph_model_spike_test.go) is step 3. Each
scenario starts from one mixed tree with five `GitTarget`s: a base and its overlay, pinned or not,
a kustomize folder, and two plain folders, one with a file of two documents. It draws three or four
windows, each holding one or two writes for one target, from an alphabet of value changes, no-op
intents, deletes, recreates and creates that append to a kustomization. The writes arrive
interleaved in a random order. Three properties are checked against committing every write in
arrival order:

- **Pairs.** The graph never skips a pair the reference calls dependent.
- **Three or more windows.** For every set whose pairs the graph all skips, every close order
  commits each window's change as it would alone, and deploys what the arrival order deploys. The
  graph decides pairs only, so this is where its answer could fail to compose.
- **Incoming commits.** One of eight commits per scenario (value changes, a removal, and the
  discovery files a read set cannot see) is checked against every window.

Sixteen scenarios run with `go test`; `DEPGRAPH_MODEL_SCENARIOS` raises the count. With 200, and
the selection settling by re-rendering:

| | Checked | Graph skips | Graph checks, reference dependent | Graph checks, reference independent |
| --- | --- | --- | --- | --- |
| Pairs | 855 | 533 | 113 | 209 |
| Incoming commit and window | 685 | 435 | | |
| Sets of three or more skipped whole | 146, all composed | | | |

No skip was unsafe. The model found two errors in the reference, not in the graph. The reference
planned a window's writes as they arrived, while the branch worker keeps the last write per object:
`planBatch` given a delete and a recreate of one object drops the recreate, which the live path
never asks of it. And it keyed a plain document by its file, so the recreated object, written to
another file of the same folder, counted as a different deployment. Both are in
[the knowledge file](spike/dependency-graph-knowledge.md). Not yet in the model: changes to a
`GitTarget`'s own configuration, such as its namespace policy, and windows on more than one
branch.

### Performance

The review measured `BuildDepGraph` over 1,000 synthetic `ConfigMap`s split across 1, 10 and 100
render roots, with no bases, patches or overrides
([recorded results](spike/dependency-graph-review/results.md)):

| Render roots | Full graph build | Allocated per build |
| --- | --- | --- |
| 1 | 221 ms | 85 MB |
| 10 | 110 ms | 97 MB |
| 100 | 369 ms | 303 MB |

These are three iterations on a machine running other tests, and allocation is cumulative, not
retained memory.

[measure_test.go](../../internal/depgraph/measure_test.go) measures a repository shaped like
`flux-monorepo`, scaled up: every app has a base of a Deployment and five ConfigMaps read by a
staging and a production overlay (production pins the tag), and each of two cluster folders holds a
Flux `Kustomization` per app with a `targetNamespace` and an inline variable. "Structure only" is
`Options.StructureOnly`: files, documents, kustomization references and deployers, no render. An
update replays one value change in one base: `ChangedNodes`, the graph of the tree after it, and
`Reach` over both. `DEPGRAPH_MEASURE=1 go test ./internal/depgraph -run TestMeasureGraph -v`
prints the table; it was taken on an idle 16-core devcontainer.

| Apps | Files | Mode | Nodes | Edges | Build | Retained heap | Changed nodes | Graph after | Reach |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 98 | structure only | 238 | 376 | 6 ms | 0.2 MB | 72 µs | 5 ms | 3 µs |
| 10 | 98 | rendered | 382 | 1,256 | 67 ms | 0.5 MB | 84 µs | 67 ms | 3 µs |
| 50 | 458 | structure only | 1,118 | 1,776 | 29 ms | 0.6 MB | 259 µs | 29 ms | 3 µs |
| 50 | 458 | rendered | 1,822 | 6,136 | 324 ms | 2.0 MB | 163 µs | 281 ms | 4 µs |
| 200 | 1,808 | structure only | 4,418 | 7,026 | 134 ms | 3.0 MB | 341 µs | 121 ms | 4 µs |
| 200 | 1,808 | rendered | 7,222 | 24,436 | 1.22 s | 7.7 MB | 307 µs | 1.18 s | 5 µs |

What it says:

- **Renders are the cost, and they are per root.** A rendered build is about 3 ms per render root
  (two kustomize builds each, plain and dyed), ten times the structure-only build. Naming what
  changed and walking both graphs take microseconds to a third of a millisecond. An update that
  rebuilds the whole graph after a commit costs a full build; one that renders only the roots the
  commit reaches costs those roots, which is what an incremental update must deliver.
- **Retained memory is small.** 7.7 MB for 1,808 files rendered, 3.0 MB structure only.
- **The structure-only graph is safe, and only somewhat less precise.** Over the corpus it misses
  nothing; it re-checks 4,108 unchanged outputs against 3,603 for the rendered graph, and 240
  mutations are exact against 337. A structure-only graph per branch, rendering on demand, is a
  realistic first production step.
- **The traced origin costs about 45%.** With each app's ConfigMaps in one file, every overlay
  renders a third time to settle origins: 438 ms against 301 ms for 50 apps.

The first run of this table grew faster than the tree: 8.8 s for 200 apps. Three costs in the
render seam were per root rather than per tree: every render parsed every kustomization of the
tree again, wrote the whole tree into a new in-memory filesystem, and the dyed render reparsed every
dyed kustomization. `TreeRenderer` now parses once and keeps the plain and the dyed tree in one
filesystem each, swapping only the root's kustomization in for a build. Splitting a file into its
documents one index at a time was quadratic too; `manifestedit.DocumentBodies` splits once. The
writer's own render path is unchanged: it renders a `GitTarget`'s roots the same way, and whether it
has the same cost in a folder with many roots is a separate question.

## A repository graph kept in memory

What adopting the graph would change in the operator, which production code it would replace, and
a route in, are in [The dependency graph in production](dependency-graph-in-production.md).

Steps 1 and 2 build the graph per test, over one tree. The question that follows is whether the
operator should keep a graph of the whole repository in memory, beside the per-`GitTarget`
`ManifestStore` it builds today, so it can detect more than the window question asks.

### Why it fits

Every fact in the graph is a function of a tree at one commit and the resolved configuration of
the `GitTarget`s on the branch. The graph is therefore a cache derived from Git, and Git stays the
only source of truth: it needs no persistence, and after a restart the branch worker rebuilds it from
its checkout. That keeps the decision that restart recovery stays in memory
([commit-window-use-cases.md](commit-window-use-cases.md), A1). The worker already checks out the
whole branch, so the graph reads nothing the worker does not already hold.

### What a repository graph detects that a per-target scan cannot

1. **Which windows an incoming commit concerns (G6).** A pushed commit can touch any path. Only a
   graph over the whole repository can say which open windows and which appliers it reaches. Step 2
   showed the graph skipping a replan the read set cannot skip: a commit to another file of the
   window's kustomize folder.
2. **Transforms declared outside the target.** The deployers usually live outside the
   `GitTarget`'s folder, in `clusters/<name>/`. Their `postBuild` substitution,
   `targetNamespace`, patches and decryption change what the folder deploys. A per-target scan
   never sees them. With the graph, the writer can know that a folder is substituted before it
   writes a live value, such as the substituted `${region}` of `flux-cluster-inputs`, back over the
   token. See the observation under [Inputs outside the tree](#inputs-outside-the-tree).
3. **Which applier consumes which folder.** The operator does not read an applier's path today,
   and nothing checks that it matches a `GitTarget`'s folders (G6 in the first spike). The graph's
   `applies` and `controls-discovery` edges bind each applier to the folders it reads, and its
   `cluster:` sources name what the applier depends on outside Git.
4. **Explanations.** A close reason or a status message can name the chain that connects two
   windows (the `Explain` query), instead of `unproven_footprint` alone.
5. **Planning cost.** A render memoized per root, keyed by the hash of the files the root reads,
   is not repeated for a root a commit does not reach. The first spike measured 34 ms per candidate
   in a 100-resource kustomize folder and 830 ms at 1000; most of that is renders.

### What to watch, and which use each one guards

| Watch | Why | Guards |
| --- | --- | --- |
| **Cost.** Rendering every root of a large repository is the expensive part. | Build the structure eagerly: files, documents, kustomization references and deployer references need no render. Render a root only when a question needs it, memoized by its input hash, so a commit invalidates only the region it reaches. Measured under [Performance](#performance): about 3 ms per root rendered, and 134 ms for 1,808 files without renders. | 1, 2, 5 |
| **Tenancy.** `GitTarget`s of different teams share a branch. | The graph may read across them, but a status message or an explanation must name only what its reader may see. The analyzer already separates read scope from the write jail; the graph keeps that split. | 3, 4 |
| **Trust.** An incomplete region must not skip work, and a region the graph believes complete can still be wrong. | A failed build, an unresolved binding, a cluster input, an unenumerable generator or a file no build, deployer or GitTarget reads is a gap, and a change that reaches one falls back to today's conservative path. Two properties keep running beside every use that skips work: never skip a pair the reference calls dependent, and every output a mutation changes is reached (change coverage). | 1, 5 |
| **Deployment context.** Same-named objects in two cluster folders resolve to each other. | The spike resolves to the nearest candidate in the tree as a stopgap. A graph spanning several clusters' folders needs objects and cluster inputs keyed by the cluster they live on (Next, item 6). | 2, 3 |
| **Bindings.** A source URL in the tree does not prove which repository an applier reads. | Bind through `FluxClaim` and `ArgoCDClaim` rather than URLs (Next, item 7). Until then a binding is an assumption, and the graph says so on the edge. | 2, 3 |
| **Revisions.** A graph answers for one commit. | Key every fact by repository, commit and the resolved configuration; a cached admission decision cannot outlive its inputs ([Revisions and invalidation](#revisions-and-invalidation)). | all |

### Recommended order

1. A read-only, structure-only graph per branch on the worker, rebuilt per commit, used first to
   select which windows and appliers an incoming commit concerns (use 1) and to bind appliers
   (use 3). It skips no work, so a wrong answer costs a replan, not a lost write.
2. Warnings when a `GitTarget`'s folder is consumed by a deployer that substitutes or transforms
   it (use 2). This closes the writer gap the cluster-input fixtures exposed.
3. Only then let the graph skip replans, for the G1 and G2 rules step 2 proved, with the reference
   check and the coverage cases kept as the safeguard (step 5). Items 1 to 5 under [Next](#next),
   which this waited for, are done.

The measurement that decided whether step 1 of this order is cheap enough is under
[Performance](#performance): a structure-only graph of 1,808 files builds in 134 ms and holds
3 MB, and walking a commit's reach takes microseconds. Its coverage holds over the corpus.

### Next

The plan as of 2026-12-04, in order. Items 1 to 5 gated step 5, the first use that skips work, and
are done; what is left of them is noted. Items 6 to 10 can run beside step 5, and item 11 is the
precision the measurements point at.

1. **Generate coverage over the corpus.** Done: 1,739 mutations, all covered; see
   [Change coverage over the corpus](#change-coverage-over-the-corpus).
2. **Cover what deployers render.** Done for Flux paths with and without a kustomization,
   `targetNamespace`, inline substitution, Argo CD directory sources, destination namespaces and
   directory generators. Not modeled: Helm releases, Flux `patches` and `images`, and substitution
   from cluster objects.
3. **Settle the reference's open questions.** Done: a file a kustomization does not list is not
   deployed, so the window in the open question is influenced, and the reference compares the
   whole tree's render roots.
4. **Model tests (step 3).** Done: see [Model tests](#model-tests). Open: `GitTarget`
   configuration changes.
5. **Measure (step 4).** Done: see [Performance](#performance). Open: an incremental update that
   renders only the roots a commit reaches, and the writer's own per-root render cost.
6. **Deployment context.** Key deployed objects and cluster inputs by the cluster they live on,
   derived from the bootstrap chain and the destination, and drop the nearest-in-tree heuristic.
7. **Bindings.** Bind deployers through `FluxClaim` and `ArgoCDClaim` rather than URLs the caller
   names.
8. **Narrower rules.** Settling removed three of the eight checks step 2 did not need. The five
   left need a rule that two appends to one `resources:` list merge, and one that a new plain file
   in a `GitTarget`'s folder changes how the target reads only its own object. Each must keep
   every coverage case covered and every precision case unreached.
9. **Cluster inputs.** Decide which cluster inputs the operator may read, and with which
   credentials, before a graph depends on their values rather than their existence.
10. **The analyzer's render targets.** Decide in a separate change whether the writer's
    `renderTargets` should drop `kind: Component` directories, as the graph's seam does.
11. **Settle by re-rendering.** Done: `Settle`, see
    [Settling by re-rendering](#settling-by-re-rendering). It subsumes the shadowed-field and
    re-render rules of item 8. Open: a render of the deployer itself, to settle at a deployer's
    output, and an incremental graph that renders only the reached roots.

## Continuing this spike

Everything a new session needs to pick the work up, as of 2026-12-04.

The [independent branch review](spike/dependency-graph-review/README.md) records dependency gaps,
an incoming-commit reference blind spot, and graph-build measurements. It includes the complete
temporary probes and reproduction commands, at the revision it reviewed (the graph was then in
`internal/manifestanalyzer`). Its four graph probes are now coverage cases, and its ignore-file
probe is `TestPlannedOutputSpike_IncomingIgnoreFile` and a selection case; all five pass.

[The knowledge file](spike/dependency-graph-knowledge.md) records the assumptions the spike had
to correct, the facts verified so they need not be re-derived, open observations, and the
pitfalls met along the way. Read it before changing a rule.

**Branches.** The spike is draft PR #521, branch `dependency-graph-spike`, stacked on #518
(`planned-output-spike`, the first spike), which is based on `main` after 0.60.1. Merge #518 first,
then rebase #521 onto `main`. Neither PR changes production behavior: #518 splits `planBatch`
out of `planEventsToWorktree` with no behavior change, and every graph function is called only from
tests. #521 adds one exported seam to the analyzer, `manifestanalyzer.TreeRenderer`, which the
writer does not use.

**Code.**

| File | What it holds |
| --- | --- |
| [graph.go](../../internal/depgraph/graph.go) | The package: node and edge kinds, `Graph`, `Options` and `Target`, `Gap`, `New`, `Dependents`, `Sources`, `Reach`, `AppliedBy`, `Explain`, `GapsReached` |
| [sources.go](../../internal/depgraph/sources.go) | Files, documents and kustomize builds: identities, `ChangedNodes`, what each build reads, `render` |
| [routing.go](../../internal/depgraph/routing.go) | Provenance against dependency: per-object fields, cross-object builds, traced origins, GitTargets, unconsumed files |
| [deployers.go](../../internal/depgraph/deployers.go) | Local charts and the Flux and Argo CD objects that consume the tree |
| [report.go](../../internal/depgraph/report.go), [mermaid.go](../../internal/depgraph/mermaid.go) | The text export, and the drawing with `View` to mark a traversal |
| [render_evidence.go](../../internal/manifestanalyzer/render_evidence.go) | The analyzer's seam: `TreeRenderer` reports origin, generator, transformations and override attribution per rendered object |
| [graph_test.go](../../internal/depgraph/graph_test.go), [routing_test.go](../../internal/depgraph/routing_test.go) | The corpus golden test, and unit tests of each rule |
| [coverage_test.go](../../internal/depgraph/coverage_test.go) | Change coverage: each case changes the tree, renders every root, and requires every changed output reached and the named outputs unreached |
| [corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go), [mutations_test.go](../../internal/depgraph/mutations_test.go), [deployer_oracle_test.go](../../internal/depgraph/deployer_oracle_test.go) | Change coverage over the corpus: the mutation generator, the oracle that renders roots and models deployers, and the precision summary |
| [testdata/](../../internal/depgraph/testdata/README.md) | A drawing and a text export per fixture, and a drawing per coverage case: read these to review a change to the graph |
| [depgraph_selection_spike_test.go](../../internal/git/depgraph_selection_spike_test.go) | Step 2: the graph check beside the reference, on pairs, incoming commits and the sweep |
| [depgraph_model_spike_test.go](../../internal/git/depgraph_model_spike_test.go) | Step 3: random scenarios of three or four windows, pairs, sets and incoming commits |
| [measure_test.go](../../internal/depgraph/measure_test.go) | Step 4: the synthetic repository, `BenchmarkNew`, `BenchmarkUpdate`, and the measurement table |
| [planned_output_spike_test.go](../../internal/git/planned_output_spike_test.go), [planned_candidate.go](../../internal/git/planned_candidate.go) | The first spike's reference: `pair`, `incoming`, `planCandidate` |
| [rendered_view.go](../../internal/manifestanalyzer/rendered_view.go) | What a tree deploys, keyed by root or file, group, kind, namespace and name |

**Commands.**

```bash
go test ./internal/depgraph
go test ./internal/depgraph -update  # rewrite exports and drawings; read the diff
go test ./internal/git -run 'DepGraphSelectionSpike|PlannedOutputSpike' -v           # the step 2 table is in the log
DEPGRAPH_MODEL_SCENARIOS=200 go test ./internal/git -run DepGraphSelectionSpike_Model -v  # step 3, about 3 minutes
DEPGRAPH_MEASURE=1 go test ./internal/depgraph -run TestMeasureGraph -v              # step 4's table
go test ./internal/depgraph -run '^$' -bench 'BenchmarkNew|BenchmarkUpdate'
task gitops-layouts-baseline   # after adding or changing a layout fixture; CI fails on a stale support-today.md
```

**Invariants to keep.**

- The graph never skips a pair or an incoming commit the reference calls dependent.
  `TestDepGraphSelectionSpike_Pairs` and `_Incoming` assert it on every case; a new rule must pass
  them before it skips anything.
- Every output a coverage case changes is reached, and every output it names as unreached stays
  so. A rule that widens reach must keep the precision cases; a rule that narrows it must keep
  every case covered. `TestCorpusCoverage` must find no miss, and its summary says what a rule
  costs or saves in precision.
- A traversal walks both revisions' graphs (`Reach`). A deployer's transforms start at its
  definition, never at the deployer node.
- `Settle` stops only at a node both revisions hold with the same digest, and never at a changed
  node. The corpus run must find no node settled whose output changed.
- A provenance edge (origin, supplies) narrows a dependency only with proof that nothing else in
  the build reads the source. An ambiguous provenance match links every candidate or the file,
  never one guess. A kustomization field not known to be per-object makes its build
  cross-object.
- The reference replans every incoming commit; a read set is never its reason to skip.
- A gap is anchored at a node, and a change that reaches one is checked in full.
- A window's event identities stay touched when its plan alone changes nothing (#505).
- Edges carry the evidence they were drawn from, and an assumption says so on the edge.
- The renderer decides transformation behavior. The graph reads kustomize's annotations and the
  dye attribution, and never models Kustomize itself.
