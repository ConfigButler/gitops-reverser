# The dependency graph: next pull request, and backlog

Status, 2026-12-08. The dependency graph ([internal/depgraph](../../internal/depgraph/graph.go))
decides, on the write path, what a change reaches. Steps 0 to 9 are built
(#523, #529, #530, #532, #533). Step 9 makes a file a `configMapGenerator` reads a
[generator input](../spec/gittarget-folder-rule.md#generator-inputs), read whatever the ignore
patterns say.
What each step decides, the rules that hold and the tests that decide a change are in
[the dependency graph on the write path](../spec/dependency-graph-on-the-write-path.md). What a
`GitTarget`'s folder may hold is in [the folder rule](../spec/gittarget-folder-rule.md). The
situations both serve are in [adopting a repository](adopting-a-repository-use-cases.md).

The order of what follows: safe adoption, then refusals a team can fix from their message, then
evidence from real repositories, and Helm last. Fully
reversing Helm, writing a live change back through a chart or its values, is not expected soon.

## Before merging generator inputs: preserve the scanner's filesystem boundary

The review of #533 reproduced an ignored generator input following a symlink outside the
repository. With `files: [guide.md]` and `guide.md` linked to an external file, the default Markdown
ignore skips the link during the walk, but `AttachGeneratorInputs` reads it afterward through
`fs.ReadFile`. The structure-only acceptance gate then reports the folder accepted. The runtime
tree reader does not follow that link, so the onboarding advice also disagrees with the writer.

Fix the filesystem input reader before extending adoption: reject symlinks in the input path and
its ancestors, and reject non-regular inputs before opening them. Keep ordinary inputs under
ignored directories readable. Add positive and negative regression cases for a regular ignored
input, a linked input, and an input beneath a linked directory, and compare scanner and runtime
refusals.

## Recommended next pull request: prove adoption on repository examples

Run the onboarding scan and the write path over the
[Argo CD](../../test/fixtures/layout-corpus/specific-examples/homelab-argocd/README.md) and
[Flux](../../test/fixtures/layout-corpus/specific-examples/homelab-flux/README.md) examples. They
already have layout tests; the next check connects the scan's advice to what a team can adopt and
edit. These are worked fixtures, so follow them with pinned repository snapshots before drawing
conclusions about adoption outside the corpus.

The pull request is complete when it records:

- Each proposed target's accepted or refused status, its generator inputs, and the action a team
  can take for each refusal. Compare the onboarding result with the runtime folder gate.
- One capture, one generator-input edit, and one shared-input refusal, with the exact files changed
  or preserved. Add a fixture for each mismatch found.
- Which incoming edits close a window through `reaches`, `reach_unknown`, `plan_fallback`, or
  `foreign_commit`, distinguishing a necessary close from a model gap.

Use those results to choose the next behavior change. Source ignores are the first candidate when
Flux's generated build encounters `.sops.yaml`; model the artifact in the output model before
changing the graph. Narrower generator routing needs a scenario whose answer changes. Helm values
editing still needs source bindings and an explicit authoring decision.

## Backlog

Groups in the order above. In no fixed order within a group.

### Adoption

- **Other files a build reads.** A patch, a component or a `replacements` source a pattern matches
  still refuses the build, where a generator input does not. The same rule may fit them; it waits
  for a repository that needs it.
- **A hashed generator as a read-only input.** Its inputs could be accepted without write-through,
  but a watched ConfigMap with a hashed name would then be written as a plain manifest beside the
  generator: a second copy by another route. It needs its own decision.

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
- **Route a generator input to its generator alone.** Today an input edit reaches its whole build,
  and `Settle` stops at the objects that render unchanged. Routing it to the generator node only
  would leave the build's other objects unvisited, not merely unchanged, which matters only where
  the build node leads elsewhere: the deployer that applies the folder (a `controls-discovery`
  edge `Settle` forces) and its gaps, or an overlay that includes the build. It needs a scenario
  whose answer it changes before it is built, and three rules with it: with the hash on, or
  `behavior` merge or replace, or an object no entry is proven for, the input keeps the build
  edge; a build on the way with a cross-object feature (`chainOf`) gets `may-influence` from the
  generator; and a build that fails draws every generator input it recorded reading as a read of
  the build, since an input edit can break a build whose declaration is valid (a key `envs:` and
  `literals:` both supply) and the failure's gap is at the build.
- **More transformers as nodes.** An `images:` entry is a `transformer` node: its kustomization
  holds it, its `configurations:` files are read by it, and it supplies the values it sets. A
  `replicas:` entry still supplies from its build, and `namespace:`, labels, patches and
  a name prefix stay `may-influence` edges from the build; a Flux `spec.images` is part of its
  deployer's transform. Each can be drawn the same way once a scenario needs to tell its entry
  apart.
- **A generated ConfigMap's input** keeps the old token fence: the fence asks `AppliedOf` for a
  document. The generator node is drawn now, so `AppliedOf` can take a generated object.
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
  `configMapGenerator`, maps a folder's files to a ConfigMap's keys. The kustomize route is built:
  [generator inputs](../spec/gittarget-folder-rule.md#generator-inputs).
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
