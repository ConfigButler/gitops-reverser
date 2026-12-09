# The onboarding CLI: discover, generate, edit, check

> **design**: open, being built. Index: [`../INDEX.md`](../INDEX.md)
>
> Status, 2026-12-09. The next pull request of
> [the dependency graph plan](../future/dependency-graph-plan-and-backlog.md). The needs it
> serves are [the onboarding use cases](../future/onboarding-use-cases.md) O1 to O5.

**Help a team choose a folder, create a `GitTarget` and the `WatchRule`s that fill it, and check
its configuration before applying it. Explain what the repository tells us, suggest exclusions for
review, and identify the decisions and checks that remain.**

`manifest-analyzer` does a part of this today, for a person who already has a folder in mind and
no `GitTarget` yet. It becomes four steps, each usable on its own, and a guided setup that walks a
person through all of them:

| Step | Use case | Command |
| --- | --- | --- |
| Guided | all, as a conversation | `--mode init <repo>` |
| Discover | O1, find a starting point | `--mode scan-repo <repo>` |
| Generate | O2, create my first target; O3, decide what to leave alone | `--mode new-target --path <folder> ... <repo>` |
| Edit | O3 | the team edits the printed manifests |
| Check | O4, check my choices; O5, know what switching it on will do | `--mode check --gittarget <file> <repo>`, with `--kubeconfig` for the preview |

The shared scanner and [the dependency graph](../spec/dependency-graph-on-the-write-path.md) are
how the steps answer, the same code the operator runs on its write path.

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
| No preview | The plan a scan prints is empty, because it has no cluster state; a team that turns on `spec.prune.mode: Always` first sees its deletions in a commit. |
| No user guide | `cmd/manifest-analyzer/` has no README; `depgraph-explorer` does. |

## The cluster is the truth: what that asks of onboarding

The direction GitOps Reverser is built for: under `spec.prune.mode: Always`, the folder is exactly
what runs. Every manifest in it is a watched object, a manifest whose object is gone is removed,
and nothing is kept there by hand. A plain folder of manifests fits it best. Four facts about the
operator today decide what onboarding has to do for it.

1. **A manifest no `WatchRule` covers is never swept.** The resync sweep is scoped to the type and
   namespace it resynced (`resyncPlan` in [resync_flush.go](../../internal/git/resync_flush.go)),
   so under `Always` a manifest of a type, or in a namespace, that no rule watches stays in the
   folder forever, neither updated nor removed. That is deliberate:
   [the deletion policy](../configuration.md#deletion-policy-specprunemode) keeps a typo in a rule
   from deleting a folder. Onboarding keeps that safety in the operator and closes the gap where it
   opens: the generated rules cover every type and namespace the folder holds, and `check` lists
   every manifest outside them.
2. **A kustomize folder mirrors only what it renders.** The sweep leaves a document the build does
   not render alone, and a base outside the folder is read-only. A mirror is complete in a plain
   folder, and complete for what the build renders in a kustomize folder. Discovery says which.
3. **The first resync under `Always` removes every manifest whose object the cluster lacks**,
   including one Flux has not applied yet. That is the commit a team should see first (O5).
4. **Covering what the folder holds needs the cluster's types.** A `WatchRule` names plural
   resources (`configmaps`); a manifest names a kind (`ConfigMap`). The plural of a custom type is
   the cluster's, or its CRD's, to say.

### When keeping in sync is the best way

`Always` is the best way to hold a folder when four things are true. The CLI presents it as the
best way when they are, and says which is missing when they are not:

| Circumstance | How the CLI knows |
| --- | --- |
| The folder can be a full mirror: a plain folder, or a kustomize folder whose build renders every manifest it holds | Discovery |
| Every manifest is covered by a rule, and every kind in it has a resource name | `check`: no uncovered manifest, no unresolved kind |
| The first sync has been seen, and its removals are expected | The preview, with `--kubeconfig`; otherwise not known, and the CLI names the preview branch as the other way to see it |
| Nothing in the folder is kept by hand in Git alone | Only the team knows: the CLI asks |

The API default of `spec.prune.mode` stays `OnEvent` (decided 2026-12-09). The advice belongs
where a person chooses, with its circumstances and its risk in front of them; a `GitTarget`
written by hand, or by a tool that never showed them, stays on the answer that removes nothing by
inference. Switching later is one field.

Not changed here, and worth deciding on its own: whether the operator should report a manifest no
rule covers, as it reports retained documents in `status.retention`. Deleting one is not proposed:
it would turn a narrowed rule into a deleted folder, which is the failure the deletion policy
exists to prevent.

## The front door: a guided setup

`--mode init` holds the conversation a project generator holds (`npm init`, `dotnet new`): one
question at a time, each with a default to accept, and an explanation where a choice has a
consequence. It asks the steps below for its answers, so it adds no logic of its own.

```text
$ manifest-analyzer --mode init ~/src/team-repo

GitOps Reverser saves the changes made through the Kubernetes API into this repository.
The API is where you edit; Git follows it.

? Which folder should it write?
  1) apps/shop       plain folder, applied by Flux Kustomization flux-system/shop
  2) apps/web        kustomize overlay; 1 blocker
  3) infra/ingress   plain folder; no applier found in this repository
> 1
? Name of the GitTarget (shop):
? Namespace it lives in: team-a
? GitBranch the platform team gave you (namespace/name): platform/main
? KubeProvider the platform team gave you (namespace/name): gitops-reverser/local

  Keeping the folder in sync with the cluster
  The best way to hold a folder, when it fits: the folder then holds exactly what runs. A
  manifest whose object is deleted is removed, and so is one whose object the cluster does not
  have when GitOps Reverser starts. The first commit removes every manifest the cluster does not
  account for, such as one Flux has not applied yet. Removed files stay in Git's history.

    [x] apps/shop is a plain folder: it can be a full mirror
    [x] every manifest in it is covered by the WatchRule
    [ ] the first sync has been seen: this run cannot see the cluster. Run check with
        --kubeconfig, or point a first GitTarget at a branch nothing deploys
    [?] nothing in it is kept by hand: only you know

  Until every box is checked, keep the default, which removes nothing by inference, and switch
  spec.prune.mode to Always once they are.
? Keep apps/shop fully in sync with the cluster? (y/N)

  2 suggestions for files GitOps Reverser cannot manage, with no reader in this repository:
? Leave /scripts/ alone? Matches scripts/deploy.sh, scripts/seed.sh, and files added later. (Y/n)
? Leave /values-dev.yaml alone? (Y/n)

  It will watch ConfigMaps, Deployments and Services in team-a: every type the folder holds.
  1 Widget (example.com/v1) has no known resource name without the cluster; it is left out.
? Write the GitTarget and WatchRule to (./shop-onboarding.yaml):

Wrote ./shop-onboarding.yaml. The same setup as one command:
  manifest-analyzer --mode new-target --path apps/shop --name shop --namespace team-a \
    --branch platform/main --provider gitops-reverser/local \
    --suggest=false --ignore /scripts/ --ignore /values-dev.yaml ~/src/team-repo
Next: manifest-analyzer --mode check --gittarget ./shop-onboarding.yaml ~/src/team-repo
```

The rules it keeps:

- **The advice, at the question, with its circumstances.** The direction and the advice to keep
  the folder in sync are stated where pruning is chosen: what it removes, and the four
  circumstances ([when keeping in sync is the best way](#when-keeping-in-sync-is-the-best-way)),
  each checked, missing or unknown. With `--kubeconfig`, the first-sync line carries the preview's
  counts: "the first commit removes 3 manifests and adds 5", and the files on request.
- **Recommended only where it fits.** Enter chooses `Always` only when every circumstance the CLI
  can check holds and the person confirms the one it cannot; otherwise Enter keeps the default,
  and the text says what is missing. `--yes`, which accepts every default without a person
  reading, never chooses `Always`: it takes `spec.prune.mode` from `--prune`, and without it
  leaves the field out.
- **Scriptable.** Every question has a flag, the conversation ends by printing the command that
  gives the same answers, and without a terminal on stdin there is no conversation: the mode
  behaves as `new-target`, and a missing answer is an error naming its flag.
- **One file written, where the person says.** The default is the current directory, and never
  `spec.path`: a `GitTarget` manifest inside the folder it describes would be a manifest the
  operator manages. An existing file is overwritten only after a question.
- **Plain prompts.** Line-based questions over stdin and stdout, from the standard library: no new
  dependency, and tests drive the conversation by feeding answers.

## Discover: find a starting point

For O1, `scan-repo` lists the candidate folders, as today, and gives each:

- **who applies it:** the Flux `Kustomization`s and Argo CD `Application`s in the repository whose
  path is the folder, or holds it;
- **what it depends on:** the bases and other folders its build reads, and the files of other
  folders its generators read;
- **whether it can be a mirror:** a plain folder, or a kustomize folder whose build renders every
  manifest it holds, can be one in full;
- **its blockers,** every refusal by file with its fix, and how many of them exclusions would
  clear;
- **its uncertainty:** what the repository could not tell. An applier whose source is another
  repository, a transform an applier injects (`targetNamespace`, `postBuild`), a build that fails.

It ranks nothing. A candidate no applier in the repository applies is kept and marked: its applier
may be defined elsewhere.

## Generate: create my first target

For O2 and O3:

```bash
manifest-analyzer --mode new-target --path apps/shop \
  --name shop --namespace team-a \
  --branch platform/main --provider gitops-reverser/local \
  --prune Always \
  ~/src/team-repo > onboarding.yaml
```

The handoff is the one [team onboarding](../team-onboarding.md#5-team-choose-the-folder) describes:
the platform team supplies the `GitBranch` and the `KubeProvider`, the team chooses the name and
the folder. The CLI requires those inputs and invents none of them. `--prune` is the team's
choice; without it the field is left out, the default, `OnEvent`, applies, and a comment in the
output lists the circumstances under which `Always` is the better choice, as far as the
repository shows them. `--ignore LINE` adds a line
of the team's own; `--suggest=false` leaves the suggestions out, so a script can name exactly the
lines it wants.

It prints a `GitTarget` and a `WatchRule`, complete: every required field filled in, the suggested
`spec.ignoredFiles`, and no optional field otherwise.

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
  prune:
    mode: Always  # a manifest whose object is gone is removed: see the preview in check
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
    # Every type the folder holds in team-a: 4 ConfigMaps, 2 Deployments, 1 Service.
    - resources: [configmaps, deployments, services]
    # The folder holds 1 Widget (example.com/v1) in team-a: its resource name is the cluster's
    # to say. Run with --kubeconfig, or --api-resources with a discovery dump, to add it.
# Next steps:
# - The KubeProvider's spec.allowedGitTargets must admit this GitTarget for team-a.
# - Flux Kustomization flux-system/shop applies apps/shop. To let GitOps Reverser coordinate
#   with it, add a FluxClaim and spec.applierClaimRef: see bi-directional GitOps with Flux.
# - The rules cover what the folder holds today. Add the types you want mirrored beyond that.
```

The comments are the explanation, so they stay with the lines through the team's edits, and the
check step reads the file as it is. The JSON and YAML reports carry the same suggestions as data
(`suggestedIgnoredFiles`, each with its line, its reason and its matches) for a tool that builds
its own draft.

### The `WatchRule`

- **It covers what the folder holds:** every type of the objects the folder renders (its documents
  in a plain folder, the build's output in a kustomize folder, generated ConfigMaps included), by
  exact name. It never writes `"*"`: a mirror of everything in a namespace pulls in what the team
  never meant to keep in Git.
- **One rule per namespace.** The `GitTarget`'s own namespace needs no `sourceNamespace`; every
  other gets one, and the next steps name the grant the platform team adds on the `KubeProvider`.
  A cluster-scoped type cannot be in a `WatchRule`; the next steps name it for a
  `ClusterWatchRule`. A manifest with no namespace, in a folder that sets none, is listed: the
  applier decides its namespace.
- **Its resource names, without guessing.** A kind is resolved, in order, from the cluster's
  discovery (`--kubeconfig`), a discovery dump from `--mode discovery` (`--api-resources FILE`),
  a CRD the repository holds (`spec.names.plural`), and a built-in table of the standard types
  recorded from a plain API server's discovery. A kind none of them resolves gets a comment instead of a
  rule: a wrong plural would leave its manifests uncovered without a word.
- **It is a floor.** The folder shows what Git holds today, not everything the team wants
  mirrored; the next steps say so.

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
manifest-analyzer --mode check --gittarget onboarding.yaml ~/src/team-repo
manifest-analyzer --mode check --gittarget onboarding.yaml --ignore Makefile ~/src/team-repo
manifest-analyzer --mode check --gittarget onboarding.yaml --kubeconfig ~/.kube/config ~/src/team-repo
```

`check` reads the file the team will apply, edited or written by hand: its `GitTarget`, and the
`WatchRule`s that name it. `--ignore LINE`, repeatable, adds a line for a quick try without editing
the file. It prints, in order:

1. **What each pattern matches now**, the defaults included, and a line that matches nothing.
2. **Manifests no rule covers:** in a mirror they stay forever, neither updated nor removed. A
   `GitTarget` with no `WatchRule` in the file lists every manifest, and says so.
3. **The folder checks:** "Folder checks pass with these patterns for this checkout", or each
   remaining refusal with its file and its fix.
4. **Keeping in sync:** the four circumstances, each checked, missing or unknown, whatever
   `spec.prune.mode` the file sets. A file that sets `Always` while one is missing gets a warning
   naming it.
5. **What remains:** the uncertainty from discovery for this folder, and the checks only the
   cluster makes, such as whether a watched object is already declared in an excluded file.

With `--kubeconfig`, `check` also previews the first resync (O5). It reads the cluster's discovery
and lists the watched types in the rules' namespaces, read-only, and runs the operator's resync
planner over them with the `GitTarget`'s prune mode: which manifests are removed, which change,
and which objects are added, file by file. It makes the cluster-side checks it can (a watched
object declared in an excluded file, a type the cluster does not serve). The preview uses the
team's credential, which the output names: it may read more or less than the `KubeProvider`'s.

A passing check covers the folder in this checkout; the rest of the onboarding is listed under
what remains. The exit code
follows the folder checks under `--policy refuse`, as `scan-folder` does today.

## How it is built

- **One scan, the writer's.** Every mode scans with `WriterAllowlist` and parses lines with
  `ParseIgnorePatterns`, so the denylist (`*`, `*.yaml`, ...) refuses in the CLI as it does in the
  cluster. `DefaultAllowlist` stays for the `analyze` mode's structural report.
  `pkg/manifestanalyzer`'s `ScanFolder` takes the lines, so the JSON a tool reads and the text a
  person reads come from one scan.
- **One planner.** The preview is `Scan` with the listed objects as its desired state and the
  resync's scoped plan: the plan the CLI prints empty today, given the cluster.
- **One type registry.** Resource names come from a `typeset` registry built from whichever
  discovery source is given (`NewSnapshotRegistry`), the package the operator keeps its served
  types in.
- **One graph.** `scan-repo`, `new-target` and `check` build the graph of the repository once
  (`ReadTreeFiles`, `New`) and ask it:

  | Question | Graph query | Replaces |
  | --- | --- | --- |
  | Which files does the folder's build read, and from where? | `ReadScope`, `ReadersOf` | `reachedResourceFilesFrom` |
  | Which files do its generators read? | `GeneratorInputsRun` | `AttachGeneratorInputs`' own parse |
  | Which objects does the folder render, of which types? | `TargetBuildObjects` | nothing: new, for the `WatchRule` |
  | Who applies the folder? | `AppliedBy`, `DeployerName` | nothing: new |
  | Does an applier transform what it applies? | the deployer's transform | the `refused-out-of-band` row, now detected |
  | Where is the graph blind? | `Gaps` | nothing: new |

  A deployer whose source is another repository is a gap, as on the write path; `--self-url` names
  the URLs that address this repository, as in `depgraph-explorer`. The scan already renders every
  candidate; the graph adds the deployers. The part measures a fresh build on the layout corpus
  and a large generated tree (`TestMeasureRepo`) before it replaces the scan's walk.
- **A leftover `.gittargetignore`** is listed as a file the operator no longer reads.
- **`cmd/manifest-analyzer/README.md`** walks the steps on an example repository, in the shape of
  the `depgraph-explorer` README.

## Order of work

One pull request, one commit per part, each with its tests:

1. The docs sweep, the use cases and this design.
2. `check`: `--gittarget`, `--ignore`, pattern matches, manifests no rule covers, and
   `WriterAllowlist` everywhere, in the CLI and `pkg/manifestanalyzer`.
3. `new-target`: the `GitTarget` and the `WatchRule`, resource names from the repository and the
   built-in table, the suggestions with their reasons and matches, the next steps.
4. The cluster: `--kubeconfig` and `--api-resources` for resource names, and the preview in
   `check`.
5. The guided setup, over steps 2 to 4.
6. Discovery by file in `scan-repo`, the leftover `.gittargetignore`, the README.
7. The graph under every step: appliers, dependencies, mirror fitness, uncertainty. The largest
   part; it moves to its own pull request if the first six are ready first. Until it lands, the
   other steps say who applies a folder only where the scan already knows.

## Not in scope

- **Changing the repository or a cluster.** The CLI prints, and the guided setup writes the one
  file the person names. It commits nothing, applies nothing to a cluster, and opens no pull
  request: that is a tool built on top of the report. Cluster access is read-only, and only when
  given.
- **An applier claim or a `ClusterWatchRule`.** The next steps name them and link their guides;
  each needs choices the platform team makes.

## Open questions

- Should the operator report a manifest no rule covers in a `GitTarget` with `spec.prune.mode:
  Always`, as it reports retained documents? Reporting fits the direction; deleting does not (see
  above).
- Should `check` take a file of several `GitTarget`s and check each, so one command checks a whole
  rollout?
