# The dependency graph in production: implementation plan

Status: plan, 2026-12-07. Step 0 is built: the package draws the graph by pieces, and an update
costs what its change reaches. Step 1 is built: the writer plans over the graph. Step 3 is built:
window admission asks the graph which windows depend on each other. Step 4 is built: deployers bind
to the appliers the claims observe. Step 5 is built: a commit arriving from the remote closes the
windows and asks the appliers it reaches. Step 6 is built: the token fence asks the graph what a
deployer substitutes. The package is [internal/depgraph](../../internal/depgraph/graph.go), with the
API, rules and evidence described in [Spike 2.0](spike-2-0-dependency-graph.md). Step 2 is to be
built.

## The short answer

Today several parts of the operator each answer a piece of one question, "what does this change
reach?", with their own approximation: a path-prefix footprint, a hand-followed read scope, two
per-folder fan-in signals, a hand-listed set of generator inputs, a render of every root by the
store and again by verification, a token heuristic, and "everything" for a push. The plan makes
the dependency graph the one place that answers it, kept in memory per branch worker and updated
by the pieces each change reaches. Each step puts the graph in charge of one decision and deletes
the approximation it replaces in the same pull request. Tests, not a period of running both,
decide whether a step is ready.

The end state: no production code outside the graph decides what a change reaches, which files a
build reads, which roots read a file, or what an applier applies, and only the graph's renderer
renders. [Every model of the question](#every-model-of-the-question) lists each piece of code
that answers it today and the step that removes it.

What the graph does not replace are the policies over its answers (the write jail, the fan-in
refusal, placement, same-object serialization, `concurrency: Serial`, CommitRequest holds, apply
barriers, withheld fields and the replay after a rejected push) and observations of the cluster
(field-manager ownership, the objects that apply a `GitRepository`). The policies stay and ask the
graph. An observation a decision needs becomes an input to the graph.

About 1,650 production lines go (see [what goes](#what-goes)), and every call site that walks or
renders a folder again stops doing so. The graph package is about 7,100 lines, so the codebase
grows. What shrinks is the number of models of the question, to one, and the number of windows and
appliers serialized or disturbed without cause.

## Decisions

1. **The graph leads, with no shadow phase and no feature flag.** Where the graph answers a
   dependency question, the code that approximated that answer goes in the same pull request.
   Running both would put two implementations on the write path for evidence that cannot decide
   the question: agreement with today's conservative answer does not prove a selective answer
   safe. The evidence that can (the output model, the window model, the faults) runs before merge.
2. **One graph per branch worker, in memory, updated by pieces.** A view is immutable: an update
   returns a new one that shares what the change left alone, and costs what the change reaches, not
   what the repository holds. With the graph on the write path from the first step,
   every commit pays for an update, so this was step 0 and not an optimization for later: a
   whole-graph update cost more than today's render check for a narrow `GitTarget`. A value edit
   now takes 4 ms at any size of repository
   ([measurements](spike/dependency-graph-performance.md#the-answer)).
3. **A view is identified by its Git tree and its interpretation inputs, and caught up on demand.**
   Every worker transition ends with the checkout on some tree. If a decision asks for the view of
   the tree it runs on, and the graph diffs from the tree it holds, no transition needs a hook, and
   a forgotten transition cannot leave a stale view. A rollback is a diff back to a tree the
   previous view already describes. The interpretation inputs are the `GitTarget`s, the self URLs
   and the applier bindings; a Git-only update never makes an unobserved cluster input known.
4. **Trees change the graph; events change intent.** A live event updates a window's plan. The
   graph moves only when a tree is committed or fetched. A planned write gets a candidate view of
   its own until its commit lands.
5. **The writer reads the tree through the graph, and a window's touch set is its plan.** No folder
   walk and no scratch directory: planning a window is an in-memory operation over the view the
   graph describes, and its output is the exact set of files and documents the commit will change.
   One definition of what a window touches replaces a mapping from events to nodes that would have
   to agree with planning.
6. **A gap is an answer.** Where the graph runs out of evidence it says so, and that one decision
   takes its coarsest answer: serialize, compare every root of the `GitTarget`, close every
   window. The coarsest answer is computed by the same code from the same view, with the touch set
   or the root set widened to everything; no old function is kept for it. A shape the graph does
   not model is unsupported precision, not a second system running beside the graph.
7. **Only the worker goroutine builds, updates and renders.** No asynchronous builds: with a single
   owner and incremental updates there is nothing to hand off. `TreeRenderer` is not safe for
   concurrent use, and does not need to be. A finished view is immutable, so a view the worker
   publishes may be read on another goroutine, as the
   [GUI queries](spike/dependency-graph-edit-destinations.md#graph-queries-for-a-gui) propose; a query
   that renders goes through the worker's queue.
8. **One renderer.** The view's `TreeRenderer` is the only code that runs kustomize on the write
   path. The `ManifestStore` asks it for the roots of its scope, verification compares the renders
   the views hold, and `renderRoot` goes.
9. **Two pull requests.** Steps 1 and 2 are one pull request, and steps 3 to 6 the other; see
   [pull requests](#pull-requests).

## The graph in the worker

### One view per tree

```go
// graphView is the dependency graph of one Git tree, as the worker interprets it. It is
// immutable: an update returns a new view that shares the fragments the change left alone.
type graphView struct {
    tree   plumbing.Hash   // the tree the view describes
    interp string          // digest of the GitTargets, self URLs and applier bindings it was built under
    graph  *depgraph.Graph
}
```

The branch worker's event loop holds the current view and the one before it. A decision calls
`l.view()`, which:

1. reads the tree of `HEAD`. A dirty worktree has no tree to name, and today's code already
   refuses to prove anything on one (`unknownEverywhere` while `worktreeDirty`); that stays.
2. returns the current view when its tree and interpretation digest match;
3. swaps in the previous view when that one matches, which is what a rollback or a refused replay
   produces;
4. otherwise diffs the current view's tree against `HEAD`'s with `object.DiffTree`, which skips
   every subtree whose hash is equal, and applies that delta;
5. applies an interpretation change as an options delta: a `GitTarget` added, removed or moved
   replaces target fragments; a change of self URLs or bindings rebuilds the deployer fragments.

The worker's other trees are views derived the same way and not installed:

- **Remote basis:** the tree of the last fetched remote tip. Incoming changes are the diff between
  the previous remote basis and a newly fetched one, which keeps the worker's own unpushed commits
  out of them.
- **Candidate:** a planned write. `Apply(delta)` applies the plan's buffers as a delta. The
  candidate answers verification and admission. When the commit lands, its tree is the
  candidate's tree, and the candidate becomes the current view without another diff. The graphs a
  worker builds share one renderer, which follows the lineage: a second candidate from the same
  view builds a renderer of its own.

The view is built from scratch on the worker goroutine before the worker's first decision. Restart
recovery stays in memory, as decided for the rest of the worker; nothing is persisted.

### One invariant instead of a hook per transition

**Whenever a decision uses the graph, the view's tree is the tree the decision is about.** For a
decision on the checkout that is `HEAD`'s tree; for an incoming commit it is the fetched tree; for a
candidate it is the planned tree. The worker tests drive every transition (commit, failed commit,
batch rollback, refused replay, push, rejected push, fetch and reset, force-push, deleted branch,
parent switch, idle refresh, configuration change, observation, worker replacement) and assert
this at each decision. Nothing is cached past the identity check.

### Updating by pieces

Built in step 0; [the performance document](spike/dependency-graph-performance.md#how-an-update-takes-pieces-over)
describes the mechanism and its cost. In short:

- **Input:** the changed paths, each with its new content or the blob that holds it (`FileChange`). A
  change to the blob a file already holds is no change; the graph reads the content of a changed
  file through `Options.Read`.
- **Pieces:** a file, one document, a kustomization, a build, one rendered object, a deployer
  instance, one object it applies, a `GitTarget`, and the derived routing and gaps each own what
  they draw. A node or edge two pieces draw stays while one of them does.
- **Inputs:** each piece records the tokens it read with the values it saw, a lookup that missed
  included. An update draws again the pieces that read a token whose value changed.
- **Renderer:** `TreeRenderer.Update` parses again only the kustomizations a change touches and
  patches its prepared filesystems.
- **Options:** `WithOptions` draws again what the `GitTarget`s or self URLs decide.
- **No sort on update.** `Nodes`, `Edges` and `Gaps` sort when a caller exports them.

`New` is an update from the empty graph, so the reference and the incremental path share one
builder. The tests that hold them equal are an update against a fresh build over the same tree.

## Implementation plan

Each step lists what it adds, what it deletes, and the tests that must pass. A step is one commit
or a few inside its [pull request](#pull-requests), and passes `task lint` and `task test` on its
own, so the pull request can be read step by step. A green e2e run in CI gates each pull request.

### Step 0: finish the package

Built (pull request #523). No production caller yet.

Delivered:

- **Drawing by pieces**, with recorded inputs, persistent maps and the renderer patched in place
  ([updating by pieces](#updating-by-pieces)). `Apply` keeps its signature.
- **Content on demand:** a `FileChange` names a blob instead of carrying bytes, and `Empty(opts)` is
  the graph a caller applies a Git tree's entries to. A blob that could not be read is a gap at
  its file, and a change naming it again reads it again.
- **An options delta:** `WithOptions`, which also hands the graph a new reader.
- **References that do not depend on run order:** a lookup by kind and name resolves among the
  documents and the objects render targets produce, never among what a deployer renders for
  itself. No golden changed.
- **Faults for the piece-wise builder:** a lookup that missed, a directory listing, a node or edge
  two pieces share, and an input that changed value. Each is caught by a described scenario.
  (Step 1 made the renderer decide per build whether it attributes image names, from the
  kustomizations the build reads, so that decision is no longer an input of every build.)
- **A flatness test on drawing:** the nodes and edges an update draws are equal at 10 and 100
  apps for a value edit, a deployer edit and a new file.
- **A race test:** reading a graph while `Apply` builds the next one leaves the first unchanged.

Gate, met: `Apply` equals `New` after every commit of the 82 described scenarios, of 2,000
generated sequences, and of the 1,941 corpus mutations; the output model covers every changed
output; all 39 faults are caught.

### Step 1: the worker owns the graph, and the writer reads through it

Built. This is the step that removes the repeated folder walks.

Delivered:

- **The worker's view is its index.** `checkoutView` ([tree_view.go](../../internal/git/tree_view.go))
  holds the graph of the tree the next commit records, and catches it up by the files whose blob
  differs from the index: no hook per transition, and a staged bootstrap file or another folder's
  flush in the same write is in it. A symlink or submodule is a link, never content.
- **The scan comes from the view.** `scanRenderScope` lists the files under `spec.path` from the
  view, classified by `ClassifyEntry` as before, and adds what the folder's builds read outside
  it, as kustomize recorded it. The builds are those the store renders: the folder's own render
  targets, which the view holds when they are render targets of the tree, and builds once
  otherwise (a folder under a base another folder's overlay reads).
- **One renderer.** The `ManifestStore` takes its builds through `WithBuilds`, from the view's
  renderer, anchored at `renderBase`. A re-entering object (`stagedRender`) builds over a candidate
  view, and a candidate (`planCandidate`) is planned over a view of its own, in memory.
- **Fan-in from the graph.** `fanInPrecondition` asks `RenderRootsReading` over the whole tree,
  before the batch and in the tree the batch would commit, so a kustomization the batch creates or
  an entry it adds counts. An incomplete answer counts as more than one. It is incomplete only when
  a failing root may read the file: its kustomizations name it or a folder it will be in, one of
  them cannot be parsed, or one of them names a generator, transformer or validator configuration
  or a Helm chart, whose own reads the graph does not list. A plain rule (any failing root
  anywhere) would have refused every write in a repository holding one remote base.
- **A build that reads an ignored file fails**, naming it: the scan leaves out what
  `.gittargetignore` excludes, and the store's builds read the whole tree, so they must agree.
  The graph still holds the ignored file's content, so a build that reads it counts as a reader;
  "never read" means never scanned, planned or written (the spec's §4 says so).
- **Image names are attributed per build.** Whether the dye may trace an `images:` entry's
  `newName` is decided from the entries of the kustomizations the build reads, so a rename chain
  in another folder no longer stops this folder's attribution.

Deleted: the read-scope walk and its disk helpers in `render_scope.go` and `plan_flush.go`
(`resolveReadScope`, `reachableTargets`, `scanWorktreeSubtree`, `loadWorktreeGitTargetIgnore`),
the hand-listed references `KustomizationBuildRefs` and `KustomizationGeneratorInputs`, both fan-in
signals (`ReachedByMultipleRenderRoots` with `renderRootFanIn`, and `OverridesAmbiguousAt`), the
render loop of `renderChains`, and the scratch directory of `planCandidate`.

Kept, unlike the earlier text: `AttachGeneratorInputs`, which decides which read file is a
generator input from the store's own model of its generators (the entries the writer writes
through), not from a second list; and the ambiguity diagnostic, which says the store routes no edit
through two disagreeing chains, a fact about routing rather than a fan-in count.

Behavior change: the fan-in count sees render roots in every `GitTarget`. A base inside one
target's folder that two or more render roots read, wherever they are, is no longer edited in
place, where today only the footprint's "unknown everywhere" keeps the two targets apart. A base
one overlay elsewhere reads keeps a fan-in of one, and is edited through. Where such an edit
should go instead is the subject of [edit destinations](spike/dependency-graph-edit-destinations.md).
A reference that escapes the repository, goes through a symlink or names a remote base is refused
by the failing build, not by the walk.

Not done yet, and needed before the pull request is ready: the store kept on the view by the blob
hashes of its scope, the update latency metric, and the fresh build measured at 20,000 files.

### Step 2: verification through `Settle`

Adds:

- `renderPrecondition` builds the candidate view from the plan's buffers and calls
  `Settle(changed, view, candidate)`. The roots to compare are the union of two sets: the roots
  that render an object a governed write intent names, and the roots that render a reached object.
  `compareRoot` compares those roots' renders, which both views already hold, against the write
  intents.
- The intent-bearing roots are compared even when `Settle` stops early. An unchanged render is
  exactly what an overlay that shadows the edited field produces: the commit changes nothing the
  cluster sees, and today's check refuses it because the intended value is not in the render.
  Selecting roots from reached objects alone would let that write through. An intent whose object
  no root renders keeps today's refusal.
- A gap reached compares every root of the `GitTarget`, as today, still from the views' renders.

Deletes:

- The loop over every render target in `VerifyBatchRenders`, and its `renderRoot` calls, which
  parse and write the whole scan once per root. This is the cost that grows with the square of
  the folder ([measurements](spike/dependency-graph-performance.md#against-todays-write-path)).
- `renderRoot` in [kustomize_render.go](../../internal/manifestanalyzer/kustomize_render.go), which
  has no caller left. `RenderedView`, used only by the window pair tests, moves to them and
  renders through a `TreeRenderer`.

Gate: the `render_verify` unit tests with the new inputs; every write intent that is governed
is found in a compared root; the corpus coverage test shows every output a mutation changes is
in a compared root; a scenario where an overlay shadows the edited field is refused, with `Settle`
reaching nothing past the unchanged render.

### Step 3: window admission from the graph

Built (pull request #527).

Delivered:

- **One definition of what a write touches** ([window_touch.go](../../internal/git/window_touch.go)).
  A window's touch is its plan, made in memory over the worker's view as its commit makes it, the
  folder's missing bootstrap files included. It touches the nodes the plan changes, the identities
  of its events, and the documents and rendered objects of the objects they name, so a no-op intent
  still counts (#505). It reads its `GitTarget`. It reaches what `Settle` reaches from the changed
  nodes over the view and the plan's candidate. A directory's membership and subtree are reached,
  never touched: two writes that each add a file of their own change nothing in common.
- **Two windows are independent** when neither reaches what the other touches or reads. A node
  both change closes with `path_conflict`; a reach closes with the new reason `reaches`, and the
  log names the chain `Explain` gives (`doc:team-a/deployment.yaml#Deployment.apps/web -produces->
  rendered:team-b|Deployment.apps|production|web`); a gap closes with `reach_unknown`. Same-object
  serialization and `concurrency: Serial` apply first, as before. Every plan is made before any
  window closes: the write alone, the write with each window it may join, and every open window
  whose plan is of an older revision.
- **The check before commit** plans the closing window again over the view of the tree its first
  commit is made on, and compares the files the commit stages with the files the plan changes, both
  ways. A difference refuses the commit, holds one window at a time from then on, and asks for a
  resync (`plan_fallback`, which replaces `footprint_fallback`).
- **A resync** touches every file and document of its `GitTarget`'s folder, reads its `ReadScope`,
  and reaches its `GitTarget`. `closeWindowsBeforeResync` keeps open the windows of other
  `GitTarget`s that do not depend on it.
- **A gap is an answer.** A write planned while the checkout does not hold every decided write, or
  that the writer refuses, takes the resync's touch of its folder, and depends on every other window
  of its `GitTarget` (`reach_unknown`). A `GitTarget` or checkout that cannot be read depends on
  everything.
- **The graph names the worker's `GitTarget`s** (`Options.Targets`), listed with the observed
  appliers. Without them every file a `GitTarget` writes is a gap: nothing is known to read it.
- **In the graph:** a `GitTarget` reads its root `.gittargetignore` and the kustomization files at
  and under its folder, which decide where the writer places and edits documents, and no longer the
  folder's membership. `Candidate` applies a plan and leaves the lineage's renderer with the view,
  so twenty windows' candidates do not build twenty renderers. `NodesUnder` is a folder's nodes,
  for a resync's touch. Two faults, each caught: a kustomization ignored by its `GitTarget`, and a
  folder's touch without its documents.

Deleted: `footprint.go` whole (702 lines: `footprint`,
`footprintIndex`, the per-target index, `generatorReadsOutside`, the staged-path check of
`proveBeforeCommit`), and the proof half of
[window_admission.go](../../internal/git/window_admission.go) (147 lines: `reprove`,
`reproveWindows`, `extendedFootprint`, `windowsApartFromResync`, `overlapCloseReason`): 849
lines. The check before commit is [commit_plan_check.go](../../internal/git/commit_plan_check.go)
(164 lines), written against a plan.

Deviations, each with its reason:

- **A `GitTarget` does not read its folder's membership.** The spike's window model drew an edge
  from the folder to the `GitTarget`, which every window reads, so each create and delete depended
  on every window of its `GitTarget`. Creating two Deployments in one folder, the concurrent-authors
  e2e flagship, would have been serial, where the footprint rules kept it apart. A file coming or
  going changes its own documents, which a window touches by name; what changes how the writer reads
  the folder is the ignore file and the kustomizations, and the target reads exactly those.
- **A touch reads as well as touches.** Every window reads its `GitTarget`; were that a touch, any
  two windows of one `GitTarget` would share it and close each other.
- **The coarsest answer is the folder, not everything,** while the checkout does not hold every
  decided write: the writer refuses a write that escapes `spec.path`, and `GitTarget`s never nest.
  Everything would close the windows of other `GitTarget`s that the footprint rules kept open.
- **The check compares paths, not bytes:** an encrypted type is new bytes on every write.
- **The chain is in the log line, not on the `CommitWindow`:** the record keeps its reason, and a
  `CommitRequest`'s message says what the reason means.

Gate, met:

- The window model ([window_pair_model_test.go](../../internal/git/window_pair_model_test.go))
  asks the production query, runs in the regular suite at 32 scenarios (16 before), and at 200
  (`DEPGRAPH_MODEL_SCENARIOS=200`) skips 677 of 855 pairs, none the reference calls dependent;
  all 241 sets of three or more windows it skips compose in every close order, and it skips 559 of
  685 incoming commits, none that influences the window.
- `window_admission_test.go` keeps its cases. Two documents of one file (G1), two files under one
  kustomization (G2), and an overlay beside a folder it does not read keep a window each; an overlay
  window and a window on the base it reads stay serialized, with `reaches` and the chain.
- The worker's reference model ([window_model_test.go](../../internal/git/window_model_test.go))
  decides dependence by the graph's rules in its own terms, and every profile passes. A replan that
  finds two open windows dependent is pinned by a unit test: the search meets it too rarely to
  require.
- The concurrent-authors e2e specs: the overlay spec expects `Reaches`; the others keep their
  expectations.
- Planning cost: 4 ms per open window per commit for 100 resources in plain files, 16 ms under one
  kustomization, whatever the size of the repository
  ([measurements](spike/dependency-graph-performance.md#window-admission)).

### Step 4: the applier binding is checked

Built (pull request #527).

Delivered:

- **Observed appliers are an option of the graph** (`Options.Appliers`). The worker lists them
  when it catches its view up ([applier_binding.go](../../internal/git/applier_binding.go)): the
  applier each claim of the branch's `GitTarget`s holds, when the claim observed it applying this
  repository and branch, and every object a `FluxClaim` lists in `status.source.alsoAppliedBy`,
  which no claim holds. A change of them redraws only the deployers of their names.
- **An applier binds the deployers the tree declares for it**, by kind, namespace and name, and by
  the path the claim observed (`status.source.path`, new on both claims). A bound deployer reads
  this tree whatever URL its source spells. `Bind` is an applier's apply scope, and is incomplete
  when the tree declares no deployer for it or a bound deployer carries a gap.
- **The binding is checked.** `AppliesFolder` says whether an applier applies what a `GitTarget`
  writes: what its content becomes reaches what the applier applies, or Flux generates the
  applier's build from a directory at or above the folder. A folder that only declares the
  deployer, or holds what it reads, does not count. A proven no makes `ApplierClaimReady`
  `False`, reason `PathNotApplied`, stalled, naming the deployers that do apply the folder; an
  unknown answer (an applier the tree does not declare, a gap, an empty folder) leaves the
  condition as the cluster checks set it, with the reason in its message.
- **References without the nearest candidate.** A reference resolves to its one candidate, to the
  one in the deployer's deployment context (its entry's render, or the file applied by hand), or
  to any of several of equal content. Any other choice is a gap, with every candidate an input.

Deleted: the nearest-candidate choice of `objectRef` (`sharedDirDepth`, about 20 lines). No
production code outside the graph decided a binding, so nothing else goes.

Deviations, each with its reason:

- **The claims publish the path.** The plan bound by the claims alone, but a claim names an
  applier by kind, namespace and name, and the common Flux layout declares `flux-system/apps` once
  per cluster root. Without the path the binding would be every declaration of the name.
- **No new condition type.** `ApplierClaimReady` already promised that the applier applies the
  `GitTarget`'s repository and branch; the folder is the same promise, and a wrong folder is
  stalled for the same reason a wrong branch is.
- **The deployment context replaces "lookup by kind and name".** Lookup alone made every
  per-cluster `GitRepository` ambiguous. The context rule is the output model's own; over the
  corpus it costs a little precision (exact `Reach` answers from 323 to 317 of 1,941 mutations,
  where copies of equal content now all read into the deployer) and misses nothing.
- **Unheld appliers are an input, and nothing consumes them yet.** "Affected by every push" is a
  question of step 5; `Bind` already reports one the tree does not declare as a gap.

Not done: substitution observations from a cluster stay outside the supported subset; a binding
says which deployer applies a folder, not what the cluster's `substituteFrom` sources hold.

Gate, met: scenarios in
[applier-bindings](../../internal/depgraph/testdata/scenarios/applier-bindings) for a claim
naming the wrong `Kustomization`, a renamed one, one the tree does not hold, an unheld applier of
the same `GitRepository`, two clusters told apart by path and a source under another URL, and in
`flux-bootstrap` for a source two clusters declare differently. Five faults, each caught.

### Step 5: incoming commits and appliers

Built (pull request #527).

Delivered:

- **Inspection without a reset** ([incoming.go](../../internal/git/incoming.go)). A push notice on a
  busy branch fetches the remote's objects (`fetchReasonInspection`) and records where the branch is,
  without resetting the worktree or its local commits. Every observation of a commit the worker did
  not push records a move, from the tip observed before it to the new one, so the worker's own
  unpushed commits are in no move. Moves observed one after another are one delta; a push of the
  worker's own between two keeps them apart. A coalesced push notice is therefore one delta.
- **The delta over the checkout's view.** Each side of the delta is the checkout's view with the
  delta's paths as that side holds them (`deltaTouch`), so the same inspection works whether the
  checkout is still before the move (a push notice) or already on it (a rejected push replayed, an
  idle refresh). It reaches what `Settle` reaches over the two sides.
- **Affected appliers from the graph** (`depgraph.Incoming`). An applier a claim holds is affected
  when the delta reaches a deployer it binds, in the tree before the move or after it; an applier
  no claim holds is affected by every move; one the graph cannot bind is affected, with everything
  as its scope. An affected applier's scope (`ApplyScope`) is everything it applies on both sides,
  by object identity, and the documents and rendered objects that produce it.
- **Scoped closes.** A push notice closes a window when an affected applier's apply overwrites
  what it holds (an object it writes, or a document or rendered object it changes, is in the scope),
  or when the delta reaches what the window touches or reads (`dependenceOf`). Every window is planned
  against the current revision first. The other windows stay open, and say so in the log
  (`PushSparesWindow`).
- **Scoped reasons.** The inbox keeps the moves with the pending `ForeignCommit`; `takeReasons`
  inspects them (one inspection per list of moves, shared with the push notice of the same wake) and
  leaves a `ForeignCommit` pending for the affected appliers only. `flushed` closes the windows whose
  edits the due appliers' applies overwrite; the windows it spares are looked at again, once, for an
  applier that comes due later in the same flush, and a window closed then has its edits recorded as
  the flush's, so an apply landing over them is withheld and repaired.
- **A step-4 cost found by the measurement.** Every update looked each observed applier's key up
  in the whole list of appliers (`appliersNamed`), and every deployer's binding did the same: with
  2,000 appliers an update spent about 200 ms there. The appliers are indexed by key once per update.
- **What stays coarse.** A failed fetch, a move whose side the worker never fetched (an advertisement
  whose reset failed: fetches are shallow), a delta that reaches a gap, a link changed, an applier the
  tree does not declare, and a worker holding one window at a time close every window and affect
  every applier, as before. A branch with no applier closes nothing, as before.

Deleted: the close-every-window loop of `closeWindowForPushHint`, the branch-wide `ForeignCommit`
distribution of `takeReasons`, the close-every-window call of `flushed`, and the busy push notice that
only set a flag: 32 lines of code (56 with comments and blank lines) in
[applier_claim.go](../../internal/git/applier_claim.go) and [refresh.go](../../internal/git/refresh.go).
[incoming.go](../../internal/git/incoming.go) (523 lines, about half of them comments) and
[depgraph/incoming.go](../../internal/depgraph/incoming.go) (195) replace them.

Deviations, each with its reason:

- **The delta is applied over the checkout's view, not over a view of the remote basis.** The
  windows are planned over the checkout, so their touches and the delta's name the same nodes, and a
  separate basis view would be a candidate of a candidate, which builds a renderer of its own. Where a
  local commit and the delta change one file, the delta's side replaces the local change, so both
  count as changed: wider, never narrower.
- **Base trust stays as it was after the inspection fetch.** Invalidating it would turn the next
  commit into a fetch and reset, a second publication flow; the push, rejected, replays onto the
  move, as before. A flag (`checkoutLags`) tells the refresher that the checkout lags the
  observation, so an idle branch resets at once.
- **The flush is scoped too, and per applier.** The plan named `flushed`; a window spared at the
  first call of a flush is looked at again only for an applier not looked at yet, so a flush that
  waits for its publication does not plan its spared windows again on every wake.
- **A window meets a scope by what it writes, not by what its change reaches.** An apply overwrites
  live objects, and a window's live edits are of the objects it writes. Matching its reach would make
  every create in a folder Flux generates a kustomization for meet the scope: the set's membership is
  forced, and reaches every object of the set. A dependence through the reach is the delta's question,
  which `dependenceOf` asks.
- **The graph says what an applier applies, the claims say which applier.** `Incoming` and
  `ApplyScope` are graph queries with faults of their own; the worker maps a claim to its observed
  applier (`observedApplierOf`) as step 4 does.

Not done: a `.sops.yaml` in a folder Flux generates a kustomization for is a document Flux cannot
decode, so the graph marks the generated build as a gap, and an encrypted `GitTarget` applied that way
gets the coarse answer. source-controller leaves `**/.sops.yaml` out of the artifact by default
(`sourceignore.ExcludeExtra`), and neither the graph nor the output model reads source ignores yet.
The e2e spec's `GitTarget`s encrypt nothing for that reason.

Gate, met:

- The window model with incoming commits
  ([window_pair_model_test.go](../../internal/git/window_pair_model_test.go),
  `TestWindowPairGraph_IncomingCommitsCloseTheWindowsTheirAppliersOverwrite`): over a tree whose
  `Kustomization`s include one that applies two `GitTarget`s' folders and one no claim holds, with a
  local commit pending in about half the scenarios and two incoming commits seen as one in half, the
  graph closes every window the reference closes. The reference shares nothing with the graph: an
  applier is affected when what its `GitTarget`s' renders deploy differs between the two tips, and
  overwrites a window that writes an object it deploys before or after the replay; a commit
  influences a window when, planned again over the replayed tree, the window commits another change.
  At 200 scenarios the reference closes 309 of 685 windows, the graph 393, and spares 292. The
  appliers a `ForeignCommit` goes to are checked as well, inspected before the move and after the
  replay.
- The worker's reference model ([window_model_test.go](../../internal/git/window_model_test.go)):
  in the two-target profile the claim's `Kustomization` is declared in the tree and observed, applying
  team-a's folder, or the whole repository on even seeds (a shared applier). Git hosts report each
  push through the queue, as in production; the model closes, after a push, the windows whose objects
  the checkout or the push hold in a folder the applier applies, and after a flush those the checkout
  holds. 200 seeds pass, reaching a push notice that spares a window (105 times), a flush that spares
  one (212), a push notice while a commit of the worker's own waits (108), two pushes reported as one
  (166) and a shared applier closing team-b's window for a push to team-a (79). The other profiles
  report pushes the worker cannot inspect, which close every window, and pass at 60 seeds.
- Worker tests over a real Git server ([incoming_test.go](../../internal/git/incoming_test.go)): a
  push to one team's folder leaves the other team's window open and asks only its applier; a shared
  applier closes both; two pushes reported together are one delta; a push that cannot be fetched
  closes every window and is inspected once the publication finds it; a flush leaves the windows it
  does not overwrite open; a commit of the worker's own is not part of the move.
- e2e ([incoming_commits_e2e_test.go](../../test/e2e/incoming_commits_e2e_test.go)): a push to team-a's
  folder closes alice's window with `ForeignCommit`, asks team-a's `Kustomization` alone, and leaves
  bob's window in team-b's folder open; his save is one commit.
- Faults, each caught by a described scenario
  ([incoming-commit-and-its-appliers](../../internal/depgraph/testdata/scenarios/applier-bindings/incoming-commit-and-its-appliers.txtar)):
  a scope without the documents that produce what the applier applies, an applier bound in the tree
  before the change alone, and an unheld applier affected only when reached. Every described scenario
  also checks each changed output against the output model: the applier binding its deployer is
  affected, and its scope overwrites the object.
- Cost of one inspection, every staging `Kustomization` held by a claim: 6 ms at 222 apps and 19 ms
  at 2,222, plus reading the move from the repository (24 ms and 228 ms with every object loose);
  checking a window against it takes microseconds
  ([measurements](spike/dependency-graph-performance.md#an-incoming-commit)).

### Step 6: substitution from the graph

Built (pull request #527).

Delivered:

- **What a deployer lands, per document.** `AppliedOf` lists, for one document, the object each
  deployer applies of it: through the builds that render it, with the deployer's namespace and
  substitution. It is `Predicted` when the tree alone decides that object: every variable the
  object reads is set inline (or no source supplies variables), the substitution is known to run
  or not, the deployer rewrites nothing the graph does not compute (`patches`, `images`,
  `commonMetadata`, a name prefix), and no gap feeds it, up the chain of deployers that apply it.
  An object an Argo CD manifest generation applies is not predicted: the generation fails as one,
  and the graph does not compute whether it does.
- **The fence asks it** ([substitution_fence.go](../../internal/git/substitution_fence.go)). When
  a live value differs from a rendered `${...}` scalar, the writer asks the view. A live value
  equal to the prediction is the substitution: no divergence, and the token is put back into the
  projection, so Git keeps `${...}`. A live value that differs from the prediction too is refused
  by name: "Kustomization flux-system/region (declared at ...) substitutes the token "${REGION}" at
  data.value as "eu-west", and live holds another value". A deployer that applies the token as it
  is (no substitution, or `kustomize.toolkit.fluxcd.io/substitute: disabled`) is named the same
  way. Without a prediction, today's refusal stands.
- **`substituteFrom` stays a cluster input.** A variable a source supplies is the cluster's,
  whatever the tree holds under that name, so a token it fills keeps today's refusal. This is the
  case of `flux-cluster-inputs/apps/frontend`, whose `${region}` comes from `cluster-info`.

Deleted: nothing. `RenderTokenDivergences` stays as the field comparison, and gains a prediction
(`RenderTokenDivergencesPredicted`).

Not done: a generated ConfigMap's input (`configMapGenerator`) keeps today's fence; the graph has
no document for a generated object to ask about.

Gate, met: writer tests for an inline variable (accepted, token kept), an edit over it (refused by
name), a `substituteFrom` variable, a disabled substitution and a folder no deployer substitutes
([substitution_fence_test.go](../../internal/git/substitution_fence_test.go)). Every predicted
object equals what the output model deploys, Flux's own substitution, in every described
scenario and every corpus mutation. Two faults (a source's variable predicted from the tree, an
object predicted through a set that may fail) are caught.

### Order

Step 0 came first because everything after it pays the update cost on every commit. Step 1 is
the base of the rest: once the writer reads from the view, a candidate is cheap, and steps 2 and 3
are queries over candidates. Steps 2 and 3 are independent of each other. Step 4's bindings come
before step 5 narrows any applier; step 5 also needs step 3's touch sets, so step 3 was built
before it, with steps 4 to 6. Step 6 can come at any point after step 1.

### Pull requests

Two pull requests, split where the graph's inputs change:

1. **The write path asks the graph: steps 1 and 2** (#526). Git is the only input.
2. **Windows and appliers ask the graph: steps 3 to 6** (#527). Step 3 decides window admission;
   steps 4 to 6 bring the inputs from the cluster: claim bindings, unheld appliers, fetched remote
   tips and substitution. It adds behavior (concurrent windows where the footprints were serial,
   scoped closes, inspection without a reset) and a new e2e spec.

Step 3 moved from the first pull request to the second: nobody was building it beside step 1, and
step 5 needs its touch sets. It lands with the steps that use them, and the first pull request
merges without it, so between the merges the footprint rules decide admission over the view step 1
built. Why not one pull request for all six: a change that fails in one half would hold the other
for every 30-minute CI round.

Each pull request starts from `main`. The second is stacked on the first only if the first has not
merged when the second is ready for review.

## Tests instead of a shadow phase

The tests that decide a step:

- **Equality.** After every update in every described scenario, generated sequence and corpus
  mutation, the incremental graph equals `New`: nodes, edges, fingerprints and gaps. This catches a
  bad incremental update.
- **The output model.** Flux's own generator and substitution decide which outputs a change alters;
  `Reach` and `Settle` must cover each one. This catches a dependency that both builders miss, so
  it stays separate from the equality check.
- **The window model.** Every set of windows the graph calls independent composes in every close
  order, and every window an incoming commit's appliers would overwrite closes, with shared appliers,
  local commits and coalesced push notices (step 5).
- **The worker invariant.** At every decision in the worker tests, the view's tree is the tree the
  decision is about, across every transition listed [above](#one-invariant-instead-of-a-hook-per-transition).
- **Faults.** Every rule, old and new, has a fault the tests catch.
- **Flatness.** Count-based, deterministic: the work an isolated edit does does not grow with the
  number of unrelated apps.
- **The existing suites.** Unit tests of the code a step replaces keep their cases where the
  behavior holds, and change their expectation where the step changes behavior on purpose. e2e
  runs unchanged except for the specs a step names.

Tests that share the graph's assumptions pass with the graph's mistakes. The output model therefore
runs Flux's code and follows Argo CD's repo server, and shares no helper with the graph.

## What goes

| Code | Lines | Step | What remains |
| --- | --- | --- | --- |
| `footprint.go` | 702 of 702, deleted | 3 | Nothing: the check before commit is `commit_plan_check.go`, against a plan |
| [window_admission.go](../../internal/git/window_admission.go) | 147 of 300, deleted | 3 | Admission, close and fall-back mechanics |
| [git/render_scope.go](../../internal/git/render_scope.go) | ~330 of 404 | 1 | Re-keying a scan under `renderBase` |
| `manifestanalyzer/render_scope.go` | 57 of 57 | 1 | Nothing: the file is gone |
| [generators.go](../../internal/manifestanalyzer/generators.go) | ~120 of 268 | 1 | The generator entries the writer writes through |
| `OverridesAmbiguousAt` and the ambiguity diagnostic in [overrides.go](../../internal/manifestanalyzer/overrides.go) | ~40 | 1 | Override chains per document |
| The render loop of `renderChains` in [override_chain.go](../../internal/manifestanalyzer/override_chain.go) | ~40 | 1 | Chains read from the view's renders |
| [planned_candidate.go](../../internal/git/planned_candidate.go) | ~40 of 123 | 1 | Planning over a view |
| [render_verify.go](../../internal/manifestanalyzer/render_verify.go) | ~80 of 332 | 2 | The comparison of a root against intents |
| `renderRoot` in [kustomize_render.go](../../internal/manifestanalyzer/kustomize_render.go) | ~20 | 2 | The build helpers the `TreeRenderer` uses |
| The nearest-candidate choice in `objectRef` ([deployers.go](../../internal/depgraph/deployers.go)) | 20, deleted | 4 | Lookup by kind and name, in the deployment context |
| `closeWindowForPushHint` and branch-wide reasons in [applier_claim.go](../../internal/git/applier_claim.go) | 32, deleted | 5 | Scoped closes and reasons ([incoming.go](../../internal/git/incoming.go)) |

About 1,650 lines. The estimates are per function, not measured; each pull request states the
count it deleted.

## Every model of the question

Each row is a question the operator answers today outside the graph, the code that answers it,
and what answers it when the plan is done.

| Question | Answered today by | Answered by | Step |
| --- | --- | --- | --- |
| Which files a `GitTarget`'s builds read | `scanRenderScope`, `resolveReadScope`, `reachableTargets`: `resources` and `patches` only | `ReadScope` | 1 |
| Which files a generator reads | `KustomizationGeneratorInputs`, `AttachGeneratorInputs`, `generatorReadsOutside` | The build's recorded reads | 1 |
| How many roots read a file | `ReachedByMultipleRenderRoots`, `renderRootFanIn`, `OverridesAmbiguousAt` | `RenderRootsReading` | 1 |
| What a root renders, and which entry supplies a value | `renderChains` for the store, `renderRoot` per root for verification | The view's `TreeRenderer` | 1, 2 |
| Which roots a write is checked in | Every root of the `GitTarget` (`VerifyBatchRenders`) | `Settle` over the view and the candidate, plus the roots that render an intent | 2 |
| What a window touches and reaches | `footprint`, `footprintIndex`, path prefixes, until step 3 | The plan's changed nodes, `Settle` | 3 |
| Which windows a resync reaches | `windowsApartFromResync`, until step 3 | `ReadScope` and `Reach` | 3 |
| Which deployer a source reference names | Nearest candidate by directory (`objectRef`), until step 4 | The `FluxClaim` or `ArgoCDClaim` binding, and the deployment context | 4 |
| What an incoming commit reaches | Everything (`closeWindowForPushHint`, branch-wide reasons) | `Reach` over the remote basis diff, `AppliedBy` | 5 |
| Which variable fills a token in a live field | Nothing: any difference at a token is refused | The graph's substitution; `RenderTokenDivergences` compares | 6 |

What stays outside the graph, and why:

- **Which kustomizations are roots**: `renderRoots` and `renderTargets` in
  [override_chain.go](../../internal/manifestanalyzer/override_chain.go). The `TreeRenderer`
  decides its roots with them, so this is the graph's definition, which the store and layout share.
- **Placement and layout**: `ResolveLayout`, `GoverningKustomization` and `bootstrapKustomization`
  decide where a new document goes and which kustomization it joins. That is policy over the
  store, which the view supplies; it says nothing about what a change reaches.
- **Write policies**: the write jail (`writePathEscapesScope`), the fan-in refusal
  (`fanInPrecondition`), same-object serialization, `concurrency: Serial`, holds, barriers and
  withheld fields. They ask the graph.
- **Cluster observations**: field-manager ownership
  ([apply_ownership.go](../../internal/git/apply_ownership.go)) and the unheld appliers of a
  `GitRepository` ([flux_applied_by.go](../../internal/applier/flux_applied_by.go)). Git cannot
  answer them. The second is a graph input since step 4 (`Options.Appliers`).
- **The onboarding scan**: `reachedResourceFilesFrom` in
  [scan_repo.go](../../internal/manifestanalyzer/scan_repo.go) serves the repository discovery
  command, not the operator. Moving it to the graph is a follow-up outside these two pull requests.

## Costs and budgets

The current figures are in the [performance document](spike/dependency-graph-performance.md#results).

- **Update.** Target: an isolated edit costs what it reaches, in single-digit milliseconds,
  whatever the size of the repository. Met for a value edit (4 ms at 10 to 200 apps); an edit
  that reaches a cluster root renders the root again. The count-based flatness test holds it;
  wall-clock rows stay in `TestMeasureGraph` as information.
- **Fresh build.** Once per worker start, on the worker goroutine, before the first decision.
  Measure at 20,000 files before step 1 merges.
- **Memory.** The retained graph (70 MB at 200 apps, almost three times what the graph held before
  drawing by pieces), plus the previous view and candidates, which share pieces.
  Measure retained and peak heap with several branch workers, and the collector's pauses on one
  core. The event buffer's byte budget does not count graph memory; a graph budget per worker is
  set from those measurements.
- **Queue latency.** An update runs on the worker goroutine, so its time is time later events wait.
  Record it per update as a metric from step 1.

## What the graph does not model

This section lists repository shapes, not code. No old function keeps running for them: the graph
marks each one as a gap ([what is modeled](spike-2-0-dependency-graph.md#flux-and-argo-cd-what-is-modeled-and-what-is-assumed)),
and a change that reaches a gap gets the coarsest answer of the same query
([decision 6](#decisions)): serialize, compare every root of the `GitTarget`, close every window.
The shapes are:

- Helm charts, Flux `ResourceSet`s, Argo CD config management plugins and Jsonnet, kustomize options
  other than components on an Argo CD source, `.argocd-source` overrides, `ApplicationSet`
  generators other than Git directories, a parent's Flux `patches` that may rewrite a child, remote
  bases, unbound sources, and files no reader reads.
- Cluster and external inputs (`substituteFrom`, live Secrets, other repositories) until their
  observations are modeled. A Git update never makes them known.
- A repository with an Argo CD config management plugin falls back on every change: the plugin may
  read any file.

Over the layout corpus, half of all changes reach a gap. Each gap modeled later is precision
gained, never a correctness fix: the coarsest answer is always available.

The graph models kustomize-controller with default options as `fluxcd/pkg/kustomize` v1.46
describes it, and a listed subset of Argo CD. A controller option such as strict substitution, or
an Argo CD feature outside the subset, goes into the output model first, then into the graph.
