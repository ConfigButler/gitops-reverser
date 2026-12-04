# Spike 2.0: a dependency graph for influence and editing

Status: proposed follow-up to the
[planned-output spike](commit-window-use-cases.md#first-results-2026-12-03).
This document describes a design to investigate. The graph and the additional editing capabilities
below are not implemented by this proposal. Steps 1 and 2 of
[What Spike 2.0 must demonstrate](#what-spike-20-must-demonstrate) have run as experimental code in
the package [internal/depgraph](../../internal/depgraph/graph.go), which nothing on the production
path calls yet: see [Progress](#progress), the [First results](#first-results-2026-12-04), and
[Continuing this spike](#continuing-this-spike) for where the code lives and how to pick it up.

**Where it stands (2026-12-04).** The graph explains influence across the whole layout corpus, and
every graph it builds can be [looked at](#what-the-graph-looks-like). A
[branch review](spike/dependency-graph-review/README.md) found four changes whose effect the graph
missed without reporting incomplete evidence, and a blind spot in the reference the selection
tests compare against. All of them are fixed, each with a test that would fail if it came back
([Where the graph was wrong](#where-the-graph-was-wrong)). The fixes found four more ways to miss a
change, which are fixed and tested as well. No rule lets the graph skip work yet: that is
[step 5](#what-spike-20-must-demonstrate), and it waits for the measurements of step 4.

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
else in the build reads the source. Without that proof, the broader dependency stays. All four
gaps the review found were a provenance edge standing in for a dependency
([Where the graph was wrong](#where-the-graph-was-wrong)), and the graph now draws the broader
dependency wherever that proof is missing.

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

A traversal is drawn on top in the [change coverage cases](#where-the-graph-was-wrong). This is the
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
build. In this case the two agree. The [patch-change](#where-the-graph-was-wrong) case shows where
they do not.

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
| 2. Change coverage | Thirteen cases, all covered, five of them checking precision; the review's four findings and their relatives fixed | [Where the graph was wrong](#where-the-graph-was-wrong) |
| 3. Model tests | Not started; the sweep is a small fixed model | [Next](#next) |
| 4. Measurements | Graph build time per fixture, and one synthetic benchmark from the review | [Performance](#performance) |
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
**reaches** what it touches plus every node the graph says a change to its changed nodes can
affect. The replan is needed when either window reaches what the other touches; otherwise the
graph skips it. `ChangedNodes` in [graph.go](../../internal/depgraph/graph.go)
compares two revisions document by document, which is step 1 of [Traversing a change](#traversing-a-change).

| | Pairs | Graph skips | Graph checks, reference dependent | Graph checks, reference independent |
| --- | --- | --- | --- | --- |
| The first spike's six pairs | 6 | 3 | 1 | 2 |
| Sweep, overlay unpinned | 15 | 10 | 3 | 2 |
| Sweep, overlay pins the tag | 15 | 10 | 1 | 4 |
| **Total** | **36** | **23** | **5** | **8** |

The graph never skipped a pair the reference calls dependent, and it skipped 23 of 36 replans. The
plain-file pair, the two files under one kustomization (G2) and the two documents of one file (G1)
are skipped. A read set keeps G1 and G2 serial, because the scan reads the whole render scope. For
the five incoming commits, the graph skips the commit to another file of the window's kustomize
folder, which the read set sends to a replan, and checks the three that touch what the window
deploys.

The graph's own time was 76 ms for all 36 pairs, including one graph build per pair, against
1.17 s for the reference. A graph build renders each root twice (plain and dyed), so it is about
the cost of one candidate. The saving is the five other candidates of a pair check. The graph's
timer starts after both windows' candidates are planned, assuming the plans are cached. The
reference's time includes that planning. The ratio is therefore not an end-to-end speedup.

What this table proves is narrower than it looks. "Never skipped a dependent pair" holds against
the reference, on these 36 pairs. None of the pairs edits a patch, a replacement source, or a
document whose name collides with another, which were the inputs the graph missed; the change
coverage cases test those directly
([Where the graph was wrong](#where-the-graph-was-wrong)). The table is unchanged after those
fixes. A zero-skip result against the reference does not prove the graph complete; the coverage
cases are the second, independent check.

The eight checks the reference did not need fall into two groups, and each names the evidence a
narrower rule would need:

- **A shadowed field.** A base image change reaches the overlay's Deployment in the graph,
  although the overlay pins the tag. The dye already says the overlay's `images:` entry supplies
  the tag. Skipping needs a field-level change set and the rule "every changed field of this
  document is supplied by another node in this render". Keep the base-to-overlay edge, as
  [Sharing storage and sharing influence](#sharing-storage-and-sharing-influence) says, and record
  the narrower proof beside it.
- **A structure change.** A create appends to `resources:`, so `kustomization.yaml` changes, and
  the graph invalidates every output of the build. Skipping needs evidence that an append changes
  no existing output, such as a re-render of the build compared object by object. That is the
  narrower invalidation [Revisions and invalidation](#revisions-and-invalidation) asks to prove
  before it is used.

The step also fixed two identity gaps in the reference itself.
[RenderedView](../../internal/manifestanalyzer/rendered_view.go) keyed objects by kind without the
API group, so a Flux `Kustomization` and another group's `Kustomization` of the same name
overwrote each other. It also let one object deployed from two files or two roots overwrite itself
silently. Keys now carry the group, a duplicate identity makes the view an error, and a document
without a kind is no longer an object. Still open in the reference: it compares only the
`GitTarget`s a test names, so a third render root reading a changed file goes unseen. The graph's
shared-sources query names those roots, and the reference should compare all of them.

### Where the graph was wrong

The [branch review](spike/dependency-graph-review/README.md) of 2026-12-04 probed the graph with
small trees and found changes it missed. Each probe became a case of
[coverage_test.go](../../internal/depgraph/coverage_test.go), and each is now fixed. This section
records what was wrong, the rule that fixed it, and the test that keeps it fixed.

**How a coverage case works.** A case changes the tree and renders every root before and after.
Every output that changed must be reached by the graph from the changed nodes. An output also
counts as reached when its build is reached, because rebuilding finds every output, and a change
whose reach runs into a gap falls back to a full check. Coverage alone would pass a graph that
reaches everything, so a case also names outputs the change must not reach. Each case writes a
drawing with the traversal marked: red is changed, orange reached. The
[case index](../../internal/depgraph/testdata/coverage/README.md) links all thirteen.

**One cause behind the four findings.** When `ChangedNodes` named a changed document, traversal
started from the document, and a document's only outgoing edges were provenance: "kustomize reports
me as the origin of this object". The build's dependency on the input hung off the file, which the
traversal never visited.

- A **patch** is not the origin of anything, so its document had no edges at all. The patch
  documents of
  [kustomize-overlays](../../internal/depgraph/testdata/2-rendered/kustomize-overlays.md) and
  [flux-monorepo](../../internal/depgraph/testdata/1-desired-state/flux-monorepo.md) had the same
  dead end in the corpus, and step 2's sweep never wrote a patch.
- A **replacement source** is the origin of its own object, but the build also copies its value
  into another object.
- **Origin matching** picked one document by kind and name. It ignored namespace and API group, and
  accepted a document whose name the rendered name contained, so two candidates collapsed into one.

**The rules that fix them,** in [routing.go](../../internal/depgraph/routing.go):

1. *A file read for its content.* When a build reads a file as anything other than a resource (a
   patch, a replacement source file, a generator input, a CRD schema), every document in it gets an
   edge to that build, so a change reaches every output of the build.
2. *Pass-through, or the whole build.* A document read as a resource keeps its precise provenance
   only while every build on its way to a root is known to change each object from that object
   alone. The known per-object fields are listed (`namespace`, `namePrefix`, `labels`, `images`,
   `replicas`, `patches`, generators, and the rest in `perObjectFields`). Any other field, including
   one the list has never heard of, makes the build cross-object: `replacements`, `vars`, plugins,
   or a component that has one of them. The document then gets an edge to the first cross-object
   build above it. An output kustomize reports without any origin also makes its build
   cross-object.
3. *An identity change is a structure change.* When a file's set of document identities changes
   (a document added, removed or renamed), `ChangedNodes` names the file as well as the documents.
   The file reaches its builds, which catches what a rename does through name references.
4. *Exact origins.* Identities carry the API group (`Deployment.apps`), in document and rendered
   keys alike. When the origin file holds one document of the object's kind and group, that is the
   origin. When it holds several, the build is rendered again with every candidate annotated with
   its own node ID, and the annotation on each output names its document (`origin (traced)`). When
   the dye cannot settle it, every candidate is linked (`origin (ambiguous: every candidate)`),
   never one guess.
5. *Gaps are anchored.* Incomplete evidence is now a list of gaps, each at the node where the
   evidence runs out, and `GapsReached` tells a caller whether its change runs into one. A file of
   documents that no build, deployer or GitTarget reads is such a gap: the graph cannot say what
   applies it.

| Case | What changes | What reaches it |
| --- | --- | --- |
| [base-reaches-overlays](../../internal/depgraph/testdata/coverage/base-reaches-overlays.md) | A base document | Provenance |
| [sibling-document](../../internal/depgraph/testdata/coverage/sibling-document.md) | One of two documents in a file; the other's output must stay unreached | Provenance |
| [per-object-transformers](../../internal/depgraph/testdata/coverage/per-object-transformers.md) | One resource of a build with `namespace`, `namePrefix`, `labels` and a patch of another object; the other must stay unreached | Provenance |
| [merging-generator](../../internal/depgraph/testdata/coverage/merging-generator.md) | A resource a `configMapGenerator` merges into; the Deployment referring to it must stay unreached | Provenance |
| [patch-change](../../internal/depgraph/testdata/coverage/patch-change.md) | A patch's value (review finding 1) | Rule 1 |
| [namespace-collision](../../internal/depgraph/testdata/coverage/namespace-collision.md) | `beta/settings` beside `alpha/settings`; alpha must stay unreached (finding 2) | Rule 4 |
| [prefix-collision](../../internal/depgraph/testdata/coverage/prefix-collision.md) | `web`, rendered as `prod-web` beside a document named `prod-web` (finding 2) | Rule 4 |
| [replacement-source](../../internal/depgraph/testdata/coverage/replacement-source.md) | A `replacements` source (finding 3) | Rule 2 |
| [replacement-in-overlay](../../internal/depgraph/testdata/coverage/replacement-in-overlay.md) | A base document an overlay's `replacements` copy | Rule 2 |
| [component-replacement](../../internal/depgraph/testdata/coverage/component-replacement.md) | A source whose `replacements` live in an included component | Rule 2 |
| [origin-stripped](../../internal/depgraph/testdata/coverage/origin-stripped.md) | A document whose annotations, and with them its origin, a patch removes | Rule 2 |
| [document-added](../../internal/depgraph/testdata/coverage/document-added.md) | A third document appended to a file | Rule 3 |
| [rename-under-prefix](../../internal/depgraph/testdata/coverage/rename-under-prefix.md) | A renamed ConfigMap that a Deployment refers to under a `namePrefix` | Rule 3 |

**Found while fixing.** The four findings had relatives the review did not probe, and the old
rules would have missed each one for the same reason: a third document added to a file, a rename
that changes a reference under `namePrefix`, a patch that strips the origin annotation, and
`replacements` declared in an overlay or a component rather than beside the source. All of them
are cases above. Two assumptions turned
out wrong when measured, and the code follows the measurement:

- A `configMapGenerator` with `behavior: merge` or `replace` keeps the resource's name, with no
  hash suffix, so no reference changes: it is per-object, and the merging-generator case holds the
  graph to that precision.
- When a patch removes an object's annotations, kustomize writes a new origin naming the
  kustomization and `PatchTransformer`. Read naively, that looks like a generated object. Only a
  builtin named `...Generator` now counts as a generator.

The renderer also needed two corrections, made in its exported seam rather than in the writer's
path: a `kind: Component` directory is no longer a render target (kustomize applies it only inside
the build that includes it), and every generated object now names its generator, where only
`configMapGenerator` output did before; a `secretGenerator` Secret looked like an object with no
origin. The analyzer's own `renderTargets` still lists components, which costs the writer nothing
today but is worth knowing.

**Precision held.** With all rules in place, step 2's table is unchanged: of the 36 pairs the
graph still skips 23, all independent by the reference, and it still checks the same 5 dependent
and 8 independent pairs. G1 and G2 stay skipped.

**The reference's blind spot is closed.** `incoming` in
[planned_output_spike_test.go](../../internal/git/planned_output_spike_test.go) used to skip the
replan when a commit touched none of the candidate's recorded reads and writes, and those reads
cannot include a file that did not exist. It now replans every time and records the read-set
answer only for comparison. `TestPlannedOutputSpike_IncomingIgnoreFile` pins the review's probe:
the read set says "not read", the replan refuses the write. On the graph side, a GitTarget the
caller names is a node (`Options.Targets`). A file appearing or going away under its folder, and
its root `.gittargetignore`, reach it, while a value change of a document in the folder does not,
so two windows of one folder stay apart. Directory nodes do the same for a Flux path without a
kustomization and for ApplicationSet directory and file generators. The selection test also falls
back to a check whenever a change reaches a gap. The new incoming cases:

| Incoming commit | Reference | Read set saw it | Graph |
| --- | --- | --- | --- |
| A `.gittargetignore` hiding the window's file | Influenced: the write is refused | No | Checks: reaches the target |
| A `.gittargetignore` in another GitTarget's folder | Not influenced | No | Skips |
| A `kustomization.yaml` added to the window's plain folder | Influenced | No | Checks: reaches the target |
| A new file in another GitTarget's folder | Not influenced | No | Skips |
| A file removed from the window's kustomize folder | Not influenced | Yes | Checks: the build changed |
| A change to a file no GitTarget or build reads | Not influenced | No | Checks: a gap |

The first and third rows are the review's blind spot: before this change the reference skipped
them, and so did the graph. The last two rows are conservative checks the reference does not need.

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
retained memory. They support the structure-first, render-on-demand design under
[A repository graph kept in memory](#a-repository-graph-kept-in-memory). They do not measure
incremental updates, retained size, or admission latency, which remain step 4.

## A repository graph kept in memory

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
| **Cost.** Rendering every root of a large repository is the expensive part. | Build the structure eagerly: files, documents, kustomization references and deployer references need no render. Render a root only when a question needs it, memoized by its input hash, so a commit invalidates only the region it reaches. This is step 4, not measured yet. | 1, 2, 5 |
| **Tenancy.** `GitTarget`s of different teams share a branch. | The graph may read across them, but a status message or an explanation must name only what its reader may see. The analyzer already separates read scope from the write jail; the graph keeps that split. | 3, 4 |
| **Trust.** An incomplete region must not skip work, and a region the graph believes complete can still be wrong. | A failed build, an unresolved binding, a cluster input, an unenumerable generator, an unmodelled kustomize feature or a document with no known consumer falls back to today's conservative path. Two properties keep running beside every use that skips work: never skip a pair the reference calls dependent, and every output a mutation changes is reached (change coverage). | 1, 5 |
| **Deployment context.** Same-named objects in two cluster folders resolve to each other. | The spike resolves to the nearest candidate in the tree as a stopgap. A graph spanning several clusters' folders needs objects and cluster inputs keyed by the cluster they live on (Next, item 2). | 2, 3 |
| **Bindings.** A source URL in the tree does not prove which repository an applier reads. | Bind through `FluxClaim` and `ArgoCDClaim` rather than URLs (Next, item 3). Until then a binding is an assumption, and the graph says so on the edge. | 2, 3 |
| **Revisions.** A graph answers for one commit. | Key every fact by repository, commit and the resolved configuration; a cached admission decision cannot outlive its inputs ([Revisions and invalidation](#revisions-and-invalidation)). | all |

### Recommended order

1. A read-only, structure-only graph per branch on the worker, rebuilt per commit, used first to
   select which windows and appliers an incoming commit concerns (use 1) and to bind appliers
   (use 3). It skips no work, so a wrong answer costs a replan, not a lost write.
2. Warnings when a `GitTarget`'s folder is consumed by a deployer that substitutes or transforms
   it (use 2). This closes the writer gap the cluster-input fixtures exposed.
3. Only then let the graph skip replans, for the G1 and G2 rules step 2 proved, with the reference
   check and the coverage cases kept as the safeguard (step 5). The correctness gaps the review
   found are closed ([Where the graph was wrong](#where-the-graph-was-wrong)); what remains before
   this step is the broad coverage generator and the measurements ([Next](#next), items 1 and 4).

The measurement that decides whether step 1 of this order is cheap enough: graph build time and
retained memory on a large repository, structure only against fully rendered, and the time to
update the graph for one commit.

### Next

Done on 2026-12-04: the four correctness items the review led to. A changed document keeps its
file's consumers unless every build on its way passes it through; origins are exact, with the API
group in every identity; a build with a feature not known to be per-object is cross-object, and a
file nobody reads is a gap; the reference replans every incoming commit, and GitTargets and
directories are nodes, so discovery files reach what they change. See
[Where the graph was wrong](#where-the-graph-was-wrong) for the rules and their tests.

1. Grow the coverage cases into a generator: every document, patch and build file of the corpus
   fixtures changed in turn, every root rendered, every changed output required to be reached.
   This is the cheapest broad check of the graph, and it needs no windows. It should include
   renames, additions and deletions, since identity changes are where the graph widens.
2. Key deployed objects and cluster inputs by deployment context, derived from the bootstrap chain
   and the destination, and drop the nearest-in-tree heuristic.
3. Bind deployers through `FluxClaim` and `ArgoCDClaim` rather than URLs the caller names.
4. Measure the repository graph on a large repository: structure-only and fully rendered
   build time, retained memory, and the update for one commit (step 4, and the gate for
   [the recommended order](#recommended-order)). Start from the review's benchmark, and add
   shared bases and deployers to it. The traced-origin render runs only for files holding several
   documents of one kind, and should be measured separately.
5. Add field-level change sets and the shadowed-field rule, and a re-render rule for appends to
   `resources:`, each checked against the reference and the coverage cases before it skips
   anything.
6. Make the reference compare every render root the graph says reads a changed file, not only the
   named `GitTarget`s, and add the sweep to the randomized model (step 3).
7. Decide which cluster inputs the operator may read, and with which credentials, before a graph
   depends on their values rather than their existence.

## Continuing this spike

Everything a new session needs to pick the work up, as of 2026-12-04.

The [independent branch review](spike/dependency-graph-review/README.md) records dependency gaps,
an incoming-commit reference blind spot, and graph-build measurements. It includes the complete
temporary probes and reproduction commands, at the revision it reviewed (the graph was then in
`internal/manifestanalyzer`). Its four graph probes are now coverage cases, and its ignore-file
probe is `TestPlannedOutputSpike_IncomingIgnoreFile` and a selection case; all five pass. See
[Where the graph was wrong](#where-the-graph-was-wrong).

**Branches.** The spike is draft PR #521, branch `dependency-graph-spike`, stacked on #518
(`planned-output-spike`, the first spike), which is based on `main` after 0.60.1. Merge #518 first,
then rebase #521 onto `main`. Neither PR changes production behavior: #518 splits `planBatch`
out of `planEventsToWorktree` with no behavior change, and every graph function is called only from
tests. #521 adds one exported seam to the analyzer, `manifestanalyzer.TreeRenderer`, which the
writer does not use.

**Code.**

| File | What it holds |
| --- | --- |
| [graph.go](../../internal/depgraph/graph.go) | The package: node and edge kinds, `Graph`, `Options` and `Target`, `Gap`, `New`, `Dependents`, `Sources`, `Explain`, `GapsReached` |
| [sources.go](../../internal/depgraph/sources.go) | Files, documents and kustomize builds: identities, `ChangedNodes`, what each build reads, `render` |
| [routing.go](../../internal/depgraph/routing.go) | Provenance against dependency: per-object fields, cross-object builds, traced origins, GitTargets, unconsumed files |
| [deployers.go](../../internal/depgraph/deployers.go) | Local charts and the Flux and Argo CD objects that consume the tree |
| [report.go](../../internal/depgraph/report.go), [mermaid.go](../../internal/depgraph/mermaid.go) | The text export, and the drawing with `View` to mark a traversal |
| [render_evidence.go](../../internal/manifestanalyzer/render_evidence.go) | The analyzer's seam: `TreeRenderer` reports origin, generator, transformations and override attribution per rendered object |
| [graph_test.go](../../internal/depgraph/graph_test.go), [routing_test.go](../../internal/depgraph/routing_test.go) | The corpus golden test, and unit tests of each rule |
| [coverage_test.go](../../internal/depgraph/coverage_test.go) | Change coverage: each case changes the tree, renders every root, and requires every changed output reached and the named outputs unreached |
| [testdata/](../../internal/depgraph/testdata/README.md) | A drawing and a text export per fixture, and a drawing per coverage case: read these to review a change to the graph |
| [depgraph_selection_spike_test.go](../../internal/git/depgraph_selection_spike_test.go) | Step 2: the graph check beside the reference, on pairs, incoming commits and the sweep |
| [planned_output_spike_test.go](../../internal/git/planned_output_spike_test.go), [planned_candidate.go](../../internal/git/planned_candidate.go) | The first spike's reference: `pair`, `incoming`, `planCandidate` |
| [rendered_view.go](../../internal/manifestanalyzer/rendered_view.go) | What a tree deploys, keyed by root or file, group, kind, namespace and name |

**Commands.**

```bash
go test ./internal/depgraph
go test ./internal/depgraph -update  # rewrite exports and drawings; read the diff
go test ./internal/git -run 'DepGraphSelectionSpike|PlannedOutputSpike' -v           # the step 2 table is in the log
task gitops-layouts-baseline   # after adding or changing a layout fixture; CI fails on a stale support-today.md
```

**Invariants to keep.**

- The graph never skips a pair or an incoming commit the reference calls dependent.
  `TestDepGraphSelectionSpike_Pairs` and `_Incoming` assert it on every case; a new rule must pass
  them before it skips anything.
- Every output a coverage case changes is reached, and every output it names as unreached stays
  so. A rule that widens reach must keep the precision cases; a rule that narrows it must keep
  every case covered.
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

**Facts verified, so not to re-derive.**

- An inline `postBuild.substitute` variable overrides every `substituteFrom` source, and a label
  or an annotation `kustomize.toolkit.fluxcd.io/substitute: disabled` skips the object
  (kustomize-controller, `pkg/kustomize/kustomize_varsub.go`).
- Kustomize can build a base that a root also includes; the analyzer's render roots are only the
  kustomizations no other kustomization references, so a deployer that applies an included
  directory needs its own build (the graph's `render` does this).
- A Flux `Kustomization` saved as `kustomization.yaml` is a document, not a build file.
- A `configMapGenerator` with `behavior: merge` or `replace` keeps the resource's name with no hash
  suffix. A patch that removes an object's annotations leaves an origin naming `PatchTransformer`.
  Both measured in the coverage cases.

**Pitfalls met along the way.**

- `name: n` in a YAML fixture parses as the boolean `false`, and `name: y` as `true` (YAML 1.1), so
  the object has no name.
- The repository has no `nolint` for `gocognit` or `cyclop`: split a function instead.
- `golangci-lint`'s `exhaustive` checks map literals as well as switches: build an enum-keyed map
  with `make`, and use `if` for a partial match on a node kind.
- `hack/doccheck` reads tracked files: stage a new file before `task lint-docs` links to it.
