# KRM Status & Conditions Best Practices

> **spec** — current behaviour. The code depends on this document; change one, change the other. Index: [`../INDEX.md`](../INDEX.md)

Reference: [Superorbital — "Status and Conditions: Explained!"](https://superorbital.io/blog/status-and-conditions/)

## What status is

Controllers write it, users don't. It's a separate subresource (`/status`) — `kubectl edit` won't
persist changes to it, and RBAC for it is granted separately from the main resource:

```yaml
- resources: ["gittargets/status"]
  verbs: ["get", "patch", "update"]
```

## What belongs in status, and what is a metric

**Status writes are bounded by configuration changes and health transitions, never by data-plane
throughput.** That is the rule a proposed field has to pass, and it is a rule about the field's
*rate*, not its subject.

Two questions decide it:

- Does the value move when a **user** changes something, or when health flips? That is status.
- Does it move when the **workload** moves, on an event, a commit, or a mirrored object? That is a
  metric, whatever it is called.

A field that fails this is not merely expensive. It is wrong three ways, and only the first is cost:

1. Every status write is an etcd write and a `resourceVersion` bump, which invalidates the cached
   copy held by every watcher of that type, not just ours.
2. It is a **feedback loop**. A status write fires an Update event that every controller watching
   the object turns back into a queued request (a WatchRule watches its GitTarget's status, for
   one), which is the edge the section below exists to suppress. A field that moves on every pass
   defeats that suppression by construction.
3. It destroys the field's own readability. A value that changes constantly cannot be read as a
   statement about convergence, because there is no steady state to compare against.

The rule is already visible in the fields this project ships, and they are the worked examples:

| Field | Moves when | Verdict |
|---|---|---|
| `status.placement.mode`, `.renderRoot`, `.readOnlyBases` | the folder's shape changes | status |
| `status.placement.resolvedAtCommit` | the **resolution** changes, deliberately not on every scan | status |
| `status.streams` | counts that move when a stream's readiness changes | status |
| `status.retention` | counts and a roll-up time that move when a **resync** reports, not per event | status |
| placements, placement refusals | every placed or refused document | metric (`gitopsreverser_placements_total`, `_placement_refusals_total`) |
| `GitBranch.status.gitTargetCount` | a `GitTarget` naming it is created or deleted | status |
| `GitBranch.status.remote` | the branch moves, so at workload rate | status, but **floored** — see below |
| a "last reconcile attempt" timestamp | every pass | removed, see below |

`resolvedAtCommit` is the one worth reading twice, because it looks like a timestamp field and is
not one. Re-stamping it on every scan would write status once per commit to the branch, whichever
target caused that commit, so it dates the resolution and not the last scan. A commit older than
the branch head means the layout has been stable, not that nothing has looked.

**The bound is on rate, not on human involvement.** A field written once per deliberate user action
passes: a reconcile-request handshake such as Flux's `lastHandledReconcileAt` is bounded by how often
someone pokes the annotation, which is not a throughput. Rejecting that kind of field is stricter
than this rule requires.

### When the subject really does move with the workload

`status.remote` is the exception the rule has to be able to answer, because the question it
answers — where is my branch on the remote — is genuinely worth a status field and genuinely moves
on every commit. It lives on the `GitBranch`, one object per repository branch, so a branch that
ten `GitTarget`s share is still one status write, not ten.

What makes it publishable is splitting the two rates, and the split is worth copying for any field
in the same shape:

- **Delivery** is in memory and immediate. One branch worker proves where its branch is, by a push
  or by a fetch, records it, and wakes its `GitBranch`. Distributing a fact is not re-proving it,
  and it costs nothing.
- **Publication** is the status write, and it is floored: the `GitBranch` writes at most once a
  minute, measured from the last write, and a reconcile that meets news the floor holds back comes
  back when it lifts rather than leaving it undelivered for a tick.
- **The tuple stays internally consistent**: one observation from one moment, never the newest
  commit beside a stale clock. That is what makes a sampled value readable, and it is why
  `commit` and `lastVerifiedAt` are published together or not at all.

Two corrections skip the floor, because they are not throughput: the first observation, and taking
back a commit proved against a repository the target no longer points at.

The promise that follows is worth stating wherever such a field is documented: it can lag the
latest observation, and it says nothing at all about the subject when nothing has observed it.

**Where this bites in review:** the durable per-type record. A map in status keyed by watched type
grows with the number of types *and* is rewritten by each scan, so it fails on both halves at once.
Publish the per-type facts as metric labels and keep status to the one resolved answer for the
object.

## Conditions

A list treated as a map keyed by `type`. Don't append duplicates — update the existing entry.
`kubectl wait --for=condition=Ready=true` works by watching this array until the matching type
hits `"True"`.

Only update `lastTransitionTime` when `status` actually changes — not on every reconcile. Update the
existing entry **in place**: a setter that removes and re-appends reorders the list on every touch,
which is a diff in `kubectl get -o yaml` and, for a cluster that mirrors its own config objects into
Git through this operator, a stream of commits that reorder conditions and change nothing.

### One writer for the trio

`Ready`, `Reconciling` and `Stalled` are derived **together, once, at the end of a reconcile**, from
a precedence stated in one place. Gates do not set them; gates *contribute* to an accumulator
(`internal/controller/readiness.go`) and the trio falls out of the worst contribution.

This is not a style preference. When each gate wrote the trio itself, the trio said whatever the last
gate said — so a GitTarget whose Git path had been refused (terminal) was then handed to the
source/provider projection, which stamped `Stalled=False, Reconciling=True` over the refusal because
a provider happened to be mid-check. To a human reading `Ready` little changed. kstatus reads the
abnormal-true pair first, and `Ready` only as a fallback when neither decides, so to it the object
flipped from `Failed` to `InProgress`, and `kubectl wait` and every CI gate built on it waited out
its timeout on an object that was never going to converge.

### Who writes which status

**The status of a configuration object is written by its own reconciler, once per reconcile, through
`reconcileStatus`.** Anything another goroutine learns, such as a branch worker's push, a refused
folder or the last commit, is kept in memory. It wakes the reconciler, which reads it and writes it. This
holds for `GitProvider`, `GitBranch`, `KubeProvider`, `GitReceiver`, `GitTarget`, `WatchRule` and
`ClusterWatchRule`.

Four writes are outside that rule, each for a reason that has to hold for a new one too:

| Written | By | Why not at the end of the reconcile |
| --- | --- | --- |
| An applier claim's `status.operation` and `status.repairPending` | `StatusWriter` in `internal/applier`, for the branch worker | The operation must be stored before the write that starts the apply, or a crash between the two leaves an apply nobody follows. It writes these two fields alone, on the `resourceVersion` it read |
| An applier claim's `status.previousSuspendState` | Its reconciler, ahead of the commit | The same: how the applier stood has to be stored before it is changed. On a hand-over, the reconciler of the claim that lets go writes it on its successor |
| A `CommitRequest` | Its reconciler, on a source cluster the server that watches it, and at shutdown `CommitRequestsInFlight.Settle` | It runs once and reports each phase as it happens, and no reconcile runs after the workers stop |
| A `CommitWindow` | The record writer in `internal/commitwindow` | It is a record with no spec to converge on, so it has no reconciler |

The trio has one writer everywhere: the first two rows write no condition.

**A controller never writes the `spec` of these objects.** The user owns it, often through Git. A
finalizer or an annotation is a patch of the metadata alone: a full update sends back the spec as Go
writes it, which turns `1m` into `1m0s` and takes ownership of the field from whatever applied it.

### Status writes are suppressed when nothing changed

`reconcileStatus.commit` computes the difference between the status as read and the status as
written, and sends **nothing** when they are equal. A status write bumps `resourceVersion`, which
fires an Update watch event, which every controller watching the object turns back into a queued
request, so an unconditional write makes every reconcile cost more reconciles. Status fields that move
on every pass (a "last reconcile attempt" timestamp) defeat this by construction and were removed;
`lastTransitionTime` plus `controller_runtime_reconcile_total` answer the same question without
making every object mutable on read.

The write is a status **patch with optimistic concurrency**, and a conflict drops the write rather
than retrying it: a conflict means the object moved under this reconcile, so the status it
computed describes a `resourceVersion` that is no longer current, and publishing it would publish a
stale observation. The conflict is nearly always cache lag (controller-runtime never reconciles one key
twice at once, and only an applier claim has a [second writer](#who-writes-which-status)), and nothing
else re-enqueues the object, because the `For()` of every controller using `reconcileStatus` filters
status-only updates (`GenerationChangedPredicate`, or a variant of it that also admits a reconcile
request). So the loss is recorded, and the reconcile comes back after `RequeueWriteLostInterval` (100ms) instead of on its
normal cadence, and recomputes from fresh data. `CommitRequest` does not use this helper: its
`For()` has no such filter, and it retries its terminal status write in place.

### Reason vocabulary

Generic reasons are aliases of [`github.com/fluxcd/pkg/apis/meta`](https://pkg.go.dev/github.com/fluxcd/pkg/apis/meta)
(`Succeeded`, `Failed`, `Progressing`, `Suspended`), a module this project already depends on.
Sharing the vocabulary means one alerting rule works across every kind here *and* across every
Flux kind in the same cluster. A reason that restates the condition type (`Ready=True, reason=Ready`)
answers nothing and is not used.

Domain reasons stay this project's own — `UnsupportedContent`, `WriteBoundaryRefused`,
`IgnoreShadowsManagedPath`, `MultipleSourceNamespaces` — because they carry information a generic
reason cannot. Declaring domain reasons is exactly what the upstream vocabulary asks projects to do.

### One deliberate deviation: the abnormal-true pair is written when False

The Kubernetes API conventions say an abnormal-true condition SHOULD only be present when `True`, and
Flux deletes `Reconciling`/`Stalled` rather than writing them `False`. This project writes them
either way. kstatus tolerates it (it tests for `== True` and ignores everything else), and both
`kubectl wait --for=condition=Stalled=false` and this repo's e2e suite read the explicit `False`. A
condition that vanishes is harder to reason about than one that reads `False`. This is the only place
the project knowingly departs from the conventions, and it is recorded here so the code and this
document cannot silently disagree.

## Best practices

1. **Always have a summary condition.** `Ready` for long-running objects, `Succeeded` for
   bounded ones. This is what operators and scripts will `kubectl wait` on.

2. **Consistent polarity, except for kstatus.** Domain conditions should be positive
   (`True` = healthy). `Reconciling` and `Stalled` are the sanctioned kstatus exceptions:
   they are abnormal-true because generic tooling expects that vocabulary.

3. **Names describe states, not transitions.** `ScaledOut` not `Scaling`. This way `True` =
   success, `False` = failed, `Unknown` = in progress — all unambiguous.

4. **Don't duplicate between conditions and status fields.** A string field that mirrors a
   condition is redundant noise. Pick one representation. The one exception in this project is
   `status.streams.summary` (`"3/4"`), which restates `ready` and `total` beside it: a printer
   column can read one JSONPath, not format two. Its field doc says so, so the next reader does not
   "clean it up".

5. **Emit an Event on every persisted `Ready` transition.** Conditions say what is true now; Events
   say what happened. A transient failure that clears before anyone looks is invisible without them,
   and an Event-driven alerting pipeline has nothing to route. They are emitted after the status
   patch lands, not beside each condition write, so a reconcile that writes `Ready` twice (a
   placeholder, then the real outcome) announces only the value that was actually stored.

6. **Grade the Event's severity by `Stalled`, not by "`Ready` is not `True`".** `Warning` means a
   human is needed — which is what `Stalled=True` already means, and what kstatus calls `Failed`.
   Everything progressing is `Normal`: a stream still replaying after a restart, a rule waiting on a
   GitTarget that is still coming up. These are different questions, and conflating them costs the
   severity its meaning — if every ordinary startup emits a `Warning`, a real block arrives looking
   exactly like the routine ones and nobody picks it out. The accumulator has already decided this
   (`readinessProgressing` vs `readinessStalled`) and publishes the verdict as `Stalled`, so reading
   it back cannot drift from the trio. Alerting that wants every not-ready transition should route
   on the `Ready` condition itself rather than on Event severity, matching `Ready != True` so it
   covers the `Unknown` that an unestablished gate publishes as well as `False`.

## Applied to this project

GitTarget, WatchRule, and ClusterWatchRule use the kstatus trio as the generic layer:

```go
const (
    TypeReady       = "Ready"       // True when the latest observed generation is fully satisfied
    TypeReconciling = "Reconciling" // True while coarse progress is in flight
    TypeStalled     = "Stalled"     // True when a human-fixable block prevents progress
)
```

GitTarget adds domain conditions that explain the summary:

```go
const (
    TypeValidated              = "Validated"
    TypeEncryptionConfigured   = "EncryptionConfigured"
    TypeSourceClusterReachable = "SourceClusterReachable"
    TypeGitBranchReady         = "GitBranchReady"
    TypeKubeProviderReady      = "KubeProviderReady"
    TypeStreamsRunning         = "StreamsRunning"
    TypeGitPathAccepted        = "GitPathAccepted"
    TypeRenderMatchesLive      = "RenderMatchesLive"
    TypeLayoutResolved         = "LayoutResolved"
    TypeApplierClaimReady      = "ApplierClaimReady" // only when spec names an applier claim
)
```

WatchRule and ClusterWatchRule add their own:

```go
const (
    TypeResourcesResolved = "ResourcesResolved"
    TypeStreamsRunning    = "StreamsRunning"
    TypeGitTargetReady    = "GitTargetReady"

    // WatchRule only: whether every rule item's RESOLVED source-namespace scope is authorized.
    TypeSourceNamespaceAuthorized = "SourceNamespaceAuthorized"
)
```

Canonical reads:

- fully mirrored: `Ready=True`, `Reconciling=False`, `Stalled=False`, reason `Succeeded`
- **nothing to mirror** — no WatchRule has claimed the GitTarget yet, or its rules were deleted:
  `Ready=True`, `Reconciling=False`, `Stalled=False`. "I have nothing to mirror" is a *converged*
  state, not a pending one; `status.streams.summary` keeps showing `0/0` and `StreamsRunning` keeps
  reason `NoResolvedTypes`, so the zero stays visible without being reported as a failure to
  converge. (Flux's Kustomization with an empty path reports the same.)
- initial replay or recheck: `Ready=False`, `Reconciling=True`, `Stalled=False`
- refused Git path, invalid provider, RBAC denial, or broken encryption: `Ready=False`, `Reconciling=False`,
  `Stalled=True`
- Git path refusal details live on `GitPathAccepted=False` and `Stalled=True`, reason `UnsupportedContent`
- **suspended**: `Ready=True` with reason `Suspended`. Not writing on request is a configured
  outcome, so nothing goes False for it. `status.placement` keeps updating, because a suspended
  target still scans — a valve that also stopped looking would freeze it at whatever the folder
  looked like when someone panicked. `status.retention` goes ABSENT instead of zero: no resync
  sweeps while suspended, so nothing is counted, and a zero would read as converged
- `LayoutResolved` reports what the last scan resolved about the folder's shape, with
  `status.placement` carrying the detail — `mode` (`Plain`, `KustomizeRoot`, `KustomizeOverlay`),
  the governing `renderRoot`, and the `readOnlyBases` the folder renders but may not write to. It
  is an OBSERVATION and writes no part of the trio.
  `SingleKustomization` and `None` are both `True`: a folder with no kustomization is the ordinary
  case, and reporting the ordinary case as `False` is how a condition gets trained out of a
  reader's attention. Only `Ambiguous` is `False`, and the write refusal it implies is carried by
  `GitPathAccepted=False` with reason `AmbiguousLayout` rather than by a second gate
- WatchRule and ClusterWatchRule carry target dependency health in `GitTargetReady`
- WatchRule carries source-namespace authorization in `SourceNamespaceAuthorized`, a positive
  state-style condition set for every rule, its own namespace included (reason
  `SourceNamespaceAllowed`), so the effective authorization is always visible and automation has
  one condition to inspect. It is an additional prerequisite of `Ready`, and is deliberately kept
  out of `GitTargetReady`, which stays the referenced target's own health.

  Its values are `True` and `False`, plus an `Unknown` that means only "not evaluated yet, because
  an earlier gate blocked this reconcile" (reason `Progressing`). `False` is a **refusal**:
  terminal, `Stalled=True`, stream stopped, reason `SourceNamespaceNotAllowed`.

  There is no "cannot say yet" verdict and no retained-scope state, and the reason that is worth
  recording rather than merely deleting: this condition used to have both, because the gate's
  selector half read `Namespace` labels in ANOTHER cluster, where the read could be still syncing,
  unreachable, or permanently `Forbidden`. That forced a three-valued verdict, and it forced the
  asymmetry between *establishing* a grant (fail closed: do not start the stream) and *maintaining*
  one (never narrow to the empty set, because a narrowed scope is the input to a resync sweep and
  would delete a tenant's Git content over a transient outage). Every input is now a control-plane
  object the reconcile already holds, so an item that is not denied is decided, and there is nothing
  left to retain a scope through.

  **It is one condition per object, aggregated over every `spec.rules[]` item.** The precedence is
  stated rather than derived, because two implementations of "worst wins" would otherwise disagree
  about a mixed rule. First match wins:

  1. any item **denied** → `False` / `SourceNamespaceNotAllowed` / `Stalled=True`
  2. every item admitted → `True` / `SourceNamespaceAllowed`

  Every item needs a grant, the rule's own namespace included, so there is no ungated case.

  A **denied explicit name refuses the whole rule**; the item is never trimmed away so the rest can
  run, because mirroring two of the three namespaces a rule asked for is worse than a loud failure.
  Messages therefore name the deciding item by index *and* by its resources and requested namespace —
  an index alone goes stale the moment somebody reorders the list while reading the message.

  There is no `True` reason for an empty resolved scope any more. `NoAdmittedSourceNamespaces`
  existed so a `sourceNamespace: "*"` against a policy admitting nothing could not look healthy while
  mirroring nothing; `"*"` is now one cluster-wide watch, which cannot resolve to an empty set.

### Applier claims

`FluxClaim` and `ArgoCDClaim` use the trio with `Configured` as their gate, and `InControl` as a second
one.

Canonical reads:

- **not referenced** (no `GitTarget` names the applier claim): `Configured=Unknown` and `Ready=True`, both
  reason `NotReferenced`, `Reconciling=False`, `Stalled=False`. As for a `GitTarget` with nothing to
  mirror, doing nothing when nothing is asked is converged, and a Flux health check that waits on
  the applier claim must not wait for the `GitTarget` that will name it
- in control of its applier: `Configured=True`, `InControl=True` (`Suspended` or `Applying` for a
  `FluxClaim`, `AutomatedSyncOff` for an `ArgoCDClaim`), and `Ready=True`
- applier or `KubeProvider` missing (`ApplierNotFound`, `KubeProviderNotFound`):
  `Ready=False`, `Reconciling=True`, `Stalled=False`, because Flux and Argo CD objects are often
  created after the applier claim. Every other `Configured=False` reason is `Stalled=True`
- an operation past its time (`status.operation.phase: Unresolved`): `Ready=False`,
  `Reconciling=True`, reason `OperationUnresolved`. It clears when the operation completes
- a `FluxClaim` whose suspend is not handled yet, or that is handing its `Kustomization` back:
  `InControl=False` (`Suspending`, `Releasing`), `Ready=False`, `Reconciling=True`

A `GitTarget` naming an applier claim gains `ApplierClaimReady`, a gate on its own trio.
`SourceMismatch`, or an applier claim that is itself `Stalled`, stalls the target; a missing applier
claim (`ApplierClaimNotFound`)
or one that is not `Ready` yet keeps it `Reconciling`.

### CommitRequest (one-shot)

CommitRequest runs once to a terminal outcome. Best-practice 1 above would suggest a `Succeeded` summary,
but it deliberately keeps `Ready` so every CRD in this project shares one summary type and the kstatus
trio; the bounded "did the work actually happen" signal lives on the `Pushed` domain condition instead.

```go
const (
    TypeReady       = "Ready"       // Unknown while the save runs; True at a non-error terminal outcome
    TypeReconciling = "Reconciling" // True until the request reaches a terminal outcome
    TypeStalled     = "Stalled"     // True when the request failed (kstatus Failed)
    TypePushed      = "Pushed"      // True once the commit is in the remote repository
)
```

A request's progress runs through the phases the branch worker reports: waiting for a window,
collecting in it, and waiting for the push. Its author is found from its audit event before its first
status write, which reports it in `status.author`, so no condition carries it.

Canonical reads:

- in progress: `Ready=Unknown`, `Reconciling=True` reason `Saving` or `WaitingForWorker`, then
  `WaitingForWindow`, `CollectingWindow` or `WaitingForPush` as the worker reports it,
  `Pushed=Unknown` → kstatus InProgress
- committed: `Ready=True`, `Pushed=True`, `Stalled=False`, reason `Committed` → kstatus Current
- benign no-commit (nothing to save / already present / foreign open window):
  `Ready=True`, `Pushed=False`, `Stalled=False`, with the specific reason on `Ready` (`NoWindow`,
  `AlreadyPresent`, `WindowMismatch`) → kstatus Current (a correct, non-error
  outcome). With `whenNothingToCommit: CommitEmpty`, nothing to save or already present records an
  empty commit instead: `Pushed=True`, the reason still naming the cause
- failed: `Ready=False`, `Stalled=True`, reason `FinalizeFailed`, `NotAllowed`, `GitTargetNotFound`,
  `AuthorUnresolved`, `Interrupted` or `SaveInProgress` → kstatus Failed

`status.author` without a `username` means no audit fact named the creator, or attribution is off, and
its `attribution` says which: the request
claims no actor and can attach only to an unnamed window. That does not itself determine the Git
author: the attached watch window is configured-author (the committer) when watch attribution is
disabled, or explicitly unresolved when watch attribution ran but could not name an actor.

### CommitWindow (record)

A `CommitWindow` is one object per commit window, written only by the operator. Like a `Job`, it
does bounded work and its conditions are **monotonic**: they move forward once each and never back.
It keeps the trio every kind in this project shares, and `status.outcome` stays the historical
result beside them:

| Window | Ready | Reconciling | Stalled | Reason |
|---|---|---|---|---|
| Collecting writes | Unknown | True | False | `CollectingWindow` |
| Closed, its commit waiting for the push | Unknown | True | False | `WaitingForPush` |
| `Committed`, `NoChange` | True | False | False | the outcome |
| `Dropped`, `Refused`, `Interrupted` | False | False | True | the outcome |

`Ready=False` with reason `Interrupted` means the record cannot establish that the window succeeded,
not that Git refused the commit: the commit may have reached the remote anyway. There is one
condition per type, never one per outcome.

Its status moves with the workload, which the rule at the top of this page sends to metrics. It
passes anyway, because the rule bounds a **configuration** object's status, and a `CommitWindow` is
not one: like a Kubernetes `Event` or a `Job`, it is one object per occurrence, and the occurrence
is a window. What the rule protects against stays bounded:

- **Writes per window, not per write.** A create, at most one status write a second while the
  window collects, one at its close, one at its outcome (after the `delete-after` stamp), and the
  deletion once that stamp has passed: 48 hours by default, never with a TTL of `0`, and never for a
  record whose `delete-after` an operator removed (see
  [Records are deleted 48 hours after their outcome](../configuration.md#records-are-deleted-48-hours-after-their-outcome)).
  A burst of writes becomes one API write, and the conditions ride the same writes.
- **No feedback loop.** Nothing in the operator watches `CommitWindow`s. A sweep lists them at
  startup and a minute after each pass ends, a page at a time, uncached, and between the record
  writes, to delete the expired ones and mark the orphaned ones `Interrupted`. They are excluded from
  mirroring, or each record would commit and open a window of its own.
- **Bounded memory.** The writer holds at most 1,000 unwritten windows, and gives up the oldest
  that ended first. Giving one up is counted in `gitopsreverser_commit_window_record_writes_total`
  and logged. The sweep marks it `Interrupted` when its record exists; one given up before its
  record was created has none.
- **Never on the commit's path.** The branch worker hands each decision to the writer without
  waiting, and a failed record write never holds a commit back.

Why the record has conditions at all is in
[idea-commit-window-records.md](../future/idea-commit-window-records.md#conditions).
