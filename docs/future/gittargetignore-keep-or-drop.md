# Ignored files: from `.gittargetignore` to `spec.ignoredFiles`

Status: **proposal, 2026-12-08.** Nothing on this page is built. It proposes how a `GitTarget` says
which files in its folder the operator leaves alone, what the operator should recognize on its own
so fewer files need saying, and what to fix before the first release, while there are no users to
break.

## The short answer

**Adopt a folder without changing the team's repository.** Move the ignore patterns out of the
repository into the `GitTarget`, recognize the content the operator can classify on its own, and
refuse a write that would duplicate an object declared in a file the operator does not manage.

- **`spec.ignoredFiles` replaces `<spec.path>/.gittargetignore`.** A list of patterns in `.gitignore`
  syntax, relative to `spec.path`, read in order, negations included: the same rules as a
  `.gitignore`, so nothing new to learn. The in-repo file goes, with no migration (see
  [the property](#specignoredfiles)).
- **Recognize what the operator can classify.** It already reads every file of the folder. A Helm
  chart is recognized by its `Chart.yaml`, a values file by the release that names it, a JSON
  manifest by its content. A team then lists only what nothing can classify: scripts, notes, a
  scratch folder, data files no reader is known for (see
  [Recognize what the folder holds](#recognize-what-the-folder-holds)).
- **An ignored file is never managed, but may be inspected.** The operator never plans, edits or
  writes it, and may read it to keep its own writes safe.
- **Refuse a second copy of an object declared elsewhere in the folder**, in an ignored file or in a
  chart. This is the minimum for the release. Today such a write succeeds, and the applier then stops
  on the duplicate (see [the duplicate-object hazard](#the-duplicate-object-hazard)).
- **Share what each read finds about charts.** The graph of one repository already knows which
  charts it holds and which releases install them. Collected across repositories, that is an index of
  how an organization uses its charts, which today nobody has (see
  [Beyond one folder](#beyond-one-folder-an-index-of-charts-and-their-releases)).

## Why the patterns leave the repository

### Adopting a folder should not need a change to it

A platform team points a `GitTarget` at a folder an application team already owns. The folder holds
manifests, and also a chart, a script or two, and an old manifest someone kept. Today the operator
refuses the folder with a message like this one, from the layout corpus:

```text
foreign-file [solvable]: chart/templates/_helpers.tpl: foreign file chart/templates/_helpers.tpl
is not a managed manifest; remove it or name it in .gittargetignore
```

To go on, someone opens a pull request on the application team's repository to add
`.gittargetignore`, before the operator has written anything. The platform team is asking another
team to change its repository to try a tool, and the application team reviews a file about a tool it
may never have heard of. That is the wrong order for adoption: the operator should be able to start
on the folder as it is, show what it would write, and earn the change to the repository later.

With `spec.ignoredFiles`, the platform team writes the patterns where it already writes `spec.path`,
in the `GitTarget` it owns. The folder is accepted without a commit to it.

The first write still adds the bootstrap files a folder lacks: today `README.md` and
`.gittargetignore`, and `.sops.yaml` when the `GitTarget` encrypts. `.gittargetignore` leaves the
template with this proposal. `.sops.yaml` stays: the encrypted files the operator writes need it,
and a ready `.sops.yaml` is the easiest way for a team to start using SOPS. Whether a `README.md`
belongs in a folder the team already owns is debatable (see [open questions](#open-questions)).

### What else moves with the patterns

- **The operator's configuration is in one place.** Which folder, which cluster, which applier, and
  now which files to leave alone: all on the `GitTarget`, all visible with `kubectl get`.
- **Bad patterns fail at admission.** CEL rules on each entry reject the patterns that match
  everything (`*`, `**`, `/`, `*.yaml`, `*.yml`) when the `GitTarget` is applied, instead of a
  refusal at the next scan. The check that a pattern does not match a path the operator writes
  stays at write time: it depends on the tree.
- **No nested-copy rule.** Only the file at the folder's root counted, and a nested copy was itself
  refused. A list in the spec has no such case.
- **An edit is a change of the `GitTarget`.** Today the graph draws `.gittargetignore` as
  an input of its `GitTarget` ([routing.go](../../internal/depgraph/routing.go)), so a commit that
  edits it, written or arriving from outside, closes every open window of that `GitTarget`. With the
  property it is an option of the graph, and an edit is a change of the `GitTarget`, which already
  closes its windows. The edge stays correct and stops travelling through Git.

### What it costs

The patterns no longer travel with the content they describe. A pull request that adds a `scripts/`
folder needs a matching change to the `GitTarget`, in another place and often by another team, and
until then the folder is refused. The refusal names the file and the field, so the next step is
clear. Two `GitTarget`s on one folder in two clusters each carry the list. For an object the platform
team owns anyway, both costs are small, and the first one is the point: the platform team decides
what the operator leaves alone.

## `spec.ignoredFiles`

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

- **Syntax is exactly `.gitignore`:** each entry is one line of a `.gitignore`, matched relative to
  `spec.path`, later entries overriding earlier ones, `!` negating. The parser is go-git's own, as
  today, fed from the list instead of the file, so there is no glob code of our own.
- **A list, not one string.** Flux's `GitRepository.spec.ignore` holds a `.sourceignore` as one
  multi-line string. A list lets CEL check each entry and lets an error name the entry. Order
  matters for negations, so the list is atomic (`+listType=atomic`).
- **Omitted, nothing is ignored.** The strict default holds: a file the operator cannot classify
  refuses the folder, and the refusal names `spec.ignoredFiles`.
- **No migration.** There are no users. The operator stops reading `.gittargetignore`; a copy left in
  a folder is a foreign file like any other.

What changes in the code: the scan in [tree_view.go](../../internal/git/tree_view.go) and the write
check (`ignoreShadowPrecondition` in [plan_flush.go](../../internal/git/plan_flush.go)) take the
patterns from the resolved `GitTarget` metadata; the graph's `GitTarget` option carries them instead
of reading the file; the bootstrap template loses `.gittargetignore`;
[gittargetignore.go](../../internal/manifestanalyzer/gittargetignore.go) keeps its matcher and loses
the file loading; the spec
([gitpath-foreign-content-stringency.md](../spec/gitpath-foreign-content-stringency.md) §4) and the
e2e spec ([foreign_content_e2e_test.go](../../test/e2e/foreign_content_e2e_test.go)) follow.

## What an ignore means, and what it does not

Whatever the patterns' home, a line in them can mean three things to the team that writes it:

1. **"GitOps Reverser, leave these files alone."** This is what it does.
2. **"These files are not deployed."** False. Flux and Argo CD do not read it, so an ignored
   manifest in a folder they apply is still applied. Flux's `.sourceignore` and `spec.ignore` *do*
   change what Flux applies, which makes this reading likely.
3. **"GitOps Reverser, leave this object alone."** False. A pattern hides a file, and the object it
   declares is still watched. When that object changes in the cluster, the operator writes it again,
   at its own path, next to the hidden copy.

Readings 2 and 3 are where the damage comes from. The right tools for them exist elsewhere: "leave
this object alone" is the `WatchRule`'s `objectSelector`, and "this file is not deployed" belongs to
the applier (`.sourceignore`, `spec.ignore`, a kustomization that does not list the file). The field's
description says so.

| What the team keeps in the folder | Does an applier deploy it? | Today | Proposed |
| --- | --- | --- | --- |
| Scripts, notes, a scratch folder | No | A line in `.gittargetignore`, committed to the repository. | A line in `spec.ignoredFiles`. |
| A Helm chart | Only when a release renders it | A line in the file; the operator knows nothing about the chart. | Recognized, no line; the chart's known output feeds the graph. |
| A JSON manifest in a folder Argo CD applies as a directory | Yes | Refused as foreign, or hidden by a line. | Recognized as a manifest. |
| An old manifest kept "for reference" | Yes, in a folder Flux applies as a plain directory | Breaks: the operator writes a second copy, and the applier stops on the duplicate. | The second write is refused, naming both files. |
| A manifest the team wants to hand-maintain | Yes | Breaks the same way, the next time the object changes in the cluster. | Same refusal. |

## Recognize what the folder holds

### Every YAML and JSON file is parsed

The operator reads every file of the folder already. It classifies each YAML and JSON file by its
content alone, whatever its name and whatever the `GitTarget` watches:

- **A Kubernetes object** (`apiVersion`, `kind`, `metadata.name`) is a manifest. Classifying by
  structure keeps the acceptance gate independent of discovery: whether a type is watched can wobble,
  and a folder must not flip between accepted and refused with it.
- **A build directive or an operator file** (`kustomization.yaml`, `.sops.yaml`) is what it is today.
- **A recognized input**: a chart's file, a values file a release names, an input a
  `configMapGenerator` or an `ApplicationSet` git files generator reads. The graph already finds most
  of these.
- **Anything else is data.** It still refuses the folder unless `spec.ignoredFiles` names it: in a
  folder Flux applies as plain manifests, a YAML file that is not a Kubernetes object fails the whole
  generated build (`scanManifests` in Flux's `kustomize_generator.go`), so the refusal protects the
  team.

JSON needs one decision of its own: Argo CD's directory source applies `*.json`, Flux's plain-folder
generator does not. A JSON manifest is a manifest where an applier applies it, and data otherwise.

### Helm charts

Asking a team to ignore `chart/` asks them to tell the operator something it can see for itself:
the directory holds a `Chart.yaml`. Hiding the chart also throws away information the operator
needs: a chart's `crds/` folder and its untemplated templates declare objects the chart deploys, and
the operator should not write a second copy of those any more than of an ignored manifest.

Most of the reading is done. The graph draws every directory with a `Chart.yaml` as a `KindChart`
node, draws every file under it as an input, follows `Chart.yaml` dependencies, and scans templates
for `lookup` and `.Capabilities` ([deployers.go](../../internal/depgraph/deployers.go)). What it does
not do is look inside: today a release that renders a local chart "materialises output the graph
does not model" (corpus fixture
[helm-environment-values](../../internal/depgraph/testdata/2-rendered/helm-environment-values.md)).

A chart is a directory holding a `Chart.yaml` that parses (it has `apiVersion`, `name` and
`version`). Its files are the ones Helm loads, which excludes what its `.helmignore` lists. Helm is
an opinionated layout, so every file's role follows from its path:

| File | Role | What the operator does with it |
| --- | --- | --- |
| `Chart.yaml`, `Chart.lock` | Chart metadata | Parse. Dependencies are already drawn. |
| `values.yaml` | The chart's default values | Parse into a values node. |
| `values.schema.json` | The chart's input surface | Parse. Helm validates every values set against it before it renders. |
| `crds/*.yaml` | Objects Helm installs without templating | Parse as manifests: known output of the chart. |
| `templates/*.yaml` with no `{{` | A template that renders as itself | Parse as manifests: known output of the chart. |
| `templates/*.yaml` with `{{` | A template with actions | Opaque input. Its output is unknown. |
| `templates/_*.tpl`, `templates/NOTES.txt` | Helpers and release notes | Opaque input with no output of their own. |
| `charts/<name>/` | A subchart | A chart of its own, by the same rules. |
| `charts/*.tgz` | A packaged subchart | Opaque input. Its output is unknown. |
| Anything else (`files/`, `README.md`) | Chart files a template may read with `.Files` | Opaque input. |

The test for a template is the presence of `{{`, and it is deliberately blunt. Helm interprets every
`{{` in a template, including one inside a string value, so a file holding one is a template
whatever its intent. A file with none renders byte for byte as written.

What the graph gains:

- **Known output for a release.** A release that renders a local chart (a Flux `HelmRelease`, an
  Argo CD `Application` with a chart path) produces the chart's known objects plus an unknown
  remainder. A namespaced object without a namespace lands in the release namespace, the same rule
  as Flux's `targetNamespace`. A `HelmRelease` with `postRenderers` may change any identity, so its
  output stays unknown.
- **Values as data.** The chart's defaults, every values file a release references (already found
  for `helm.valueFiles` and `spec.chart.spec.valuesFiles`), and the inline values of a release
  (`spec.values`, `helm.values`, `helm.valuesObject`) become nodes, linked to the release that reads
  them. Values from the cluster (`valuesFrom`) and from another repository (Argo CD's `$values`
  references) stay inputs the graph names but does not hold. This is the input graph that
  [values-content-architecture.md](../design/support-boundary/values-content-architecture.md) asks
  for before values can ever become editable.
- **The schema.** With `values.schema.json` parsed, the graph knows every value the chart accepts:
  the closed input surface
  [helm-light-support-boundary.md](../design/support-boundary/helm-light-support-boundary.md) needs,
  without committing to anything it proposes.

What the operator does with it:

1. **Accepts the folder.** A recognized chart is not foreign content.
2. **Never writes into a chart.** A planned write into a chart's directory is refused, as a write
   outside `spec.path` is. The chart is read-only material; the operator does not reverse Helm.
3. **Refuses a second copy of a chart's known objects**, naming the chart file, whether or not a
   release in the tree renders the chart: a chart installed from outside the tree deploys the same
   objects.
4. **Reports values the chart's schema rejects.** The release fails when the applier renders it. The
   operator reports it and does not refuse the write: the mirror records what the cluster holds.
5. **Reports a chart inside a folder an applier deploys as plain manifests.** A template with actions
   generally does not decode, which fails Flux's generated build; a static one decodes and is applied
   twice. Unless `.sourceignore` or `spec.ignore` excludes the chart, which the graph does not model
   yet, the folder is broken for that applier.

Still refused: a chart at the root of `spec.path` (Argo CD renders such a path as Helm, so plain
manifests there are never applied; the refusal says to point the `GitTarget` at another folder), and
a `Chart.yaml` that does not parse, whose directory stays foreign.

Out of scope: rendering charts and writing back through them. A static template is the obvious first
step if that changes, since its render is the identity, but that is the reverse direction and a
separate decision.

## The duplicate-object hazard

A unit probe on `depgraph-in-production` (ecf4f2d1), run once and not committed:

| Step | State |
| --- | --- |
| The repository holds `legacy-old.yaml` with Pod `default/pod-x`, and the ignore patterns hold `legacy-*.yaml`. | Accepted. |
| A watch event for Pod `default/pod-x` arrives. | The operator does not see the existing file. |
| The worker commits. | No error. The tree now holds `legacy-old.yaml` **and** `default/pods/pod-x.yaml`, both declaring the same Pod. |

What the user sees next depends on the folder:

- **A plain folder Flux applies:** Flux's generated kustomization lists every manifest under the
  path, kustomize refuses a build that declares one object twice, and Flux stops applying the whole
  folder. One stale file has blocked every change in it.
- **A kustomize folder whose kustomization lists the ignored file:** the operator refuses the folder
  (a build that reads an ignored file fails). Safe, but the team is stuck until they remove the
  pattern or the file.

Deleting the object does not help either. The operator has no file to remove, the applier recreates
the object from the ignored file, and the recreation is a watch event that leads to the duplicate
above. This follows from the same mechanism and was not probed.

Moving the patterns into the `GitTarget` does not change any of this: the hazard is in what an
ignored file declares, not in where the pattern is written. Three facts about today's guards:

- **The write check compares paths.** `ignoreShadowPrecondition` refuses a write whose *path* a
  pattern matches. An ignored file that declares the same *object* at another path passes.
- **Resync is no safer.** It runs through the same preconditions.
- **The graph seeing both files is not a guard.** The graph holds the content of every file, ignored
  ones included, so it counts every build that reads one. Nothing on the write path asks it whether a
  planned object is already declared elsewhere.

The probe had no applier bound, so it does not show whether the graph's applier checks refuse the
duplicate once one is. The spec names a related gap: a file moved off its canonical path and ignored
afterwards ([gitpath-foreign-content-stringency.md](../spec/gitpath-foreign-content-stringency.md)
§4.3, "Residual edge"), deferred because it needs the operator to read ignored files, which the new
contract allows.

### Refuse a second copy (release minimum)

One check covers ignored files and charts: a write that would create an object some ignored file or
some chart declares is refused, naming both files, for live writes and resync, with or without an
applier bound. For an ignored file, the refusal offers the two fixes that match what the team meant:

- remove the pattern, so the operator owns the existing file (the file holds a live object), or
- exclude the object from the `WatchRule` with an `objectSelector` (the team wants to own it).

Matching on the identity written in the file is the first version, but the identity an applier
applies can differ: Flux's `spec.targetNamespace`, Argo CD's destination namespace and a Helm
release's namespace all set the namespace of a document that has none. A document without a
namespace therefore matches any namespace for the same group, kind and name. That refuses more than
strictly needed and never less.

### Later, with evidence: refuse ignoring a deployed object

Stronger: a pattern that hides a file declaring Kubernetes objects is allowed only where the operator
can see that no applier deploys it. That turns readings 2 and 3 into a refusal when the pattern is
added, instead of a broken applier later. It needs more than the graph gives today: "no applier
deploys this" is hard to prove when no applier is bound (the usual state at first adoption), when
source ignores are not modeled, or when rendering is opaque, and an `Unknown` answer must refuse. A
team could then not ignore a manifest until an applier is bound. The tests below should show that
cost is worth it before it ships.

Rejected: limiting patterns by shape (directories and non-YAML only). A directory pattern such as
`legacy/` hides deployed manifests as well as `legacy-*.yaml` does; only what the ignored content
declares decides.

## Why the strict default stays

A file the operator cannot classify may be deployed by an applier or read by a build, and the
operator cannot keep any promise about a folder whose content it cannot model. Recognizing charts,
inputs and JSON manifests shrinks what it cannot classify; `spec.ignoredFiles` is how a team names
the rest. What is left after recognition:

- **Non-YAML passengers:** scripts, notes, a `Makefile`, a scratch folder.
- **Data files no reader is known for**, such as the `deployments/*/*.yaml` of the corpus folder
  [argocd-applicationset-files](../../test/fixtures/gitops-layouts/3-expanded/argocd-applicationset-files/README.md),
  inputs to an `ApplicationSet` git files generator the graph does not model yet. Modeling the
  generator moves them into "recognized".

Spec §1 also argues that accepting content is irreversible: a future feature that owns that content
could not ship without changing the meaning of files users already have. That overstates it: such a
feature would be opt-in, and changes nothing for teams that do not turn it on. The strict default
rests on the present reason above, not on that ratchet. Correcting §1 is a separate edit to the
spec.

## Beyond one folder: an index of charts and their releases

The graph of one repository already holds most of an answer nobody has today: which charts exist,
which releases install them, at which version, with which values. A chart's author sees how it is
used only through bug reports. For a public chart that will never be complete, but inside an
organization it can be close: the platform team publishes charts, and the application teams'
repositories install them.

Each worker reads its branch's repository anyway. What it finds about charts can be published as
findings: the charts a repository holds, with their values schema; every release that installs a
chart, local or from a Helm or OCI repository, with the chart reference, the version, and the values
sources it names. A separate, read-only component collects those findings across repositories into
one index of known and installed charts. It stays off the write path: it never decides a write, so
it can lag, be rebuilt, or read repositories no `GitTarget` writes.

What that index answers:

- **Editing a chart.** Which releases set `ingress.enabled`? Which still pass a value the next version
  removes? Which override the default being changed? Today a platform team answers this by searching
  repositories by hand, or not at all.
- **Refactoring.** Moving a chart, renaming a value, splitting a chart in two: the index lists
  every release to change with it, in every repository it read.
- **Version spread.** Which versions of a chart run where, across Flux and Argo CD alike.

The same index is the ground a future GUI stands on: an application assembled from a chart and its
values, with one view across Flux and Argo CD, because the graph models both. That is a direction,
not part of this proposal; what this proposal adds toward it is that charts are recognized and their
values become data.

## Tests to write before choosing the final policy

Each is a use case. Together they decide the release minimum and whether the stronger refusal ships:

- a folder with scripts accepted by `spec.ignoredFiles`, with no commit to the repository
- a pattern that matches everything rejected at admission, and a pattern that shadows a path the
  operator writes refused at write time
- an ignored manifest and a watch event for its object, with a Flux applier bound to the folder as a
  plain directory
- the same, with Argo CD bound as a directory source, for a `.yaml` and a `.json` file
- the same object reaching the folder through resync
- a file moved off its canonical path and ignored afterwards
- an ignored document without a namespace, applied by a Flux `Kustomization` with `targetNamespace`
  and by an Argo CD `Application` with a destination namespace
- the object deleted in the cluster while an ignored file declares it
- a watch event for a CRD a local chart ships in `crds/`, and for an object in a static template,
  with and without a release rendering the chart
- a chart with a `.helmignore`, a subchart, a packaged subchart and a template holding `{{` only in a
  string value
- a release whose inline values fail the chart's schema
- a chart at the root of `spec.path`

## Open questions

- Should the first write add `README.md` to a folder the team already owns? It tells a reader of the
  repository that the operator writes the folder, but it is the last change the operator makes there
  that nobody asked for. A new folder the operator creates is a different case from an existing one.
- When an applier is bound, do the graph's applier checks already refuse the probe's duplicate? The
  ignored-manifest tests settle it.
- How should the operator treat a file in the folder for an object the `WatchRule` excludes? The
  refusal sends teams to the `objectSelector`, so the answer has to be clear before it recommends it.
- Should schema failures be a condition on the `GitTarget`, an event, or only a graph report?
- Where do the chart findings go: a status the index reads, an object per repository, or an export
  the CLI writes?

## Reference: what `.gittargetignore` does today

The authoritative description is
[gitpath-foreign-content-stringency.md](../spec/gitpath-foreign-content-stringency.md) §4.

- A `GitTarget`'s folder belongs to the operator. A file that is not managed YAML, a build directive
  (`kustomization.yaml`), an operator file (`README.md`, `.sops.yaml`) or a harmless repository file
  (`*.md`, `LICENSE`, `.gitignore` and similar) is **foreign** and refuses the whole folder.
- `<spec.path>/.gittargetignore` lists, in `.gitignore` syntax, files the operator does not scan, plan
  or write, YAML included. Only the file at the folder's root counts; a nested copy is itself refused.
- Patterns that match everything (`*`, `*.yaml`, `**/*` and the like) refuse the folder when the file
  is read. Every planned write is checked against the patterns, and the flush is refused if a pattern
  matches a path the operator writes.
- The bootstrap commit stages a fully commented `.gittargetignore` that ignores nothing in every
  folder that lacks one.
- Code: [gittargetignore.go](../../internal/manifestanalyzer/gittargetignore.go) (375 lines), the
  scan, the write check, the graph edge, the bootstrap template, about 480 lines of unit tests and one
  e2e spec.
