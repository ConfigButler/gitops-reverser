# The dependency graph on the write path

> **spec**: current behavior. The code cites this page by step; change one, change the other.
> Index: [`../INDEX.md`](../INDEX.md)

The dependency graph ([internal/depgraph](../../internal/depgraph/graph.go)) decides, on the write
path, what a change reaches. Its API, rules and evidence are in
[Spike 2.0](../future/spike-2-0-dependency-graph.md), its corrected assumptions in
[knowledge](../future/spike/dependency-graph-knowledge.md), and its costs in
[performance](../future/spike/dependency-graph-performance.md). What is next for it is in the
[plan and backlog](../future/dependency-graph-plan-and-backlog.md).

## What each step decides

Code comments name these steps.

| Step | What the graph decides | Where | Merged |
| --- | --- | --- | --- |
| 0 | Nothing yet: the graph updates by pieces, costing what a change reaches | [drawing.go](../../internal/depgraph/drawing.go) | #523 |
| 1 | The writer's reads, the store's builds, fan-in | [tree_view.go](../../internal/git/tree_view.go), `fanInPrecondition` | #529 |
| 2 | Which roots verification compares (`RootsSettled`) | [render_verify.go](../../internal/manifestanalyzer/render_verify.go) | #529 |
| 3 | Which windows depend on each other: a window's touch is its plan | [window_touch.go](../../internal/git/window_touch.go) | #529 |
| 4 | Which deployers an applier binds (`Bind`, `AppliesFolder`) | [applier_binding.go](../../internal/git/applier_binding.go) | #529 |
| 5 | Which windows and appliers an incoming commit reaches (`Incoming`, `ApplyScope`) | [incoming.go](../../internal/git/incoming.go) | #529 |
| 6 | What a deployer substitutes, for the token fence (`AppliedOf`) | [substitution_fence.go](../../internal/git/substitution_fence.go) | #529 |
| 7 | Nothing new: five defects of steps 3 to 6 | Across the worker and the graph | #530 |
| 8 | Which objects an ignored file declares (`ObjectsNamed`) | `secondCopyPrecondition` in [plan_flush.go](../../internal/git/plan_flush.go) | #532 |
| 9 | Which files the generators a folder's builds run read, before the ignore patterns (`GeneratorInputsRun`), and what else reads one (`ReadersOf`) | `scanSubtree` in [tree_view.go](../../internal/git/tree_view.go), `removeGenerated` in [generator_write.go](../../internal/git/generator_write.go) | #533 |

What stays outside the graph: which kustomizations are roots (`renderRoots`, the graph's own
definition), placement, the write policies (the write jail, fan-in, same-object serialization,
`concurrency: Serial`, holds, barriers, withheld fields), and cluster observations (field-manager
ownership; the unheld appliers of a `GitRepository`, which are a graph input).

## Rules that hold

1. **The graph leads, with no shadow phase.** Where the graph answers a question, the code that
   approximated the answer goes in the same pull request.
2. **One graph per branch worker, in memory, updated by pieces.** A graph is immutable; an update
   shares what the change left alone.
3. **The view is the tree the next commit records**, compared by blob with the checkout's index
   whenever a decision asks, so no transition needs a hook.
4. **Trees change the graph; events change intent.** A planned write is a candidate graph of its own.
5. **A window's touch is its plan,** made in memory over the view as its commit makes it.
6. **A gap is an answer.** Where the graph runs out of evidence, that one decision takes its coarsest
   answer: serialize, compare every root, close every window, affect every applier. A shape the graph
   does not model costs precision, never correctness.
7. **Only the worker goroutine builds, updates and renders,** and the view's `TreeRenderer` is the
   only code that runs kustomize on the write path.

## What the defects taught

Each defect of step 7 was a shape no model drew. A fix adds its shape to a model, or says why a
described case is enough.

| Wrong assumption | Rule that holds | Pinned by |
| --- | --- | --- |
| A folder a higher root includes reads only what the roots inside it read | The graph draws every `GitTarget`'s folder as its writer builds it | `TestWindowTouch_AnOverlayAClusterRootIncludesReadsItsBaseForEveryTouch` |
| An object is the same object in every cluster | A key across `GitTarget`s holds the cluster (`clusterObject`) | `TestIncoming_AnEditInOneClusterLeavesAnotherClustersApplyAlone` |
| A claim's applier is held | `Held` is `InControl` `True`, or not reported | `TestIncoming_APushOutsideTheFolderOfAnApplierItsClaimReleasedClosesItsWindow` |
| A resync plans like a live write | One constructor sets every field a plan reads (`targetWriteBatch`) | `TestSubstitutionFence_AResyncOfASubstitutedFolderKeepsTheToken` |
| An applier is declared in the repository it applies | One the tree does not declare is drawn from the object its claim read (`Applier.Declaration`); a declaration in the tree comes first | `TestObservedApplier_AppliesWhatItsDeclarationApplied` |
| An undeclared applier applied last what its object says now | Once its object changed, its scope is unknown until it applied another revision (`ChangedSinceApplied`); a change made while the operator was down is [not seen](../what-we-do-not-do.md#notice-that-an-undeclared-applier-changed-while-the-operator-was-down) | `TestIncoming_AnUndeclaredApplierThatChangedPrunesWhatItAppliedBefore` |
| An applier is known by its name | An observed applier is keyed by name and path (`nodeKey`) | `applier-bindings/two-clusters-run-the-same-applier-name` |

## Tests that decide a change

- **Equality.** After every update in every described scenario, generated sequence and corpus
  mutation, the incremental graph equals `New`.
- **The output model.** Flux's own generator and substitution, and Argo CD's repo server rules,
  decide which outputs a change alters; `Reach` and `Settle` must cover each. It shares no helper
  with the graph.
- **The window models.** Every set of windows the graph calls independent composes in every close
  order, and every window an incoming commit's appliers would overwrite closes. `task test` runs
  them at 32 scenarios, `task test-models-deep` at 400.
- **The worker's reference model.** Decides dependence in its own terms. Where it mirrors a known
  bug, the bug is in the plan or the backlog, not taken as safe.
- **Faults.** Every rule has a fault the tests catch.
- **Flatness.** The work an isolated edit does does not grow with the number of unrelated apps.

## Costs

The figures are in [performance](../future/spike/dependency-graph-performance.md#results).

- **Update.** A value edit takes 4 to 10 ms from 10 to 2,222 apps. An edit that reaches a cluster
  root renders it again: 82 ms at 222 apps, 5.3 s at 2,222.
- **Fresh build.** Once per worker start: 1.4 s at 2,006 files and 25 s at 20,006.
- **Memory.** About 37 KB per manifest retained; a build peaks at about twice that. A file of
  any other type costs its path and its blob hash, whatever its size, and so does YAML or JSON over
  16 KiB that declares no object and is no kustomization
  ([large files](gittarget-folder-rule.md#large-files)). No Git object cache outlives an update.
  Parsing one file of many objects near the 10 MiB limit peaks at several hundred MB.
- **Queue latency.** An update runs on the worker goroutine; `git_view_update_duration_seconds`
  records it ([interpreting metrics](../interpreting-metrics.md)).

## What the graph does not model

Each is a gap ([what is modeled](../future/spike-2-0-dependency-graph.md#flux-and-argo-cd-what-is-modeled-and-what-is-assumed)),
and a change that reaches one gets the coarsest answer of the same query. Over the layout corpus,
half of all changes reach a gap; each gap modeled later is precision gained, never a correctness fix.

- Helm rendering, Flux `ResourceSet`s, Argo CD config management plugins and Jsonnet,
  `.argocd-source` overrides, `ApplicationSet` generators other than Git directories, a parent's
  Flux `patches` that may rewrite a child, remote bases, and unbound sources.
- Source ignores: source-controller's default exclusions, `spec.ignore` and `.sourceignore`.
- Cluster and external inputs: `substituteFrom`, live Secrets, other repositories.
