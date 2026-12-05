# The dependency graph in production: implications

Status: analysis, 2026-12-05, revised after reviewing performance commit `0d657690` and the
branch worker's checkout, refresh, replay and apply paths. Nothing here is
implemented. It follows
[Spike 2.0](spike-2-0-dependency-graph.md), which runs as experimental code in
[internal/depgraph](../../internal/depgraph/graph.go). This document asks
what adopting that graph would change in the operator, which code it would replace, and in which
order to do it.

**Recommendation:** keep one graph in memory per branch worker, as a derived view of a named
Git tree and its interpretation inputs. Advance it at the worker's completed tree transitions.
Start with the existing `Update`; patching only affected graph fragments is a separate step.
The goal is correct dependency decisions and fewer unnecessary window closures. Faster updates
are useful, but are not a prerequisite for establishing that model.

## The short answer

Today six parts of the operator each answer a piece of one question, "what does this change
reach?", with their own approximation: path prefixes, read sets, a per-folder fan-in count, a
token heuristic, a render of every root, or "everything". A per-branch graph answers it once, over
the tree before and after a change, and settles by re-rendering where an answer would otherwise be
too wide. Adopting it would:

- **replace** the hand-written footprint proofs, the read-scope walk, the token heuristic for
  substituted folders (`${...}`), and the way the fan-in count is computed. The fan-in refusal
  itself stays as a write policy over those dependency facts (below);
- **shrink** the render verification of every flush to the roots a flush reaches;
- **add** what nothing computes today: which paths a pulled commit changed, which windows and
  appliers that reaches, and which applier consumes a `GitTarget`'s folder;
- **leave alone** attribution and placement, which the graph reuses, ignore rules, apply windows,
  withheld fields and the replay after a rejected push.

Roughly 1,500 to 2,500 lines of production code are candidates for deletion or large reduction.
The graph package itself is about 4,200 lines, its drawing and text export included, so the
codebase does not shrink. What shrinks is
the number of separate models of one question, and the number of windows and appliers serialized
or disturbed without cause.

What it would not do is turn six policies into one. The graph centralizes the dependency facts the
six parts each approximate; window independence, safe placement, the fan-in refusal and render
fidelity still enforce different policies over those facts. And it would not replace any of them at
once: the route below starts with the graph running beside today's checks, recording where they
disagree, and lets a check go only once that record and the tests agree.

## What the graph gives, in one paragraph

Built from a tree, the graph holds files, documents, kustomize builds and what they render,
`GitTarget`s, Flux and Argo CD deployers, and inputs outside the tree. Every edge points from a
thing to what a change in it can affect, with the evidence it was drawn from. `ChangedNodes`
compares two revisions. `Reach` walks both revisions' graphs; `Settle` stops where a reached object
re-renders unchanged. A gap marks where evidence runs out, and a change that reaches one falls back
to today's conservative answer. Over the layout corpus it misses no changed output in 1,753
generated changes, checked against a model that runs Flux's own build and substitution code, and in
200 random window scenarios it never skips a dependent pair. Those are bounded results: an
extended generated run found an Argo CD discovery miss, described below. The recorded measurements
at 1,808 files are 1.06 s for a fresh build, 25 MB retained and 130 ms for a value update;
a walk takes microseconds. Details are in the [spike document](spike-2-0-dependency-graph.md).

## Review of the performance work

The changes address repeated computation while preserving the graph's decision model:

- `objectRef` in [deployers.go](../../internal/depgraph/deployers.go) now looks through candidates
  indexed by kind and name. Namespace checks, proximity scoring and tie-breaking remain.
- Parsed documents are reused by path and file digest. Deployer transforms are reused by object
  digest and the settings used by `effective` and `substitutionInputs`. Edges and evidence are
  still drawn for each instance, so sharing a transformed object does not share its dependencies.
  The omitted-variable fault tests a bad transform key.
- [RenderRecorded](../../internal/manifestanalyzer/render_reads.go) records reads during the plain
  build. It skips dye attribution only when none of the read files has a dye replacement. The
  tests compare outputs, attribution and reads with the existing separate operations.

Keeping this reuse is justified. It does not yet make graph maintenance proportional to the
change. `Update` calls `build` again; that constructs a new `TreeRenderer`, walks all files,
draws all nodes and edges, then sorts and reindexes them. `ChangedNodes` also compares full file
collections. Keeping the returned graph alive already saves renders, parsing and transforms;
it does not avoid those whole-tree passes.

Two checks must remain distinct. Equality with `New` detects incorrect incremental reuse.
Comparison with the independent deployed-output model detects dependencies that both builders
omit. The [known Argo CD miss](spike/dependency-graph-knowledge.md#open-observations), generated
seed 1951, renames a folder's `kustomization.yaml`; directory discovery then exposes a patch file
as an applied ConfigMap outside the reported reach. This review reproduced the miss in both
`Reach` and `Settle`; the knowledge file records that the previous commit also fails. Make this
a permanent regression and fix discovery or mark the transition as a gap before either builder
can authorize skipping work.

## A graph owned by the branch worker

### The existing serialization boundary

The ownership is already suitable. `branchWorkerEventLoop.run` in
[branch_worker.go](../../internal/git/branch_worker.go) consumes the branch FIFO and handles
timers and apply-result wakes on the same goroutine.
[materialize](../../internal/git/pending_writes_loop.go) is the common path that brings the
checkout up to date with retained writes. One graph belongs to that worker, shared by every
`GitTarget` it serves.

The event-sourced direction is established, but the current FIFO is not yet a complete replayable
history. The loop also reads configuration, time and external results; accepted items are volatile.
The [worker event model](../design/branch-worker-event-model.md#commands-facts-and-effects) owns
the future journal contract. Graph maintenance can start under today's single owner, and later
consume the same recorded observations and tree-transition results. It needs no separate journal.

A live Kubernetes event changes an open window's intent. Planning may coalesce it, refuse it,
leave the tree unchanged, or write a different file through placement. Therefore an event does
not directly replace a document in the authoritative graph. It updates the window's touch set;
the graph advances when the resulting tree is known. A speculative plan gets a separate graph
view until its write succeeds.

### Identify the view before using it

Associate each graph with the worker's repository identity and branch, an exact Git tree ID,
and a generation for the inputs that interpret it. Keep the commit identity alongside the tree
ID for publication and ancestry decisions: an empty commit changes the commit without changing
the graph. A candidate that is not committed yet needs an immutable file snapshot and a local
generation. Neither `LastRemoteObservation` nor a queue position alone identifies its tree.

Interpretation inputs include `Options.SelfURLs` and the target set today. Production also needs
explicit repository/ref and deployment-context bindings, plus invalidation for relevant target
and applier configuration. A live Secret, ConfigMap or external source remains a gap unless its
observations and freshness are modeled. A Git-only update must not silently make it known.

Keep three roles explicit:

- **Remote basis:** the fetched tree used to classify incoming changes. A remote advertisement
  can be newer than the checkout, and a webhook's `After` is only a hint.
- **Materialized view:** the clean local tree, including successfully committed pending writes.
  Admission and planning refer to this view and their recorded interpretation generation.
- **Candidate view:** a planned write, a fetched incoming tree, or a replay being evaluated.
  Keep the preceding view until decisions using both revisions finish, then promote or discard
  the candidate. Share unchanged immutable data where possible.

These are roles, so the remote and materialized views can share one graph when their trees match.
Only the worker installs a new view. An asynchronous shadow build must read an immutable snapshot
and return with its tree and input generation; a result for an older generation cannot authorize
a current decision. `TreeRenderer` is explicitly unsafe for concurrent use, so it cannot be
shared with that job.

### Transition coverage

The hooks belong at completed checkout transitions and interpretation changes, including failures,
rather than only at dequeue or successful push:

| Worker transition | Graph action |
| --- | --- |
| Startup, clone, empty repository or first parent selection | Build from the established tree and current inputs; use existing checks until ready |
| Live event, save attachment, timer or apply barrier with no tree change | Update window or execution state; retain the graph |
| Successful local commit, including resync and bootstrap files | Advance from the actual before/after tree diff before the next dependent decision; an empty commit reuses the graph |
| Failed plan or commit | Discard its candidate; restore the graph for the tree restored by rollback; an uncertain or dirty checkout invalidates graph-backed decisions |
| Batch rollback or refused write during replay | Restore the batch's starting view or the preceding accepted view, matching what `runPendingWrites` restored |
| Push succeeds without changing local content | Advance publication metadata and the remote basis; reuse the materialized graph |
| Push rejected, fetch/reset, forced update, branch deletion or parent change | Establish the new basis, then derive each replay result from the new tree; old admission proofs need revalidation |
| Idle refresh moves the checkout | Advance even if no Kubernetes event or local write follows |
| Target creation, removal, repoint or relevant configuration change | Advance the interpretation generation and replace affected target/binding facts; retain the existing target-change window policy |
| Relevant cluster or external observation | Invalidate or recompute its consumers at the serialized observation boundary; unobserved inputs remain gaps |
| Worker stops or is replaced | Release its graph; rebuild under the new worker's identity |

[runPendingWrites](../../internal/git/commit_executor.go) can undo an entire batch or skip one
refused replayed write. Its graph update must obey the same transaction boundary. A graph for an
intermediate commit that was rolled back cannot survive as the current view. The existing
`checkoutCommits`, `checkoutResets`, `checkoutApplied` and base-trust state are useful hook points,
but they do not replace the exact tree identity. An untrusted remote basis and a dirty local tree
are different states: a failed push can leave a perfectly usable graph of the local commits.

If the graph cannot catch up, mark that decision unavailable and use the existing conservative
path. Never interpret an unavailable or stale graph as an empty reach. This keeps restart and
cache eviction ordinary recovery operations.

### Inspect an incoming push before choosing windows

Today [handleRefreshRequest](../../internal/git/refresh.go) skips a busy checkout, records a push
hint and lets `closeWindowForPushHint` trigger publication. Keeping a graph in memory alone does
not change this: selective closing needs an inspection path that fetches the remote objects and
reads their tree without resetting local commits or the worktree.

1. Establish the fetched tip and compare its tree with the previous remote basis. A coalesced
   hint can cover several commits; inspect the full tree difference, including deletions and
   both sides of renames. If the basis is unavailable, retain the conservative path.
2. Derive a candidate graph and use both revisions for `Reach`/`Settle`. Then compare with the
   current local view and open-window intents. Pending local commits must not be mistaken for
   foreign changes or disappear when the remote basis advances.
3. Determine affected appliers and the full set of objects each may apply. A commit changing app A
   can trigger an applier that also reapplies app B. B's unchanged Git output does not protect
   its uncommitted live edits. Include those windows in the existing flush/withhold protocol.
4. Keep a window open only when both its dependency check and the applicable apply-scope check
   prove independence. Preserve CommitRequest holds, apply barriers, withheld fields and replay.
   Revalidate affected proofs after the chosen tree transition.

The change spans more than `closeWindowForPushHint`:
[takeReasons and flushed](../../internal/git/applier_claim.go) currently distribute a foreign
observation to every applier and close windows for an apply flush. They need revision-bound,
scoped decisions too, or the later flush closes the windows the hint handler spared. Preserve
pending apply reasons across coalesced observations and failed inspections until they are handled.
Appliers may also reconcile independently; graph selection does not replace live apply protection.

## Patching the graph after synchronization is proven

Retaining a graph and replacing it with `Update` is the first implementation. Updating only its
affected pieces is a separate builder change, with the same view contract. A reasonable unit of
replacement is a file's facts, a build's evidence and outputs, or a deployer instance in its entry
context. A directory-membership or reference-resolution index supplies facts shared across them.

Each fragment must own its nodes, edges, fingerprints and gaps, with explicit ownership for
shared facts. Replacing it removes stale outputs and dependencies as well as adding new ones.
Do not delete a shared edge when one of several owners disappears. Keep unchanged fragment data
immutable while a preceding view is needed for traversal or rollback.

The update sequence to evaluate is:

1. Accept a complete tree delta with before/after identities. Maintain a path-to-blob index and
   load changed bytes; a production path that still reads and compares every file has not removed
   whole-tree cost. Preserve `ChangedNodes` semantics for documents, membership and subtree reads.
2. Replace changed file facts and invalidate their consumers. Track discovery as an input too:
   absent files, directory membership, globs, kustomization detection, render-root selection and
   reference candidates. Adding a nearer reference candidate can change an existing deployer's
   binding even though no old edge points to the new object.
3. Rebuild invalidated builds and deployer instances until discovery and dependency changes stop.
   A rendered deployer can introduce another build or deployer. Removed outputs, changed
   identities and newly exposed plain-directory resources must propagate through the worklist.
   A cycle, unsupported input or uncertain closure produces a gap or a full rebuild.
4. Update adjacency for the replaced fragments and publish the completed view atomically. Keep
   deterministic ordering for comparison and export without sorting all edges on every update.

This also needs a renderer seam that updates its parsed kustomizations and prepared tree without
recreating them for the whole repository. It must restore temporary build substitutions and
invalidate attribution when the relevant kustomization changes. Content-keyed parse and transform
reuse from this round remains useful underneath that seam.

Keep `New` as the full-rebuild reference and the current `Update` as the first migration baseline.
Compare fragment updates with `New` after every transition in generated sequences, including
nodes, edges, fingerprints, gaps and query results, and assert that earlier views stay unchanged.
Run the independent output and window models as well: equal graphs can still share a missing
dependency. Broad structural changes may rebuild
the whole graph; flat cost is only an expectation for changes with a bounded dependency closure.

## Where it would replace or change code

Sizes are whole files. The share that goes is an estimate.

### 1. Window independence: replace

[footprint.go](../../internal/git/footprint.go) (693 lines) proves which files a window's writes may
change, and [window_admission.go](../../internal/git/window_admission.go) (300) admits a write
beside open windows when footprints do not overlap. A write is proven only in a narrow case: no
placement template, no kustomization governing the file, the document alone in its file, nothing
read outside `spec.path`. Everything else is "unknown in the folder", and a folder that reads
outside `spec.path` is "unknown everywhere". The consequences:

- an overlay reading a base serializes against every other window on the branch, where only the
  base's windows can conflict;
- two documents of one file (G1) and two files under one kustomization (G2) are always
  `unproven_footprint`;
- the proof is a second copy of what the write plan decides, and can drift from it.

The graph check of step 2 proves G1, G2 and the shadowed base, and the model shows sets of windows
it calls pairwise independent compose in every close order. Most of `footprint.go` and the proof
half of `window_admission.go` would go. Same-object serialization, `concurrency: Serial`, and the
check before commit that a commit stays inside what was proven, stay; the last becomes "the commit's
changed nodes are what the window's touch set said".

The design question is what a window touches before it is planned. Today a footprint is proven
from the window's events against a per-target index, with no plan. The spike used each window's
plan (`planCandidate`), which costs a scratch plan per window: 34 ms at 100 resources. A cheaper
form maps each event to the graph nodes of the object it names, its file, its `GitTarget`, and
for a create the build that will list it. Treat this as a proposal to check against `planCandidate`,
including no-op intents, deletion, placement and identities after transforms. Retain the
plan-based form or the conservative answer wherever the event mapping cannot prove its scope.
Stamp each proof with its graph generation and revalidate it when a transition changes its inputs.

### 2. Render scope and fan-in: replace

[render_scope.go](../../internal/git/render_scope.go) (404) follows `resources` and `patches`
from `spec.path` to the files read outside it and re-roots the scan.
[manifestanalyzer/render_scope.go](../../internal/manifestanalyzer/render_scope.go) (57) counts
how many render roots reach each file, which `fanInPrecondition` in
[plan_flush.go](../../internal/git/plan_flush.go) turns into `IssueWriteFanIn`. Both are a
reachability walk the graph already does, and the graph does it across `GitTarget`s: a base read by
an overlay of another `GitTarget` is one root inside each target's scan, so today's fan-in count
misses it, and only the whole-branch "unknown everywhere" footprint keeps the two serial. The read
scope walk and the way the count is computed would go; the refusal stays. `fanInPrecondition`
protects a shared source file from an edit in place even when no other window competes: that is a
write boundary, and the graph only supplies the number of render roots that read the file.
`renderRoots` and `renderTargets` in
[override_chain.go](../../internal/manifestanalyzer/override_chain.go) would be shared with the
graph rather than duplicated. The write jail (`writeSubdir`) is policy and stays.

### 3. Verification after a write: shrink

[render_verify.go](../../internal/manifestanalyzer/render_verify.go) (332) runs on every flush that
touches a kustomization. It renders every render target of the scan before and after, and requires
everything not intended to come out byte-identical. `Settle` is the same check with a cutoff: walk
from what the flush changed, re-render only the reached roots, require every reached object that
is not an intent to settle. The verifier's rule, "attribution may be heuristic, verification may
not", holds as long as a gap falls back to rendering every root. The file would mostly stay, with
its loop over every root replaced by the graph's reach; the saving is execution time. Measured on
the spike's synthetic monorepo, the check takes 4 ms over one app's folder and 8.2 s over 1,808
files, because `renderRoot` parses the folder again for every root; a graph update takes 130 ms
either way.

### 4. Substituted and transformed folders: replace the heuristic

[render_fidelity.go](../../internal/manifestanalyzer/render_fidelity.go) (117) guesses that a
folder is substituted by a deployer when it holds `${...}` tokens, and
[render_fidelity_gate.go](../../internal/git/render_fidelity_gate.go) (413) and
[render_fidelity_hold.go](../../internal/git/render_fidelity_hold.go) (316) hold live events while
the render-versus-live comparison is pending. The graph knows which Flux `Kustomization` applies the
folder, with which `postBuild` variables and `targetNamespace`, and which token each variable
fills. The heuristic would go, and the gate would ask the graph instead of guessing. The hold
mechanism stays, but fires only for folders a deployer transforms.

### 5. Incoming commits and push hints: add, and remove "close everything"

[receiver.go](../../internal/webhook/receiver.go) routes a push by repository and branch only.
`closeWindowForPushHint` closes windows without a pending CommitRequest on a branch that has an
applier. Any tip the operator did not push is a `ForeignCommit` for every applier on the branch.
`IncomingChanges` in [git.go](../../internal/git/git.go) compares two SHAs. No production path
computes which files a commit changed.

With the inspection path above, a fetched tree gives `ChangedNodes` and a reach. Use that to
select affected appliers and dependency checks, then include windows exposed to their full apply
scope. The spike's step 2 found commits the graph skips that a read set cannot; the production
apply-flush behavior still needs its own proof. This is mostly new behavior. The code it removes
is the branch-wide reaction, small in lines and large in effect. The replay after a rejected push
(`replayOntoRemote`) stays: Git correctness relies on it.

### 6. Which applier consumes which folder: add a check

A `GitTarget` names its applier claim, and verification checks the applier's repository and branch.
Nothing reads a Flux `Kustomization`'s `spec.path` or an Argo CD Application's `source.path`, so
nothing checks that the named applier applies the target's folder. The graph's `applies` and
`controls-discovery` edges give exactly that, and `AppliedBy` lists what each applier applies. This
adds a condition rather than removing code;
[flux_applied_by.go](../../internal/applier/flux_applied_by.go) (206), which lists other appliers
of the same GitRepository, could narrow to the ones that apply the same folder.

### 7. Scans and stores built again and again: cache

`scanRenderScope` is called by `planBatch`, by the footprint index, by the layout rescan in
[refresh.go](../../internal/git/refresh.go), and twice per resync; each walks the folder afresh,
and building a store renders every root. The footprint index goes stale on every own commit. A
per-branch graph kept with `Update` can share dependency and render evidence across these callers.
It does not yet expose the writer's editable store, policy checks or placement model, so replacing
those scans needs a separate adapter and validation. Recorded reads cover existing build inputs;
discovery also needs directory and absent-input dependencies. The spike measured the render seam
at 3 ms per root once it parsed the tree once; the writer's
own render path still parses and writes the whole scan per root, which makes its render check grow
with the square of the folder (see the
[knowledge file](spike/dependency-graph-knowledge.md#open-observations)).

### Unaffected

Attribution, the dye and placement ([dye.go](../../internal/manifestanalyzer/dye.go),
[overrides_attribution.go](../../internal/manifestanalyzer/overrides_attribution.go),
[placement.go](../../internal/manifestanalyzer/placement.go)) are what the graph reads through
`TreeRenderer`; they stay, and the graph adds "who else consumes this source" before an edit
route is chosen. `.gittargetignore` rules are inputs to the graph. Apply windows, withheld fields
and apply ownership work on fields and managed fields. The rule that `GitTarget`s never
nest stays.

## Where it is worth most

In order of what a user notices:

1. **Concurrent windows over overlays and shared folders.** Today one overlay window serializes the
   whole branch. With the graph, a window waits only for windows it reaches, and G1 and G2
   stop serializing.
2. **Pushes that close only what they can affect.** A push to one team's folder leaves other
   windows open when dependency and apply scopes are independent, and stops re-arming every applier.
3. **Applier binding that is checked.** A claim naming an applier that does not apply the folder
   becomes a reported condition.
4. **Writing into substituted folders.** The writer knows a folder is substituted before it writes
   a live value back over a token, instead of relying on a token heuristic and the live fence.
5. **Cheaper flushes in large kustomize trees.** Verification renders only the reached roots.
6. **Explanations.** A close reason or a status message can name the chain between two windows
   (`Explain`) instead of `unproven_footprint`.

## What it costs, and what must stay conservative

- **Build and update cost.** A graph of 1,808 files takes 1.1 s to build fresh (1.4 s on one
  core). `Update` after one value change takes 130 ms (174 ms on one core, 122 MB of garbage),
  down from 643 ms: it renders only the builds the change reaches, and takes over parsed files and
  deployer transforms by content. It still draws the whole graph again, so an edit to one app
  costs about 0.1 ms per file of the repository, however small the app. Fragment updates can avoid
  unrelated work, but must still render changed builds to discover deployers they produce.
  See the spike's
  [performance section](spike-2-0-dependency-graph.md#performance).
- **Narrow targets pay more than today.** Today's render check costs 4 ms for a `GitTarget` over
  one app's folder, and nothing for a folder of plain files; the graph of the whole repository
  around it costs 130 ms an update. For a `GitTarget` over a whole monorepo it is the other way
  round: today's check takes 8.2 s at 1,808 files, because it parses the folder again for every
  root. Begin with shadow computation over captured trees, without delaying publication for a
  graph result. Building after push is one scheduling option; it cannot represent unpublished
  local commits for admission. Measure a complete flush before enabling graph-dependent write
  decisions. Even shadow work on the loop delays later inputs, so measure queue latency too.
- **Retained state has a budget.** The 25 MB measurement covers one synthetic graph. Peak worker
  heap also includes old, local and candidate views plus files and renderer state.
  Bound retained revisions and shadow jobs, share immutable content, and release them
  after comparison or rollback. Measure several active branch workers, allocation rate and GC
  pauses; the existing event-buffer byte budget does not account for graph memory.
- **Gaps remain.** Charts, `ResourceSet`s, Argo CD plugins, Jsonnet, `kustomize` options other than
  components, `.argocd-source` overrides, generators other than git directories, a parent's Flux
  `patches` that may rewrite a child, remote bases, unbound sources and files no one reads are
  gaps. A change that reaches one falls back to today's answer, so the conservative paths
  (serialize, render everything, close everything) remain available for those cases.
  Over the corpus, half of all changes fall back; each gap modeled is precision. A repository with
  an Argo CD plugin falls back on every change: the plugin may read any file of it.
- **Flux and Argo CD versions.** The graph models kustomize-controller with its default options,
  as `fluxcd/pkg/kustomize` v1.46 describes it, and a small, listed subset of Argo CD. A controller
  option such as strict substitution, or an Argo CD feature outside the subset, needs the model
  and the graph to learn it first.
- **Deployment context.** References still resolve to the nearest candidate in the tree. Chains now
  name the entry a deployer runs under, which is the key a graph needs before it skips work across
  cluster folders.
- **The safeguards become production tests.** The scenarios, the generated structures, the corpus
  coverage against the output model, the faults, the model test and the step-2 invariant ("never
  skip a pair the reference calls dependent") move from spike to the regular suite; the reference
  (`planCandidate`, `RenderedView`) moves with them.
- **The tests need production evidence.** They found what the first round missed, but they
  share two definitions with the graph (what an entry is, how a chain is named), and the output
  model computes only the deployers it knows. Production traffic, compared in shadow mode, is the
  evidence that decides whether a check can go.

## A route in, with what each step deletes

Every step runs beside the code it would replace first, and records where the two disagree. A
step deletes code only when that record and the tests agree: a review of the first round found five
changes the graph missed that the tests of the day passed, so the existing suite is not enough on
its own.

| Step | What changes | What goes |
| --- | --- | --- |
| A. Retained graph in shadow mode | Fix or conservatively cover the known discovery miss; own a revisioned graph per worker, maintained with `Update` across every transition above; compare against `New` and existing decisions | Nothing; retain the spike's output and window models as tests |
| B. Incoming inspection and scoped apply decisions | Fetch trees without resetting a busy checkout; compare remote and local views; select windows using dependencies and full apply scope; check applier bindings | Broad push-hint, foreign-reason and apply-flush reactions only where the new decision is proven |
| C. Footprints from the graph | Validate event touch sets against planned changes, then use them for admission with generation checks | Most of `footprint.go`, the proof half of `window_admission.go`, how the fan-in count is computed (the refusal stays), and the read-scope walk |
| D. Verification through `Settle` | Measure complete flushes, then verify reached roots with a gap meaning all | The loop over every render target in `render_verify.go` |
| E. Substitution from the graph | The fidelity gate asks the graph using current bindings and external-input evidence | `render_fidelity.go`, most of the gate's guessing |
| F. Fragment updates, if justified | Replace whole-graph reconstruction with owned fragments and incremental renderer inputs, retaining equality and output checks | Whole-tree passes on bounded changes; no policy checks |

Step A proves synchronization first. Step B directly addresses unnecessary closures; it is an
apply-protocol change as well as a graph query. Each step starts in shadow mode and keeps the
conservative answer for missing evidence. Fragment updates can be evaluated after A if its cost
is unacceptable, without changing the synchronization contract or weakening the correctness gate.

### Evidence required before selective decisions

- Exercise every transition above in worker tests: failed writes and rollback, rejected pushes
  and replay refusals, idle refresh, force-push, missing/deleted branches, parent switches,
  configuration-only changes, worker replacement and late shadow results. Assert the exact tree
  and interpretation generation used for every decision.
- Make seed 1951 a deterministic regression; add both directions of kustomize/directory discovery,
  missing inputs becoming present, removed fragments and reference-candidate changes. Compare
  incremental state with `New` and independently check changed deployed outputs after each step.
- Extend the window model to include incoming remote commits while local commits remain pending,
  shared appliers, coalesced hints and apply flushes. Require that a spared window survives the
  full flow with its edits intact, and that no dependent pair is skipped. Existing close and
  replay rules remain the reference until those cases pass.
- Record full flush latency for narrow and whole-repository targets, including snapshotting,
  planning, graph work, verification and publication. Measure queue wait, retained/peak heap and
  allocations with one and several workers. Grow unrelated apps while keeping the edit fixed;
  fragment updates should remove unrelated reconstruction work, while broad changes may scale.
- Log the tree/input identities, fallback reason and dependency or apply-scope explanation for
  disagreements in shadow mode. Agreement with today's conservative answer alone cannot prove
  a selective answer safe; use the output and window checks to justify each skipped action.
