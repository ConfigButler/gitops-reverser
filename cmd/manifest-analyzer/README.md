# `manifest-analyzer`

`manifest-analyzer` helps a team put a folder of a GitOps repository under GitOps Reverser. It
finds the folders that could become a `GitTarget`, generates the `GitTarget` and the `WatchRule`
for one, and checks them against the repository before they are applied. It answers what the
operator would do with the folder: which files it reads and which it leaves alone, what the
folder's kustomize builds render, which Flux or Argo CD object applies the folder, which rule
covers each object, and whether the folder can be kept fully in sync. Given a cluster, it reads
which types the cluster serves and estimates the first sync.

It reads the repository and writes nothing to it; the one file it writes is the one you name. It
needs no cluster, and reads one only when you name it, read-only.

## Run it

From a checkout of this repository, with Go installed, the guided setup asks for everything:

```bash
go run ./cmd/manifest-analyzer init ~/src/team-repo
```

Each step is also a command of its own:

| Command | What it does |
| --- | --- |
| `init <repo>` | [The guided setup](#the-guided-setup): every step below, as questions |
| `scan-repo <repo>` | [Find a starting point](#find-a-starting-point): the folders that could become a `GitTarget` |
| `new-target --path DIR ... <repo>` | [Create a first target](#create-a-first-target): the `GitTarget` and `WatchRule` for a folder |
| `check --gittarget FILE <repo>` | [Check a folder](#check-a-folder) against the file you will apply |
| `scan-folder <dir>`, `analyze <dir>` | The adoption dry run of one folder, and its structural report |
| `discovery` | A cluster's API discovery, for `--api-resources` |

`manifest-analyzer <command> --help` lists each command's flags, and `manifest-analyzer
completion` prints shell completion. The earlier form, `manifest-analyzer --mode scan-repo
--format json <repo>`, still runs the same command.

| Command | Exit 0 | Exit 1 | Exit 2 |
| --- | --- | --- | --- |
| `check` | passed | the folder checks refuse the folder; the cluster does not serve a type the folder holds, or does not admit the `GitTarget`; or, with `--strict`, a kind or a manifest's coverage is unknown | the file holds a configuration the API server or the operator refuses, or a read of the cluster failed |
| `new-target`, `init` | a complete configuration | an incomplete draft | as `check`, or a missing input |

## Find a starting point

`scan-repo` lists every folder that could become a `GitTarget`: each kustomize build that no
other kustomization includes, and each folder of plain manifests. It ranks nothing. The layout
corpus holds a Flux repository with a folder per cluster, an overlay per environment over a shared
base, and the infrastructure the clusters install:

```bash
go run ./cmd/manifest-analyzer scan-repo --self-url https://github.com/example-org/gitops.git \
  test/fixtures/gitops-layouts/1-desired-state/flux-monorepo
```

```text
repo: test/fixtures/gitops-layouts/1-desired-state/flux-monorepo
candidates: 6
  apps/production                          kustomize-overlay  accepted   ns=production       rendered=2 editable=0
      reads: apps/base/frontend
      applied by: Kustomization flux-system/apps (declared at clusters/production/apps.yaml), which sets spec.targetNamespace: production
      mirror: no (Kustomization flux-system/apps (declared at clusters/production/apps.yaml) sets spec.targetNamespace: production: the cluster holds what that makes, not what Git holds; its build reads 3 files outside the folder (apps/base/frontend/deployment.yaml, apps/base/frontend/kustomization.yaml, apps/base/frontend/service.yaml): a base the sync cannot mirror)
  ...
  infrastructure/controllers               kustomize-single   accepted   ns=-                rendered=2 editable=2
      applied by: Kustomization flux-system/infrastructure (declared at clusters/production/infrastructure.yaml)
      applied by: Kustomization flux-system/infrastructure (declared at clusters/staging/infrastructure.yaml)
      mirror: yes (a kustomize folder whose builds render every manifest it holds, with no base outside it and no applier transform; objects another applier owns are the cluster's to say)
      unknown: the repository does not tell: HelmRelease ingress-nginx/ingress-nginx (declared at infrastructure/controllers/ingress-nginx.yaml) materialises output the graph does not model (chart render)
not a candidate: 1
  apps/base/frontend                       read by: apps/production, apps/staging
summary: accepted=6 refused=0
```

Each candidate says:

- **its layout, and whether the operator would write into it:** `accepted`, or `refused` with
  every refusal, the file it is about and its fix;
- **what it renders, and how much of that it can edit:** an overlay renders its base's objects
  and edits none of them;
- **what it reads outside itself,** and which other candidates read it;
- **who applies it:** the Flux `Kustomization`s and Argo CD `Application`s the repository
  declares whose path is the folder or holds it, with the transforms they inject. A folder no
  object of the repository applies says so: its applier may be defined elsewhere;
- **whether it can be a full mirror,** which [keeping it in sync](#check-a-folder) needs first;
- **what the repository does not tell:** a build that fails, output a Helm release renders.

The cluster folders' `GitRepository` names `https://github.com/example-org/gitops.git`. Without
`--self-url`, the scan cannot tell that URL is this repository: every `Kustomization` it finds
only "may apply" its folder. A `.gittargetignore` left from an older release is listed under "no
longer read": its patterns belong in `spec.ignoredFiles`.

## Create a first target

`new-target` writes the `GitTarget` and the `WatchRule` for a folder. The platform team gives you
the `GitBranch` and the `KubeProvider`; you choose the name and the folder:

```bash
go run ./cmd/manifest-analyzer new-target --path apps/frontend --name frontend --namespace frontend \
  --branch platform/main --provider gitops-reverser/local \
  test/fixtures/gitops-layouts/1-desired-state/argocd-plain
```

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: frontend
  namespace: frontend
spec:
  gitBranchRef: {name: main, namespace: platform}
  kubeProviderRef: {name: local, namespace: gitops-reverser}
  path: apps/frontend
  ignoredFiles:
    # YAML with no recognized role; no reader was found in the analyzed repository. Matches today:
    # ci-metadata.yaml.
    - /ci-metadata.yaml
---
apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: frontend
  namespace: frontend
spec:
  gitTargetRef: {name: frontend}
  rules:
    # The types the folder holds in frontend. A rule watches every object of its types in the
    # namespace, not only the folder's. Objects of these types the folder holds: configmaps 1,
    # serviceaccounts 1, services 1.
    - apiGroups: [""]
      resources: [configmaps, serviceaccounts, services]
    # Objects of these types the folder holds: deployments 1.
    - apiGroups: ["apps"]
      resources: [deployments]
    # Objects of these types the folder holds: ingresses 1.
    - apiGroups: ["networking.k8s.io"]
      resources: [ingresses]
# An incomplete draft. It still needs:
# - cluster-scoped types a WatchRule cannot watch: namespaces; a ClusterWatchRule can, see the
#   next steps
# Next steps:
# - The KubeProvider gitops-reverser/local's spec.allowedGitTargets must admit GitTargets in
#   frontend.
# - The GitBranch platform/main's spec.allowedGitTargets must admit GitTargets in frontend.
# - Application argocd/frontend (declared at argocd/frontend-application.yaml) may apply
#   apps/frontend (its source, https://github.com/example-org/gitops.git, is not known to be
#   this repository: if it is, pass --self-url with the URL it uses). To let GitOps Reverser
#   coordinate with it, add an ArgoCDClaim and spec.applierClaimRef: see
#   docs/bi-directional-argocd.md.
# - The folder holds cluster-scoped types (namespaces): a ClusterWatchRule watches them, with
#   the KubeProvider's clusterResources granting each; see docs/configuration.md.
# - The WatchRule is a floor: it covers the types the folder holds today. Add the types you also
#   mean to mirror.
# - Keeping apps/frontend in sync (spec.prune.mode: Always) is the best way when every
#   circumstance holds: the folder can be a full mirror (unknown); every manifest is covered,
#   and the rules watch only what you mean (missing); the removals of a first sync under
#   "Always" have been reviewed (for you to confirm); nothing in the folder is kept by hand in
#   Git alone (for you to confirm). Until they do, keep the default, "OnEvent", which removes
#   nothing by inference.
# - After editing, check it again:
#     manifest-analyzer check --gittarget FILE test/fixtures/gitops-layouts/1-desired-state/argocd-plain
```

It checks the folder, writes what that tells, and checks the result again, as `check` would:

- **Suggested `spec.ignoredFiles` lines** only for files the folder checks refuse with "name it in
  `spec.ignoredFiles`" as the fix, and that no build, generator or release of the repository
  reads. Never for a manifest. A folder whose every file qualifies gets one line, which also
  matches files added there later. `--ignore LINE` adds your own; `--suggest=false` leaves the
  suggestions out.
- **One rule item per namespace and API group,** naming every type the folder holds, with
  `sourceNamespace` for a namespace other than the `GitTarget`'s. A rule watches every object of
  its types in its namespace, not only the folder's: `--selector team=frontend` narrows every item.
  A cluster-scoped type goes to a `ClusterWatchRule`, in the next steps, and a type the operator
  never mirrors (Pods, Jobs, CronJobs, Events, Leases) gets no rule.
- **A complete configuration, or an incomplete draft** that names what it still needs: here, a
  `Namespace` no `WatchRule` can watch. The next steps name the grants, the applier claim and
  the circumstances for `spec.prune.mode: Always`; `--prune` sets the field, and without it the
  default, `OnEvent`, applies.

`--out FILE` writes the file instead of printing it, never inside the folder and never over an
existing file. `--format json` prints the whole result for a tool.

## Check a folder

The layout corpus holds a folder whose `kustomization.yaml` generates four ConfigMaps. Save this as
`coffee.yaml` at the root of this repository:

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: coffee
  namespace: coffee
spec:
  gitBranchRef: {name: main}
  kubeProviderRef: {name: local, namespace: gitops-reverser}
  path: apps/coffee
  ignoredFiles: [/menu.yaml]
---
apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: coffee
  namespace: coffee
spec:
  gitTargetRef: {name: coffee}
  rules:
    - apiGroups: [""]
      resources: [configmaps]
      objectSelector:
        matchLabels: {team: baristas}
```

Then check it:

```bash
go run ./cmd/manifest-analyzer check --gittarget coffee.yaml \
  test/fixtures/layout-corpus/shapes/9-kustomize-config-map-generator/repository
```

```text
Check of coffee.yaml against test/fixtures/layout-corpus/shapes/9-kustomize-config-map-generator/repository

GitTarget coffee/coffee: folder apps/coffee, prune mode "OnEvent" (the default)
WatchRule coffee/coffee
  rules[0]: configmaps (apiGroups "") in "coffee", objects matching team in (baristas)

1. Files
  generator-input  branding/logo.bin     
  generator-input  branding/tagline.txt  
  manifest         deployment.yaml       1 document
  generator-input  flags.env             
  build-directive  kustomization.yaml    
  generator-input  menu.yaml             
  generator-input  regions/eu.env        
  generator-input  regions/us.env        
  Ignore lines:
    "/menu.yaml" (spec.ignoredFiles[0]): matches 1 file and ignores none of them: a generator input is never ignored: the build reads it (menu.yaml)

2. What the repository says about the folder
  The kustomize build of apps/coffee renders 5 objects
  Applied by: no Flux or Argo CD object in the analyzed repository applies the folder

3. Coverage, by the labels in Git (prune mode "OnEvent")
   outside every rule  deployment.yaml     Deployment coffee/coffee          kept, never updated; no rule watches deployments in "coffee"
   selected            kustomization.yaml  ConfigMap coffee/coffee-branding  mirrored; generated by the ConfigMapGenerator in kustomization.yaml
   not selected        kustomization.yaml  ConfigMap coffee/coffee-flags     kept; its labels in Git do not match the selector; the live object's labels decide; generated by the ConfigMapGenerator in kustomization.yaml
   not selected        kustomization.yaml  ConfigMap coffee/coffee-menu      kept; its labels in Git do not match the selector; the live object's labels decide; generated by the ConfigMapGenerator in kustomization.yaml
   not selected        kustomization.yaml  ConfigMap coffee/coffee-regions   kept; its labels in Git do not match the selector; the live object's labels decide; generated by the ConfigMapGenerator in kustomization.yaml
  Resource names:
    v1 ConfigMap: configmaps, namespaced, from the built-in table
    apps/v1 Deployment: deployments, namespaced, from the built-in table

4. Folder checks
  Folder checks pass with these patterns for this checkout.

5. Keeping the folder in sync (spec.prune.mode "Always")
  [x] the folder can be a full mirror: checked; a kustomize folder whose builds render every manifest it holds, with no base outside it and no applier transform; objects another applier owns are the cluster's to say
  [ ] every manifest is covered, and the rules watch only what you mean: missing; 4 manifests are outside every rule or not selected by their labels in Git
  [?] the removals of a first sync under "Always" have been reviewed: for you to confirm; this check read no cluster, so it estimates no first sync; run it with --kubeconfig, or point a first GitTarget at a branch nothing deploys and read its first commit
  [?] nothing in the folder is kept by hand in Git alone: for you to confirm; only you know
  Until every circumstance holds, keep the default, "OnEvent", which removes nothing by inference

6. What remains
  - not performed: types served by the cluster
  - not performed: the KubeProvider and GitBranch admit this GitTarget, and grant each source namespace
  - not performed: the live objects' labels, which the selectors match
  - not performed: objects another applier owns, which the sweep leaves alone
  - not performed: the objects each rule watches beyond the folder
  - not performed: an estimate of the first sync

Result: passed (exit 0)
```

`check` takes:

| Flag | Default | What it does |
| --- | --- | --- |
| `--gittarget FILE` | required | The file to check: one `GitTarget`, and the `WatchRule`s that name it. Other objects in the file are listed as not checked. |
| `--ignore LINE` | none | A `spec.ignoredFiles` line to try after the file's own, without editing the file; repeat it for several. |
| `--self-url URL` | none | A Git URL that addresses this repository; repeat it for several. A Flux `GitRepository` or an Argo CD `Application` whose source has another URL reads another repository, so whether it applies the folder is unknown. `scan-repo` and `new-target` take it too. |
| `--strict` | off | Also fail on a kind with no known resource name, a manifest outside every rule, or one of unknown coverage. |
| `--kubeconfig FILE`, `--context NAME` | none | [Read the cluster](#read-the-cluster). |
| `--api-resources FILE` | none | Read a discovery dump instead of a cluster. |
| `--format text\|json\|yaml` | `text` | The report for a person, or for a tool. |

What each part says:

1. **Files.** Each file of the folder, and what the operator does with it. Each ignore line says
   what it matches and what it decides. Here `/menu.yaml` ignores nothing: a file a
   `configMapGenerator` reads is never ignored. A line that ignores a file a build or an applier
   reads still decides, and names the reader: the operator never reads an ignored file, so a
   build that needs it fails.
2. **What the repository says about the folder.** The kustomize builds the operator makes of the
   folder, what they read outside it, and which Flux `Kustomization`s and Argo CD `Application`s
   apply it. One whose source is not known to be this repository may apply it: pass `--self-url`.
3. **Coverage.** Which rule covers each object, by the labels in Git. An object a kustomize build
   renders is answered as it renders, with the namespace and labels the build gives it, and a
   generated one names its generator. The cluster selects by the live object's labels, so under
   `spec.prune.mode: Always` a row marked `*` only says what may happen. An applier that sets
   `targetNamespace`, `postBuild` or another field that changes what the cluster holds makes the
   coverage of what it applies unknown.
4. **Folder checks.** Whether the operator writes into the folder, or each refusal with its fix.
5. **Keeping the folder in sync.** The four circumstances under which `spec.prune.mode: Always`
   is the best way to hold the folder, each checked, missing, unknown, or for you to confirm.
6. **What remains.** What the repository could not tell, and the checks only the cluster can make.
   With a cluster, a section before it estimates the first sync.

The words are defined in [the definitions](../../docs/definitions.md). The design this tool
follows is [the onboarding CLI](../../docs/design/onboarding-cli-improvements.md).

## Read the cluster

`--kubeconfig FILE` or `--context NAME` lets `check` and `new-target` read a cluster, read-only, with
your credential, which may read more or less than the `KubeProvider`'s. They read:

- **the types the cluster serves,** through the operator's own discovery: each kind is served, not
  served (a rule for it fails until its CRD is installed), or served and not mirrored. A kind
  neither the built-in table nor a CRD in the repository names takes its resource name from the
  cluster, so `new-target` writes its rule;
- **the `KubeProvider` and the `GitBranch`,** and whether they admit the `GitTarget` and grant
  every source namespace its rules read, decided by the operator's own admission;
- **the live objects of every collection the rules watch,** for an estimate of the first sync.
  The selectors filter them by their live labels, and the planner the operator's resync runs
  decides, scoped as its sweep is. It runs under `Always`, and under the file's mode when that
  differs: removals and changes by file, additions by object. A list that fails, or a failed
  discovery of a group a rule watches, makes the estimate incomplete, and the check fails with 2.

Name the cluster that holds the `KubeProvider` and the `GitBranch`. With `spec.inCluster`, the rules
watch that same cluster. With `spec.secretRef`, they watch another one, which these commands do not
read: the admission is still checked, and the report says why it gives no served types and no
estimate.

A folder of two ConfigMaps in `kube-public`, against a test cluster that holds neither. Under
`Always` the first sync removes both documents; the default keeps them. The cluster's own
`kube-root-ca.crt`, which the operator never writes, is no addition:

```text
Check of pub.yaml against team-repo

GitTarget kube-public/pub: folder apps/pub, prune mode "OnEvent" (the default)
WatchRule kube-public/pub
  rules[0]: configmaps (apiGroups "") in "kube-public", every object
Cluster: the cluster of kubeconfig context "k3d-gitops-reverser-test-e2e", read with your credential, which may read more or less than the KubeProvider's; it holds for the cluster as it is now

1. Files
  manifest  cm.yaml  2 documents
  Ignore lines:

2. What the repository says about the folder
  Applied by: no Flux or Argo CD object in the analyzed repository applies the folder

3. Coverage, by the labels in Git (prune mode "OnEvent")
   selected  cm.yaml  ConfigMap kube-public/cluster-info  mirrored
   selected  cm.yaml  ConfigMap kube-public/gone-already  mirrored
  Resource names:
    v1 ConfigMap: configmaps, namespaced, from the built-in table; served

4. Folder checks
  Folder checks pass with these patterns for this checkout.

5. Keeping the folder in sync (spec.prune.mode "Always")
  [x] the folder can be a full mirror: checked; a plain folder of manifests
  [x] every manifest is covered, and the rules watch only what you mean: checked; every manifest is selected by its labels in Git; each rule watches every object of its types in its namespace, not only the folder's: no more live objects than the folder holds
  [?] the removals of a first sync under "Always" have been reviewed: for you to confirm; under "Always": 2 documents removed in 1 file, 0 documents changed in 0 files, 0 objects added; review the removals file by file in the estimate
  [?] nothing in the folder is kept by hand in Git alone: for you to confirm; only you know
  Until every circumstance holds, keep the default, "OnEvent", which removes nothing by inference

6. A first sync, estimated from the cluster
  It holds for this checkout, this file as written, and the cluster at the moment of the lists, read with your credential; any of them can change before the GitTarget is applied.
  Under "Always" (complete):
    removes  cm.yaml: ConfigMap kube-public/cluster-info, ConfigMap kube-public/gone-already
  Under "OnEvent" (complete):
    nothing changes
    keeps 2 documents that "Always" would remove

Result: passed (exit 0)
```

`--api-resources FILE` reads a dump that `manifest-analyzer discovery --context NAME > FILE`
wrote: the types its cluster served when it was taken, and no object, so no estimate.

## The guided setup

`init` asks the questions `new-target` needs, one at a time, each with a default: the folder,
from what `scan-repo` finds; the name and namespace; the `GitBranch` and `KubeProvider`; the
suggested lines to keep; whether the rules watch every object of the folder's types or only
objects with a label you name; and whether to keep the folder fully in sync. That question comes
with the four circumstances under which `Always` is the best way to hold the folder, and Enter
chooses `Always` only when the two the CLI checks hold and you confirm the two it cannot.

It then scans again with your answers, asks where to write the file, never inside the folder,
and prints the `new-target` command that gives the same answers:

```text
Rescanned with your answers: folder checks pass for this checkout.
Wrote shop.yaml: a complete configuration. The same setup as one command:
  manifest-analyzer new-target --path apps/shop --name shop --namespace team-a --branch platform/main --provider gitops-reverser/local --prune Always --out shop.yaml ~/src/team-repo
Next: manifest-analyzer check --gittarget shop.yaml ~/src/team-repo
```

Each question has a flag, and a flag you give is a question not asked. `--yes` takes every
default and never chooses `Always`, which only `--prune` sets. Without a terminal, `init` asks
nothing and runs as `new-target`. `--accessible`, or the `ACCESSIBLE` environment variable, asks
plain line prompts, for screen readers. Questions go to stderr: stdout carries nothing.

## For tools

`scan-folder` and `scan-repo` print the versioned JSON report a tool outside this repository reads
(`pkg/manifestanalyzer`; `--format yaml` prints the same document as YAML), also as `--mode
scan-folder` and `--mode scan-repo`. `manifest-analyzer version` prints the release and the
report's `apiVersion`. `check`, `new-target` and `init` print their whole result with `--format
json`; that shape is not a published contract yet.

A refused candidate of `scan-repo` lists the lines `new-target` would suggest for it
(`suggestedIgnoredFiles`), the files a line could clear that get none and why (`notSuggested`), and
whether the lines are enough (`acceptedWithSuggestions`). A refusal no line clears, such as a generator
input that is too large, is in `refusalReasons` alone. A Go program can scan with lines of its own:
`ScanRepo(ctx, root, WithIgnoredFiles("/docs/"))`.
