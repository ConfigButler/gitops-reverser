# The dependency graph: plan to the release, and backlog

Status, 2026-12-08. The dependency graph ([internal/depgraph](../../internal/depgraph/graph.go))
decides, on the write path, what a change reaches. Steps 0 to 7 are merged (#523, #529, #530). One
pull request, #532, remains before the release. Everything else is in the [backlog](#backlog). The
situations all of it serves, and what a team sees in each, are in [adopting a
repository](adopting-a-repository-use-cases.md).

The order of what follows the release: safe adoption first, then refusals a team can fix from their
message, then evidence from real repositories, and Helm last. Fully reversing Helm, writing a live
change back through a chart or its values, is not expected soon. What #532 does with charts is
groundwork: it reads them, so the operator can move in that direction one small step at a time.

The graph's API, rules and evidence are in [Spike 2.0](spike-2-0-dependency-graph.md), its corrected
assumptions in [knowledge](spike/dependency-graph-knowledge.md), and its costs in
[performance](spike/dependency-graph-performance.md).

## The plan

| Pull request | What it gives a team | Gates the release |
| --- | --- | --- |
| [The folder rule](#the-release-the-folder-rule-532), #532 | A folder holding a Helm chart is accepted; no second copy of an object an ignored file declares; a folder is adopted without a commit to it, docs and a license ignored by default; no stale value over a push; a live edit waits only for its own type | Yes |

### The release: the folder rule, #532

One pull request, on `helm-chart-recognition`, because every part of it changes what a folder may
hold or the `GitTarget` API, which is much harder to change once a release is out. There are no
users, so nothing needs a migration. It goes in as one commit per part:

1. **Helm charts are recognized and scanned.** A chart's files are never managed, written or placed
   into, and need no ignore pattern. Their metadata, values and schema are parsed, and every
   template is checked for `{{`, for the scan report. A file of a chart that does not parse is a
   diagnostic in the report, never a refusal ([charts](#charts)).
2. **No second copy of an ignored object.** A write that creates an object an ignored file already
   declares is refused, naming both files ([no second copy](#no-second-copy-of-an-ignored-object)).
3. **`spec.ignoredFiles` replaces `.gittargetignore`**, which is deleted
   ([below](#specignoredfiles-replaces-gittargetignore)).
4. **No stale value over a push.** The worker refuses to replay a write that changes nothing onto a
   newer remote commit. But a write decided while the checkout lagged a push, and first committed
   after a fetch, commits its stale value over the push. The worker's reference model mirrors this
   today, which records the bug and does not show it is safe. The fix moves the model to the
   intended behavior and keeps a regression case.
5. **Live capture waits per type, and fails for the whole target.** Today the render-fidelity gate
   opens a `GitTarget`'s live writes only once every watched type has reported its first resync
   ([render-fidelity.md](../design/support-boundary/render-fidelity.md) makes that denial
   deliberately target-wide). One big list, or one type whose first resync is refused, holds the
   live edits of every type; past 10 minutes they are dropped for a fresh snapshot, which commits
   the state without its authors. After #532 a live edit waits only for its own type's first
   resync, and a divergence anywhere still fails the whole `GitTarget` at once
   ([live capture per type](#live-capture-per-type)).
6. **Docs, licenses and Git files are default ignore patterns**, read before `spec.ignoredFiles`,
   instead of a fixed role in code, so an entry takes one back: `!*.md` returns Markdown to a
   feature that manages it ([the folder rule](#the-folder-rule)).

Every refusal the folder rule adds or changes names the file or object, the conflict and the fix
([what a refusal looks like](adopting-a-repository-use-cases.md#what-a-refusal-looks-like)).

Tests, each named by its use case:

- a folder holding a chart beside managed manifests is accepted, and so is the corpus fixture
  `2-rendered/helm-chart`; [support-today.md](../../test/fixtures/gitops-layouts/support-today.md)
  is regenerated without the chart refusals
- a chart with a subchart, a packaged subchart and a `.helmignore`; a chart at the root of
  `spec.path`, or a `spec.path` inside a chart, is refused with its own message; a `Chart.yaml`
  without `version` makes no chart
- a template holding `{{` only in a quoted value is a template; one without `{{` is static
- a watch event for a CRD a chart ships in `crds/`, or for an object of a static template, is
  written as usual: chart membership adds no refusal; with `chart/` in `spec.ignoredFiles`, the same
- a chart whose `values.yaml` or `values.schema.json` does not parse is a diagnostic in the scan
  report, and the folder is accepted
- a watch event for an object an ignored file declares is refused, naming both files, on a live
  write and on the first resync of a new `GitTarget`; a
  document without a namespace matches any namespace; an ignored file declaring an object the
  `WatchRule` leaves out refuses nothing
- two watched types of a new `GitTarget` resync in either order, one of them in conflict: the other
  commits, the refusal names the conflicting type, a live edit of the other type is committed at
  once, a live edit of the conflicting type is held, and a resync of it after the fix clears the
  refusal and commits the held edit
- a live edit of one type while another type's first resync is still listing is committed without
  waiting; a divergence found in any type refuses every type's live edits
- a `CommitRequest` whose window holds only a clean type: the window commits, and the save fails
  while another type is pending, then succeeds once every type is clean
- an ignored JSON manifest declaring a watched object: the refusal says to rewrite it as YAML or
  leave the object out, never to remove the pattern
- a write placed under a chart directory is refused
- a folder holding scripts is accepted by `spec.ignoredFiles` with no commit to the repository; a
  pattern that matches everything is rejected at admission; a pattern over a path the operator
  writes refuses the flush; a `.gittargetignore` left in a folder refuses nothing and is reported
- the no-op edit committed after a fetch over a push is not committed
- a license, docs and Git files are ignored with no entry; `!*.md` takes Markdown back, and a
  Markdown file nothing reads then refuses the folder; a build that reads a file a default ignores
  is refused, naming the entry that takes it back
- every refusal kind of the folder rule carries its fix in its message
- end to end: a folder holding a license, docs, scripts and a chart is accepted with
  `spec.ignoredFiles: [scripts/]` and mirrors a watched ConfigMap, then `!*.md` refuses it naming
  `docs/guide.md`; a watched ConfigMap an ignored manifest declares is refused naming the file

#### `spec.ignoredFiles` replaces `.gittargetignore`

A platform team points a `GitTarget` at a folder an application team owns. Today, to go on, someone
adds `.gittargetignore` to the application team's repository before the operator has written
anything: the platform team asks another team to change its repository to try a tool. With
`spec.ignoredFiles` the patterns sit where `spec.path` sits, in the `GitTarget` the platform team
owns, and the folder is accepted without a commit to it.

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: shop
spec:
  path: apps/shop
  ignoredFiles:
    - scripts/
    - deployments/
    - legacy/*.yaml
    - "!legacy/keep.yaml"
```

- **Syntax is exactly `.gitignore`.** Each entry is one line, matched relative to `spec.path`, later
  entries overriding earlier ones, `!` negating. The parser is go-git's own, fed from the list.
- **A list, not one string.** CEL checks each entry, and an error names it. Order matters for
  negations, so the list is atomic (`+listType=atomic`).
- **Patterns that match everything fail at admission:** `*`, `**`, `/`, `*.yaml`, `*.yml`.
  Whether a pattern matches a path the operator writes depends on the tree, so it stays a write-time
  check ([the shadowing invariant](#the-shadowing-invariant)).
- **The patterns are an option of the graph.** The graph draws `.gittargetignore` as an input of its
  `GitTarget` today ([routing.go](../../internal/depgraph/routing.go)), so a commit that edits it
  closes the `GitTarget`'s windows. An edit of the `GitTarget` closes them already.

All support for the file goes. The operator no longer reads it. A copy left in a folder, which the
old bootstrap wrote, refuses nothing; the `GitTarget` names it in `status.placement.obsoleteFiles`
and in its `LayoutResolved` message, and the operator logs a warning once, so its patterns get moved
to `spec.ignoredFiles` and the file removed. Deleted: the file loading (`LoadGitTargetIgnore`,
`loadRootGitTargetIgnore` in [gittargetignore.go](../../internal/manifestanalyzer/gittargetignore.go),
and the view's `gitTargetIgnore` in [tree_view.go](../../internal/git/tree_view.go)), the root-file
special case and the refusal of a nested copy in `ClassifyEntry`, the graph's edge from the file to
its `GitTarget`, and the file in the
[bootstrap template](../../internal/git/bootstrapped-repo-template/). The matcher stays, built from
the list. `README.md` stays in the template, and so does `.sops.yaml` when the `GitTarget` encrypts,
since a ready `.sops.yaml` is the easiest way for a team to start with SOPS. The e2e spec
([foreign_content_e2e_test.go](../../test/e2e/foreign_content_e2e_test.go)) moves to the field.

The cost: the patterns no longer travel with the content they describe. A pull request that adds a
`scripts/` folder needs a matching change to the `GitTarget`, and until then the folder is refused,
naming the file and the field. That is the point: the platform team decides what the operator
leaves alone.

## The folder rule

What a `GitTarget`'s folder may hold after #532. The rule follows the appliers:
Flux's generated kustomization for a plain folder decodes every `.yaml` and `.yml` file under the
path and fails the whole build on one that is not Kubernetes (`scanManifests` in
`fluxcd/pkg/kustomize`). Argo CD's directory source reads `.yaml`, `.yml`, `.json` and `.jsonnet`: a
JSON file that is not one object with a kind fails the whole generation, a YAML file that does not
decode fails it once it looks like a manifest, and a `.jsonnet` file is evaluated (`argoDecode` in
[deployers.go](../../internal/depgraph/deployers.go) follows the repo server).

| File | Role |
| --- | --- |
| `.yaml`, `.yml` holding Kubernetes objects | Managed |
| `kustomization.yaml`, `kustomization.yml` | Build directive: read and acted on, never ignorable |
| `README.md`, `.sops.yaml` | Operator file, never ignorable |
| A values file a release names, a file a `configMapGenerator` reads | Read-only input, or written through the generator |
| Any file under a chart directory, ignored or not | Chart material: scanned, never managed, written or placed into |
| A file a default pattern or a `spec.ignoredFiles` entry matches | Ignored: never managed; inspected only to [refuse a second copy](#no-second-copy-of-an-ignored-object) |
| Any other `.yaml` or `.yml` | Refused: YAML with no recognized role |
| Any other file, `.json` and `.jsonnet` included | Refused as foreign |
| A symlink, a submodule | Refused: a writer could follow a link out of the folder |

Non-Kubernetes YAML is allowed when it has a recognized role, a chart's file, a build input, patch,
generator input or values file a release names, or the operator's `.sops.yaml`, or when it is
ignored. A suggestive name such as `values.yaml` alone is not a role. YAML with no recognized role
refuses the folder.

An operator file, a build directive and a chart's file are matched before the ignore patterns, so a
pattern cannot hide the operator's own files, silence a kustomize refusal, or change what a chart's
file is: `chart/` in `spec.ignoredFiles` changes nothing. The ignore patterns are matched next, so a
team can leave out a manifest.

The ignore patterns start with defaults, read before `spec.ignoredFiles`: `*.md`, `*.markdown`,
`LICENSE`, `LICENCE`, `COPYING`, `NOTICE` (each also with `.txt`), `.gitignore`, `.gitattributes`,
`.gitkeep` and `.keep`. A folder holding docs and a license needs no entry. They are patterns, not a
fixed role, so a later entry overrides one as in any `.gitignore`: `!*.md` takes Markdown back, for a
feature that manages it, such as a folder's Markdown as a website's ConfigMap. An entry that repeats
a default is harmless. The defaults are prepended in code, not set as a schema default on the field:
setting the field would replace a schema default, and a team adding `scripts/` would find its other
Markdown refused.

### Unknown file types stay refused

A file in no role above refuses the folder until a pattern names it. This is the reversible choice.
Refusing a file type today and accepting it later breaks nobody; accepting it today and refusing it
later breaks every folder that holds one. And a reason to refuse can appear later: an applier that
starts evaluating a new file type, as Argo CD evaluates `.jsonnet` and a config management plugin
may read any file, makes a folder the operator cannot model.

`spec.ignoredFiles` removes most of the cost of being strict: naming `scripts/` no longer needs a
change to the team's repository. Widening the accepted list later, with evidence of what folders
hold, stays an additive change.

Jsonnet stays refused. Supporting it would mean evaluating `.jsonnet` files as Argo CD does, and
following their imports: a `.libsonnet` library is read only through an `import`, from anywhere in the
repository, so it would need a role of its own.

JSON manifests wait, for the same reason: a `.json` file is refused today, so accepting it later
breaks nobody ([backlog](#directions)). Inside a chart, `values.schema.json` is chart material like
any chart file.

### Charts

A chart is a directory below `spec.path` holding a `Chart.yaml` that parses with `apiVersion`, `name`
and `version` set. A file belongs to the innermost chart above it, so a subchart is a chart of its
own. A `.helmignore` is not read: a file Helm leaves out is still chart material. A chart at the root
of `spec.path`, or a `spec.path` inside a chart, is refused, since Argo CD renders a chart's path as
Helm and the operator's manifests there would never be applied.

A file's role follows from its path, since Helm is an opinionated layout:

| File | Role |
| --- | --- |
| `Chart.yaml`, `Chart.lock` | Metadata |
| `values.yaml` | Defaults |
| `values.schema.json` | The input surface: every values set is validated against it |
| `crds/*` | Objects Helm installs without rendering |
| `templates/**` without `{{` | Static template: renders as written |
| `templates/**` with `{{` | Template with actions: output unknown |
| `templates/_*.tpl`, `templates/NOTES.txt` | Helpers and release notes |
| `charts/*.tgz`, anything else | Opaque input |

The test for a template is `{{` anywhere in the file, and it is blunt on purpose: Helm interprets
every `{{`, one in a quoted string or a comment included. A file without one renders byte for byte
as written, so its documents are the chart's known output, and it is what a later change could edit
in place. Nothing edits a chart now. The scan report (`manifest-analyzer --mode scan-repo`) lists
each chart with its files, their roles and which hold `{{`, the values its `values.yaml` sets, and
whether it has a schema, so a team sees what its repository holds and the corpus shows how much of a
chart is static.

Only `Chart.yaml` decides a chart. Every other file of it is parsed for the report alone: a
`values.yaml` or `values.schema.json` that does not parse, or a template that does not, is a
diagnostic in the report, and changes nothing the operator does. Validating values against the
schema is not part of the scan ([backlog](#helm-groundwork-not-helm-support)).

The graph already draws every directory with a `Chart.yaml` as a chart node
([deployers.go](../../internal/depgraph/deployers.go)), with its files and dependencies as inputs and
`lookup` and `.Capabilities` as cluster inputs.

#### What a chart declares, and what a release applies

A file without `{{` says what the file holds, not that a release installs it. Three levels stay
apart:

| Level | Means | What decides it | Used for |
| --- | --- | --- | --- |
| Declared | A CRD or static template holds the object | The file alone | The scan report, nothing else |
| Possibly applied | A release in the tree renders the chart, and nothing known excludes the file | The graph, after the release | Widening what a change reaches |
| Proven applied | Helm would install the object for this release | Rendering the release: its values, the `condition` and `tags` of each dependency, `.helmignore`, a library chart (which renders nothing) | Editing a chart file in place, later |

A dependency's `condition` or `tags` can disable a whole subchart, and `.helmignore` can leave a
file out of the chart Helm loads; and whether anything installs the chart at all is not in the
tree. So "declared" decides nothing on the write path. Before any chart file is edited, the tests
hold a disabled subchart and a file `.helmignore` excludes.

#### What chart membership decides, and what it does not

Chart membership keeps a file out of the writer: it is never managed, written or placed into. It
decides nothing else. It does not authorize writing the chart's objects elsewhere, it does not
establish who owns them, and it does not keep the chart out of a build:

- **Flux's generated build reads every YAML file under a plain folder**, a chart's included
  (`applyFluxPath` in [deployers.go](../../internal/depgraph/deployers.go) models it). Its
  `Chart.yaml` and every template with `{{` fail that build. A folder Flux applies this way, with a
  chart in it, is broken for Flux whatever the operator does; the operator accepting the folder does
  not fix it. The shape that works is a `kustomization.yaml` that lists the folder's manifests and
  leaves the chart out, which Flux then builds instead
  ([adopting a repository, R2](adopting-a-repository-use-cases.md#r2-a-folder-holds-manifests-beside-a-helm-chart)).
- **A kustomization may name a chart's static file in `resources:`.** The file is then a plain
  manifest in that build.

The ordinary checks stay authoritative for both: the graph models what each applier builds, and a
write is verified against the builds it reaches, so a write that would put two copies of an object
in one build fails there, chart or not. What chart membership does not do is add a refusal of its
own: a chart's CRD or static template does not say whether anything installs the chart, so the
second-copy check does not read chart files.

**The exception, not handled now:** an object a Helm release installs belongs to that release.
When a `WatchRule` watches it, the operator writes it to Git as a plain manifest, and the object has
two owners, Helm and the applier of the folder. That holds for any object a release installs,
templated or not, from a chart in the tree or not, so the tree cannot catch it. The team leaves such
objects out with the `objectSelector`, for example by the `app.kubernetes.io/managed-by: Helm`
label most charts set. Judging it from the live object instead is in the
[backlog](#helm-groundwork-not-helm-support). CRDs a chart ships in `crds/` are likely not part of
it: as far as we know, Helm installs them once and does not manage them after; to verify before
anything relies on it.

### No second copy of an ignored object

The check prevents a duplicate of an object an ignored file declares: the file sits in the folder,
the applier reads it as a plain manifest, and a second file for the same object puts two copies in
one build. It reads ignored files outside charts only: a chart's file stays chart material whether
or not a pattern matches it. A write that creates such an object is refused for live writes and resync, naming both
files. The documents come from the graph (`ObjectsNamed`), which
holds every file, ignored ones included. Without this check the writer writes a second file for the
object, kustomize refuses a build that declares one object twice, and Flux stops applying the whole
folder. Deleting the object does not help: the applier recreates it from the other file.

**Each conflict is found before its conflicting write, and usually at adoption.** A resync plans
every object of one watched type from the cluster, so an object that is live and watched, and
declared only in an ignored file, is planned as a create and refused by the first resync of its
type. That is not a promise about the whole first run: the operator resyncs each watched
type on its own, and each resync commits on its own, so the ConfigMaps can be committed before the
resync of the Services finds a conflict. Live capture goes on per type too
([live capture per type](#live-capture-per-type)): while the Services' first resync is refused,
only live edits of Services wait. A barrier across every type of a new `GitTarget` would make the
first run all or nothing, at the cost of a coordination the worker does not have, and an answer for
a type that cannot be read. It is not planned: a refusal names its type, and a successful resync of
that type clears it
([adopting a repository, R10](adopting-a-repository-use-cases.md#r10-adoption-finds-a-conflict-in-one-type)).

**Keeping a manifest by hand takes two settings.** Leave its object out of the `WatchRule` with the
`objectSelector`, so the operator never writes it; and name its file in `spec.ignoredFiles`, so the
operator never manages it. The first alone is not enough under `spec.prune.mode: Always`: a resync
removes a managed document whose object it did not select, and the file is managed while it is not
ignored. The second alone is not enough either: the object is still watched, and its write is
refused as a second copy
([adopting a repository, R9](adopting-a-repository-use-cases.md#r9-keep-a-manifest-by-hand)).

The refusal's fix depends on what the team meant and on what the operator can manage:

- **An ignored file the operator could manage**, a YAML manifest: remove the pattern, so the operator
  owns the file, or leave the object out with the `objectSelector`, so the team owns it.
- **An ignored file the operator cannot manage**, such as a JSON manifest while JSON waits in the
  backlog: removing the pattern only turns it into a foreign-file refusal. Rewrite it as YAML, or
  leave the object out.
An ignore pattern hides a file from the operator, never from Flux or Argo CD, and never hides the
object: the field's description says so.

A List declares its items: kustomize, and so Flux, and Argo CD apply the items of a kind ending in
`List` that holds an `items` array, nested lists included, and the graph reads them the same way. The
operator does not manage a List's items, so a second copy found in one is fixed by rewriting the
file as one document per object, as a JSON file is rewritten as YAML.

A document without a namespace matches any namespace for the same group, kind and name, since Flux's
`spec.targetNamespace`, Argo CD's destination namespace and a Helm release's namespace all set it.
That refuses more than needed, never less.

The check also closes a case the path-based ignore check leaves open: a file moved by hand off its
canonical path and ignored afterwards.

The code: `secondCopyPrecondition` in [plan_flush.go](../../internal/git/plan_flush.go) runs with
the other write-plan checks, over every document the batch creates, and refuses with
`IssueSecondCopy`, naming the object, the ignored file, the pattern that ignores it and the path the
operator would have written.

### Live capture per type

**A live edit waits for its own type; a divergence fails the whole `GitTarget`.** The
render-fidelity gate keeps a result per watched type (a scope) and reduces them to one state per
`GitTarget`. Live writes change from asking that one state to asking two things:

- **Is any type diverged?** A rendered token whose live value differs, found by a replay or by a
  write, latches the whole `GitTarget` `False`, and every live write is refused, as today. That is
  the "things went wrong" case, and it stays target-wide.
- **Has this edit's own type finished its first resync, clean?** If not, the edit is held, as
  pending edits are held today, and committed with its author when that type reports clean, unless
  a newer snapshot of that type supersedes it first; then the snapshot's commit carries the change,
  without its author. An edit also waits behind an earlier held edit of the same object or the same
  type, so neither is reordered. The 10-minute hold and the byte budget still bound it. Other types
  do not wait.

Why waiting per type is safe now: a write is verified against every build it reaches, and refused
when it moves an object it did not set out to touch (step 2). So an edit of one type cannot
silently change the render of a type that is still pending; the verification catches it where the
target-wide wait used to prevent it.

What waits, and for what:

| Situation | Today | After #532 |
| --- | --- | --- |
| The operator restarts, and one type has a list of 5,000 objects | Every type's live edits wait for that list | Only that type's edits wait |
| A type's first resync is refused | Every type's live edits wait, and are dropped after 10 minutes | Only that type's edits wait |
| A type cannot be read (RBAC denies it) | Every type's live edits wait until it can | Only that type's edits wait; the condition names it |
| A replay or a write finds a render divergence | The whole `GitTarget` is refused | Unchanged |
| A `CommitRequest` saves a window | The save fails, and the window is dropped, while any type is pending | The window commits; the save fails while any type is pending or an edit is held, since an edit of its author may not be delivered yet |

The `GitTarget`'s condition still reports the pending types by name, so a type that never finishes
is visible. The code: `RenderFidelityGate` answers per scope
([render_fidelity_gate.go](../../internal/git/render_fidelity_gate.go)), and its callers ask with the
event's collection: `mirrors` in [branch_worker.go](../../internal/git/branch_worker.go), the hold in
[render_fidelity_hold.go](../../internal/git/render_fidelity_hold.go), and `targetWriteRefusal` in
[write_gate.go](../../internal/git/write_gate.go). The design pages that call the denial target-wide
([render-fidelity.md](../design/support-boundary/render-fidelity.md),
[live-edit-dropped-while-render-fidelity-pending.md](../design/live-edit-dropped-while-render-fidelity-pending.md))
follow.

### The shadowing invariant

**No path the operator writes is matched by an ignore pattern.** A pattern over a file the operator
writes would blind it to its own file: it could not update or delete it, and would create it again
for ever. Write paths are known only at write time, so every planned create, edit and delete is
checked against the patterns before the commit (`ignoreShadowPrecondition` in
[plan_flush.go](../../internal/git/plan_flush.go)). A match refuses the flush before a byte is
written and stalls the `GitTarget` with reason `IgnoreShadowsManagedPath`. A resync plans the whole
desired set, so it catches a new pattern over an existing file. The invariant does not depend on
how placement chooses a path, so it keeps future configurable placement safe.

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
| 8 | Which objects an ignored file declares | [The folder rule](#the-release-the-folder-rule-532) | #532 |

What stays outside the graph: which kustomizations are roots (`renderRoots`, the graph's own
definition), placement, the write policies (the write jail, fan-in, same-object serialization,
`concurrency: Serial`, holds, barriers, withheld fields), and cluster observations (field-manager
ownership; the unheld appliers of a `GitRepository`, which are a graph input).

### Rules that hold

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

### What the defects taught

Each defect of step 7 was a shape no model drew. A fix now adds its shape to a model, or says why a
described case is enough.

| Wrong assumption | Rule that holds | Pinned by |
| --- | --- | --- |
| A folder a higher root includes reads only what the roots inside it read | The graph draws every `GitTarget`'s folder as its writer builds it | `TestWindowTouch_AnOverlayAClusterRootIncludesReadsItsBaseForEveryTouch` |
| An object is the same object in every cluster | A key across `GitTarget`s holds the cluster (`clusterObject`) | `TestIncoming_AnEditInOneClusterLeavesAnotherClustersApplyAlone` |
| A claim's applier is held | `Held` is `InControl` `True`, or not reported | `TestIncoming_APushOutsideTheFolderOfAnApplierItsClaimReleasedClosesItsWindow` |
| A resync plans like a live write | One constructor sets every field a plan reads (`targetWriteBatch`) | `TestSubstitutionFence_AResyncOfASubstitutedFolderKeepsTheToken` |
| An applier is known by its name | An observed applier is keyed by name and path (`nodeKey`) | `applier-bindings/two-clusters-run-the-same-applier-name` |

### Tests that decide a change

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

## Backlog

Groups in the order above: adoption first, Helm writeback last. In no fixed order within a group.

### Adoption

- **Time to a first capture.** Nothing measures it: from a `GitTarget`'s creation to its first
  commit. It is the clearest signal of whether adoption works.
- **Evidence from real repositories.** Scan a few representative repositories beside the corpus,
  the two in [specific-examples](../../test/fixtures/layout-corpus/specific-examples/README.md) first,
  and record each refusal and each window closed early. A refusal a team cannot fix from its message
  is a bug.
- **How often the careful answer interrupts.** The share of `git_commit_windows_total` closed by
  `reaches`, `reach_unknown`, `plan_fallback` and `foreign_commit`, on those repositories, before
  precision work is chosen.
- **Sizing for large repositories.** A worker's view retains about 37 KB per file and peaks at
  about twice that while it builds: 73 MB at 2,000 files, and at 20,000 files a 1,181 MB peak, past
  the chart's default 1 GiB limit. A line in the configuration guide covers the large case; a budget
  per worker, reported on its `GitBranch`, comes only if large repositories show up.

### Helm groundwork, not Helm support

Each item moves toward Helm one step, and each is its own decision. Fully reversing Helm, a live
change written back through a chart or its values, is not expected soon.

- **Charts in the graph.** The graph treats a release that renders a local chart as output it does
  not model (corpus fixture
  [helm-environment-values](../../internal/depgraph/testdata/2-rendered/helm-environment-values.md)).
  It would learn:
  - **What a release may apply:** the objects its chart's CRDs and static templates declare, plus a
    remainder it does not know. That is "possibly applied", never "proven applied"
    ([three levels](#what-a-chart-declares-and-what-a-release-applies)): enough to widen what a
    change reaches, never to prove that an applier does not apply something. A namespaced object
    without a namespace lands in the release namespace; a `HelmRelease` with `postRenderers` may
    change any identity.
  - **Values as data:** the chart's defaults, every values file a release names, and a release's
    inline values (`spec.values`, `helm.values`, `helm.valuesObject`), linked to the releases that
    read them. A values edit reaches every release that consumes it: chart defaults and a shared
    values file feed several. Values from the cluster (`valuesFrom`) or another repository (Argo
    CD's `$values`) stay inputs the graph names and does not hold. This is the input graph
    [values-content-architecture.md](../design/support-boundary/values-content-architecture.md) asks
    for before values become editable.
  - **The schema:** `values.schema.json` describes what the chart accepts
    ([helm-light-support-boundary.md](../design/support-boundary/helm-light-support-boundary.md)),
    and is closed only where it says so: JSON Schema allows properties it does not list unless
    `additionalProperties` is `false`. A release's effective values are validated as Helm does
    before it renders: the chart's defaults, then the values files in the release's order, then its
    inline values, each subchart's part against its own schema. A single values file is never
    checked on its own. A missing input (`valuesFrom`, `$values`) makes the answer "not checked",
    never "valid". A rejected value is reported, never refused.
  - **A chart in a folder an applier deploys as plain manifests:** reported. A template with actions
    does not decode, which fails Flux's generated build; a static one is applied twice.
- **Objects a Helm release owns** ([the exception](#what-chart-membership-decides-and-what-it-does-not)),
  judged from the live object rather than the tree. As far as we know, Helm 3 stamps the objects of
  a release with the `meta.helm.sh/release-name` annotation, and Flux's helm-controller uses the
  Helm SDK; Argo CD renders with `helm template`, so its objects carry Argo CD's tracking label
  instead, and the graph says whether that `Application`'s source is a chart. Both to verify before
  building. Whether a watched object a release owns is reported or refused is its own decision.
- **Render a local chart with Helm's engine**, with the values the graph holds, so a template with
  `{{` has known output and an object can be proven applied. `lookup` and `.Capabilities` stay
  cluster inputs, and gaps. This adds Helm as a dependency; kustomize is already rendered in
  process.
- **Edit a static template or a CRD in place.** Its render is the identity, so an edit is as safe as
  in a plain manifest, but only for an object proven applied: its tests hold a disabled subchart and
  a file `.helmignore` excludes.
- **Edit values, explicitly.** A request names a release and a value, and the operator commits it to
  the values file or inline value the release names, verified by rendering; the applier then
  applies it as any Git change. This is the Git authoring gateway of
  [values-content-architecture.md](../design/support-boundary/values-content-architecture.md).
  Inferring a values edit from a live change of a rendered object is not planned: one value shapes
  many objects, and a rendered field does not say which value made it. It would need a supported
  subset of its own, and proof that every other rendered output stays unchanged.
- **An index of charts and their releases.** Each worker publishes what it finds: the charts a
  repository holds with their schema, and every release with its chart, version and values sources.
  A read-only component collects them across repositories, off the write path. It answers which
  releases set a value, which still pass one the next version removes, what moving a chart touches,
  and which versions run where, across Flux and Argo CD.

### Precision

- **Source ignores.** source-controller leaves `**/.sops.yaml` out of an artifact by default, and
  `spec.ignore` or `.sourceignore` change what it leaves out. Neither the graph nor the output model
  reads them, so a `.sops.yaml` in a folder Flux generates a kustomization for is a gap, and an
  encrypted `GitTarget` applied that way gets the coarse answer of every step. Model them in the
  output model first, then the graph.
- **The `ApplicationSet` git files generator.** Its data files (`deployments/*/*.yaml` in
  [argocd-applicationset-files](../../test/fixtures/gitops-layouts/3-expanded/argocd-applicationset-files/README.md))
  need `spec.ignoredFiles` until it is modeled.
- **A released applier is asked to apply on every move.** An applier its claim does not hold is
  affected by every incoming commit, and its `ForeignCommit` request fails and is retried. Asking
  nothing of it until the claim holds it again saves the retries.
- **Edit destinations:** where an edit to a base two or more roots read should go instead of being
  refused ([edit destinations](spike/dependency-graph-edit-destinations.md)).
- **A generated ConfigMap's input** keeps the old token fence: the graph has no document for a
  generated object to ask about.
- **Substitution from a cluster:** a `substituteFrom` source stays outside the supported subset.

### Cost

- **The cost of drawing every `GitTarget`'s builds** (step 7) is not measured. Measure a fresh
  build, a base edit and memory for one cluster root over many overlay `GitTarget`s.
- **A deployer edit at 20,000 files takes 5.3 s** on the worker goroutine: it renders the cluster root
  again, and every event waits.
- **Comparing the index with the view is linear**: 11 ms at 20,000 files at every catch-up, even when
  nothing changed.

### Cleanup

- **`planCandidate` has no production caller.** Move it to the tests that use it.
- **The onboarding scan** (`reachedResourceFilesFrom` in
  [scan_repo.go](../../internal/manifestanalyzer/scan_repo.go)) still walks kustomizations on its
  own.

### Directions

- **A folder's files as a ConfigMap,** opt-in: a team edits configuration in Git that a workload
  reads, and a live change is written back into the files. The writer does this for a
  `configMapGenerator` entry already
  ([generator_write.go](../../internal/manifestanalyzer/generator_write.go)).
- **JSON manifests,** for a folder Argo CD applies as a directory, which reads `*.json`; Flux's
  plain-folder generator does not. The shape, when it comes: one object per file, as Argo CD
  requires; an edit keeps the file JSON, with its key order and indent; a new object is written as
  YAML; a Secret in a JSON file is refused, since the writer encrypts Secrets only as `.sops.yaml`.
- **Jsonnet**, evaluated as Argo CD does, with `.libsonnet` libraries as import inputs.
- **Refuse ignoring a deployed object the operator does not watch:** the resync check covers every
  object the operator watches. An ignored file declaring an object an applier deploys but no
  `WatchRule` watches is harmless to the operator, and refusing it would need proof of what the
  applier deploys before one is bound. Not planned.

### Open questions

- Should the first write add `README.md` to a folder the team already owns?

## Costs

The figures are in [performance](spike/dependency-graph-performance.md#results).

- **Update.** A value edit takes 4 to 10 ms from 10 to 2,222 apps. An edit that reaches a cluster
  root renders it again: 82 ms at 222 apps, 5.3 s at 2,222.
- **Fresh build.** Once per worker start: 1.4 s at 2,006 files and 25 s at 20,006.
- **Memory.** About 37 KB per file retained; a build peaks at about twice that.
- **Queue latency.** An update runs on the worker goroutine; `git_view_update_duration_seconds`
  records it ([interpreting metrics](../interpreting-metrics.md)).

## What the graph does not model

Each is a gap ([what is modeled](spike-2-0-dependency-graph.md#flux-and-argo-cd-what-is-modeled-and-what-is-assumed)),
and a change that reaches one gets the coarsest answer of the same query. Over the layout corpus,
half of all changes reach a gap; each gap modeled later is precision gained, never a correctness fix.

- Helm rendering ([Helm groundwork](#helm-groundwork-not-helm-support)), Flux
  `ResourceSet`s, Argo CD config management plugins and Jsonnet, `.argocd-source` overrides,
  `ApplicationSet` generators other than Git directories, a parent's Flux `patches` that may rewrite a
  child, remote bases, and unbound sources.
- Source ignores.
- Cluster and external inputs: `substituteFrom`, live Secrets, other repositories.
