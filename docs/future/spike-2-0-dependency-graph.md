# Spike 2.0: a dependency graph for influence and editing

Status: proposed follow-up to the
[planned-output spike](commit-window-use-cases.md#first-results-2026-12-03).
This document describes a design to investigate. The graph and the additional editing capabilities
below are not implemented by this proposal. Steps 1 to 4 of
[What Spike 2.0 must demonstrate](#what-spike-20-must-demonstrate) have run as experimental code in
the package [internal/depgraph](../../internal/depgraph/graph.go), which nothing on the production
path calls yet: see [Progress](#progress), the [First results](#first-results-2026-12-04), and
[Continuing this spike](#continuing-this-spike) for where the code lives and how to pick it up.

**Where it stands (2026-12-04, second round).** The graph explains influence across the whole
layout corpus, and every graph it builds can be [looked at](#what-the-graph-looks-like). An outside
review of the first round found five changes the graph missed with no gap, and showed why the tests
had not: they shared the graph's assumptions ([The review](#the-review-of-a1b05229)). The second
round answers with an output model that runs Flux's own build and substitution code and every
deployer in the form the cluster holds ([The output model](#the-output-model)), and with tests that
do not share the graph's assumptions:

- 39 [described scenarios](#described-scenarios-generated-structures-and-faults), each a tree,
  commits and a hand-written expectation;
- generated structures, of which 1,000 sequences pass;
- fourteen deliberate faults, every one caught.

Over the corpus, 1,739 generated changes are covered by `Reach` and by `Settle`, and an incremental
`Update` builds the same graph as a fresh one for every one of them
([Change coverage over the corpus](#change-coverage-over-the-corpus)). A randomized model of three or
four windows still finds no unsafe skip in 200 scenarios ([Model tests](#model-tests)). The graph of
1,808 files builds in 1.8 s, and `Update` after one value change in 0.5 s
([Performance](#performance)). No rule lets the graph skip work yet: that is
[step 5](#what-spike-20-must-demonstrate), and the production route now starts with the graph
beside the full checks, not in place of them. What the spike learned, including the assumptions it
had to correct, is in [the knowledge file](spike/dependency-graph-knowledge.md).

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
| 2. Change coverage | Thirteen hand-written cases, 39 described scenarios, 1,739 generated changes over the corpus and 1,000 generated structures, all checked against an output model that runs Flux's own code; all covered, and fourteen deliberate faults all caught | [The output model](#the-output-model), [Change coverage over the corpus](#change-coverage-over-the-corpus), [Described scenarios](#described-scenarios-generated-structures-and-faults) |
| 3. Model tests | 200 random scenarios of three or four windows: no unsafe skip, and every set the graph skips pairwise composes | [Model tests](#model-tests) |
| 4. Measurements | Build, retained memory, fresh and incremental update, and traversal, up to 1,808 files | [Performance](#performance) |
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

### The review of `a1b05229`

An outside review of the commit that added `Settle` reproduced five changes the graph missed with
no gap, so no fallback would have caught them. All five held when re-run:

1. **`Settle` stopped before a deployer's transform.** A parent Flux `Kustomization` substitutes a
   variable into the child `Kustomization` it applies. The child's rendered object does not change;
   the object the parent applies does. `Settle` compared the rendered object and stopped.
2. **A kustomize input had no edge.** The graph listed a kustomization's file-bearing fields by
   hand, and the list forgot `configurations`.
3. **Cross-object features were looked for one component deep.** A replacement in a component of a
   component reached nothing.
4. **Deployers were read from their source documents.** A kustomize patch moved an Argo CD
   `Application` to another path; the graph still read the old one.
5. **Opaque output carried no gap.** A `ResourceSet`'s output was reached, and nothing told the
   caller the answer was incomplete.

The tests had not caught them because they shared the graph's assumptions. The oracle read
deployers from their documents too, the mutations changed only the fields the generator knew, and
the corpus is a fixed set of layouts. More seeds over the same layouts explored nothing new. The
review also corrected three claims of the last round: the drop from 3,603 to 1,227 unneeded
re-checks was a selection count, not measured render savings; "one model replaces six" ignored
that some of the six enforce policies the graph does not (the write fan-in refusal stays, only its
count would come from the graph); and the production route should start by running the graph's
answer beside the full checks, not by replacing them. [The production
document](dependency-graph-in-production.md) now says so.

The answer was a better output model, and tests that do not share the graph's assumptions:
the sections below. Each finding is now a described scenario (`testdata/scenarios/review/`) and a
fault the tests must catch.

### The output model

The coverage tests ask one question: does every output that changed lie in what the graph says the
change reaches? The answer is only as good as the outputs. The model in
[simulation_test.go](../../internal/depgraph/simulation_test.go) computes them without the graph,
as close to the controllers as it can get:

- **kustomize builds** run through the analyzer's renderer, as before;
- **a Flux `Kustomization`** is built as kustomize-controller builds it: Flux's own generator
  (`fluxcd/pkg/kustomize`) writes the kustomization it builds, with `targetNamespace`, `patches`,
  `images`, name prefixes, and a generated kustomization for a path without one, and Flux's own
  `SubstituteVariables` runs `postBuild` over each object, against a client holding the
  ConfigMaps and Secrets the tree supplies, and a stand-in that names itself for each one it does
  not;
- **an Argo CD `Application`** renders a kustomize build or a plain directory, and fills the
  destination namespace; an `ApplicationSet` stamps one `Application` per directory a git
  directories generator matches;
- **every deployer runs in the form the cluster holds**: as a render target builds it, or as its
  parent deployer applies it. A deployer another deployer applies is never read from its document.

Its outputs are keyed:

| Key | What it is | The graph node that covers it |
| --- | --- | --- |
| `rendered:<dir>\|<kind>\|<ns>\|<name>` | What a render target builds | The rendered node itself |
| `rendered:<dir>\|!error` | A render target that fails | Its build |
| `deployed:<chain>\|<kind>\|<ns>\|<name>` | What a deployer applies, with where it lands | `applied:<chain>\|...` |
| `deployed:<chain>\|!error` | A deployer that fails | Its deployer node |
| `unobserved:<chain>` | A deployer whose output the model does not compute: a chart, a `ResourceSet`, a plugin, a source outside the tree, a chart no deployer renders | Only a gap |

An unobserved output's value is the deployer and every input of it the tree holds. When it
changes, the output may have, and only a fallback covers that: a change the model cannot see is
never counted as one that changed nothing.

A **chain** names a deployer by how it runs: its entry, then the identity of each deployer on the
way, joined by ` > `. An **entry** is something applied by hand: a render target, as built, or the
document of a deployer no build reads. An entry that another entry's deployers apply is not
applied by hand, and is dropped; a render target that renders a deployer applying that very
target (a bootstrap) runs as that deployer applies it. The model shares these two rules with the
graph, because they define the outputs rather than compute them. Everything else (what a deployer
builds, how it transforms, which deployers exist) it works out on its own.

The model has its own tests in [oracle_test.go](../../internal/depgraph/oracle_test.go), including
Flux patches and name prefixes, the order of `substituteFrom` sources, a child run as applied, and
a patched `Application` path. Writing it found four mistakes of its own, each fixed and each now
a scenario or a rule: an error message carried the temporary directory and changed on every run;
an Argo CD build failure was an object instead of the deployer's error; a failing build claims
what it lists, though kustomize stops reading at the first error; and a failing deployer still
applies what its path holds, so nothing in it becomes applied by hand.

### Deployers as the cluster runs them

[deployers.go](../../internal/depgraph/deployers.go) builds the same instances. Each deployer node
is `deployer:<chain>`, declared by the node that holds it: a document, a rendered object, or an
object its parent applies. What it applies are **applied** nodes, `applied:<chain>|<kind>|<ns>|<name>`:
the object after the deployer's own transforms, in the place it lands. A transform starts at the
deployer's declaration and ends at the applied nodes, never at the rendered objects.

An applied node's fingerprint is made from the **inputs** of its transform, not from its output:
the fingerprint of what the deployer applied, the transform's own parameters (`targetNamespace`,
`patches`, `images`, the `kubeConfig`, ...), and the values of the variables the object uses. Equal
inputs give an equal output, whatever the deployer does with them, so the graph needs no model of
Flux's transforms to settle soundly. It only needs to know which fields are inputs. A transform
that reads beyond its parameters (Flux `spec.components`) or a variable the cluster may supply
leaves the node without a fingerprint, and it is never settled.

The graph reads a child deployer's spec from the object its parent applies, computed with
`targetNamespace` and substitution through Flux's own `envsubst`. What it does not compute is a
gap: a parent's `patches`, `images` or `components` that may rewrite the child's spec, a name
prefix that renames what it applies, a spec that keeps a variable the tree does not resolve.

### Change coverage over the corpus

[corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go) changes every fixture
of the corpus in every way [the generator](../../internal/depgraph/mutations_test.go) knows, one
change at a time, and the output model computes what the tree deploys before and after. Every
output that changed must be covered, by `Reach` and by `Settle`, and the graph `Update` builds from
the graph before must equal the one `New` builds. All 1,739 mutations pass all three:

| | `Reach` | `Settle` |
| --- | --- | --- |
| Changed an output | 1,150 | 1,150 |
| Exact: re-checks only outputs that changed | 306 | 525 |
| Widened: re-checks some unchanged outputs too | 230 | 54 |
| Fallback: reaches a gap the tree already had | 962 | 840 |
| Breaks: opens a gap itself | 200 | 214 |
| Neither changes nor re-checks anything | 41 | 106 |
| Changed an unobserved output | 407 | 407 |
| Missed | 0 | 0 |
| Unchanged outputs re-checked | 3,113 of 6,878 | 380 of 4,091 |

These numbers do not compare with the last round's: the outputs changed. 1,150 mutations change
an output, against 965, because deployed objects now count once per deployer that applies them,
and because 407 mutations change an unobserved output the old oracle could not see. Most of those
fall back now, as they must: fallback rose from 350 to 840 under `Settle`, and `none` fell from
293 to 106. The `helm-chart` fixture, all 49 mutations `none` before, is all 49 fallback: nothing
in the tree renders its chart, so whoever installs it works outside the tree.

What `Settle` re-checks without a change fell from 1,227 to 380. The label on a Flux
`Kustomization` that re-checked everything it applies now settles: the label is no input of any
applied object. These are still selection counts. Nothing here measures render work saved.

The model found what the old oracle could not, and each is now a rule of the graph and a scenario:

- **Whether a deployer is an entry is decided elsewhere.** Deleting the root of an app-of-apps
  makes each child document applied by hand; a build that stops listing a deployer document does
  the same. The deployers that apply an entry, and the builds that read a deployer document, now
  have a controls-discovery edge to it.
- **Existence is not content.** A node reached through a controls-discovery edge is never settled:
  equal content says nothing about whether it exists, or what it belongs to.
- **A generated kustomization fails as one build.** Flux decodes every file under a path without a
  kustomization; one it cannot decode fails them all. The set is a node of its own, and a member it
  cannot decode is a gap.
- **A file read whole is read through its documents too.** A change to a document of a patch or
  a chart template is named by the document, so each document has the file's edges.

### Settling by re-rendering

`Settle` in [graph.go](../../internal/depgraph/graph.go) is `Reach` with an early cutoff, as a build
system stops at an artifact that rebuilt to the same bytes. It stops at a node both revisions hold
with the same fingerprint, unless the change itself named the node or a controls-discovery edge
reached it.

The rule the review broke, restated: **a node settles only if its fingerprint covers everything
downstream reads from it.** A rendered object's fingerprint is the object after kustomize, which
is what a deployer reads; what the deployer does next is the applied node's. The first version
compared the rendered object and stopped, before the parent's substitution. The fault test keeps
that mistake out: drawing a deployer's transforms onto the rendered objects fails three scenarios.

### Described scenarios, generated structures and faults

Three kinds of test now hold the graph to the output model.

**Described scenarios** in [testdata/scenarios/](../../internal/depgraph/testdata/scenarios/README.md)
are trees, one or more commits, and an expectation written by hand: what must change, what must
not, what must stay unreached, and whether the commit falls back. The model must agree with the
reader, the graph must miss nothing, and `Update` must equal `New` after every commit. There are
39, in nine categories: the review's five findings, transforms after the build, deployers changed by
a build, every kind of kustomize input, nesting, structure appearing and going away, sequences of
commits, completeness boundaries, and the regressions the generator found. The report beside them
lists what each commit changed and what it re-checked.

**Generated structures** in [generator_test.go](../../internal/depgraph/generator_test.go) compose
trees at random from the same building blocks:

- bases, components that include components, chains and diamonds of overlays;
- patches, replacements, generators and `configurations` files;
- Flux roots with parents applying children, and substitution;
- Argo CD bootstraps that patch an `Application`'s path, and plain folders.

Each tree gets three random commits from the corpus mutations, played as a scenario. A failure is
shrunk to the fewest files that still fail, printed in the scenario format, and with
`DEPGRAPH_SAVE_FAILURES` set, written to `testdata/scenarios/generated/`. Forty sequences run by
default; `DEPGRAPH_GEN_SCENARIOS` raises the count. The first 1,000 found five misses past the corpus
and the scenarios: an included build that becomes a render target while rendering the same objects,
a cluster root that fails, a deployer whose generated kustomization breaks, an error value that
changed on every run, and an Argo CD build failure. All are fixed, and 1,000 sequences now pass.

**Faults** in [faults_test.go](../../internal/depgraph/faults_test.go) break one rule of the graph on
purpose, each found by the review, the model or the generator, and require some test to fail.
All fourteen are caught; [the report](../../internal/depgraph/testdata/faults.md) names the checks.
One result is worth reading: forgetting `configurations` alone is caught only by
[reads_test.go](../../internal/depgraph/reads_test.go), which requires every file kustomize
recorded reading to be a field the graph lists. Where the graph renders, it also draws what
kustomize recorded reading, so a forgotten field there misses nothing; the list check keeps the
list itself from rotting behind that safety net. A second check fails on any field of kustomize's
`Kustomization` type the list does not classify, so a field kustomize adds cannot be forgotten
silently.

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
Flux `Kustomization` per app with a `targetNamespace` and an inline variable. An update replays one
value change in one base: `ChangedNodes`, the graph of the tree after it built fresh with `New` and
incrementally with `Update`, and `Settle` over both. `DEPGRAPH_MEASURE=1 go test ./internal/depgraph
-run TestMeasureGraph -v` prints the table; it was taken on a 16-core devcontainer.

| Apps | Files | Nodes | Edges | Build | Retained heap | Changed nodes | Graph after, fresh | Graph after, incremental | Settle |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 98 | 548 | 1,358 | 97 ms | 1.2 MB | 76 µs | 91 ms | 23 ms | 6 µs |
| 50 | 458 | 2,628 | 6,558 | 413 ms | 4.8 MB | 130 µs | 385 ms | 97 ms | 10 µs |
| 200 | 1,808 | 10,428 | 26,058 | 1.79 s | 19.6 MB | 345 µs | 1.81 s | 523 ms | 14 µs |

What it says:

- **Renders are the cost, and they are per root.** A fresh build renders every root three times:
  plain, dyed, and once more recording what kustomize reads. That is 1.8 s for 200 apps, up from
  1.2 s before the reads were recorded.
- **`Update` re-renders only what a change reaches,** about a quarter of the fresh cost here. What
  is left is building the structure again and resolving references, not rendering; it is the next
  thing to make incremental. `Update` is also a completeness check: a build it wrongly reuses makes
  its graph differ from `New`'s, and the tests compare the two after every change.
- **Retained memory is small.** 19.6 MB for 1,808 files, with the applied stage and the renders
  `Update` keeps.
- **The structure-only graph is gone.** It cannot see a deployer that a build changes (review
  finding 4), so it was not the safe cheap graph it looked like. `Update` is the cheap path.
- **The traced origin costs about 30%.** With each app's ConfigMaps in one file, every overlay
  renders once more to settle origins: 567 ms against 439 ms for 50 apps.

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
| **Trust.** An incomplete region must not skip work, and a region the graph believes complete can still be wrong. | A failed build, an unresolved binding, a cluster input, an unenumerable generator or a file no build, deployer or GitTarget reads is a gap, and a change that reaches one falls back to today's conservative path. Opaque output (a chart, a `ResourceSet`) is a gap too. Three properties keep running beside every use that skips work: never skip a pair the reference calls dependent, every output a change changes is covered (change coverage against the output model), and an incrementally kept graph equals a fresh one. | 1, 5 |
| **Deployment context.** Same-named objects in two cluster folders resolve to each other. | The spike resolves to the nearest candidate in the tree as a stopgap. A graph spanning several clusters' folders needs objects and cluster inputs keyed by the cluster they live on (Next, item 4). | 2, 3 |
| **Bindings.** A source URL in the tree does not prove which repository an applier reads. | Bind through `FluxClaim` and `ArgoCDClaim` rather than URLs (Next, item 5). Until then a binding is an assumption, and the graph says so on the edge. | 2, 3 |
| **Revisions.** A graph answers for one commit. | Key every fact by repository, commit and the resolved configuration; a cached admission decision cannot outlive its inputs ([Revisions and invalidation](#revisions-and-invalidation)). | all |

### Recommended order

1. A read-only graph per branch on the worker, kept with `Update` per commit, run beside today's
   checks and recording where it disagrees with them (shadow mode), then used first to select
   which windows and appliers an incoming commit concerns (use 1) and to bind appliers (use 3). It
   skips no work at first, so a wrong answer costs a log line, not a lost write.
2. Warnings when a `GitTarget`'s folder is consumed by a deployer that substitutes or transforms
   it (use 2). This closes the writer gap the cluster-input fixtures exposed.
3. Only then let the graph skip replans, for the G1 and G2 rules step 2 proved, with the reference
   check, the scenarios and the coverage kept as the safeguard (step 5).

The cost of step 1 is under [Performance](#performance): `Update` after one value change takes
0.5 s for 1,808 files, a quarter of a fresh build, and walking a commit's reach takes microseconds.
The first round proposed a graph without renders here as the cheap path; review finding 4 showed it
cannot see a deployer a build changes, so it is gone.

### Next

The plan after the second round, 2026-12-04. Items 1 to 5 of the first round (corpus coverage,
deployer renders, the reference's open questions, model tests, measurements) and the re-render
rule are done; the second round redid the coverage against [the output
model](#the-output-model). In order:

1. **Shadow mode first.** Production step A runs the graph's answer beside today's full checks and
   records every disagreement, acting on none. The tests here are a model; production traffic is
   the evidence that decides whether a check can go.
2. **Turn gaps into models where the corpus needs it.** Every gap below falls back today; each one
   modeled is precision, never safety:
   - a parent's Flux `patches`, `images` and `components` that may rewrite a child's spec, and Flux
     name prefixes (the graph could run Flux's generator, as the output model does);
   - Argo CD `source.kustomize` and `.argocd-source` overrides;
   - `ApplicationSet` generators other than git directories.
3. **Make `Update` incremental all the way.** It re-renders only what a change reaches, but builds
   the structure again and resolves every reference again. Then measure it on a repository of many
   roots.
4. **Deployment context.** Chains now say which entry a deployer runs under; resolve references
   (sources, substitution objects) within that context instead of nearest-in-tree.
5. **Bindings.** Bind deployers through `FluxClaim` and `ArgoCDClaim` rather than URLs the caller
   names.
6. **Narrower rules.** The five step-2 checks that are not needed want a rule that two appends to
   one `resources:` list merge, and one that a new plain file in a `GitTarget`'s folder changes how
   the target reads only its own object. Each must keep every scenario passing and every fault
   caught.
7. **Cluster inputs.** Decide which cluster inputs the operator may read, and with which
   credentials, before a graph depends on their values rather than their existence.
8. **The analyzer's render targets.** Decide in a separate change whether the writer's
   `renderTargets` should drop `kind: Component` directories, as the graph's seam does.

A new rule comes with a scenario that fails without it and a fault the tests must catch; a new
deployer feature comes into the output model first, so the graph is measured against it.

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
| [graph.go](../../internal/depgraph/graph.go) | The package: node and edge kinds, `Graph`, `Options` and `Target`, `Gap`, `New`, `Update`, `Dependents`, `Sources`, `Reach`, `Settle`, `AppliedBy`, `Explain`, `GapsReached` |
| [sources.go](../../internal/depgraph/sources.go) | Files, documents and kustomize builds: identities, `ChangedNodes`, what each build reads by its fields and as recorded, `render` |
| [routing.go](../../internal/depgraph/routing.go) | Provenance against dependency: per-object fields, cross-object builds, traced origins, GitTargets, unconsumed files |
| [deployers.go](../../internal/depgraph/deployers.go) | Local charts, and the Flux and Argo CD deployers run as the cluster runs them: entries, chains, applied objects and their fingerprints |
| [report.go](../../internal/depgraph/report.go), [mermaid.go](../../internal/depgraph/mermaid.go) | The text export, and the drawing with `View` to mark a traversal |
| [render_evidence.go](../../internal/manifestanalyzer/render_evidence.go), [render_reads.go](../../internal/manifestanalyzer/render_reads.go) | The analyzer's seam: `TreeRenderer` reports origin, generator, transformations and override attribution per rendered object, and `Reads` what kustomize touched while building |
| [graph_test.go](../../internal/depgraph/graph_test.go), [routing_test.go](../../internal/depgraph/routing_test.go) | The corpus golden test, and unit tests of each rule |
| [coverage_test.go](../../internal/depgraph/coverage_test.go) | Change coverage: each case changes the tree, renders every root, and requires every changed output reached and the named outputs unreached |
| [simulation_test.go](../../internal/depgraph/simulation_test.go), [oracle_test.go](../../internal/depgraph/oracle_test.go) | The output model, with Flux's own generator and substitution, and its own tests |
| [corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go), [mutations_test.go](../../internal/depgraph/mutations_test.go) | Change coverage over the corpus: the mutation generator, the output-to-node rule, `Update` against `New`, and the precision summary |
| [scenario_test.go](../../internal/depgraph/scenario_test.go), [testdata/scenarios/](../../internal/depgraph/testdata/scenarios/README.md) | Described scenarios: the format, the runner, and the scenario files with their report |
| [generator_test.go](../../internal/depgraph/generator_test.go) | Generated structures and commit sequences, with shrinking |
| [reads_test.go](../../internal/depgraph/reads_test.go), [faults_test.go](../../internal/depgraph/faults_test.go) | The listed inputs against kustomize's recorded reads, and the deliberate faults with [their report](../../internal/depgraph/testdata/faults.md) |
| [testdata/](../../internal/depgraph/testdata/README.md) | A drawing and a text export per fixture, and a drawing per coverage case: read these to review a change to the graph |
| [depgraph_selection_spike_test.go](../../internal/git/depgraph_selection_spike_test.go) | Step 2: the graph check beside the reference, on pairs, incoming commits and the sweep |
| [depgraph_model_spike_test.go](../../internal/git/depgraph_model_spike_test.go) | Step 3: random scenarios of three or four windows, pairs, sets and incoming commits |
| [measure_test.go](../../internal/depgraph/measure_test.go) | Step 4: the synthetic repository, `BenchmarkNew`, `BenchmarkUpdate` (fresh and incremental), and the measurement table |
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
