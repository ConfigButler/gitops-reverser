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

Someone edits the live `site` ConfigMap. The edit lands in the file each key came from: the whole
of `nginx.conf` or `docs/guide.md` for a `files:` key, one line of `config/site.env` for an `envs:`
key ([generator_write.go](../../internal/manifestanalyzer/generator_write.go), #455). The render
proves it: the folder built with the planned bytes must give the live object. No plain manifest of
`site` is ever written beside the generator, which would put a second copy in the build.

That works for `nginx.conf`. It breaks as soon as an ignore pattern matches an input:

- **`docs/guide.md` matches the default `*.md`**, so the scan never reads it, and the folder is
  refused: `build . reads docs/guide.md, which the default ignore pattern "*.md" (a spec.ignoredFiles
  entry "!docs/guide.md" takes it back) excludes`. The fix is an entry whose only purpose is to say
  what the kustomization already says.
- **`config/` in `spec.ignoredFiles`**, for scripts the folder also keeps there, refuses the same
  way, and the walk never descends `config/`.
- **A write-through to a matched input** is refused by the
  [shadowing check](../spec/gittarget-folder-rule.md#the-shadowing-invariant), since the pattern
  matches a path the operator writes.

The patterns are for files nothing reads. A file a `configMapGenerator` names is read by the build
by construction: the kustomization registers it as used.

### The rule

**A file a `configMapGenerator` entry reads, through `files:` or `envs:`, is a generator input.
Its role is decided before the ignore patterns, as `kustomization.yaml`'s is.** No default hides it,
so it needs no entry, and an entry over it changes nothing, as `chart/` changes nothing for a chart.
It is read, rendered, and written through under the rules that hold today:

| Live change of the generated ConfigMap | Lands in |
| --- | --- |
| A `files:` key's value | The whole file, byte for byte |
| An `envs:` key's value | Its line, edited in place; comments, order and other lines keep their bytes |
| A `literals:` key's value | Its `KEY=value` item in the kustomization |
| A new key | The entry's env file when it has exactly one, else its `literals:` when it has some and no env file; otherwise refused, naming the entry |
| A removed key | Its env line or literal goes. A removed `files:` key is refused by the planner: its value is the whole file, and there is no line to remove |
| `binaryData`, anything outside `data` | Refused by the planner, naming the field. A binary `files:` input fills `binaryData`, but the operator writes no binary input; the fields outside `data` come from the kustomization |
| A delete of the ConfigMap | The entry goes, with the inputs only it reads |

The limits stay:

- **Write-through needs the name hash off** (`disableNameSuffixHash`). A hashed entry still refuses
  the folder, with that fix: its object is renamed on every content change.
- **An input inside a chart, or outside `spec.path`, is read-only.** The chart rule and the write
  jail win: a live edit that would change it is refused, naming the file.
- **An input more than one render root reads is read-only.** A base's generator built by two
  overlays: the edit would change both, so it is refused, as for any shared file. Two checks say so
  today: the analyzer's (`GeneratedObject.Roots`) and the fan-in check's; once the graph answers,
  the analyzer's goes.
- **A file a kustomization also lists under `resources:` stays a resource.**
- **`secretGenerator` stays refused** (#455: SOPS inputs, Argo CD needs KSOPS).

### In the graph

The graph draws a generator input today as `file:<input> → build:<dir>` (`reads`, evidence
`generator <name>`), and the generated object as `build:<dir> → rendered:<root>|ConfigMap|…`
(`produces`, evidence `configMapGenerator`), drawn where kustomize's `configuredIn` points. So an
input edit reaches every object the build renders, and `Settle` re-renders them all to find the one
that changed. The relationship between a file and the object it fills is in the analyzer
(`GeneratedObject.Entry`, `inputUseCounts`), not in the graph. This pull request puts it in the
graph, as step 9 of [the graph on the write path](../spec/dependency-graph-on-the-write-path.md):

```text
file:apps/site/kustomization.yaml ──contains──▶ generator:apps/site|ConfigMap||site
file:apps/site/nginx.conf ──reads "files: nginx.conf"──▶ generator:apps/site|ConfigMap||site
file:apps/site/config/site.env ──reads "envs"──────────▶ generator:apps/site|ConfigMap||site
generator:apps/site|ConfigMap||site ──produces──▶ rendered:<every root that renders it>|ConfigMap||site
```

1. **A generator node per entry**, `KindGenerator`, keyed by the kustomization's directory, the
   kind (`ConfigMap`, or `Secret` for a `secretGenerator`) and the entry's namespace and name. The
   declaration frag draws it and its input edges (`kustomizationReads` in
   [sources.go](../../internal/depgraph/sources.go)), one `reads` edge per input file, the evidence
   naming the field and the key. The render frag draws `generator → rendered` for every object
   kustomize says the generator made (`GeneratedBy`) whose entry the render proves.
2. **Attribution is proven, or the object keeps the build edge.** Kustomize names the
   kustomization and the builtin that generated an object, never the entry, so the entry is found
   by name, and the name proves it only when it allows no other entry. Two rules prove it: the
   kustomization holds one `create` entry of that kind, or no transformation that may rename
   touched the object (a prefix, a suffix, a patch, a replacement, a plugin) and exactly one entry's
   name, with its hash suffix when the hash is on, is the rendered name. With entries `site` and
   `prod-site` under `namePrefix: prod-`, the object `prod-site` comes from `site`; a match by
   rendered name alone picks `prod-site`. The analyzer's matcher (`generatorEntryFor`) takes this
   rule and is exported, so the writer and the graph share one rule. An object the rule does not
   prove keeps today's `build → rendered` edge alone, and the inputs of its kustomization's entries
   keep their edge to the build.
3. **An input reaches the build only when it can change more than its object.** With the hash off
   and `behavior` create, a value edit changes the generated object and nothing else, unless a build
   on the way has a cross-object feature (`replacements`, `vars`, a plugin: `chainOf`, as
   `routeFile` draws for a document). So the input's edge goes to the generator only, and the
   generator draws `may-influence` to each such build. With the hash on, or `behavior` merge or
   replace, the input keeps its edge to the build as well: a rename rewrites every reference. A
   gap stays an answer (rule 6): an entry whose sources do not parse keeps the build edge. This is
   less propagation, not less rendering: the build recorded reading the input, so an input edit
   still renders the build again; what it saves is re-checking the build's other objects and what
   depends on them.
4. **A build that fails gives the broad answer back.** An input edit can break the build however
   valid the declaration: a key that `envs:` and `literals:` both supply fails kustomize
   (`illegally repeats the key`). The failure's gap is at the build, which a precise input no longer
   reaches. So a build that fails draws every generator input it recorded reading as a read of the
   build, and both the commit that breaks it and the one that repairs it reach the gap through the
   graph of the side where it fails.
5. **Reads are unchanged.** `ReadScope`, `RenderRootsReading` and the fan-in check read kustomize's
   recorded and declared reads, not edges, so they count an input's readers as today.
6. **Two queries.** `GeneratorInputs(dir)` lists every input of every generator under a folder,
   with its kustomization, entry, field and key: the registration the writer asks before it applies
   the ignore patterns. `ReadersOf(file)` lists who reads a file and how (a resource, a patch, a
   generator entry, a release's values file): it replaces `inputUseCounts` and
   `GeneratedObject.SharedInputs` in the analyzer, which count the same thing on their own (rule 1).
7. **The graph knows no ignore pattern.** It holds every file, ignored or not, and draws the
   `GitTarget` from its kustomizations only (`target` in
   [routing.go](../../internal/depgraph/routing.go)). The rule above is the writer's.
8. **The explorer and the Mermaid pages draw the new kind**
   ([depgraph-explorer](../../cmd/depgraph-explorer/README.md)), so a team sees which file fills
   which ConfigMap. The node table of [Spike 2.0](spike-2-0-dependency-graph.md#what-the-graph-is)
   gains the row.

### On the write path

1. **The view asks the graph for the inputs before it classifies.** `scanSubtree` in
   [tree_view.go](../../internal/git/tree_view.go) takes `GeneratorInputs(base)` and hands it to the
   `IgnoreMatcher`, which never matches an input, as it never matches an operator file today
   (`MatchingPattern`, `Describe`). Every caller then agrees from one place: the walk
   (`ClassifyEntryIn`), the store's builds (`treeView.builds`), the shadowing check and the
   second-copy check. The exemption follows the file's effective role, not the raw input set: a
   file a kustomization also lists under `resources:` stays a resource, so a pattern over it still
   refuses the build. The graph keeps every read relationship; the writer subtracts the resources.
   An input under an ignored directory is read by path, since the walk does not descend the
   directory. The matcher is relative to `spec.path` and the render scope to its anchor
   ([render_scope.go](../../internal/git/render_scope.go)): one test per coordinate.
2. **The onboarding scan agrees.** The CLI walks a checkout without a graph
   ([analyzer.go](../../internal/manifestanalyzer/analyzer.go)), so `AttachGeneratorInputs` keeps
   its own parse there, and a test holds the two to the same set over the corpus.
3. **The scan report names each input and its reader:** the file, the kustomization and the entry.
4. **Docs follow:** the role row and the ordering paragraph of
   [the folder rule](../spec/gittarget-folder-rule.md#the-roles), step 9 in
   [the graph on the write path](../spec/dependency-graph-on-the-write-path.md#what-each-step-decides),
   R12 in [adopting a repository](adopting-a-repository-use-cases.md#r12-a-team-manages-what-the-defaults-ignore)
   and its row in the refusal table, the `ignoredFiles` row of
   [configuration.md](../configuration.md), and the defaults paragraph of
   [UPGRADING.md](../UPGRADING.md), which still tells a team to add the entry.

### Tests, each named by its use case

The graph, held by its own tests ([the tests that decide a change](../spec/dependency-graph-on-the-write-path.md#tests-that-decide-a-change)):

- **Described scenarios**, in `testdata/scenarios/kustomize-generators/`, each checked against the
  output model, which runs kustomize itself:
  - an edit of a `files:` input of an entry with the hash off changes its ConfigMap, and the
    Deployment of the same build is `unreached`: no re-check, the precision this buys
  - the same entry with the hash on changes the ConfigMap and the Deployment that names it
  - an `envs:` input of a base, built by two overlays a Flux Kustomization each applies: both
    overlays' ConfigMaps change, and both appliers are affected
  - an overlay whose `replacements` copy a generated value into a Deployment: the Deployment changes
  - one file read by two entries: both ConfigMaps change
  - an entry gains an input, then the new input is edited: the first commit reaches the build, the
    second the ConfigMap alone
  - an input is deleted: the build breaks, and the commit says so
  - an input named `docs/guide.md`: the graph draws it like any other file
  - entries `site` and `prod-site` under `namePrefix: prod-`: an edit of `site`'s input changes
    `prod-site`, never `prod-prod-site`; the rendered names do not prove the entries, so both keep
    the build edge
  - an input edit that makes `envs:` repeat a key of `literals:`, then its repair: the first commit
    breaks the build and reaches its gap, with the sibling Deployment among the changed outputs;
    the second reaches the gap of the graph before and renders every object again
  - the existing `overlay-generator-merges-into-the-base` and `env-file-renames-the-configmap` keep
    passing unchanged: merge and hash keep the build edge
- **Generated structures:** `treeGen` gains `files:` and `envs:` inputs, the hash on or off at
  random, and commits that edit them, so equality and coverage run over every combination.
- **Faults**, each caught by a test: an input that reaches nothing; a hashed entry drawn as precise;
  a generator node that misses a root which renders it; an object matched by its rendered name
  alone; a failed build that keeps the precise edges.
- **Queries:** `GeneratorInputs` names every input with its key and entry, and agrees with
  `AttachGeneratorInputs` over the layout corpus; `ReadersOf` names an input two entries read, and
  one a release also names as a values file.
- **Equality:** after every scenario commit, `Apply` equals `New`, with the generator nodes.

The writer ([generator_write_test.go](../../internal/git/generator_write_test.go),
[tree_view_test.go](../../internal/git/tree_view_test.go)):

- a generator that reads `docs/guide.md`, with no entry: the folder is accepted, and a live edit of
  the `guide.md` key rewrites `docs/guide.md`, with nothing else in the commit. It replaces
  `TestNewWriteBatch_ABuildThatReadsMarkdownNamesTheDefaultPattern`
- an `envs:` file under a directory `spec.ignoredFiles` names: accepted, and a live edit of its key
  edits its line; a script beside it stays ignored
- an entry naming the input exactly (`docs/guide.md`) changes nothing: accepted, written through
- a new key on a files-only entry is refused, naming the entry; a new key on an entry with one env
  file lands in that file
- a Markdown file nothing reads, beside the input, stays ignored; with `!*.md`, it refuses the folder
  as today
- a `resources:` file a pattern matches still refuses the build, naming the pattern
- one file listed under both `files:` and `resources:`, which a pattern matches: it stays a
  resource, and the build is refused, naming the pattern
- an input inside a chart, outside `spec.path`, or read by two render roots: read, and a live edit
  that would change it is refused, naming the file and why
- a YAML input that holds a Kubernetes object is not read as a second copy
- a hashed entry reading `docs/guide.md`: refused for the hash only, with its fix

End to end ([config_map_generator_e2e_test.go](../../test/e2e/config_map_generator_e2e_test.go)): a
folder with `docs/guide.md` and `config/site.env` read by a generator, `config/` ignored for its
scripts, and no other entry; a live edit of each key lands in its file, under its author.

### Not in this pull request

- **Other files a build reads.** A patch, a component or a `replacements` source a pattern matches
  still refuses the build. The same rule may fit them; it waits for a repository that needs it.
- **A hashed generator as a read-only input.** Its inputs could be accepted without write-through,
  but a watched ConfigMap with a hashed name would then be written as a plain manifest beside the
  generator: a second copy by another route. It needs its own decision.
- **The token fence for a generated object.** The fence asks `AppliedOf` for a document, and a
  generated object has none. The generator node is what makes the question askable; asking it
  stays in the [backlog](#precision).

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
- **A generated ConfigMap's input** keeps the old token fence: the fence asks `AppliedOf` for a
  document. Once the generator node is drawn, `AppliedOf` can take a generated object.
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
