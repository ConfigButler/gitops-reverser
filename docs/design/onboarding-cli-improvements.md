# The onboarding CLI: discover, generate, edit, check

> **design**: open, being built. Index: [`../INDEX.md`](../INDEX.md)
>
> Status, 2026-12-09. The next pull request of
> [the dependency graph plan](../future/dependency-graph-plan-and-backlog.md). The needs it
> serves are [the onboarding use cases](../future/onboarding-use-cases.md) O1 to O4.

**Help a team choose a folder, create a `GitTarget`, and check its configuration before applying
it. Explain what the repository tells us, suggest exclusions for review, and identify the
decisions and checks that remain.**

`manifest-analyzer` does a part of this today, for a person who already has a folder in mind and
no `GitTarget` yet. It becomes four steps, each usable on its own:

| Step | Use case | Command |
| --- | --- | --- |
| Discover | O1, find a starting point | `--mode scan-repo <repo>` |
| Generate | O2, create my first target; O3, decide what to leave alone | `--mode new-target --path <folder> ... <repo>` |
| Edit | O3 | the team edits the printed manifest |
| Check | O4, check my choices | `--mode check --gittarget <file> <repo>` |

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
| No `GitTarget` and no suggestion | Every refusal names its fix, but a team writes the `GitTarget` by hand, and finding the lines that adopt a folder takes one try per refusal. |
| No user guide | `cmd/manifest-analyzer/` has no README; `depgraph-explorer` does. |

## Discover: find a starting point

For O1, `scan-repo` lists the candidate folders, as today, and gives each:

- **who applies it:** the Flux `Kustomization`s and Argo CD `Application`s in the repository whose
  path is the folder, or holds it;
- **what it depends on:** the bases and other folders its build reads, and the files of other
  folders its generators read;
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
  ~/src/team-repo > gittarget.yaml
```

The handoff is the one [team onboarding](../team-onboarding.md#5-team-choose-the-folder) describes:
the platform team supplies the `GitBranch` and the `KubeProvider`, the team chooses the name and
the folder. The CLI requires those inputs and invents none of them. It prints a complete
`GitTarget`: every required field filled in, the suggested `spec.ignoredFiles`, and no optional
field otherwise.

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
# Next steps:
# - A WatchRule chooses what this GitTarget mirrors: see team onboarding, step 6.
# - Flux Kustomization flux-system/shop applies apps/shop. To let GitOps Reverser coordinate
#   with it, add a FluxClaim and spec.applierClaimRef: see bi-directional GitOps with Flux.
# - Questions for you: apps/shop/examples/demo.yaml holds a manifest nothing in this repository
#   applies. GitOps Reverser manages it like any other; leave it, remove it, or exclude it.
```

The comments are the explanation, so they stay with the lines through the team's edits, and the
check step reads the file as it is. The JSON and YAML reports carry the same suggestions as data
(`suggestedIgnoredFiles`: each with its line, its reason and its matches) for a tool that builds
its own draft.

### What is suggested, and what is not

A suggestion is one the team could have written from the refusal messages:

- **Only for a file the folder rule refuses** with "name it in `spec.ignoredFiles`" as a fix: a
  foreign file, a symlink, YAML with no recognized role. A refusal with another fix, such as a
  chart at the root, gets no line.
- **Only where no reader was found in the analyzed repository.** A file a build, a generator or a
  release reads would refuse that build once excluded (a generator input is never excluded at
  all), so its refusal stays, with its message. A script, or a deployer in another repository, may
  still read a file the repository shows no reader for; the reason says what was checked, not more.
- **Never for a manifest.** Whether a manifest is the team's or the operator's is the team's
  choice, and keeping one by hand takes the `WatchRule`'s `objectSelector` as well
  ([R9](../future/adopting-a-repository-use-cases.md#r9-keep-a-manifest-by-hand)). A manifest
  nothing in the repository applies is listed as a question.
- **Anchored lines, with their scope stated.** A file gets its own line (`/values-dev.yaml`). A
  folder whose every file qualifies gets one line (`/scripts/`), and its comment says it also
  matches files added later: a reasonable choice for a folder of scripts, which the team can swap
  for one line per file.

The goal is a short list the team understands, not a complete one.

## Edit, then check my choices

For O4:

```bash
manifest-analyzer --mode check --gittarget gittarget.yaml ~/src/team-repo
manifest-analyzer --mode check --gittarget gittarget.yaml --ignore Makefile ~/src/team-repo
```

`check` reads the `GitTarget` the team will apply, edited or written by hand, and scans
`spec.path` with its `spec.ignoredFiles`. `--ignore LINE`, repeatable, adds a line for a quick try
without editing the file. It prints, in order:

1. **What each pattern matches now**, the defaults included, and a line that matches nothing.
2. **The folder checks:** "Folder checks pass with these patterns for this checkout", or each
   remaining refusal with its file and its fix.
3. **What remains:** the uncertainty from discovery for this folder, and the checks only the
   cluster makes. Whether a watched object is already declared in an excluded file needs the
   `WatchRule` and the live objects; the operator makes it at the first resync of each type.

A passing check is about the folder in this checkout, not the whole onboarding. The exit code
follows the folder checks under `--policy refuse`, as `scan-folder` does today.

## How it is built

- **One scan, the writer's.** Every mode scans with `WriterAllowlist` and parses lines with
  `ParseIgnorePatterns`, so the denylist (`*`, `*.yaml`, ...) refuses in the CLI as it does in the
  cluster. `DefaultAllowlist` stays for the `analyze` mode's structural report.
  `pkg/manifestanalyzer`'s `ScanFolder` takes the lines, so the JSON a tool reads and the text a
  person reads come from one scan.
- **One graph.** `scan-repo`, `new-target` and `check` build the graph of the repository once
  (`ReadTreeFiles`, `New`) and ask it:

  | Question | Graph query | Replaces |
  | --- | --- | --- |
  | Which files does the folder's build read, and from where? | `ReadScope`, `ReadersOf` | `reachedResourceFilesFrom` |
  | Which files do its generators read? | `GeneratorInputsRun` | `AttachGeneratorInputs`' own parse |
  | Who applies the folder? | `AppliedBy`, `DeployerName` | nothing: new |
  | Does an applier transform what it applies? | the deployer's transform | the `refused-out-of-band` row, now detected |
  | Which manifests does nothing apply? | the unconsumed-file gaps | nothing: new |
  | Where is the graph blind? | `Gaps` | nothing: new |

  A deployer whose source is another repository is a gap, as on the write path; `--self-url` names
  the URLs that address this repository, as in `depgraph-explorer`. The scan already renders every
  candidate; the graph adds the deployers. The part measures a fresh build on the layout corpus
  and a large generated tree (`TestMeasureRepo`) before it replaces the scan's walk.
- **A leftover `.gittargetignore`** is listed as a file the operator no longer reads.
- **`cmd/manifest-analyzer/README.md`** walks the four steps on an example repository, in the shape
  of the `depgraph-explorer` README.

## Order of work

One pull request, one commit per part, each with its tests:

1. The docs sweep, the use cases and this design.
2. `check`: `--gittarget`, `--ignore`, pattern matches, and `WriterAllowlist` everywhere, in the
   CLI and `pkg/manifestanalyzer`.
3. `new-target`: the complete `GitTarget`, the suggestions with their reasons and matches, the next
   steps.
4. Discovery by file in `scan-repo`, the leftover `.gittargetignore`, the README.
5. The graph under every step: appliers, dependencies, manifests nothing applies, uncertainty. The
   largest part; it moves to its own pull request if the first four are ready first. Until it
   lands, steps 3 and 4 say who applies a folder only where the scan already knows.

## Not in scope

- **A cluster.** The CLI reads the repository only, and names the checks left to the cluster.
- **Writing anything.** The CLI prints. It writes no file into the repository, applies nothing
  and opens no pull request: that is a tool built on top of the report.
- **A `WatchRule` or an applier claim.** The next steps name them and link their guides; drafting
  them needs choices about the cluster the repository does not hold.

## Open questions

- Should `check` take a file of several `GitTarget`s and check each, so one command checks a whole
  rollout?
- Should `new-target` draft the `WatchRule` too, from flags for its kinds and namespaces?
