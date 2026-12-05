# flux-cluster-inputs

## What this is

A Flux fleet repository in which the cluster supplies the values that make one cluster differ
from another. The repository names the inputs, but none of their values are in Git. A cluster
provisioner such as Terraform or Cluster API writes a `cluster-info` ConfigMap and a kubeconfig
Secret when it creates the cluster. An ExternalSecret fills a Secret from a secret store. A Helm
chart kept in the repository asks the target cluster which APIs it serves, which Kubernetes
version it runs, and which Secret it already holds. This is how fleets stay DRY: a single
`apps/` folder, and per-cluster facts that exist only on the cluster.

## Layout

```yaml
flux-cluster-inputs/
├── clusters/edge-eu/
│   ├── flux-system/                # written by `flux bootstrap`
│   ├── infrastructure.yaml         # Flux Kustomization: applies the ExternalSecret
│   ├── apps.yaml                   # Flux Kustomizations: substituteFrom, kubeConfig, targetNamespace
│   └── kustomization.yaml          # kustomize build file
├── infrastructure/secrets/
│   └── cluster-secrets.yaml        # ExternalSecret -> Secret cluster-secrets (data from a store)
├── apps/
│   ├── frontend/                   # ${region}, ${replicas:=2}, ${api_token}, ${tier}
│   └── metrics/helmrelease.yaml    # local chart, valuesFrom cluster-info
└── charts/metrics/                 # templates use lookup and .Capabilities
```

## What makes it structurally distinct

- **Inputs created when the cluster is created.** `cluster-info` and `edge-eu-kubeconfig` are
  written by whatever provisioned the cluster. No commit ever creates or changes them, and
  re-provisioning the cluster can change them without any commit.
- **A Secret declared in Git, filled from outside.** `infrastructure/secrets/cluster-secrets.yaml`
  is an ExternalSecret, and the Secret it creates feeds `postBuild.substituteFrom`. Git holds the
  Secret's name and where its data comes from; the data itself comes from the secret store.
- **Substitution is per object and per token.** `deployment.yaml` carries `${region}` (no default:
  the Kustomization fails without `cluster-info`), `${replicas:=2}` (a default), `${api_token}`
  (from the store) and `${tier}` (inline). `service.yaml` has no token, so no cluster input can
  change it. `dashboard-config.yaml` carries a literal `${region}` but opts out with
  `kustomize.toolkit.fluxcd.io/substitute: disabled`.
- **The deployment context is an input.** `spec.kubeConfig.secretRef` sends the frontend objects
  to another cluster. Two Kustomizations reading the same folder with different kubeconfigs
  deploy two different objects with the same key.
- **The chart reads the live cluster.** `charts/metrics` renders a ServiceMonitor only where
  `monitoring.coreos.com/v1` is served, picks the PodDisruptionBudget version from the
  Kubernetes version, and keeps a password it finds with `lookup`. helm-controller renders
  against the target cluster, so one commit renders differently on two clusters. Argo CD does not
  support `lookup`, so the same chart behaves differently under it.

## Open questions

- Which of these inputs can a writer read before it plans an edit, and with which credentials?
  `cluster-info` is readable with namespace access, the secret-store values are not readable at
  all, and the served APIs need discovery against the target cluster rather than the management
  cluster.
- When a live `Deployment` shows `region: eu-west-1`, the Git source says `${region}`. Mirroring
  the live value into Git would freeze one cluster's value into every cluster's file. How does an
  edit tell a substituted value from a value someone set?
- Re-provisioning a cluster can change `cluster-info` with no commit. Which open commit windows or
  cached plans does that invalidate?
