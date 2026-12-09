# `manifest-analyzer`

`manifest-analyzer` finds the folders of a GitOps repository that could become a `GitTarget`, and
checks a repository against the `GitTarget` and `WatchRule`s a team is about to apply. It answers
what the operator would do with the folder: which files it reads and which it leaves alone, what
the folder's kustomize builds render, which Flux or Argo CD object applies the folder, which rule
covers each object, and whether the folder can be kept fully in sync. It also names what it cannot
tell without the cluster.

It reads the repository and writes nothing to it. It needs no cluster.

## Run it

From a checkout of this repository, with Go installed:

```bash
go run ./cmd/manifest-analyzer --mode check --gittarget onboarding.yaml ~/src/team-repo
```

`onboarding.yaml` is the file the team will apply: one `GitTarget`, and the `WatchRule`s that name
it. Other objects in the file are listed as not checked.

| Flag | Default | What it does |
| --- | --- | --- |
| `--gittarget FILE` | required | The file to check. |
| `--ignore LINE` | none | A `spec.ignoredFiles` line to try after the file's own, without editing the file; repeat it for several. |
| `--self-url URL` | none | A Git URL that addresses this repository; repeat it for several. A Flux `GitRepository` or an Argo CD `Application` whose source has another URL reads another repository, so whether it applies the folder is unknown. `--mode scan-repo` takes it too. |
| `--strict` | off | Also fail on a kind with no known resource name, a manifest outside every rule, or one of unknown coverage. |
| `--format text\|json\|yaml` | `text` | The report for a person, or for a tool. |

The exit code is 0 when the check passes, 1 when the folder checks refuse the folder (or, with
`--strict`, a kind or a manifest's coverage is unknown), and 2 when the file holds a configuration
the API server or the operator refuses.

## Find a starting point

`--mode scan-repo` lists every folder that could become a `GitTarget`: each kustomize build that no
other kustomization includes, and each folder of plain manifests. It ranks nothing. The layout
corpus holds a Flux repository with a folder per cluster, an overlay per environment over a shared
base, and the infrastructure the clusters install:

```bash
go run ./cmd/manifest-analyzer --mode scan-repo --self-url https://github.com/example-org/gitops.git \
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
go run ./cmd/manifest-analyzer --mode check --gittarget coffee.yaml \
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
  [?] the removals of a first sync under "Always" have been reviewed: for you to confirm; this check cannot read the cluster, so it estimates no first sync; to see one, point a first GitTarget at a branch nothing deploys and read its first commit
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

The words are defined in [the definitions](../../docs/definitions.md). The design this tool
follows is [the onboarding CLI](../../docs/design/onboarding-cli-improvements.md).

## For tools

`--mode scan-folder` and `--mode scan-repo` print the versioned JSON report a tool outside this
repository reads (`pkg/manifestanalyzer`; `--format yaml` prints the same document as YAML);
`manifest-analyzer --version` prints the release and the report's `apiVersion`.
`--mode analyze` prints the structural report of one folder, and `--mode discovery` dumps a
cluster's API discovery. `go run ./cmd/manifest-analyzer --help` lists every flag.
