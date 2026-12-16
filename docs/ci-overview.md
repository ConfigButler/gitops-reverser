# CI/CD Overview

The pipeline is split by **trust level**, not by topic. One rule drives the whole design:

> Untrusted (pull-request) code may be built and tested, but it never meets a write
> token, a secret, or publishing credentials.

Everything else follows from that rule. The checks themselves come from the same
[Task graph](tasks-overview.md) you run locally — CI is just `task lint`, `task test`,
and the e2e suite executed inside the same CI container the devcontainer is built from,
so local and CI results cannot drift apart.

## The four trust zones

| Zone | Workflow | Trigger | Secrets | Writes | Purpose |
| --- | --- | --- | --- | --- | --- |
| Untrusted validation | [ci.yml](../.github/workflows/ci.yml) | `pull_request` | none | none | Full contributor validation: containers, lint, unit, e2e, image scan |
| Trusted validation | [release.yml](../.github/workflows/release.yml) → calls `ci.yml` | `push` to `main` | `GITHUB_TOKEN` | `packages` (CI base container + release-grade image digests) | The *same* jobs, plus building the release-grade multi-arch digests (per-arch, by digest) the release tail retags. The instrumented test image stays artifact-only. |
| Release PR | [release-pr.yml](../.github/workflows/release-pr.yml) | `push` to `main`, without waiting for CI | `GITHUB_TOKEN` | the release PR's branch and body | Refresh the open release PR at once; never tags or releases |
| Release & publish | [release.yml](../.github/workflows/release.yml) tail jobs | after trusted validation is green | `GITHUB_TOKEN` + OIDC | packages, releases, attestations | Version (release-please), **retag** the CI-built multi-arch digests to semver + `latest` (zero rebuilds), publish chart, sign, attest |
| Hygiene | [scorecard.yml](../.github/workflows/scorecard.yml) | weekly + `main` | none | security-events | OpenSSF Scorecard supply-chain checks |
| Hygiene | [pr-title.yml](../.github/workflows/pr-title.yml) | `pull_request` (including `edited`) | none | none | The PR title is a Conventional Commit, since it becomes the squash-merge subject release-please classifies |
| Hygiene | [mutation-lab.yml](../.github/workflows/mutation-lab.yml) | nightly + manual | `GITHUB_TOKEN` (read) | none | The mutation-capture lab on its own cluster, compared to its committed corpus ([design](design/mutation-capture-lab-own-cluster.md)) |
| Hygiene | [cache-cleanup.yml](../.github/workflows/cache-cleanup.yml) | weekly + manual | `GITHUB_TOKEN` | `actions` (cache entries) | Delete the image builds' BuildKit cache blobs created more than 30 days ago, so a blob GitHub lost cannot fail every image build until someone deletes it by hand |

These properties are worth calling out:

- **One copy of the validation pipeline.** `ci.yml` runs directly for PRs and is invoked
  by `release.yml` as a [reusable workflow](https://docs.github.com/en/actions/using-workflows/reusing-workflows)
  for pushes to `main`. PR runs and main runs execute the *same jobs from the same file* —
  there is no `pr.yml`/`main.yml` pair that can drift apart.
- **Release only after everything passed.** `release.yml` chains
  `ci → release-please → publish-manifest` with `needs:`. This is deliberate: tags created
  by release-please with `GITHUB_TOKEN` never trigger other workflows (GitHub's recursion
  guard), so a separate tag-triggered release workflow would either silently not run or
  need a PAT. Chaining in one run keeps the guarantee *structural*: nothing can be
  published from a commit that did not pass the full pipeline first. The release tail
  builds nothing — the multi-arch image digests it publishes were built and scanned by the
  `ci` run of the same commit; the release only retags, signs, and attests them.
- **release-please runs in two passes, on purpose.** A GitHub release is created as a
  *draft* so every signed asset can be attached before it goes public (immutable releases
  reject post-publish uploads — see [Release artifacts](#release-artifacts-and-how-to-verify-them)).
  But a draft is invisible to release-please's own "latest release" lookup, so if the
  invocation that cut the draft also opened the *next* release PR, that PR would be computed
  against the whole history and propose a bogus "release everything" version. `release.yml`
  therefore splits the action: the `release-please` job cuts the release with
  `skip-github-pull-request`, and a separate `release-please-pr` job opens the next PR with
  `skip-github-release` **after** `publish-release` has made the release public and visible.
  Same guarantee, correct changelog.
- **The release PR is refreshed without waiting for CI.** On every other push,
  [release-pr.yml](../.github/workflows/release-pr.yml) runs the PR pass at once, so the PR
  lists a merged change minutes after the merge instead of after `release.yml`'s CI. The pass
  is skipped while a draft release exists. release-please aborts on its own while a merged
  release PR is untagged.
- **A run releases only the version its own commit carries.** The release PR can merge while an
  earlier push's run is still in CI. release-please asks GitHub for a merged, untagged release
  PR and ignores which commit the run is for, so on its own it would let that earlier run
  publish artifacts built before the version bump. The `release-please` job therefore reads the
  version from its own checkout: if that version already has a tag, the run releases nothing and
  the run queued behind it cuts the release. `queue: max` on the workflow's concurrency group
  keeps that queued run when more pushes land; by default the newest push cancels it. Before the cut,
  [verify-bundle.sh](../hack/release/verify-bundle.sh) also checks that the chart and
  `install.yaml` carry that version. CI runs the same script on every commit.

## How fork PRs work

GitHub gives fork PRs a read-only `GITHUB_TOKEN` and no secrets. The pipeline adapts by
changing the *delivery* of images, never the *checks*. The instrumented project (test)
image now travels the fork-safe artifact path on **every** run — PR and `main` alike — so
the battle-tested path is the only path. Only the CI base container and the release-grade
digests are pushed, and only on `main`:

```mermaid
flowchart LR
  classDef pr fill:#e8ecff,stroke:#5566aa,color:#000;
  classDef trusted fill:#e6f7e6,stroke:#33aa33,color:#000;

  subgraph BOTH["instrumented test image — PR and main alike"]
    B1["build locally<br/>GOCOVER=1, push: false"]:::pr --> A1["docker save → artifact"]:::pr
    A1 --> C1["later jobs docker load<br/>e2e imports into k3d"]:::pr
  end

  subgraph MAIN["push to main only (trusted)"]
    B2["build-release amd64 + arm64<br/>clean, semver, push by digest"]:::trusted --> R2["ghcr.io candidate digests"]:::trusted
    R2 --> S2["Trivy-scanned;<br/>retagged at release"]:::trusted
  end
```

- The CI base container and the project image are built from the PR's own code, so a PR
  that changes the toolchain is validated against *its own* toolchain.
- The instrumented image travels between jobs as an **artifact** (`docker save`/`docker
  load`) on every run, and e2e imports it into k3d with `IMAGE_DELIVERY_MODE=load` instead
  of pulling. It is never pushed, so no instrumented digest can be mistaken for a
  promotable release candidate.
- Nothing is published from a PR, regardless of origin. Same-repo PRs follow the exact
  same path so the two flavors can't diverge.
- The `image-refresh` e2e lane validates the local build → k3d load → rollout chain with
  a locally built image (`PROJECT_IMAGE` unset), so it works identically on fork PRs.

First-time contributors additionally need a maintainer to approve the workflow run —
that is a GitHub Actions repository setting, the last line of defense for CI-minute
abuse, not something the workflow files control.

## Release artifacts and how to verify them

On a release (release-please PR merged to `main`), `release.yml` publishes. The image
bytes are not rebuilt at release time: `build-release-amd64`/`-arm64` in the `ci` run built
and pushed the per-arch digests (and `image-scan-release` scanned them), and the release
step merges those exact digests into a multi-arch manifest tagged with the semver.
folder-apply, GitOps Reverser's own applier, takes the same route: `build-release-folder-apply`
pushes both architectures under one digest, and the release tags it:

| Artifact | Where | Integrity |
| --- | --- | --- |
| Multi-arch image (`linux/amd64`, `linux/arm64`) | `ghcr.io/configbutler/gitops-reverser` | cosign keyless signature, SLSA build provenance attestation, SPDX SBOM attestation |
| folder-apply image (`linux/amd64`, `linux/arm64`) | `ghcr.io/configbutler/folder-apply` | cosign keyless signature, SLSA build provenance attestation |
| Helm chart | `oci://ghcr.io/configbutler/charts/gitops-reverser` | cosign keyless signature |
| Artifact Hub repository metadata (`charts/artifacthub-repo.yml`) | `oci://ghcr.io/configbutler/charts/gitops-reverser:artifacthub.io` | unsigned; plain OCI artifact pushed with `oras` |
| `crds.yaml`, `install.yaml`, `commitrequest-crd.yaml`, `change-policy.yaml`, `sbom.spdx.json` | GitHub release assets | each signed directly (`<asset>.sigstore.json`) and SLSA-attested (`<asset>.intoto.jsonl`), also uploaded as release assets |

The plain-manifest installer ships as **two** files: `crds.yaml` is applied first, then
`install.yaml` (which contains a custom resource that cannot be created before its CRD exists).
Each is signed and attested independently, so either can be verified on its own. Two more files
serve the other clusters a `KubeProvider` mirrors: `commitrequest-crd.yaml` and `change-policy.yaml`.

Verify an image (also embedded in every release's notes):

```bash
cosign verify \
  --certificate-identity-regexp '^https://github.com/ConfigButler/gitops-reverser/\.github/workflows/release\.yml@refs/heads/main$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/configbutler/gitops-reverser:<version>

gh attestation verify oci://ghcr.io/configbutler/gitops-reverser:<version> \
  --repo ConfigButler/gitops-reverser
```

Verify a release asset (e.g. `install.yaml`) from its downloaded `.sigstore.json` bundle:

```bash
cosign verify-blob \
  --bundle install.yaml.sigstore.json \
  --certificate-identity-regexp '^https://github.com/ConfigButler/gitops-reverser/\.github/workflows/release\.yml@refs/heads/main$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  install.yaml
```

These per-asset signatures/attestations exist specifically so release assets carry their
own verifiable integrity, independent of the OCI registry — the surface OpenSSF Scorecard's
`Signed-Releases` check actually inspects.

Signing is *keyless* (Sigstore): there is no private key to store or leak. The signature
certifies "built by the `release.yml` workflow on `main` of this repository", issued via
GitHub's OIDC identity and logged in the public Rekor transparency log.

## Supply-chain hygiene

- **Every GitHub Action is pinned to a full commit SHA** (with a `# vX.Y.Z` comment);
  Dependabot's `github-actions` ecosystem bumps pin + comment together.
- **Every base image is pinned by digest** (`golang`, `alpine`, `distroless` in
  [Dockerfile](../Dockerfile), `golang-bookworm` in
  [.devcontainer/Dockerfile](../.devcontainer/Dockerfile)); Dependabot's `docker`
  ecosystem keeps the digests moving.
- **Trivy scans images** in every run: on PRs, `image-scan` scans the built project image and
  folder-apply's image (report to the job log); on `main`, `image-scan-release` scans **both**
  shipped arches (`amd64` + `arm64`) of both images by digest and uploads SARIF to code scanning — so the exact bytes a
  release retags are scanned *before* the release. Either way the job fails on CRITICAL
  vulnerabilities that have a fix available.
- **Minimal token permissions** per job; the workflow default is `contents: read`.
- **OpenSSF Scorecard** runs weekly and on every push to `main`.

## Where things are defined

| Concern | Lives in |
| --- | --- |
| What gets checked (lint, unit, e2e, packaging) | [Taskfile-build.yml](../Taskfile-build.yml), [test/e2e/Taskfile-e2e.yml](../test/e2e/Taskfile-e2e.yml) — see [tasks-overview.md](tasks-overview.md) |
| Tool versions | [.devcontainer/Dockerfile](../.devcontainer/Dockerfile) (single source for devcontainer *and* CI) |
| Validation pipeline | [.github/workflows/ci.yml](../.github/workflows/ci.yml) |
| Release pipeline | [.github/workflows/release.yml](../.github/workflows/release.yml), [.github/workflows/release-pr.yml](../.github/workflows/release-pr.yml) |
| Hygiene | [.github/workflows/scorecard.yml](../.github/workflows/scorecard.yml), [.github/workflows/mutation-lab.yml](../.github/workflows/mutation-lab.yml), [.github/workflows/cache-cleanup.yml](../.github/workflows/cache-cleanup.yml), [.github/dependabot.yml](../.github/dependabot.yml) |
| Release process details | [.github/RELEASES.md](../.github/RELEASES.md) |
