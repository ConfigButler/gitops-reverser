# Files the operator does not manage: Helm charts, and `spec.ignoredFiles`

Status, 2026-12-08: **proposal, in two pull requests.** The first,
[charts are recognized](#pull-request-1-charts-are-recognized), is being built on
`helm-chart-recognition`, as step 8 of
[the dependency graph in production](dependency-graph-in-production.md#next), together with the
fix for a no-op edit committed over a commit from outside. The second,
[`spec.ignoredFiles`](#pull-request-2-specignoredfiles), follows it. Nothing is released, so neither
needs a migration.

## The short answer

**Adopt a folder without changing the team's repository.** The operator recognizes on its own the
content it can classify, takes the patterns for the rest from the `GitTarget`, and refuses a write
that would duplicate an object declared in a file it does not manage.

- **Every YAML file is checked for a chart.** A file under a directory holding a `Chart.yaml` that
  parses is chart material: accepted, never managed, never written. Each chart YAML file is also
  checked for `{{`. A file without one renders as written, so it is a candidate for editing later.
  Nothing edits it now (see [the `{{` rule](#the--rule)).
- **No second copy of an object declared elsewhere in the folder.** A write that creates an object a
  chart file or an ignored file already declares is refused, naming both files. Today such a write
  succeeds, and the applier then stops on the duplicate
  ([the duplicate-object hazard](#the-duplicate-object-hazard)).
- **`spec.ignoredFiles` replaces `<spec.path>/.gittargetignore`.** It holds a list of patterns in
  `.gitignore` syntax, relative to `spec.path`, read in order, negations included. A team lists only
  what nothing can classify: scripts, notes, a scratch folder, data files no reader is known for.
- **An ignored file is never managed, but may be inspected.** The operator never plans, edits or
  writes it, and reads it to keep its own writes safe.

The order matters. Recognizing a chart makes a folder acceptable that is refused today, and a chart
can ship an object the `GitTarget` watches, a CRD in `crds/` most often. The refusal of a second copy
therefore ships in the same pull request as the recognition.

## Pull request 1: charts are recognized

### What changes for a team

Today a chart in a `GitTarget`'s folder refuses the folder file by file. The layout corpus
([support-today.md](../../test/fixtures/gitops-layouts/support-today.md)) shows it for
`3-expanded/argocd-applicationset-files`:

```text
non-krm-yaml [solvable]: chart/Chart.yaml: YAML is not a Kubernetes manifest
foreign-file [solvable]: chart/templates/_helpers.tpl: foreign file chart/templates/_helpers.tpl
is not a managed manifest; remove it or name it in .gittargetignore
non-krm-yaml [solvable]: chart/templates/deployment.yaml: YAML is not a Kubernetes manifest
```

and `2-rendered/helm-chart` refuses its template `ingress.yaml` as invalid YAML. After this pull
request, a folder that holds a chart beside its manifests is accepted, with no line in any ignore
file. The `deployments/*/*.yaml` data files of the first fixture stay refused: they are inputs of an
`ApplicationSet` git files generator the graph does not model yet.

### What a chart is

A chart is a directory below `spec.path` holding a `Chart.yaml` that parses as YAML with
`apiVersion`, `name` and `version` set. Every file under the directory belongs to the innermost chart
that holds it, so a subchart in `charts/<name>/` is a chart of its own. A `.helmignore` is not read:
a file Helm leaves out is still chart material, and the operator writes none of it either way.

Two shapes stay refused, each with its own message:

- **A chart at the root of `spec.path`.** Argo CD renders such a path as Helm, so the operator's
  plain manifests there would never be applied. The refusal says to point the `GitTarget` at another
  folder.
- **A `Chart.yaml` that does not parse.** The directory is not a chart, and its files are refused as
  they are today.

### The `{{` rule

Each file of a chart has a role, which follows from its path, since Helm is an opinionated layout:

| File | Role | Holds `{{`? |
| --- | --- | --- |
| `Chart.yaml`, `Chart.lock` | Metadata | Not checked |
| `values.yaml`, `values.schema.json` | Defaults and the input surface | Not checked |
| `crds/*.yaml` | Objects Helm installs without templating | Not checked: Helm never renders them |
| `templates/**/*.yaml` without `{{` | Static template: renders as written | No |
| `templates/**/*.yaml` with `{{` | Template with actions: output unknown | Yes |
| `templates/_*.tpl`, `templates/NOTES.txt` | Helpers and release notes, no output | Not checked |
| `charts/*.tgz` and anything else | Opaque input | Not checked |

The test for a template is the presence of `{{` anywhere in the file, and it is blunt on purpose.
Helm interprets every `{{` in a template, one inside a quoted string or a comment included, so a file
holding one is a template whatever its author meant. A file with none renders byte for byte as
written: its documents are the chart's known output.

A static template or a CRD is what a later change could edit in place, since its render is the
identity. This pull request records the role and the answer for every file, and writes into none of
them. The scan report (`manifest-analyzer --mode scan-repo`) lists each chart with its files, their roles
and which hold `{{`, so the corpus shows how much of a chart is static before anyone decides to edit
one.

### What the operator does

1. **Accepts the folder.** A chart file is neither a managed manifest nor foreign content, so it
   refuses nothing. It is not read into the store, so it is never pruned, edited or moved.
2. **Refuses a write into a chart**, as it refuses a write outside `spec.path`. Placement never puts
   a new object there by design; the check makes it a rule.
3. **Refuses a second copy of a chart's known objects**: the documents of its static templates and
   its CRDs, whether or not a release in the tree renders the chart, since a chart installed from
   outside the tree deploys the same objects. The check is the one ignored files get
   ([below](#refuse-a-second-copy)).

### Where it goes in the code

- **Classification**
  ([gittargetignore.go](../../internal/manifestanalyzer/gittargetignore.go)). `ClassifyEntry` takes
  the folder's chart directories and returns a new role, `RoleChartFile`, for a file under one. The
  role comes after the ignore filter, so a team can still ignore a chart, and before managed YAML and
  foreign content. A chart is found by a pass over the folder's `Chart.yaml` files before the walk,
  in both walkers: `collectFiles` in [analyzer.go](../../internal/manifestanalyzer/analyzer.go), and
  `scanSubtree` in [tree_view.go](../../internal/git/tree_view.go). `FolderScan` gains `Charts`: each
  chart's directory and its files, with role and the `{{` answer.
- **Acceptance** ([acceptance.go](../../internal/manifestanalyzer/acceptance.go)). Chart files
  produce no `non-krm-yaml`, `invalid-yaml` or `foreign-file` refusal, since they never reach the
  store. A chart at the root is a new refusal.
- **Writes** ([plan_flush.go](../../internal/git/plan_flush.go)). Two preconditions beside
  `pathScopePrecondition`: no planned path under a chart, and no create of an object declared
  elsewhere in the folder.
- **The graph** needs no change. It already draws every directory with a `Chart.yaml` as a chart
  node ([deployers.go](../../internal/depgraph/deployers.go)), holds the content of every file,
  ignored ones included, and lists the documents of a kind and name (`ObjectsNamed`).

### Tests

Each is named by its use case:

- a folder holding a chart beside managed manifests is accepted, and so is the corpus fixture
  `2-rendered/helm-chart`
- a chart with a subchart, a packaged subchart and a `.helmignore`
- a template holding `{{` only in a quoted value is a template; a template without one is static
- a chart at the root of `spec.path` is refused with its own message
- a `Chart.yaml` without `version` leaves its directory refused as today
- a watch event for a CRD a chart ships in `crds/` is refused, naming the CRD's file, with and without
  a release rendering the chart; the same for an object of a static template
- a write placed under a chart directory is refused
- [support-today.md](../../test/fixtures/gitops-layouts/support-today.md) regenerated, with the chart
  refusals gone

## Pull request 2: `spec.ignoredFiles`

### Adopting a folder should not need a change to it

A platform team points a `GitTarget` at a folder an application team already owns. The folder holds
manifests, and also a script or two and an old manifest someone kept. Today, to go on, someone opens
a pull request on the application team's repository to add `.gittargetignore`, before the operator
has written anything. The platform team is asking another team to change its repository to try a
tool, and the application team reviews a file about a tool it may never have heard of. The operator
should be able to start on the folder as it is, show what it would write, and earn the change to the
repository later.

With `spec.ignoredFiles`, the platform team writes the patterns where it already writes `spec.path`,
in the `GitTarget` it owns. The folder is accepted without a commit to it.

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: shop
spec:
  path: apps/shop
  ignoredFiles:
    - scripts/
    - notes.txt
    - legacy/*.yaml
    - "!legacy/keep.yaml"
```

- **Syntax is exactly `.gitignore`.** Each entry is one line of a `.gitignore`, matched relative to
  `spec.path`, later entries overriding earlier ones, `!` negating. The parser is go-git's own, as
  today, fed from the list instead of the file.
- **A list, not one string.** Flux's `GitRepository.spec.ignore` holds a `.sourceignore` as one
  multi-line string. A list lets CEL check each entry and lets an error name it. Order matters for
  negations, so the list is atomic (`+listType=atomic`).
- **Bad patterns fail at admission.** CEL rejects the patterns that match everything (`*`, `**`,
  `/`, `*.yaml`, `*.yml`) when the `GitTarget` is applied. The check that a pattern does not match a
  path the operator writes stays at write time: it depends on the tree.
- **Omitted, nothing is ignored.** A file the operator cannot classify refuses the folder, and the
  refusal names `spec.ignoredFiles`.
- **No migration.** The operator stops reading `.gittargetignore`; a copy left in a folder is a
  foreign file like any other.
- **An edit is a change of the `GitTarget`.** The graph draws `.gittargetignore` as an input of its
  `GitTarget` ([routing.go](../../internal/depgraph/routing.go)), so a commit that edits it closes
  every open window of that `GitTarget`. With the property it is an option of the graph, and an edit
  of the `GitTarget` already closes its windows.

The first write still adds the bootstrap files a folder lacks: `README.md`, and `.sops.yaml` when the
`GitTarget` encrypts. `.gittargetignore` leaves the template. `.sops.yaml` stays: the encrypted files
the operator writes need it, and a ready `.sops.yaml` is the easiest way for a team to start using
SOPS.

What changes in the code: the scan in [tree_view.go](../../internal/git/tree_view.go) and
`ignoreShadowPrecondition` in [plan_flush.go](../../internal/git/plan_flush.go) take the patterns
from the resolved `GitTarget`; the graph's `GitTarget` option carries them instead of reading the
file; the bootstrap template loses `.gittargetignore`;
[gittargetignore.go](../../internal/manifestanalyzer/gittargetignore.go) keeps its matcher and loses
the file loading; the spec
([gitpath-foreign-content-stringency.md](../spec/gitpath-foreign-content-stringency.md) §4) and the
e2e spec ([foreign_content_e2e_test.go](../../test/e2e/foreign_content_e2e_test.go)) follow.

The cost: the patterns no longer travel with the content they describe. A pull request that adds a
`scripts/` folder needs a matching change to the `GitTarget`, often by another team, and until then
the folder is refused. The refusal names the file and the field. For an object the platform team owns
anyway the cost is small, and it is the point: the platform team decides what the operator leaves
alone.

## What an ignore means, and what it does not

Whatever the patterns' home, a line in them can mean three things to the team that writes it:

1. **"GitOps Reverser, leave these files alone."** This is what it does.
2. **"These files are not deployed."** False. Flux and Argo CD do not read it, so an ignored manifest
   in a folder they apply is still applied. Flux's `.sourceignore` and `spec.ignore` do change what
   Flux applies, which makes this reading likely.
3. **"GitOps Reverser, leave this object alone."** False. A pattern hides a file, and the object it
   declares is still watched. When that object changes in the cluster, the operator writes it again,
   at its own path, next to the hidden copy.

Readings 2 and 3 are where the damage comes from. The right tools for them exist elsewhere: "leave
this object alone" is the `WatchRule`'s `objectSelector`, and "this file is not deployed" belongs to
the applier (`.sourceignore`, `spec.ignore`, a kustomization that does not list the file). The
field's description says so.

| What the team keeps in the folder | Does an applier deploy it? | Today | After both pull requests |
| --- | --- | --- | --- |
| Scripts, notes, a scratch folder | No | A line in `.gittargetignore`, committed to the repository | A line in `spec.ignoredFiles` |
| A Helm chart | Only when a release renders it | Refused, or hidden by a line | Recognized, no line |
| An old manifest kept "for reference" | Yes, in a folder Flux applies as a plain directory | The operator writes a second copy, and the applier stops on the duplicate | The second write is refused, naming both files |
| A manifest the team wants to maintain by hand | Yes | Breaks the same way, the next time the object changes in the cluster | Same refusal |

## The duplicate-object hazard

A probe on main before pull request 1, run once and not committed:

| Step | State |
| --- | --- |
| The repository holds `legacy-old.yaml` with Pod `default/pod-x`, and the ignore patterns hold `legacy-*.yaml`. | Accepted. |
| A watch event for Pod `default/pod-x` arrives. | The operator does not see the existing file. |
| The worker commits. | No error. The tree holds `legacy-old.yaml` **and** `default/pods/pod-x.yaml`, both declaring the same Pod. |

What the user sees next depends on the folder:

- **A plain folder Flux applies:** Flux's generated kustomization lists every manifest under the
  path, kustomize refuses a build that declares one object twice, and Flux stops applying the whole
  folder. One stale file blocks every change in it.
- **A kustomize folder whose kustomization lists the ignored file:** the operator refuses the folder,
  because a build that reads an ignored file fails. Safe, but the team is stuck until they remove the
  pattern or the file.

Deleting the object does not help either: the operator has no file to remove, the applier recreates
the object from the ignored file, and the recreation is a watch event that leads to the duplicate.

Three facts about today's guards:

- **The write check compares paths.** `ignoreShadowPrecondition` refuses a write whose path a pattern
  matches. An ignored file that declares the same object at another path passes.
- **Resync is no safer.** It runs through the same preconditions.
- **The graph seeing both files is not a guard.** The graph holds the content of every file, ignored
  ones included, but nothing on the write path asked it whether a planned object is declared
  elsewhere.

### Refuse a second copy

One check covers ignored files and charts, for live writes and resync, with or without an applier
bound: a write that creates an object some document under `spec.path` already declares, in a file
the scan does not manage, is refused, naming both files. The documents come from the graph
(`ObjectsNamed`), so the check reads no file itself. For an ignored file the refusal offers the two
fixes that match what the team meant:

- remove the pattern, so the operator owns the existing file, or
- exclude the object from the `WatchRule` with an `objectSelector`, so the team owns it.

The identity written in the file can differ from the one an applier applies: Flux's
`spec.targetNamespace`, Argo CD's destination namespace and a Helm release's namespace all set the
namespace of a document that has none. A document without a namespace therefore matches any
namespace for the same group, kind and name. That refuses more than needed, never less.

What the check cannot see: the output of a template with `{{`, and a file outside `spec.path`. A
template's output is unknown until something renders it, which nothing in the operator does.

### Later, with evidence: refuse ignoring a deployed object

Stronger: a pattern that hides a file declaring Kubernetes objects is allowed only where the operator
can see that no applier deploys it. That turns readings 2 and 3 into a refusal when the pattern is
added, instead of a broken applier later. "No applier deploys this" is hard to prove when no applier
is bound (the usual state at first adoption), when source ignores are not modeled, or when rendering
is opaque, and an unknown answer must refuse, so a team could not ignore a manifest until an applier
is bound. It ships only if tests show that cost is worth it.

Rejected: limiting patterns by shape (directories and non-YAML only). A directory pattern such as
`legacy/` hides deployed manifests as well as `legacy-*.yaml` does; only what the ignored content
declares decides.

## Why the strict default stays

A file the operator cannot classify may be deployed by an applier or read by a build, and the
operator cannot keep any promise about a folder whose content it cannot model. Recognizing charts
shrinks what it cannot classify; `spec.ignoredFiles` is how a team names the rest:

- **Non-YAML passengers:** scripts, notes, a `Makefile`, a scratch folder.
- **Data files no reader is known for**, such as the `deployments/*/*.yaml` of
  [argocd-applicationset-files](../../test/fixtures/gitops-layouts/3-expanded/argocd-applicationset-files/README.md).
  Modeling the `ApplicationSet` git files generator moves them into "recognized".
- **A JSON manifest** in a folder Argo CD applies as a directory. Argo CD's directory source applies
  `*.json`, Flux's plain-folder generator does not, so a JSON manifest is a manifest only where an
  applier applies it. Recognizing it needs the applier's binding, and is left for later.

Spec §1 argues that accepting content is irreversible: a future feature that owns that content could
not ship without changing the meaning of files users already have. That overstates it, since such a
feature would be opt-in. The strict default rests on the present reason above. Correcting §1 is a
separate edit to the spec.

## Later: what the graph could learn from a chart

Pull request 1 recognizes a chart; it does not look inside one beyond the `{{` check. A release that
renders a local chart still "materialises output the graph does not model" (corpus fixture
[helm-environment-values](../../internal/depgraph/testdata/2-rendered/helm-environment-values.md)).
Three steps would change that, each its own decision:

- **Known output for a release.** A release that renders a local chart (a Flux `HelmRelease`, an
  Argo CD `Application` with a chart path) produces the chart's static objects plus an unknown
  remainder. A namespaced object without a namespace lands in the release namespace. A `HelmRelease`
  with `postRenderers` may change any identity, so its output stays unknown.
- **Values as data.** The chart's defaults, every values file a release names, and a release's
  inline values become nodes linked to the release that reads them. Values from the cluster
  (`valuesFrom`) and from another repository (Argo CD's `$values`) stay inputs the graph names but
  does not hold. This is the input graph
  [values-content-architecture.md](../design/support-boundary/values-content-architecture.md) asks
  for before values can become editable.
- **The schema.** With `values.schema.json` parsed, the graph knows every value the chart accepts:
  the closed input surface
  [helm-light-support-boundary.md](../design/support-boundary/helm-light-support-boundary.md) needs.
  The operator could report values the schema rejects; it would not refuse the write, since the
  mirror records what the cluster holds.

A chart inside a folder an applier deploys as plain manifests is broken for that applier: a template
with actions does not decode, which fails Flux's generated build, and a static one is applied twice.
Reporting it needs source ignores modeled first, since `.sourceignore` or `spec.ignore` may exclude
the chart.

### Beyond one folder: an index of charts and their releases

The graph of one repository holds most of an answer nobody has today: which charts exist, which
releases install them, at which version, with which values. Inside an organization it can be close
to complete: the platform team publishes charts, and the application teams' repositories install
them.

Each worker reads its branch's repository anyway. What it finds about charts can be published as
findings, and a separate, read-only component can collect them across repositories into one index.
It stays off the write path, so it can lag, be rebuilt, or read repositories no `GitTarget` writes.
It answers which releases set a value, which still pass a value the next chart version removes, what
moving or renaming a chart touches, and which versions run where, across Flux and Argo CD alike. That
is a direction, not part of either pull request.

## Open questions

- Should the first write add `README.md` to a folder the team already owns? It tells a reader that
  the operator writes the folder, but it is a change nobody asked for. A new folder the operator
  creates is a different case.
- How should the operator treat a file in the folder for an object the `WatchRule` excludes? The
  refusal sends teams to the `objectSelector`, so the answer has to be clear before it recommends it.
- Where do the chart findings go: a status the index reads, an object per repository, or an export
  the CLI writes?

## Reference: what `.gittargetignore` does today

The authoritative description is
[gitpath-foreign-content-stringency.md](../spec/gitpath-foreign-content-stringency.md) §4.

- A `GitTarget`'s folder belongs to the operator. A file that is not managed YAML, a build directive
  (`kustomization.yaml`), an operator file (`README.md`, `.sops.yaml`) or a harmless repository file
  (`*.md`, `LICENSE`, `.gitignore` and similar) is foreign and refuses the whole folder.
- `<spec.path>/.gittargetignore` lists, in `.gitignore` syntax, files the operator does not scan,
  plan or write, YAML included. Only the file at the folder's root counts; a nested copy is itself
  refused.
- Patterns that match everything (`*`, `*.yaml`, `**/*` and the like) refuse the folder when the file
  is read. Every planned write is checked against the patterns, and the flush is refused if a pattern
  matches a path the operator writes.
- The bootstrap commit stages a fully commented `.gittargetignore` that ignores nothing in every
  folder that lacks one.
- Code: [gittargetignore.go](../../internal/manifestanalyzer/gittargetignore.go) (375 lines), the
  scan, the write check, the graph edge, the bootstrap template, about 480 lines of unit tests and
  one e2e spec.
