# The dependency graph: next pull request, and backlog

Status, 2026-12-08. The dependency graph ([internal/depgraph](../../internal/depgraph/graph.go))
decides, on the write path, what a change reaches. Steps 0 to 8 are built (#523, #529, #530, #532).
What each step decides, the rules that hold and the tests that decide a change are in
[the dependency graph on the write path](../spec/dependency-graph-on-the-write-path.md). What a
`GitTarget`'s folder may hold is in [the folder rule](../spec/gittarget-folder-rule.md). The
situations both serve are in [adopting a repository](adopting-a-repository-use-cases.md).

The order of what follows: files a build reads count as used, then safe adoption, then refusals a
team can fix from their message, then evidence from real repositories, and Helm last. Fully
reversing Helm, writing a live change back through a chart or its values, is not expected soon.

## Next: a file a `configMapGenerator` reads is used, whatever the patterns say

On `configmap-generator-files`, stacked on #532.

A team keeps configuration as plain files and lets kustomize turn them into a ConfigMap:

```yaml
# apps/site/kustomization.yaml
resources: [deployment.yaml]
configMapGenerator:
  - name: site
    files: [nginx.conf, docs/guide.md]
    envs: [config/site.env]
generatorOptions:
  disableNameSuffixHash: true
```

The operator already writes a live edit of `site` back into the file each key came from
([generator_write.go](../../internal/manifestanalyzer/generator_write.go), #455), and the render
proves it. That works for `nginx.conf`. It breaks as soon as an ignore pattern matches an input:

- **`docs/guide.md` matches the default `*.md`**, so the scan never reads it, and the folder is
  refused: `build . reads docs/guide.md, which the default ignore pattern "*.md" (a spec.ignoredFiles
  entry "!docs/guide.md" takes it back) excludes`. The fix is an entry whose only purpose is to say
  what the kustomization already says.
- **`config/` in `spec.ignoredFiles`**, for scripts the folder also keeps there, refuses the same
  way, and the walk never descends `config/`, so the entry that takes `site.env` back must come after
  it and match exactly.
- **A write-through to a matched input** would also be refused by the
  [shadowing check](../spec/gittarget-folder-rule.md#the-shadowing-invariant), since the pattern
  matches a path the operator writes.

The patterns are for files nothing reads. A file a `configMapGenerator` names is read by the build
by construction: the kustomization registers it as used.

### The rule

**A file a `configMapGenerator` entry reads, through `files:` or `envs:`, is a generator input.
Its role is decided before the ignore patterns, as `kustomization.yaml`'s is.** No default hides it,
so it needs no entry, and an entry over it changes nothing, as `chart/` changes nothing for a chart.
It is read, rendered, and written through when its entry supports write-through, under the rules
that hold today:

- **Write-through needs the name hash off** (`disableNameSuffixHash`). A hashed entry still refuses
  the folder, with that fix: its object is renamed on every content change, so no write reproduces
  the edited object.
- **An input inside a chart is read-only.** The chart rule wins: a live edit that would
  change it is refused, naming the chart.
- **An input outside `spec.path` is read-only.** The write jail wins.
- **A file a kustomization also lists under `resources:` stays a resource**, as today.
- **`secretGenerator` stays refused** (#455: SOPS inputs, Argo CD needs KSOPS).

### The parts

1. **Inputs are known before the patterns apply.** Kustomizations are never ignorable, so the scan
   reads them first, collects the inputs of their `configMapGenerator` entries, and only then
   classifies. The `IgnoreMatcher` learns the folder's inputs and never matches one, as it never
   matches an operator file today (`MatchingPattern`, `Describe`), so every caller agrees from one
   place: the walk (`ClassifyEntryIn`), the store's builds (`treeView.builds`), the shadowing check,
   the second-copy check, and the onboarding scan
   ([analyzer.go](../../internal/manifestanalyzer/analyzer.go)). An input under an ignored directory
   is read from the view by path (`AttachGeneratorInputs` already has the reader), since the walk
   does not descend the directory. The matcher is relative to `spec.path` and the render scope to
   its anchor ([render_scope.go](../../internal/git/render_scope.go)): one test per coordinate.
2. **The scan report names each input and its reader:** the file, the kustomization and the entry
   name. A team sees why a file it might have ignored is read.
3. **Docs follow:** the role row and the ordering paragraph of
   [the folder rule](../spec/gittarget-folder-rule.md#the-roles), R12 in
   [adopting a repository](adopting-a-repository-use-cases.md#r12-a-team-manages-what-the-defaults-ignore)
   and its row in the refusal table, the `ignoredFiles` row of
   [configuration.md](../configuration.md), and the defaults paragraph of
   [UPGRADING.md](../UPGRADING.md), which still tells a team to add the entry.

### Tests, each named by its use case

- a generator that reads `docs/guide.md`, with no entry: the folder is accepted, and a live edit of
  the generated ConfigMap's `guide.md` key rewrites the Markdown file. It replaces
  `TestNewWriteBatch_ABuildThatReadsMarkdownNamesTheDefaultPattern`
- an `envs:` file under a directory `spec.ignoredFiles` names: accepted, and a live edit of its key
  edits its line; a script beside it stays ignored
- an entry naming the input exactly (`docs/guide.md`) changes nothing: accepted, written through
- a Markdown file nothing reads, beside the input, stays ignored; with `!*.md`, it refuses the folder
  as today
- a `resources:` file a pattern matches still refuses the build, naming the pattern
- an input inside a chart: the folder is accepted, and a live edit that would change the input is
  refused, naming the chart
- an input outside `spec.path`: read, and a live edit that would change it is refused, naming the
  file
- a hashed entry reading `docs/guide.md`: refused for the hash only, with its fix
- the onboarding scan and the operator classify the same fixture the same way
- end to end: a folder with `docs/guide.md` read by a generator and no `spec.ignoredFiles`; a live
  edit of the ConfigMap lands in `docs/guide.md`, under its author

### Not in this pull request

- **Other files a build reads.** A patch, a component or a `replacements` source a pattern matches
  still refuses the build. The same rule may fit them; it waits for a repository that needs it.
- **A hashed generator as a read-only input.** Its inputs could be accepted without write-through,
  but a watched ConfigMap with a hashed name would then be written as a plain manifest beside the
  generator: a second copy by another route. It needs its own decision.

## Backlog

Groups in the order above. In no fixed order within a group.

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

Each item moves toward Helm one step, and each is its own decision.

- **Charts in the graph.** The graph treats a release that renders a local chart as output it does
  not model (corpus fixture
  [helm-environment-values](../../internal/depgraph/testdata/2-rendered/helm-environment-values.md)).
  It would learn:
  - **What a release may apply:** the objects its chart's CRDs and static templates declare, plus a
    remainder it does not know. That is "possibly applied", never "proven applied"
    ([three levels](../spec/gittarget-folder-rule.md#what-a-chart-declares-and-what-a-release-applies)):
    enough to widen what a change reaches, never to prove that an applier does not apply something.
    A namespaced object without a namespace lands in the release namespace; a `HelmRelease` with
    `postRenderers` may change any identity.
  - **Values as data:** the chart's defaults, every values file a release names, and a release's
    inline values (`spec.values`, `helm.values`, `helm.valuesObject`), linked to the releases that
    read them. A values edit reaches every release that consumes it. Values from the cluster
    (`valuesFrom`) or another repository (Argo CD's `$values`) stay inputs the graph names and does
    not hold. This is the input graph
    [values-content-architecture.md](../design/support-boundary/values-content-architecture.md) asks
    for before values become editable.
  - **The schema:** `values.schema.json` describes what the chart accepts
    ([helm-light-support-boundary.md](../design/support-boundary/helm-light-support-boundary.md)),
    and is closed only where it says so (`additionalProperties: false`). A release's effective
    values are validated as Helm does before it renders: the chart's defaults, then the values files
    in the release's order, then its inline values, each subchart's part against its own schema. A
    missing input (`valuesFrom`, `$values`) makes the answer "not checked", never "valid". A
    rejected value is reported, never refused.
  - **A chart in a folder an applier deploys as plain manifests:** reported. A template with actions
    does not decode, which fails Flux's generated build; a static one is applied twice.
- **Objects a Helm release owns** ([not handled](../spec/gittarget-folder-rule.md#what-chart-membership-decides)),
  judged from the live object rather than the tree. As far as we know, Helm 3 stamps the objects of
  a release with the `meta.helm.sh/release-name` annotation, and Flux's helm-controller uses the
  Helm SDK; Argo CD renders with `helm template`, so its objects carry Argo CD's tracking label
  instead. Both to verify before building. Whether a watched object a release owns is reported or
  refused is its own decision. CRDs a chart ships in `crds/` are likely not part of it: Helm
  installs them once and does not manage them after; to verify.
- **Render a local chart with Helm's engine**, with the values the graph holds, so a template with
  `{{` has known output and an object can be proven applied. `lookup` and `.Capabilities` stay
  cluster inputs, and gaps. This adds Helm as a dependency.
- **Edit a static template or a CRD in place.** Its render is the identity, so an edit is as safe as
  in a plain manifest, but only for an object proven applied: its tests hold a disabled subchart and
  a file `.helmignore` excludes.
- **Edit values, explicitly.** A request names a release and a value, and the operator commits it to
  the values file or inline value the release names, verified by rendering. This is the Git
  authoring gateway of
  [values-content-architecture.md](../design/support-boundary/values-content-architecture.md).
  Inferring a values edit from a live change of a rendered object is not planned: one value shapes
  many objects, and a rendered field does not say which value made it.
- **An index of charts and their releases.** Each worker publishes the charts a repository holds
  with their schema, and every release with its chart, version and values sources. A read-only
  component collects them across repositories, off the write path, and answers which releases set a
  value, which still pass one the next version removes, and which versions run where.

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

- **A folder's files as a ConfigMap without a kustomization,** opt-in: the operator itself, not a
  `configMapGenerator`, maps a folder's files to a ConfigMap's keys. The kustomize route is the
  [next pull request](#next-a-file-a-configmapgenerator-reads-is-used-whatever-the-patterns-say).
- **JSON manifests,** for a folder Argo CD applies as a directory, which reads `*.json`; Flux's
  plain-folder generator does not. The shape, when it comes: one object per file, as Argo CD
  requires; an edit keeps the file JSON, with its key order and indent; a new object is written as
  YAML; a Secret in a JSON file is refused, since the writer encrypts Secrets only as `.sops.yaml`.
- **Jsonnet**, evaluated as Argo CD does, with `.libsonnet` libraries as import inputs.
- **Refuse ignoring a deployed object the operator does not watch:** an ignored file declaring an
  object an applier deploys but no `WatchRule` watches is harmless to the operator, and refusing it
  would need proof of what the applier deploys before one is bound. Not planned.

### Open questions

- Should the first write add `README.md` to a folder the team already owns?
