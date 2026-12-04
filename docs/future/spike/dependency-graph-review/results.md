# Recorded review results

These observations describe revision `ddee38b8a2c461fef0d1d507f79958e999ace570` on 2026-12-04.
See [the review](README.md) for interpretation and [reproduction](reproduce.md) for complete sources
and commands. Later revisions can produce different results.

## Validation performed

Both commands passed during the review:

```bash
go test ./internal/manifestanalyzer ./internal/git \
  -run 'DepGraph|ChangedNodes|RenderedView|PlannedOutputSpike' -count=1
go test ./internal/manifestanalyzer ./internal/git -count=1
```

The full package runs reported `0.966s` for `internal/manifestanalyzer` and `89.131s` for
`internal/git`. The review did not run `task lint`, the repository-wide `task test` coverage gate,
or e2e. Package test success does not imply those gates passed.

## Probe observations

The following are the logged values, with temporary test file locations omitted.

Patch change:

```text
old=map[color:red] new=map[color:green] incomplete=[]
changed=doc:app/patch.yaml#ConfigMap/settings reaches=[]
```

Prefix collision:

```text
incomplete=[] web reaches=[] prod-web reaches=[rendered:app|ConfigMap||prod-prod-web rendered:app|ConfigMap||prod-web]
```

Replacement source:

```text
incomplete=[] source reaches=[rendered:app|ConfigMap||source]
source data=map[color:green]
target data=map[color:green]
```

Namespace collision:

```text
incomplete=[] alpha reaches=[rendered:app|ConfigMap|alpha|settings rendered:app|ConfigMap|beta|settings] beta reaches=[]
```

New ignore file:

```text
reference=readsChanged=false sameObject=false sameChange=true influenced=false err=<nil> graphNeed=false why=[] actualPlanError=Git path refused at team-a/configmaps/settings.yaml: .gittargetignore pattern "settings.yaml" shadows the managed write path team-a/configmaps/settings.yaml; the operator would be blind to its own file. Remove the pattern or move the resource out of its match
```

The probes passed because they log observations and check setup errors. They are diagnostic
experiments, not regression tests asserting the desired behavior. The ignore probe additionally
requires the explicit replan to return an error. When fixing a finding, turn its expected dependency
or invalidation into a regression assertion in the package's normal tests.

## Benchmark setup

The benchmark runs `BuildDepGraph` over 1,000 synthetic `ConfigMap` resources:

| Render roots | Resources per root | Total files, including build files |
| --- | --- | --- |
| 1 | 1,000 | 1,001 |
| 10 | 100 | 1,010 |
| 100 | 10 | 1,100 |

Each object has a unique name and one `data.color` entry. Each root lists its own resources.
There are no shared bases, deployers, patches, replacements, image overrides, or replica overrides.
This last point matters: the fixtures need no additional render for dye attribution.

Fixture construction happens outside the measured loop. Each iteration builds a new graph,
including parsing, Kustomize rendering, graph construction, sorting, and indexing. It does not
write a graph report or plan a candidate. The input file slice is assembled from a Go map, whose
iteration order is unspecified.

The environment reported Linux/amd64, an AMD Ryzen 9 9900X 12-Core Processor, and a benchmark suffix
of `-16` (`GOMAXPROCS`). `go version` reported `go1.27.4 linux/amd64` when this record was prepared
in the same workspace. No CPU pinning or machine isolation was configured. The full Git package
tests ran concurrently with these measurements, so scheduling and allocation pressure can affect
timings.

## Raw measurements

An initial run used `-benchtime=1x -benchmem`:

```text
BenchmarkReviewGraph/1000_objects_1_roots-16          1  215462262 ns/op   86153848 B/op   899646 allocs/op
BenchmarkReviewGraph/1000_objects_10_roots-16         1  108156738 ns/op   96513824 B/op  1001080 allocs/op
BenchmarkReviewGraph/1000_objects_100_roots-16        1  362468631 ns/op  302263936 B/op  3255831 allocs/op
```

A follow-up run used `-benchtime=3x -benchmem`. These are the numbers quoted in the review:

```text
BenchmarkReviewGraph/1000_objects_1_roots-16          3  221259922 ns/op   85414877 B/op   889336 allocs/op
BenchmarkReviewGraph/1000_objects_10_roots-16         3  109822868 ns/op   96586466 B/op  1001045 allocs/op
BenchmarkReviewGraph/1000_objects_100_roots-16        3  369387691 ns/op  302608301 B/op  3256373 allocs/op
```

The displayed `ns/op` and allocation figures are per-operation averages across the three
iterations. These are exploratory measurements; three iterations provide no useful tail-latency
or statistical-confidence estimate.

| Render roots | Milliseconds per build | Decimal MB allocated per build |
| --- | --- | --- |
| 1 | 221.26 | 85.41 |
| 10 | 109.82 | 96.59 |
| 100 | 369.39 | 302.61 |

Divide `ns/op` by 1,000,000 to obtain milliseconds, and `B/op` by 1,000,000 to obtain decimal MB.
Rounding those results to whole numbers gives the review's `221 ms / 85 MB`, `110 ms / 97 MB`,
and `369 ms / 303 MB`.

`B/op` measures cumulative allocation during a build. It does not measure live graph size after
garbage collection, peak resident memory, or retained cache size. These runs rebuild the graph
each time, but the process and system caches can be warm; they are not cold-process benchmarks.
The faster ten-root case is an observation about this fixture and environment, without a measured
explanation of the cause.

## Relationship to the spike's timing claims

The proposal's `76 ms` graph versus `1.17 s` reference measurement comes from its own 36-pair
experiment. Those numbers were already in the branch; this review did not generate them.

In [the selection test](../../../../internal/git/depgraph_selection_spike_test.go), `graphPair` starts
its timer after planning both candidates. It measures graph construction and the two change
traversals. This assumes those candidate plans are already cached. The reference timing includes
candidate planning, rendered comparisons, and other harness work, including merge checks where
applicable. The ratio therefore does not measure an end-to-end production speedup.

Neither experiment measures incremental graph maintenance, cache hit rate, retained memory,
concurrent-window throughput, or admission latency. The synthetic benchmark also omits shared
bases and external inputs. Those remain separate experiments for a production design.
