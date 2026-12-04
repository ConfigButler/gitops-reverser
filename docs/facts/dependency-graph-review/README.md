# Dependency graph branch review

Review date: 2026-12-04. Reviewed branch: `dependency-graph-spike` at
`ddee38b8a2c461fef0d1d507f79958e999ace570`.

The dependency graph is a useful direction for selecting affected work and explaining source
relationships. The review found missing dependencies and a reference-check blind spot that need
attention before the graph can safely skip validation. The graph has no production callers at the
reviewed revision. These findings describe the spike's evidence and its limits.

This folder preserves the review for future contributors and agents:

- [Reproduce the probes](reproduce.md): complete temporary test and benchmark sources, with commands
  that load them through a Go overlay without changing package files.
- [Measurements and output](results.md): recorded output, benchmark scope, conversions, and limits.
- [Spike proposal](../../future/spike-2-0-dependency-graph.md): the design and implementation handover.

## What the review did

The review compared the branch with `origin/main`, then separated the graph changes from its
`planned-output-spike` parent. It read the graph builder, change detection, graph-selection tests,
candidate planner, rendered comparison, and the analyzer's existing rendering and attribution code.
It also read the proposal and fixture tests to distinguish implemented behavior from future work.

The existing spike tests passed. Small additional probes then compared graph reachability with
rendered changes or an explicit replan. They exposed omissions that the existing cases did not
exercise. A synthetic benchmark measured full graph construction over 1,000 objects with different
numbers of render roots. The full tests for both affected packages passed afterward.

The original review changed no tracked files. Its probes lived under a temporary directory and
were loaded with `go test -overlay`. The sources in this folder preserve those probes because
temporary files do not survive every development environment.

## Findings

### Patch changes lose the file dependency

In [the graph builder](../../../internal/manifestanalyzer/depgraph_spike.go), `ChangedNodes` returns
a document node for a changed sparse KRM patch. `buildReads` records the dependency from the patch's
file node to the build. There is no forward path from that document to the file consumer.

Changing a patch from `color: red` to `green` changes the rendered `ConfigMap`, but the changed node
has zero dependents and `Incomplete` is empty. Preserve dependencies on whole-file consumers when
refining changes to documents. Adding a reverse containment edge indiscriminately would also reach
unrelated sibling documents, losing the precision this design is meant to provide.

### Origin matching confuses documents

`originNode` matches the source file, kind, and name without checking namespace or API group.
Two `ConfigMap` documents named `settings`, in namespaces `alpha` and `beta`, both produce edges
from the first document. The second document has no dependents.

A separate probe uses source names `web` and `prod-web` with `namePrefix: prod-`. The rendered
`prod-web` matches the second source name exactly, although the first source produced it. Both
outputs become attributed to the second document. Both probes report an empty `Incomplete` list.

Use stable source-document provenance where available. Ambiguous matches need conservative
coverage. Prefix transforms are outside the writer's supported fields at the reviewed revision;
the namespace example uses ordinary resource documents.

### Replacement sources do not reach their targets

The graph records the build that configured a transformer as influencing its outputs. That does
not establish dependencies between resources read and written by that transformer.

A `replacements` entry copies `source.data.color` to `target.data.color`. Changing the source
changes both rendered objects, but traversal from the source document reaches only its own output.
`Incomplete` is empty. Such transforms need conservative build-wide influence until narrower
dependencies can be established. Replacements are outside the current writer support boundary;
this probe tests the proposed graph's broader coverage.

### The incoming-commit reference can miss the same invalidation

The [planned-output reference](../../../internal/git/planned_output_spike_test.go) returns early
when a commit touches none of the candidate's recorded reads or writes. Those reads omit absence
and discovery dependencies.

Adding `teams/a/.gittargetignore` with `settings.yaml` makes both the reference and graph report
that the window is unaffected. Explicitly replanning over that tree refuses the write because the
ignore pattern shadows its managed path. This issue is in the stacked reference, which the graph
tests use as their correctness check.

Make the reference replan unconditionally for these checks. Test additions and removals of files
that control discovery, including files that did not exist in the original tree.

## What to do with this evidence

Keep the renderer as the authority on output, and use the graph to track possible influence.
Source attribution alone does not establish a complete dependency set. Preserve no-op intents and
the distinction between sharing a file buffer and changing another document's output.

Before enabling selective validation, add a direct property check: mutate an input, render every
relevant root, and require every changed output to be reachable or covered by an explicit fallback
for incomplete evidence. This supplements the window reference and catches omissions in either
model. Extend it to changes in graph structure and deployment context.

The measurements support investigating a structure-first graph with rendering on demand and a
cache tied to its inputs. They do not establish end-to-end admission latency, retained memory, or
the correctness of incremental invalidation. Measure those separately before claiming a production
speedup. Later fixes should add new results alongside this dated record so its original evidence
remains understandable.
