# The dependency graph in production: implementation plan

Status: plan, 2026-12-07. Step 0 is built: the package draws the graph by pieces, and an update
costs what its change reaches. Step 1 is built: the writer plans over the graph. Step 4 is built:
deployers bind to the appliers the claims observe. Step 6 is built: the token fence asks the graph
what a deployer substitutes. The package is
[internal/depgraph](../../internal/depgraph/graph.go), with the API, rules and evidence described
in [Spike 2.0](spike-2-0-dependency-graph.md). Steps 2, 3 and 5 are to be built.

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
9. **Two pull requests.** Steps 1 to 3 are one pull request, and steps 4 to 6 the other; see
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

Adds:

- **A window's touch set** is the changed nodes of its plan over the current view, plus the
  identities of its events, so a no-op intent still counts (as decided in #505).
- **Two windows are independent** when neither reaches what the other touches, over the current
  view and each candidate. Same-object serialization and `concurrency: Serial` apply first, as
  today.
- **The check before commit** compares the commit's delta with the window's planned delta over the
  same view. A difference closes the window into the conservative path, as a footprint violation
  does today.
- **A resync's touch set** is every file under its `GitTarget`'s scope, and its read set that
  scope's `ReadScope`. `closeWindowsBeforeResync` keeps open the windows of other `GitTarget`s that
  are independent of it by the same query, instead of `windowsApartFromResync`'s footprints.
- **A close reason names the chain** (`Explain`) instead of `unproven_footprint`.

Deletes:

- [footprint.go](../../internal/git/footprint.go) almost entirely (about 600 of 693 lines):
  `footprint`, `footprintIndex`, the per-target index rebuilt after every own commit,
  `generatorReadsOutside`, `proveBeforeCommit`'s staged-path check.
- The proof half of [window_admission.go](../../internal/git/window_admission.go) (about 150 of
  300 lines): `reprove`, `reproveWindows`, `extendedFootprint`, `windowsApartFromResync`, and the
  overlap reasons from path prefixes (`overlapCloseReason`).

Gate:

- The window model ([window_pair_model_test.go](../../internal/git/window_pair_model_test.go))
  runs in the regular suite with more scenarios:
  sets of windows the graph calls pairwise independent compose in every close order, and no pair
  the reference calls dependent is skipped.
- `window_admission_test.go` keeps its cases. The ones that expect `unproven_footprint` for two
  documents of one file (G1), for two files under one kustomization (G2), and for an overlay
  window beside a window in a folder the overlay does not read, now expect concurrent windows. An
  overlay window and a window on the base it reads stay serialized.
- The concurrent-authors e2e specs are updated the same way.
- Planning cost: an in-memory plan per open window per commit, measured at 100 resources.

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

Adds:

- **Inspection without reset.** Today `handleRefreshRequest` skips a busy checkout. A push hint on
  a busy checkout now fetches the remote objects and reads the new tip's tree, without resetting
  the worktree or local commits. The incoming delta is the diff between the previous remote basis
  and the new tip. A coalesced hint covering several commits is one delta.
- **Affected appliers.** The deployers the incoming delta reaches, mapped to the `FluxClaim` and
  `ArgoCDClaim` that name them, plus every unheld applier of the source (step 4). Each affected
  applier's **apply scope** is everything it applies (`AppliedBy`), not only what changed: a
  commit to app A can trigger an applier that also applies app B, and reapplying B's unchanged Git
  output overwrites B's uncommitted live edits.
- **Scoped closes.** A window closes for the push when its touch set meets an affected applier's
  apply scope, or when the incoming delta reaches what it touches. Other windows stay open.
- **Scoped reasons.** `takeReasons` and `flushed` close windows too, so scoping only
  `closeWindowForPushHint` would let the later apply flush close the windows the hint spared. They
  carry the inspected revision and the affected appliers. A `ForeignCommit` goes to those appliers
  only. A pending reason survives a coalesced or failed inspection until it is handled.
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
before step 5 narrows any applier; step 5 also needs step 3's touch sets. Until step 4, a push
closes the windows of every applier, as today. Step 6 can come at any point after step 1.

### Pull requests

Two pull requests, split where the graph's inputs change:

1. **The write path asks the graph: steps 1, 2 and 3.** Git is the only input. When it merges, no
   decision on the write path uses a footprint, a folder walk, a hand-listed read or a render of
   its own. Most of the deletions are here.
2. **Appliers ask the graph: steps 4, 5 and 6.** The inputs from the cluster arrive: claim
   bindings, unheld appliers, fetched remote tips and substitution. It adds behavior (scoped
   closes, inspection without a reset) and a new e2e spec.

Why steps 1 to 3 are not three pull requests: `scanRenderScope`, which step 1 deletes, also feeds
the footprint index, which step 3 deletes. Merged alone, step 1 would rewire footprints to the view
only for step 3 to delete them, or would leave the walk in place, and either way two models would
run on the write path between merges, which decision 1 rules out. Why not one pull request for all
six: the second half needs the first half's touch sets settled and its e2e changes green, and a
change that fails in one half would hold the other for every 30-minute CI round.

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
  order. Extended in step 5 with incoming commits, shared appliers and coalesced hints.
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
| [footprint.go](../../internal/git/footprint.go) | ~600 of 693 | 3 | A violation type for the check before commit |
| [window_admission.go](../../internal/git/window_admission.go) | ~200 of 300 | 3 | Admission, close and fall-back mechanics |
| [git/render_scope.go](../../internal/git/render_scope.go) | ~330 of 404 | 1 | Re-keying a scan under `renderBase` |
| `manifestanalyzer/render_scope.go` | 57 of 57 | 1 | Nothing: the file is gone |
| [generators.go](../../internal/manifestanalyzer/generators.go) | ~120 of 268 | 1 | The generator entries the writer writes through |
| `OverridesAmbiguousAt` and the ambiguity diagnostic in [overrides.go](../../internal/manifestanalyzer/overrides.go) | ~40 | 1 | Override chains per document |
| The render loop of `renderChains` in [override_chain.go](../../internal/manifestanalyzer/override_chain.go) | ~40 | 1 | Chains read from the view's renders |
| [planned_candidate.go](../../internal/git/planned_candidate.go) | ~40 of 123 | 1 | Planning over a view |
| [render_verify.go](../../internal/manifestanalyzer/render_verify.go) | ~80 of 332 | 2 | The comparison of a root against intents |
| `renderRoot` in [kustomize_render.go](../../internal/manifestanalyzer/kustomize_render.go) | ~20 | 2 | The build helpers the `TreeRenderer` uses |
| The nearest-candidate choice in `objectRef` ([deployers.go](../../internal/depgraph/deployers.go)) | 20, deleted | 4 | Lookup by kind and name, in the deployment context |
| `closeWindowForPushHint` and branch-wide reasons in [applier_claim.go](../../internal/git/applier_claim.go) | ~100 | 5 | Scoped closes and reasons |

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
| What a window touches and reaches | `footprint`, `footprintIndex`, path prefixes | The plan's changed nodes, `Reach` | 3 |
| Which windows a resync reaches | `windowsApartFromResync` | `ReadScope` and `Reach` | 3 |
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
