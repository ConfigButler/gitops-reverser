# The dependency graph in production: implementation plan

Status: plan, 2026-12-05. Nothing here is implemented. It follows
[Spike 2.0](spike-2-0-dependency-graph.md), which runs as experimental code in
[internal/depgraph](../../internal/depgraph/graph.go), and its
[performance document](spike/dependency-graph-performance.md). It replaces the analysis of
`c0a6f825`, which proposed a shadow phase; the [review](#review-of-the-previous-revision) says what
was kept from it and what changed.

## The short answer

Today six parts of the operator each answer a piece of one question, "what does this change
reach?", with their own approximation: a path-prefix footprint, a hand-followed read scope, a
per-folder fan-in count, a render of every root, a token heuristic, and "everything" for a push.
The plan makes the dependency graph the one place that answers it, kept in memory per branch
worker and patched by the pieces each change reaches. Each step puts the graph in charge of one
decision and deletes the approximation it replaces in the same pull request. Tests, not a period
of running both, decide whether a step is ready.

What the graph does not replace are the policies over its answers: the write jail, the fan-in
refusal, same-object serialization, `concurrency: Serial`, CommitRequest holds, apply barriers,
withheld fields and the replay after a rejected push. They stay, and ask the graph instead of
their own models.

About 1,400 production lines go (see [what goes](#what-goes)), and five call sites that walk or
render a folder again stop doing so. The graph package is about 4,500 lines with its drawing and text
export in test files, so the codebase does not shrink by much. What shrinks is the number of
models of one question, and the number of windows and appliers serialized or disturbed without
cause.

## Decisions

1. **The graph leads.** Where it answers a dependency question, the code that approximated that
   answer goes in the same pull request. No shadow phase, no feature flag.
2. **One graph per branch worker, in memory, patched in place.** An update costs what the change
   reaches, not what the repository holds. With the graph on the write path from the first step,
   this is a precondition, not an optimization.
3. **A view is identified by its Git tree and its interpretation inputs, and caught up on demand.**
   The worker does not hook every transition; a decision asks for the view of the tree it runs
   on, and the graph diffs its way there.
4. **The writer reads the tree through the graph.** No folder walk, no scratch directory: planning
   a window is an in-memory operation over the same view the graph describes.
5. **A gap is an answer.** Where the graph runs out of evidence, it says so, and that one decision
   takes today's conservative branch: serialize, render every root, close every window. This is
   not a second system running beside the graph; it is the graph's own "I cannot prove this".
6. **Only the worker goroutine touches the graph.** No asynchronous builds, no snapshots handed to
   another goroutine. `TreeRenderer` is not safe for concurrent use, and does not need to be.

## Review of the previous revision

The revision of `c0a6f825` reviewed the performance work and the worker's checkout, refresh, replay
and apply paths. Much of it holds, and is carried into this plan:

- **Events change intent; trees change the graph.** A live event updates a window's plan; the graph
  moves when a tree is committed or fetched. A planned write gets its own candidate view until its
  commit lands.
- **Sparing a window needs the applier's full apply scope.** A commit to app A can trigger an applier
  that also applies app B, and reapplying B's unchanged Git output overwrites B's uncommitted live
  edits. This was the review's most important catch.
- **A push hint needs an inspection path.** Today `handleRefreshRequest` skips a busy checkout. A
  selective close needs to fetch the remote objects and read their tree without resetting the
  worktree or local commits.
- **`takeReasons` and `flushed` close windows too.** Scoping only `closeWindowForPushHint` would let
  the later apply flush close the windows the hint spared.
- **Interpretation inputs belong to a view's identity:** the `GitTarget`s, the self URLs, the
  applier bindings. A Git-only update must not make an unobserved cluster input known.
- **Two checks stay distinct.** Equality with `New` catches a bad incremental update; the output
  model catches a dependency both builders miss.
- **The Argo CD discovery miss (generated seed 1951) is fixed before the graph narrows anything.**
  Done in the spike: the files that decide an Application's source type reach its manifest
  generation (scenario `argo-source-type/kustomization-renamed-away-and-back`).

What this plan changes:

- **No shadow phase.** The previous route ran every step beside the code it replaces, and deleted
  that code only once production disagreement records agreed. It also said, correctly, that
  agreement with today's conservative answer cannot prove a selective answer safe. So the shadow
  phase costs two implementations on the write path for evidence that cannot decide the question.
  The evidence that can (the output model, the window model, the faults) runs before merge, and
  gets stronger instead.
- **The transition table becomes one invariant.** The previous revision listed eleven worker
  transitions, each needing a graph hook: commit, failed commit, batch rollback, refused replay,
  push, rejected push, fetch and reset, idle refresh, configuration change, observation, worker
  replacement. Each hook is a place to forget one. Every one of them ends with the checkout on some
  tree. If a decision asks for the view of the tree it runs on, and the graph diffs from the tree
  it holds, no transition needs to tell the graph anything. A rollback is a diff back to a tree the
  previous view already describes.
- **Patching by pieces is not "if justified".** It was step F, after everything else. With the
  graph leading, its update runs on every commit: 130 ms at 1,808 files with whole-graph updates,
  against 4 ms for today's render check of a narrow `GitTarget`. It is step 0.
- **A window's touch set is its plan.** The previous revision proposed mapping events to graph
  nodes as a cheaper stand-in for planning each window, to be validated against planning. Once
  the writer reads from the in-memory view, planning a window needs no scratch directory, and its
  output is the exact set of files and documents the commit will change. One definition of what a
  window touches is better than two that must agree.
- **No asynchronous builds.** The previous revision allowed a shadow build on another goroutine
  with generation checks on its result. With a single owner and incremental updates, there is
  nothing to hand off.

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
- **Candidate:** a planned write. `view.With(delta)` applies the plan's buffers as a delta. The
  candidate answers verification and admission. When the commit lands, its tree is the
  candidate's tree, and the candidate becomes the current view without another diff.

The view is built from scratch on the worker goroutine before the worker's first decision: 1.06 s
at 1,808 files. Restart recovery stays in memory, as decided for the rest of the worker; nothing
is persisted.

### What the invariant replaces

One assertion replaces the transition table: **whenever a decision uses the graph, the view's tree
is the tree the decision is about.** For a decision on the checkout that is `HEAD`'s tree; for an
incoming commit it is the fetched tree; for a candidate it is the planned tree. The worker tests
drive every transition the previous revision listed and assert this at each decision. A
transition the tests forget does not leave a stale view behind, because nothing is cached past
the identity check.

### Patching by pieces

The [performance document](spike/dependency-graph-performance.md#what-a-flat-update-needs)
specifies the incremental builder. In short:

- **Input:** a delta of paths with their before and after blob hashes, from `DiffTree`. File
  contents are read from the object store when a fragment needs them.
- **Fragments:** a file, a build, a deployer instance and a `GitTarget` each own their nodes,
  edges, gaps, fingerprints and caches. A shared edge is reference counted.
- **Invalidation:** each fragment records what it read, including directory listings, failed
  probes and kind/name lookups that missed. A reverse index from those inputs to fragments says
  what a delta invalidates. Rebuilt builds whose outputs are unchanged stop the propagation.
- **Fixpoint:** rendered deployers can add builds and deployers, so the worklist runs until no new
  instance appears. A cycle or an input the fragment could not record rebuilds the whole graph.
- **Renderer:** `TreeRenderer` keeps parsed kustomizations and the prepared filesystems, and
  applies changed files to them.
- **No sort on update.** Exports and comparisons sort; updates do not.

`New` stays as the reference. Every test that runs an update compares it with `New` over the same
tree.

## Implementation plan

Each step is one pull request. Each lists what it adds, what it deletes, and the tests that must
pass before it merges. `task lint`, `task test` and a green e2e run in CI apply to all of them.

### Step 0: finish the package

No production caller yet. This step makes the package fit to be one. Part of it landed with the
spike (#521); the rest is one pull request.

Done with the spike:

- **Inputs a caller has.** `(*Graph).Apply(changes)` takes the files a commit changed (`Change`:
  a path and its new content, or its removal), as a Git diff yields them, and returns a new graph;
  the graph before stays as it was. `ChangedNodes` reads only the changed files. The whole-list
  `Update(prev, prevFiles, files)` and `ChangedNodes(before, after)` are gone; `Diff` turns two
  lists into changes for a caller that holds lists.
- **The queries the writer needs**, in [queries.go](../../internal/depgraph/queries.go):
  `ReadScope(target)`, the files a `GitTarget`'s builds read; `RenderRootsReading(file)`, the
  render roots that read a file across every `GitTarget`; `RootsReached(changed, graphs...)`, the
  roots a change reaches, for verification.
- **A completeness result on every query.** An `Answer` carries the gaps that make it incomplete.
  A failed build makes its target's scope unknown (kustomize stops reading at the first error, so
  its recorded reads are a prefix of what it lists); a root failing anywhere leaves every fan-in
  unproven; a reached gap leaves the roots to render unknown. "None" and "unknown" are different
  answers. `AtMostOne` (a fan-in of one, proven) and `OrElse` (narrow, or everything) are the
  callers' decisions.
- **The callers' fallback is tested, not assumed.** `TestCallersFallBackOnlyWhenTheGraphCannotSay`
  takes the conservative branch after a failed build, a root failing elsewhere and a gap at the
  deployer above the changed object, and the narrow one when a gap in another `GitTarget` or at an
  unrelated deployer says nothing about the question. Three faults break the queries (a failed
  build's reads taken as complete, every gap taken as unknown, gaps ignored) and that test catches
  each.
- **Faults for `Apply`:** a render kept after its input changed, a transform reused under other
  variables, parsed documents reused by path alone, a removed file kept. The equality with `New`
  in the scenarios catches each.
- **Count-based flatness.** `Work` counts the files an update parses, the builds it renders and
  the objects it transforms. `TestApply_WorkDoesNotGrowWithTheRepository` checks that a value edit,
  a deployer edit and a new file cost the same work at 10 and at 100 apps, and at 200 and 2,000
  with `DEPGRAPH_MEASURE=1`.
- `mermaid.go` and `report.go` moved to test files; the word "spike" left the package and its
  tests, which are grouped by use case.

Still to do:

- **Drawing by pieces.** `Apply` parses, renders and transforms only what a change reaches, but
  still draws every node and edge again: 130 ms at 1,808 files, growing with the repository. The
  [performance document](spike/dependency-graph-performance.md#what-a-flat-update-needs) specifies
  the incremental builder: fragments that own what they draw, a shared edge reference counted, an
  index from recorded inputs to fragments, a worklist to a fixpoint, and a renderer that updates
  its parsed tree. `Apply` keeps its signature; `New` stays the reference.
- **Content on demand.** A `Change` carries its bytes. A caller over a Git object store will rather
  pass blob hashes and let the graph read the content a fragment needs.
- **An options delta.** `Apply` keeps the options it was built with; a `GitTarget` added, removed or
  moved, or a change of self URLs or bindings, rebuilds with `New` today.
- **Faults for the piece-wise builder:** an input not recorded (a missed lookup, a directory
  listing), a shared edge dropped with one owner, a fragment kept whose input changed.
- **A flatness test on drawing**, once drawing is by pieces: the nodes and edges an update draws
  do not grow with the number of unrelated apps.
- **A race test:** reading a graph while `Apply` builds the next one leaves the first unchanged.

Gate:

- `Apply` equals `New` after every commit of the 79 described scenarios, of the generated
  sequences (40 by default, 2,000 in a nightly job), and of the 1,937 corpus mutations.
- The output model covers every changed output, by `Reach` and by `Settle`, as today.
- Every fault, old and new, is caught.

### Step 1: the worker owns the graph, and the writer reads through it

This is the step that removes the repeated folder walks.

Adds:

- `graphView` in `branchWorkerEventLoop`, built before the first decision and caught up by
  `l.view()`.
- `planBatch` takes its scope from the view: the files under `spec.path`, filtered by
  `.gittargetignore`, plus `ReadScope(target)`. `renderBase` and `writeSubdir` are computed from
  that set as today. A symlink is refused from the tree entry's mode, which Git records.
- The `ManifestStore` for a `GitTarget` is kept on the view, keyed by the blob hashes of its scope,
  so the layout rescan in `refresh.go` and both scans of a resync use the one built for the flush.
- Fan-in counts from `RenderRootsReading`. The refusal (`fanInPrecondition`) is unchanged. An
  incomplete answer counts as more than one.

Deletes:

- The read-scope walk in [render_scope.go](../../internal/git/render_scope.go): `scanRenderScope`,
  `resolveReadScope`, `reachableTargets` and the disk helpers they use (about 330 of 404 lines).
  The graph's recorded reads replace a hand-followed `resources` and `patches` graph; they also
  cover `components`, `configurations`, generators and replacements, which the walk does not
  follow.
- `ReachedByMultipleRenderRoots` and `renderRootFanIn`
  ([render_scope.go](../../internal/manifestanalyzer/render_scope.go), about 45 lines).
- The scratch directory of `planCandidate` and `materializeTree`: a candidate is planned over the
  view in memory.

Behavior change: the fan-in count now sees render roots in every `GitTarget`. With one target per
overlay, a base outside the overlay's folder is already read-only by the write jail, so nothing
changes there. What changes is a base inside one target's folder that another target's overlay
also reads: an in-place edit of it is now refused, where today only the footprint's "unknown
everywhere" keeps the two targets apart. The pull request says so; there are no users to
migrate. Where such an edit should go instead is the subject of
[edit destinations](spike/dependency-graph-edit-destinations.md). Its proposal of a separate
`GitTarget` for a base does not lower this count: the overlays still read the base, so a global
count keeps refusing the write. Whether an explicit shared edit is governed by a policy of its own
is an open decision, recorded there; this step does not depend on it.

Gate: the existing plan, resync, refresh and render-root-scoping tests pass unchanged except for
the cross-target fan-in case, which gets a test of its own. The corpus layout tests produce the
same scans.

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
  parse and write the whole scan once per root. This is the quadratic cost the performance
  document measured: 8.2 s over 1,808 files.

Gate: the `render_verify` unit tests with the new inputs; every write intent that is governed
is found in a compared root; the corpus coverage test shows every output a mutation changes is
in a compared root; a scenario where an overlay shadows the edited field is refused, with `Settle`
reaching nothing past the unchanged render.

### Step 3: window admission from the graph

Adds:

- **A window's touch set** is the changed nodes of its plan over the current view, plus the
  identities of its events, so a no-op intent still counts (as decided in #505).
- **Two windows are independent** when neither reaches what the other touches, over the current
  view and each candidate. Same-object serialization and `concurrency: Serial` apply first, as
  today.
- **The check before commit** compares the commit's delta with the window's planned delta over the
  same view. A difference closes the window into the conservative path, as a footprint violation
  does today.
- **A close reason names the chain** (`Explain`) instead of `unproven_footprint`.

Deletes:

- [footprint.go](../../internal/git/footprint.go) almost entirely (about 600 of 693 lines):
  `footprint`, `footprintIndex`, the per-target index rebuilt after every own commit,
  `proveBeforeCommit`'s staged-path check.
- The proof half of [window_admission.go](../../internal/git/window_admission.go) (about 150 of
  300 lines): reproving, overlap reasons from path prefixes.

Gate:

- The window model (`window_pair_model_test.go`) runs in the regular suite with more scenarios:
  sets of windows the graph calls pairwise independent compose in every close order, and no pair
  the reference calls dependent is skipped.
- `window_admission_test.go` keeps its cases. The ones that expect `unproven_footprint` for two
  documents of one file (G1), for two files under one kustomization (G2), and for an overlay
  window beside a window in a folder the overlay does not read, now expect concurrent windows. An
  overlay window and a window on the base it reads stay serialized.
- The concurrent-authors e2e specs are updated the same way.
- Planning cost: an in-memory plan per open window per commit, measured at 100 resources.

### Step 4: the applier binding is checked

Adds:

- A `GitTarget` whose claim names an applier that does not apply its folder gets a condition. The
  graph's `applies` and `controls-discovery` edges say what each applier applies.
- Deployers bind through `FluxClaim` and `ArgoCDClaim`, not through URLs and the nearest
  candidate in the tree. This is the deployment context the spike left open (its Next item 5).
  It comes before step 5 because sparing a window needs evidence of which applier applies what:
  nearest-file reference resolution is a heuristic, and the spike's tests found two places it and
  the output model resolve the same name differently (a bootstrap's source in a tree with two
  clusters, and a self-applied copy whose source moved namespace with it). Until bindings are
  claims, an applier the graph cannot bind is never narrowed.
- Actual substitution observations from a cluster stay outside the supported subset until they
  are modeled: a binding says which deployer applies a folder, not what the cluster's
  `substituteFrom` sources hold.

Deletes: [flux_applied_by.go](../../internal/applier/flux_applied_by.go) narrows to the appliers
that apply the same folder; the rest of its listing goes.

Gate: scenarios with a claim naming the wrong `Kustomization`, a renamed one, and one the
tree does not hold.

### Step 5: incoming commits and appliers

Adds:

- **Inspection without reset.** A push hint on a busy checkout fetches the remote objects and
  reads the new tip's tree. The incoming delta is the diff between the previous remote basis and
  the new tip. A coalesced hint covering several commits is one delta.
- **Affected appliers.** The deployers the incoming delta reaches, mapped to the `FluxClaim` and
  `ArgoCDClaim` that name them. Each affected applier's **apply scope** is everything it applies
  (`AppliedBy`), not only what changed.
- **Scoped closes.** A window closes for the push when its touch set meets an affected applier's
  apply scope, or when the incoming delta reaches what it touches. Other windows stay open.
- **Scoped reasons.** `takeReasons` and `flushed` carry the inspected revision and the affected
  appliers. A `ForeignCommit` goes to those appliers only. A pending reason survives a coalesced
  or failed inspection until it is handled.
- A failed fetch, a gap, or an applier the graph cannot bind closes and re-arms as today, for that
  observation.

Deletes:

- The close-every-window loop of `closeWindowForPushHint`, and the distribution of a foreign
  observation to every applier on the branch.

Gate: the window model with incoming commits while local commits are pending, a shared applier
(a commit to A re-arms the applier that also applies B, and B's window closes with its edits
published first), and coalesced hints; a spared window keeps its edits through the whole flow.
A new e2e spec: a push to one team's folder leaves another team's window open.

### Step 6: substitution from the graph

Adds:

- The render-versus-live fence asks the graph which deployer substitutes a folder, and which
  variable fills which token. An inline `postBuild.substitute` value predicts the live value, so
  a live field equal to the substituted token is not a divergence. A live field that differs from
  the prediction is an edit that cannot be written back over a token, and is refused by name.
- Variables from `substituteFrom` are cluster inputs. They stay unobserved, and a token they fill
  keeps today's behavior.

Deletes: little code. `RenderTokenDivergences` stays as the field comparison. The gain is
precision, and it covers a case no test covers today: a substituted folder written back over its
token (see the [knowledge file](spike/dependency-graph-knowledge.md#open-observations)).

Gate: scenarios for inline variables, `substituteFrom`, a disabled substitution, and a folder no
deployer substitutes.

### Order

Step 0 comes first because everything after it pays the update cost on every commit. Step 1 is
the base of the rest: once the writer reads from the view, a candidate is cheap, and steps 2 and 3
are queries over candidates. Steps 2 and 3 are independent of each other. Step 4's bindings come
before step 5 narrows any applier; step 5 also needs step 3's touch sets. Until step 4, a push
closes the windows of every applier, as today. Step 6 can come at any point after step 1.

## Tests instead of a shadow phase

The tests that decide a step:

- **Equality.** After every update in every described scenario, generated sequence and corpus
  mutation, the incremental graph equals `New`: nodes, edges, fingerprints and gaps.
- **The output model.** Flux's own generator and substitution decide which outputs a change alters;
  `Reach` and `Settle` must cover each one.
- **The window model.** Every set of windows the graph calls independent composes in every close
  order. Extended in step 5 with incoming commits, shared appliers and coalesced hints.
- **The worker invariant.** At every decision in the worker tests, the view's tree is the tree the
  decision is about, across commit, failed commit, rollback, refused replay, rejected push,
  fetch and reset, force-push, deleted branch, parent switch, idle refresh, configuration change
  and worker replacement.
- **Faults.** Every rule, old and new, has a fault the tests catch.
- **Flatness.** Count-based, deterministic: the work an isolated edit does does not grow with the
  number of unrelated apps.
- **The existing suites.** Unit tests of the code a step replaces keep their cases where the
  behavior holds, and change their expectation where the step changes behavior on purpose. e2e
  runs unchanged except for the specs a step names.

The previous revision's last point still holds: a review of the first round found five misses the
tests of the day passed. The answer taken here is stronger tests written apart from the graph, not
production traffic: the output model runs Flux's code, not the graph's helpers.

## What goes

| Code | Lines | Step | What remains |
| --- | --- | --- | --- |
| [footprint.go](../../internal/git/footprint.go) | ~600 of 693 | 3 | A violation type for the check before commit |
| [window_admission.go](../../internal/git/window_admission.go) | ~150 of 300 | 3 | Admission, close and fall-back mechanics |
| [git/render_scope.go](../../internal/git/render_scope.go) | ~330 of 404 | 1 | Re-keying a scan under `renderBase` |
| [manifestanalyzer/render_scope.go](../../internal/manifestanalyzer/render_scope.go) | ~45 of 57 | 1 | `IsRemoteBaseEntry` |
| [render_verify.go](../../internal/manifestanalyzer/render_verify.go) | ~80 of 332 | 2 | The comparison of a root against intents |
| [planned_candidate.go](../../internal/git/planned_candidate.go) | ~40 of 122 | 1 | Planning over a view |
| `closeWindowForPushHint` and branch-wide reasons in [applier_claim.go](../../internal/git/applier_claim.go) | ~100 | 5 | Scoped closes and reasons |
| [flux_applied_by.go](../../internal/applier/flux_applied_by.go) | ~100 of 206 | 4 | Appliers of the same folder |
| `mermaid.go`, `report.go` in `internal/depgraph` | 623 (moved to tests with the spike) | 0 | |

About 1,450 production lines are deleted; the 623 lines of drawing and text export already moved
to test files. The
estimates are per function, not measured; each pull request states the count it deleted.

## Costs and budgets

- **Update.** Target: an isolated edit costs what it reaches, in single-digit milliseconds,
  whatever the size of the repository. The count-based flatness test holds it; wall-clock rows
  stay in `TestMeasureGraph` as information.
- **Fresh build.** Once per worker start, on the worker goroutine, before the first decision:
  1.06 s at 1,808 files today. Measure at 20,000 files before step 1 merges.
- **Memory.** 25 MB retained at 1,808 files, plus the previous view and candidates, which share
  fragments. Measure retained and peak heap with several branch workers, and the collector's
  pauses on one core. The event buffer's byte budget does not count graph memory; a graph budget
  per worker is set from those measurements.
- **Queue latency.** An update runs on the worker goroutine, so its time is time later events wait.
  Record it per update as a metric from step 1.

## What stays conservative

These are gaps today. A change that reaches one takes today's answer for that decision:

- Helm charts, Flux `ResourceSet`s, Argo CD config management plugins and Jsonnet, kustomize options
  other than components on an Argo CD source, `.argocd-source` overrides, `ApplicationSet`
  generators other than Git directories, a parent's Flux `patches` that may rewrite a child, remote
  bases, unbound sources, and files no consumer reads.
- Cluster and external inputs (`substituteFrom`, live Secrets, other repositories) until their
  observations are modeled. A Git update never makes them known.
- A repository with an Argo CD config management plugin falls back on every change: the plugin may
  read any file.

Over the layout corpus, half of all changes reach a gap. Each gap modeled later is precision
gained, never a correctness fix: the conservative answer is always available.

The graph models kustomize-controller with default options as `fluxcd/pkg/kustomize` v1.46
describes it, and a listed subset of Argo CD. A controller option such as strict substitution, or
an Argo CD feature outside the subset, comes into the output model first, then into the graph.
