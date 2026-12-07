# The dependency graph in production

Status, 2026-12-07: steps 0, 1, 3, 4, 5 and 6 are built; step 2 is not. Neither pull request is
ready to merge. #526 (steps 1 and 2) still needs step 2, two items of step 1 and four review
findings, two of them in the write boundary. #527 (steps 3 to 6) has its two confirmed step 5
defects fixed, a suspected one and two new graph findings open, and no automated review: the pull
request holds more files than the review bot reads. [Before the merges](#before-the-merges)
lists every open item, and [after the merges](#after-the-merges) the follow-ups.

The package is [internal/depgraph](../../internal/depgraph/graph.go). Its API, rules and evidence
are described in [Spike 2.0](spike-2-0-dependency-graph.md), and its costs in
[the performance document](spike/dependency-graph-performance.md).

## The short answer

Several parts of the operator each answered a piece of one question, "what does this change
reach?", with their own approximation: a path-prefix footprint, a hand-followed read scope, two
per-folder fan-in signals, a hand-listed set of generator inputs, a render of every root by the
store and again by verification, a token heuristic, and "everything" for a push. The plan makes the
dependency graph the one place that answers it, kept in memory per branch worker and updated by the
pieces each change reaches. Each step puts the graph in charge of one decision and deletes the
approximation it replaces in the same pull request. Tests decide whether a step is ready, not a
period of running both.

The end state: no production code outside the graph decides what a change reaches, which files a
build reads, which roots read a file, or what an applier applies, and only the graph's renderer
renders. One model is left outside it until step 2 lands: verification still renders every root of
a `GitTarget` with `renderRoot`.

What the graph does not replace are the policies over its answers (the write jail, the fan-in
refusal, placement, same-object serialization, `concurrency: Serial`, CommitRequest holds, apply
barriers, withheld fields and the replay after a rejected push) and observations of the cluster
(field-manager ownership, the objects that apply a `GitRepository`). The policies stay and ask the
graph. An observation a decision needs becomes an input to the graph.

## Where it stands

| Step | What the graph decides | State | Pull request |
| --- | --- | --- | --- |
| 0 | Nothing yet: the graph updates by pieces | Merged | #523 |
| 1 | The writer's reads, the store's builds, fan-in | Built; two items open | #526 |
| 2 | Which roots verification compares | Not built | #526 |
| 3 | Which windows depend on each other | Built | #527 |
| 4 | Which deployers an applier binds | Built | #527 |
| 5 | Which windows and appliers an incoming commit reaches | Built; findings open | #527 |
| 6 | What a deployer substitutes, for the token fence | Built | #527 |

Pull request #527 is stacked on #526. CI is green on #526 at its last code commit; #527's last
code commit (6fafb5ce, the step 5 fixes) is in CI.

## Before the merges

### #526: the write path

1. **Build step 2**, as [specified below](#step-2-verification-through-settle). Until it lands,
   `VerifyBatchRenders` renders every root of the `GitTarget` once per write with `renderRoot`, the
   cost that grows with the square of the folder.
2. **Finish step 1:**
   - Keep the `ManifestStore` on the view, keyed by the blob hashes of its scope, so a write whose
     scope did not change does not build the store again.
   - Record the time of every view update as a metric. An update runs on the worker goroutine, so
     its time is time later events wait.
3. **Fix the four open review findings:**
   - **The fan-in query misses a build's own kustomization file**
     ([queries.go](../../internal/depgraph/queries.go), `RenderRootsReading`). When one root reads a
     shared base and a sibling root that also reads it fails, the reverse walk checks the base's
     folder and declared resources but not the base's own `kustomization.yaml`. That file then has
     a proven fan-in of one, and an edit to its `images:` entry passes the fan-in refusal. Count
     every visited build's kustomization file among the files a failing root may read.
   - **A build may read a file under an ignored folder**
     ([tree_view.go](../../internal/git/tree_view.go), `renderScopeResult.ignored`). With
     `.gittargetignore` holding `scratch/` and then `!scratch/cm.yaml`, the file's own path matches
     the negation, so a build that reads it is accepted, while the scan never reads it. A file is
     ignored when any folder above it under the ignore file's base is, as `underSkippedDir` decides.
   - **A file the graph cannot hold is called foreign before the ignore rules are asked**
     (`tree_view.go`, the `unheld` entries of a scan). A staged `app/old\notes.txt` refuses the
     `GitTarget` even when `.gittargetignore` holds `*.txt`. Apply the ignore rules first.
   - **The worker-view measurements build no Flux `Kustomization`**
     ([tree_view_measure_test.go](../../internal/git/tree_view_measure_test.go), `measureTree`). The
     tree declares a `Kustomization` per app and cluster with `sourceRef: flux-system`, and no
     `GitRepository` of that name, so every deployer the measurement does not bind is a gap that is
     never built. The worker-view table (first view 22.8 s, 480 MB retained at 20,002 files) and the
     inspection costs of step 5 therefore leave out per-deployer builds. The graph package's own
     measurements declare the `GitRepository` and are not affected. Add it, with the worker's self
     URL, and measure again.

### #527: windows and appliers

Both step 5 defects the review found are fixed, each with its reproduction as a worker test in
[incoming_test.go](../../internal/git/incoming_test.go), and both shapes are in both models. Each
lost the same guarantee: a window is spared from an apply only when the apply cannot overwrite what
the window holds.

- **A flush looks again at a spared window when the publication changes the tree**
  ([applier_claim.go](../../internal/git/applier_claim.go), `recheckSpared`). A rejected publication
  replays onto a commit from outside, which can put a spared window's object in what the apply of
  the new tip overwrites. The flush records the checkout's resets when it looks at the spared
  windows, and looks again, for every due applier, whenever a reset happened since. It looks only
  then, or for an applier newly due, so the spared windows are not planned again on every wake.
- **A flush reads what the applier applied last**
  ([incoming.go](../../internal/git/incoming.go), `flushScopeOf`). A pruning apply deletes what the
  applier applied last and the new tip no longer holds, whichever commits came between. The flush's
  scope of an applier is what it applies in the checkout's view, together with what it applies in
  the commit its last operation applied, read as a candidate of the view from the diff between that
  commit and `HEAD`. An applied revision that is empty, or a commit the checkout does not hold (one
  seen only advertised, the clone being shallow), makes the scope everything, and every window
  closes. This replaces the fix the review proposed, which took the move's first tree as the tree
  before: that tree is what the applier applied only when it applied exactly that commit.

Open items:

1. **Suspected, needs a test: an apply that lands a revision the flush did not check.** A spared
   window's edits were decided before the flush's mark, so they are not in `flushEdits`, and an
   apply that lands over them is not withheld. If a commit from outside lands between the send and
   the applier's reconcile and widens its scope, nothing looks at the spared window again. Recording
   the spared windows' edits for the flush is not enough on its own: `flushEdits` is keyed by
   `GitTarget`, and an attempt records only its own applier's `GitTarget`s, so an apply of another
   folder's applier that overwrites a spared window's object would still not be withheld.
2. **A window that creates an object a commit from outside adds elsewhere** (graph, step 3 and step
   5). A window that creates `team-b/extra` touches its own new file and the object's `event:` node;
   a commit that adds the same object at another path touches that path's `doc:` node. Nothing joins
   the two, so the graph skips the commit, and the window commits a create where the writer would
   now edit the pushed document. The window pair model finds it once its alphabet holds a create of
   an object an incoming commit adds. Give a commit's touch the identities of the objects its changed
   documents hold, and compare them with the window's objects.
3. **The window pair model fails past 200 scenarios** at this branch's tip, before the fixes above:
   at 400, seeds 217, 291, 304, 331 and 354. In all five the inspection does not affect an applier
   whose deployment the commits change (`web` in 217 and 331, `frontend` in the others). In seed 331
   the graph also leaves two web windows open that the reference closes. A draw with a local commit
   that deletes `web/two` beside a move that changes it fails the same way, which points at a
   reference that ignores the local commit; each seed still needs a look before that is assumed.
4. **What the flush reads of an applier's last apply is what this worker asked for.** The applied
   revision comes from the operations the worker requested, recorded on the claim. Until one
   succeeds, after a start or a failure, every flush of that applier closes every window. An apply
   the applier made on its own interval, of a commit between that revision and the tip, is not read:
   an object it applied that both that revision and the tip lack is pruned unseen. Reading the
   applier's own `status.lastAppliedRevision` would close both.
5. **The worker's reference model pushes no removal from outside.** The prune shape reaches it only
   through a delete of the worker's own, published after the last apply. Removals from outside
   expose model gaps first (a no-op write of a removed object, a kustomization entry after a
   removal); the worker tests and the window pair model, which reaches the shape in every run, pin
   it meanwhile.
6. **Review.** The review bot skips #527: 125 files, over its limit of 100. Steps 3, 4 and 6 have
   had no review beyond their author's. Review them by hand before the merge, or split the pull
   request.

### Order

Pull request #526 merges first, and #527 is then rebased onto `main`. Fixing the defects of #527
does not wait for #526.

## After the merges

- **Source ignores.** source-controller leaves `**/.sops.yaml` out of an artifact by default
  (`sourceignore.ExcludeExtra`), and a `GitRepository`'s `spec.ignore` or a `.sourceignore` file can
  change what it leaves out. Neither the graph nor the output model reads source ignores, so a
  `.sops.yaml` in a folder Flux generates a kustomization for is a document Flux cannot decode, the
  generated build is a gap, and an encrypted `GitTarget` applied that way gets the coarse answer of
  every step. Model the defaults, `.sourceignore` and the `spec.ignore` of a `GitRepository` the
  tree declares, in the output model first, then in the graph. A `GitRepository` the tree does not
  declare stays a cluster input, and a gap. The step 5 e2e spec encrypts nothing until then.
- **A no-op edit committed over a commit from outside.** This is older than these pull requests. The
  worker refuses to replay a write that changes nothing onto a newer remote commit, but a write
  decided while the checkout lagged a push, and first committed after a fetch, commits its stale
  value over the push. The worker's reference model mirrors this behavior today, which records the
  bug but does not show it is safe. Fix it in its own pull request, move the reference model to the
  intended behavior, and keep a regression case.
- **A memory budget per worker.** Retained memory is about 37 KB per file, and a build peaks at
  about twice that. A 20,000-file repository does not fit a 1 GiB pod: with `GOMEMLIMIT=921MiB` its
  build peaks at 1,181 MB. Three workers starting together on it peak at 4.2 GB. Set a budget per
  worker from these figures, and stagger fresh builds.
- **A deployer edit at 20,000 files takes 5.3 s** on the worker goroutine: it renders the cluster
  root again, and every event waits for it.
- **Comparing the index with the view is linear** in the index: 11 ms at 20,000 files, at every
  catch-up, even when nothing changed.
- **`planCandidate` has no production caller.** It builds a whole graph from its files, without
  the worker's options. Move it to the tests that use it.
- **The onboarding scan** (`reachedResourceFilesFrom` in
  [scan_repo.go](../../internal/manifestanalyzer/scan_repo.go)) serves the repository discovery
  command, not the operator, and still walks kustomizations on its own.
- **Edit destinations:** where an edit to a base that two or more roots read should go instead of
  being refused ([edit destinations](spike/dependency-graph-edit-destinations.md)).
- **A generated ConfigMap's input** (`configMapGenerator`) keeps the old token fence: the graph has
  no document for a generated object to ask about.
- **Substitution observed from a cluster:** a `substituteFrom` source stays outside the supported
  subset.

## Decisions

1. **The graph leads, with no shadow phase and no feature flag.** Where the graph answers a
   dependency question, the code that approximated the answer goes in the same pull request.
   Running both would put two implementations on the write path for evidence that cannot decide
   the question: agreement with today's conservative answer does not prove a selective answer
   safe. The evidence that can decide it (the output model, the window model, the faults) runs
   before the merge.
2. **One graph per branch worker, in memory, updated by pieces.** A graph is immutable: an update
   returns a new one that shares what the change left alone, and costs what the change reaches, not
   what the repository holds. A value edit takes 4 to 10 ms from 10 to 2,222 apps
   ([measurements](spike/dependency-graph-performance.md#results)).
3. **The view is the tree the next commit records, caught up on demand.** The worker's view is its
   index, compared by blob with the graph it holds whenever a decision asks for it, so no
   transition needs a hook and a forgotten transition cannot leave a stale view. The graph's options
   (the worker's `GitTarget`s, its self URLs and the observed appliers) are given at every catch-up;
   a change of them redraws only what they decide. A Git-only update never makes an unobserved
   cluster input known.
4. **Trees change the graph; events change intent.** A live event updates a window's plan. The
   graph moves only when a tree is staged, committed or fetched. A planned write is a candidate
   graph of its own.
5. **The writer reads the tree through the graph, and a window's touch is its plan.** Planning a
   window is an in-memory operation over the view, and its output is the exact set of files and
   documents the commit will change. One definition of what a window touches replaces a mapping
   from events to nodes that would have to agree with planning.
6. **A gap is an answer.** Where the graph runs out of evidence it says so, and that one decision
   takes its coarsest answer: serialize, compare every root of the `GitTarget`, close every
   window, affect every applier. The coarsest answer comes from the same code over the same view,
   with the touch or the root set widened; no old function is kept for it. A shape the graph does
   not model costs precision, never correctness.
7. **Only the worker goroutine builds, updates and renders.** `TreeRenderer` is not safe for
   concurrent use and does not need to be. A finished graph is immutable, so a published view may
   be read on another goroutine; a query that renders goes through the worker's queue.
8. **One renderer.** The view's `TreeRenderer` is the only code that runs kustomize on the write
   path once step 2 lands.
9. **Two pull requests**, split where the graph's inputs change: #526 (steps 1 and 2) has Git as its
   only input; #527 (steps 3 to 6) brings the inputs from the cluster. Step 3 moved to #527: step 5
   needs its touch sets, and between the merges the footprint rules decide admission over step 1's
   view. Two pull requests and not one, so a failure in one half does not hold the other for every
   30-minute CI round.

## The graph in the worker

### The view

[tree_view.go](../../internal/git/tree_view.go) holds the view: the graph of one tree, the tree's
symlinks and submodules (links, never content), and the files whose Git path the graph cannot hold
(a path with a backslash).

`checkoutView` makes the view of the checkout's index, which holds `HEAD`'s tree and whatever a
write has staged since: a folder's bootstrap files, another folder's flush in the same write. It
walks the index entries, hands the graph every file whose blob differs from the one it holds (and
every file it holds that the index no longer does), and applies them as one update. The graph reads
a changed file's content from the object store by its blob. A merge conflict in the index is an
error. After a commit, `takeCommittedView` installs the graph the write already built, so the next
catch-up starts from it and the renderer is not built again.

The view is built from scratch on the worker goroutine before the worker's first decision. Nothing
is persisted; restart recovery stays in memory.

### Candidates

`Graph.Candidate` applies a plan's files to a view and leaves the renderer with the view, so twenty
open windows do not build twenty renderers. A window's touch, the check before commit, a
re-entering object and an incoming commit each use a candidate.

An incoming commit is read over the checkout's view, not over a view of the remote's tree: each
side of the move is a candidate of the checkout's view with the move's paths as that side holds
them. Windows are planned over the checkout too, so their touches and the move's name the same
nodes.

### One invariant

**Whenever a decision uses the graph, the view's tree is the tree the decision is about.** For a
decision on the checkout that is the index; for a planned write it is the candidate; for an
incoming commit it is each side of the move. The catch-up compares the whole index at every call,
so the invariant holds without a hook per transition.

### Updating by pieces

Built in step 0 ([how an update takes pieces over](spike/dependency-graph-performance.md#how-an-update-takes-pieces-over)):

- **Input:** the changed paths, each with its new content or the blob that holds it (`FileChange`).
  A change to the blob a file already holds is no change.
- **Pieces:** a file, one document, a kustomization, a build, one rendered object, a deployer
  instance, one object it applies, a `GitTarget`, and the derived routing and gaps each own what
  they draw. A node or edge two pieces draw stays while one of them does.
- **Inputs:** each piece records the tokens it read with the values it saw, a lookup that missed
  included. An update draws again the pieces that read a token whose value changed.
- **Renderer:** `TreeRenderer.Update` parses again only the kustomizations a change touches and
  patches its prepared filesystems.
- **Options:** `WithOptions` draws again what the `GitTarget`s, self URLs or appliers decide.
- **No sort on update.** `Nodes`, `Edges` and `Gaps` sort when a caller exports them.

`New` is an update from the empty graph, so the reference and the incremental path share one
builder.

## The steps

Each step is one commit or a few, and passes `task lint` and `task test` on its own, so a pull
request reads step by step. A green e2e run in CI gates each pull request.

### Step 0: finish the package

Merged (#523).

- **Drawing by pieces**, with recorded inputs, persistent maps and the renderer patched in place.
- **Content on demand:** a `FileChange` names a blob instead of carrying bytes, and `Empty(opts)` is
  the graph a caller applies a Git tree's entries to. A blob that could not be read is a gap at its
  file, and a change naming it again reads it again.
- **An options delta:** `WithOptions`, which also hands the graph a new reader.
- **References that do not depend on run order:** a lookup by kind and name resolves among the
  documents and the objects render targets produce, never among what a deployer renders for itself.
- **A flatness test:** the nodes and edges an update draws are equal at 10 and 100 apps for a value
  edit, a deployer edit and a new file.
- **A race test:** reading a graph while `Apply` builds the next one leaves the first unchanged.

Gate, met: `Apply` equals `New` after every commit of the 82 described scenarios, of 2,000 generated
sequences and of the 1,941 corpus mutations; the output model covers every changed output; all 39
faults are caught.

### Step 1: the worker owns the graph, and the writer reads through it

Built (#526). Open: the store kept on the view and the update latency metric
([before the merges](#526-the-write-path)).

Delivered:

- **The worker's view is its index** ([the view](#the-view)).
- **The scan comes from the view.** `scanRenderScope` lists the files under `spec.path` from the
  view, classified by `ClassifyEntry` as before, and adds what the folder's builds read outside it,
  as kustomize recorded it. The builds are those the store renders: the folder's own render targets,
  which the view holds when they are render targets of the tree, and builds made once otherwise (a
  folder under a base another folder's overlay reads).
- **One renderer for the store.** The `ManifestStore` takes its builds through `WithBuilds`, from
  the view's renderer, anchored at `renderBase`. A re-entering object (`stagedRender`) builds over a
  candidate.
- **Fan-in from the graph.** `fanInPrecondition` asks `RenderRootsReading` over the whole tree,
  before the batch and in the tree the batch would commit, so a kustomization the batch creates or an
  entry it adds counts. An incomplete answer counts as more than one. It is incomplete only when a
  failing root may read the file: its kustomizations name the file or a folder it will be in, one of
  them cannot be parsed, or one names a generator, transformer or validator configuration or a Helm
  chart, whose own reads the graph does not list. A plain rule (any failing root anywhere) would
  refuse every write in a repository holding one remote base.
- **A build that reads an ignored file fails**, naming it: the scan leaves out what
  `.gittargetignore` excludes, and the store's builds read the whole tree, so they must agree. The
  graph still holds the ignored file's content, so a build that reads it counts as a reader; "never
  read" means never scanned, planned or written.
- **Image names are attributed per build**, from the `images:` entries of the kustomizations the
  build reads, so a rename chain in another folder no longer stops this folder's attribution.
- **Memory linear in the repository.** Measuring 2,000 and 20,000 files found two quadratics: a long
  input value kept whole (now its digest), and an edge list copied for every new edge (now inserted
  in place). Before the fixes 20,000 files did not build in 12 GiB.
- **The manager keeps its heap under 90% of the container's memory limit** (`GOMEMLIMIT`, from the
  downward API).

Deleted: the read-scope walk and its disk helpers (`resolveReadScope`, `reachableTargets`,
`scanWorktreeSubtree`, `loadWorktreeGitTargetIgnore`), the hand-listed references
`KustomizationBuildRefs` and `KustomizationGeneratorInputs`, both fan-in signals
(`ReachedByMultipleRenderRoots` with `renderRootFanIn`, and `OverridesAmbiguousAt`), the render loop
of `renderChains`, `manifestanalyzer/render_scope.go`, and the scratch directory of
`planCandidate`.

Kept: `AttachGeneratorInputs`, which decides which read file is a generator input from the store's
own model of its generators (the entries the writer writes through); and the ambiguity diagnostic,
which says the store routes no edit through two disagreeing chains, a fact about routing rather
than a fan-in count.

Behavior change: the fan-in count sees render roots in every `GitTarget`. A base that two or more
render roots read, wherever they are, is no longer edited in place. A base one overlay elsewhere
reads keeps a fan-in of one and is edited through. A reference that escapes the repository, goes
through a symlink or names a remote base is refused by the failing build, not by a walk.

### Step 2: verification through `Settle`

Not built. Part of #526.

Adds:

- `renderPrecondition` builds the candidate from the plan's files and calls
  `Settle(changed, view, candidate)`. The roots to compare are the union of two sets: the roots that
  render an object a governed write intent names, and the roots that render a reached object.
  `compareRoot` compares those roots' renders, which both graphs already hold, against the write
  intents.
- The intent-bearing roots are compared even when `Settle` stops early. An unchanged render is
  exactly what an overlay that shadows the edited field produces: the commit changes nothing the
  cluster sees, and today's check refuses it because the intended value is not in the render.
  Selecting roots from reached objects alone would let that write through. An intent whose object
  no root renders keeps today's refusal.
- A gap reached compares every root of the `GitTarget`, as today, still from the graphs' renders.

Deletes:

- The loop over every render target in `VerifyBatchRenders`
  ([render_verify.go](../../internal/manifestanalyzer/render_verify.go)) and its `renderRoot` calls,
  which parse and write the whole scan once per root
  ([measurements](spike/dependency-graph-performance.md#against-todays-write-path)).
- `renderRoot` in [kustomize_render.go](../../internal/manifestanalyzer/kustomize_render.go).
  `RenderedView`, its only other caller and used only by the window pair tests, moves to those tests
  and renders through a `TreeRenderer`.

Gate: the `render_verify` unit tests with the new inputs; every governed write intent is found in a
compared root; the corpus coverage test shows every output a mutation changes is in a compared root;
a scenario where an overlay shadows the edited field is refused, with `Settle` reaching nothing past
the unchanged render.

### Step 3: window admission from the graph

Built (#527).

Delivered:

- **One definition of what a write touches** ([window_touch.go](../../internal/git/window_touch.go)).
  A window's touch is its plan, made in memory over the view as its commit makes it, the folder's
  missing bootstrap files included. It touches the nodes the plan changes, the identities of its
  events, and the documents and rendered objects of the objects they name, so a no-op intent still
  counts (#505). It reads its `GitTarget`. It reaches what `Settle` reaches from the changed nodes
  over the view and the plan's candidate. A directory's membership and subtree are reached, never
  touched: two writes that each add a file of their own change nothing in common.
- **Two windows are independent** when neither reaches what the other touches or reads. A node both
  change closes with `path_conflict`; a reach closes with `reaches`, and the log names the chain
  `Explain` gives; a gap closes with `reach_unknown`. Same-object serialization and
  `concurrency: Serial` apply first. Every plan is made before any window closes: the write alone,
  the write with each window it may join, and every open window planned on an older revision.
- **The check before commit** ([commit_plan_check.go](../../internal/git/commit_plan_check.go))
  plans the closing window again over the view of the tree its first commit is made on, and compares
  the files the commit stages with the files the plan changes, both ways. A difference refuses the
  commit, holds one window at a time from then on, and asks for a resync (`plan_fallback`).
- **A resync** touches every file and document of its `GitTarget`'s folder, reads its read scope and
  reaches its `GitTarget`. `closeWindowsBeforeResync` keeps open the windows of other `GitTarget`s
  that do not depend on it.
- **The coarse answers.** A write planned while the checkout does not hold every decided write, or
  that the writer refuses, takes a resync's touch of its folder and depends on every other window of
  its `GitTarget` (`reach_unknown`). A `GitTarget` or checkout that cannot be read depends on
  everything.
- **In the graph:** `Options.Targets` names the worker's `GitTarget`s; without them every file a
  `GitTarget` writes is a gap. A `GitTarget` reads its root `.gittargetignore` and the kustomization
  files at and under its folder, not its folder's membership. `NodesUnder` lists a folder's nodes,
  for a resync's touch.

Deleted: `footprint.go` (702 lines) and the proof half of
[window_admission.go](../../internal/git/window_admission.go) (147 lines: `reprove`,
`reproveWindows`, `extendedFootprint`, `windowsApartFromResync`, `overlapCloseReason`). The close
reasons `UnprovenFootprint` and `FootprintFallback` became `Reaches`, `ReachUnknown` and
`PlanFallback`.

Deviations, each with its reason:

- **A `GitTarget` does not read its folder's membership.** Were the folder an input of the
  `GitTarget`, which every window reads, each create and delete would depend on every window of its
  `GitTarget`, and two Deployments created in one folder (the concurrent-authors e2e flagship) would
  be serial. What changes how the writer reads the folder is the ignore file and the kustomizations,
  and the target reads exactly those.
- **A touch reads as well as touches.** Every window reads its `GitTarget`; were that a touch, any
  two windows of one `GitTarget` would close each other.
- **The coarse answer is the folder, not everything,** while the checkout does not hold every
  decided write: the writer refuses a write that escapes `spec.path`, and `GitTarget`s never nest.
- **The check compares paths, not bytes:** an encrypted file is new bytes on every write.
- **The chain is in the log line, not on the `CommitWindow`.**

Gate, met: the window pair model ([window_pair_model_test.go](../../internal/git/window_pair_model_test.go))
asks the production query; at 200 scenarios it skips 677 of 855 pairs, none the reference calls
dependent, and all 241 sets of three or more windows it skips compose in every close order. The
cases of `window_admission_test.go` hold. The worker's reference model
([window_model_test.go](../../internal/git/window_model_test.go)) passes every profile. The
concurrent-authors e2e overlay spec expects `Reaches`. Planning costs 4 ms per open window per
commit for 100 resources in plain files and 16 ms under one kustomization, whatever the size of the
repository ([measurements](spike/dependency-graph-performance.md#window-admission)).

### Step 4: the applier binding is checked

Built (#527).

Delivered:

- **Observed appliers are an option of the graph** (`Options.Appliers`), listed at each catch-up
  ([applier_binding.go](../../internal/git/applier_binding.go)): the applier each claim of the
  branch's `GitTarget`s holds, when the claim observed it applying this repository and branch, and
  every object a `FluxClaim` lists in `status.source.alsoAppliedBy`, which no claim holds.
- **An applier binds the deployers the tree declares for it** by kind, namespace and name, and by the
  path the claim observed (`status.source.path`, new on both claims). A bound deployer reads this
  tree whatever URL its source spells. `Bind` is incomplete when the tree declares no deployer for
  the applier or a bound deployer carries a gap.
- **The binding is checked.** `AppliesFolder` says whether an applier applies what a `GitTarget`
  writes. A proven no makes `ApplierClaimReady` `False`, reason `PathNotApplied`, stalled, naming the
  deployers that do apply the folder; an unknown answer leaves the condition as the cluster checks
  set it, with the reason in its message.
- **References without the nearest candidate.** A reference resolves to its one candidate, to the one
  in the deployer's deployment context, or to any of several of equal content. Any other choice is a
  gap, with every candidate an input.

Deleted: the nearest-candidate choice of `objectRef` (`sharedDirDepth`, 20 lines).

Deviations, each with its reason:

- **The claims publish the path:** the common Flux layout declares `flux-system/apps` once per
  cluster root, so kind, namespace and name alone would bind every declaration of the name.
- **No new condition type:** a wrong folder is stalled for the same reason a wrong branch is.
- **The deployment context replaces lookup by kind and name,** which made every per-cluster
  `GitRepository` ambiguous. Over the corpus it costs a little precision (exact `Reach` answers from
  323 to 317 of 1,941 mutations) and misses nothing.

Gate, met: scenarios in [applier-bindings](../../internal/depgraph/testdata/scenarios/applier-bindings)
for a claim naming the wrong `Kustomization`, a renamed one, one the tree does not hold, an unheld
applier of the same `GitRepository`, two clusters told apart by path and a source under another URL,
and in `flux-bootstrap` for a source two clusters declare differently. Five faults, each caught.

### Step 5: incoming commits and appliers

Built (#527). The two defects the review found are fixed; findings open
([before the merges](#527-windows-and-appliers)).

Delivered:

- **Inspection without a reset** ([incoming.go](../../internal/git/incoming.go)). A push notice on a
  busy branch fetches the remote's objects and records where the branch is, without resetting the
  worktree or its local commits. Every observation of a commit the worker did not push records a
  move, from the tip observed before it to the new one, so the worker's own unpushed commits are in
  no move. Moves observed one after another are one delta, so a coalesced push notice is one delta.
- **Affected appliers from the graph** ([depgraph/incoming.go](../../internal/depgraph/incoming.go)).
  An applier a claim holds is affected when the delta reaches a deployer it binds, before the move
  or after it; an applier no claim holds is affected by every move; one the graph cannot bind is
  affected, with everything as its scope. `ApplyScope` is everything an affected applier applies on
  both sides, by object identity, with the documents and rendered objects that produce it.
- **Scoped closes.** A push notice closes a window when an affected applier's apply overwrites what
  it writes, or when the delta reaches what the window touches or reads. The other windows stay
  open, and the log says so (`PushSparesWindow`).
- **Scoped reasons and flushes.** `takeReasons` leaves a `ForeignCommit` pending for the affected
  appliers only. `flushed` closes the windows the due appliers' applies overwrite, in the checkout's
  view and in the commit each applied last (`flushScopeOf`); a spared window is looked at again,
  once, for an applier that comes due later in the same flush, and for every due applier after a
  reset of the checkout (`recheckSpared`).
- **A cost found by the measurement:** step 4 looked every observed applier up in the whole list, at
  every update and every binding. The appliers are now indexed by key once per update (332 ms to
  8.5 ms for a candidate at 2,222 appliers).
- **What stays coarse.** A failed fetch, a move whose side the worker never fetched (fetches are
  shallow), a delta that reaches a gap, a link changed, an applier the tree does not declare, and a
  worker holding one window at a time close every window and affect every applier. A branch with no
  applier closes nothing.

Deleted: the close-every-window loop of `closeWindowForPushHint`, the branch-wide `ForeignCommit`
of `takeReasons`, the close-every-window call of `flushed`, and the busy push notice that only set a
flag: 32 lines of code.

Deviations, each with its reason:

- **The delta is read over the checkout's view** ([candidates](#candidates)). Where a local commit
  and the delta change one file, the delta's side replaces the local change, so both count as
  changed: wider, never narrower.
- **Base trust stays as it was after the inspection fetch.** Invalidating it would turn the next
  commit into a fetch and reset, a second publication flow; the push, rejected, replays onto the
  move, as before. A flag (`checkoutLags`) tells the refresher to reset an idle branch at once.
- **A window meets a scope by what it writes, not by what its change reaches.** An apply overwrites
  live objects, and a window's live edits are of the objects it writes. Matching its reach would make
  every create in a folder Flux generates a kustomization for meet the scope, since the set's
  membership reaches every object of the set.
- **The graph says what an applier applies; the claims say which applier.** The worker maps a claim
  to its observed applier (`observedApplierOf`).

Gate, met; the open findings are listed [before the merges](#527-windows-and-appliers):

- The window pair model with incoming commits
  (`TestWindowPairGraph_IncomingCommitsCloseTheWindowsTheirAppliersOverwrite`), over a tree with a
  shared applier and an unheld one, a pending local commit in about half the scenarios and two
  commits seen as one in half: at 200 scenarios the reference closes 309 of 685 windows, the graph
  393, and it spares 292. The reference shares nothing with the graph. Each scenario also checks the
  flush that follows when the publication finds the move: over the replayed checkout and the tree
  before the move, every window an affected applier's apply overwrites or prunes closes. Every run
  must reach a pruned window (6 at the default 32 scenarios); leaving out the tree applied last
  fails 6 of them. A move that widens what an applier applies over a window has no floor: inside
  one folder it means a window creating an object the move adds, which hits open item 2.
- The worker's reference model, two-target profile: the applier is declared in the tree and applies
  team-a's folder, or the whole repository on even seeds, and pushes are reported through the queue.
  It reads the tree the applier applied last, which is unreadable while the commit was seen only
  advertised, and looks again at the spared windows after a replay. Three seeds in twelve start with
  a push nobody reports that adds a spared window's object while the flush waits for a retry: the
  flush must close that window. 100 seeds pass; the other profiles pass at 60. Without the second
  look, seeds 3 and 7 fail; without the tree applied last, seed 6 fails.
- Worker tests over a real Git server ([incoming_test.go](../../internal/git/incoming_test.go)), ten
  cases, among them the review's two reproductions, an applier whose last apply is not known, and one
  that last applied an older commit.
- e2e ([incoming_commits_e2e_test.go](../../test/e2e/incoming_commits_e2e_test.go)): a push to
  team-a's folder closes alice's window with `ForeignCommit`, asks team-a's `Kustomization` alone,
  and leaves bob's window in team-b's folder open.
- Three faults, each caught by
  [incoming-commit-and-its-appliers](../../internal/depgraph/testdata/scenarios/applier-bindings/incoming-commit-and-its-appliers.txtar).
  Every described scenario also checks each changed output against the output model.
- One inspection costs 6 ms at 222 apps and 19 ms at 2,222, plus reading the move from the repository
  (24 ms and 228 ms with every object loose)
  ([measurements](spike/dependency-graph-performance.md#an-incoming-commit)). These figures are to be
  measured again with the fixture fix of #526.

### Step 6: substitution from the graph

Built (#527).

Delivered:

- **What a deployer lands, per document.** `AppliedOf` lists, for one document, the object each
  deployer applies of it, with the deployer's namespace and substitution. It is `Predicted` when the
  tree alone decides that object: every variable it reads is set inline (or no source supplies
  variables), the substitution is known to run or not, the deployer rewrites nothing the graph does
  not compute (`patches`, `images`, `commonMetadata`, a name prefix), and no gap feeds it, up the
  chain of deployers. An object an Argo CD manifest generation applies is not predicted.
- **The fence asks it** ([substitution_fence.go](../../internal/git/substitution_fence.go)). A live
  value equal to the prediction is the substitution: no divergence, and Git keeps `${...}`. A live
  value that differs from the prediction too is refused by name. Without a prediction, the old
  refusal stands.
- **`substituteFrom` stays a cluster input.** A token a source fills keeps the old refusal.

Deleted: nothing. `RenderTokenDivergences` stays as the field comparison and gains a prediction
(`RenderTokenDivergencesPredicted`).

Gate, met: writer tests for an inline variable, an edit over it, a `substituteFrom` variable, a
disabled substitution and a folder no deployer substitutes. Every predicted object equals what the
output model deploys in every described scenario and corpus mutation. Two faults, each caught.

## Tests that decide a step

- **Equality.** After every update in every described scenario, generated sequence and corpus
  mutation, the incremental graph equals `New`: nodes, edges, fingerprints and gaps.
- **The output model.** Flux's own generator and substitution decide which outputs a change alters;
  `Reach` and `Settle` must cover each one. This catches a dependency both builders miss, so it stays
  separate from equality. It runs Flux's code, follows Argo CD's repo server, and shares no helper
  with the graph: tests that share the graph's assumptions pass with the graph's mistakes.
- **The window model.** Every set of windows the graph calls independent composes in every close
  order, and every window an incoming commit's appliers would overwrite closes: with shared
  appliers, local commits, coalesced push notices, and moves the publication discovers, where the
  flush must close what the apply prunes. A scope that grows waits for open item 2 of #527.
- **The worker's reference model.** Decides dependence in its own terms. Where it mirrors a known
  bug, the bug is listed [after the merges](#after-the-merges), not taken as safe.
- **Faults.** Every rule has a fault the tests catch.
- **Flatness.** Count-based and deterministic: the work an isolated edit does does not grow with the
  number of unrelated apps.
- **The existing suites.** Unit tests of the code a step replaces keep their cases where the behavior
  holds, and change their expectation where the step changes behavior on purpose. e2e runs
  unchanged except for the specs a step names.

## What went

Lines removed from production code, as the branches hold them:

| Code | Lines removed | Step |
| --- | --- | --- |
| `footprint.go` | 702, the whole file | 3 |
| The proof half of [window_admission.go](../../internal/git/window_admission.go) | 147 | 3 |
| [git/render_scope.go](../../internal/git/render_scope.go) | 246 (64 added) | 1 |
| [plan_flush.go](../../internal/git/plan_flush.go) | 90 (73 added) | 1 |
| `manifestanalyzer/render_scope.go` | 57, the whole file | 1 |
| [planned_candidate.go](../../internal/git/planned_candidate.go) | 29 (10 added) | 1 |
| [override_chain.go](../../internal/manifestanalyzer/override_chain.go) | 26 (21 added) | 1 |
| [generators.go](../../internal/manifestanalyzer/generators.go) | 21 | 1 |
| [overrides.go](../../internal/manifestanalyzer/overrides.go) | 19 | 1 |
| The nearest-candidate choice in `objectRef` | 20 | 4 |
| `closeWindowForPushHint` and the branch-wide reasons | 32 | 5 |
| The root loop of `VerifyBatchRenders`, and `renderRoot` | about 100, to come | 2 |

About 1,390 lines so far, and about 1,490 with step 2, against an estimate of 1,650: step 1 kept
`AttachGeneratorInputs`, which the estimate counted. The graph package holds about 8,300 lines of
production code, so the codebase grows. What shrinks is the number of models of the question, to
one once step 2 lands, and the number of windows and appliers serialized or disturbed without cause.

## Every model of the question

| Question | Answered before by | Answered now by | Step |
| --- | --- | --- | --- |
| Which files a `GitTarget`'s builds read | `resolveReadScope`, `reachableTargets`: `resources` and `patches` only | The builds' recorded reads, from the view | 1, done |
| Which files a generator reads | `KustomizationGeneratorInputs`, `generatorReadsOutside` | The build's recorded reads | 1, done |
| How many roots read a file | `ReachedByMultipleRenderRoots`, `renderRootFanIn`, `OverridesAmbiguousAt` | `RenderRootsReading` | 1, done; one finding open |
| What a root renders, for the store | `renderChains` | The view's `TreeRenderer` | 1, done |
| Which roots a write is checked in | Every root of the `GitTarget`, `renderRoot` per root | `Settle`, plus the roots that render an intent | 2, to build |
| What a window touches and reaches | `footprint`, `footprintIndex`, path prefixes | The plan's changed nodes, `Settle` | 3, done |
| Which windows a resync reaches | `windowsApartFromResync` | The read scope and `Reach` | 3, done |
| Which deployer a source reference names | Nearest candidate by directory | The claim's binding, and the deployment context | 4, done |
| What an incoming commit reaches | Everything | `Incoming` and `ApplyScope` over the move | 5, done; findings open |
| Which variable fills a token in a live field | Nothing: any difference at a token was refused | `AppliedOf` | 6, done |

What stays outside the graph, and why:

- **Which kustomizations are roots:** `renderRoots` and `renderTargets` in
  [override_chain.go](../../internal/manifestanalyzer/override_chain.go). The `TreeRenderer` decides
  its roots with them, so this is the graph's own definition, which the store and layout share.
- **Placement and layout:** `ResolveLayout`, `GoverningKustomization` and `bootstrapKustomization`
  decide where a new document goes. That is policy over the store, which the view supplies.
- **Write policies:** the write jail, the fan-in refusal, same-object serialization,
  `concurrency: Serial`, holds, barriers and withheld fields. They ask the graph.
- **Cluster observations:** field-manager ownership
  ([apply_ownership.go](../../internal/git/apply_ownership.go)) and the unheld appliers of a
  `GitRepository` ([flux_applied_by.go](../../internal/applier/flux_applied_by.go)). The second is
  a graph input (`Options.Appliers`).
- **The onboarding scan**, until its follow-up.

## Costs and budgets

The figures are in [the performance document](spike/dependency-graph-performance.md#results).

- **Update.** An isolated edit costs what it reaches: a value edit takes 4 to 10 ms from 10 to 2,222
  apps. An edit that reaches a cluster root renders the root again: 82 ms at 222 apps, 5.3 s at
  2,222. The count-based flatness test holds the first; the second is a follow-up.
- **Catch-up.** Comparing the index with the view takes 1 ms at 2,000 files and 11 ms at 20,000.
- **Fresh build.** Once per worker start, on the worker goroutine. In the graph package: 1.6 s at
  2,006 files and 27 s at 20,006; on one core 49 s, and 100 s under a 1 GiB container's soft limit.
- **Memory.** Retained memory is about 37 KB per file (73 MB at 2,006 files, 732 MB at 20,006), and a
  build peaks at about twice that. Builds started together add up: three at 20,006 files peak at
  4.2 GB. The event buffer's byte budget does not count graph memory; a budget per worker is a
  follow-up.
- **Queue latency.** An update runs on the worker goroutine, so its time is time later events wait.
  The metric is open (step 1).

## What the graph does not model

These are repository shapes, not code. No old function keeps running for them: the graph marks each
as a gap ([what is modeled](spike-2-0-dependency-graph.md#flux-and-argo-cd-what-is-modeled-and-what-is-assumed)),
and a change that reaches a gap gets the coarsest answer of the same query ([decision 6](#decisions)).

- Helm charts, Flux `ResourceSet`s, Argo CD config management plugins and Jsonnet, kustomize options
  other than components on an Argo CD source, `.argocd-source` overrides, `ApplicationSet`
  generators other than Git directories, a parent's Flux `patches` that may rewrite a child, remote
  bases, unbound sources, and files no reader reads.
- Source ignores: source-controller's default excludes, `.sourceignore` and `spec.ignore`. A
  `.sops.yaml` in a folder Flux generates a kustomization for is the case that matters today.
- Cluster and external inputs (`substituteFrom`, live Secrets, other repositories) until their
  observations are modeled. A Git update never makes them known.
- A repository with an Argo CD config management plugin falls back on every change: the plugin may
  read any file.

Over the layout corpus, half of all changes reach a gap. Each gap modeled later is precision gained,
never a correctness fix.

The graph models kustomize-controller with default options as `fluxcd/pkg/kustomize` v1.46 describes
it, and a listed subset of Argo CD. A controller option such as strict substitution, or an Argo CD
feature outside the subset, goes into the output model first, then into the graph.
