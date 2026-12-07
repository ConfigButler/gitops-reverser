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

| Apps | Files | Nodes | Edges | Build | Retained heap | Update, value edit | Update, deployer edit | Allocated per update | Settle | Today's check, whole tree | Today's check, one app |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 98 | 548 | 1,522 | 70 ms | 3.4 MB | 4 ms | 5 ms | 5 MB | 12 µs | 71 ms | 5 ms |
| 50 | 458 | 2,628 | 7,362 | 337 ms | 16.1 MB | 4 ms | 15 ms | 5 MB | 17 µs | 648 ms | 4 ms |
| 200 | 1,808 | 10,428 | 29,262 | 1.35 s | 69.9 MB | 4 ms | 69 ms | 6 MB | 38 µs | 7.7 s | 4 ms |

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

## Against today's write path

`VerifyBatchRenders` in
[render_verify.go](../../../internal/manifestanalyzer/render_verify.go) runs on every flush that
routes a write through a kustomization. It renders every render target of the `GitTarget`'s folder
before and after the write, and writes the whole scan into a fresh filesystem for every root, so
it grows with the square of the folder: 7.7 s for the whole repository as one `GitTarget` at 200
apps, 4 ms for one app's folder. The graph's update is 4 ms either way. The comparison covers
only the render check, not a complete flush, which also walks and scans the folder several times
([the plan, step 1](../dependency-graph-in-production.md#step-1-the-worker-owns-the-graph-and-the-writer-reads-through-it)).

## Targets the tests hold

Wall-clock targets are fragile in CI. `TestApply_WorkDoesNotGrowWithTheRepository` holds counts
instead, at 10 and 100 apps (200 and 2,000 with `DEPGRAPH_MEASURE=1`): the files an update parses,
the builds it renders and the objects it transforms are pinned for a value edit, a deployer edit
and a new file, and the nodes and edges it draws are equal at both sizes. After every update in
every scenario, generated sequence and corpus mutation, the graph equals `New` over the same tree.

## Still to measure

- **A complete flush,** today's against a graph-backed one, for a narrow and a whole-repository
  `GitTarget`: scan, plan, verification and commit together.
- **A fresh build at 2,000 and 20,000 files.** It runs once per worker start, before the first
  decision.
- **Retained and peak heap with several branch workers,** with the before, current and candidate
  views a decision holds at once, and the collector's pauses.
- **Queue latency:** an update runs on the worker's goroutine, so its time is time every later
  event waits.
