# TODO

The open work, in one list. Each item is one or two lines with a code pointer or the design page
that argues it. Ranked within each group, most urgent first. **Before the next release** marks what
should land before the next tag is cut (the last release is v0.56.0). Checked against `main` at
`a13c23d9` on 2026-11-25.

## Before the next release

Nothing open. Concurrent commit windows, the last gate, passed: stage 3 of
[concurrent-author-windows.md](design/concurrent-author-windows.md#stages), outage e2e included, was
green in CI on PR #476.

## Applier claims and bi-directional editing

- [ ] **Restart recovery: persist the branch's history.** Event history leads (decided 2026-11-30):
  the journal of commands, observations and decisions is the source of truth, and the state below
  is what a checkpoint of it must rebuild. A graceful stop pushes its windows and writes the
  outcomes of the saves they carried (`CommitRequestsInFlight.Settle`); everything else the branch
  worker keeps in memory is lost on any restart, and a crash, or a stop past its grace period, loses
  all of it. Nothing is persisted. What must survive: the
  open windows with absolute deadlines, author, attribution, message and membership; each attached
  save's `attachDeadline`, `seq` and window; save outcomes until their TTL; the pending writes; the
  open edits an apply has not closed yet (`openEdits`). "Git took the push,
  then the process died" is made safe by writing a push intent {old, new, request→SHA} before every
  `PushAtomic` and comparing it with the remote tip on restart: commits carry no trailers, and SHAs
  are not reproducible. Two restore traps: the startup cold replay (no Redis) closes any restored
  window (`resync_flush.go`), and `finalizeWindow` drops a window while render fidelity is Unknown,
  which it is after a restart. The worker state root `/tmp` is an `emptyDir` a new pod loses.
  [branch-worker-event-model.md](design/branch-worker-event-model.md#saves-lose-execution-identity-across-a-restart).
- [ ] **Investigate dropping the render-fidelity gate and its hold, keeping the per-write token
  check.** What protects a `${...}` token runs on every write: `projectThroughKustomize`
  (`internal/git/plan_flush.go`) compares each rendered token with the live object and refuses a write
  that would replace it, and with the dependency graph on the write path it reads the claim's applier
  (`substitution_fence.go`): a Flux `postBuild.substitute` value is predicted, and the token stays in
  Git. The per-`GitTarget` gate on top of that check (`internal/watch/render_fidelity_gate.go`,
  `internal/git/render_fidelity_gate.go`, `render_fidelity_hold.go`, `render_fidelity_drops.go`, about
  2,400 lines with tests) looks like it no longer pays for itself:
  - It blocks more than the danger. One diverged token turns the whole target `False` and drops every
    live write of the folder, objects with no token included, until a complete fresh measurement; only
    a recheck reopens it (the entry below).
  - It costs at every start. Each collection is `Unknown` until its replay reports clean, so every live
    edit of the folder is held, for up to 10 minutes, then dropped and snapshotted again as the operator.
  - The hold is where the bugs are. Holding, releasing in order, superseding by a snapshot, giving up,
    and a `Repair` that waits for the release (`repairOnRelease`) exist only because the gate closes
    writes. #554's reviews lost edits there three times: a snapshot listed after an apply superseded the
    edit the apply wrote over; the edit kept past that snapshot was put in a window the recovering gate
    then refused; and it was committed over a later edit only the snapshot held.
  - It measures what can now be read. The gate infers context from outside the folder by its effect on a
    replay; the applier claim reads the cause, the `Kustomization` or `Application`, and the graph
    already turns it into a prediction. A folder no applier applies has nobody substituting into it, and
    an undeclared applier is declined scope.

  To settle: every write path runs the per-write check (live, resync, generator, atomic); what
  `RenderMatchesLive` reports without the gate (the last refusal, per object); that nothing else leans
  on the startup hold; and that the
  [render-fidelity scenarios](design/support-boundary/render-fidelity-scenarios.md) and the Flux
  `postBuild` e2e pass with the gate removed. If the gate goes, the entry below goes with it.
- [ ] **Reopen the render-fidelity gate after a Git repair, automatically.** Today a target on
  `RenderMatchesLive=False` clears only on an explicit recheck (the
  `reconcile.configbutler.ai/requestedAt` annotation, which restarts every scope; the render
  fidelity e2e spec proves it recovers a repaired folder), a re-declaration or a restart. Doing it on
  an incoming Git revision is more than calling `Invalidate` and `RequestRecheckForGitTarget` from a
  new place: it first needs the retained-intent ordering barrier, so the source refresh cannot
  discard or race an open commit window or pending live edits
  ([render-fidelity.md](design/support-boundary/render-fidelity.md) §6b).
- [ ] **Watch the held applier**, so a switch-on or a `flux resume` is undone at once instead of
  within the one-minute `heldClaimSteadyInterval`. Also makes `apply_claimed_resource_reconciled_total`
  (ask #31) count at the moment of the resume.
  [applier-claim-held-applier-watch.md](design/applier-claim-held-applier-watch.md).
- [ ] **F3: a Flux fetch is made before the hold is checked**, so a `Kustomization` resumed by hand
  applies the fetched artifact at once (`internal/applier/flux.go`, `Request`).
- [ ] **F-h: small leaks and races.** The 5-minute hold can restart; the `Initial` flag races
  settlement; `snapshotHeldSince`, `applierState.named` and dropped collections in
  `settledSnapshots` leak.
- [ ] **Check Argo CD sync windows in `Configured`.** The guide says a sync window must not block
  GitOps Reverser's syncs; nothing checks it.
- [ ] **Refuse or flag overrides that are not in Git** (Argo `spec.source.kustomize`; Flux
  `spec.images`, `patches`, `targetNamespace`): they change what is applied where the fidelity check
  cannot see. `applicationMismatch` checks only repo and revision. Needs a decision;
  [render-fidelity.md](design/support-boundary/render-fidelity.md) §8.
- [ ] **One holder per applier across `KubeProvider`s** (cluster identity or an object-local stamp).
  [idea-applier-claim-ownership.md](future/idea-applier-claim-ownership.md).
- [ ] **A targeted review of `internal/applier/`.** CodeRabbit skipped #420 (over its 100-file
  limit), so the largest new package has had no bot review.
- [ ] Later: claim an Argo CD `ApplicationSet`
  ([idea-argocd-applicationset-claim.md](future/idea-argocd-applicationset-claim.md)); a webhook
  applier, a third claim kind ([apply-trigger.md](design/apply-trigger.md), "Where this goes next").

## The gitops-api team's asks

- [x] **Keyed writes and keyed saves** (replaces #45): a change key in a write's `Audit-ID`
  (`chg-<key>.<n>`), windows keyed by it as well, `CommitRequest.spec.changeKey`,
  `CommitWindow.status.changeKey`, and a `Change` trailer.
  [Saving one change of several](configuration.md#saving-one-change-of-several).
- [ ] **#48**: a key or reason on the write through an annotation a `ValidatingAdmissionPolicy`
  copies into the audit event, for clients that can't set headers. After keyed writes.
- [x] **#34**: an e2e with an in-cluster applier and a remote source cluster: people edit and remove
  while Flux applies slowly into a kcp workspace, which sends its audit events.
- [x] **#60: an edit in the same second as the applier's write stayed reverted,** and so did a removal
  after the applier wrote the object. Who wrote a version is decided by its audit fact (#554).
- [x] **#61: `apply_duration_seconds` shows how long an apply takes.**
- [ ] **#62: refuse the applier's stale write at the API server,** with a `ValidatingAdmissionPolicy`.
  With the hold, the applier applies the commit it was asked for; what is left is an edit made during the
  apply, which a `Repair` puts back. Decide whether it is still worth it.
- [x] **A no-op write's fact took over a person's version.** The exact `(uid, resourceVersion)` tier of
  the fact index keeps the first fact of a version, which is usually the maker's. Not always: a no-op
  that finishes while the maker still sends its response comes first
  ([mutation lab](../test/mutationlab/e2e/noop_apply_order_test.go)), so an Argo CD `Application` with
  `ServerSideApply=true` stays refused (`ApplierIdentityUnknown`).
- [ ] **`ApplierClaimReady` does not see who the applier writes as change.** The GitTarget reads it from
  memory, and nothing enqueues the GitTarget when the claim reads a new answer. A Kustomization that
  moves to an exec-plugin kubeconfig keeps `ApplierClaimReady=True` up to the steady requeue (5 min),
  while the worker already stopped asking it. Enqueue the claim's GitTargets when its writers change.
- [ ] **#10**: consider the namespace when placement follows siblings. Cosmetic.
- [x] **#49: an apply closed a window whose save was already queued,** so the save lost its message.
  An apply, and a push a Git host reports, now wait for the saves on the queue.
- [x] **#36: `AuthorUnresolved` is a failure,** and `CommitRequest.spec.catchUp` is gone (#58).
- [x] **#59: an applier claim is written only when its finalizer changes,** and the write leaves its spec
  alone.
- [x] **#58: `FluxClaim.spec.catchUpAfter` defaults to `0s`,** as for an `ArgoCDClaim`.
- [ ] **#57: the author of what a first snapshot finds changed.** An edit made while a new pod starts is
  committed as the configured author. Look each changed object up once, by UID and resourceVersion,
  without a wait, and commit it as its author's. Needs a decision on splitting a resync's commit.
- [ ] **#56, the rest: a Secret an applier wrote after its stamp is encrypted again at a restart.** Measure
  what is left with `catchUpAfter: 0s` first.
- [x] **#54: an applier the repository does not declare is bound by the object its claim read,** so an
  apply or a push closes only the windows it reaches.
- [x] **#53: `pkg/manifestanalyzer` takes ignore lines and returns suggested ones,** and a file over the
  read limit has an issue kind of its own, `file-too-large`.
- **#37** (an omitted `gitTargetRef.namespace` on a source cluster) is declined: two `KubeProvider`s may
  connect to one cluster from two namespaces, and one request would then name two `GitTarget`s.
- [x] **#50: `serializeNamespace: false` counts only the namespaces the rules watch,** and the
  `GitTarget`'s own when no rule names it.
- [x] **#51: the last commit** in the status of a `CommitRequest`, a `GitBranch` and a `GitTarget`.
  [last-commit.md](design/last-commit.md).
- [ ] **#52: the last commit on each object.** [last-commit-on-objects.md](design/last-commit-on-objects.md).
- **#28** (two instances sharing one cluster) is deferred, not open work: one instance serving many
  namespaces is the tenancy model, and the restart cost behind the ask is the durable queue's.

## Attribution

- [ ] **Option F: stop waiting for a fact a (route, type) has never produced.** A removal on a type
  the audit policy drops spends the full grace for nothing.
  [attribution-removal-wait-options.md](design/attribution-removal-wait-options.md).
- [ ] **Release attribution per object, not per watch (head-of-line).** One slow lookup delays
  every later event on its stream. Before relying on per-object order, check three places: the
  watch cursor may advance only to the oldest unreleased event; the `producerGate` handoff on
  retire and replace, and the snapshot-before-live boundary; and the apply window, which classifies
  an edit by when it reaches the worker.
  [The ordering spec](spec/watch-event-ordering-and-attribution-grace.md#preserve-ordered-release-if-attribution-becomes-concurrent).
- [ ] Two doc sentences: no condition detects an API server's 30s default
  `--audit-webhook-batch-max-wait` (say so in the `KubeProvider` docs), and a relist after a watch
  gap ships its changes as the configured author (say so in the operator docs).
- [ ] Optional: capture `CommitRequest` authors without Redis in single-pod mode, with an in-memory
  `CommandAuthorStore`. The only thing that still forces Redis on one replica. Low priority, and
  only useful until HA.

## Branch worker and CommitRequests

- [ ] **Measure the footprint index** on realistic repositories and commit rates before widening the
  layouts it proves. It is rebuilt whenever its revision changes, every local commit included; a
  review measured a rebuild at about 3.5 ms and 3.9 MB allocated for 100 small manifests, and 33 ms
  and 37 MB for 1,000 (allocation, not retained heap), against 19 µs for a reuse. The retained-byte
  budget does not charge the indexes, the accepted versions or the withheld-field records, so a full
  budget does not bound the worker's memory.
- [ ] What the window reference model (`internal/git/window_model_test.go`) does not cover: a resync
  waiting for its retry whose fetch finds a push from outside and discards it (the model makes no
  push from outside while a resync waits); objects of more than one field, so a withheld apply's
  record is only ever one value; an applier write after its apply window's grace (the window runs on
  the wall clock, so the model sends each late write inside it). Two guards no input reaches are pinned by unit
  tests instead: the outage ending when its writes settle with no push, and an attach that closes a
  later window in the same pass.
- [ ] **Parent observation, step 1**: keep parent availability and its timestamp after the write
  branch exists, from existing advertisements, with no extra connections.
  [gittarget-parent-observation.md](design/gittarget-parent-observation.md#implementation-and-validation).
- [ ] **Finish making a `GitTarget` turn red quickly and say why no commit was made**: the broader
  reason and status contract table remains.
  [gittarget-red-status-plan.md](design/gittarget-red-status-plan.md).
- [ ] **Transition boundary** in the branch worker, the prerequisite for the durable queue.
  [branch-worker-event-model.md](design/branch-worker-event-model.md).
- [ ] **Make the worker queue durable**, and advance the watch cursor only after a durable worker
  acknowledgment. Today a crash after cursor advancement and before the write lands in Git can skip
  work on restart.
- [ ] **High availability**: leader or ownership coordination so two replicas never write the same
  `GitTarget`, plus the durable queue, plus whether a replica warms its fact index before starting a
  watch it took over. Redis becomes required in this mode.
  [ha-gittarget-distribution-plan.md](future/ha-gittarget-distribution-plan.md).
- [ ] **Drop `unbornHead` once go-git reports an empty repository's unborn HEAD.** Upstream main
  (`d6fa0275`) adds `LsRefsOutput.UnbornHead` but `GetRemoteRefs` still returns
  `ErrEmptyRemoteRepository` before building `RemoteRefs`. An upstream PR returning the name there,
  or on the error (an `EmptyRemoteRepositoryError{Unborn}` whose `Is(ErrEmptyRemoteRepository)` is
  true, from both `GetRemoteRefs` v2 paths), would let `listRemoteRefs` go back to `Remote.List`.
- [ ] **The branch claim is first-proven-wins** (`internal/git/branch_owner.go`). Anyone who can
  create a `GitProvider` and a `GitBranch` with a credential that passes the push-session proof can
  claim a branch no older `GitBranch` holds; on Gitea and Forgejo a read-only credential passes it
  (AGit). An older `GitBranch` takes the branch from a live holder once it proves itself, and the
  claim is not persisted. Only a per-repository authority closes this (an object per repository URL,
  or a cluster rule naming the one provider a repository's branches may be claimed through).
- [ ] **Alias detection.** `repourl.Normalize` cannot unify Gitea's SSH on `:2222` beside HTTPS, a
  separate SSH hostname, a vanity domain or a renamed repository, so two spellings get two claims
  and two workers on one branch, undetected. Design: warn when a commit pushed under one key shows up
  under the other. Also the HA plan's HA-0 question.
- [ ] Accepted for now: no rate bound on push deliveries. Folding bounds the queue, not the rate, so
  a `GitReceiver` token holder can keep a worker reading; a per-worker cooldown would bound it.
- [ ] Re-assess unifying the pending-write kinds
  (grouped window, resync and empty commit, since #450 removed the atomic kind). Deferred.
- [ ] Improve queue and worker observability, with more high-load tests.

## Watch plane

- [ ] **Subscribe the watch plane to `typeset.Registry` lifecycle events.** `Registry.Subscribe`
  has no production observer, so nothing sweeps the manifests of an uninstalled CRD, and since #419
  the operator asks Flux or Argo CD to apply that folder. Its consumer is the `stop` classification
  in [target-watch-plan.md](design/target-watch-plan.md), "What a collection leaving means".
- [ ] Pin with a test that an unforced retention pass keeps a scope's revision, so only
  `Invalidate` re-issues one (`internal/git/render_fidelity_gate.go`), and close the retention
  revision-mismatch question in
  [watch-plane-status-convergence-failures.md](design/watch-plane-status-convergence-failures.md) §3.
- [ ] Filter more cluster-generated noise beyond `kube-root-ca.crt` (always left out, no opt-in:
  `internal/watch/cluster_generated.go`), such as OpenShift's `openshift-service-ca.crt`, once
  measured on such a cluster.
- [ ] A manifest whose CRD is missing refuses the whole folder (`IssueUnresolvedKRM`,
  `manifestanalyzer/acceptance.go`): keep that, or defer only that document. The scan already
  records `unresolved-mapping` instead of failing.
- [ ] Decide whether the settle window should be configurable (`settleWindow` 2s, `maxSettleWait`
  10s in `internal/watch/owner.go`). Revisit only on a report that config changes feel slow.
- [ ] Reduce duplication between the `WatchRule` and `ClusterWatchRule` code paths where it makes
  sense.
- [ ] Later: a namespace selector in a `KubeProvider` grant's scope
  ([idea-source-namespace-selector.md](future/idea-source-namespace-selector.md)).

## Support boundary and Git content

- [ ] **Adoption evidence after generator inputs:** compare the onboarding scan and runtime gate
  on the Argo CD and Flux homelab examples, record actionable refusals and window closures, then
  repeat on pinned repository snapshots. See the
  [next graph pull request](future/dependency-graph-plan-and-backlog.md#recommended-next-pull-request-prove-adoption-on-repository-examples).
- [ ] **`manifest-analyzer check` refuses an overlay whose patch lies outside the folder**
  (`patches-outside-tree`), and so `new-target` calls it incomplete, while `scan-repo` accepts it. The
  fixture is `internal/manifestanalyzer/testdata/scan-repo/supported/external-patch`.
- [ ] **Scalar strategic-merge patch authoring**: an env var or a limit edited in one overlay is
  still refused, and since #419 the user sees the edit reverted. Decide "we author patches", then
  about two weeks. [patch-authoring.md](design/support-boundary/patch-authoring.md).
- [ ] Decide how SOPS rules cover sensitive custom resources that are not Secret-shaped (fields such
  as `spec.credentials`): an explicit field policy, or full-file encryption.
- [ ] **Decide on post-quantum age keys.** age 1.4.0 deprecates X25519 keys: a file encrypted to one
  today may be readable to a quantum computer later. `generateWhenMissing` creates X25519 keys
  (`internal/controller/gittarget_controller.go`), and `publicKeys` accepts nothing else
  (`internal/git/encryption.go`). Check first that Flux and Argo CD can decrypt the new keys.
- [ ] Should comments survive a SOPS re-encrypt? (e2e Test C in
  [e2e-coverage-gaps-and-improvements-plan.md](design/e2e-coverage-gaps-and-improvements-plan.md)).
- [ ] Decide the three open layout questions in [layout/model.md](layout/model.md#open-questions):
  nested roots per directory, refusing rather than reporting when a governing root disappears, and
  a CRD default for `placement.default`. (The fourth, a shared `GitProvider`, is answered by
  `GitBranch` and grants.)
- [ ] Preserve more user-facing file structure: comments, ordering and other low-noise formatting.
- [ ] **Values Move 2**, the editable values projection
  ([values-file-projection.md](design/support-boundary/values-file-projection.md)).
- [ ] **Least privilege**: never mirror Secrets, permission-aware followability, an RBAC generator
  ([least-privilege-remaining-work.md](future/least-privilege-remaining-work.md)).
- [ ] Support-boundary gaps: the `Generated{path}` claim, Argo `directory.exclude`, paths written by
  ImageUpdateAutomation, the provenance and ownerReference gate, the
  Overlay-Diverged trailer.

## E2E and CI

- [ ] **Fix the recurring full-e2e flakes** around WatchRule and snapshot convergence (SOPS
  bootstrap, signing snapshot messages). Notes in the [e2e serial registry](spec/e2e-serial-registry.md).
  Address before the next feature that widens commit-message, snapshot or write-window behavior.
- [ ] **Run image-refresh only when its inputs change**, a path filter in `ci.yml`; it removes a
  14–18 minute leg from most PRs. [e2e-suite-trim.md](design/e2e-suite-trim.md).
- [ ] The e2e detail gaps and redundancy tables in [e2e-suite-trim.md](design/e2e-suite-trim.md):
  four specs that look tested and are not, then the moves and merges.
- [ ] `SetDefaultEventuallyTimeout` is global and set in 17 e2e files, so the last `Describe` body
  built wins; use per-spec timeouts (`Eventually(...).WithTimeout`). Moving each call into a
  `BeforeEach` is not enough: Ginkgo runs top-level containers in random order, so a spec that sets
  none would inherit whichever container ran before it, and a `BeforeAll` runs before its own
  container's `BeforeEach`. Needs a full e2e run to verify.
- [ ] e2e for the commit-window stack: E5 extended to the withheld-field carry; a restart of a
  source cluster's controller with a save in flight. (Two and
  three authors at once and a `path_conflict` are covered since #478.)
- [ ] e2e Test A: a delete missed while the controller is scaled to 0; then Tests B and C.
  [e2e-coverage-gaps-and-improvements-plan.md](design/e2e-coverage-gaps-and-improvements-plan.md).
- [ ] Enable `goconst`. It is not in the `enable` list of [.golangci.yml](../.golangci.yml) (only a
  `_test.go` exclusion names it), so it never runs; enable it with a path-scoped exclusion (`test/`,
  `internal/git/commit.go`).
- [ ] Release-image reuse PRs 2, 3 and 5 ([release-image-reuse-plan.md](design/release-image-reuse-plan.md)).
- [ ] Metrics Phase 5: dashboard JSON, recording and alert rules
  ([metrics-observability-plan.md](design/metrics-observability-plan.md) §7).
- [ ] Use [bestpractices.dev](https://www.bestpractices.dev/en) as a maturity checklist, and turn the
  useful items into concrete work.

## Docs and vocabulary

- [ ] **Stale design-doc headers**, one docs PR: [open-asks-priority.md](design/open-asks-priority.md)
  (#339 closed, #23 fixed),
  [git-write-preflight.md](design/git-write-preflight.md) (superseded by the red-status plan),
  [gittarget-red-status-plan.md](design/gittarget-red-status-plan.md) (steps 5 and 6
  built), [target-watch-plan.md](design/target-watch-plan.md) (queue depth is 1000, not 100),
  and the go-git version in [azure-devops-multi-ack.md](design/azure-devops-multi-ack.md).
- [ ] **Wrong claims in design bodies**:
  [admission-consent.md](design/support-boundary/admission-consent.md) says the preflight
  "fails closed" (it was decided fail-open, and is not built);
  [multi-source-audit-ingress-hardening.md](design/multi-source-audit-ingress-hardening.md) says the
  server checks the named provider exists.
- [ ] **`(GVR, scope)` is still in [architecture.md](architecture.md)** (nine times);
  [definitions.md](definitions.md) says "resource collection" and retires the old spelling. A
  mechanical reword, as its own docs PR.
- [ ] **Write down API Priority and Fairness for the operator's load**: the inflight ceiling, which
  built-in priority level our watches and audit webhook land in, whether a dedicated
  `FlowSchema`/`PriorityLevelConfiguration` helps, and what to observe. An earlier facts page was
  removed because it recommended `distinguisherMethod: ByResource`, which does not exist
  (`ByUser` and `ByNamespace` only). Measure before writing it.
- [ ] Settle two words: "replay" in [applier-echoes.md](design/applier-echoes.md) departure 11
  (definitions.md says "initial events"), and "sweep" against "prune" for the act of removing.

## Future directions

- [ ] A `Writable` condition on `GitProvider`. A push session that sends nothing proves the server
  opens one for the credential, not that a write is accepted (branch protection and pre-receive
  hooks apply at ref update), so a green probe is necessary and not sufficient. `False` only on an
  explicit refusal; a failed probe never clears a proven denial. Gating `Ready` on it is a separate
  release. (`GitBranch` now opens a push session before it holds a branch, which covers part of
  this.)
- [ ] Simpler setup flows, including more Git provider bootstrap automation.
- [ ] Constrained reverse actions for simple, known Kustomize-style mutations.
- [ ] Better branching and promotion strategies.

Research:

- Replace the metrics mechanism with the
  [VictoriaMetrics operator](https://docs.victoriametrics.com/helm/victoria-metrics-operator/), so it
  is also Helm and has proper dependencies.
- Read up on how resource versions work and can work in the HA rebuild:
  <https://kubernetes.io/docs/reference/using-api/api-concepts/#resource-versions>.
