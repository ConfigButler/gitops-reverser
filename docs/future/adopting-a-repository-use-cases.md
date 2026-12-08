# Adopting a repository: who it serves, and what each situation looks like

Status, 2026-12-08: **the use cases [the plan and backlog](dependency-graph-plan-and-backlog.md)
aims at.** Each use case says what a person does, what they see, and what the operator promises and
does not promise. A rule in the plan that serves none of these needs a use case first. Commit
windows have a catalog of their own: [commit-window-use-cases.md](commit-window-use-cases.md).

"Today" means main on 2026-12-08. "After #532" means the release the plan gates on #532. "Later"
means a backlog item.

## Who it serves

- **The platform team** runs the operator and owns the `GitTarget`s. It wants to try the operator
  on a repository it does not own, and to roll it out without a negotiation per repository.
- **The application team** owns the repository and its folders. It wants its folder left as it
  is, every change the operator makes explained, and nothing it keeps in the folder broken.
- **The person editing the cluster** wants their change in Git under their name, without waiting
  on someone else's unrelated change, and without their change being undone by a push.

## The promise, and its edges

The operator mirrors objects it watches into the files it manages, and refuses, before it writes,
anything it cannot do safely. Where it cannot tell whether something is safe, it takes the careful
answer: it refuses, or it closes a window early. That costs a person time, never their work.

Two things it does not promise:

- **It does not see what a template renders.** A Helm template with `{{`, a Jsonnet file, a config
  management plugin: their output is known only once something renders them, which the operator
  does not do yet.
- **It does not decide ownership between tools.** An object a Helm release installs is owned by
  that release. Watching it and writing it to Git as a plain manifest gives it a second owner. The
  `WatchRule` decides what is watched, and it is the platform team's job to leave such objects out.

## The use cases

### R1. Try the operator on a folder without changing the repository

The platform team points a `GitTarget` at `apps/shop`, which the application team owns. The folder
holds manifests, a `scripts/` folder and a `Makefile`.

- **Today:** the folder is refused, file by file. To go on, someone adds `.gittargetignore` to the
  application team's repository before the operator has written anything.
- **After #532:** the platform team lists the files in the `GitTarget` it owns:

  ```yaml
  spec:
    path: apps/shop
    ignoredFiles:
      - scripts/
      - Makefile
  ```

  The folder is accepted with no commit to it. A `README.md`, `LICENSE` or `.gitignore` needs no
  line. The operator's first commit holds what it mirrors, with the bootstrap files the folder
  lacks: `README.md`, and `.sops.yaml` when the `GitTarget` encrypts.

### R2. A folder holds manifests beside a Helm chart

`apps/shop` holds manifests and `chart/`, a chart a `HelmRelease` elsewhere installs.

- **Today:** the folder is refused: `Chart.yaml` and `values.yaml` as YAML that is not a manifest,
  each template with `{{` as invalid YAML, `_helpers.tpl` as a foreign file.
- **After #532:** the folder is accepted with no line in `spec.ignoredFiles`. The operator never
  writes under `chart/`. It reads the chart: which templates are static (no `{{`), and which objects
  its CRDs and static templates declare.
- **What the team must still decide:** whether the `WatchRule` watches objects the chart installs. If
  it does, the operator writes them as plain manifests beside the chart, and Helm and Git both claim
  them. The operator refuses a second copy of an object a static template or a CRD declares (R4),
  and cannot see what a template with `{{` renders. Exclude the release's objects with the
  `WatchRule`'s `objectSelector`, for example by the `app.kubernetes.io/managed-by: Helm` label most
  charts set.
- **Later:** with charts in the graph, the operator knows which objects a release in the tree may
  apply, and can report a watched one.

### R3. A folder Argo CD applies holds JSON manifests

`apps/web` is an Argo CD directory source holding `deployment.json`.

- **Today:** refused as a foreign file.
- **After #532:** still refused, with the fix in the message: rewrite it as YAML, or name it in
  `spec.ignoredFiles`. Refusing it keeps JSON support an addition that breaks nobody.
- **Later:** `deployment.json` is a manifest. An edit of the Deployment in the cluster is
  written back into `deployment.json`, as JSON, with its key order and indent. A new object beside
  it is written as YAML.

### R4. An object is already declared in a file the operator does not manage

`legacy-old.yaml` declares Pod `default/pod-x`, and `spec.ignoredFiles` holds `legacy-*.yaml`. Or a
chart's `crds/` holds the CRD `widgets.example.com`. The cluster runs the object, and a `WatchRule`
watches it.

- **Today:** at the first resync, or the next time the object changes, the operator writes
  `default/pods/pod-x.yaml`. The folder now declares the Pod twice,
  kustomize refuses the build, and Flux stops applying the whole folder. Deleting the object does
  not help: Flux recreates it from the other file.
- **After #532:** the first resync of the new `GitTarget` finds it: the resync plans every watched
  object from the cluster, and this one is declared outside the files the writer manages. The
  write is refused before any byte is written, naming both files, and the `GitTarget` says how to fix
  it ([what a refusal looks like](#what-a-refusal-looks-like)). So the conflict shows when the team
  adopts the folder, not weeks later when someone edits the Pod.
- **Keeping a manifest by hand:** leave the object out of the `WatchRule` with its
  `objectSelector`. The operator never writes an object it does not watch, so the file is the
  team's, and nothing is refused. Ignoring the file alone is not enough: the object is still
  watched. For a chart's CRD this is the only fix.
- **The edge:** the check knows a declaration by its group, kind and name. A document without a
  namespace matches the object in any namespace, since an applier may set it. It does not see an
  object a template with `{{` renders.

### R5. Several people change independent applications

Alice edits `team-a`'s Deployment while Bob edits `team-b`'s ConfigMap, on one branch.

- **Today and after #532:** their windows stay open side by side unless one reaches what the other
  changes or reads. Where the graph cannot tell, it closes the earlier window (`reach_unknown`):
  Alice's change is committed sooner, never lost. Details in
  [commit-window-use-cases.md](commit-window-use-cases.md).

### R6. Someone pushes while live changes are being captured

Carol pushes to `team-a`'s folder while Alice's window is open in `team-b`'s.

- **Today:** a push closes only the windows an affected applier's apply would overwrite, or that the
  push reaches. Alice's window stays open. One case is wrong: a write decided while the checkout
  lagged the push, and first committed after a fetch, can commit its stale value over Carol's.
- **After #532:** that stale value is not committed.

### R7. A large repository

The platform team adopts a monorepo of 20,000 files.

- **Today:** the operator's first view of the repository retains about 37 KB per file and peaks at
  about twice that while it builds. At 20,000 files the build peaks at 1,181 MB, past the chart's
  default 1 GiB limit, and the pod is killed and restarts into the same build. Several branches of
  one repository start their builds together, and their peaks add up.
- **After #532:** unchanged. A repository of a few thousand files needs well under 1 GiB (73 MB
  retained at 2,000 files); a much larger one needs a higher memory limit.
- **Later:** a line in the configuration guide on sizing, and a budget per worker only if large
  repositories show up.

### R8. A team edits Helm values

The application team wants to change `replicas` for `shop`, which a chart renders from
`values-prod.yaml`.

- **Today and after #532:** the operator does not edit values. A live edit of the rendered
  Deployment is not written back into a values file: one value can shape many objects, and a
  rendered field does not say which value made it.
- **Later:** an explicit request to change a value, which the operator commits to the values file
  the release names, and the applier then applies as any Git change
  ([values-content-architecture.md](../design/support-boundary/values-content-architecture.md)).

## What a refusal looks like

Every refusal names the file or object, says what conflicts, and gives the fix. The `GitTarget`
reports it as `GitPathAccepted` `False` and `Stalled`, with the message, until the fix lands. The
refusals of the folder rule, after #532:

| Refusal | Example message | Fix |
| --- | --- | --- |
| YAML that holds no manifest | `deployments/dev.yaml: holds no Kubernetes object; remove it, or name it in spec.ignoredFiles` | Remove the file, or list it |
| A file of an unknown type | `deploy.sh: not a manifest, chart or known file; remove it, or name it in spec.ignoredFiles` | Remove the file, or list it |
| A `.jsonnet` file | `app.jsonnet: Argo CD evaluates Jsonnet, which the operator cannot model; remove it, or name it in spec.ignoredFiles` | Move it out of the folder, or list it |
| A second copy, in an ignored file | `Pod default/pod-x is declared in legacy-old.yaml, which spec.ignoredFiles names; remove the pattern so the operator owns the file, or leave the object out with the WatchRule's objectSelector` | One of the two |
| A second copy, in a chart | `CustomResourceDefinition widgets.example.com is declared in chart/crds/widgets.yaml, inside chart chart/; leave it out with the WatchRule's objectSelector` | Leave the object out |
| A chart at the folder root | `Chart.yaml: Argo CD renders this folder as a Helm chart; point the GitTarget at a folder beside the chart` | Change `spec.path` |
| A write into a chart | `chart/templates/api.yaml: inside chart chart/, which the operator never writes` | Leave the object out with the `objectSelector` |
| A pattern over a written path | `default/pods/pod-x.yaml: the operator writes this path, and spec.ignoredFiles entry "default/" hides it` | Narrow the pattern |

Today the message for YAML that holds no manifest is `YAML is not a Kubernetes manifest`, which
names no fix. #532 gives every refusal of the folder rule its fix, and a test walks every refusal
kind and fails on one without it.

## How we will know it works

- **The corpus.** Every folder of the layout corpus
  ([support-today.md](../../test/fixtures/gitops-layouts/support-today.md)) is accepted on its first
  scan, or refused with a fix in the message. The two example repositories in
  [specific-examples](../../test/fixtures/layout-corpus/specific-examples/README.md) are scanned the
  same way.
- **Refusals by reason.** `resource_condition{kind="GitTarget",type="Stalled",status="True"}`
  counts stalled `GitTarget`s by reason, `UnsupportedContent` among them
  ([interpreting metrics](../interpreting-metrics.md)). A refusal a team cannot fix from its message
  is a bug.
- **Interruptions.** `git_commit_windows_total` by `close_reason`: `reaches`, `reach_unknown`,
  `plan_fallback` and `foreign_commit` are windows closed early by the careful answer. Their share of
  all closes says how often unrelated work is interrupted.
- **Time to a first capture.** Nothing measures it yet: from a `GitTarget`'s creation to its first
  commit. It is the clearest signal of whether adoption works, and is in the backlog.
