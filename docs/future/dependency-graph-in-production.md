# The dependency graph in production: implications

Status: analysis, 2026-12-04, revised after the spike's third round. Nothing here is
implemented. It follows
[Spike 2.0](spike-2-0-dependency-graph.md), which runs as experimental code in
[internal/depgraph](../../internal/depgraph/graph.go). This document asks
what adopting that graph would change in the operator, which code it would replace, and in which
order to do it.

## The short answer

Today six parts of the operator each answer a piece of one question, "what does this change
reach?", with their own approximation: path prefixes, read sets, a per-folder fan-in count, a
token heuristic, a render of every root, or "everything". A per-branch graph answers it once, over
the tree before and after a change, and settles by re-rendering where an answer would otherwise be
too wide. Adopting it would:

- **replace** the hand-written footprint proofs, the read-scope walk, the token heuristic for
  substituted folders (`${...}`), and the way the fan-in count is computed. The fan-in refusal
  itself stays: it is a write policy, not a dependency question (below);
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
200 random window scenarios it never skips a dependent pair. A graph of 1,808 files builds in
2.0 s, about 20 MB retained, `Update` after one value change takes 0.6 s, and a walk takes
microseconds. Details are in the [spike document](spike-2-0-dependency-graph.md).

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
for a create the build that will list it. That is enough for the cases the footprint proves today
and for G1 and G2; the plan-based form can stay for what the event form leaves unknown.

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
its loop over every root replaced by the graph's reach; the saving is time, not lines. Measured on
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
`closeWindowForPushHint` in [applier_claim.go](../../internal/git/applier_claim.go) closes every
window on a branch that has an applier, any tip the operator did not push is a `ForeignCommit` for
every applier on the branch, and `IncomingChanges` in [git.go](../../internal/git/git.go) compares
two SHAs. No production path computes which files a commit changed.

With the graph, a pulled commit gives `ChangedNodes` and a reach: close only the windows it reaches,
send `ForeignCommit` only to the appliers it reaches, and replan only those windows. The
spike's step 2 found commits the graph skips that a read set cannot. This is mostly new behavior;
the code it removes is the branch-wide reaction, small in lines and large in effect. The replay
after a rejected push (`replayOntoRemote`) stays: Git correctness relies on it.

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
per-branch graph kept with `Update`, which re-renders only the builds a commit reaches and reuses the
rest, is the one cache these share; a build's recorded reads say exactly which files it depends
on. The spike measured the render seam at 3 ms per root once it parsed the tree once; the writer's
own render path still parses and writes the whole scan per root, which makes its render check grow
with the square of the folder (see the
[knowledge file](spike/dependency-graph-knowledge.md#open-observations)).

### Unaffected

Attribution, the dye and placement ([dye.go](../../internal/manifestanalyzer/dye.go),
[overrides_attribution.go](../../internal/manifestanalyzer/overrides_attribution.go),
[placement.go](../../internal/manifestanalyzer/placement.go)) are what the graph reads through
`TreeRenderer`; they stay, and the graph adds "who else consumes this source" before an edit
route is chosen. `.gittargetignore` rules are inputs to the graph. Apply windows, withheld fields
and apply ownership work on fields and managed fields, not files. The rule that `GitTarget`s never
nest stays.

## Where it is worth most

In order of what a user notices:

1. **Concurrent windows over overlays and shared folders.** Today one overlay window serializes the
   whole branch. With the graph, a window waits only for windows it reaches, and G1 and G2
   stop serializing.
2. **Pushes that close only what they touch.** A push to one team's folder stops closing every
   other team's window and stops re-arming every applier.
3. **Applier binding that is checked.** A claim naming an applier that does not apply the folder
   becomes a condition, not a silent mismatch.
4. **Writing into substituted folders.** The writer knows a folder is substituted before it writes
   a live value back over a token, instead of relying on a token heuristic and the live fence.
5. **Cheaper flushes in large kustomize trees.** Verification renders the reached roots, not all.
6. **Explanations.** A close reason or a status message can name the chain between two windows
   (`Explain`) instead of `unproven_footprint`.

## What it costs, and what must stay conservative

- **Build and update cost.** A graph of 1,808 files takes 1.1 s to build fresh (1.4 s on one
  core). `Update` after one value change takes 130 ms (174 ms on one core, 122 MB of garbage),
  down from 643 ms: it renders only the builds the change reaches, and takes over parsed files and
  deployer transforms by content. It still draws the whole graph again, so an edit to one app
  costs about 0.1 ms per file of the repository, however small the app. There is no cheaper graph
  without renders: it could not see a deployer a build changes. See the spike's
  [performance section](spike-2-0-dependency-graph.md#performance).
- **Narrow targets pay more than today.** Today's render check costs 4 ms for a `GitTarget` over
  one app's folder, and nothing for a folder of plain files; the graph of the whole repository
  around it costs 130 ms an update. For a `GitTarget` over a whole monorepo it is the other way
  round: today's check takes 8.2 s at 1,808 files, because it parses the folder again for every
  root. Until a complete flush is measured both ways, keep the graph off the write path: build it
  after the push, and compare in shadow mode.
- **Gaps remain.** Charts, `ResourceSet`s, Argo CD plugins, Jsonnet, `kustomize` options other than
  components, `.argocd-source` overrides, generators other than git directories, a parent's Flux
  `patches` that may rewrite a child, remote bases, unbound sources and files no one reads are
  gaps. A change that reaches one falls back to today's answer, so the conservative paths
  (serialize, render everything, close everything) remain as the fallback, not as the default.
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
- **The tests are a model, not the evidence.** They found what the first round missed, but they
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
| A. The graph in production, in shadow mode | `internal/depgraph` without its test scaffolding, one graph per branch worker kept with `Update` per commit; every decision it would make is logged beside the one today's code makes | Nothing yet; the spike's tests and `RenderedView` and `planCandidate` move with it |
| B. Verification through `Settle` | `renderPrecondition` re-renders reached roots, with a gap meaning all | The loop over every render target in `render_verify.go` |
| C. Footprints from the graph | Admission compares event touch sets over the graph | Most of `footprint.go`, the proof half of `window_admission.go`, how the fan-in count is computed (the refusal stays), and the read-scope walk |
| D. Incoming commits and appliers | A pull diffs trees; windows and appliers are chosen by reach; claims are checked against `applies` edges | The branch-wide push-hint close and `ForeignCommit` for all |
| E. Substitution from the graph | The fidelity gate asks the graph | `render_fidelity.go`, most of the gate's guessing |

Step B is the smallest and proves the cache and `Settle` on the commit path; step C is the one
users feel. Each step keeps the fallback for a reached gap.
