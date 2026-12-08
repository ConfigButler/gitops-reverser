# Spike 2.0: a dependency graph for influence and editing

Status: finished spike, 2026-12-05. The graph is the package
[internal/depgraph](../../internal/depgraph/graph.go). The write path asks it since #529. Three
documents sit beside this one:

- [On the write path](../spec/dependency-graph-on-the-write-path.md): what the graph decides in
  production, step by step. The [plan and backlog](dependency-graph-plan-and-backlog.md) holds what
  is next.
- [Knowledge](spike/dependency-graph-knowledge.md): corrected assumptions, verified facts and
  pitfalls. Read it before changing a rule.
- [Performance](spike/dependency-graph-performance.md): what an update costs, and what a flat update
  needs.

[Edit destinations](spike/dependency-graph-edit-destinations.md) is a proposal that builds on the
graph.

## Conclusion

**The graph answers "what can this change reach?" for one repository tree, and says so when it
cannot know.** It covers kustomize builds and the Flux and Argo CD deployers of the tree. No test
found it missing an output that changed. The tests are written apart from the graph: an
[output model](#the-output-model) that runs Flux's own generator and substitution code and follows
Argo CD's repo server, hand-written scenarios, generated structures, deliberate faults and generated
changes over the layout corpus ([evidence](#evidence)).

What the spike does not settle:

- **An update costs what its change reaches, and some changes reach a lot.** At 1,808 files, a
  value edit takes 4 ms whatever the size of the repository. An edit to the file that declares
  every deployer of a cluster renders that cluster's root again, which is as large as the cluster:
  69 ms ([performance](spike/dependency-graph-performance.md#the-answer)).
- **Half the corpus changes fall back.** They reach a gap (a chart, a plugin, a cluster input) and
  take today's conservative answer. Each gap that gets a model adds precision, never safety.
- **The Argo CD subset has not been checked against a running repo server.** The model follows its
  source code and its libraries.
- **A reference two declarations answer differently is a gap.** A reference resolves to the one
  candidate in the tree, or to the one in the deployer's own deployment context; the claims
  (`FluxClaim`, `ArgoCDClaim`) bind deployers to what a cluster runs
  ([step 4](../spec/dependency-graph-on-the-write-path.md#what-each-step-decides)).

## The question

A commit window, an incoming commit or an edit needs one answer: what can this change reach? Today
six parts of the operator answer pieces of it, each with its own approximation: path prefixes, read
sets, a fan-in count, a token heuristic, a render of every root, or "everything". The
[planned-output spike](commit-window-use-cases.md#first-results-2026-12-03) answered it exactly by
planning two windows in both orders and comparing what they deploy. That is too expensive to do for
every pair.

A dependency graph answers it from the tree. Its nodes are files, documents, builds, deployers and
what they deploy, and an edge runs from each thing to what a change in it can affect. A traversal
from the changed nodes names everything a change can reach. Where the graph lacks evidence it
records a gap, and a change that reaches a gap falls back to today's conservative answer. The same
graph says which source supplies a deployed value and who else consumes that source, which an edit
route needs.

## What the graph is

| Node | What it stands for |
| --- | --- |
| `file:<path>` | A file. `file:<dir>/` is the set of files in a directory (a file appearing or going away), and `file:<dir>/**` everything under it, content included |
| `doc:<file>#<kind>/<ns>/<name>` | One document of a file |
| `build:<dir>` | A kustomization: what kustomize builds or includes. A build a controller rewrites first is a node of its own, such as `build:app with components ../c` |
| `generator:<dir>\|<kind>\|<ns>\|<name>` | One `configMapGenerator` or `secretGenerator` entry: the files it reads fill it, and it produces the objects the render proves it made |
| `transformer:<dir>\|<builtin>\|<name>` | One builtin transformer a kustomization configures, as kustomize runs it: each `images:` entry is an `ImageTagTransformer`. Its `configurations:` files are read by it, it supplies the image values it sets, and it may rename an object when those files give it `metadata/name` |
| `chart:<dir>` | A local Helm chart |
| `rendered:<build>\|<kind>\|<ns>\|<name>` | An object a build produces |
| `deployer:<chain>` | A Flux or Argo CD object as the cluster runs it |
| `applied:<chain>\|<kind>\|<ns>\|<name>` | An object as a deployer applies it: after its own transforms, where it lands |
| `expanded:`, `cluster:`, `external:`, `target:` | Output no file holds (a chart release), state outside the tree, a `GitTarget` |

Edges carry a kind (`reads`, `produces`, `supplies`, `may-influence`, `applies`,
`controls-discovery`, `contains`) and the field they were drawn from.

The API a caller uses:

| Call | What it does |
| --- | --- |
| `New(files, opts)`, `Empty(opts)` | Builds a graph; the graph of the empty tree, to apply a Git tree's entries to |
| `(*Graph).Apply(changes)` | Returns the graph after a commit, given the files the commit changed (`FileChange`: a path and its new content or blob, or its removal). It draws again only the pieces whose inputs changed, and shares the rest. The graph before stays as it was. Equal to `New` over the new tree |
| `(*Graph).WithOptions(opts)` | The same tree under other `GitTarget`s or self URLs |
| `Nodes`, `Edges`, `Gaps`, `Files` | The whole graph, for an export or a test |
| `(*Graph).ChangedNodes(changes)`, `Diff(before, after)` | The nodes a change names; `Diff` turns two file lists into changes |
| `Reach(changed, graphs...)` | Everything the change can reach, walking the graphs before and after it as one |
| `Settle(changed, before, after)` | `Reach`, stopping where a node re-renders unchanged |
| `ReadScope(target)` | The files the builds of a `GitTarget` read, inside its folder or outside it |
| `RenderRootsReading(file)` | The render roots that read a file, across every `GitTarget` (its fan-in) |
| `RootsReached(changed, graphs...)` | The render roots a change reaches, the ones to render again |
| `GapsReached`, `AppliedBy`, `Explain`, `Work` | The gaps a change reaches, what a deployer applies, the chain between two nodes, the work an update did |

The three writer's queries return an `Answer` that carries the gaps making it incomplete, so "none"
and "unknown" are different answers. A failed build makes its target's scope unknown, because
kustomize stops reading at the first error. A failing root leaves unproven the fan-in of every file
its kustomizations name, and of every file when one of them cannot be parsed; a file it does not
name keeps a proven fan-in. A change that reaches a gap renders every root. `AtMostOne` and
`OrElse` are the decisions a caller takes from an answer.

To explore the graph interactively, run the
[explorer](../../cmd/depgraph-explorer/README.md): `task depgraph-explorer -- <repository>` serves
the graph of a repository's recent commits, each with what it changed, what that reaches and where
it settles, and `task depgraph-explorer-scenarios` writes the same page over every described
scenario, with the output model's verdict per commit, and every corpus fixture.

Every graph the tests build is also drawn in Markdown, indexed in
[corpus.md](../../internal/depgraph/testdata/corpus.md) with a
[legend](../../internal/depgraph/testdata/README.md#how-to-read-a-drawing). Start with these:

| Drawing | What it shows |
| --- | --- |
| [kustomize-overlays](../../internal/depgraph/testdata/2-rendered/kustomize-overlays.md) | A base read by two overlays, their transformers and `images:` and `replicas:` supplies, a remote base marked incomplete |
| [flux-cluster-inputs](../../internal/depgraph/testdata/3-expanded/flux-cluster-inputs.md) | A Flux bootstrap chain, and substitution sources outside the tree |
| [flux-monorepo](../../internal/depgraph/testdata/1-desired-state/flux-monorepo.md) | Two clusters' folders in one tree, the largest graph |
| [argocd-applicationset-directories](../../internal/depgraph/testdata/3-expanded/argocd-applicationset-directories.md) | A folder that decides which Applications exist |

## How the graph decides what a change reaches

Each rule has a scenario that fails without it and a fault the tests catch
([faults.md](../../internal/depgraph/testdata/faults.md)).

1. **Provenance.** A document reaches the objects kustomize names it the origin of. Several
   candidates in one file are settled by rendering again with each one dyed; what the dye cannot
   settle links every candidate. ([routing.go](../../internal/depgraph/routing.go))
2. **A file read for its content.** A file a build reads as anything but a resource (a patch, a
   replacement source, a generator input, a `configurations` file) reaches the whole build, and so
   does each document in it. What a build reads is what kustomize recorded reading, with a
   hand-written list of fields kept beside it as a check. ([sources.go](../../internal/depgraph/sources.go))
3. **Pass-through, or the whole build.** A resource keeps only its provenance while every build on
   its way changes each object from that object alone. A field not known to be per-object
   (`replacements`, plugins, a component carrying one, at any depth) makes the build cross-object,
   and the resource then reaches that whole build. ([routing.go](../../internal/depgraph/routing.go))
4. **Structure.** A file appearing or going away names every directory above it; a change to a
   file's set of document identities names the file. Directories are read by `GitTarget`s, Flux
   paths without a kustomization, Argo CD directory sources and generators.
5. **Both revisions.** `Reach` walks the graph before the change and the graph after it as one, so
   a dependency only the later tree holds is followed. ([graph.go](../../internal/depgraph/graph.go))
6. **Deployers as the cluster runs them.** A deployer is an instance from an entry: a render target
   as built, or a deployer document no build reads, applied by hand. A deployer another deployer
   applies runs in the form its parent applies, never from its document. Its transforms start at
   its declaration and end at the applied nodes. ([deployers.go](../../internal/depgraph/deployers.go))
7. **Existence is not content.** Controls-discovery edges carry what decides existence: whether a
   deployer is an entry, whether a build is a render target, whether a generated kustomization or
   an Argo CD manifest generation succeeds at all, which tree a deployer applies from (its source),
   and whether a render target's other deployers run under its bootstrap. `Settle` never stops at
   a node such an edge reached, nor at anything a deployer applies once whether that deployer
   exists is in question.
8. **A substitution's inputs are what Flux's evaluator reads.** The variables an object depends on
   are the ones Flux's own envsubst looks up when it runs, expressions such as `${a/b/c}` and
   `${a:1}` included. Whether the substitution runs at all is an input too.
9. **A build a controller rewrites is built as rewritten.** Flux `spec.components` and Argo CD
   `source.kustomize.components` are appended to the kustomization, built as a node of their own,
   and every file that build records reading reaches it.
10. **An unknown renderer depends on everything it could read.** A chart, a `ResourceSet`, an Argo
    CD plugin or a Jsonnet file carries a gap, and every input it could read reaches that gap:
    a chart its directory and its `file://` dependencies, a plugin or Jsonnet the whole repository
    (`file:./**`). A gap no change can reach is no boundary.
11. **A file that decides more than its documents reaches what it decides.** A document that does
    not parse is no node, so a file gaining one changes no document the graph holds. A member file
    of Flux's generated kustomization reaches the set; a file of an Argo CD directory source that
    fails, is skipped, or holds what the graph does not read as documents reaches the
    Application's manifest generation, and so do the files whose presence decides the source's
    type. `ChangedNodes` names the file whenever either revision holds an unparsed document.

`Settle` is `Reach` with an early cutoff: it stops at a node both revisions hold with the same
fingerprint, unless the change named it or a controls-discovery edge reached it. A rendered
object's fingerprint is the object. An applied object's is made from the inputs of its transform:
what the deployer applied, the transform's parameters, the variables the object uses and whether
the substitution runs. Equal inputs give an equal output, so the graph needs no model of what a
deployer does with them.

## Flux and Argo CD: what is modeled, and what is assumed

### Flux

The graph reads Flux objects with unstructured lookups and uses one Flux package,
`fluxcd/pkg/envsubst`, for substitution. The output model also uses `fluxcd/pkg/kustomize` v1.46,
Flux's generator and `SubstituteVariables`. Neither package is linked into the operator's commands.
Adding them moved two modules the operator does link: the shared `k8s.io` modules from 0.37.2 to
0.37.3, and `golang.org/x/time` from 0.15.0 to 0.16.0.

| Behavior | In the graph |
| --- | --- |
| `spec.path` with a kustomization; a path without one (Flux generates one from its `.yaml` and `.yml` files, and one file it cannot decode fails them all) | Modeled; the generated set is a node of its own |
| `targetNamespace`, `postBuild` substitution, `substituteFrom` in order with inline values over them, the `substitute: disabled` opt-out | Modeled |
| Substitution runs only when the loaded variables are not empty, or with `substituteStrategy: Always`; an invalid variable name fails every object | Modeled; an invalid name is a gap |
| `spec.components`, with `ignoreMissingComponents` | Modeled (rule 9) for a path with a kustomization; over a generated one, a gap depending on the whole repository |
| `patches`, `images`, `namePrefix`, `nameSuffix`, `commonMetadata` | Inputs of the applied objects' fingerprints; a rename, or a parent's patch that may rewrite a child deployer, is a gap |
| Decryption, `kubeConfig`, a source outside the tree, a `GitRepository` with `ignore` or `include` | Edges to what they read; an unbound or filtered source is a gap |
| `HelmRelease`, `ResourceSet` | Opaque output with a gap |

Assumed: kustomize-controller's default options. `StrictPostBuildSubstitutions` is off, so a
variable no source sets becomes empty (`fluxStrictSubstitution` in
[deployers.go](../../internal/depgraph/deployers.go), which the output model passes to Flux's code).

### Argo CD

The graph models a small subset and keeps everything else conservative. It does not import Argo
CD: its kustomize helper wraps an external binary whose version an Application can choose and
whose build options come from global configuration, so the import alone would not reproduce a
deployed repo server.

| Behavior | In the graph |
| --- | --- |
| Source type: the source normalized (zero options dropped), an explicit type over detection, more than one explicit type refused; detection from the folder's top level (a kustomization file, else a name ending in `Chart.yaml`, else a directory) | Modeled; a refused source, and a kustomization named `Kustomization`, are gaps |
| A kustomize build of this repository; a plain directory with `recurse`, `include` and `exclude` (Argo CD's glob over the path relative to the source, `*` crossing `/`), reading `*.yaml`, `*.yml` and `*.json`, leaving out a file with the skip-rendering marker | Modeled |
| Manifest generation as one: a JSON file that is not one object with a kind, a YAML file with a document that does not decode after an object or with a manifest header, fails every source; another YAML file that does not decode is skipped | Modeled; a List, a kustomization file applied as a manifest, and a JSON value that is not an object are gaps |
| The destination namespace, filled into objects without one | Modeled |
| An `ApplicationSet` whose generators are all git directories of this repository | Modeled: a folder decides which Applications exist |
| `source.kustomize.components` | Modeled (rule 9); the other `kustomize` options are a gap |
| A chart, `helm` options and value files | Opaque with a gap; the chart directory and value files reach it |
| A config management plugin, `directory.jsonnet`, a `.jsonnet` file in a directory | A gap the whole repository reaches |
| `.argocd-source` override files, other generators, sources outside this repository | A gap |

The output model's Argo CD half follows the repo server's source at the pinned checkout
(`external-sources/argo-cd`: `NormalizeSource`, `GetAppSourceType` and discovery,
`getPotentiallyValidManifests`, `getObjsFromYAMLOrJSON`, `GenerateManifests`'s List expansion).
It uses Argo CD's own libraries in the two places a reimplementation is likely to drift:
`gobwas/glob` for include and exclude, and the Kubernetes YAML-or-JSON decoder. The graph reads the
same behavior its own way, and a test holds its glob to `gobwas/glob`.

### Shared assumptions

The graph and the model share two rules that define what an output is: what counts as applied by
hand (an entry), and how a chain of deployers is named. A deployer that fails, or applies from
another tree, still claims what it held before: what it applied stays in the cluster, child
deployers included, so nothing beneath it is applied by hand. "Applied by hand" stands in for the
bootstrap of an installation; a simulation of one installation needs its actual bootstrap and its
claims (`FluxClaim`, `ArgoCDClaim`) instead.

References are resolved differently on purpose. The graph takes the one candidate among the
documents and the objects render targets produce, or the one its entry holds itself (a render
target's own render, the file applied by hand); candidates of equal content are one answer, and
any other choice is a gap with every candidate an input. The model takes the candidate its entry's
own build holds, then the first it finds. The graph does not look among what a deployer renders
for itself, so a reference does not depend on the order deployers run in. Where the two disagree
a test fails.

## Evidence

The current counts live here and nowhere else. A miss is counted unless a gap the change reaches is
about the missed output: the gap's node reaches it, it reaches the gap's node, or the gap sits at a
deployer above it in its chain. A gap elsewhere in the repository excuses nothing, because a caller
falls back for one `GitTarget` or one window, not for the repository.

| Check | Size | Result |
| --- | --- | --- |
| [Described scenarios](#described-scenarios) | 89 | All pass |
| [Generated structures](#generated-structures) | 40 by default, 2,000 on demand | All pass |
| [Faults](#faults) | 50 | Every one caught |
| [Change coverage over the corpus](#change-coverage-over-the-corpus) | 1,941 mutations | No miss by `Reach` or `Settle`; `Apply` equal to `New` after each |
| [Window pairs](#window-selection-and-the-window-model) | 36 pairs, 855 drawn pairs, 685 incoming commits | No unsafe skip |

### The output model

[simulation_test.go](../../internal/depgraph/simulation_test.go) computes what a tree deploys
without the graph:

- kustomize builds through the analyzer's renderer;
- a Flux `Kustomization` built as kustomize-controller builds it: Flux's generator writes the
  kustomization, and Flux's `SubstituteVariables` runs over each object against a client holding
  the sources the tree supplies, and a stand-in for each one it does not;
- an Argo CD `Application` with its source type chosen as the repo server chooses it, rendered
  from a build or a directory decoded as the repo server decodes it, failing as one; an
  `ApplicationSet` stamped per directory;
- every deployer in the form the cluster holds it.

Its outputs are `rendered:` objects of render targets, `deployed:` objects of each deployer chain,
an `!error` for a failed build or deployer, and `unobserved:` for a deployer whose output it does
not compute. An unobserved output's value is the deployer and every input its renderer could read
(the whole repository for a plugin or Jsonnet). When that changes, only a gap covers it: a change
the model cannot see never counts as one that changed nothing.

The model finds files and variables its own way (the repo server's file pattern, Flux's evaluator)
and shares no helper with the graph for them. Its own tests are in
[oracle_test.go](../../internal/depgraph/oracle_test.go).

### Described scenarios

[testdata/scenarios/](../../internal/depgraph/testdata/scenarios/README.md) holds trees, each with
one or more commits and an expectation written by hand: what must change, what must not, what must
stay unreached, and whether the commit falls back. The model must agree with the reader, `Reach`
and `Settle` must miss nothing, and `Apply` must equal `New` after every commit. Folders name what a
repository does: kustomize overlays, generators and replacements; what a Flux `Kustomization`
applies, its substitution and a cluster's bootstrap; an Argo CD directory source, how Argo CD picks
a source type, and app-of-apps; inputs outside the model; and sequences of commits. To add a hard
case, write a `.txtar` file in the folder of its use case.

### Generated structures

[generator_test.go](../../internal/depgraph/generator_test.go) composes trees at random: bases,
nested components, chains and diamonds of overlays, patches, replacements, generators and
`configurations` files, Flux roots applying children, inline and `substituteFrom` variables, Flux
expressions, components on deployers, JSON manifests, and Applications rendering through a plugin.
Each tree gets three random commits, half of them to a deployer or a substitution source; commits
also break a manifest and repair it. A failure is shrunk to the fewest files that still fail, and
with `DEPGRAPH_SAVE_FAILURES` set it is written as a scenario, ready to be named and filed by use
case.

### Faults

[faults_test.go](../../internal/depgraph/faults_test.go) breaks one rule at a time and requires a
test to fail: what a build reads, what a Flux `Kustomization` or an Argo CD `Application` applies,
where the graph stops, which pieces `Apply` takes over from the graph before (an input a piece
read without recording it, a node or edge two pieces share), and what the writer's queries
promise. [faults.md](../../internal/depgraph/testdata/faults.md) names the check that catches
each. `DEPGRAPH_GEN_FAULTS=1` checks that the generator alone, with no scenario, catches the five
for substitution, components, Argo CD's JSON manifests and plugins.

### Change coverage over the corpus

[corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go) changes every fixture of
the layout corpus in every way the mutation generator knows, one change at a time
([summary](../../internal/depgraph/testdata/corpus-coverage.md)):

| | `Reach` | `Settle` |
| --- | --- | --- |
| Mutations | 1,941 | 1,941 |
| Changed an output | 1,311 | 1,311 |
| Exact: re-checks only outputs that changed | 317 | 519 |
| Widened: re-checks some unchanged outputs too | 240 | 65 |
| Fallback: reaches a gap the tree already had | 1,114 | 990 |
| Breaks: opens a gap itself | 223 | 235 |
| Neither changes nor re-checks anything | 47 | 132 |
| Changed an unobserved output | 511 | 511 |
| Missed | 0 | 0 |
| Unchanged outputs re-checked | 3,429 of 7,891 | 783 of 5,245 |

These are counts of what gets selected, not measured render savings. Most of `Settle`'s widening
comes from rule 7: a deployer whose existence is in question settles nothing beneath it.

### Window selection and the window model

[window_pair_test.go](../../internal/git/window_pair_test.go) is the reference: it plans two windows
in both orders and calls them independent when each commits the same change and both orders deploy
what the queue order deploys. It also replans a window over an incoming commit.

[window_pair_graph_test.go](../../internal/git/window_pair_graph_test.go) decides from the graph
which of 36 pairs, and which incoming commits, need that replan. A window touches what its plan
changes and the objects its events name; the replan is needed when either window reaches what the
other touches. The graph skips 26 of the 36 and never a pair the reference calls dependent. Five
of the ten it checks the reference does not need: two appends to one `resources:` list, and a new
plain file in a `GitTarget`'s folder.

[window_pair_model_test.go](../../internal/git/window_pair_model_test.go) draws three or four
windows of one or two writes over five `GitTarget`s, in random arrival order, and checks pairs, sets
of three or more the graph skips whole (every close order must deploy what the arrival order
deploys), and incoming commits. With `DEPGRAPH_MODEL_SCENARIOS=200`:

| | Checked | Graph skips | Graph checks, reference dependent | Graph checks, reference independent |
| --- | --- | --- | --- | --- |
| Pairs | 855 | 533 | 113 | 209 |
| Incoming commit and window | 685 | 435 | | |
| Sets of three or more skipped whole | 146, all composed | | | |

The model does not yet change a `GitTarget`'s own configuration, or hold windows on more than one
branch.

### Performance

[The performance document](spike/dependency-graph-performance.md) has the measurements. Walking is
free (`Reach` and `Settle` take microseconds). `Apply` draws the graph by pieces: what it parses,
renders, transforms and draws is the same at 10 and 100 apps
(`TestApply_WorkDoesNotGrowWithTheRepository`), and a value edit takes 4 ms at 10, 50 and 200
apps.

## Next

1. **Step 1 of the production plan:** the branch worker holds the graph, and the writer reads the
   tree through it ([the plan](../spec/dependency-graph-on-the-write-path.md#what-each-step-decides)).
2. **Argo CD evidence.** Run the subset against a pinned repo server (directory parsing, filtering,
   source selection, transformed child Applications) and widen it only where the comparison agrees.
   Only the plan's applier steps (4 and 5) rely on it.
3. **Turn gaps into models where the corpus needs them.** A parent's Flux `patches`, `images` and
   name prefixes (the graph could build Flux's generated kustomization whole, as it does for
   components), Argo CD `kustomize` options and `.argocd-source` overrides, and other
   `ApplicationSet` generators.
4. **Deployment context and bindings.** Resolve references within the entry a deployer runs under,
   and bind deployers through `FluxClaim` and `ArgoCDClaim` instead of URLs the caller names.
5. **Narrower rules** for the five unnecessary checks among the 36 window pairs, each keeping every
   scenario passing and every fault caught.
6. **Edit destinations.** Field ownership, a destinations planner and graph queries for a GUI
   ([edit destinations](spike/dependency-graph-edit-destinations.md)). One decision is open there:
   whether the fan-in refusal also governs an explicitly requested shared edit.

A new rule comes with a scenario that fails without it and a fault the tests catch. A new deployer
feature goes into the output model first, so the graph is measured against it.

## Working on the graph

**Code.**

| File | What it holds |
| --- | --- |
| [graph.go](../../internal/depgraph/graph.go) | Node and edge kinds, `Graph`, `Options`, `New`, `FileChange`, `Diff`, `Apply`, `Work`, `Reach`, `Settle`, and the traversals |
| [queries.go](../../internal/depgraph/queries.go) | The writer's queries and `Answer` |
| [sources.go](../../internal/depgraph/sources.go) | Files, documents, builds, `ChangedNodes`, renders, recorded reads, builds with appended components |
| [routing.go](../../internal/depgraph/routing.go) | Provenance against dependency: per-object fields, cross-object builds, traced origins, `GitTarget`s |
| [deployers.go](../../internal/depgraph/deployers.go) | Charts, and Flux and Argo CD deployers run as the cluster runs them |
| [helpers.go](../../internal/depgraph/helpers.go) | Substitution through Flux's evaluator, and the fault switches |
| [render_evidence.go](../../internal/manifestanalyzer/render_evidence.go), [render_reads.go](../../internal/manifestanalyzer/render_reads.go) | The analyzer's seam (`TreeRenderer`): provenance per rendered object, and what kustomize read |
| [simulation_test.go](../../internal/depgraph/simulation_test.go), [oracle_test.go](../../internal/depgraph/oracle_test.go) | The output model and its tests |
| [scenario_test.go](../../internal/depgraph/scenario_test.go), [generator_test.go](../../internal/depgraph/generator_test.go), [mutations_test.go](../../internal/depgraph/mutations_test.go) | Described scenarios, generated structures, and the mutations both use |
| [corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go), [faults_test.go](../../internal/depgraph/faults_test.go), [reads_test.go](../../internal/depgraph/reads_test.go) | Corpus coverage, deliberate faults, and the listed inputs against recorded reads |
| [queries_test.go](../../internal/depgraph/queries_test.go), [apply_test.go](../../internal/depgraph/apply_test.go) | The queries and the callers' fallbacks; `Apply`, and the work an update does |
| [graph_test.go](../../internal/depgraph/graph_test.go), [routing_test.go](../../internal/depgraph/routing_test.go), [reach_test.go](../../internal/depgraph/reach_test.go) | Corpus drawings and unit tests of each rule |
| [report_test.go](../../internal/depgraph/report_test.go), [mermaid_test.go](../../internal/depgraph/mermaid_test.go) | The text export, and the drawing with `View` to mark a traversal |
| [explorer/](../../internal/depgraph/explorer/), [explorer_page_test.go](../../internal/depgraph/explorer_page_test.go) | The graph explorer: one interactive page that steps through commits. [`cmd/depgraph-explorer`](../../cmd/depgraph-explorer/README.md) serves it for a repository's history; `DEPGRAPH_EXPLORER=<file.html> go test ./internal/depgraph -run TestExplorer` writes it for every scenario, with the output model's verdict, and every corpus fixture |
| [measure_test.go](../../internal/depgraph/measure_test.go) | The synthetic repository and benchmarks |
| [window_pair_test.go](../../internal/git/window_pair_test.go), [window_pair_graph_test.go](../../internal/git/window_pair_graph_test.go), [window_pair_model_test.go](../../internal/git/window_pair_model_test.go) | Window pairs by planning, by the graph, and the randomized window model |

**Commands.**

```bash
go test ./internal/depgraph                     # about 40 s
go test ./internal/depgraph -update             # rewrite drawings and reports; read the diff
DEPGRAPH_GEN_SCENARIOS=2000 go test ./internal/depgraph -run TestGeneratedStructures   # about 3 min
DEPGRAPH_GEN_FAULTS=1 go test ./internal/depgraph -run TestGeneratorFindsFaults
DEPGRAPH_MODEL_SCENARIOS=200 go test ./internal/git -run TestWindowPairGraph_SkippedWindows -v
DEPGRAPH_MEASURE=1 go test ./internal/depgraph -run 'TestMeasureGraph|TestApply_Work' -v
```

**Invariants to keep.**

- The graph never skips a pair or an incoming commit the reference calls dependent.
- Every output a scenario, a generated sequence or a corpus mutation changes is covered by `Reach`
  and by `Settle`, or by a reached gap that is about it, and `Apply` equals `New`.
- A query that cannot be sure says so: an incomplete answer is never a smaller set.
- A gap is anchored where evidence runs out, and every input the unknown part could read reaches
  it.
- `Settle` stops only at a node both revisions hold with an equal fingerprint, never at a changed
  node or one a controls-discovery edge reached, and a fingerprint covers everything downstream
  reads from the node.
- A provenance edge narrows a dependency only with proof that nothing else in the build reads the
  source; an ambiguous match links every candidate.
- The renderer decides transformation behavior, and Flux's code decides substitution: the graph
  reads their results and records what they read, and does not reimplement them.
