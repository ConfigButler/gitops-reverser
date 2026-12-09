# The onboarding CLI: say what the operator would say

> **design**: open, being built. Index: [`../INDEX.md`](../INDEX.md)
>
> Status, 2026-12-09. The next pull request of
> [the dependency graph plan](../future/dependency-graph-plan-and-backlog.md). Use case R1 of
> [adopting a repository](../future/adopting-a-repository-use-cases.md) is the one it serves.

`manifest-analyzer` should answer one question exactly as the operator would: **would this
`GitTarget` be accepted, and if not, what does the team change?** Today it answers a different
question, about a folder with no `GitTarget`, through code paths the operator no longer uses. Four
changes close the gap:

1. **Take the `GitTarget`.** The CLI reads `spec.path` and `spec.ignoredFiles` from the manifest the
   team will apply, and scans with the writer's own allowlist.
2. **Propose the `spec.ignoredFiles` lines, and prove them.** Only for files the operator refuses
   anyway and nothing reads. The proposal is scanned again; the CLI says it is accepted, or what
   still refuses it.
3. **Ask the dependency graph.** Who applies a folder, what each build reads, and which manifests
   nothing applies come from [the graph](../spec/dependency-graph-on-the-write-path.md), as on the
   write path, instead of the scan's own walk of kustomizations.
4. **Report every refusal by file, and document the CLI.**

## What the CLI gets wrong today

Measured on main after #533, with a folder holding manifests, a `kustomization.yaml` with a
`configMapGenerator`, `scripts/deploy.sh`, `notes.txt`, `values-dev.yaml` and a `.sops.yaml`.

| Gap | What a team sees |
| --- | --- |
| No way to pass `spec.ignoredFiles` | The folder is reported as refused with no line, and there is no way to try `scripts/` before creating the `GitTarget`. The CLI applies only the default patterns. |
| `scan-folder` uses `DefaultAllowlist`, the writer `WriterAllowlist` | A folder with a `.sops.yaml`, which the operator writes into every folder it encrypts, is refused as "YAML with no recognized role; remove it, or name it in spec.ignoredFiles". Both halves of that advice are wrong: the file is the operator's and is never ignorable. |
| `scan-repo` text names one issue kind per candidate | `foreign-file`, with no file. Only `scan-folder` says which. |
| Candidates come from the scan's own walk | `reachedResourceFilesFrom` and the scan's generator parse duplicate the graph. The scan cannot say which Flux `Kustomization` or Argo CD `Application` applies a folder, and so cannot see a transform one injects (`targetNamespace`, `postBuild`); the July design lists that `refused-out-of-band` row as not detected. |
| No proposal | Every refusal names its fix, but finding the set of lines that adopts a folder takes one try per refusal. |
| No user guide | `cmd/manifest-analyzer/` has no README; `depgraph-explorer` does. |

## 1. Take the `GitTarget`

```bash
manifest-analyzer --mode scan-folder --gittarget gittarget.yaml ~/src/team-repo
manifest-analyzer --mode scan-folder --ignore scripts/ --ignore Makefile ~/src/team-repo/apps/shop
```

- `--gittarget FILE` reads one `GitTarget` manifest. The argument is then the repository root, and
  the scan covers `spec.path` under it with `spec.ignoredFiles`. Nothing else of the object is
  read: the branch, the provider and the cluster stay the operator's.
- `--ignore LINE`, repeatable, adds lines after the manifest's, for a quick try without editing
  it. Each is one `.gitignore` line, parsed by the same `ParseIgnorePatterns`, so the denylist
  (`*`, `*.yaml`, ...) refuses here as it does in the cluster.
- Every mode scans with `WriterAllowlist`. `DefaultAllowlist` stays for the `analyze` mode's
  structural report only.
- `scan-repo` takes `--ignore` too, applied to every candidate; it has no `GitTarget` per folder.

The published Go contract gains the same input: `ScanFolder` takes options with the lines, so the
JSON a tool reads and the text a person reads come from one scan.

## 2. Propose the lines, and prove them

A proposed line is one a team could have written from the refusal messages. The rules:

- **Only for a file the folder rule refuses with "name it in `spec.ignoredFiles`" as a fix:** a
  foreign file, a symlink, YAML with no recognized role. A second copy, a chart at the root or a
  pattern over a written path has another fix, and gets no line.
- **Never for a file something reads.** If `ReadersOf` names a build, a generator or a release,
  ignoring the file refuses that build instead (a generator input is never ignored at all). The
  refusal stays, with its message.
- **Never for a manifest.** Whether a manifest is the team's or the operator's is an ownership
  choice, and keeping one by hand takes the `WatchRule`'s `objectSelector` as well (R9). The CLI
  cannot know which the team means, so it does not choose.
- **Exact lines.** `/scripts/` when every file under the folder qualifies, `/notes.txt`
  otherwise, anchored so a line matches only what it was proposed for. The CLI invents no globs.

Then the scan runs again with the lines, and the answer is the second scan's:

```text
apps/shop: refused (3 refusals, 3 fixed by spec.ignoredFiles)

  spec:
    path: apps/shop
    ignoredFiles:
      - /scripts/
      - /notes.txt
      - /values-dev.yaml

With these lines: accepted.
```

A refusal no line fixes is listed under the fragment with its own message, and the last line says
"still refused". The JSON and YAML reports carry the lines per candidate (`proposedIgnoredFiles`)
and the second scan's verdict (`acceptedWithProposal`); both fields are additive.

### Why this does not guess what a team means to track

The hard question, which files a team means the operator to manage, is one the CLI never answers.
Every file it proposes is one the operator would refuse to adopt anyway, so the only choices are a
line or removing the file, and a line changes nothing that reaches a cluster: nothing reads the
file. The files where intent matters are manifests, and those it only reports:

- **A manifest nothing applies.** The graph records a gap at every file of documents that no build,
  deployer or `GitTarget` reads. The operator manages such a file like any other, so it may write
  into an example or a leftover. The CLI lists them as a question for the team: keep, remove, or
  ignore together with an `objectSelector`.
- **A manifest declared twice.** Already refused as a duplicate identity, with its own fix.

`values-dev.yaml` above is the boundary case: YAML with no recognized role that nothing reads. It
gets a line, because the operator refuses it either way. If a release named it as a values file, it
would be read-only context and refuse nothing.

## 3. Ask the dependency graph

`scan-repo` builds [the graph](../../internal/depgraph/graph.go) of the repository once
(`ReadTreeFiles`, `New`) and asks it per candidate:

| Question | Graph query | Replaces |
| --- | --- | --- |
| Which files does the folder's build read, and from where? | `ReadScope`, `ReadersOf` | `reachedResourceFilesFrom` |
| Which files do its generators read? | `GeneratorInputsRun` | `AttachGeneratorInputs`' own parse |
| Who applies the folder? | `AppliedBy`, `DeployerName` | nothing: new in the report |
| Does a deployer transform what it applies? | the deployer's transform (`targetNamespace`, `postBuild.substitute`, `namePrefix`) | the `refused-out-of-band` row, now detected |
| Which manifests does nothing apply? | the unconsumed-file gaps | nothing: new in the report |
| Where is the graph blind? | `Gaps` | nothing: new in the report |

A deployer whose source is another repository is a gap, as on the write path; `--self-url` names
the URLs that address this repository, as `depgraph-explorer` does. Candidates stay what they are
(render roots and plain folders), each now with the deployers that apply it. A folder a deployer
applies and the scan did not list becomes a candidate.

The cost is one graph build per scan. The scan already renders every candidate; the graph adds the
deployers and renders each build once. The part measures a fresh build on the layout corpus and a
large generated tree (`TestMeasureRepo`) before it replaces the scan's walk.

## 4. Report every refusal by file, and document the CLI

- `scan-repo` text lists each refused candidate's refusals, one line each with the file and the
  fix, and its proposed lines.
- A leftover `.gittargetignore` is listed as a file the operator no longer reads, once per file.
- `cmd/manifest-analyzer/README.md`: the modes, the flags, the exit codes, and a walk through
  adopting a folder, in the shape of the `depgraph-explorer` README.

## Order of work

One pull request, one commit per part, each with its tests:

1. The docs sweep and this design.
2. `--gittarget`, `--ignore`, and `WriterAllowlist` everywhere, in the CLI and `pkg/manifestanalyzer`.
3. Proposed lines and the second scan.
4. `scan-repo` by file, the leftover `.gittargetignore`, the README.
5. The graph under `scan-repo`. The largest part; it moves to its own pull request if the first
   four are ready first.

## Not in scope

- **A cluster.** The second-copy check needs the `WatchRule` and the live objects; the CLI stays a
  tree-only tool and says so where that check would run.
- **Writing anything.** The CLI prints a fragment. It writes no `GitTarget` and opens no pull
  request: that is the tool built on top of the report.
- **A whole `GitTarget`.** The branch, the provider and the cluster are not in the tree, so the CLI
  prints `spec.path` and `spec.ignoredFiles` only.

## Open questions

- Should `--gittarget` take a file of several `GitTarget`s and scan each, so one command checks a
  whole rollout?
- Should `scan-repo` drop candidates no deployer applies, or keep them marked? Keeping them is the
  safe first answer: a repository's deployer may live in another repository.
