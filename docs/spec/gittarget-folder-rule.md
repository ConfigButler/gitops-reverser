# The folder rule: what a GitTarget's folder may hold

> **spec**: current behavior. The code cites this page; change one, change the other. Index:
> [`../INDEX.md`](../INDEX.md)

A `GitTarget` claims its folder: every file in it has a role, or the folder is refused before
anything is written. The rule follows the appliers. Flux's generated kustomization for a plain
folder decodes every `.yaml` and `.yml` file under the path and fails the whole build on one that is
not Kubernetes (`scanManifests` in `fluxcd/pkg/kustomize`). Argo CD's directory source reads
`.yaml`, `.yml`, `.json` and `.jsonnet`: a JSON file that is not one object with a kind fails the
whole generation, a YAML file that does not decode fails it once it looks like a manifest, and a
`.jsonnet` file is evaluated (`argoDecode` in [deployers.go](../../internal/depgraph/deployers.go)
follows the repo server).

The situations this serves, and what a team sees in each, are in
[adopting a repository](../future/adopting-a-repository-use-cases.md). The code is
`ClassifyEntryIn` in [gittargetignore.go](../../internal/manifestanalyzer/gittargetignore.go).

## The roles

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
| `.gittargetignore` | Obsolete: refuses nothing, its patterns are not read, and the operator logs a warning once per file |

Non-Kubernetes YAML is allowed when it has a recognized role (a chart's file, a build input, a
patch, a generator input or a values file a release names, or the operator's `.sops.yaml`) or when
it is ignored. A suggestive name such as `values.yaml` alone is not a role.

An operator file, a build directive and a chart's file are matched before the ignore patterns, so a
pattern cannot hide the operator's own files, silence a kustomize refusal, or change what a chart's
file is: `chart/` in `spec.ignoredFiles` changes nothing. The ignore patterns are matched next, so a
team can leave out a manifest.

## `spec.ignoredFiles`

The platform team names, in the `GitTarget`, the files the operator leaves alone. The folder is
accepted without a commit to the team's repository.

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: shop
spec:
  path: apps/shop
  ignoredFiles:
    - scripts/
    - legacy/*.yaml
    - "!legacy/keep.yaml"
```

- **The syntax is exactly `.gitignore`.** Each entry is one line, matched relative to `spec.path`,
  later entries overriding earlier ones, `!` negating. The parser is go-git's own, fed from the list.
- **A list, not one string.** CEL checks each entry, and an error names it. Order matters for
  negations, so the list is atomic (`+listType=atomic`).
- **Patterns that match everything fail at admission:** `*`, `**`, `/`, `**/*`, `*.yaml`, `*.yml`,
  `**/*.yaml`, `**/*.yml`. Whether a narrower pattern matches a path the operator writes depends on
  the tree, so that stays a write-time check ([the shadowing invariant](#the-shadowing-invariant)).
- **The patterns are an option of the graph.** An edit of the `GitTarget` closes its windows.

The patterns start with defaults, read before `spec.ignoredFiles`: `*.md`, `*.markdown`, `LICENSE`,
`LICENCE`, `COPYING`, `NOTICE` (each also with `.txt`), `.gitignore`, `.gitattributes`, `.gitkeep`
and `.keep`. A folder holding docs and a license needs no entry. They are patterns, not a fixed
role, so a later entry overrides one as in any `.gitignore`: `!*.md` takes Markdown back. An entry
that repeats a default is harmless. The defaults are prepended in code (`DefaultIgnoredFiles`), not
set as a schema default on the field: setting the field would replace a schema default, and a team
adding `scripts/` would find its other Markdown refused.

The patterns hide a file from the operator, never from Flux or Argo CD, and never hide the object
it declares: the field's description says so.

## Unknown file types stay refused

A file in no role above refuses the folder until a pattern names it. This is the reversible choice.
Refusing a file type today and accepting it later breaks nobody; accepting it today and refusing it
later breaks every folder that holds one. And a reason to refuse can appear later: an applier that
starts evaluating a new file type, as Argo CD evaluates `.jsonnet` and a config management plugin
may read any file, makes a folder the operator cannot model.

Jsonnet stays refused. Supporting it would mean evaluating `.jsonnet` files as Argo CD does, and
following their imports: a `.libsonnet` library is read only through an `import`, from anywhere in
the repository, so it would need a role of its own. JSON manifests are refused for the same reason
as any unknown type; supporting them is in the
[backlog](../future/dependency-graph-plan-and-backlog.md#directions).

## Charts

A chart is a directory below `spec.path` holding a `Chart.yaml` that parses with `apiVersion`, `name`
and `version` set. A file belongs to the innermost chart above it, so a subchart is a chart of its
own. A `.helmignore` is not read: a file Helm leaves out is still chart material. A chart at the
root of `spec.path`, or a `spec.path` inside a chart, is refused, since Argo CD renders a chart's
path as Helm and the operator's manifests there would never be applied. A planned write into a chart
is refused (`chartPrecondition` in [plan_flush.go](../../internal/git/plan_flush.go)).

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
as written. The scan report (`manifest-analyzer --mode scan-repo`) lists each chart with its files,
their roles and which hold `{{`, the values its `values.yaml` sets, and whether it has a schema.

Only `Chart.yaml` decides a chart. Every other file of it is parsed for the report alone: a
`values.yaml`, `values.schema.json` or template that does not parse is a diagnostic in the report,
and changes nothing the operator does.

### What a chart declares, and what a release applies

A file without `{{` says what the file holds, not that a release installs it. Three levels stay
apart:

| Level | Means | What decides it | Used for |
| --- | --- | --- | --- |
| Declared | A CRD or static template holds the object | The file alone | The scan report, nothing else |
| Possibly applied | A release in the tree renders the chart, and nothing known excludes the file | The graph, after the release | Widening what a change reaches |
| Proven applied | Helm would install the object for this release | Rendering the release: its values, the `condition` and `tags` of each dependency, `.helmignore`, a library chart (which renders nothing) | Editing a chart file in place, later |

A dependency's `condition` or `tags` can disable a whole subchart, `.helmignore` can leave a file
out of the chart Helm loads, and whether anything installs the chart at all is not in the tree. So
"declared" decides nothing on the write path.

### What chart membership decides

Chart membership keeps a file out of the writer: it is never managed, written or placed into. It
decides nothing else. It does not authorize writing the chart's objects elsewhere, does not
establish who owns them, and does not keep the chart out of a build:

- **Flux's generated build reads every YAML file under a plain folder**, a chart's included
  (`applyFluxPath` in [deployers.go](../../internal/depgraph/deployers.go) models it). Its
  `Chart.yaml` and every template with `{{` fail that build, whatever the operator does. The shape
  that works is a `kustomization.yaml` that lists the folder's manifests and leaves the chart out
  ([adopting a repository, R2](../future/adopting-a-repository-use-cases.md#r2-a-folder-holds-manifests-beside-a-helm-chart)).
- **A kustomization may name a chart's static file in `resources:`.** The file is then a plain
  manifest in that build.

The ordinary checks stay authoritative for both: a write is verified against the builds it reaches,
so a write that would put two copies of an object in one build fails there, chart or not. The
second-copy check does not read chart files.

**Not handled:** an object a Helm release installs belongs to that release. When a `WatchRule`
watches it, the operator writes it to Git as a plain manifest, and the object has two owners. The
tree cannot catch it. The team leaves such objects out with the `objectSelector`, for example by
the `app.kubernetes.io/managed-by: Helm` label most charts set.

## No second copy of an ignored object

An ignored file still deploys: the applier reads it as a plain manifest. A write that creates an
object an ignored file outside a chart declares would put a second copy in the same build, which
kustomize refuses and which stops Flux applying the whole folder. So it is refused, on a live write
and on a resync, naming the object, the ignored file, the pattern that ignores it and the path the
operator would have written (`secondCopyPrecondition` in
[plan_flush.go](../../internal/git/plan_flush.go), `IssueSecondCopy`, reason
`WriteBoundaryRefused`). The documents come from the graph (`ObjectsNamed`), which holds every file,
ignored ones included.

**Each conflict is found before its conflicting write, usually at adoption.** A resync plans every
object of one watched type from the cluster, so an object that is live, watched, and declared only
in an ignored file is refused by the first resync of its type. Each type resyncs and commits on its
own, so adoption can be partial: the ConfigMaps can be committed before the resync of the Services
finds a conflict, and a successful resync of that type clears the refusal
([R10](../future/adopting-a-repository-use-cases.md#r10-adoption-finds-a-conflict-in-one-type)).

**Keeping a manifest by hand takes two settings:** leave its object out of the `WatchRule` with the
`objectSelector`, so the operator never writes it, and name its file in `spec.ignoredFiles`, so the
operator never manages it. The first alone is not enough under `spec.prune.mode: Always`, which
removes a managed document whose object it did not select; the second alone is not enough, since
the object is still watched and its write is refused as a second copy
([R9](../future/adopting-a-repository-use-cases.md#r9-keep-a-manifest-by-hand)). An ignored file
declaring an object no `WatchRule` watches refuses nothing.

The fix in the message depends on the file. For a YAML manifest: remove the pattern, so the operator
owns the file, or leave the object out with the `objectSelector`. For a file the operator cannot
manage, such as a JSON manifest or a List: rewrite it as YAML with one document per object, or leave
the object out.

A List declares its items: kustomize, Flux and Argo CD apply the items of a kind ending in `List`
that holds an `items` array, nested lists included, and the graph reads them the same way. A
document without a namespace matches any namespace for the same group, kind and name, since Flux's
`spec.targetNamespace`, Argo CD's destination namespace and a Helm release's namespace all set it.
That refuses more than needed, never less.

## The shadowing invariant

**No path the operator writes is matched by an ignore pattern.** A pattern over a file the operator
writes would blind it to its own file: it could not update or delete it, and would create it again
for ever. Write paths are known only at write time, so every planned create, edit and delete is
checked against the patterns before the commit (`ignoreShadowPrecondition` in
[plan_flush.go](../../internal/git/plan_flush.go)). A match refuses the flush before a byte is
written and stalls the `GitTarget` with reason `IgnoreShadowsManagedPath`. A resync plans the whole
desired set, so it catches a new pattern over an existing file. The invariant does not depend on
how placement chooses a path, so it keeps future configurable placement safe.
