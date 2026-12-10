# Automated Release Guide

Complete guide to GitOps Reverser's automated release system with semantic versioning.

## Quick Start

### Prerequisites Setup

**Required:** Enable GitHub Actions to create pull requests.

#### If the Setting is Greyed Out

Your organization has disabled this at the org level. Enable it in this order:

1. **Organization Settings** (requires admin/owner permissions):
   - Go to: `https://github.com/organizations/YOUR_ORG/settings/actions`
   - Under "Workflow permissions": ✅ **"Allow GitHub Actions to create and approve pull requests"**
   - Click **Save**

2. **Repository Settings** (should now be available):
   - Go to: `https://github.com/YOUR_ORG/gitops-reverser/settings/actions`
   - Under "Workflow permissions": ✅ **"Allow GitHub Actions to create and approve pull requests"**
   - Click **Save**

### Test the Setup

```bash
# Create a test commit
git commit --allow-empty -m "feat: test automated releases"
git push origin main
```

Expected outcome:

1. Release PR created or refreshed for v0.2.0 within a minute, without waiting for CI
2. CI runs (lint, unit tests, e2e)
3. Merge PR → once CI passes on the merge, GitHub Release + Docker images published

---

## How It Works

### The Release Flow

```text
Push to main
    ├─→ [release-please analyzes commits → Create/Update Release PR]   (release-pr.yml, at once)
    └─→ [CI: Build & Test + E2E]                                        (release.yml)
            ↓ (tests pass, and this push merged the Release PR)
        [Create GitHub Release + Tag (draft)]
            ↓
        [Retag CI-built images to semver + latest, sign, attest → publish the release]
```

> Right after a release, the next Release PR is opened by a **second release-please pass** that
> runs *after* the release is published, so it never sees the still-draft release. See
> [What Happens When You Push](#what-happens-when-you-push).

### What Happens When You Push

**On every push to `main`:**

1. **CI Tests Run** (`.github/workflows/release.yml` calls the reusable
   `.github/workflows/ci.yml` — the same jobs every PR runs):
   - Lint: `task lint` (golangci-lint, hadolint, actionlint, helm lint)
   - Unit tests: `task test` (with the coverage ratchet)
   - E2E tests: the Ginkgo suite in a k3d cluster, plus the project image scan

2. **Release handling**: release-please runs as **separate passes**:
   - **PR pass, at once** (`.github/workflows/release-pr.yml`): analyze commits since the last
     release, determine the version bump, and create/update the Release PR
     (`skip-github-release`). It does not wait for CI: it only rewrites the PR, and the release
     itself still waits for CI on the commit that merges it. It is skipped while a draft
     release exists, and release-please aborts it on its own while a merged Release PR is
     not yet tagged.
   - **Cut pass** (`release-please` job in `release.yml`, if tests pass): if the previous
     Release PR was merged, cut its GitHub Release (created as a *draft*, see step 4). This
     pass uses `skip-github-pull-request`, so it does **not** open the next PR. It does nothing
     when the version in its own commit is already tagged, so you can merge the Release PR while
     an earlier push is still in CI: the Release PR's own run, queued behind it, cuts the release.
   - **PR pass after a release** (`release-please-pr` job in `release.yml`): open the next
     Release PR **after** the release is published, so it sees the just-published release
     instead of the draft. Without this split, the run that cut a draft would open a PR
     computed against the whole history and propose a bogus "release everything" version.

3. **Release PR Contents**:
   - Auto-generated CHANGELOG.md updates
   - Updated `charts/gitops-reverser/Chart.yaml` versions
   - Summary of all changes

4. **When Release PR is Merged**:
   - GitHub Release created with tag (e.g., `v0.2.0`) — first as a **draft**, so every signed
     asset (`crds.yaml`, `commitrequest-crd.yaml`, `install.yaml`, SBOM, `.sigstore.json` signatures,
     `.intoto.jsonl` attestations)
     can be attached before it goes public; immutable releases reject post-publish uploads, so
     `publish-release` flips the draft to published only after every asset is in place.
   - The linux/amd64 + linux/arm64 image digests already built and scanned by that
     commit's CI run are **retagged** (not rebuilt) as `0.2.0`, `0.2`, `0`, `latest` on
     `ghcr.io`, then cosign-signed with SLSA provenance + SPDX SBOM attestations

---

## Conventional Commits

### Format

```text
<type>(<optional scope>): <description>

[optional body]

[optional footer(s)]
```

### Commit Types & Version Bumps

| Type | Version Bump | Example |
|------|--------------|---------|
| `feat` | **Minor** (0.1.0 → 0.2.0) | `feat(controller): add multi-repo support` |
| `fix` | **Patch** (0.1.0 → 0.1.1) | `fix(webhook): handle timeout` |
| `feat!` or `BREAKING CHANGE:` | **Major** (0.1.0 → 1.0.0) | `feat!: redesign API` |
| `docs` | No bump | `docs: update README` |
| `style` | No bump | `style: format code` |
| `refactor` | No bump | `refactor: simplify logic` |
| `perf` | **Patch** (0.1.0 → 0.1.1) | `perf: optimize loop` |
| `test` | No bump | `test: add unit tests` |
| `build` | No bump | `build: update deps` |
| `ci` | No bump | `ci: improve workflow` |
| `chore` | No bump | `chore: update .gitignore` |
| `revert` | **Patch** (0.1.0 → 0.1.1) | `revert: undo feature X` |

### Examples

**Feature (Minor Bump):**

```bash
git commit -m "feat(controller): add multi-repository support

Allows configuring different Git repos for different namespaces,
improving flexibility in audit trail organization.

Closes #42"
```

**Bug Fix (Patch Bump):**

```bash
git commit -m "fix(webhook): prevent race condition in event queue

The event queue could process events out of order. This adds proper locking.

Fixes #123"
```

**Breaking Change (Major Bump):**

```bash
git commit -m "feat!: redesign GitRepoConfig API

BREAKING CHANGE: The GitRepoConfig CRD uses a different schema.
Users must migrate using the provided script.

Migration guide: docs/migration-v1.md"
```

---

## Troubleshooting

### Error: "GitHub Actions is not permitted to create or approve pull requests"

**Solution:** Enable at org level first (if greyed out), then repo level.
See [Prerequisites Setup](#prerequisites-setup) above.

### No Release PR Created

**Check:**

- ✅ The `Release PR` workflow (`release-pr.yml`) ran for the push and its PR step did not skip.
  It skips while a draft release exists (see its run notice), and release-please logs
  "untagged, merged release PRs outstanding" while a merged Release PR waits for its release.
  Passing CI is not needed: this pass does not wait for it.
- ✅ Commit used conventional format (`feat:`, `fix:`, etc.)
- ✅ Pushed to `main` branch
- ✅ GitHub Actions has PR creation permissions

**Retry:**

```bash
# Check workflow status
gh run list --branch main --limit 5

# Re-run failed workflow
gh run rerun <run-id>

# Or push new commit
git commit --allow-empty -m "feat: trigger release"
git push origin main
```

### Tests Failed

Release process won't proceed if tests fail. Fix tests first:

```bash
# Run tests locally
make lint
make test
make test-e2e

# Fix issues, then push
git add .
git commit -m "fix: resolve test failures"
git push origin main
```

### Wrong Version in Release PR

**Causes:**

- Multiple commit types (most significant wins)
- `!` or `BREAKING CHANGE:` triggers major bump
- `.release-please-manifest.json` out of sync

**Solution:** Edit Release PR version or close it and retrigger.

### Release PR Contains the Entire History

**Symptom:** the release PR proposes an unexpectedly large bump and a changelog that
re-announces releases that already shipped. The Release Please job log names the cause:

```text
✔ No latest release found for path: ., component: , but a previous version (0.40.0)
  was specified in the manifest.
```

**Cause:** release-please anchors on published GitHub Releases and falls back to git
tags. `release-please-config.json` sets `draft: true`, which the publish jobs need so
they can attach assets before immutable releases freeze the release. So a publish job
that fails leaves the release as a **draft**, and a draft is skipped by the release
search *and* creates no tag. `.release-please-manifest.json` still names the version,
leaving release-please with a version it cannot anchor, so it collects every commit in
the repository.

Do not merge that PR: it burns a version number on a changelog of already-released work.

**Solution:** supply the missing anchor. A bare lightweight tag is enough: release-please
falls back to tags, so no GitHub Release is required.

```bash
# The SHA is the "chore(main): release X.Y.Z" merge commit for the stranded version.
git tag vX.Y.Z <release-commit-sha>
git push origin vX.Y.Z

# Close the oversized PR and drop its branch so a fresh one is generated, not amended.
gh pr close <pr-number> --delete-branch

# Re-run the Release Please job, then confirm the new PR is the expected patch bump.
gh run rerun <run-id> --job <job-id>
```

Then resolve the stranded draft. Delete it with `gh release delete vX.Y.Z --yes` (which
leaves the tag in place) when the assets it is missing should ship in the next release.
Publishing it instead freezes a release whose own notes link to assets it does not carry.

`last-release-sha` does not rescue this: release-please reads it only as a top-level key,
and this repo's copy sits under `packages["."]`, where it is ignored.

### A merged PR is missing from the changelog

**Symptom:** a `feat` or `fix` merged since the last release has no changelog line, and none
of its breaking changes appear. The Release Please job log says nothing at its default level.

**Cause:** release-please parses each commit with `@conventional-commits/parser` and, when the
parse throws, drops the whole commit with only a debug log. A body line that starts with a word
followed by nested parentheses, such as `` `^([0-9]+(\.[0-9]+)?`` or `f(a(b))`, reads as an
unclosed `type(scope` token and throws. The squash body carries every commit message on the
branch, so one such line in any commit is enough. This dropped #388 from 0.50.0.

**Prevention:** the "Squash message parses" check in `pr-title.yml` rebuilds the squash message
and parses it before merge. Fix a failure by indenting the named line, or starting it with other
text, in the commit that holds it. To check a branch locally:

```bash
(cd hack/release-notes && npm ci --ignore-scripts)
hack/release-notes/squash-message.sh origin/main HEAD "<PR title>" | node hack/release-notes/check.mjs
```

`squash-message.sh` builds the message the way GitHub does for this repository: a single-commit PR
squashes to that commit's own message, and the PR title is not used; several commits squash to the
PR title over the bulleted commit messages. `hack/release-notes/test.sh` covers both shapes.

**Repair after a release:** add the missing entries to that release's section of `CHANGELOG.md`
by hand (release-please only prepends, so it never rewrites them) and edit the GitHub Release
notes to match.

### Docker Build Failed

**Check:**

- Build logs in Actions tab
- Multi-arch build issues (amd64/arm64)
- Registry authentication (GITHUB_TOKEN permissions)

```bash
# View logs
gh run view --log

# Manually retrigger
gh run rerun <run-id>
```

---

## Best Practices

### 1. Write Clear Commit Messages

✅ **Good:**

```bash
feat(controller): add support for custom branch names

Users can now specify different branch names for different GitRepoConfigs,
allowing more flexible repository organization.
```

❌ **Bad:**

```bash
add stuff
fix bug
wip
```

### 2. Use Scopes

Indicate which component is affected:

- `feat(controller): ...`
- `fix(webhook): ...`
- `docs(readme): ...`
- `test(integration): ...`

### 3. One Concern Per Commit

```bash
git commit -m "feat(controller): add multi-repo support"
git commit -m "docs: document multi-repo config"
git commit -m "test: add multi-repo tests"
```

### 4. Review Release PRs Carefully

Before merging:

- ✅ Verify changelog accuracy
- ✅ Check version bump is appropriate
- ✅ Ensure all commits are included
- ✅ Confirm breaking changes are documented

### 5. Coordinate Breaking Changes

For major version bumps:

1. Discuss in an issue first
2. Add migration guide to `docs/`
3. Update relevant documentation
4. Announce in discussions/Slack

---

## Files & Configuration

### Auto-Updated Files

These are automatically updated by release-please:

- `.release-please-manifest.json` - Current version
- `charts/gitops-reverser/Chart.yaml` - Helm chart versions
- `CHANGELOG.md` - Auto-generated changelog

### Configuration Files

Don't modify these without understanding the impact:

- `release-please-config.json` - Semantic versioning rules
- `.github/workflows/ci.yml` - Validation pipeline (PRs + reused on main)
- `.github/workflows/release.yml` - Release/publish pipeline (push to main)

See [docs/ci-overview.md](../docs/ci-overview.md) for the full CI/CD design.

---

## Manual Release (Emergency Only)

If automation fails completely:

```bash
# 1. Tag the commit
git tag -a v0.2.1 -m "Release v0.2.1"
git push origin v0.2.1

# 2. CI will build and push Docker images

# 3. Create GitHub Release
gh release create v0.2.1 \
  --title "v0.2.1" \
  --notes "Emergency release: fix critical bug"
```

**Note:** Manual releases should be rare. Fix the automation instead.

---

## References

- [Conventional Commits Specification](https://www.conventionalcommits.org/)
- [Semantic Versioning](https://semver.org/)
- [Release Please Documentation](https://github.com/googleapis/release-please)
- [`CONTRIBUTING.md`](../CONTRIBUTING.md) - Full commit guidelines
- [`README.md`](../README.md#automated-releases) - Quick reference

---

## Questions?

1. Check this document first
2. Review existing Release PRs for examples
3. Check GitHub Actions logs for errors
4. Open an issue or discussion if stuck
