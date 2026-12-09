# Support today: the GitOps layout corpus

<!-- GENERATED FILE — DO NOT EDIT. Regenerate with `task gitops-layouts-baseline`. -->

A behavioural baseline: what `manifest-analyzer --mode scan-repo` reports for every
fixture in this corpus, as of the last regeneration. It is **descriptive**. It
records what the tool does today, not what the operator should support — that is
[`docs/design/support-boundary/support-contract.md`](../../../docs/design/support-boundary/support-contract.md).

This file carries no interpretation on purpose. When it disagrees with the support
contract, that disagreement is the backlog.

Reading rules:

- `rc=0` means the scan command succeeded. It does **not** mean the fixture is supported.
- `accepted` / `refused` count reported **candidate folders**, not whole-repository support.
- `scan-repo` is structure-only. It never executes Argo CD, Flux, Helm, SOPS, plugins,
  or remote fetches — so it cannot see a generator's output, a rendered chart, or an
  input set that lives in a Git-host API.
- **A missing candidate matters as much as a refusal**: it means the tool did not
  explain that part of the repository at all.
- Each refusal reason carries in brackets whether anyone can solve it. A refusal that
  changes that answer has changed what a user is told to do about it, which is a boundary
  move like any other and belongs in this diff.

## Summary

| Fixture | rc | Outcome | Accepted | Refused | Layouts | Unsupported constructs | Reported refusal signal |
|---|---:|---|---:|---:|---|---|---|
| 1-desired-state/argocd-app-of-apps | 0 | All reported candidates accepted | 4 | 0 | plain=4 | - | None |
| 1-desired-state/argocd-plain | 0 | Partial | 1 | 1 | plain=2 | - | non-krm-yaml [solvable]: ci-metadata.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles |
| 1-desired-state/flux-monorepo | 0 | All reported candidates accepted | 6 | 0 | kustomize-overlay=2, kustomize-single=4 | - | None |
| 1-desired-state/repo-per-environment | 0 | All reported candidates accepted | 9 | 0 | plain=9 | - | None |
| 2-rendered/argocd-external-helm | 0 | All reported candidates accepted | 3 | 0 | plain=3 | - | None |
| 2-rendered/helm-chart | 0 | No candidates reported | 0 | 0 | - | - | None |
| 2-rendered/helm-environment-values | 0 | All reported candidates accepted | 1 | 0 | plain=1 | - | None |
| 2-rendered/kustomize-overlay-minimal | 0 | All reported candidates accepted | 2 | 0 | kustomize-overlay=2 | - | None |
| 2-rendered/kustomize-overlays | 0 | Partial | 1 | 3 | kustomize-single=1, refused-structural=3 | configMapGenerator-name-hash, namePrefix, nameSuffix, remote-base, secretGenerator | refused-structural [not solvable]: kustomization uses unsupported feature(s): remote-base<br>refused-structural [not solvable]: kustomization uses unsupported feature(s): configMapGenerator-name-hash, nameSuffix, secretGenerator (set disableNameSuffixHash: true in generatorOptions or on the entry)<br>refused-structural [not solvable]: kustomization uses unsupported feature(s): configMapGenerator-name-hash, namePrefix (set disableNameSuffixHash: true in generatorOptions or on the entry) |
| 2-rendered/rendered-manifests | 0 | Partial | 3 | 2 | plain=3, refused-structural=2 | namePrefix | refused-structural [not solvable]: kustomization uses unsupported feature(s): namePrefix<br>refused-structural [not solvable]: kustomization uses unsupported feature(s): namePrefix |
| 3-expanded/argocd-applicationset-directories | 0 | All reported candidates accepted | 5 | 0 | plain=5 | - | None |
| 3-expanded/argocd-applicationset-files | 0 | No reported candidates accepted | 0 | 1 | plain=1 | - | non-krm-yaml [solvable]: deployments/dev/backend.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>non-krm-yaml [solvable]: deployments/dev/frontend.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>non-krm-yaml [solvable]: deployments/production/backend.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>non-krm-yaml [solvable]: deployments/production/frontend.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles |
| 3-expanded/argocd-cluster-inputs | 0 | All reported candidates accepted | 2 | 0 | plain=2 | - | None |
| 3-expanded/argocd-multicluster-matrix | 0 | All reported candidates accepted | 4 | 0 | plain=4 | - | None |
| 3-expanded/flux-cluster-inputs | 0 | All reported candidates accepted | 4 | 0 | kustomize-single=4 | - | None |
| 3-expanded/flux-helmrelease | 0 | All reported candidates accepted | 4 | 0 | kustomize-single=4 | - | None |
| 3-expanded/flux-resourceset-inline | 0 | All reported candidates accepted | 1 | 0 | plain=1 | - | None |
| 3-expanded/flux-resourceset-pull-requests | 0 | All reported candidates accepted | 1 | 0 | plain=1 | - | None |
| 4-machine-written/flux-image-automation | 0 | All reported candidates accepted | 3 | 0 | kustomize-single=3 | - | None |
| 5-opaque/sops-encrypted | 0 | All reported candidates accepted | 3 | 0 | kustomize-single=2, plain=1 | - | None |
| 6-hostile/mixed-and-hostile | 0 | Partial | 3 | 2 | plain=5 | - | non-krm-yaml [solvable]: ci/.gitlab-ci.yml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>non-krm-yaml [solvable]: ci/docker-compose.yml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>mixed-managed-allowlisted [solvable]: kustomization.yaml: managed resource kustomize.toolkit.fluxcd.io/v1/Kustomization/flux-system/apps must not live in the allowlisted build-directive file kustomization.yaml<br>impure-managed-file [solvable]: mixed/bundle.yaml: a file with managed resources may contain only valid KRM documents; document #1 is a non-KRM document<br>+7 more |

## 1-desired-state/argocd-app-of-apps

Reported rc `0`. Accepted `4`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `applications` | `plain` | true | `argocd` | 2/2/0 | none |
| `bootstrap` | `plain` | true | `argocd` | 1/1/0 | none |
| `manifests/backend` | `plain` | true | `backend` | 2/2/0 | none |
| `manifests/frontend` | `plain` | true | `frontend` | 2/2/0 | none |

## 1-desired-state/argocd-plain

Reported rc `0`. Accepted `1`, refused `1`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `apps/frontend` | `plain` | false | `frontend` | 6/6/1 | non-krm-yaml [solvable]: ci-metadata.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles |
| `argocd` | `plain` | true | `argocd` | 1/1/0 | none |

## 1-desired-state/flux-monorepo

Reported rc `0`. Accepted `6`, refused `0`.
Unsupported constructs: `none`.

Read graph:

- `apps/production` reads `apps/base/frontend` (not a candidate)
- `apps/staging` reads `apps/base/frontend` (not a candidate)

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `apps/production` | `kustomize-overlay` | true | `production` | 2/0/0 | none |
| `apps/staging` | `kustomize-overlay` | true | `staging` | 2/0/0 | none |
| `clusters/production` | `kustomize-single` | true | `flux-system` | 7/7/0 | none |
| `clusters/staging` | `kustomize-single` | true | `flux-system` | 7/7/0 | none |
| `infrastructure/configs` | `kustomize-single` | true | `-` | 1/1/0 | none |
| `infrastructure/controllers` | `kustomize-single` | true | `-` | 2/2/0 | none |

## 1-desired-state/repo-per-environment

Reported rc `0`. Accepted `9`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `gitops-dev` | `plain` | true | `-` | 6/6/0 | none |
| `gitops-dev/apps/backend` | `plain` | true | `backend-dev` | 2/2/0 | none |
| `gitops-dev/apps/frontend` | `plain` | true | `frontend-dev` | 2/2/0 | none |
| `gitops-production` | `plain` | true | `-` | 7/7/0 | none |
| `gitops-production/apps/backend` | `plain` | true | `backend-production` | 2/2/0 | none |
| `gitops-production/apps/frontend` | `plain` | true | `frontend-production` | 3/3/0 | none |
| `gitops-staging` | `plain` | true | `-` | 6/6/0 | none |
| `gitops-staging/apps/backend` | `plain` | true | `backend-staging` | 2/2/0 | none |
| `gitops-staging/apps/frontend` | `plain` | true | `frontend-staging` | 2/2/0 | none |

## 2-rendered/argocd-external-helm

Reported rc `0`. Accepted `3`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `applications` | `plain` | true | `argocd` | 3/3/0 | none |
| `extras/ingress-nginx` | `plain` | true | `ingress-nginx` | 2/2/0 | none |
| `platform/cert-manager` | `plain` | true | `argocd` | 2/2/0 | none |

## 2-rendered/helm-chart

Reported rc `0`. Accepted `0`, refused `0`.
Unsupported constructs: `none`.

_No candidate folders reported._

## 2-rendered/helm-environment-values

Reported rc `0`. Accepted `1`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `argocd` | `plain` | true | `argocd` | 2/2/0 | none |

## 2-rendered/kustomize-overlay-minimal

Reported rc `0`. Accepted `2`, refused `0`.
Unsupported constructs: `none`.

Read graph:

- `overlays/production` reads `base` (not a candidate)
- `overlays/staging` reads `base` (not a candidate)

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `overlays/production` | `kustomize-overlay` | true | `frontend-production` | 2/0/0 | none |
| `overlays/staging` | `kustomize-overlay` | true | `frontend-staging` | 2/0/0 | none |

## 2-rendered/kustomize-overlays

Reported rc `0`. Accepted `1`, refused `3`.
Unsupported constructs: `configMapGenerator-name-hash, namePrefix, nameSuffix, remote-base, secretGenerator`.

Read graph:

- `apps/frontend/overlays/production` reads `apps/frontend/base` (not a candidate)
- `apps/frontend/overlays/staging` reads `apps/frontend/base` (not a candidate)

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `apps/backend/base` | `kustomize-single` | true | `-` | 2/2/0 | none |
| `apps/backend/overlays/production` | `refused-structural` | false | `backend-production` | 0/0/0 | refused-structural [not solvable]: kustomization uses unsupported feature(s): remote-base |
| `apps/frontend/overlays/production` | `refused-structural` | false | `frontend-production` | 4/0/2 | refused-structural [not solvable]: kustomization uses unsupported feature(s): configMapGenerator-name-hash, nameSuffix, secretGenerator (set disableNameSuffixHash: true in generatorOptions or on the entry) |
| `apps/frontend/overlays/staging` | `refused-structural` | false | `frontend-staging` | 3/0/0 | refused-structural [not solvable]: kustomization uses unsupported feature(s): configMapGenerator-name-hash, namePrefix (set disableNameSuffixHash: true in generatorOptions or on the entry) |

## 2-rendered/rendered-manifests

Reported rc `0`. Accepted `3`, refused `2`.
Unsupported constructs: `namePrefix`.

Read graph:

- `src/frontend/overlays/production` reads `src/frontend/base` (not a candidate)
- `src/frontend/overlays/staging` reads `src/frontend/base` (not a candidate)

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `argocd` | `plain` | true | `argocd` | 1/1/0 | none |
| `rendered/production` | `plain` | true | `frontend-production` | 3/3/0 | none |
| `rendered/staging` | `plain` | true | `frontend-staging` | 3/3/0 | none |
| `src/frontend/overlays/production` | `refused-structural` | false | `frontend-production` | 3/0/0 | refused-structural [not solvable]: kustomization uses unsupported feature(s): namePrefix |
| `src/frontend/overlays/staging` | `refused-structural` | false | `frontend-staging` | 3/0/0 | refused-structural [not solvable]: kustomization uses unsupported feature(s): namePrefix |

## 3-expanded/argocd-applicationset-directories

Reported rc `0`. Accepted `5`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `apps/backend` | `plain` | true | `backend` | 2/2/0 | none |
| `apps/frontend` | `plain` | true | `frontend` | 2/2/0 | none |
| `apps/platform/monitoring` | `plain` | true | `platform` | 2/2/0 | none |
| `apps/worker` | `plain` | true | `worker` | 1/1/0 | none |
| `bootstrap` | `plain` | true | `argocd` | 1/1/0 | none |

## 3-expanded/argocd-applicationset-files

Reported rc `0`. Accepted `0`, refused `1`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `.` | `plain` | false | `argocd` | 1/1/4 | non-krm-yaml [solvable]: deployments/dev/backend.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>non-krm-yaml [solvable]: deployments/dev/frontend.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>non-krm-yaml [solvable]: deployments/production/backend.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>non-krm-yaml [solvable]: deployments/production/frontend.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles |

## 3-expanded/argocd-cluster-inputs

Reported rc `0`. Accepted `2`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `argocd` | `plain` | true | `argocd` | 1/1/0 | none |
| `bootstrap` | `plain` | true | `argocd` | 1/1/0 | none |

## 3-expanded/argocd-multicluster-matrix

Reported rc `0`. Accepted `4`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `applicationsets` | `plain` | true | `argocd` | 1/1/0 | none |
| `apps/backend` | `plain` | true | `-` | 2/2/0 | none |
| `apps/frontend` | `plain` | true | `-` | 2/2/0 | none |
| `clusters` | `plain` | true | `argocd` | 3/3/0 | none |

## 3-expanded/flux-cluster-inputs

Reported rc `0`. Accepted `4`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `apps/frontend` | `kustomize-single` | true | `-` | 3/3/0 | none |
| `apps/metrics` | `kustomize-single` | true | `monitoring` | 1/1/0 | none |
| `clusters/edge-eu` | `kustomize-single` | true | `flux-system` | 5/5/0 | none |
| `infrastructure/secrets` | `kustomize-single` | true | `flux-system` | 1/1/0 | none |

## 3-expanded/flux-helmrelease

Reported rc `0`. Accepted `4`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `apps/frontend` | `kustomize-single` | true | `-` | 2/1/0 | none |
| `clusters/production` | `kustomize-single` | true | `flux-system` | 7/7/0 | none |
| `infrastructure/controllers/ingress-nginx` | `kustomize-single` | true | `flux-system` | 3/3/0 | none |
| `infrastructure/sources` | `kustomize-single` | true | `flux-system` | 3/3/0 | none |

## 3-expanded/flux-resourceset-inline

Reported rc `0`. Accepted `1`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `tenants` | `plain` | true | `flux-system` | 1/1/0 | none |

## 3-expanded/flux-resourceset-pull-requests

Reported rc `0`. Accepted `1`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `previews` | `plain` | true | `flux-system` | 2/2/0 | none |

## 4-machine-written/flux-image-automation

Reported rc `0`. Accepted `3`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `apps/frontend` | `kustomize-single` | true | `frontend` | 2/2/0 | none |
| `clusters/production` | `kustomize-single` | true | `flux-system` | 2/2/0 | none |
| `infrastructure/image-automation` | `kustomize-single` | true | `flux-system` | 3/3/0 | none |

## 5-opaque/sops-encrypted

Reported rc `0`. Accepted `3`, refused `0`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `apps/frontend` | `kustomize-single` | true | `frontend-production` | 2/2/0 | none |
| `clusters/production` | `plain` | true | `flux-system` | 2/2/0 | none |
| `infrastructure/secrets` | `kustomize-single` | true | `infrastructure` | 1/1/0 | none |

## 6-hostile/mixed-and-hostile

Reported rc `0`. Accepted `3`, refused `2`.
Unsupported constructs: `none`.

| Candidate | Layout | Accepted today | Namespace | rendered/editable/non-KRM | Refusal reasons |
|---|---|---|---|---|---|
| `.` | `plain` | false | `backend` | 7/7/5 | non-krm-yaml [solvable]: ci/.gitlab-ci.yml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>non-krm-yaml [solvable]: ci/docker-compose.yml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles<br>mixed-managed-allowlisted [solvable]: kustomization.yaml: managed resource kustomize.toolkit.fluxcd.io/v1/Kustomization/flux-system/apps must not live in the allowlisted build-directive file kustomization.yaml<br>impure-managed-file [solvable]: mixed/bundle.yaml: a file with managed resources may contain only valid KRM documents; document #1 is a non-KRM document<br>impure-managed-file [solvable]: mixed/bundle.yaml: a file with managed resources may contain only valid KRM documents; document #2 is an empty document<br>foreign-file [solvable]: mixed/deployment.json: foreign file mixed/deployment.json is not a managed manifest; remove it or name it in spec.ignoredFiles<br>invalid-yaml [solvable]: templates/deployment.yaml: invalid YAML: yaml: line 21: did not find expected key<br>non-krm-yaml [solvable]: values.yaml: YAML with no recognized role; remove it, or name it in spec.ignoredFiles |
| `crossplane` | `plain` | true | `-` | 1/1/0 | none |
| `kro` | `plain` | true | `-` | 1/1/0 | none |
| `mixed` | `plain` | false | `-` | 3/3/2 | impure-managed-file [solvable]: bundle.yaml: a file with managed resources may contain only valid KRM documents; document #1 is a non-KRM document<br>impure-managed-file [solvable]: bundle.yaml: a file with managed resources may contain only valid KRM documents; document #2 is an empty document<br>foreign-file [solvable]: deployment.json: foreign file deployment.json is not a managed manifest; remove it or name it in spec.ignoredFiles |
| `secrets` | `plain` | true | `backend` | 1/1/0 | none |
