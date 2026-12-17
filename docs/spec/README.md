# `docs/spec/` — this is true now, and the code depends on it

Three folders, three meanings. This is the one that binds.

| Folder | Means |
|---|---|
| [`../design/`](../design/) | **we are still deciding.** Open questions, proposals, unbuilt work. |
| **`spec/`** (here) | **this is true now.** The code implements it and cites it. Change the code, change the doc. |
| [`../finished/`](../finished/) | **this happened.** Shipped plans and closed investigations, kept for `git log`-grade context. Nothing here binds. |

Everything in this folder states **current behaviour that the code relies on**, and
most of it is cited by path from Go source — that citation is how the next person
finds out you changed a contract. The handful that are not Go-cited
(`gvk-gvr-mapping-layer`, `sops-single-file-no-multidoc`, `e2e-test-design`,
`watch-event-ordering-and-attribution-grace`) are
here because they are the only written record of a rule the code still obeys.

If you change one of these behaviours, change the document in the same commit.

Two `spec/`-class contracts live in [`../layout/`](../layout/README.md) instead:
[`new-file-placement-rules.md`](../layout/new-file-placement-rules.md) and
[`contextual-namespace.md`](../layout/contextual-namespace.md). They bind exactly as the pages here
do, and Go source cites them by path; they sit in a topic folder because the layout question spans
three lifecycle classes and was unreadable spread across them. The rows below still list them.

## Start here

- [`manifest-system.md`](manifest-system.md) — **how the whole live → Git pipeline
  works.** Read this first; it summarises everything else in this folder.

## The contracts

| Spec | What it pins |
|---|---|
| [`attribution.md`](attribution.md) | **how a commit gets its author**: deletion-at-intent, the publish and join halves, the tier ladder, the audit-route partition, and what the metrics can and cannot answer |
| [`watch-event-ordering-and-attribution-grace.md`](watch-event-ordering-and-attribution-grace.md) | **per-watch** ordering through attribution and enqueue, and the overlapping-watch limitation |
| [`current-manifest-support-review.md`](current-manifest-support-review.md) | the manifest store, plan/apply/flush, and the all-or-nothing folder claim |
| [`gittarget-folder-rule.md`](gittarget-folder-rule.md) | what a `GitTarget`'s folder may hold: roles, `spec.ignoredFiles`, charts, no second copy, the shadowing invariant |
| [`dependency-graph-on-the-write-path.md`](dependency-graph-on-the-write-path.md) | what the dependency graph decides on the write path, step by step |
| [`../layout/contextual-namespace.md`](../layout/contextual-namespace.md) | kustomize graph-aware namespace inference; the supported subset |
| [`reconcile-via-watchlist-mark-and-sweep.md`](reconcile-via-watchlist-mark-and-sweep.md) | initial reconcile; **no bookmark, no sweep** |
| [`../layout/new-file-placement-rules.md`](../layout/new-file-placement-rules.md) | where a brand-new resource's file goes |
| [`merge-edits-by-field.md`](merge-edits-by-field.md) | what folder-apply does when an edit and a push meet, and what Flux and Argo CD do: which versions the worker remembers, and how lists and maps merge |
| [`manifestedit-field-ownership-spike.md`](manifestedit-field-ownership-spike.md) | "the API wins" — full-object ownership, and the do-not-build list |
| [`type-followability.md`](type-followability.md) | is a type followable, and if not, the single reason |
| [`type-lifecycle-events-and-wobble-settling.md`](type-lifecycle-events-and-wobble-settling.md) | removal grace and flap coalescing |
| [`where-validation-lives.md`](where-validation-lives.md) | schema → CEL → **the reconciler**; a webhook only for what exists solely at admission |
| [`sops-single-file-no-multidoc.md`](sops-single-file-no-multidoc.md) | one encrypted file is one document |
| [`scale-subresource-audit-rehydration.md`](scale-subresource-audit-rehydration.md) | history: the `/scale` field-patch design; a scale is now mirrored from the watch, and the field-patch writer is deleted |
| [`commit-window-refactor.md`](commit-window-refactor.md) | one grouped commit = one (author, GitTarget) |
| [`commitrequest-design.md`](commitrequest-design.md) | how a request binds to a same-actor commit window and reports its outcome |
| [`status-conditions-guide.md`](status-conditions-guide.md) | the conditions and reasons every kind reports |
| [`unsupported-folder-refusal-plan.md`](unsupported-folder-refusal-plan.md) | history of the `GitPathAccepted` refusal of unsupported folder content |
| [`typeset-owns-discovery-grace.md`](typeset-owns-discovery-grace.md) | the typeset owns discovery grace, and the API-resource catalog is thin |
| [`gittarget-isolation-on-rule-change.md`](gittarget-isolation-on-rule-change.md) | a rule change on target A never touches target B |
| [`audit-readiness-probe-plan.md`](audit-readiness-probe-plan.md) | why liveness must never depend on Redis |
| [`mutation-capture-lab-design.md`](mutation-capture-lab-design.md) | the lab and corpus of what watch, audit and admission carry, as recorded |
| [`e2e-test-design.md`](e2e-test-design.md) | how the e2e suite is structured: one Git repository per test file |
| [`e2e-serial-registry.md`](e2e-serial-registry.md) | which e2e specs must run `Serial`, and why |
| [`e2e-bi-directional-corner.md`](e2e-bi-directional-corner.md) | the opt-in e2e category where Argo CD and the bi-directional specs run |
