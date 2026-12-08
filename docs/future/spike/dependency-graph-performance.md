# Spike 2.0 performance: what an update costs

Status: measurements of 2026-12-06, after drawing by pieces (step 0 of
[the dependency graph in production](../dependency-graph-in-production.md)). It belongs to
[Spike 2.0](../spike-2-0-dependency-graph.md).

## The answer

The production plan keeps one graph per branch worker in memory and brings it up to date at
every commit the worker makes or pulls. That is affordable only if an update costs what the
change calls for, not what the repository holds.

It does now. A value edit in one app takes 4 ms at 10, 50 and 200 apps, and allocates 5 to 6 MB.
Before drawing by pieces it took 11, 34 and 130 ms, because every update drew the whole graph
again. Most of what is left is rendering the two overlays the edit reaches.

What still grows with the repository is what a change reaches, not the update: an edit to the
file that declares every deployer of a cluster renders that cluster's root again, and the root's
build is as large as the cluster.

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

Each update starts from the graph the update before left, as a worker's do: the edit is applied,
timed, and undone. The median of five runs is reported.

```bash
DEPGRAPH_MEASURE=1 go test ./internal/depgraph -run TestMeasureGraph -v
go test ./internal/depgraph/ -run '^$' -bench 'BenchmarkApply/graph-after/incremental' -cpuprofile cpu.out
go tool pprof -top -cum -focus='Graph..Apply' cpu.out
```

The numbers come from a 16-core devcontainer with nothing else running.

## Results

| Apps | Files | Nodes | Edges | Build | Retained heap | Update, value edit | Update, deployer edit | Allocated per update | Settle | Check before step 2, whole tree | Check before step 2, one app |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 98 | 548 | 1,522 | 70 ms | 3.4 MB | 4 ms | 5 ms | 5 MB | 12 µs | 71 ms | 5 ms |
| 50 | 458 | 2,628 | 7,362 | 337 ms | 16.1 MB | 4 ms | 15 ms | 5 MB | 17 µs | 648 ms | 4 ms |
| 200 | 1,808 | 10,428 | 29,262 | 1.35 s | 69.9 MB | 4 ms | 69 ms | 6 MB | 38 µs | 7.7 s | 4 ms |
| 222 | 2,006 | 11,572 | 32,474 | 1.53 s | 73.1 MB | 5 ms | 82 ms | 6 MB | 24 µs | not run | 4 ms |
| 2,222 | 20,006 | 115,572 | 324,474 | 26.6 s | 732 MB | 10 ms | 5.3 s | 17 MB | 53 µs | not run | 5 ms |

The 10 to 200 rows were measured before two fixes, the 222 and 2,222 rows after them (see
[memory](#memory)). The whole-tree check before step 2 grows with the square of the folder and is
not run past 200 apps.

Before drawing by pieces, at 200 apps: a value edit took 130 ms, a deployer edit 199 ms, an update
allocated 122 MB, and the graph retained 25 MB.

Reading the table:

- **A value edit is flat.** It parses one file, renders the app's two overlays and transforms the
  ConfigMap once per cluster; everything else is taken over from the graph before. About 85% of
  its time is the two renders.
- **A deployer edit costs what it reaches.** It renders the cluster root again, which holds every
  app's `Kustomization`; every other piece it takes over. The rendered objects of the root are
  compared one by one, and only the changed one is drawn again.
- **Retained memory nearly tripled.** The graph now keeps what an update takes over: the drawing
  of every piece with the inputs it read, the index from each input to its readers, edges in
  persistent maps (each edge sits in its drawing, in the out and in lists of its ends, and in the
  count of its owners), and the renderer with its prepared filesystems. A heap profile at 200 apps
  attributes about a third to the parsed objects and the files' content, and most of the rest to
  edges and their indexes.

## Memory

`TestMeasureBuildMemory` builds the graph once, and three times at once, as three branch workers
starting together do. `DEPGRAPH_MEASURE_APPS=222,2222` runs the 2,000 and 20,000 file repositories.

| Files | Builds at a time | Build | Retained heap | Allocated | Peak heap | GC pause, total |
| --- | --- | --- | --- | --- | --- | --- |
| 2,006 | 1 | 1.6 s | 73 MB | 2.1 GB | 143 MB | 6 ms |
| 2,006 | 3 | 2.2 s | 219 MB | 6.2 GB | 411 MB | 16 ms |
| 4,004 | 1 | 3.3 s | 146 MB | 4.4 GB | 284 MB | 9 ms |
| 8,000 | 1 | 7.7 s | 292 MB | 9.4 GB | 560 MB | 10 ms |
| 20,006 | 1 | 26.9 s | 732 MB | 27.8 GB | 1,451 MB | 12 ms |
| 20,006 | 3 | 39.3 s | 2,197 MB | 83.4 GB | 4,168 MB | 24 ms |

On one core (`GOMAXPROCS=1`), a 20,006 file build takes 49 s and peaks at 1,964 MB. With the soft
limit a 1 GiB container gets (`GOMEMLIMIT=921MiB`), it takes 100 s and still peaks at 1,181 MB.

What this says:

- **Retained memory is linear: about 37 KB per file,** per branch worker that holds the graph.
- **The peak is about twice what is retained** while a graph is built, and builds started together
  add up.
- **A build allocates about 1.1 MB per file**, a little more per file as the repository grows. It is
  garbage, collected in short pauses, but it is the collector's work on a CPU-limited controller.

Two fixes came out of these measurements. Retained memory grew with the square of a file declaring
one deployer per app: every deployer recorded as an input the list of every document in its file.
A drawing now keeps a long input value as its digest. And every new edge copied its node's whole
edge list, so a node with an edge per app (a cluster root) cost the square of the apps in
allocation; an update now inserts in place into a list it made itself. Before the fixes, 8,000
files retained 443 MB and allocated 12.8 GB, and 20,000 files did not build in a 12 GiB container.

[The worker's view](../../../internal/git/tree_view_measure_test.go) on the path production takes,
built from a Git repository's objects and index. The tree is the one above without substitution:
each cluster declares the `GitRepository` its `Kustomization`s name, at the worker's own URL, so
every deployer is bound and builds.

| Files | First view | Retained heap | Edit caught up | Index unchanged | Scan of one app |
| --- | --- | --- | --- | --- | --- |
| 2,006 | 1.4 s | 70 MB | 6 ms | 1 ms | 173 µs |
| 20,006 | 25.1 s | 708 MB | 34 ms | 13 ms | 1.4 ms |

Comparing the index with the view and listing a folder's files still scan the whole tree: 13 ms and
about 1 ms at 20,000 files.

## How an update takes pieces over

[drawing.go](../../../internal/depgraph/drawing.go) and
[engine.go](../../../internal/depgraph/engine.go) hold the mechanism:

- **Pieces own what they draw.** Every node, edge, gap and fingerprint belongs to the drawing of
  one piece: a file, one document, a kustomization, a build, one rendered object, a deployer
  instance, one object it applies, a `GitTarget`, and the derived routing and gaps. The graph is
  the union of the drawings in use; a node or edge two pieces draw stays while one of them does.
- **Pieces record their inputs.** Each drawing records every input it read as a token with the
  value it saw: a file's content or presence, the documents of a file, an object's content, the
  candidates of a reference by kind and name (found or not), a directory's files, what a build
  renders, what a parent deployer hands a child. An update marks the tokens a change touches,
  draws again the pieces that read one whose value changed, and takes the rest over.
- **Phases order the inputs.** Files, then kustomizations, then builds, then deployers, then what
  is derived: each phase finishes what the next one reads, so a value is final when it is read.
- **Persistent maps share the rest.** The graph is held in hash array mapped tries
  ([pmap.go](../../../internal/depgraph/pmap.go)): an update copies the path to what it changes,
  and the graph before stays readable on another goroutine.
- **The renderer is patched, not built again.** `TreeRenderer.Update` parses again only the
  kustomizations a change touches (and those reading a touched file as a patch), keeps each
  kustomization's dye, and writes the changed files into its prepared filesystems. A lineage of
  graphs shares one renderer: an update from the graph it renders takes it over, and an update
  from any other graph builds its own.
- **Content comes from blobs on demand.** A change can name a blob instead of carrying bytes; the
  blob is then the file's identity, and the graph reads only the files a change adds or edits.

`New` is an update from the empty graph, so a fresh build and an incremental one run the same code
and differ only in what they find to take over.

## What still costs more than a change reaches

- **A counterfactual render writes the whole tree.** A build with components a deployer appends,
  and the dye that traces which of several documents of one file became an object, build a fresh
  filesystem. Neither runs on a value edit in the measured repository.
- **A few deployer readers scan the tree.** A deployer applying a folder without a kustomization,
  a directory source, a chart and image automation list the files under their folder by scanning
  every file. They run only when such a deployer is drawn again.
- **A branch builds its own renderer.** The second of two candidates built from the same graph
  builds a renderer over the whole tree. The worker moves along one lineage, so this happens when
  a planned commit is dropped.

## Against the write path before step 2

`VerifyBatchRenders` in
[render_verify.go](../../../internal/manifestanalyzer/render_verify.go) runs on every flush that
routes a write through a kustomization. Before step 2 it rendered every render target of the
`GitTarget`'s folder before and after the write, and wrote the whole scan into a fresh filesystem
for every root, so it grew with the square of the folder: 7.7 s for the whole repository as one
`GitTarget` at 200 apps, 4 ms for one app's folder. Since step 2 it compares the roots `Settle`
reaches and the roots that render an intent, from the renders the view and the candidate hold;
`TestMeasureGraph` times the answer to a gap, every root of the folder through one renderer per
tree, which the columns above predate. The graph's update is 4 ms either way. The comparison covers
only the render check, not a complete flush, which also walks and scans the folder several times
([the plan, step 1](../dependency-graph-in-production.md#step-1-the-worker-owns-the-graph-and-the-writer-reads-through-it)).

## Targets the tests hold

Wall-clock targets are fragile in CI. `TestApply_WorkDoesNotGrowWithTheRepository` holds counts
instead, at 10 and 100 apps (200 and 2,000 with `DEPGRAPH_MEASURE=1`): the files an update parses,
the builds it renders and the objects it transforms are pinned for a value edit, a deployer edit
and a new file, and the nodes and edges it draws are equal at both sizes. After every update in
every scenario, generated sequence and corpus mutation, the graph equals `New` over the same tree.

## Window admission

Window admission plans every open window in memory over the worker's view, with its candidate and
what it reaches (`planTouch`), once per new revision of the checkout: the cost is one plan per open
window per commit. `TestMeasureWindowPlan`
([window_touch_measure_test.go](../../../internal/git/window_touch_measure_test.go)) measures one
window's plan for a `GitTarget` of 100 resources, inside repositories of 0 and 222 apps
(`DEPGRAPH_MEASURE=1`, 16 cores):

| Apps around | Layout of the 100 resources | One window's plan | Of which the candidate and reach | Pairs checked, 20 windows |
| --- | --- | --- | --- | --- |
| 0 | plain files | 4.6 ms | 0.24 ms | 0.10 ms |
| 0 | one kustomization | 16.8 ms | 12.1 ms | 0.14 ms |
| 222 | plain files | 3.8 ms | 0.05 ms | 0.09 ms |
| 222 | one kustomization | 16.2 ms | 11.3 ms | 0.13 ms |

The plan itself is the writer's scan and plan of the folder, a few milliseconds for 100 files.
Under a kustomization the candidate renders the build again, which is most of the cost. Neither
grows with the repository around the folder. Twenty open windows after a commit cost 80 ms in plain
files and 330 ms under one kustomization of 100 resources, on the worker goroutine. A window is
planned again only when the checkout's revision moved since its last plan.

## An incoming commit

A push a Git host reports while the branch is busy is fetched without a reset and inspected
(step 5 of [the plan](../dependency-graph-in-production.md#step-5-incoming-commits-and-appliers)):
the move is read from the repository's objects, its two sides are drawn as candidates of the
checkout's view, `Settle` says what it reaches, and `Incoming` judges every applier the claims
observe. `TestMeasureCheckoutView` measures it on the path production takes, over a Git repository
of 222 and 2,222 apps with every staging `Kustomization` held by a claim, for a pushed value edit in
one app's base; `TestMeasureGraph` measures the graph's part alone (`DEPGRAPH_MEASURE=1
DEPGRAPH_MEASURE_APPS=222,2222`, 16 cores):

| Apps | Files | Read the move | Inspect | Of which `Incoming` | Appliers affected | One window checked |
| --- | --- | --- | --- | --- | --- | --- |
| 222 | 2,006 | 25 ms | 6 ms | 0.4 ms | 1 | 4 µs |
| 2,222 | 20,006 | 196 ms | 19 ms | 5.7 ms | 1 | 7 µs |

| Apps | Appliers | Candidate | `Settle` | `Incoming` | Scope of the affected applier |
| --- | --- | --- | --- | --- | --- |
| 222 | 222 | 5.3 ms | 13 µs | 0.7 ms | 19 nodes |
| 2,222 | 2,222 | 8.5 ms | 21 µs | 11 ms | 19 nodes |

The inspection costs what an update costs, plus a binding per applier: `Incoming` binds each
observed applier in the tree before and after the move, which grows with the number of appliers
and stays in milliseconds at 2,222. Checking an open window against the inspection is a set lookup.
Reading the move is the diff of the two commits' trees, on a repository whose objects are all loose,
as a fresh commit leaves them; it is the one part that grows with the repository.

The first measurement of the inspection found a quadratic in step 4's binding: every update looked
each observed applier's key up in the whole list (`appliersNamed`), as did each deployer's binding.
With 2,000 appliers that was about 200 ms an update, and a candidate took 332 ms at 2,222 apps. The
appliers are indexed by key once per update now.

## Still to measure

- **A complete flush,** today's against a graph-backed one, for a narrow and a whole-repository
  `GitTarget`: scan, plan, verification and commit together.
- **The before, current and candidate views a decision holds at once,** in a running worker.
- **Queue latency in a running worker:** an update runs on the worker's goroutine, so its time is
  time every later event waits. `git_view_update_duration_seconds` records it per update; no
  figures from a running cluster are collected yet.
