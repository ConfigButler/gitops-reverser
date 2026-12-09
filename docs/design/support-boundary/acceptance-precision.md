# Acceptance precision: implemented corrections and remaining work

Status checked against the generator-input branch (#533), 2026-12-08. This record replaces the
original July proposal's open-work list. Current behavior belongs in the
[support contract](support-contract.md) and [folder rule](../../spec/gittarget-folder-rule.md).

A refusal must name the file or construct that blocks adoption and, when there is a supported
repair, say what the team can change.

## Implemented corrections

| Original problem | Current behavior | Evidence |
|---|---|---|
| Git plumbing and documentation refused otherwise usable folders | Default ignore patterns cover Markdown, licenses, and common Git files. `spec.ignoredFiles` can override them. | `DefaultIgnoredFiles` in [gittargetignore.go](../../../internal/manifestanalyzer/gittargetignore.go) |
| A release's referenced values file was refused as non-Kubernetes YAML | Named values files are read-only context. The path match alone does not prove which release consumes them. | [Values-file projection](values-file-projection.md), Move 1 |
| Labels and annotations supplied by a transform leaked into source | Source-form projection preserves the source when its render already matches live state. | [Source-form projection](../../../internal/manifestanalyzer/source_form.go) |
| Refusals listed every unsupported feature instead of the offending one | Messages name the parsed features and include supported repair actions, including disabling the generator name hash. | `unsupportedKustomizeDetail` in [solvable.go](../../../internal/manifestanalyzer/solvable.go) |
| Unknown Kustomize fields could pass an incomplete deny-list | Classification covers Kustomize's struct fields; an unsupported field refuses the folder. | [Kustomize support boundary](kustomize-support-boundary.md) |
| Ignore patterns hid files a ConfigMap generator needs | Inputs are registered before patterns are applied. A Markdown or env input remains readable and eligible for supported write-through. | [Generator inputs](../../spec/gittarget-folder-rule.md#generator-inputs) |
| Chart files could be mistaken for standalone manifests | Chart membership keeps templates and CRDs out of managed manifests and placement. | [Chart membership](../../spec/gittarget-folder-rule.md#what-chart-membership-decides) |

These corrections retire the original default-inert-set, per-feature-message, referenced-values,
and transformer-leak tasks. ConfigMap write-through is implemented with the hash disabled;
`secretGenerator` and hash-suffixed output remain refused.

## Remaining work

### Declared exclusions during adoption

Argo CD's `spec.source.directory.exclude` is evidence that its directory source omits a path. The
operator does not use it to configure a target's `spec.ignoredFiles`. A team must still name a
foreign file there. Any automatic adoption advice needs to account for other appliers that may
read the same file before calling it safe to ignore.

### Files maintained by another writer

A generated header or an ImageUpdateAutomation write path can identify files another process
rewrites. The `Generated{path}` claim in
[orchestrator knowledge](orchestrator-knowledge-boundary.md) remains planned. Chart recognition
and ConfigMap generator support do not enforce this general ownership boundary.

A future gate should name the competing writer and the source path the team should target. A
fixture must prove it prevents a live edit from being overwritten by that writer.

### Measure refusal quality before widening acceptance

The next [adoption audit](../../future/dependency-graph-plan-and-backlog.md#recommended-next-pull-request-prove-adoption-on-repository-examples)
compares scanner advice with the runtime gate on the Argo CD and Flux examples, then on pinned
repository snapshots. Record each refusal, whether its message provides a supported repair, and
whether the repaired folder can publish the intended change.

Partial acceptance is outside the current folder contract: one blocking issue aborts the flush
before any byte is written. Reopening that decision needs a use case and a separate safety model.

## Evidence and history

The original proposal used the
[GitOps layout corpus](../../../test/fixtures/gitops-layouts/README.md) to expose overly broad
refusals. Its July counts and old `.gittargetignore` advice are superseded by the current scanner
report and `spec.ignoredFiles` contract. The corpus remains executable evidence; its
[support report](../../../test/fixtures/gitops-layouts/support-today.md) is descriptive and is
regenerated with `task gitops-layouts-baseline`.
