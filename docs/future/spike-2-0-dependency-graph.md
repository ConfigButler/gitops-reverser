# Spike 2.0: a dependency graph for influence and editing

Status: finished spike. The graph is the package [internal/depgraph](../../internal/depgraph/graph.go),
which nothing on the production path calls yet. It follows the
[planned-output spike](commit-window-use-cases.md#first-results-2026-12-03). How the operator is to
use it is in [the dependency graph in production](dependency-graph-in-production.md). What was
learned on the way, including the assumptions outside reviews corrected, is in
[the knowledge file](spike/dependency-graph-knowledge.md). Read that before changing a rule.

**Where it stands (2026-12-05).** The graph says which outputs a commit can change, across
kustomize builds and the Flux and Argo CD deployers of one tree, and says so when it cannot know.
It is held to an [output model](#the-output-model) that runs Flux's own generator and substitution
code and follows Argo CD's repo server function by function, and to tests written apart from the
graph:

- 79 [described scenarios](#described-scenarios), each a tree, commits and a hand-written
  expectation, grouped by what the repository does;
- [generated structures](#generated-structures), of which 2,000 random sequences pass;
- 35 [deliberate faults](#faults), one per rule, every one caught;
- 1,937 generated changes over the [layout corpus](#change-coverage-over-the-corpus), none missed by
  `Reach` or by `Settle`, and `Apply` equal to a fresh build after each.

A miss is counted unless a gap the change reaches is about the missed output: a gap elsewhere in
the repository excuses nothing, because a caller falls back for one `GitTarget` or one window, not
for the repository. The package is shaped for a production caller: `Apply` takes the files a
commit changed and returns a new graph, the writer's three queries
([below](#the-writers-queries)) say whether their answer is complete, and the work an update does
is counted and does not grow with the repository. No rule lets the graph skip work in production
yet. The [implementation plan](dependency-graph-in-production.md#implementation-plan) puts it in
charge one decision at a time, each step deleting the code it replaces, with these tests as the
gate.

## The question

A commit window, an incoming commit or an edit needs one answer: what can this change reach? Six
parts of the operator answer pieces of it today, each with its own approximation (path prefixes,
read sets, a fan-in count, a token heuristic, a render of every root, or "everything"). The first
spike answered it exactly by planning two windows in both orders and comparing what they deploy,
which is too expensive to do for every pair.

A dependency graph answers it from the tree: files, documents, builds, deployers and what they
deploy, with an edge from each thing to what a change in it can affect. A traversal from the
changed nodes names everything a change can reach. Where the graph lacks evidence it records a gap,
and a change that reaches a gap falls back to today's conservative answer. The same graph says
which source supplies a deployed value and who else consumes that source, which an edit route
needs.

## What the graph is

| Node | What it stands for |
| --- | --- |
| `file:<path>` | A file. `file:<dir>/` is the set of files in a directory (a file appearing or going away), and `file:<dir>/**` everything under it, content included |
| `doc:<file>#<kind>/<ns>/<name>` | One document of a file |
| `build:<dir>` | A kustomization: what kustomize builds or includes. A build a controller rewrites first is a node of its own, such as `build:app with components ../c` |
| `chart:<dir>` | A local Helm chart |
| `rendered:<build>\|<kind>\|<ns>\|<name>` | An object a build produces |
| `deployer:<chain>` | A Flux or Argo CD object as the cluster runs it |
| `applied:<chain>\|<kind>\|<ns>\|<name>` | An object as a deployer applies it: after its own transforms, where it lands |
| `expanded:`, `cluster:`, `external:`, `target:` | Output no file holds (a chart release), state outside the tree, a `GitTarget` |

Edges carry a kind (`reads`, `produces`, `supplies`, `may-influence`, `applies`,
`controls-discovery`, `contains`) and the field they were drawn from. `ChangedNodes` names what
differs between two revisions. `Reach` walks from those nodes through the graphs of both revisions.
`Settle` does the same and stops where a node re-renders unchanged. `GapsReached`, `AppliedBy` and
`Explain` answer the questions around them.

Every graph the tests build is drawn. Start with these, indexed in
[corpus.md](../../internal/depgraph/testdata/corpus.md) with a
[legend](../../internal/depgraph/testdata/README.md#how-to-read-a-drawing):

| Drawing | What it shows |
| --- | --- |
| [kustomize-overlays](../../internal/depgraph/testdata/2-rendered/kustomize-overlays.md) | A base read by two overlays, their transformers and `images:` and `replicas:` supplies, a remote base marked incomplete |
| [flux-cluster-inputs](../../internal/depgraph/testdata/3-expanded/flux-cluster-inputs.md) | A Flux bootstrap chain, and substitution sources outside the tree |
| [flux-monorepo](../../internal/depgraph/testdata/1-desired-state/flux-monorepo.md) | Two clusters' folders in one tree, the largest graph |
| [argocd-applicationset-directories](../../internal/depgraph/testdata/3-expanded/argocd-applicationset-directories.md) | A folder that decides which Applications exist |

## How the graph decides what a change reaches

The rules, and where each lives. A rule comes with a scenario that fails without it and a fault the
tests catch ([faults.md](../../internal/depgraph/testdata/faults.md)).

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
7. **Existence is not content.** Whether a deployer is an entry, whether a build is a render target,
   whether a generated kustomization or an Argo CD manifest generation succeeds at all, which tree
   a deployer applies from (its source), and whether a render target's other deployers run under
   its bootstrap are decided elsewhere, by controls-discovery edges. `Settle` never stops at a node
   such an edge reached, nor at anything a deployer applies once whether that deployer exists is in
   question.
8. **A substitution's inputs are what Flux's evaluator reads.** The variables an object depends on
   are the ones Flux's own envsubst looks up when it runs, expressions such as `${a/b/c}` and
   `${a:1}` included. Whether the substitution runs at all is an input too (below).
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
Flux's generator and `SubstituteVariables`. Neither package is linked into the operator's
commands; adding them moved the shared `k8s.io` modules from 0.37.2 to 0.37.3.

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
`getPotentiallyValidManifests`, `getObjsFromYAMLOrJSON`, `GenerateManifests`'s List expansion),
and uses the libraries Argo CD itself uses for the two places a reimplementation is likely to
drift: `gobwas/glob` for include and exclude, and the Kubernetes YAML-or-JSON decoder. The graph
reads the same behavior its own way, and a test holds its glob to `gobwas/glob`. What is still
missing is a run against a pinned repo server, for the subset both model: directory parsing,
filtering, source selection and transformed child Applications. Support grows only where such a
comparison justifies it.

### Shared assumptions

Two rules define what an output is, and the graph and the model share them: what counts as applied
by hand (an entry), and how a chain of deployers is named. A deployer that fails, or applies from
another tree, still claims what it held before: what it applied stays in the cluster, child
deployers included, so nothing beneath it is applied by hand. "Applied by hand" stands in for the
bootstrap of an installation; a simulation of one installation needs its actual bootstrap and
its claims (`FluxClaim`, `ArgoCDClaim`) instead. References are resolved differently on purpose:
the graph takes the nearest candidate in the tree, the model the candidate its entry's own build
holds first. Where the two disagree a test fails, which is how a bootstrap reading another
cluster's source was found.

## Evidence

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

The model finds files and variables its own way: the repo server's file pattern, and Flux's
evaluator for the variables a stand-in source sets. It shares no helper with the graph for them.
Its own tests are in [oracle_test.go](../../internal/depgraph/oracle_test.go).

### Described scenarios

[testdata/scenarios/](../../internal/depgraph/testdata/scenarios/README.md) holds 79 trees, each with
one or more commits and an expectation written by hand: what must change, what must not, what must
stay unreached, and whether the commit falls back. The model must agree with the reader, `Reach`
and `Settle` must miss nothing that no gap the commit reaches is about, and `Apply` must equal
`New` after every commit. They are grouped by what a repository does: kustomize overlays,
generators and replacements; what a Flux `Kustomization` applies, its substitution and a cluster's
bootstrap; an Argo CD directory source, how Argo CD picks a source type, and app-of-apps; inputs
outside the model; and sequences of commits. Most failure cases also repair the tree in a later
commit. To add a hard case, write a `.txtar` file in the folder of its use case.

### Generated structures

[generator_test.go](../../internal/depgraph/generator_test.go) composes trees at random: bases,
components that include components, chains and diamonds of overlays, patches, replacements,
generators and `configurations` files, Flux roots with parents applying children, inline and
`substituteFrom` variables (with empty sources and `substituteStrategy: Always`), Flux expressions,
components on Flux and Argo CD deployers, JSON manifests, and Applications rendering through a
plugin. Each tree gets three random commits, half of them to a deployer or a substitution source,
played as a scenario. Commits also break a manifest file and repair it, and give an Application
directory options, which turns detection off. A failure is shrunk to the fewest files that still
fail. Forty sequences run by default; `DEPGRAPH_GEN_SCENARIOS=2000` passes in about three minutes,
and with `DEPGRAPH_SAVE_FAILURES` set a failure is written as a scenario, ready to be named and
moved into the folder of its use case.

### Faults

[faults_test.go](../../internal/depgraph/faults_test.go) breaks one rule at a time and requires a
test to fail: what a build reads, what a Flux `Kustomization` or an Argo CD `Application` applies,
where the graph stops, what `Apply` carries over from the graph before, and what the writer's
queries promise. All 35 are caught; [faults.md](../../internal/depgraph/testdata/faults.md) names
the checks. Five of them (substitution, components, Argo CD's JSON manifests and plugins) are also
caught by the generator alone, with no scenario: `DEPGRAPH_GEN_FAULTS=1` checks that within 300
sequences each.

### Change coverage over the corpus

[corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go) changes every fixture of
the layout corpus in every way the mutation generator knows, one change at a time. The
[summary](../../internal/depgraph/testdata/corpus-coverage.md):

| | `Reach` | `Settle` |
| --- | --- | --- |
| Mutations | 1,937 | 1,937 |
| Changed an output | 1,311 | 1,311 |
| Exact: re-checks only outputs that changed | 323 | 522 |
| Widened: re-checks some unchanged outputs too | 239 | 74 |
| Fallback: reaches a gap the tree already had | 1,104 | 972 |
| Breaks: opens a gap itself | 224 | 237 |
| Neither changes nor re-checks anything | 47 | 132 |
| Changed an unobserved output | 511 | 511 |
| Missed | 0 | 0 |
| Unchanged outputs re-checked | 3,405 of 7,867 | 699 of 5,161 |

A miss is now counted unless a gap the change reaches is about the missed output: the gap's node
reaches it, it reaches the gap's node, or the gap sits at a deployer above it in its chain. A gap
elsewhere in the repository no longer covers it, because the caller's fallback is scoped to one
`GitTarget` or one window, not the repository.

Half the changes fall back. That is the cost of the gaps above, and each gap modeled is precision,
never safety. `Settle` re-checks 699 unchanged outputs of 5,161: a deployer whose existence is in
question settles nothing beneath it. These are counts of what gets selected, not measured render
savings.

### The writer's queries

[queries.go](../../internal/depgraph/queries.go) answers what the writer asks today with walks and
renders of its own:

- `ReadScope(target)`: the files the builds of a `GitTarget` read, inside its folder or outside it;
- `RenderRootsReading(file)`: the render roots that read a file, across every `GitTarget` (its
  fan-in);
- `RootsReached(changed, graphs...)`: the render roots a change reaches, the ones to render again.

Each answer carries the gaps that make it incomplete, and "none" is a different answer from
"unknown". A failed build makes its target's scope unknown, since kustomize stops reading at the
first error; a root failing anywhere leaves every fan-in unproven; a change that reaches a gap
renders every root. `AtMostOne` and `OrElse` are the decisions a caller takes from an answer, and
[queries_test.go](../../internal/depgraph/queries_test.go) checks both directions: the
conservative branch when the graph cannot say, and the narrow one when a gap elsewhere says nothing
about the question.

### Window selection and the window model

[window_pair_test.go](../../internal/git/window_pair_test.go) is the reference: it plans two
windows in both orders and calls them independent when each commits the same change and both orders
deploy what the queue order deploys. It also replans a window over an incoming commit.

[window_pair_graph_test.go](../../internal/git/window_pair_graph_test.go) decides from the graph
which of 36 pairs, and which incoming commits, need that replan. A window touches what its plan
changes and the objects its events name; the replan is needed when either window reaches what the
other touches. The graph never skips a pair the reference calls dependent, and skips 26 of the 36.
The other ten include five the reference does not need: two appends to one `resources:` list, and
a new plain file in a `GitTarget`'s folder.

[window_pair_model_test.go](../../internal/git/window_pair_model_test.go) draws three or four
windows of one or two writes over five `GitTarget`s, in random arrival order, and checks pairs, sets
of three or more the graph skips whole (every close order must deploy what the arrival order
deploys), and incoming commits. With `DEPGRAPH_MODEL_SCENARIOS=200`:

| | Checked | Graph skips | Graph checks, reference dependent | Graph checks, reference independent |
| --- | --- | --- | --- | --- |
| Pairs | 855 | 533 | 113 | 209 |
| Incoming commit and window | 685 | 435 | | |
| Sets of three or more skipped whole | 146, all composed | | | |

No skip was unsafe. The model does not yet change a `GitTarget`'s own configuration, or hold
windows on more than one branch.

### Performance

The measurements, the profile round and the design of a flat update are in
[the performance document](spike/dependency-graph-performance.md). In short, at 200 apps (1,808
files) of a synthetic Flux monorepo:

- a fresh build takes 1.06 s and the graph keeps 25 MB;
- `Reach` and `Settle` take microseconds;
- `Apply` takes 130 ms after one value edit (174 ms on one core), about 0.1 ms per file of the
  repository whatever the change, because it still draws the whole graph again. What it parses,
  renders and transforms is what the change reaches, the same at 10 and at 100 apps
  (`TestApply_WorkDoesNotGrowWithTheRepository`);
- today's render check takes 8.2 s over the whole repository as one `GitTarget`, because it
  parses the folder again for every root, and 4 ms over one app's folder.

[measure_test.go](../../internal/depgraph/measure_test.go) produces them
(`DEPGRAPH_MEASURE=1`).

## Next

1. **Step 0 of the production plan.** [The dependency graph in production](dependency-graph-in-production.md)
   puts the graph on the write path without a shadow phase. Its step 0, finishing the package, is
   partly done here (see [what step 0 still needs](dependency-graph-in-production.md#step-0-finish-the-package)):
   what is left is drawing the graph by pieces, so that an update's time follows its work.
2. **Argo CD evidence.** The subset follows the repo server's source and its libraries. Run it
   against a pinned repo server (directory parsing, filtering, source selection, transformed child
   Applications), and widen it only where the comparison agrees. Only steps 4 and 5 of the plan,
   which deal with appliers, rely on it.
3. **Turn gaps into models where the corpus needs them.** A parent's Flux `patches`, `images` and
   name prefixes (the graph could build Flux's generated kustomization whole, as it does for
   components), Argo CD `kustomize` options and `.argocd-source` overrides, and other
   `ApplicationSet` generators.
4. **Deployment context and bindings.** Resolve references within the entry a deployer runs under,
   and bind deployers through `FluxClaim` and `ArgoCDClaim` instead of URLs the caller names.
5. **Narrower rules** for the five unnecessary checks among the 36 window pairs, each keeping every
   scenario passing and every fault caught.
6. **Edit destinations.** Field ownership, a destinations planner and graph queries for a GUI, so a
   live edit still lands locally by default and can also land at the element that supplies the
   value, for someone a target on that element admits
   ([edit destinations](spike/dependency-graph-edit-destinations.md)). One decision is open there:
   whether the fan-in refusal also governs an explicitly requested shared edit.

A new rule comes with a scenario that fails without it and a fault the tests catch; a new deployer
feature comes into the output model first, so the graph is measured against it.

## Working on the graph

**Merging.** #518 (`planned-output-spike`) and #521 (`dependency-graph-spike`) change no production
behavior: the graph and the planned candidate are called only from tests, and the production
changes are refactors the existing tests cover (`planBatch` and `writeBatch.preconditions` split out
of the flush; `renderParsed` and `DocumentBodies` reused by the analyzer's renderer). #521 adds one
seam to the analyzer, `manifestanalyzer.TreeRenderer`, which the writer does not use.

**Code.**

| File | What it holds |
| --- | --- |
| [graph.go](../../internal/depgraph/graph.go) | Node and edge kinds, `Graph`, `Options`, `New`, `Change`, `Diff`, `Apply`, `Work`, `Reach`, `Settle`, and the traversals |
| [queries.go](../../internal/depgraph/queries.go) | The writer's queries and `Answer` |
| [sources.go](../../internal/depgraph/sources.go) | Files, documents, builds, `ChangedNodes`, renders, recorded reads, builds with appended components |
| [routing.go](../../internal/depgraph/routing.go) | Provenance against dependency: per-object fields, cross-object builds, traced origins, `GitTarget`s |
| [deployers.go](../../internal/depgraph/deployers.go) | Charts, and Flux and Argo CD deployers run as the cluster runs them |
| [helpers.go](../../internal/depgraph/helpers.go) | Substitution through Flux's evaluator, and the fault switches |
| [render_evidence.go](../../internal/manifestanalyzer/render_evidence.go), [render_reads.go](../../internal/manifestanalyzer/render_reads.go) | The analyzer's seam: provenance per rendered object, and what kustomize read |
| [simulation_test.go](../../internal/depgraph/simulation_test.go), [oracle_test.go](../../internal/depgraph/oracle_test.go) | The output model and its tests |
| [scenario_test.go](../../internal/depgraph/scenario_test.go), [generator_test.go](../../internal/depgraph/generator_test.go), [mutations_test.go](../../internal/depgraph/mutations_test.go) | Described scenarios, generated structures, and the mutations both use |
| [corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go), [faults_test.go](../../internal/depgraph/faults_test.go), [reads_test.go](../../internal/depgraph/reads_test.go) | Corpus coverage, deliberate faults, and the listed inputs against recorded reads |
| [queries_test.go](../../internal/depgraph/queries_test.go), [apply_test.go](../../internal/depgraph/apply_test.go) | The queries and the callers' fallbacks; `Apply`, and the work an update does |
| [graph_test.go](../../internal/depgraph/graph_test.go), [routing_test.go](../../internal/depgraph/routing_test.go), [reach_test.go](../../internal/depgraph/reach_test.go) | Corpus drawings and unit tests of each rule |
| [report_test.go](../../internal/depgraph/report_test.go), [mermaid_test.go](../../internal/depgraph/mermaid_test.go) | The text export, and the drawing with `View` to mark a traversal |
| [measure_test.go](../../internal/depgraph/measure_test.go) | The synthetic repository and benchmarks |
| [window_pair_test.go](../../internal/git/window_pair_test.go), [window_pair_graph_test.go](../../internal/git/window_pair_graph_test.go), [window_pair_model_test.go](../../internal/git/window_pair_model_test.go) | Window pairs by planning, by the graph, and the randomized window model |

**Commands.**

```bash
go test ./internal/depgraph                     # about 40 s
go test ./internal/depgraph -update             # rewrite drawings and reports; read the diff
DEPGRAPH_GEN_SCENARIOS=2000 go test ./internal/depgraph -run TestGeneratedStructures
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
