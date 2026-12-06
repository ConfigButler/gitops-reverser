# Kilo Code Implementation Rules for GitOps Reverser

## COMMUNICATION STYLE

- **Be concise and direct** - Avoid repetitive explanations
- **Focus on actions, not discussions** - Show progress through tool use, not lengthy descriptions
- **Skip conversational phrases** - No "Great!", "Certainly!", "Okay!" - get straight to the point
- **One clear message per concept** - Don't repeat the same information in different ways

## PULL REQUESTS

- Use a concise Conventional Commit-style PR title: `type(scope): imperative summary`, or omit the scope
  when none adds useful context.
- Describe the final branch state, not the sequence of commits used to reach it.

## WORK IN THE LOCAL WORKSPACE

- Work in the main checkout the user has open in the editor (`/workspaces/gitops-reverser2`), on
  the branch of the task, whenever you can, so the user can follow the changes while you make
  them, not only after you finish.
- Use a separate worktree only when another session is actively working in the main checkout
  (check before switching its branch), and switch the main checkout to your branch as soon as it
  is free again.

## MANDATORY PRE-COMPLETION VALIDATION

**CRITICAL**: These commands MUST pass before any implementation is considered complete:

Exception: if the change is **markdown/docs-only** and does not modify Go code, generated manifests,
Helm/chart behavior, Taskfiles, CI, shell scripts, or any executable/test configuration, you do
**not** need to run the full validation suite below. In that case run `task lint-docs`, which is the
whole gate for such a change, and follow [`docs/style-guide.md`](./docs/style-guide.md).

Run the e2e commands sequentially, not in parallel!

```bash
task lint      # Must pass golangci-lint checks
task test      # Must pass all unit tests + the coverage ratchet (see TESTING REQUIREMENTS)
task test-e2e  # Must pass end-to-end tests
```

### When to push

Commit and push as soon as `task lint` and `task test` pass, in one step. Do not hold a push for
`task test-e2e`, and do not leave commits local: CI takes about half an hour, so every commit that
waits locally costs a full CI cycle later. CI runs the e2e legs on the pushed branch, and a green
GitHub run is the goal. Keep the local e2e run going as an early warning (or read the CI legs) and
fix forward if it fails. The PR is not ready until e2e is green.

There is no exception for risk or size: a change to the Git write path (`internal/git/`),
watch/stream plumbing or the release and CI workflows is pushed the same way.

`task lint` also runs `actionlint` on every workflow under `.github/workflows/` (via the
`lint-actions` task) and `hadolint` on the Dockerfiles (via `lint-dockerfiles`), so a
workflow or Dockerfile change is covered by the normal lint gate; you can also run
`task lint-actions` or `task lint-dockerfiles` directly. `actionlint`, `hadolint`, and
`golangci-lint` all ship in the devcontainer image.

`trivy` ships there too, behind `task scan-image` — the same command CI runs to gate the
built image, so a scan failure can be reproduced locally instead of by pushing:

```bash
task scan-image SCAN_ARCHIVE=project-image.tar     # a docker-archive tarball
task scan-image SCAN_IMAGE=ghcr.io/example/img:tag # or an image reference
```

It is not part of `task lint`: it needs an image to scan, which a lint run has no reason
to build. Suppressions live in [`.trivyignore.yaml`](./.trivyignore.yaml), each with a
justification and an expiry date. A devcontainer built before `trivy` was added to the
image does not have it — rebuild the container if the task reports it missing.

It also runs the documentation checks via `task lint-docs`, which is three tasks:
`lint-doc-links` (`hack/doccheck`, every tracked file), `lint-markdown` (markdownlint-cli2,
every tracked file), and `lint-prose` (Vale, against
[`docs/style-guide.md`](./docs/style-guide.md)). Only prose gates a subset — the files
[`.docs-lint-scope`](./.docs-lint-scope) lists — so editing an unlisted document fails no prose
check; run `vale` on what you touch anyway.
`task lint-markdown-fix` applies the mechanical half. Both tools ship in the devcontainer image.
See [Documentation checks](./CONTRIBUTING.md#documentation-checks).

## PRE-IMPLEMENTATION BEHAVIOR

1. **Check Docker availability for e2e tests**: Before running `task test-e2e`, verify Docker is
   running with `docker info` or ask user to start Docker daemon if needed
2. **Always read project context first**: Use `read_file` to understand existing patterns in target directories
3. **Search for similar implementations**: Use `search_files` to find existing patterns before writing new code
4. **Follow established architecture**: Maintain consistency with `internal/` directory structure

## CODE QUALITY REQUIREMENTS

- Follow Go naming conventions and add godoc comments for exports
- Maintain 120-character line limit (enforced by `.golangci.yml`)
- Use consistent error handling patterns from existing codebase
- Cover new code with tests; total coverage must not regress (see TESTING REQUIREMENTS)
- Write table-driven tests where appropriate

## COMPONENT-SPECIFIC RULES

### Controller Code (`internal/controller/`)

- Follow kubebuilder patterns and annotations
- Implement idempotent reconciliation logic
- Add appropriate RBAC markers
- Handle finalizers for cleanup

### Webhook Code (`internal/webhook/`)

- It is the audit ingress and the push receiver: HTTP handlers for what kube-apiserver and Git
  hosts post. GitOps Reverser ships no admission webhook; validation lives in the schema, CEL and
  the reconciler (`docs/spec/where-validation-lives.md`)

### API Changes (`api/v1alpha3/`)

- Add kubebuilder validation tags
- Include JSON tags and field descriptions
- Run `task manifests` to update CRDs
- Test CRD installation and usage
- **Keep CRD descriptions to the contract.** A doc comment on a type or field becomes the
  `kubectl explain` text, so it should say what the field does, what its values mean, and the
  gotchas — not why it was designed that way. Put design rationale in a comment block separated
  from the doc comment **by a blank line**: Go does not treat it as the doc comment, so
  controller-gen leaves it out of the schema while it stays in the source.
- **Write CRD descriptions in one house style**, for an operator reading `kubectl explain`:
  the first sentence says what the field is or does (`GitBranchRef names the GitBranch ...`);
  then what omitting it does (`Omitted, ...`, or `Defaults to "5s".` for a schema default);
  then the gotchas; immutability last (`Immutable: delete and recreate the X to change it.`).
  Field paths bare (`spec.prune.mode`), literal values in double quotes (`"Reapply"`), no
  backticks, no capitals for emphasis, no em dashes, no `docs/` paths and no implementation
  vocabulary the reader cannot see (branch worker, fact index). Aim for under 80 words; the few
  fields that need more get short paragraphs. Keep every line of doc comment text to 76
  characters, measured after the `//` prefix and its space: `kubectl explain` keeps each line break and wraps every
  line again, so a longer line leaves its last words on a line of their own
  ([measurements](./docs/facts/crd-descriptions-in-kubectl-explain.md)). `task lint` checks
  it (`lint-api-doc-width`). Use `-` bullets, continued with a two-space indent, when the
  reader compares values or cases; keep prose where there is no choice. Conditions open with `Conditions are the latest
  observations of this <Kind>'s state.` and `spec`/`status` with `defines the desired/observed
  state of <Kind>.` An array item's Go type doc is also user-visible: it becomes `items`.
- **Where that block goes matters, and getting it wrong fails silently.** On a FIELD, put it above
  the doc comment. On a TYPE, put it above the `+kubebuilder:` marker block, never between the
  markers and the doc — that displaces the markers and they are dropped without any error
  (a `+kubebuilder:resource:scope=Cluster` was silently lost this way, flipping a CRD to
  Namespaced). After editing API comments, confirm only descriptions moved:
  regenerate into a scratch dir with `controller-gen crd paths=./api/... output:crd:artifacts:config=<dir>`,
  then compare against `config/crd/bases` with every `description` key stripped from both.

### Git Operations (`internal/git/`)

- Handle Git errors gracefully
- Implement proper conflict resolution
- Add race condition protection
- Use temporary directories for testing

### CI Workflows (`.github/workflows/`)

- After editing any workflow, run `task lint-actions` to catch errors with
  `actionlint` before pushing
- A workflow-only change still counts as a CI/config change, so it is **not**
  covered by the markdown/docs-only validation exception

## TESTING REQUIREMENTS

- Cover new code with tests (both positive and negative cases)
- Add integration tests for complex workflows
- Follow naming convention: `TestFunctionName_Scenario(t *testing.T)`

### Coverage

- `task test` runs `cover-check`, a self-ratcheting gate: it fails if total unit coverage drops
  more than a small tolerance below `.coverage-baseline` (a committed high-water mark).
- When coverage improves, `cover-check` auto-raises `.coverage-baseline`. **Commit the bumped file**
  so the floor advances; otherwise the change is just discarded.
- e2e coverage of the deployed controller: `E2E_COVERAGE=1 task test-e2e` then
  `task e2e-coverage-collect` (writes `e2e-cover.out`).
- On PRs, Codecov reports the merged `unit` + `e2e` coverage (`codecov.yml`); its project status is
  a non-regression ratchet (compared to the base commit).

## DOCUMENTATION UPDATES

- Update README.md for user-facing changes
- Add/update godoc comments for all exports
- Update API documentation if modifying webhook behavior
- Update API documentation if modifying CRDs

### `docs/UPGRADING.md` is read AFTER the release ships

Nobody reads an upgrade guide before the version exists. Write every entry in the present
tense, describing the release the reader is upgrading to as something that already is:
"`schemaVersion` is gone; `apiVersion` replaces it", never "will be removed" or "now
gains". Do not mark an entry `Unreleased` or `(next minor)` — by the time it is read, both
are false, and a heading that says "Unreleased" about a change shipped six versions ago is
worse than no heading. Name what changed, not when it is going to.

## VALIDATION SEQUENCE

For markdown/docs-only edits, skip this full sequence unless the documentation change depends on or
describes behavior you also changed in code/config during the same task.

1. `task fmt` - Format code
2. `task generate` - Update generated code (if needed)
3. `task manifests` - Update CRDs (if API changes)
4. `task vet` - Run go vet
5. `task lint` - Run golangci-lint (**MANDATORY**)
6. `task test` - Run unit tests (**MANDATORY**)
7. `task test-e2e` - Run e2e tests (**MANDATORY**, but see [When to push](#when-to-push): it
   gates the PR being ready, never the push)

## FAILURE HANDLING

- If `task lint` fails: Run `task lint-fix` first
- If tests fail: Fix issues; keep total coverage at or above `.coverage-baseline` (commit the bump
  when it auto-raises)
- If e2e fails: Check k3d cluster setup and Docker availability
- If Docker not available: Ask user to start Docker daemon before running e2e tests

## REFERENCES

- Contributing guide: [`CONTRIBUTING.md`](./CONTRIBUTING.md)
- In the devcontainer, agents may use `gh` in read-only mode when the repo-root `.env` sets
  `GH_TOKEN`. That `.env` file is optional, local-only, and must never be committed.
