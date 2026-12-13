# Render fidelity: red-first scenarios and fixtures

> **design + implementation record** — the executable examples for
> [render-fidelity.md](render-fidelity.md). They are deliberately separate from the
> layout corpus: the layout corpus has repository bytes but no corresponding live
> objects, while fidelity is a render-**vs-live** claim.

The predicate fixtures, the writer tests and the Flux end-to-end spec below are implemented. A hand-written
unit test that constructs only the happy path is not an adequate substitute: the two regressions this
fence exists to prevent are both plausible-looking shortcuts.

## 1. Fixture boundary

The implemented self-contained fixture suite is:

```text
internal/manifestanalyzer/testdata/render-fidelity/
  <case>/
    git/                  # the exact tracked tree; may contain kustomization.yaml
    live.yaml             # the sanitized live object(s), one or more YAML documents
    want.yaml             # condition result and the stable diagnostic field paths
```

The test renders `git/` with the same `renderRoot` path production uses; it does **not**
check in a second, hand-maintained `render.yaml`. `want.yaml` expresses only what the
test owns:

```yaml
condition: "True" # or "False"
reason: "Succeeded" # or "RenderDoesNotMatchLive"
divergences:
  - file: deployment.yaml
    field: spec.template.spec.containers[app].env[REGION].value
    token: ${REGION}
```

The field notation is diagnostic output, not an API for locating arbitrary edits. The
comparison itself walks parsed structured values and treats presence as significant:
a rendered token whose live field is absent or `null` is a divergence too.

Do **not** add these cases to `test/fixtures/gitops-layouts/`. That corpus answers
whether a Git layout is structurally supported; it cannot answer whether a particular
orchestrator output matches its render. These fixtures are a live-pair corpus.

## 2. Predicate fixtures — start here

Each row is a committed fixture directory and a table-driven subtest. The first eight
must be red before `diverges(render, live)` exists.

| Fixture | Git/render shape | Live shape | Expected | Why it is load-bearing |
|---|---|---|---|---|
| `plain-postbuild-token` | Plain Deployment env value `${REGION}` | `us-east` | `False`, one divergence | The corruption case: no kustomize document model is required. |
| `literal-crd-description` | CRD schema description `${var:=default}` | Same literal description | `True` | Regression for the reverted structural fence. A description is a parsed value, not an excluded field. |
| `literal-kro-template` | KRO template `${schema.spec.replicas}` | Same literal template | `True` | A non-CRD literal-token guardrail. |
| `literal-nginx-config` | ConfigMap data `${host}` | Same literal data | `True` | A template/config file that legitimately keeps a token. |
| `comment-only-token` | Comment contains `${REGION}`; values do not | Same object | `True` | Proves the walk reads parsed values, not YAML bytes. |
| `native-dollar-paren` | `$(POD_IP)` / unresolved `$(FOO)` value | Same or different literal value | `True` | Brace-only matching must not classify Kubernetes or kustomize vars. |
| `label-overwrites-source-token` | Source label `${ENV}`; supported `labels: {env: prod}` renders `prod` | `prod` | `True` | Proves the predicate reads the **render**, not the Git source. |
| `label-injects-render-token` | Source has no `env`; supported `labels: {env: ${ENV}}` injects it into the render | `prod` | `False`, one divergence | Proves a render-only token is found even though the source document lacks it. |
| `token-field-removed-live` | Rendered value `${REGION}` | Field absent or `null` | `False` | Presence is part of equality; a removal must not be mirrored over the token. |
| `nested-list-token` | Container `app`, env `REGION=${REGION}` | `REGION=us-east` | `False`, stable named-list path | Exercises a practical nested list and makes diagnostics usable. |

The two label cases use constructs supported today. They must not be postponed behind
the later `patches:` work: a patch that injects a token is a useful future extension,
but labels already prove the same render-not-source property.

## 3. Writer tests

There is no folder gate (removed on 2026-12-13, [render-fidelity.md §6b](render-fidelity.md)): every
write checks its own document, so the tests are of the write paths.

- A live write and a scoped-resync write are refused alike, without changing the worktree
  (`TestRenderFidelityRefusal_BlocksLiveAndResyncWrites`).
- A field patch over a token is refused, one beside a token is written, and one the claimed
  `Kustomization`'s substitution explains keeps the token (`TestSubstitutionFence_AFieldPatch*`).
- A live value the claimed `Kustomization` substitutes keeps the token, in a plain folder and under a
  kustomization; a value it does not, or one from `substituteFrom`, is refused by name
  (`TestSubstitutionFence_*`).
- A generator input that holds a token is refused like a document (`generator_write_test.go`).
- A token refusal is published as `GitPathAccepted=False`, reason `RenderDoesNotMatchLive`, for its
  collection, and only a clean resync of that collection clears it
  (`TestReportGitPathRefusal_ATokenRefusalIsAGitPathRefusal`).

## 4. End-to-end proof

The dedicated fixture at `test/e2e/fixtures/render-fidelity/` runs in the regular `manager` E2E shard,
outside the opt-in bi-directional corner. It uses a real Flux `Kustomization`: the repository
Deployment contains `${REGION}`, while `postBuild.substitute` resolves it to `us-east` in the live
object. The `GitTarget` names no applier claim, so nothing predicts the substitution. Do not reuse a
render-root-scoping fixture: this fixture owns the render-vs-live pair directly.

The e2e assertions are:

1. The Deployments' snapshot is refused: the `GitTarget` reaches `GitPathAccepted=False` with reason
   `RenderDoesNotMatchLive`, `Ready=False`, and `Stalled=True`.
2. The Git file still contains `${REGION}` and no reverse-GitOps commit was created.
3. A later live edit of the same object is refused too.
4. After the folder is repaired in Git and a recheck is requested, the snapshot writes cleanly,
   `GitPathAccepted=True`, and the live state and a later edit reach Git.
5. The existing CRD-lifecycle e2e remains green: its literal `${var:=default}` schema
   description must never be refused. It is the regression guard against reviving the rejected
   structural check.
