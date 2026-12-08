# The dependency graph in production

Status, 2026-12-08: steps 0 to 7 are merged. Steps 1 to 6 went in as one pull request (#529), and
step 7 (#530) fixed the five defects found in them after it was built: three let a window stay open
or an applier's write through where it should not, and two refused or misjudged a `GitTarget` that
works ([the defects step 7 fixed](#the-defects-step-7-fixed)). Step 8, on `helm-chart-recognition`,
takes the two correctness follow-ups and recognizes Helm charts in a `GitTarget`'s folder
([next](#next)). The rest is cost and precision.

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
renders.

What the graph does not replace are the policies over its answers (the write jail, the fan-in
refusal, placement, same-object serialization, `concurrency: Serial`, CommitRequest holds, apply
barriers, withheld fields and the replay after a rejected push) and observations of the cluster
(field-manager ownership, the objects that apply a `GitRepository`). The policies stay and ask the
graph. An observation a decision needs becomes an input to the graph.

## Where it stands

| Step | What the graph decides | State |
| --- | --- | --- |
| 0 | Nothing yet: the graph updates by pieces | Merged (#523) |
| 1 | The writer's reads, the store's builds, fan-in | Merged (#529) |
| 2 | Which roots verification compares | Merged (#529) |
| 3 | Which windows depend on each other | Merged (#529) |
| 4 | Which deployers an applier binds | Merged (#529) |
| 5 | Which windows and appliers an incoming commit reaches | Merged (#529) |
| 6 | What a deployer substitutes, for the token fence | Merged (#529) |
| 7 | Nothing new: five defects of steps 3 to 6, and their siblings | Merged (#530) |
| 8 | Which objects the folder declares outside the files the writer manages | Being built |

Steps 1 to 6 are one pull request (#529). Steps 7 and 8 are one pull request each. The next release
waits for step 8.

## The defects step 7 fixed

Step 7 (#530) fixed five defects found in steps 3 to 6 after #529 was built. Each was one instance
of a kind of mistake, so each fix also checked the code for the others, and each has a test named by
its use case that fails without the fix.

| # | Defect | What went wrong | Fixed in |
| --- | --- | --- | --- |
| 1 | A `GitTarget` whose folder a higher root includes read nothing outside it | A base edit counted as independent of the overlay's windows, and what the writer committed depended on the close order | The graph's state and `ReadScope` ([engine.go](../../internal/depgraph/engine.go), [queries.go](../../internal/depgraph/queries.go)), `Settle` ([graph.go](../../internal/depgraph/graph.go)), `objectNodes` ([window_touch.go](../../internal/git/window_touch.go)) |
| 2 | An apply window keyed edits without the cluster | An edit of `Deployment/shop/api` in cluster A withheld Flux's write of the same identity in cluster B, and scheduled repairs nobody needed | [apply_window.go](../../internal/git/apply_window.go), [withheld_fields.go](../../internal/git/withheld_fields.go), [applier_claim.go](../../internal/git/applier_claim.go) |
| 3 | A claim's applier counted as held whatever `InControl` said | An incoming commit outside the applier's folder spared a window that the applier, reconciling on its own, overwrote | `observedApplier` in [applier_binding.go](../../internal/git/applier_binding.go), [incoming.go](../../internal/git/incoming.go) |
| 4 | A resync planned without the `GitTarget`'s applier | No substitution was predicted, so the first materialization of a folder with an inline `${REGION}` was refused by the fidelity check | `targetWriteBatch` in [plan_flush.go](../../internal/git/plan_flush.go), [resync_flush.go](../../internal/git/resync_flush.go) |
| 5 | Appliers of one name shared one graph node | With production and staging both running `flux-system/apps`, each bound both paths: staging "applied" production's folder, so `PathNotApplied` and apply scopes were wrong | `nodeKey` in [graph.go](../../internal/depgraph/graph.go), `Bind` in [appliers.go](../../internal/depgraph/appliers.go) |

### 1. A folder a higher root includes has the read scope of its own build

`clusters/prod` includes `overlays/prod`, which includes `base`, and a `GitTarget` writes
`overlays/prod`. `ReadScope` collected the reads of the render roots inside the folder, and
`overlays/prod` is not a root of the tree, so the scope was empty and complete. The writer does
build `overlays/prod` on its own, and that build reads `base`. So a window in the overlay, planned,
coarse or a resync, touched or read nothing in `base`, an edit there was independent of it, and
replanning the overlay's window after the base edit changed what it committed.

- **Fix.** The graph draws the builds of each `GitTarget`'s folder alone, as the store makes them
  (`TreeRenderer.RenderTargetsUnder`), whether or not a higher root includes the folder. Such a build
  counts as a use, like a deployer's, not as a root, so fan-in (`RenderRootsReading`) and what a
  reference resolves to are unchanged. `ReadScope` reads these builds, and a window's touch holds its
  object as the folder's own build renders it (`TargetBuildObjects`).
- **`Settle` settles a render-target status both revisions agree on.** A build's status as a render
  target is a node of its own, and an edit to the kustomization that includes the build forces it.
  With the base's build now drawn, the overlay's own tag edit reached the base's objects through
  that node, and the settled pair "the overlay pins the tag" lost its precision. The node stands for
  the status alone, so when both revisions hold the build as a root, or both do not, nothing
  downstream changes through it.
- **Siblings.** `RootsSettled` and `HoldsRender`: verification compares a build the graph holds no
  render of on every write, which covered the folder's own build before; now it compares that build
  when `Settle` reaches it. `RenderRootsReading` stays over roots, on purpose.
- **Tests.** The lost-intent pair under a cluster root depends for the planned touch, the coarse
  touch and a resync (`TestWindowTouch_AnOverlayAClusterRootIncludesReadsItsBaseForEveryTouch`, and a
  named case of `TestWindowPairGraph_SkipsOnlyIndependentPairs`). The window pair model's tree has
  the cluster root on odd seeds and scripts the lost-intent pair under it on one seed in eight, with a
  floor; it fails without the fix. Faults `read-scope-roots-only` and `target-builds-not-drawn`.

### 2. Edits are keyed by cluster as well as object

Several `GitTarget`s on one branch can watch several clusters, and the same identity can exist in
each. Since #529, an apply window records the edits of every `GitTarget`, and they were keyed by
`objectKey` (group, resource, namespace, name), so a write by Flux in one cluster was judged against
an edit made in another.

- **Fix.** A key that spans `GitTarget`s is a `clusterObject`, built from an event or from a cluster
  and an `objectKey`, never from the object alone: the apply window's edits and carried edits, the
  flush's edits, and the lookup that keeps an object's accepted version. An applier judges and
  records only the events of the clusters of the `GitTarget`s that name its claim, as the watch names
  them on each event (`Event.SourceCluster`). A repair goes only to appliers of that cluster.
- **Siblings.** The other callers of `objectKey` (`apply_ownership.go`, `render_fidelity_hold.go`,
  `resync_flush.go`, the withheld-field record) stay within one `GitTarget`, which watches one
  cluster, and keep it.
- **Tests.** `TestIncoming_AnEditInOneClusterLeavesAnotherClustersApplyAlone`: two `GitTarget`s on
  one branch, two clusters holding the same object, the apply window and the withheld-field record.
  The worker's reference model runs team-b on a second cluster on the seeds whose applier applies
  team-a's folder alone (a shared applier puts both folders in one cluster), and draws a Flux write in
  team-b's cluster over an edit there while team-a's applier is out, with a floor. Two clusters alone
  would not have caught the defect, as that model's applier writes only team-a's objects. The old key
  fails seed 7.

### 3. An applier its claim does not hold is not held

`observedApplier` set `Held: true` for every claim, including one whose `InControl` is `False`
(releasing, or not yet holding). Such an applier reconciles every revision on its own interval. The
flush already treated it so (`appliesOnItsOwn` makes its scope everything), but an incoming commit is
judged by the graph, which expected it to apply only when asked and only what the move reaches. A
commit outside its folder spared a window it then overwrote, and no flush followed to close it.

- **Fix.** `Held` is the claim holding the applier: `InControl` `True`, or not reported. An applier no
  claim holds is affected by every move (`depgraph.Incoming`), so the window closes. `Held` is part
  of the graph's options, so a change of `InControl` redraws the binding at the next catch-up. An
  applier a claim names is judged once, with its claim, not again among the unheld ones.
- **Siblings.** The plan expected `Held` to also decide whether the observed path restricts the
  binding. It does not: `Bind` restricts by `Path` alone, and `Held` only words the evidence, so a
  released applier keeps its path and no split was needed. The apply window and `AppliesFolder` do
  not read `Held`. `takeReasons` now leaves a `ForeignCommit` pending for a released applier on every
  move; its request fails before it operates (`claimInControl`), as it did before for a move that
  reached it ([next](#next)).
- **Tests.** `TestIncoming_APushOutsideTheFolderOfAnApplierItsClaimReleasedClosesItsWindow`, which
  also spares the next window once the claim holds the applier again. Scenario
  `applier-bindings/applier-released-by-its-claim-keeps-its-path`.

### 4. A resync plans with the same batch as a live write

A live write set the batch's `target`, `applier` and `pruneMode` after `newWriteBatch`;
`resyncBatch` set only `target`. Without the applier, step 6 predicted no substitution, so a
snapshot that renders `${REGION}` as `eu-west` failed the fidelity check, and a folder that is
supported for live writes could not be materialized.

- **Fix.** `targetWriteBatch` makes the write batch of a `GitTarget` that plans writes, live or
  resync, and every field a plan reads about the `GitTarget` is set at construction (`batchTarget`).
  The acceptance scans, which plan nothing, build theirs with `newWriteBatch` and ask for no applier.
- **Siblings.** No other field a plan reads about its `GitTarget` is set after construction; the
  fields set later are the batch's own state.
- **Tests.** `TestSubstitutionFence_AResyncOfASubstitutedFolderKeepsTheToken` and
  `TestSubstitutionFence_AResyncOverAnInlineVariableIsRefusedByName`.

### 5. An applier is bound by name and observed path

The graph keyed an applier node by kind, namespace and name (`Applier.Key()`). Two clusters that
both run `flux-system/apps`, each at its own path, shared one node, and each binding got both paths.
Step 4's two-cluster scenario observed one applier, so it did not show this.

- **Fix.** An observed applier's node, and `Bind`, are keyed by kind, namespace, name and the path it
  was observed applying (`nodeKey`). An applier observed without a path keeps the bare key and binds
  every declaration of its name, as before. The index (`appliersByKey`) stays by name: a deployer
  finds the appliers of its name there, and reads them all.
- **Siblings.** The incoming answers are keyed by the whole `Applier` value, path included, and
  `addObservedAppliers` keys by path already.
- **Tests.** Scenario `applier-bindings/two-clusters-run-the-same-applier-name`, with both
  observed: staging does not apply production's folder, and a move in production's folder affects
  only production's applier. A scenario names one of two appliers of one name by
  `<ns>/<name>@<path>`. Fault `applier-node-ignores-path`.

### Also in step 7

- **A task for the deep model run.** The window pair models run at 32 scenarios in `task test`. At
  400 the composition model takes about 47 minutes, past `go test`'s default ten-minute limit.
  `task test-models-deep` runs both pair models at 400 scenarios with a 150-minute timeout
  (`SCENARIOS` and `TIMEOUT` change it).

Gate, met: each defect's test fails without its fix; the three new faults are caught; the worker's
reference model passes every profile, two clusters included; e2e passes locally (147 specs) and CI
is green. The window pair model passes at 32 scenarios and, at 400, skips 1,379 of 1,782 pairs, none
the reference calls dependent, and all 492 sets of three or more windows it skips compose in every
close order. The incoming-commits model passes at
400 too: the reference closes 697 of 1,394 windows, the graph 788, and the flush after a move the
publication finds closes all 528 windows it must, 51 of them pruned. `task test-models-deep` ran both
in 70 minutes.

## What review of steps 3 to 6 fixed

These were found while #529 was open, and fixed in it.

### Windows and appliers

Every step 5 finding is fixed, each pinned by a worker test in
[incoming_test.go](../../internal/git/incoming_test.go) and, where a window model can draw the shape,
by the model too. Each concerned one guarantee: a window is spared from an apply only when the apply
cannot overwrite what the window holds.

- **A flush looks again at a spared window when the publication changes the tree**
  ([applier_claim.go](../../internal/git/applier_claim.go), `recheckSpared`). A rejected publication
  replays onto a commit from outside, which can put a spared window's object in what the apply of
  the new tip overwrites. The flush records the checkout's resets when it looks at the spared
  windows, and looks again, for every due applier, whenever a reset happened since. It looks only
  then, or for an applier newly due, so the spared windows are not planned again on every wake.
- **A flush reads what the applier applied last** ([incoming.go](../../internal/git/incoming.go),
  `flushScopeOf`). A pruning apply deletes what the applier applied last and the new tip no longer
  holds, whichever commits came between. The flush's scope of an applier is what it applies in the
  checkout's view, together with what it applies in each commit it may have applied last, read as
  a candidate of the view from the diff between that commit and `HEAD`. Those commits are the one
  its last successful apply reported, or, when the worker saw none end, the one the applier's own
  status names, which both claims publish as `status.source.appliedRevision`. A commit not known, or
  one the checkout does not hold (one seen only advertised, the clone being shallow), makes the scope
  everything, and every window closes. So does an applier its claim reports it does not hold
  (`InControl` not `True`): it applies on its own.
- **After an apply that did not succeed, what the applier holds is not known until one does**
  (`unsettled`, `claimUnsettled`). A failed operation may have applied part of a revision no status
  names: Flux writes the inventory before the health checks and moves `lastAppliedRevision` only once
  they pass, and it applies the artifact its source holds, which can be newer than the commit asked
  for. Each failure can add to the inventory, which the next apply prunes from. So no finite list of
  revisions is the scope. Every flush for that applier closes every window until an apply succeeds.
  This happens when the worker sees an operation fail, after a restart whose recorded operation did
  not succeed, and while the claim reads a failed or running operation
  (`status.source.attemptedRevision`; for Argo CD, `appliedRevision` comes from `status.history`, so a
  failed sync no longer displaces the last one that succeeded). A failed attempt of the commit the
  worker saw applied leaves nothing else, and spares the windows as before.
- **A flush looks again when what an applier's scope is read from changes** (`recheckSpared`,
  `scopeInputs`). While a publication waits, the claim can read another applied revision, such as
  one from an Argo CD sync started by hand, with no checkout reset. The flush keeps, per due
  applier, what it read the scope from, and looks at the spared windows again when that changes.
  The last look comes before the attempts go.
- **An apply window guards every edit its commit does not hold**
  ([apply_window.go](../../internal/git/apply_window.go), `judgeBeyondTargets`). The flush checks the
  tip it sends, but the applier applies what its source holds when it reconciles, and a push from
  outside in between can widen that over a spared window. An attempt's window records, from the
  send, the edits of every open commit window and every edit decided after the flush mark, of every
  `GitTarget`, and while it is open every live edit, of every `GitTarget`. A write by the applier's
  managers alone over one of them is withheld, whichever folder the object is in, with a `Repair`
  for that applier and for each applier that covers the object: Flux's field manager is every
  `Kustomization`'s. Since step 7, only the edits and writes of the applier's own clusters count
  ([defect 2](#2-edits-are-keyed-by-cluster-as-well-as-object)).
- **A move that adds an object a window writes depends on the window**
  ([window_touch.go](../../internal/git/window_touch.go), `writesDocumentOf`). A move that adds an
  object at a path of its own in a window's folder touches a document the window does not, and the
  window's create of that object becomes an edit of it. A change's touch carries the identity of the
  object each changed document holds, and depends on a window that writes one of them in its
  folder.
- **The window pair model's reference reads the local commit.** An applier is affected when what it
  deploys differs between the checkout and the replayed tip, not between the remote's two tips: the
  local commit mirrors live edits the cluster runs, so a move the commit undoes or shadows changes
  nothing there. The model's failures past 200 scenarios were each such a move. It passes at 400.

- **The worker's reference model pushes removals from outside.** A push from outside now removes an
  object as a person does: its file goes with its last document, and the file's `resources:` entry
  with it. The two-target profile reaches a flush that closes a window only the tree applied last
  holds at its default seeds, and requires it.
- **A new file in a kustomize root whose `resources:` key is empty is registered.** Removing the last
  entry by hand leaves `resources:` with no value, a YAML null; the writer skipped the entry and
  committed the file unregistered, so kustomize never rendered it. The removals above found it. The
  key is there, so the writer now treats it as an empty list
  ([kustomization.go](../../internal/git/manifestedit/kustomization.go), `resourcesSequence`).

### Steps 3, 4 and 6

The review bot skips the pull request: it holds more files than its limit of 100. Two reviews by
hand found these, each now fixed and pinned by a test:

- **A binding is not proven past a failing build** (step 4,
  [appliers.go](../../internal/depgraph/appliers.go), `feedingGaps`). A build that fails, such as
  one over a remote base, puts its gap on the build that feeds the deployer, not on the deployer.
  The binding looked complete and empty: `AppliesFolder` answered `NotApplied`, stalling a
  `GitTarget` the applier does apply, and a flush spared windows the apply could overwrite. `Bind`
  now counts the gaps of what feeds a bound deployer, up through its builds. A folder that holds
  only a kustomization or bootstrap files has nothing to apply yet: no proven "no" there either.
  Scenario `applier-bindings/bound-applier-whose-build-fails` and two faults.
- **A write that cannot be planned touches its folder as a resync does** (step 3,
  `coarseWriteTouch`). The coarse touch of a write planned before the checkout holds every decided
  write left out what the folder's builds read outside it, and the write's own objects, so it was
  narrower than the plan it stood for: an edit of a base another `GitTarget`'s overlay renders, or
  a second write of the same object, was called independent of it.
- **An empty commit for `CommitEmpty` changes no file.** It kept the bootstrap files a write would
  bring, which its window's plan did not list: the check before commit refused it and the worker
  fell back to one window at a time.
- **A withheld apply over another folder's edit keeps what the edit was**
  ([withheld_fields.go](../../internal/git/withheld_fields.go), `editRecorded`). The edit's
  accepted version was dropped while no applier covering its folder had a window open, so the
  fields the apply reverted were not recorded, and the next edit of the object carried them into
  Git. The worker test follows the object through a second edit and its publication.
- **A flush reads both the commit the worker saw applied and the one the claim reports**
  (`lastApplies`). An applier can apply a revision nobody asked this worker for, such as an Argo CD
  sync started by hand, with automated sync still off.
- **A substitution is predicted only from a deployer the `GitTarget`'s claim binds** (step 6,
  [substitution_fence.go](../../internal/git/substitution_fence.go)). Without one, the tree cannot
  say which deployer runs in the `GitTarget`'s cluster: one only the cluster holds, or another
  cluster's declaration, may substitute another value, and a live edit equal to the tree's
  prediction would be lost. A typed value (`replicas: 3` from `${REPLICAS}`) can be the
  substitution. A write that keeps a substituted token is verified against a render that keeps it,
  so a folder with a kustomization of its own accepts it. A number matches only exactly: two
  integers compare as integers, and an integer and a float compare only up to 2^53, past which a
  float64 cannot tell adjacent integers apart.

## Next

Step 8, one pull request on `helm-chart-recognition`, takes the two follow-ups where a commit can be
wrong, and the folder rule the second one makes safe to ship:

- **A no-op edit committed over a commit from outside.** This is older than #529. The worker
  refuses to replay a write that changes nothing onto a newer remote commit, but a write decided
  while the checkout lagged a push, and first committed after a fetch, commits its stale value over
  the push. The worker's reference model mirrors this behavior today, which records the bug but
  does not show it is safe. Fix it, move the reference model to the intended behavior, and keep a
  regression case.
- **An object the folder already declares in a file the writer does not manage.**
  `.gittargetignore` hides a file from the writer, not from Flux or Argo CD. When an ignored YAML
  file declares an object the operator then writes, the writer writes a second file for it, and a
  folder Flux generates a kustomization for no longer builds: kustomize refuses one object declared
  twice. The graph holds the ignored file's documents (`ObjectsNamed`), so the writer refuses such a
  write and names both files. The same check covers a chart's CRDs and static templates.
- **The folder rule.** A YAML or JSON file that is not ignored and not in a Helm chart must hold
  Kubernetes objects, and JSON manifests are read and edited as JSON. A chart's files are left out
  by default and still parsed, and each template is checked for `{{`: a file without one renders as
  written. Every other file type may sit in the folder, except `.jsonnet`, which Argo CD evaluates.
  The design and its tests are in
  [the files of a `GitTarget`'s folder](gittargetignore-keep-or-drop.md); the move from
  `.gittargetignore` to `spec.ignoredFiles` is the pull request after this one, and does not change
  the check.

The rest is precision and cost, in no fixed order:

- **The cost of drawing every `GitTarget`'s builds** (step 7) is not measured. Before, the writer
  built a folder a higher root includes once per batch; now the graph keeps that build and draws it
  again when what it reads changes. Measure a fresh build, a base edit and memory for the common
  layout of one cluster root over many overlay `GitTarget`s.
- **A released applier is asked to apply on every move.** Since step 7 an applier whose claim does
  not hold it is affected by every incoming commit, and `takeReasons` leaves a `ForeignCommit`
  pending for it; the request fails before it operates and is retried. Asking nothing of an applier
  its claim does not hold, until the claim holds it again and converges, would save the retries.

- **Source ignores.** source-controller leaves `**/.sops.yaml` out of an artifact by default
  (`sourceignore.ExcludeExtra`), and a `GitRepository`'s `spec.ignore` or a `.sourceignore` file can
  change what it leaves out. Neither the graph nor the output model reads source ignores, so a
  `.sops.yaml` in a folder Flux generates a kustomization for is a document Flux cannot decode, the
  generated build is a gap, and an encrypted `GitTarget` applied that way gets the coarse answer of
  every step. Model the defaults, `.sourceignore` and the `spec.ignore` of a `GitRepository` the
  tree declares, in the output model first, then in the graph. A `GitRepository` the tree does not
  declare stays a cluster input, and a gap. The step 5 e2e spec encrypts nothing until then.
- **A memory budget per worker.** A known limitation until then: retained memory is about 37 KB per
  file, and a build peaks at about twice that. A 20,000-file repository does not fit a 1 GiB pod:
  with `GOMEMLIMIT=921MiB` its build peaks at 1,181 MB, and the soft limit does not change that.
  Three workers starting together on it peak at 4.2 GB. Set a budget per worker from these figures,
  and stagger fresh builds.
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
   path.
9. **One pull request for steps 1 to 6.** The steps were built in two, split where the graph's
   inputs change: Git alone for steps 1 and 2, the cluster for steps 3 to 6. Kept apart, every fix
   to the first had to be merged into the second, and the second was too large for the review bot
   to read on its own either; one pull request merges both halves together.
10. **Later steps are one pull request each.** #529 held more than a review can read again, so
    step 7 was not folded into it: its fixes touch six files across the worker and the graph, and
    each deserved a review of its own. Step 8 goes on main the same way.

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
request reads step by step. A green e2e run in CI gates the pull request.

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

Merged (#529).

Delivered:

- **The worker's view is its index** ([the view](#the-view)).
- **The scan comes from the view.** `scanRenderScope` lists the files under `spec.path` from the
  view, classified by `ClassifyEntry` as before, and adds what the folder's builds read outside it,
  as kustomize recorded it. The builds are those the store renders: the folder's own render targets,
  which the view holds whether or not a higher root includes the folder (since step 7).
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
- **The store is kept on the view** ([store_cache.go](../../internal/git/store_cache.go)). A
  worker's views share one store per folder, keyed by a digest of everything the store reads: the
  folder's files by content, the files its builds read outside it, the files of every directory
  they looked into, its links, the declared namespace, and the type mapping with its revision. A
  write elsewhere keeps the store; a folder whose build fails, or a mapping that cannot say when
  its answers change, builds it for every batch.
- **Every view update is timed:** `git_view_update_duration_seconds`, `update` being `fresh` for a
  worker's first view and `incremental` for each catch-up
  ([interpreting metrics](../interpreting-metrics.md)).
- **Review fixes.** A failing root that names a base may read the base's own `kustomization.yaml`,
  so an edit to it is refused while that root fails (fault `own-kustomization-unread`). A build
  that reads a file under an ignored folder fails, whatever a negation of the file's own path says.
  A file the graph cannot hold is asked about the ignore rules before it is called foreign.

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

Merged (#529). Two choices go past the specification below:

- **Every checked intent, not only a governed one, brings its roots.** A root that renders an
  object any intent with a desired object or a removal names is compared. An ungoverned write is
  shadowed the same way: a label the build stamps back renders unchanged, and only the intent's
  root refuses it (`TestPlanFlush_RefusesAChangeToABuildSuppliedField`). An unchecked intent (a
  field patch, a sensitive document) has nothing to compare, and brings no root.
- **A root the graph holds no render of is always compared.** The graph draws the builds of render
  targets, of the folders deployers apply, and, since step 7, of every `GitTarget`'s folder. A build
  it holds no render of is built when asked, and no query can say what a write does to its render.

The graph answers with `RootsSettled` (the builds of the rendered objects `Settle` reaches, and of
any change to a render target's status) and `HoldsRender`. `VerifyBatchRenders` takes the store's
`Builds` for both trees, from the view and the candidate, and a `Reached` predicate; nil compares
every root. Fault `settled-roots-ignore-gaps` breaks the gap rule, and a fallback case catches it.
`TestRenderPrecondition_RefusesAnEditTheOverlayShadows` refuses an edit the overlay's patch
shadows, with `Settle` reaching no root, and fails with the wrong reason ("no render root renders
it") when the intent's roots are not compared. The corpus coverage test requires every changed
rendered output to be in a root `RootsSettled` names, or the answer to be incomplete.

Specified:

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
  ([measurements](spike/dependency-graph-performance.md#against-the-write-path-before-step-2)).
- `renderRoot` in [kustomize_render.go](../../internal/manifestanalyzer/kustomize_render.go).
  `RenderedView`, its only other caller and used only by the window pair tests, moves to those tests
  and renders through a `TreeRenderer`.

Gate, met: the `render_verify` unit tests with the new inputs; every governed write intent is found in a
compared root; the corpus coverage test shows every output a mutation changes is in a compared root;
a scenario where an overlay shadows the edited field is refused, with `Settle` reaching nothing past
the unchanged render.

### Step 3: window admission from the graph

Merged (#529).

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
  that the writer refuses, takes a resync's touch of its folder, what its builds read outside it
  included, with the write's own objects, and depends on every other window of its `GitTarget`
  (`reach_unknown`). A `GitTarget` or checkout that cannot be read depends on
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

Merged (#529).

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

Merged (#529). The review's findings are fixed ([what review fixed](#windows-and-appliers)).

Delivered:

- **Inspection without a reset** ([incoming.go](../../internal/git/incoming.go)). A push notice on a
  busy branch fetches the remote's objects and records where the branch is, without resetting the
  worktree or its local commits. Every observation of a commit the worker did not push records a
  move, from the tip observed before it to the new one, so the worker's own unpushed commits are in
  no move. Moves observed one after another are one delta, so a coalesced push notice is one delta.
- **Affected appliers from the graph** ([depgraph/incoming.go](../../internal/depgraph/incoming.go)).
  An applier a claim holds (`InControl` not `False`, since step 7) is affected when the delta
  reaches a deployer it binds, before the move or after it; an applier no claim holds is affected
  by every move; one the graph cannot bind is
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
- **The apply window guards every unpublished edit**, of every `GitTarget` in the applier's
  clusters: the applier applies what its source holds when it reconciles, which can be newer than
  the tip the flush checked ([what review fixed](#windows-and-appliers)).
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
  changed. A local commit can still hide a remote change from an applier: one that deletes a
  document, with its kustomization entry, which the move edits. The applier is then not affected,
  which is right because the local commit mirrors a live edit the cluster runs already, and its
  replay onto the move keeps the deletion: what the applier deploys does not differ between the
  checkout and the replayed tip. The window pair model's reference compares exactly those, and
  `TestWindowPairGraph_AMoveTheLocalCommitUndoesAsksNothingOfItsApplier` pins the shapes.
- **Base trust stays as it was after the inspection fetch.** Invalidating it would turn the next
  commit into a fetch and reset, a second publication flow; the push, rejected, replays onto the
  move, as before. A flag (`checkoutLags`) tells the refresher to reset an idle branch at once.
- **A window meets a scope by what it writes, not by what its change reaches.** An apply overwrites
  live objects, and a window's live edits are of the objects it writes. Matching its reach would make
  every create in a folder Flux generates a kustomization for meet the scope, since the set's
  membership reaches every object of the set.
- **The graph says what an applier applies; the claims say which applier.** The worker maps a claim
  to its observed applier (`observedApplierOf`).

Gate, met:

- The window pair model with incoming commits
  (`TestWindowPairGraph_IncomingCommitsCloseTheWindowsTheirAppliersOverwrite`), over a tree with a
  shared applier and an unheld one, a pending local commit in about half the scenarios and two
  commits seen as one in half: at 200 scenarios the reference closes 309 of 685 windows, the graph
  393, and it spares 292. The reference shares nothing with the graph. Each scenario also checks the
  flush that follows when the publication finds the move: over the replayed checkout and the tree
  before the move, every window an affected applier's apply overwrites or prunes closes. Every run
  must reach a pruned window; leaving out the tree applied last fails those scenarios. Two commits
  of the alphabet add an object a window creates, at a path of its own, which widens what an
  applier applies over the window: a run of 200 scenarios or more must reach a flush that closes
  such a window. The incoming commit is part of the window admission model too, which finds that
  window's create depends on the commit only through the identity join.
- The worker's reference model, two-target profile: the applier is declared in the tree and applies
  team-a's folder, or the whole repository on even seeds, and pushes are reported through the queue.
  It reads the tree the applier applied last, which is unreadable while the commit was seen only
  advertised, and looks again at the spared windows after a replay. Three seeds in twelve start with
  a push nobody reports that adds a spared window's object while the flush waits for a retry: the
  flush must close that window. A fifth of the pushes from outside remove an object. 100 seeds
  pass; the other profiles pass at 60. Without the second look, or without the tree applied last,
  seeds fail.
- Worker tests over a real Git server ([incoming_test.go](../../internal/git/incoming_test.go)),
  sixteen cases: among them each finding's reproduction, an applier whose last apply is not known,
  one that last applied an older commit, one whose claim publishes what it applied, one its claim
  does not hold, and a failed apply.
- e2e ([incoming_commits_e2e_test.go](../../test/e2e/incoming_commits_e2e_test.go)): a push to
  team-a's folder closes alice's window with `ForeignCommit`, asks team-a's `Kustomization` alone,
  and leaves bob's window in team-b's folder open.
- Three faults, each caught by
  [incoming-commit-and-its-appliers](../../internal/depgraph/testdata/scenarios/applier-bindings/incoming-commit-and-its-appliers.txtar).
  Every described scenario also checks each changed output against the output model.
- One inspection costs 6 ms at 222 apps and 19 ms at 2,222, plus reading the move from the repository
  (25 ms and 196 ms with every object loose)
  ([measurements](spike/dependency-graph-performance.md#an-incoming-commit)).

### Step 6: substitution from the graph

Merged (#529).

Delivered:

- **What a deployer lands, per document.** `AppliedOf` lists, for one document, the object each
  deployer applies of it, with the deployer's namespace and substitution. It is `Predicted` when the
  tree alone decides that object: every variable it reads is set inline (or no source supplies
  variables), the substitution is known to run or not, the deployer rewrites nothing the graph does
  not compute (`patches`, `images`, `commonMetadata`, a name prefix), and no gap feeds it, up the
  chain of deployers. An object an Argo CD manifest generation applies is not predicted.
- **The fence asks it** ([substitution_fence.go](../../internal/git/substitution_fence.go)), for a
  `GitTarget` whose claim binds the deployer: only the claim says which deployer runs in the
  `GitTarget`'s cluster. A live value equal to the prediction, a typed one included, is the
  substitution: no divergence, Git keeps `${...}`, and the write is verified against a render that
  keeps the token. A live value that differs from the prediction too is refused by name. Without a
  prediction, or without a claim, the old refusal stands.
- **`substituteFrom` stays a cluster input.** A token a source fills keeps the old refusal.

Deleted: nothing. `RenderTokenDivergences` stays as the field comparison and gains a prediction
(`RenderTokenDivergencesPredicted`).

Gate, met: writer tests for an inline variable, in a plain folder and in one with a kustomization,
an edit over it, a `substituteFrom` variable, a disabled substitution, a folder no deployer
substitutes and a `GitTarget` that names no claim. Every predicted object equals what the
output model deploys in every described scenario and corpus mutation. Two faults, each caught.
The gate covered live writes only: a resync plans without the applier
([defect 4](#4-a-resync-plans-with-the-same-batch-as-a-live-write)).

### Step 7: the defects of steps 3 to 6

Merged (#530). The five defects, their fixes, the siblings each fix checked, their tests and the
gate are in [the defects step 7 fixed](#the-defects-step-7-fixed). Every one was a case the earlier
gates did not draw: a `GitTarget` a higher root includes, two clusters on one branch, an applier its
claim has released, a resync of a substituted folder, and two observed appliers of one name. The
models now draw the first two shapes, so the next change to these rules is checked against them.

### Step 8: the correctness follow-ups, and charts

Being built on `helm-chart-recognition`: the no-op edit committed over a commit from outside, the
refusal of a second copy of an object the folder declares in an ignored file or a chart, and the
folder rule: YAML and JSON manifests, charts left out and parsed, other files accepted
([next](#next)).

Gate: each follow-up has a test named by its use case that fails without its fix; the worker's
reference model moves to the intended behavior for the no-op edit; a folder holding a chart beside
its manifests, a script and a JSON manifest is accepted, and the corpus report shows the chart
refusals gone; a CRD a chart ships,
or an object an ignored file declares, is refused on a live write and on a resync.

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
  flush must close what the apply prunes, and what a move adds to what the apply overwrites. From
  step 7 its tree also holds a cluster root over an overlay `GitTarget`.
- **Shapes the models must draw.** A rule a model never meets is not tested by it. Each defect of
  step 7 was a shape no model drew; a fix adds its shape to a model, or says why a described case
  is enough.
- **The worker's reference model.** Decides dependence in its own terms. Where it mirrors a known
  bug, the bug is listed under [next](#next), not taken as safe. From step 7 its two
  `GitTarget`s watch two clusters on half its two-target seeds.
- **Faults.** Every rule has a fault the tests catch.
- **Flatness.** Count-based and deterministic: the work an isolated edit does does not grow with the
  number of unrelated apps.
- **The existing suites.** Unit tests of the code a step replaces keep their cases where the behavior
  holds, and change their expectation where the step changes behavior on purpose. e2e runs
  unchanged except for the specs a step names.

## What went

Lines removed from production code, as main holds them:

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
| The root loop of [render_verify.go](../../internal/manifestanalyzer/render_verify.go) | 28 (101 added, the choice of roots) | 2 |
| `renderRoot` and `renderRootWith` | 36 | 2 |
| `RenderedView`, now `deployedView` in the window pair tests | 147, the whole file | 2 |

About 1,600 lines, against an estimate of 1,650: step 1 kept `AttachGeneratorInputs`, which the
estimate counted. The graph package holds about 8,300 lines of production code, so the codebase
grows. What shrinks is the number of models of the question, to one, and the number of windows and
appliers serialized or disturbed without cause.

## Every model of the question

| Question | Answered before by | Answered now by | Step |
| --- | --- | --- | --- |
| Which files a `GitTarget`'s builds read | `resolveReadScope`, `reachableTargets`: `resources` and `patches` only | The builds' recorded reads, from the view | 1, done |
| Which files a generator reads | `KustomizationGeneratorInputs`, `generatorReadsOutside` | The build's recorded reads | 1, done |
| How many roots read a file | `ReachedByMultipleRenderRoots`, `renderRootFanIn`, `OverridesAmbiguousAt` | `RenderRootsReading` | 1, done |
| What a root renders, for the store | `renderChains` | The view's `TreeRenderer` | 1, done |
| Which roots a write is checked in | Every root of the `GitTarget`, `renderRoot` per root | `RootsSettled`, plus the roots that render an intent | 2, done |
| What a window touches and reaches | `footprint`, `footprintIndex`, path prefixes | The plan's changed nodes, `Settle` | 3, done |
| Which windows a resync reaches | `windowsApartFromResync` | The read scope and `Reach` | 3, done |
| Which deployer a source reference names | Nearest candidate by directory | The claim's binding, and the deployment context | 4, done |
| What an incoming commit reaches | Everything | `Incoming` and `ApplyScope` over the move | 5, done |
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
- **Catch-up.** Comparing the index with the view takes 1 ms at 2,000 files and 13 ms at 20,000.
- **Fresh build.** Once per worker start, on the worker goroutine: the worker's first view takes
  1.4 s at 2,006 files and 25 s at 20,006, and retains 708 MB. In the graph package: 1.6 s at
  2,006 files and 27 s at 20,006; on one core 49 s, and 100 s under a 1 GiB container's soft limit.
- **Memory.** Retained memory is about 37 KB per file (73 MB at 2,006 files, 732 MB at 20,006), and a
  build peaks at about twice that. Builds started together add up: three at 20,006 files peak at
  4.2 GB. The event buffer's byte budget does not count graph memory; a budget per worker is a
  follow-up.
- **Queue latency.** An update runs on the worker goroutine, so its time is time later events wait.
  `git_view_update_duration_seconds` records it per update.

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
