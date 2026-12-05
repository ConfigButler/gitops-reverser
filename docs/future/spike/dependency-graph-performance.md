# Spike 2.0 performance: what an update costs, and what a flat cost needs

Status: measurements of 2026-12-04 (commit `0d657690`), with the analysis of 2026-12-05. It
belongs to [Spike 2.0](../spike-2-0-dependency-graph.md); the plan that acts on it is
[the dependency graph in production](../dependency-graph-in-production.md). Lessons learned on
the way are in the [knowledge file](dependency-graph-knowledge.md#in-the-cost-measured).

## The question

The production plan keeps one graph per branch worker in memory and brings it up to date at
every commit the worker makes or pulls. That is affordable only if an update costs what the
change calls for, not what the repository holds. Two questions follow:

1. What does an update cost now, and where does the time go?
2. What would make the cost of a small change stay flat as unrelated apps are added?

Measured answer: an update costs about 0.1 ms per file of the repository whatever the change,
because it still draws the whole graph again. The renders, which were expected to dominate,
are a small part. A flat cost needs a builder that patches the pieces a change reaches, which
this document specifies.

## How it is measured

[measure_test.go](../../../internal/depgraph/measure_test.go) generates a repository shaped like
the corpus's `flux-monorepo`. Every app has a base (a Deployment and five ConfigMaps), a staging
and a production overlay (production pins an image tag), and a Flux `Kustomization` per cluster
with a `targetNamespace` and an inline variable. Every object but the Deployment carries a
`${color}` token, which is the expensive case for substitution.

Two changes are replayed against it:

- **Value edit:** one ConfigMap value in one app's base.
- **Deployer edit:** a change to the file that declares every app's `Kustomization` of one
  cluster.

The repository grows and the change does not. Any column that grows with the repository is work
the change does not call for.

```bash
DEPGRAPH_MEASURE=1 go test ./internal/depgraph -run TestMeasureGraph -v
go test ./internal/depgraph/ -run '^$' -bench 'BenchmarkApply/graph-after/incremental' -cpuprofile cpu.out
go tool pprof -top -cum cpu.out
```

The numbers below come from a 16-core devcontainer with nothing else running. The one-core rows
use `GOMAXPROCS=1`, which is closer to a controller under a CPU limit. Update times are the median
of five runs. `Update` in the tables is what is now `(*Graph).Apply`.

## Results

| Apps | Files | Nodes | Edges | Build | Retained heap | Update, value edit | Update, deployer edit | Allocated per update | Settle | Today's check, whole tree | Today's check, one app |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 98 | 548 | 1,358 | 61 ms | 1.4 MB | 11 ms | 11 ms | 10 MB | 8 µs | 85 ms | 4 ms |
| 50 | 458 | 2,628 | 6,558 | 260 ms | 6.3 MB | 34 ms | 48 ms | 33 MB | 12 µs | 754 ms | 5 ms |
| 200 | 1,808 | 10,428 | 26,058 | 1.06 s | 25.1 MB | 130 ms | 199 ms | 122 MB | 15 µs | 8.2 s | 4 ms |
| 200, one core | 1,808 | 10,428 | 26,058 | 1.38 s | 25.2 MB | 174 ms | 255 ms | 122 MB | 16 µs | 11.1 s | 4 ms |

Reading the table:

- **Walking is free.** `Reach` and `Settle` visit only what a change reaches: microseconds at
  every size. The cost is in keeping the graph current, not in asking it questions.
- **An update grows linearly with the repository.** From 10 to 200 apps the value edit goes from
  11 to 130 ms while the change stays one line.
- **Garbage dominates memory.** An update allocates 122 MB to keep 25 MB; on one core the
  collector's share shows in the gap between the 16-core and one-core rows.

## The profile round

Before commit `0d657690`, the value edit at 200 apps took 643 ms. The expectation was that renders
were the cost. A CPU profile showed otherwise: the two builds the change reached took 32 of the
643 ms.

| At 200 apps | Before | After | Before, one core | After, one core |
| --- | --- | --- | --- | --- |
| Build | 2.0 s | 1.06 s | 2.76 s | 1.38 s |
| Update, value edit | 643 ms | 130 ms | 832 ms | 174 ms |
| Update, deployer edit | 736 ms | 199 ms | 964 ms | 255 ms |
| Allocated per update | 447 MB | 122 MB | 447 MB | 122 MB |
| Retained heap | 19.4 MB | 25.1 MB | 19.5 MB | 25.2 MB |

What the profile found, and what changed:

- **Deployers took three quarters of an update (483 of 643 ms).** Two causes:
  - Resolving a deployer's reference scanned every object of the tree. With 400 deployers that is
    quadratic. Objects are now indexed by kind and name (`builder.named`); the namespace check,
    the nearest-candidate scoring and the tie-break are unchanged.
  - Every applied object was written out as YAML three times for Flux substitution. An object
    with no `$` is now never written out (`holdsDollar`), and one with a `$` once.
- **Every file was parsed again.** `Update` now takes over a file's parsed documents when its
  bytes are unchanged (`parsedFile`, keyed by a digest of the bytes).
- **Deployer transforms were computed again.** What a transform makes of an object depends only
  on the object and the transform's settings, so `Update` takes it over keyed by both: the
  object's content digest and `transform.key`. A fault (`transform-key-without-vars`) drops the
  variables from that key, and the described scenarios catch it.
- **Every build rendered three times.** Recording which files kustomize reads used a render of its
  own; the plain render now records them (`TreeRenderer.RenderRecorded`). A build that reads none
  of the kustomizations the dye rewrites skips the dyed render, which could attribute nothing.

Why this reuse is safe: renders are the only thing `Update` takes over on the graph's word that
the change does not reach them, so a missed dependency still shows as `Update` differing from
`New` (`TestUpdateMatchesNew`, and the same check in every scenario, generated sequence and corpus
mutation). Parsed files and transforms are keyed by content, so they are the same whatever the
graph says and cannot hide a dependency. The retained heap grows by what they keep (19 to 25 MB).

## Where an update spends its time now

On one core, the 174 ms value edit at 200 apps breaks down roughly as:

| Stage | Cost | Proportional to |
| --- | --- | --- |
| The analyzer parsing every kustomization and planning the dye (`NewTreeRenderer`) | ~40 ms | every kustomization |
| Parsing the kustomizations again and drawing the build nodes and read edges (`addBuilds`) | ~35 ms | every kustomization |
| Rendering the two reached builds, and drawing every reused build again (`render`) | ~40 ms | every build |
| Drawing what each deployer applies (`addDeployers`) | ~45 ms | every applied object |
| Sorting the edges and indexing them twice (`sort.Slice`, `reindex`) | ~25 ms | every edge |

No hot spot is left. Every row is a pass over the whole tree: `Update` is `New` with three caches
underneath. `ChangedNodes` adds one more whole-tree pass, because it compares two complete file
lists byte by byte.

The design reason is the check: an update that draws everything again is trivially comparable with
`New`. That comparison stays the correctness test; it does not need to be the implementation.

## Against today's write path

`VerifyBatchRenders` in
[render_verify.go](../../../internal/manifestanalyzer/render_verify.go) runs on every flush that
routes a write through a kustomization. It renders every render target of the `GitTarget`'s folder
before and after the write. `renderRoot` writes the whole scan into a fresh filesystem and parses
it again for every root, so the check grows with the square of the folder:

- **The whole repository as one `GitTarget`:** 8.2 s at 200 apps (11.1 s on one core), against
  the graph's 130 ms update.
- **One app's folder as the `GitTarget`:** 4 ms, against 130 ms for the graph of the whole
  repository. A folder of plain files pays nothing today.

The comparison covers only the render check, on synthetic trees, not a complete flush. Today's
flush also repeats work the graph would hold once:

- `scanRenderScope` walks the folder and follows `resources` and `patches` by hand. It runs in
  `planBatch`, in the footprint index, in the layout rescan of `refresh.go`, and twice per
  resync.
- `BuildStoreFromScan` builds a `ManifestStore` for each of those scans.
- The footprint index goes stale on every commit the worker makes, and is built again.
- `planCandidate` writes the whole tree into a scratch directory to plan one window.

The conclusion for production: **with whole-graph updates, a narrow `GitTarget` in a large
repository pays more than today for every commit.** Keeping the graph off the write path avoids
that, but the decision taken is the opposite: the graph leads, so its update must stop growing
with the repository.

## What a flat update needs

A flat update replaces each whole-tree pass above with work keyed by what changed. The pieces,
in the order an update runs them:

### 1. A file view that comes from Git, not from file lists

The worker's repository already knows which files changed between two trees: `object.DiffTree`
compares tree hashes and skips every subtree whose hash is equal. That is proportional to the
changed paths and the depth of the tree, not its size. The graph keeps a view `path -> blob hash`,
and reads content from the object store only for a file it parses or renders.

`(*Graph).ChangedNodes(changes)` and `(*Graph).Apply(changes)` already take the changed files
only, each with its new content; the graph keeps its tree. What is left is to carry blob hashes
instead of contents, and read the content of a file only when a fragment parses or renders it.
The node semantics stay: changed documents by identity, file nodes for added or removed files and
for identity changes, `dir/` membership nodes and `dir/**` subtree nodes for every ancestor.

### 2. Fragments that own what they draw

Every node, edge, gap, fingerprint and cache entry belongs to exactly one fragment:

| Fragment | Key | Owns | Inputs it records |
| --- | --- | --- | --- |
| File | path | file node, document nodes, `contains` edges, document digests, its entries in the kind/name index | its blob hash |
| Build | build directory (or directory plus appended components) | build node, `reads` edges, rendered nodes, provenance and attribution edges, recorded reads, cross-object features | every file and directory kustomize recorded reading, including failed probes |
| Deployer instance | entry chain | deployer nodes, applied nodes, transforms, `applies`, `supplies`, `controls-discovery` edges, gaps | the documents and rendered objects it read, every kind/name lookup it made (hit or miss), directory listings, the options it was bound under |
| Target | `GitTarget` name | target node, membership edges | the target's path and ignore rules |
| Derived | none | unconsumed-file gaps, entry promotions | computed from the reverse index on demand |

A shared edge (two fragments drawing the same `from`, `to`, `kind`, `evidence`) is reference
counted: dropping one owner does not drop the edge.

### 3. An input index and a worklist

Each fragment's recorded inputs go into a reverse index: path, directory, or kind/name key to the
fragments that read it. An update then runs:

1. Replace the file fragments of the changed paths. Their document identities and digests are the
   new facts.
2. Invalidate every fragment whose inputs contain a changed path, a changed directory listing, or
   a kind/name key whose candidates changed. A lookup that missed is an input too: adding a
   nearer `GitRepository` can rebind a deployer that had no edge to the new object.
3. Rebuild the invalidated build fragments. Compare their outputs with the old ones: identities
   and digests of the rendered objects. Unchanged outputs stop the propagation here, as `Settle`
   does.
4. Rebuild the invalidated deployer instances, and any instance whose consumed outputs changed.
   A rendered deployer can create or remove an entry, so the set of instances is recomputed from
   the changed builds only, and repeated until no new instance or build appears.
5. Patch adjacency (`out`, `in`) for the removed and added edges of the replaced fragments, and
   publish the result.

A cycle, an input the fragment could not record, or a structural change wider than a threshold
(the self URLs, the set of deployer kinds) falls back to a fresh build. That stays correct; it is
only slower.

### 4. A renderer that updates instead of starting over

`NewTreeRenderer` parses every kustomization and writes the whole tree into an in-memory
filesystem, twice (plain and dyed). An incremental renderer needs:

- parsed kustomizations kept per path and blob hash, replaced only for changed files;
- the set of builds and render targets kept as a directory index with an "included by" relation,
  updated for changed kustomizations only (today `renderTargets` walks every kustomization);
- the prepared filesystems updated by writing and removing the changed files, instead of
  prepared again;
- the dye plan invalidated only for builds whose kustomizations carry `images:` or `replicas:`.

The renderer is not safe for concurrent use. That is fine: only the branch worker touches it.

### 5. No sort on the update path

The edges are sorted so that exports and test comparisons are deterministic. Sorting belongs in
the export and in the comparison with `New`, not in every update.

## Targets to hold the incremental builder to

Wall-clock targets are fragile in CI. The flatness check is better expressed as counts, which are
deterministic. `(*Graph).Work` counts what an update parses, renders and transforms, and
`TestApply_WorkDoesNotGrowWithTheRepository` already holds those counts flat at 10 and 100 apps
(200 and 2,000 with `DEPGRAPH_MEASURE=1`):

- **Value edit in one app:** one file parsed, the app's two overlays rendered (the base is
  included, not a root), and the changed object transformed once per cluster that applies it.
- **Deployer edit** (one `Kustomization` among all of a cluster's, in one file): the file parsed
  once, the cluster root that renders it rendered once, and only what that deployer applies
  transformed.
- **A new file in one app:** the file parsed, the app's two overlays rendered, the new object
  transformed once per cluster.

- **Equality:** after every update, in every scenario, generated sequence and corpus mutation, the
  incremental graph equals `New` over the same tree: nodes, edges, fingerprints and gaps.

What is not flat yet is drawing: `Apply` draws every node and edge again. Once drawing is by
pieces, the nodes and edges an update draws join these counts.

Timing rows stay in `TestMeasureGraph` as information. The expectation, not yet measured: a value
edit in single-digit milliseconds at both sizes, dominated by the reached renders.

## Still to measure

- **A complete flush,** today's against a graph-backed one, for a narrow and a whole-repository
  `GitTarget`: scan, plan, verification and commit together.
- **A fresh build at 2,000 and 20,000 files.** It runs once per worker start, before the first
  decision.
- **Retained and peak heap with several branch workers,** with the before, current and candidate
  views a decision holds at once, and the collector's pauses.
- **Queue latency:** an update runs on the worker's goroutine, so its time is time every later
  event waits.
