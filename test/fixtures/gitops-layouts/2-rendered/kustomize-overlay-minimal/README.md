# kustomize-overlay-minimal

The **minimal** kustomize overlay: an overlay whose kustomization declares nothing but a
`namespace`, a `resources:` pointing at a base **outside its own subtree** (`../../base`), and
an `images:` entry. No `namePrefix`/`nameSuffix`, no patches, no generators.

It exists to make the `kustomize-overlay` layout observable on its own. `rendered-manifests` and
`kustomize-overlays` use `namePrefix`, a hashed generator or a remote base, so `refused-structural`
fires first and hides the overlay verdict; `flux-monorepo` reaches the same verdict through its
strategic-merge patches, which are tolerated as build context. Here both overlays are accepted as
`kustomize-overlay`: a base read from outside the subtree, shared by two render roots, is read and
never written.

```yaml
base/                       # the shared base (a Deployment + a Service)
  kustomization.yaml
  deployment.yaml
  service.yaml
overlays/
  production/               # namespace + images over ../../base, nothing else
    kustomization.yaml
  staging/                  # same shape, different namespace + tag
    kustomization.yaml
```

## What it forces

- **Renderability by reading past the subtree.** An operator pointed at `overlays/production`
  must read `../../base` to render it. That is render-root scoping's read half: reads reach
  shared context; writes stay in `spec.path`. See
  [`docs/design/support-boundary/render-root-scoping.md`](../../../../../docs/design/support-boundary/render-root-scoping.md).
- **Fan-in.** `base/` is reached by both overlays, so it is shared context no single overlay
  may edit in place — the write-fan-in = 1 invariant.
- **Edit-through.** An image tag bump on the rendered Deployment belongs on the overlay's
  `images:` entry, never in the read-only base.

This fixture records no verdict; the current analyzer report for it lives in
[`../../support-today.md`](../../support-today.md).
