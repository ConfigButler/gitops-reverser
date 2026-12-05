# argocd-cluster-inputs

## What this is

An Argo CD fleet in which the clusters themselves are inputs. Clusters are registered with
`argocd cluster add`, or by the provisioner, when they are created. That writes an Argo CD cluster
Secret into the `argocd` namespace, never into this repository. An ApplicationSet clusters
generator turns every matching registered cluster into an Application, and the labels and
annotations on its cluster Secret become Helm parameters. A hand-written Application targets one
named cluster and reads Argo CD's build environment. A local chart picks API versions from the
destination's Kubernetes version.

## Layout

```yaml
argocd-cluster-inputs/
├── bootstrap/edge-fleet.yaml       # ApplicationSet: clusters generator, labels -> parameters
├── argocd/frontend-canary.yaml     # Application: named destination, $ARGOCD_APP_NAME, $KUBE_VERSION
└── charts/frontend/                # local chart; ingress version follows .Capabilities.KubeVersion
```

## What makes it structurally distinct

- **The set of Applications is decided outside Git.** Registering a cluster with the label
  `fleet.example-org/tier: edge` creates an Application, and deregistering it removes one, with no
  commit. Compare [argocd-multicluster-matrix](../argocd-multicluster-matrix/), whose cluster
  Secrets are committed.
- **Cluster metadata becomes values.** The region label and the ingress-domain annotation on the
  cluster Secret become `region` and `ingress.host`. Changing a label on a registered cluster
  changes a deployed object.
- **The build environment is an input.** `$ARGOCD_APP_NAME` is the Application's own name, set by
  Argo CD. `$KUBE_VERSION` is the destination cluster's version. Both are substituted into Helm
  parameters by the repo server.
- **The destination cluster's version picks the API.** `templates/ingress.yaml` renders
  `networking.k8s.io/v1` or `v1beta1` depending on the Kubernetes version Argo CD passes to Helm,
  which is the version of the destination cluster.

## Open questions

- A deployed Deployment carries `region: eu-west-1`. Its source is a template expression over a
  cluster Secret's label. What would an edit to that field even mean in Git?
- The graph can say which Applications a registered cluster creates only for clusters it can see.
  Without read access to the `argocd` namespace, can any tool tell how many Applications this
  repository deploys?
- An upgrade of a destination cluster changes the rendered Ingress with no commit. Which cached
  render, plan or admission decision must that invalidate?
