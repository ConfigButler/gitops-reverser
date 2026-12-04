# Spike 2.0: a dependency graph for influence and editing

Status: experimental code in [internal/depgraph](../../internal/depgraph/graph.go), which nothing on
the production path calls. It follows the
[planned-output spike](commit-window-use-cases.md#first-results-2026-12-03). What adopting it would
change is in [the dependency graph in production](dependency-graph-in-production.md). What the
spike learned on the way, including the assumptions two outside reviews corrected, is in
[the knowledge file](spike/dependency-graph-knowledge.md). Read that before changing a rule.

**Where it stands (2026-12-04, third round).** The graph says which outputs a commit can change,
across kustomize builds and the Flux and Argo CD deployers of one tree. It is held to an
[output model](#the-output-model) that runs Flux's own generator and substitution code, and to
tests written apart from the graph:

- 57 [described scenarios](#described-scenarios), each a tree, commits and a hand-written
  expectation;
- [generated structures](#generated-structures), of which 1,000 random sequences pass;
- 19 [deliberate faults](#faults), one per rule, every one caught;
- 1,753 generated changes over the [layout corpus](#change-coverage-over-the-corpus), none missed by
  `Reach` or by `Settle`, and an incremental `Update` equal to a fresh build after each.

The second outside review, of `3390b09b`, found five more changes the graph missed with no gap.
Two of them the output model could not see either: it found files and variables with the graph's
own helpers. All five are fixed at their cause, are scenarios and faults, and the generator now
finds each of them on its own. No rule lets the graph skip work in production yet. The route there
starts with the graph running beside today's checks ([shadow mode](dependency-graph-in-production.md#a-route-in-with-what-each-step-deletes)).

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
   and whether a generated kustomization builds at all are decided elsewhere, by controls-discovery
   edges. `Settle` never stops at a node such an edge reached.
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
| A kustomize build of this repository; a plain directory with `recurse`, `include` and `exclude`, reading `*.yaml`, `*.yml` and `*.json` (one object per JSON file) | Modeled |
| The destination namespace, filled into objects without one | Modeled |
| An `ApplicationSet` whose generators are all git directories of this repository | Modeled: a folder decides which Applications exist |
| `source.kustomize.components` | Modeled (rule 9); the other `kustomize` options are a gap |
| A chart, `helm` options and value files | Opaque with a gap; the chart directory and value files reach it |
| A config management plugin, `directory.jsonnet`, a `.jsonnet` file in a directory | A gap the whole repository reaches |
| `.argocd-source` override files, other generators, sources outside this repository | A gap |

The output model's Argo CD half is written from the repo server's source
(`external-sources/argo-cd`, `findManifests`, `runConfigManagementPluginSidecars`), not from a
running one. The evidence still missing is a comparison against a pinned repo server: the
supported subset rendered by both, including directory parsing, filtering, source selection and
transformed child Applications. Support grows only where such a comparison justifies it.

### Shared assumptions

Two rules define what an output is, and the graph and the model share them: what counts as applied
by hand (an entry), and how a chain of deployers is named. "Applied by hand" stands in for the
bootstrap of an installation; a simulation of one installation needs its actual bootstrap and
its claims (`FluxClaim`, `ArgoCDClaim`) instead. References resolve to the nearest candidate in the
tree, not within a deployment context.

## Evidence

### The output model

[simulation_test.go](../../internal/depgraph/simulation_test.go) computes what a tree deploys
without the graph:

- kustomize builds through the analyzer's renderer;
- a Flux `Kustomization` built as kustomize-controller builds it: Flux's generator writes the
  kustomization, and Flux's `SubstituteVariables` runs over each object against a client holding
  the sources the tree supplies, and a stand-in for each one it does not;
- an Argo CD `Application` rendered from a build or a directory, with the repo server's own file
  pattern; an `ApplicationSet` stamped per directory;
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

[testdata/scenarios/](../../internal/depgraph/testdata/scenarios/README.md) holds 57 trees, each with
one or more commits and an expectation written by hand: what must change, what must not, what must
stay unreached, and whether the commit falls back. The model must agree with the reader, `Reach`
and `Settle` must miss nothing, and `Update` must equal `New` after every commit. They cover both
reviews' findings (`review-1`, `review-2`), the precision the graph must keep (`precision`),
transforms after the build, deployers a build changes, kustomize inputs, nesting, structure, and
sequences. To add a hard case, write a `.txtar` file there.

### Generated structures

[generator_test.go](../../internal/depgraph/generator_test.go) composes trees at random: bases,
components that include components, chains and diamonds of overlays, patches, replacements,
generators and `configurations` files, Flux roots with parents applying children, inline and
`substituteFrom` variables (with empty sources and `substituteStrategy: Always`), Flux expressions,
components on Flux and Argo CD deployers, JSON manifests, and Applications rendering through a
plugin. Each tree gets three random commits, half of them to a deployer or a substitution source,
played as a scenario. A failure is shrunk to the fewest files that still fail. Forty sequences run
by default; `DEPGRAPH_GEN_SCENARIOS=1000` passes in about two minutes, and with
`DEPGRAPH_SAVE_FAILURES` set a failure is written as a scenario.

### Faults

[faults_test.go](../../internal/depgraph/faults_test.go) breaks one rule at a time and requires a
test to fail. All 19 are caught; [faults.md](../../internal/depgraph/testdata/faults.md) names the
checks. The second review's five are also caught by the generator alone, with no scenario:
`DEPGRAPH_GEN_FAULTS=1` checks that within 300 sequences each.

### Change coverage over the corpus

[corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go) changes every fixture of
the layout corpus in every way the mutation generator knows, one change at a time. The
[summary](../../internal/depgraph/testdata/corpus-coverage.md):

| | `Reach` | `Settle` |
| --- | --- | --- |
| Mutations | 1,753 | 1,753 |
| Changed an output | 1,193 | 1,193 |
| Exact: re-checks only outputs that changed | 309 | 528 |
| Widened: re-checks some unchanged outputs too | 230 | 54 |
| Fallback: reaches a gap the tree already had | 975 | 853 |
| Breaks: opens a gap itself | 200 | 214 |
| Neither changes nor re-checks anything | 39 | 104 |
| Changed an unobserved output | 445 | 445 |
| Missed | 0 | 0 |
| Unchanged outputs re-checked | 3,059 of 6,886 | 326 of 4,099 |

Half the changes fall back. That is the cost of the gaps above, and each gap modeled is precision,
never safety. The stronger model sees 445 unobserved changes, up from 407: the fixtures with a
chart in an Argo CD source or a substituted folder now count changes to files the renderer could
read. These are counts of what gets selected, not measured render savings.

### Window selection and the window model

Step 2, [depgraph_selection_spike_test.go](../../internal/git/depgraph_selection_spike_test.go),
runs the graph's check beside the first spike's reference on 36 pairs of windows and the incoming
commits. A window touches what its plan changes and the objects its events name; the check is
needed when either window reaches what the other touches. The graph never skips a pair the
reference calls dependent, and skips 26 of the 36. The other ten include five the reference does
not need: two appends to one `resources:` list, and a new plain file in a `GitTarget`'s folder.

Step 3, [depgraph_model_spike_test.go](../../internal/git/depgraph_model_spike_test.go), draws three
or four windows of one or two writes over five `GitTarget`s, in random arrival order, and checks
pairs, sets of three or more the graph skips whole (every close order must deploy what the arrival
order deploys), and incoming commits. With `DEPGRAPH_MODEL_SCENARIOS=200`:

| | Checked | Graph skips | Graph checks, reference dependent | Graph checks, reference independent |
| --- | --- | --- | --- | --- |
| Pairs | 855 | 533 | 113 | 209 |
| Incoming commit and window | 685 | 435 | | |
| Sets of three or more skipped whole | 146, all composed | | | |

No skip was unsafe, and the numbers are the second round's: the new rules change nothing these
trees hold. The model does not yet change a `GitTarget`'s own configuration, or hold windows on
more than one branch.

### Performance

[measure_test.go](../../internal/depgraph/measure_test.go) scales a repository shaped like
`flux-monorepo`: each app has a base of a Deployment and five ConfigMaps, a staging and a production
overlay, and a Flux `Kustomization` per cluster with a `targetNamespace` and an inline variable. Two
changes are replayed: a value edit in one app's base, and a deployer edit in the file that declares
every app's `Kustomization` of a cluster. The repository grows and the change does not, so a column
that grows with the repository is work the change does not call for.

| Apps | Files | Nodes | Edges | Build | Retained heap | Update, value edit | Update, deployer edit | Allocated per update | Settle | Today's check, whole tree | Today's check, one app |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 98 | 548 | 1,358 | 61 ms | 1.4 MB | 11 ms | 11 ms | 10 MB | 8 µs | 85 ms | 4 ms |
| 50 | 458 | 2,628 | 6,558 | 260 ms | 6.3 MB | 34 ms | 48 ms | 33 MB | 12 µs | 754 ms | 5 ms |
| 200 | 1,808 | 10,428 | 26,058 | 1.06 s | 25.1 MB | 130 ms | 199 ms | 122 MB | 15 µs | 8.2 s | 4 ms |
| 200, one core | 1,808 | 10,428 | 26,058 | 1.38 s | 25.2 MB | 174 ms | 255 ms | 122 MB | 16 µs | 11.1 s | 4 ms |

`DEPGRAPH_MEASURE=1` prints it, on a 16-core devcontainer with nothing else running; the last row is
`GOMAXPROCS=1`, a controller under a CPU limit. Update times are the median of five. Every object
but the Deployment carries a variable, which is the expensive case for substitution.

**What an update cost, and what changed.** An update is `New` with what it can take over from the
graph before the change. A profile of the 200-app value edit showed the renders were not the cost:

| At 200 apps | Before | After | Before, one core | After, one core |
| --- | --- | --- | --- | --- |
| Build | 2.0 s | 1.06 s | 2.76 s | 1.38 s |
| Update, value edit | 643 ms | 130 ms | 832 ms | 174 ms |
| Update, deployer edit | 736 ms | 199 ms | 964 ms | 255 ms |
| Allocated per update | 447 MB | 122 MB | 447 MB | 122 MB |
| Retained heap | 19.4 MB | 25.1 MB | 19.5 MB | 25.2 MB |

- **The deployers took three quarters of an update** (483 of 643 ms). Resolving a reference scanned
  every object of the tree, so 400 deployers made it quadratic; objects are now indexed by kind
  and name. Every applied object was written out as YAML three times for substitution; an object
  with no `$` is now never written out, one with a `$` once for what it reads. What a deployer's
  transform makes of an object depends only on the object and the transform's settings, so
  `Update` takes it over keyed by both: the object's content digest and the settings
  (`transform.key`). A fault drops the variables from that key, and the described scenarios catch
  it.
- **Every file was parsed again.** `Update` takes over a file's documents when its bytes are the
  same.
- **Every build rendered three times.** The plain render now records what kustomize reads, which
  was a render of its own; and a build that reads none of the kustomizations the dye rewrites
  skips the dyed render, which could attribute nothing. A fresh build renders each root once or
  twice.

The renders `Update` takes over are still the ones the graph says the change does not reach, so a
missed dependency still shows as `Update` differing from `New`. Parsed files and transforms are
taken over by content and cannot hide one. The retained heap grows by what they keep.

**What is left, and why an update still grows with the tree.** No hot spot is left. On one core,
the 174 ms at 200 apps is about 40 ms for the analyzer parsing every kustomization and planning the
dye, 35 ms for parsing them again and drawing the builds, 40 ms for the two builds rendered again
and drawing every reused one, 45 ms for drawing what the deployers apply, and 25 ms for sorting the
edges. Each of those is proportional to the tree, not to the change: a one-file edit costs about
0.1 ms per file of the repository. An update draws the whole graph again because that keeps it
simple and lets `Update` be checked against `New`. A cost that stays flat as unrelated apps are
added needs the graph split into pieces keyed by their inputs (a file, a build, a deployer
instance) and patched, which is a different builder.

**Against today's check.** `VerifyBatchRenders` runs when a flush routes a write through a
kustomization. It renders every root of the `GitTarget`'s folder before and after the write, and
parses the folder again for each root, so it grows with the square of the folder. Over the whole
repository as one `GitTarget` it takes 8.2 s at 200 apps, against the graph's 130 ms. Over one app's
folder it takes 4 ms, against 130 ms for the graph of the whole repository; a folder of plain files
pays nothing today. This compares only the render check, on synthetic trees, not a complete flush,
and the graph would also take over work done elsewhere (`scanRenderScope` and the footprint index
build stores again and again). For a narrow `GitTarget` in a large repository, the graph is slower
on the write path unless it is kept off it: built after the push, or compared in shadow mode.

To see where an update spends its time:
`go test ./internal/depgraph/ -run '^$' -bench 'BenchmarkUpdate/graph-after/incremental' -cpuprofile cpu.out`,
then `go tool pprof -top -cum`.

## Next

1. **Shadow mode.** Run the graph beside today's checks in production and record every
   disagreement, acting on none. The tests here are a model; production traffic is the evidence
   that decides whether a check can go.
2. **Argo CD evidence.** Compare the supported subset against a pinned repo server (directory
   parsing, filtering, source selection, transformed child Applications), and widen it only where
   the comparison agrees.
3. **Turn gaps into models where the corpus needs them.** A parent's Flux `patches`, `images` and
   name prefixes (the graph could build Flux's generated kustomization whole, as it now does for
   components), Argo CD `kustomize` options and `.argocd-source` overrides, and other
   `ApplicationSet` generators.
4. **Decide whether an update must stop growing with the tree.** It costs 130 ms at 1,808 files
   (174 ms on one core), all of it proportional to the tree. Measure a complete flush first, today's
   against a graph-backed one, on the same changes: an isolated edit, a shared base, and a change
   that falls back. Patch the graph by pieces only if those numbers ask for it.
5. **Deployment context and bindings.** Resolve references within the entry a deployer runs under,
   and bind deployers through `FluxClaim` and `ArgoCDClaim` instead of URLs the caller names.
6. **Narrower rules** for the five unnecessary step-2 checks, each keeping every scenario passing and
   every fault caught.

A new rule comes with a scenario that fails without it and a fault the tests catch; a new deployer
feature comes into the output model first, so the graph is measured against it.

## Continuing this spike

**Branches.** Draft PR #521, branch `dependency-graph-spike`, is stacked on #518
(`planned-output-spike`, the first spike), based on `main` after 0.60.1. Merge #518 first, then
rebase #521 onto `main`. Neither changes production behavior: every graph function is called only
from tests. #521 adds one seam to the analyzer, `manifestanalyzer.TreeRenderer` with `Reads` and
`ReadsWith`, which the writer does not use.

**Code.**

| File | What it holds |
| --- | --- |
| [graph.go](../../internal/depgraph/graph.go) | Node and edge kinds, `Graph`, `Options`, `New`, `Update`, `Reach`, `Settle`, and the queries |
| [sources.go](../../internal/depgraph/sources.go) | Files, documents, builds, `ChangedNodes`, renders, recorded reads, builds with appended components |
| [routing.go](../../internal/depgraph/routing.go) | Provenance against dependency: per-object fields, cross-object builds, traced origins, `GitTarget`s |
| [deployers.go](../../internal/depgraph/deployers.go) | Charts, and Flux and Argo CD deployers run as the cluster runs them |
| [helpers.go](../../internal/depgraph/helpers.go) | Substitution through Flux's evaluator, and the fault switches |
| [report.go](../../internal/depgraph/report.go), [mermaid.go](../../internal/depgraph/mermaid.go) | The text export, and the drawing with `View` to mark a traversal |
| [render_evidence.go](../../internal/manifestanalyzer/render_evidence.go), [render_reads.go](../../internal/manifestanalyzer/render_reads.go) | The analyzer's seam: provenance per rendered object, and what kustomize read |
| [simulation_test.go](../../internal/depgraph/simulation_test.go), [oracle_test.go](../../internal/depgraph/oracle_test.go) | The output model and its tests |
| [scenario_test.go](../../internal/depgraph/scenario_test.go), [generator_test.go](../../internal/depgraph/generator_test.go), [mutations_test.go](../../internal/depgraph/mutations_test.go) | Described scenarios, generated structures, and the mutations both use |
| [corpus_coverage_test.go](../../internal/depgraph/corpus_coverage_test.go), [faults_test.go](../../internal/depgraph/faults_test.go), [reads_test.go](../../internal/depgraph/reads_test.go) | Corpus coverage, deliberate faults, and the listed inputs against recorded reads |
| [graph_test.go](../../internal/depgraph/graph_test.go), [routing_test.go](../../internal/depgraph/routing_test.go), [reach_test.go](../../internal/depgraph/reach_test.go) | Corpus drawings and unit tests of each rule |
| [measure_test.go](../../internal/depgraph/measure_test.go) | The synthetic repository and benchmarks |
| [depgraph_selection_spike_test.go](../../internal/git/depgraph_selection_spike_test.go), [depgraph_model_spike_test.go](../../internal/git/depgraph_model_spike_test.go) | Steps 2 and 3 |

**Commands.**

```bash
go test ./internal/depgraph                     # about 35 s
go test ./internal/depgraph -update             # rewrite drawings and reports; read the diff
DEPGRAPH_GEN_SCENARIOS=1000 go test ./internal/depgraph -run TestGeneratedStructures
DEPGRAPH_GEN_FAULTS=1 go test ./internal/depgraph -run TestGeneratorFindsFaults
DEPGRAPH_MODEL_SCENARIOS=200 go test ./internal/git -run DepGraphSelectionSpike_Model -v
DEPGRAPH_MEASURE=1 go test ./internal/depgraph -run TestMeasureGraph -v
```

**Invariants to keep.**

- The graph never skips a pair or an incoming commit the reference calls dependent.
- Every output a scenario, a generated sequence or a corpus mutation changes is covered by `Reach`
  and by `Settle`, and `Update` equals `New`.
- A gap is anchored where evidence runs out, and every input the unknown part could read reaches
  it.
- `Settle` stops only at a node both revisions hold with an equal fingerprint, never at a changed
  node or one a controls-discovery edge reached, and a fingerprint covers everything downstream
  reads from the node.
- A provenance edge narrows a dependency only with proof that nothing else in the build reads the
  source; an ambiguous match links every candidate.
- The renderer decides transformation behavior, and Flux's code decides substitution: the graph
  reads their results and records what they read, and does not reimplement them.
