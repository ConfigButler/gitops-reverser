# The onboarding CLI: discover, generate, edit, check

> **design**: built. Index: [`../INDEX.md`](../INDEX.md)
>
> Status, 2026-12-09. Built in three stacked pull requests, #535 (parts 1 and 2), #536 (part 3)
> and #538 (parts 4 to 6); [order of work](#order-of-work) says where the build departs from this
> design. The needs it serves are [the onboarding use cases](../future/onboarding-use-cases.md) O1
> to O5. [`cmd/manifest-analyzer/README.md`](../../cmd/manifest-analyzer/README.md) walks the
> steps as built.

**Help a team choose a folder, create a `GitTarget` and the `WatchRule`s that fill it, and check
its configuration before applying it. Explain what the repository tells us, suggest exclusions for
review, and identify the decisions and checks that remain.**

`manifest-analyzer` does a part of this today, for a person who already has a folder in mind and
no `GitTarget` yet. It becomes four steps, each usable on its own, and a guided setup that walks a
person through all of them:

| Step | Use case | Command |
| --- | --- | --- |
| Guided | all, as a conversation | `manifest-analyzer init <repo>` |
| Discover | O1, find a starting point | `manifest-analyzer scan-repo <repo>` |
| Generate | O2, create my first target; O3, decide what to leave alone | `manifest-analyzer new-target --path <folder> ... <repo>` |
| Edit | O3 | the team edits the printed manifests |
| Check | O4, check my choices; O5, know what switching it on will do | `manifest-analyzer check --gittarget <file> <repo>`, with `--kubeconfig` for the estimate |

Each step is an operation that returns a structured result: the text a person reads, the JSON a
tool reads and the guided setup's questions are three views of it. The shared scanner,
[the dependency graph](../spec/dependency-graph-on-the-write-path.md) and the type registry answer
the operations, the same code the operator runs on its write path.

## What the CLI gets wrong today

Measured on main after #533, with a folder holding manifests, a `kustomization.yaml` with a
`configMapGenerator`, `scripts/deploy.sh`, `notes.txt`, `values-dev.yaml` and a `.sops.yaml`.

| Gap | What a team sees |
| --- | --- |
| No way to pass `spec.ignoredFiles` | The folder is reported as refused with no line, and there is no way to try `scripts/` before creating the `GitTarget`. The CLI applies only the default patterns. |
| `scan-folder` uses `DefaultAllowlist`, the writer `WriterAllowlist` | A folder with a `.sops.yaml`, which the operator writes into every folder it encrypts, is refused as "YAML with no recognized role; remove it, or name it in spec.ignoredFiles". Both halves of that advice are wrong: the file is the operator's and is never ignorable. |
| `scan-repo` text names one issue kind per candidate | `foreign-file`, with no file. Only `scan-folder` says which. |
| Candidates come from the scan's own walk | `reachedResourceFilesFrom` and the scan's generator parse duplicate the graph. The scan cannot say which Flux `Kustomization` or Argo CD `Application` applies a folder, and so cannot see a transform one injects (`targetNamespace`, `postBuild`); the July design lists that `refused-out-of-band` row as not detected. |
| No `GitTarget`, no `WatchRule`, no suggestion | Every refusal names its fix, but a team writes both objects by hand, and finding the lines that adopt a folder takes one try per refusal. |
| No estimate | The plan a scan prints is empty, because it has no cluster state; a team that turns on `spec.prune.mode: Always` first sees its deletions in a commit. |
| No user guide | `cmd/manifest-analyzer/` has no README; `depgraph-explorer` does. |

## The cluster is the truth: what that asks of onboarding

The direction GitOps Reverser is built for: under `spec.prune.mode: Always`, the folder is exactly
what runs. Every manifest in it is a watched object, a manifest whose object is gone is removed,
and nothing is kept there by hand. A plain folder of manifests fits it best. These facts about the
operator decide what onboarding has to do for it.

1. **The sweep covers what a rule's collection selects, and nothing else.** The resync sweep is
   scoped to the type and namespace it resynced (`resyncPlan` in
   [resync_flush.go](../../internal/git/resync_flush.go)). Within that collection, a document whose
   object the rule's `objectSelector` does not match is removed under `Always`, like one whose
   object is gone. Outside it, a manifest of a type, or in a namespace, that no rule watches is
   kept: [the deletion policy](../configuration.md#deletion-policy-specprunemode) keeps a typo in a
   rule from deleting a folder. Onboarding keeps that safety in the operator, and `check` reports
   which of the three answers each manifest gets ([coverage](#coverage-three-answers)).
2. **A rule watches every object of its types in its namespace.** `resources: [deployments]`
   mirrors every Deployment in the namespace, the folder's and any other. Where a namespace holds one
   team's application, that is what the team wants; where `apps/shop` shares it with `billing`,
   the rule imports `billing` into `apps/shop`.
3. **A kustomize folder mirrors only what it renders.** The sweep leaves a document the build does
   not render alone, and a base outside the folder is read-only. A full mirror is possible in a
   plain folder, and, for what the build renders, in a kustomize folder without external bases,
   other owners or a transform an applier injects. Discovery says which, and says "unknown" where
   it cannot tell.
4. **The first resync under `Always` removes every manifest whose object the cluster lacks**,
   including one Flux has not applied yet. That is the commit a team should see first (O5).
5. **A `WatchRule` needs the cluster's names.** It names plural resources (`configmaps`); a
   manifest names a kind (`ConfigMap`). The plural of a custom type is its CRD's to say, and
   whether the cluster serves it is the cluster's.

### When keeping in sync is the best way

`Always` is the best way to hold a folder when four things are true. The CLI presents it as the
best way when they are, and says which is missing or unknown when they are not:

| Circumstance | How the CLI knows |
| --- | --- |
| The folder can be a full mirror | `check` and discovery: a plain folder, or a kustomize folder that renders every manifest it holds, with no external base, other owner or injected transform; otherwise missing, or unknown. Offline, `check` reads the builds and the appliers from the repository; objects another applier owns are the cluster's to say, and stay in "what remains" |
| Every manifest is covered, and the rules watch only what the team means | `check`: every manifest selected, every kind resolved; the scope of each rule shown, with the objects it would add beyond the folder when the cluster is given |
| The removals of a first sync under `Always` have been reviewed | The person, after an estimate of that sync **under `Always`**, whatever mode the file sets; without the cluster, not known, and the CLI names the preview branch as the other way to see it |
| Nothing in the folder is kept by hand in Git alone | The person |

Two of the four are judgments only the team makes: counts from an estimate establish neither. The
CLI keeps no state between runs, so a confirmation lives in one guided session and is asked again
in the next; `check`, which asks nothing, reports both as "for you to confirm".

The API default of `spec.prune.mode` stays `OnEvent` (decided 2026-12-09). The advice belongs
where a person chooses, with its circumstances and its risk in front of them; a `GitTarget`
written by hand, or by a tool that never showed them, stays on the answer that removes nothing by
inference. Switching later is one field.

Not changed here, and worth deciding on its own: whether the operator should report a manifest no
rule covers, as it reports retained documents in `status.retention`. Deleting one is not proposed:
it would turn a narrowed rule into a deleted folder, which is the failure the deletion policy
exists to prevent.

## Coverage: three answers

For each manifest in the folder, and each object the folder renders, `check` answers which rule,
if any, covers it:

| Answer | Under `OnEvent` | Under `Always` |
| --- | --- | --- |
| **In a watched collection, labels match:** a rule watches its type and namespace, and the manifest's labels match its selector | Mirrored | Mirrored; its document may be removed when the live object is gone |
| **In a watched collection, labels do not match:** a rule watches its type and namespace, and the manifest's labels do not match its selector | Kept | Its document may be removed, if the live object is not in the selected collection |
| **Outside every rule:** no rule watches its type, or its namespace | Kept, never updated | Kept, never updated |

**Offline, coverage is a fact about labels in Git, not about the sync.** The operator selects
by the live object's labels, which can differ from the manifest's: a manifest labeled
`team: billing` whose live object says `team: shop` is selected by a `team=shop` rule, and its
document stays. So offline `check` says "may be removed", and only an estimate from a complete
live snapshot gives the action. Rule coverage alone never decides it either: the sweep leaves a
document the folder does not render, or whose object another applier owns, alone, and `check` says
so per manifest.

A fourth answer covers missing evidence: **unknown**, when a kind has no resource name from the
sources the run has, a manifest has no namespace and its folder sets none, or a rule that would
watch it names no namespace, in a file whose `GitTarget` names none either. A configuration error
is not unknown: a selector that does not parse refuses the whole rule in the cluster, and fails
`check` as invalid configuration. Narrowing what a team watches moves manifests from the first row
to the second, so `check` shows that move on every run, and under `Always` names the documents
that may go.

## The front door: a guided setup

`manifest-analyzer init` holds the conversation a project generator holds (`npm init`,
`dotnet new`): one question at a time, each with a default to accept, and an explanation where a
choice has a consequence. It asks the operations for its answers, so it adds no logic of its own.
Scope and exclusions come before the pruning advice, since the advice depends on both. Schematic,
in the order it asks:

```text
$ manifest-analyzer init ~/src/team-repo

GitOps Reverser saves the changes made through the Kubernetes API into this repository.
The API is where you edit; Git follows it.

? Which folder should it write?            (type to filter)
  > apps/shop       plain folder; applied by Flux Kustomization flux-system/shop
    apps/web        kustomize overlay; 1 blocker
    infra/ingress   plain folder; no applier found in this repository
? Name of the GitTarget: shop
? Namespace it lives in: team-a
? GitBranch the platform team gave you (namespace/name): platform/main
? KubeProvider the platform team gave you (namespace/name): gitops-reverser/local

? Files to leave alone (no reader was found in this repository)
  [x] /scripts/          a script folder: 2 files today, and files added later
  [x] /values-dev.yaml   YAML with no recognized role: 1 file

? What it watches in team-a: ConfigMaps, Deployments, Services, every type the folder holds.
  A rule watches every object of its types in the namespace, not only the folder's.
  This run cannot see the cluster, so how many objects that adds is unknown.
  > every object of these types in team-a
    only objects with a label you name
  1 Widget (example.com/v1) has no known resource name: it stays unknown until you run
  with --kubeconfig, or add it by hand.

  Keeping the folder in sync with the cluster
  The best way to hold a folder, when it fits. The folder then holds exactly what runs: a
  manifest whose object is deleted is removed, and so is one whose object the cluster does not
  have when GitOps Reverser starts. Removed files stay in Git's history.
    [x] apps/shop is a plain folder: it can be a full mirror
    [?] every manifest is covered: the Widget is unknown
    [ ] the removals of a first sync have been reviewed: this run cannot see the cluster.
        Run check with --kubeconfig, or point a first GitTarget at a branch nothing deploys
    [?] nothing in it is kept by hand: only you know
  Until every box is checked, keep the default, which removes nothing by inference.
? Keep apps/shop fully in sync with the cluster? (y/N)

? Write the GitTarget and WatchRule to: ~/onboarding/shop.yaml
  Rescanned with your answers: folder checks pass for this checkout.

Wrote ~/onboarding/shop.yaml (an incomplete draft: 1 kind unknown). The same setup as one command:
  manifest-analyzer new-target --path apps/shop --name shop --namespace team-a \
    --branch platform/main --provider gitops-reverser/local \
    --suggest=false --ignore /scripts/ --ignore /values-dev.yaml \
    --out ~/onboarding/shop.yaml ~/src/team-repo
Next: manifest-analyzer check --gittarget ~/onboarding/shop.yaml ~/src/team-repo
```

The rules it keeps:

- **The advice, at the question, with its circumstances**, each checked, missing or unknown
  ([when keeping in sync is the best way](#when-keeping-in-sync-is-the-best-way)). With
  `--kubeconfig`, the review line carries the estimate under `Always`, and the person reviews its
  removals file by file before confirming.
- **Recommended only where it fits.** Enter chooses `Always` only when every circumstance the CLI
  can check holds and the person confirms the two it cannot; otherwise Enter keeps the default,
  and the text says what is missing. `--yes`, which accepts every default without a person
  reading, never chooses `Always`: it takes `spec.prune.mode` from `--prune`, and without it
  leaves the field out.
- **Rescan before writing.** The folder is scanned again with the accepted exclusions and the chosen
  rules, and the result is shown before the file is written. If it changes a finding the pruning
  answer rested on, the changed findings are shown and an `Always` answer is asked again before
  saving.
- **Scriptable.** Every question has a flag, the conversation ends by printing the shell-quoted
  command that gives the same answers, output destination included, and without a terminal there
  is no conversation: the subcommand behaves as `new-target`, and a missing answer is an error
  naming its flag.
- **One file written, after the final review.** Canceling at any question writes nothing. The
  destination is validated: it may not lie inside `spec.path` (a `GitTarget` manifest there would be
  a manifest the operator manages), which a default of the current directory can, when the
  person runs it from inside the folder or `spec.path` is `"."`. An existing file is overwritten
  only after a question.

## Discover: find a starting point

For O1, `scan-repo` lists the candidate folders, as today, and gives each:

- **who applies it:** the Flux `Kustomization`s and Argo CD `Application`s in the repository whose
  path is the folder, or holds it;
- **what it depends on:** the bases and other folders its build reads, and the files of other
  folders its generators read;
- **whether it can be a mirror:** yes, no, or unknown, by the conditions in
  [when keeping in sync is the best way](#when-keeping-in-sync-is-the-best-way);
- **its blockers,** every refusal by file with its fix, and how many of them exclusions would
  clear;
- **its uncertainty:** what the repository could not tell. An applier whose source is another
  repository, a transform an applier injects (`targetNamespace`, `postBuild`), a build that fails.

It ranks nothing. A candidate no applier in the repository applies is kept and marked: its applier
may be defined elsewhere.

## Generate: create my first target

For O2 and O3:

```bash
manifest-analyzer new-target --path apps/shop \
  --name shop --namespace team-a \
  --branch platform/main --provider gitops-reverser/local \
  ~/src/team-repo > onboarding.yaml
```

The handoff is the one [team onboarding](../team-onboarding.md#5-team-choose-the-folder) describes:
the platform team supplies the `GitBranch` and the `KubeProvider`, the team chooses the name and
the folder. The CLI requires those inputs and invents none of them.

- `--prune` is the team's choice; without it the field is left out, the default, `OnEvent`,
  applies, and a comment lists the circumstances under which `Always` is the better choice, as far
  as the repository shows them.
- `--ignore LINE` adds a line of the team's own; `--suggest=false` leaves the suggestions out, so a
  script names exactly the lines it wants.
- `--selector KEY=VALUE` narrows every generated rule with an `objectSelector` the team names. The
  CLI never infers one from the labels it sees: a few observed labels say nothing about what the
  team means to select.
- `--out FILE` writes the result instead of printing it, with the destination validated as in the
  guided setup.

The folder is scanned again with the result before it is printed, and the result says what that
scan found. There are two outcomes, and the output says which:

- **A complete configuration:** a `GitTarget` and a `WatchRule` with every required field, every
  manifest of the folder covered, and the folder checks passing for this checkout.
- **An incomplete draft, with the inputs it still needs:** a kind with no resource name, a
  manifest whose namespace is unknown, a refusal no exclusion clears. A folder whose manifests are
  all of unresolved kinds or cluster-scoped, or that holds none yet, has no rule to generate: the
  draft holds the `GitTarget` and says what the `WatchRule` needs, and never prints an empty one,
  which the API refuses.

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: shop
  namespace: team-a
spec:
  gitBranchRef: {name: main, namespace: platform}
  kubeProviderRef: {name: local, namespace: gitops-reverser}
  path: apps/shop
  ignoredFiles:
    # A file GitOps Reverser cannot manage; no reader was found in this repository.
    # Matches today: scripts/deploy.sh, scripts/seed.sh. Also matches files added later.
    - /scripts/
    # YAML with no recognized role; no reader was found in this repository.
    # Matches today: values-dev.yaml.
    - /values-dev.yaml
---
apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: shop
  namespace: team-a
spec:
  gitTargetRef: {name: shop}
  rules:
    # The types the folder holds in team-a. A rule watches every object of its types in the
    # namespace, not only the folder's: 4 ConfigMaps and 1 Service here.
    - apiGroups: [""]
      resources: [configmaps, services]
    # 2 Deployments here.
    - apiGroups: [apps]
      resources: [deployments]
# Incomplete draft: 1 Widget (example.com/v1) in team-a has no known resource name. Run with
# --kubeconfig or --api-resources, or add its rule by hand.
# Next steps:
# - The KubeProvider's spec.allowedGitTargets must admit this GitTarget for team-a.
# - Flux Kustomization flux-system/shop applies apps/shop. To let GitOps Reverser coordinate
#   with it, add a FluxClaim and spec.applierClaimRef: see bi-directional GitOps with Flux.
# - Keeping apps/shop in sync (spec.prune.mode: Always) is the best way when: ...
```

The comments are the explanation, so they stay with the lines through the team's edits, and
`check` reads the file as it is. The JSON and YAML reports carry the same content as data
(`suggestedIgnoredFiles`, each with its line, its reason and its matches; the outcome and its
missing inputs) for a tool that builds its own draft.

### The `WatchRule`

- **It covers what the folder holds**, by exact name: every type of the objects the folder renders
  (its documents in a plain folder, the build's output in a kustomize folder, generated
  ConfigMaps included). It never writes `"*"`.
- **Its scope is stated.** A rule watches every object of its types in its namespace. The comment
  says so; with `--kubeconfig`, it also counts the objects the rule would add beyond the folder
  ("and 3 Deployments the folder does not hold"); without it, that count is unknown.
- **Explicit groups, one item per namespace and group.** An omitted `apiGroups` holds only while
  every name is served by one group, which a custom API can break; explicit groups say what the
  team gets. The `GitTarget`'s own namespace needs no `sourceNamespace`; every other one does, and
  the next steps name the grant the platform team adds on the `KubeProvider`.
- **What a `WatchRule` cannot hold is named.** A cluster-scoped type goes to a `ClusterWatchRule`,
  in the next steps. A manifest with no namespace, in a folder that sets none, is unknown: the
  applier decides its namespace.
- **It is a floor.** The folder shows what Git holds today, not everything the team wants
  mirrored; the next steps say so.

### Resource names, and where they came from

A kind is resolved from four sources, and each answer keeps its source, because they establish
different things:

| Answer | From | Establishes |
| --- | --- | --- |
| **Known name** | a CRD the repository holds (`spec.names.plural`, scope), or a built-in table of the standard types recorded from a cluster's discovery and kept to the groups a plain API server serves | the plural and the scope; nothing about the connected cluster |
| **Served** | the cluster's discovery (`--kubeconfig`) | the connected cluster serves it, with these verbs, now |
| **Served when captured** | a discovery dump from `--mode discovery` (`--api-resources FILE`) | the cluster it came from served it, when the dump was taken; nothing about another cluster, or now |
| **Not served** | the same discovery, complete for that group | the cluster does not serve it: a rule for it fails until its CRD is installed |
| **Unknown** | discovery failed for its group, or no source names it | nothing: the kind is reported, never guessed |

Offline knowledge never marks a type served. The registry the operator uses
(`NewSnapshotRegistry`) assumes the verbs a test fixture omits, so the CLI builds served answers
only from discovery it read, and keeps known names in a table of its own.

The table is `internal/onboarding/builtin_types.json`. `hack/builtintypes` records it from the e2e
cluster's `--mode discovery` output: it keeps the groups client-go's scheme registers, plus
`apiextensions.k8s.io` and `apiregistration.k8s.io`, and only types a `WatchRule` can name (no
subresource, `list` and `watch` served). A distribution's or an add-on's groups (`helm.cattle.io`,
`metrics.k8s.io`) stay out. A kind served in two versions is one row.

### What is suggested for exclusion, and what is not

A suggestion is one the team could have written from the refusal messages:

- **Only for a file the folder rule refuses** with "name it in `spec.ignoredFiles`" as a fix: a
  foreign file, a symlink, YAML with no recognized role. A refusal with another fix, such as a
  chart at the root, gets no line.
- **Only where no reader was found in the analyzed repository.** A file a build, a generator or a
  release reads would refuse that build once excluded (a generator input is never excluded at
  all), so its refusal stays, with its message. A script, or a deployer in another repository, may
  still read a file the repository shows no reader for; the reason says what was checked.
- **Never for a manifest.** A manifest's fate is the cluster's: it is covered by the generated
  rules, and under `Always` it goes when its object goes. Keeping one by hand takes an exclusion
  and an `objectSelector` together
  ([R9](../future/adopting-a-repository-use-cases.md#r9-keep-a-manifest-by-hand)), a choice the
  team makes about the folder and what it watches.
- **Anchored lines, with their scope stated.** A file gets its own line (`/values-dev.yaml`). A
  folder whose every file qualifies gets one line (`/scripts/`), and its comment says it also
  matches files added later: a reasonable choice for a folder of scripts, which the team can swap
  for one line per file.

The goal is a short list the team understands.

## Edit, then check my choices

For O4 and O5:

```bash
manifest-analyzer check --gittarget onboarding.yaml ~/src/team-repo
manifest-analyzer check --gittarget onboarding.yaml --ignore Makefile ~/src/team-repo
manifest-analyzer check --gittarget onboarding.yaml --kubeconfig ~/.kube/config ~/src/team-repo
```

`check` reads the file the team will apply, edited or written by hand: its `GitTarget`, and the
`WatchRule`s that name it. `--ignore LINE`, repeatable, adds a line for a quick try without editing
the file. It prints, in order:

1. **Each file's effective answer:** ignored by which line (the defaults included, negations and
   order applied), or read as what. A line that matches files but ignores none of them, because a
   later `!` line, a generator input or a file that is never ignorable wins, says so, and a line
   that matches nothing says so too. What a pattern matches and what is ignored differ.
2. **What the repository says about the folder:** the kustomize builds the operator makes of it,
   each with what it renders or why it fails, the files they read outside the folder, and the
   Flux `Kustomization`s and Argo CD `Application`s that apply it, each with the transforms it
   injects. One whose source is not known to be this repository may apply it, and says so.
3. **Coverage:** the [three answers](#coverage-three-answers), and unknown, per manifest and per
   object a build renders, with the rows that change meaning under the file's prune mode marked.
4. **The folder checks:** "Folder checks pass with these patterns for this checkout", or each
   remaining refusal with its file and its fix.
5. **Keeping in sync:** the four circumstances, each checked, missing, unknown or for the person to
   confirm, whatever `spec.prune.mode` the file sets. A file that sets `Always` while one is
   missing gets a warning naming it.
6. **What remains:** the uncertainty from discovery for this folder, and the checks the run did
   not make: the cluster checks when offline, named as not performed.

### The estimate of a first sync

With `--kubeconfig`, `check` estimates the first resync (O5), read-only, with the team's
credential, which the output names: it may read more or less than the `KubeProvider`'s. The first
version is an **object-level estimate**, and says so:

- **It runs under `Always`, and under the file's mode when that differs**, each labeled. An estimate
  under `OnEvent` shows no inferred removal, so it says nothing about switching.
- **Removals and changes are by file**, since they touch documents the folder already holds.
  **Additions are by object**, since where a new object lands is placement, decided at write time.
- **It applies the sweep as the operator does.** The selector filters the live objects listed,
  the desired set; it never filters which documents the sweep may remove, or a document the
  selector excludes would wrongly survive. The sweep's scope is the collection and what the folder
  renders. Objects another applier owns, which the operator's sweep leaves alone, are listed as not
  decided by the estimate until the operation the writer runs is shared with it, and stay
  undecided in the pruning advice too: the circumstance "removals reviewed" is not met while any
  removal is undecided.
- **Every list is complete, or the estimate is not given.** A failed or interrupted list, or a page
  that does not come, makes the estimate "incomplete" for that collection, never an empty desired
  set that reads as deletions. So does a failed discovery of a group a rule watches: the
  collections it hides are named, never read as none.
- **It reads the source cluster, or is withheld.** The kubeconfig names the cluster that holds the
  `KubeProvider`. Under `spec.inCluster` that is also the source cluster. Under `spec.secretRef`
  the source is another cluster, which `check` does not read: it gives no served types and no
  estimate, and says why.
- **A namespace-free folder is read as the writer reads it.** Under `serializeNamespace: false`, a
  document with no namespace belongs to the one source namespace that reaches the `GitTarget`.

The estimate holds for the checked tree, the file as written, the cluster at the moment of the
lists and the credential used. Any of them can change before the `GitTarget` is applied, and the
output says so.

### When `check` fails

| Finding | Exit |
| --- | --- |
| The file does not parse, holds no `GitTarget` or more than one, or holds a configuration error the API or the operator refuses: a field the schema rejects, a selector that does not parse, a `WatchRule` naming another `GitTarget`, `serializeNamespace: false` with more than one source namespace | fails (2) |
| A refusal remains in the folder checks | fails (1) |
| A kind is unknown, or a manifest is outside every rule or of unknown coverage | fails (1) under `--strict`; advice otherwise |
| `--kubeconfig` was given and a list, or the discovery of a group a rule watches, failed | fails (2): a check the person asked for did not run |
| The `KubeProvider` mirrors another cluster (`spec.secretRef`) | not a failure in itself: the served types and the estimate are listed as not performed, with why |
| Run offline | not a failure in itself: the cluster checks are listed as not performed, and every other row still applies |
| A circumstance for keeping in sync is missing | advice; a warning when the file sets `Always` |

The JSON and YAML reports carry each check with its status: `passed`, `failed`, `not performed`
or `unknown`. `scan-folder` keeps its exit codes for the tools that run it.

## How it is built

- **Operations, then views.** A package of onboarding operations (discover, generate, coverage,
  estimate) returns structured results and holds every decision. The text renderer, the JSON and
  YAML reports and the guided setup only present them. No UI dependency enters
  `pkg/manifestanalyzer` or the operations; only `cmd/manifest-analyzer` imports them.
- **The configuration is checked as the API server checks a create.** The CLI embeds the generated
  CRDs (`config/crd/bases`) and runs, for the `GitTarget` and each `WatchRule`: unknown fields
  (kubectl's default field validation is strict), defaulting, the OpenAPI schema and the CEL rules.
  A transition rule has no stored object to compare with, and does not run. The checks the
  operator makes beyond the schema (a selector that does not parse, `spec.path`, a rule naming
  another `GitTarget`) come from its own functions, or from a copy a test pins to them.
- **One scan, the writer's.** Every subcommand scans with `WriterAllowlist` and parses lines with
  `ParseIgnorePatterns`, so the denylist (`*`, `*.yaml`, ...) refuses in the CLI as it does in the
  cluster. `DefaultAllowlist` stays for the `analyze` mode's structural report.
  `pkg/manifestanalyzer`'s `ScanFolder` takes the lines, so the JSON a tool reads and the text a
  person reads come from one scan.
- **One planner, scoped as the sweep is.** The estimate runs the planner with the listed objects as
  desired state and the resync's scope (`BuildScopedPlan` with the collection, the selector and the
  rendered set), which `Scan`'s whole-folder plan does not have.
- **One graph.** Every subcommand builds the graph of the repository once (`depgraph.ReadDir`, the
  checkout reader `depgraph-explorer` uses too, then `New`) and asks it:

  | Question | Graph query | Replaces |
  | --- | --- | --- |
  | Which files does the folder's build read, and from where? | `ReadScope`, `ReadersOf` | `reachedResourceFilesFrom` |
  | Which files do its generators read? | `GeneratorInputsRun` | `AttachGeneratorInputs`' own parse |
  | Which objects does the folder render, of which types? | `TargetBuildObjects` | nothing: new, for coverage and the `WatchRule` |
  | Who applies the folder? | `AppliedBy`, `DeployerName` | nothing: new |
  | Does an applier transform what it applies? | the deployer's transform | the `refused-out-of-band` row, now detected |
  | Where is the graph blind? | `Gaps` | nothing: new |

  A deployer whose source is another repository is a gap, as on the write path; `--self-url` names
  the URLs that address this repository, as in `depgraph-explorer`. A transform a deployer injects
  that can change an object's namespace, name or labels (`targetNamespace`, `postBuild`,
  `patches`, `commonMetadata`, a name prefix or suffix, components; an Argo CD source's kustomize,
  Helm or plugin options) makes the coverage of what it applies unknown. An answer the graph
  cannot give is "unknown", never a weaker answer presented as a strong one.

  The folder checks take the folder's builds from the graph, as the writer does
  (`WithBuilds`), so an overlay over a base outside the folder renders as it does in the operator,
  and a build that reads a file the folder's lines ignore fails as it does there. A fresh build of
  the graph, measured before `check` relied on it (`TestMeasureGraph`, 16 cores): 79 ms for a
  generated tree of 98 files, 337 ms for 458, 1.44 s for 1,808; `check` as a whole takes 1.4 s on
  that largest tree, and 20 to 40 ms on each scenario of the layout corpus.
- **A leftover `.gittargetignore`** is listed as a file the operator no longer reads.
- **`cmd/manifest-analyzer/README.md`** walks the steps on an example repository, in the shape of
  the `depgraph-explorer` README.

### The terminal

| Responsibility | Library |
| --- | --- |
| Questions: selects with filtering, multiselects, inputs, confirmations, validation | [Huh](https://github.com/charmbracelet/huh), with its built-in theme |
| Subcommands, flags, help, shell completion | [Cobra](https://github.com/spf13/cobra), already in the module graph |
| Color | Lip Gloss, through Huh only |

- **Huh** gives the questions the guided setup needs without a terminal framework of our own, and
  an accessible mode that asks plain line prompts, for screen readers and for the tests. Its
  module path and version are pinned when it is added, and a test holds that the operator binary
  links none of it (`go list -deps ./cmd`).
- **Cobra** brings `init`, `check`, `new-target` and `scan-repo` as subcommands with completion.
  `--mode` stays, mapped onto the subcommands, because a tool outside this repository runs
  `manifest-analyzer --mode scan-repo --format json`
  ([the consumer contract](../finished/analyzer-consumer-contract-asks.md)).
- **Fang** (styled Cobra help) is left out while its own documentation calls it experimental.
- **Streams.** stdout carries the generated manifests or the report, and nothing else; questions,
  progress and explanations go to stderr. `NO_COLOR` and a terminal without color get plain text.
  Without a terminal on stdin, nothing is asked.
- **Tests.** The decisions are tested in the operations, without a terminal. A few tests drive the
  guided setup in accessible mode for navigation, cancellation and redirected output, and one small
  test drives the normal interactive path, since accessible mode does not exercise a select's
  keyboard navigation.

## Order of work

Three stacked pull requests carry the whole plan:

| Pull request | Parts | What it needs |
| --- | --- | --- |
| #535 | 1 and 2: the design, and a basic offline `check` | the repository |
| #536, on #535 | 3: the graph under `check` and `scan-repo` | the repository |
| #538, on #536 | 4, 5 and 6: `new-target`, the cluster answers and the estimate, Cobra subcommands and the guided setup, and the review of #536 | a cluster, a terminal, and the new dependency (Huh) |

`new-target` moved from #536 to #538, which was opened once #536 was frozen as its base. Every pull
request carries its tests and the documentation of what it ships: its sections of
`cmd/manifest-analyzer/README.md`, and the guides it changes.

1. **Built, #535.** The docs sweep, the use cases and this design.
2. **Built, #535.** A basic offline `check`, on the scanner alone, as `--mode check` until part 6 brings the
   subcommands. Coverage needs kind-to-resource names, so the part brings the offline half of type
   resolution: the built-in table and the CRDs the repository holds, each answer with its source.
   A kind neither names is unknown; nothing is pluralized by guess. Coverage of what a kustomize
   build renders is unknown until part 3a. The part is done when:
   - it parses one `GitTarget` and the `WatchRule`s that name it, and refuses a file with more than
     one `GitTarget`;
   - it fails on every configuration error it can decide locally, a selector that does not parse
     among them, whatever `--strict` says;
   - it applies the file's lines, then `--ignore`, and reports each file's effective answer;
   - it runs the folder checks with `WriterAllowlist`, in the CLI and `pkg/manifestanalyzer`;
   - it reports coverage with the names it has, and names the evidence it lacks;
   - `scan-folder` and `scan-repo` behave as before for the tools that run them;
   - tests cover a selector that does not parse, Git labels that differ from what the live object
     may carry, ignore precedence (negations, defaults, inputs, never-ignorable files), an
     unresolved kind, and which exit code wins when several findings apply.
3. **#536.** The graph, in two steps:
   - **3a, built: `check` asks the graph.** One graph per run, from the repository root.
     Coverage of what a kustomize build renders, generated objects included, by the rendered
     namespace and labels; a build that fails stays unknown, with its error. Who applies the
     folder, and the transforms they inject; `--self-url`. The files the builds read outside the
     folder, and what reads a file an ignore line ignores. Mirror fitness, and the graph's gaps for
     the folder in "what remains". The folder checks take their builds from the graph.
     `cmd/manifest-analyzer/README.md` starts here. Every answer had a weaker one in part 2 to
     compare against.
   - **3b, built: `scan-repo` moves onto the graph.** The graph replaces the scan's own walk:
     the render roots, what each build renders and reads, and what its generators read are the
     graph's, and the folder gate builds through it. Each candidate says who applies it (or may),
     whether it can be a full mirror, and what the repository does not tell; every refusal names
     its file and fix; a leftover `.gittargetignore` is listed. `--self-url` serves `scan-repo` too.
     The code that words the graph's answers is `internal/repograph`, which `check` and
     `scan-repo` share: `internal/depgraph` imports the scanner, so the scanner takes the graph
     from its caller. A Flux `Kustomization` or Argo CD `Application` the repository declares and
     the graph does not draw (the root that would apply it reads a source not known to be this
     repository) may apply the folders its path meets. It changes the JSON a tool outside this
     repository reads, all additions but the counts of a build that fails; the golden-file tests
     guard it, and the pull request description names every change.
4. **Built, #538.** `new-target`: the two outcomes, the rules with their scope, the suggestions with
   their reasons and matches, the rescan, the next steps. It checks the folder with a `GitTarget`
   that has no rule, derives the lines and the rules from that check, and checks the generated
   file again: the outcome is that check's. It exits 0 for a complete configuration, 1 for an
   incomplete draft and 2 for a configuration the API or the operator refuses, and `--out`
   refuses an existing file, which only `init` asks to overwrite.
5. **Built, #538.** The cluster: `--kubeconfig`, `--context` and `--api-resources`, served answers,
   the admission of the `GitTarget` by the `KubeProvider` and `GitBranch`, and the estimate.
   Discovery runs through the operator's own catalog and type registry, and the estimate through
   the planner the resync runs, scoped as its sweep is. A discovery that fails for one group
   leaves that group's kinds unknown rather than failing the check; one that gives nothing, or a
   list that fails, fails it with 2. With an applier claim, an object another applier owns is
   listed as undecided: which applier the claim holds is the cluster's to say.
6. **Built, #538.** Cobra subcommands, with `--mode` mapped onto them (single-dash Go flags too),
   and the guided setup with Huh (`charm.land/huh/v2`) over parts 2 to 5. `init` asks the two
   circumstances only the person can confirm as questions of their own, and Enter chooses
   `Always` only after both.

## Not in scope

- **Changing the repository or a cluster.** The CLI prints, and writes the one file a person
  names. It commits nothing, applies nothing to a cluster, and opens no pull request: that is a
  tool built on top of the report. Cluster access is read-only, and only when given.
- **An applier claim or a `ClusterWatchRule`.** The next steps name them and link their guides;
  each needs choices the platform team makes.
- **A file-by-file estimate of additions.** It needs placement and the write checks run as the
  writer runs them; it comes with sharing the writer's operation.

## Open questions

- Should the operator report a manifest no rule covers in a `GitTarget` with `spec.prune.mode:
  Always`, as it reports retained documents? Reporting fits the direction; deleting does not (see
  above).
- Should `check` take a file of several `GitTarget`s and check each, so one command checks a whole
  rollout?
