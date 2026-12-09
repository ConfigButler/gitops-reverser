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
answer, and the two careful answers cost different things:

- **A window closed early** costs time. The change in it is accepted and committed sooner, with
  its author, and nothing is lost.
- **A refused write** costs the change. Nothing is committed for it: the live edit stays in the
  cluster, unsaved, until something applies Git over it, which `spec.onRefusal: Reapply` asks the
  applier to do ([reverting a refused edit](../configuration.md#reverting-a-refused-edit-speconrefusal)).
  The `GitTarget` reports it as `GitPathAccepted` `False` with the message, and
  `git_commit_failures_total{reason="refused"}` counts each refused window. A refused write holds
  back its own window or resync, and while a type's first resync is refused, live edits of that type
  wait for it; other types go on (R10). A refusal of the folder itself, such as a foreign file, or a
  render divergence anywhere, holds back every write until it is fixed.

Two things it does not promise:

- **It does not see what a template renders.** A Helm template with `{{`, a Jsonnet file, a config
  management plugin: their output is known only once something renders them, which the operator
  does not do yet.
- **It does not decide ownership between tools.** An object a Helm release installs is owned by
  that release. Watching it and writing it to Git as a plain manifest gives it a second owner. The
  `WatchRule` decides what is watched, and it is the platform team's job to leave such objects out.
  This is a known exception the operator does not handle now: it reads charts, and it does not
  reverse them. Judging ownership from the live object is in the backlog, as a step toward Helm,
  not as Helm support, which is not expected soon.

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

  The folder is accepted with no commit to it. Markdown, a `LICENSE` or a `.gitignore` needs no
  line: default patterns, read before the list, ignore them (R12). The operator's first commit holds
  what it mirrors, with the bootstrap files the folder lacks: `README.md`, and `.sops.yaml` when the
  `GitTarget` encrypts.

### R2. A folder holds manifests beside a Helm chart

`apps/shop` holds manifests and `chart/`, a chart a `HelmRelease` elsewhere installs.

- **Today:** the folder is refused: `Chart.yaml` and `values.yaml` as YAML that is not a manifest,
  each template with `{{` as invalid YAML, `_helpers.tpl` as a foreign file.
- **After #532:** the folder is accepted with no line in `spec.ignoredFiles`, and a `chart/` line
  would change nothing. The operator never writes or places anything under `chart/`. It scans the
  chart for the report: which templates are static (no `{{`), which objects its CRDs and static
  templates declare, the values it sets, and whether it has a schema. A chart file that does not
  parse is a diagnostic in the report, not a refusal.
- **What chart membership does not decide:** whether anything installs the chart, who owns its
  objects, or whether the folder builds. Writing one of its objects to Git adds no refusal of its
  own. Whether the folder builds is the applier's: if Flux applies `apps/shop` as a plain folder, its
  generated build reads every YAML file under it, `chart/Chart.yaml` and the templates included, and
  fails, whatever the operator does. The shape that works is a `kustomization.yaml` in `apps/shop`
  that lists the manifests and leaves the chart out:

  ```yaml
  apiVersion: kustomize.config.k8s.io/v1beta1
  kind: Kustomization
  resources:
    - deployment.yaml
    - service.yaml
  ```

  Flux builds that kustomization instead of generating one, and the operator writes a new manifest
  into it.
- **The exception the team handles:** if the `WatchRule` watches objects the release installs, the
  operator writes them as plain manifests, and Helm and the folder's applier both claim them. The
  operator does not detect this now. Leave the release's objects out with the `objectSelector`, for
  example by the `app.kubernetes.io/managed-by: Helm` label most charts set.
- **Later, maybe:** the operator judges from the live object whether a Helm release owns it, and
  reports a watched one. Writing back through the chart is not expected soon.

### R3. A folder Argo CD applies holds JSON manifests

`apps/web` is an Argo CD directory source holding `deployment.json`.

- **Today:** refused as a foreign file.
- **After #532:** still refused, with the fix in the message: remove it, which rewriting it as YAML
  does, or name it in `spec.ignoredFiles`. Refusing it keeps JSON support an addition that breaks nobody.
- **Later:** `deployment.json` is a manifest. An edit of the Deployment in the cluster is
  written back into `deployment.json`, as JSON, with its key order and indent. A new object beside
  it is written as YAML.

### R4. An object is already declared in a file the operator does not manage

`legacy-old.yaml` declares Pod `default/pod-x`, and `spec.ignoredFiles` holds `legacy-*.yaml`. The
cluster runs the Pod, and a `WatchRule` watches it.

- **Today:** at the first resync, or the next time the object changes, the operator writes
  `default/pods/pod-x.yaml`. The folder now declares the Pod twice,
  kustomize refuses the build, and Flux stops applying the whole folder. Deleting the object does
  not help: Flux recreates it from the other file.
- **After #532:** the first resync of Pods finds it: a resync plans every watched object of its
  type from the cluster, and this one is declared in an ignored file. The write
  is refused before any byte is written, naming both files, and the `GitTarget` says how to fix it
  ([what a refusal looks like](#what-a-refusal-looks-like)). So the conflict shows when the team
  adopts the folder, not weeks later when someone edits the Pod. Other types are not held back
  (R10).
- **Keeping a manifest by hand** takes the `objectSelector` and `spec.ignoredFiles` together (R9).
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

### R9. Keep a manifest by hand

The team keeps ConfigMap `shop/feature-flags` in `feature-flags.yaml` and edits it by hand. The
`WatchRule` mirrors ConfigMaps labeled `mirror: "true"`, and `feature-flags` has no such label. The
`GitTarget` runs `spec.prune.mode: Always`.

- **Without `spec.ignoredFiles`:** `feature-flags.yaml` holds a manifest, so it is managed. The first
  resync of ConfigMaps selects only the labeled ones, finds no selected object for
  `feature-flags`, and removes its document: prune mode `Always` removes a managed document whose
  object the selector does not match. The team's file is gone in the operator's first commit.
- **With `feature-flags.yaml` in `spec.ignoredFiles`:** the file is never managed, so no resync
  removes it, and the object is never watched, so nothing is written or refused. This is the
  supported way to keep a manifest by hand: leave the object out, and the file.
- **With the pattern and without the `objectSelector`:** the object is still watched, and its first
  resync is refused as a second copy, naming `feature-flags.yaml` (R4).
- **Under the default prune mode, `OnEvent`,** a resync removes nothing, so the file survives
  without the pattern. It is still managed, though: if the object ever gains the label and later
  loses it, the operator mirrors that as a delete and removes the file. Name it in
  `spec.ignoredFiles` either way.
- **The extra work this brings:** two settings for one intent, in two objects (the `WatchRule` and
  the `GitTarget`). A single setting for "this object and its file are the team's" would be simpler
  to explain, and is worth having once the two settings show up in practice.

### R10. Adoption finds a conflict in one type

A new `GitTarget` for `apps/shop` watches ConfigMaps, Deployments and Services. `spec.ignoredFiles`
holds `legacy/`, and `legacy/api-service.yaml` declares Service `shop/api`, which the cluster runs.

What happens, in the order the operator works:

1. The resync of ConfigMaps commits: every ConfigMap of the folder is in Git.
2. The resync of Deployments commits.
3. The resync of Services plans a create of `shop/api`, and the second-copy check refuses that
   resync. Nothing of it is committed. `GitPathAccepted` turns `False`, naming the Service,
   `legacy/api-service.yaml` and the fix.

The order of the resyncs is not fixed. Had the Services resynced first, the refusal would have come
first and the other two would still have committed.

- **What the team sees:** a `GitTarget` that is half adopted. Git holds the ConfigMaps and
  Deployments; it holds no Service; the condition says why. Live edits of ConfigMaps and
  Deployments are committed as usual, with their authors.
- **Today, before #532:** live capture waits for the whole `GitTarget`: a ConfigMap edit is held
  until the Services resync, and held longer than 10 minutes it is dropped for a fresh snapshot,
  which commits the change without its author. #532 makes the wait per type.
- **The extra work this brings:** the team decides who owns `shop/api`. Either it removes `legacy/`
  from `spec.ignoredFiles` and the operator owns the file, or it leaves the Service out with the
  `objectSelector` and keeps the file. Then the next resync of Services commits and clears the
  refusal. Until then, Services are not mirrored: a live edit of a Service is held, and dropped for a
  fresh snapshot after 10 minutes. A team that expected all or nothing finds a first commit that
  holds part of the folder.
- **Why not all or nothing:** a first run that commits only once every type is clean needs a barrier
  across the `GitTarget`'s types, which the worker does not have: each type is listed, resynced and
  committed on its own. It also needs an answer for a type that cannot be read at all, such as a
  CRD the cluster does not serve yet: hold every other type for it, or give up the guarantee. It is
  not planned. The simpler promise holds instead: no conflicting write is ever committed, each
  refusal names the type a resync clears, and nobody else's edit waits for it.

### R11. The operator restarts, and one list is big

The `GitTarget` watches ConfigMaps, Deployments and Secrets, and the namespace holds 5,000 Secrets.
The operator restarts, and every type lists its objects again. The Secrets take minutes; the others
take seconds. Meanwhile Alice edits a Deployment.

- **Today:** every type's live edits wait until the last list, the Secrets, has been resynced.
  Alice's edit is held. If the Secrets take longer than 10 minutes, it is dropped, and a fresh
  snapshot commits the Deployment without her name.
- **After #532:** Alice's edit waits only for the Deployments' own resync, seconds after the
  restart, and is committed with her name, unless that resync's snapshot already holds her change,
  in which case the snapshot's commit carries it without her name. Only an edit of a Secret waits
  for the Secrets. A save she asks for waits for every type, Secrets included: until then it fails,
  since it cannot yet say it holds every edit she made.
- **What still stops everything:** a render divergence, a rendered token whose live value differs,
  found in any type. That fails the whole `GitTarget` at once, as today: the folder no longer
  renders what the cluster runs, and no write is trusted until a fresh measurement of every type.

### R12. A team manages what the defaults ignore

`apps/site` holds manifests, `LICENSE`, `docs/guide.md` and `docs/faq.md`. A later feature of the
operator, or a team's own `configMapGenerator`, wants the Markdown as a website's ConfigMap.

- **After #532:** default patterns are read before `spec.ignoredFiles`: `*.md`, `*.markdown`,
  `LICENSE`, `COPYING`, `NOTICE`, `.gitignore`, `.gitattributes`, `.gitkeep` and similar. The folder
  is accepted with no line, and the operator never reads those files. The operator's own
  `README.md`, `.sops.yaml` and `kustomization.yaml` are never ignored, whatever the patterns say.
- **Taking a default back:** a later line overrides an earlier one, as in any `.gitignore`. To take
  one file back, name it:

  ```yaml
  spec:
    path: apps/site
    ignoredFiles:
      - "!docs/guide.md"
  ```

  `docs/guide.md` is then read like any other file of the folder. `!*.md` takes every Markdown file
  back at once; then a Markdown file nothing reads is a file of no known type, and refuses the
  folder, naming it.
- **A team's `configMapGenerator` needs no line (#533):** a file a generator reads is a
  [generator input](../spec/gittarget-folder-rule.md#generator-inputs), whose role is decided before
  the patterns. A generator that reads `docs/guide.md` is accepted as it stands, `docs/faq.md`
  stays ignored, and a live edit of the website's `guide.md` key rewrites `docs/guide.md`. An input
  under a folder `spec.ignoredFiles` names is read by its path, and a line naming an input changes
  nothing.
- **What a build that reads an ignored file sees:** a build that reads such a file as a resource or
  a patch refuses the folder, naming the pattern; a file a generator reads is the exception above.
- **Why defaults, and not a schema default on the field:** a schema default is replaced when the
  field is set, so a team adding `scripts/` would suddenly find its other Markdown refused. An entry
  that repeats a default is harmless.

## What a refusal looks like

Every refusal names the file or object, says what conflicts, and gives the fix. The `GitTarget`
reports it as `GitPathAccepted` `False` and `Stalled`, with the message, until the fix lands. The
refusals of the folder rule, after #532:

| Refusal | Example message | Fix |
| --- | --- | --- |
| YAML with no recognized role | `deployments/dev.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles` | Remove the file, or list it |
| A file of an unknown type, `.json` and `.jsonnet` included | `foreign file deploy.sh is not a managed manifest; remove it or name it in spec.ignoredFiles` | Remove the file, or list it |
| Markdown a `!*.md` entry took back | `foreign file docs/faq.md is not a managed manifest; remove it or name it in spec.ignoredFiles` | Remove the entry: a file a generator reads needs none (R12) |
| A build that reads, as a resource or a patch, a file a pattern ignores | `build . reads legacy/cm.yaml, which spec.ignoredFiles entry "legacy/" excludes: an ignored file is never read` | Narrow the pattern |
| A second copy, in an ignored file | `Pod default/pod-x is declared in legacy-old.yaml, which spec.ignoredFiles entry "legacy-*.yaml" ignores; writing it to default/pods/pod-x.yaml would put a second copy in the folder's build: remove the pattern so the operator owns the file, or leave the object out with the WatchRule's objectSelector` | One of the two |
| A second copy, in an ignored JSON file | `ConfigMap shop/settings is declared in settings.json, which spec.ignoredFiles entry "*.json" ignores; writing it to shop/configmaps/settings.yaml would put a second copy in the folder's build: the operator does not manage JSON yet: rewrite the file as YAML, or leave the object out with the WatchRule's objectSelector` | One of the two |
| A chart at the folder root | `the GitTarget path is a Helm chart, or inside one: Argo CD renders a chart's path as Helm, so manifests the operator writes there would never be applied; point spec.path at a folder beside the chart` | Change `spec.path` |
| A write into a chart | `planned write path "chart/templates/api.yaml" is inside the Helm chart chart, which the operator never writes; leave the object out with the WatchRule's objectSelector` | Leave the object out with the `objectSelector` |
| A pattern over a written path | `spec.ignoredFiles pattern "default/" shadows the managed write path default/pods/pod-x.yaml; the operator would be blind to its own file. Remove the pattern or move the resource out of its match` | Narrow the pattern |

A second copy is published with reason `WriteBoundaryRefused`, a file the folder may not hold with
`UnsupportedContent`. Every message names its fix: a test raises each refusal kind of the folder
rule and fails on one without it.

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
