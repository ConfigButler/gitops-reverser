# Component map

What the operator is made of, plane by plane, and which components talk to a Kubernetes API server.
[`architecture.md`](architecture.md) explains how the operator *works*; this page answers the
narrower question of *what the pieces are* and where the boundaries between them fall. If a detail
here disagrees with the source, the source wins.

The operator is **one binary** ([`cmd/main.go`](../cmd/main.go)), assembled onto a single
controller-runtime manager. There is no second deployment and no sidecar. Every plane below is part
of that process, apart from the last: [support and tooling](#support-and-tooling) holds two separate
command-line binaries that are never deployed with it. What makes the operator feel like several
programs is that the one process spans two clusters' worth of concerns:

- the **config plane**, the cluster the operator runs in, where its own custom resources live;
- one or more **source clusters**, each named by a `KubeProvider`, whose objects are mirrored
  into Git.

The shortest description of the split of responsibility: rules and discovery decide *what* to watch,
the target watches supply *state*, the branch worker owns *Git*, and audit only ever answers *who*.

## The five planes

```mermaid
flowchart TB
    subgraph CFG["Config plane (operator's own cluster)"]
        CRD["api/v1alpha3<br/>GitTarget · WatchRule · ClusterWatchRule<br/>GitProvider · GitBranch · KubeProvider · CommitRequest<br/>FluxClaim · ArgoCDClaim"]
        CTRL["internal/controller<br/>reconcilers"]
        AUTHZ["internal/authz<br/>access grants"]
        RS["internal/rulestore<br/>compiled rules"]
    end

    subgraph RES["Type and scope resolution (one set per source cluster)"]
        CAT["APIResourceCatalog<br/>discovery normalizer"]
        REG["internal/typeset<br/>followability registry · relevance funnel"]
        TBL["WatchedTypeTable<br/>claimed ∩ followable"]
        NSS["source-namespace scope<br/>Namespace label snapshot"]
    end

    subgraph DP["Data plane"]
        WM["watch.Manager<br/>runnable, leader-elected"]
        TW["target watches<br/>one per (GitTarget, collection)"]
        ER["EventRouter"]
        GTES["reconcile.GitTargetEventStream"]
        SAN["internal/sanitize"]
    end

    subgraph GITW["Git write plane"]
        BW["internal/git<br/>WorkerManager · BranchWorker"]
        MA["internal/manifestanalyzer<br/>inventory · acceptance · plan"]
        ME["git/manifestedit<br/>YAML document editor"]
        ENC["SOPS encryption · SSH signing"]
    end

    subgraph ATT["Attribution (optional)"]
        AUD["/audit-webhook ingress"]
        FS["internal/queue<br/>fact streams · index · follower"]
        AR["watch.AuthorResolver"]
    end

    CRD --> CTRL --> RS --> TBL
    CTRL --> AUTHZ
    CAT --> REG --> TBL
    NSS --> TBL
    TBL --> WM --> TW --> ER --> GTES --> BW
    TW --> SAN --> ER
    BW --> MA --> ME
    BW --> ENC
    AUD --> FS --> AR --> ER
```

### Config plane

The operator's own API surface and the reconcilers behind it.

| Component | Path | Role |
|---|---|---|
| CRD types | [`api/v1alpha3/`](../api/v1alpha3/) | the ten kinds users apply, and the `CommitWindow` record the operator writes |
| Reconcilers | [`internal/controller/`](../internal/controller/) | one per kind, plus shared condition and status helpers |
| CommitRequest core | [`internal/controller/commitrequest_core.go`](../internal/controller/commitrequest_core.go) | serves a `CommitRequest` for both paths: the control-cluster reconciler, and the server that watches source clusters' requests through their `KubeProvider`s |
| Access grants | [`internal/authz/`](../internal/authz/) | one admission decision per act, read from the grant lists on the referenced object (`allowedGitBranches`, `allowedGitTargets`, `allowedApplierClaims`) with the scope that applies, in their own package because several call sites need the same answer |
| Rule store | [`internal/rulestore/`](../internal/rulestore/) | compiled `WatchRule` and `ClusterWatchRule` cache the data plane reads |

### Type and scope resolution

This layer answers "what does this cluster serve, can we trust that right now, and which of it does
this GitTarget claim". Every source cluster gets its own instance of the whole stack, held in a
`clusterContext`, so one unreachable source never borrows facts from another.

| Component | Path | Role |
|---|---|---|
| `APIResourceCatalog` | [`internal/watch/api_resource_catalog.go`](../internal/watch/api_resource_catalog.go) | turns one discovery result into a policy-annotated `typeset.Scan`. Holds no judgment |
| Followability registry | [`internal/typeset/registry.go`](../internal/typeset/registry.go) | applies "additions fast, removals slow": retain-on-error, and a removal grace before a type is called withdrawn |
| Relevance funnel | [`internal/typeset/funnel.go`](../internal/typeset/funnel.go) | the pure function that judges one type followable, and names the single reason when it is not |
| `WatchedTypeTable` | [`internal/watch/watched_type_table.go`](../internal/watch/watched_type_table.go) | the per-GitTarget resident set of claimed and followable `(GVR, scope)` with its namespace scopes, which `targetWatchStreams` collapses to one stream per resource collection |
| `clusterContext` | [`internal/watch/cluster_context.go`](../internal/watch/cluster_context.go) | one per distinct cluster: catalog, registry, dynamic client, discovery client, reachability |
| Type lifecycle | [`internal/typeset/lifecycle.go`](../internal/typeset/lifecycle.go) | names each verdict transition (`TypeActivated`, `TypeWobbling`, `TypeRecovered`, `TypeRemoved`, `TypeRefused`) so a consumer reacts to an edge instead of diffing tables. `Registry.Subscribe` has no observer yet; it is a future input to the watch plan |

### Data plane

State ingestion. One raw watch per `(GitTarget, resource collection)`, where a collection is group,
resource and namespace and the served version is carried as data rather than identity. Each is sanitized and
routed to a branch worker.

| Component | Path | Role |
|---|---|---|
| Watch manager | [`internal/watch/manager.go`](../internal/watch/manager.go) | a leader-elected runnable that refreshes catalogs and tables, and owns every stream |
| Target watches | [`internal/watch/target_watch.go`](../internal/watch/target_watch.go) | opens the watch with `sendInitialEvents=true`, folds the replay, runs the mark-and-sweep at `initial-events-end`, then streams live |
| Stream readiness | [`internal/watch/stream_readiness.go`](../internal/watch/stream_readiness.go) | the `Replaying` / `Streaming` / `Blocked` roll-up the CRD conditions render |
| Event router | [`internal/watch/event_router.go`](../internal/watch/event_router.go) | dispatches per-type reconciles, sweeps, and field patches to the right branch worker |
| Event stream | [`internal/reconcile/`](../internal/reconcile/) | the per-GitTarget path from watch event to branch worker |
| Sanitizer | [`internal/sanitize/`](../internal/sanitize/) | strips server-side and GitOps-tool fields, and marshals stable YAML |

### Git write plane

One `BranchWorker` owns each repository branch (the normalized URL and the branch), and every
write to that branch goes through its single event loop.

| Component | Path | Role |
|---|---|---|
| `WorkerManager` and `BranchWorker` | [`internal/git/`](../internal/git/) | clone, plan, commit window, atomic push, conflict replay, and when to ask an applier: the flush, the hold, who wrote a version, adopt and converge |
| Manifest analyzer | [`internal/manifestanalyzer/`](../internal/manifestanalyzer/) | folder inventory, the structure-only acceptance gate, and resync planning |
| Document editor | [`internal/git/manifestedit/`](../internal/git/manifestedit/) | edits one YAML document in place inside a multi-document file |
| Manifest report | [`internal/manifestreport/`](../internal/manifestreport/) | projects a live object into a comparable manifest |
| Encryption and signing | [`internal/git/sops_encryptor.go`](../internal/git/sops_encryptor.go), [`internal/sshsig/`](../internal/sshsig/) | SOPS for sensitive types, SSH signatures for commits |
| Apply requests | [`internal/applier/`](../internal/applier/) | the Flux and Argo CD clients, the dispatcher that carries out each apply attempt a branch worker decides, and the applier claim's `Configured` check |
| Push receiver | [`internal/webhook/receiver.go`](../internal/webhook/receiver.go) | `/git-push/` deliveries to a `GitReceiver`, routed by the repository and branch they name to the branch worker of each `GitProvider` whose `spec.url` matches, as a hint to read the remote |

### Attribution

Optional, and deliberately unable to affect *what* is written. It only names the author.

| Component | Path | Role |
|---|---|---|
| Audit ingress | [`internal/webhook/audit_handler.go`](../internal/webhook/audit_handler.go) | receives kube-apiserver audit events on `/audit-webhook/<route>` and publishes a minimal fact |
| Fact transport | [`internal/queue/fact_stream.go`](../internal/queue/fact_stream.go) | Redis Streams by default, an in-process ring with `--author-attribution-transport=memory` (which frees attribution from Redis, but not the watch resume cursors) |
| Fact index and follower | [`internal/queue/fact_index.go`](../internal/queue/fact_index.go) | a bounded, TTL'd in-process index, followed per type while at least one watch needs it |
| Author resolver | [`internal/watch/author_resolver.go`](../internal/watch/author_resolver.go) | joins a watch event to a fact within a bounded grace window |

### Support and tooling

| Component | Path | Role |
|---|---|---|
| Resume cursors | [`internal/queue/redis_store.go`](../internal/queue/redis_store.go) | per-watch `resourceVersion` cursors, so a restart resumes instead of cold-replaying |
| Telemetry | [`internal/telemetry/`](../internal/telemetry/) | metrics and OTLP setup |
| SSH and kubeconfig | [`internal/ssh/`](../internal/ssh/), [`internal/kubeconfig/`](../internal/kubeconfig/) | host-key handling, and the reject-not-strip kubeconfig safety check |
| Gitea client | [`internal/giteaclient/`](../internal/giteaclient/) | helper used by the e2e lab |
| `manifest-analyzer` CLI | [`cmd/manifest-analyzer/`](../cmd/manifest-analyzer/) | standalone read-only consumer of the analyzer library |
| `depgraph-explorer` | [`cmd/depgraph-explorer/`](../cmd/depgraph-explorer/README.md), [`internal/depgraph/explorer/`](../internal/depgraph/explorer/) | serves the dependency graph of a repository's recent commits as an interactive page |
| Mutation capture lab | [`cmd/mutation-capture-lab/`](../cmd/mutation-capture-lab/), [`internal/mutationlab/`](../internal/mutationlab/) | records real API mutations for test corpora |

## What watches a Kubernetes API server

Five components observe an API server, and they are easy to mistake for duplicates of each other.
Only two of them observe **types**, and those two are complementary by design.

```mermaid
flowchart LR
    subgraph CFGC["Config plane API"]
        OWNCR["Our own CRs<br/>+ Namespace labels"]
        SURF["CustomResourceDefinition<br/>APIService"]
    end

    subgraph SRC["Source cluster API"]
        DISCO["Discovery<br/>ServerGroupsAndResources()"]
        OBJ["Objects of claimed types"]
        NSL["Namespace labels"]
    end

    OWNCR -->|"controller-runtime informers"| C1["controller cache"]
    SURF -->|"dynamicinformer, config plane only"| C2["API-surface triggers"]
    DISCO -->|"poll: 30s + rule change + trigger"| C3["catalog refresh"]
    OBJ -->|"raw WATCH, sendInitialEvents"| C4["target watches"]
    NSL -->|"periodic LIST, lazily armed"| C5["namespace snapshot"]

    C2 -->|"refresh sooner"| C3
    C1 --> RECON["reconcilers"]
    C3 --> PLAN["watched-type tables"]
    C5 --> PLAN
    PLAN --> C4
```

| Observer | Observes | Cluster | Mechanism |
|---|---|---|---|
| Controller cache | the operator's own custom resources, plus `Namespace` (label changes only) | config plane | controller-runtime informers ([`cmd/main.go:1223`](../cmd/main.go#L1223)) |
| API-surface triggers | **types**: `CustomResourceDefinition` and `APIService` objects | config plane only | one private `dynamicinformer` per resource ([`internal/watch/manager_catalog.go:447`](../internal/watch/manager_catalog.go#L447)) |
| Catalog refresh | **types**: the served API surface | every cluster, including remote | polled every 30s, plus rule changes and the trigger above ([`internal/watch/owner.go:389`](../internal/watch/owner.go#L389)) |
| Target watches | **objects** of claimed types | source cluster | raw `dynamic ... Watch()`, no informer and no cache ([`internal/watch/target_watch.go:1420`](../internal/watch/target_watch.go#L1420)) |

Two more paths reach the operator without being watches at all. The audit webhook is a **push** from
kube-apiserver; it observes no state. The `CommitRequest` server's watch of a source cluster's
requests is a raw `dynamic ... Watch()` too, one per `KubeProvider` that reconciles them, scoped to
the namespaces it lends. The
applier claim reconciler reads each applier claim's `Kustomization` or `Application` with a GET on its own
tick rather than a watch, so a cluster without Flux or Argo CD needs no informer for them.

### Why two type observers is correct

The catalog refresh is the authority. It is the only thing that produces a `typeset.Scan`, and it is
the only path a **remote** source cluster has, because the trigger informers run in the config plane
only. Discovery has no watch verb, so there is nothing to subscribe to.

The CRD and APIService informers exist to say "refresh sooner than 30 seconds". They hold no
judgment, feed no registry, and post a shared-refresh trigger onto the watch plane owner's queue,
which then marks dirty only the GitTargets whose rendered plan the refresh actually changed
([watch-manager-ownership.md](design/watch-manager-ownership.md)). Removing them would cost latency
on a freshly installed CRD, not correctness. Each one runs under its own context rather than a
shared informer factory, because a factory records a resource as started forever, and a trigger
stopped on `Forbidden` could then never be re-armed.

### The duplication that does exist

Not in the observers. Three places currently recompute a GitTarget's watch set from the same
watched-type table:

- the runner, at [`target_watch.go:286`](../internal/watch/target_watch.go#L286);
- the status roll-up, at [`stream_readiness.go:145`](../internal/watch/stream_readiness.go#L145);
- the resident table store itself, in [`watched_type_resolver.go`](../internal/watch/watched_type_resolver.go).

They agree today only because each re-derives the same answer from the same inputs, and the runner
then cancels and rebuilds every stream whenever any part of the set changes. That is the problem
[`design/target-watch-plan.md`](design/target-watch-plan.md) sets out to fix: diff the plan by
collection, and start, restart or cancel only the collections that changed. The branch worker's queue
is untouched by that plan, so a canceled collection's already-queued work still runs.

## From a served type to an open stream

The path a new CRD takes to become an open watch, and the three places it can stop.

```mermaid
sequenceDiagram
    participant K as Source cluster API
    participant T as Trigger informer
    participant C as APIResourceCatalog
    participant R as typeset.Registry
    participant W as WatchedTypeTable
    participant S as Target watch
    participant G as BranchWorker

    Note over T: config plane only
    K->>T: CRD created
    T->>C: wake the refresh
    C->>K: ServerGroupsAndResources()
    K-->>C: served resources, failed group/versions
    C->>R: Scan (policy-annotated, no judgment)
    R->>R: additions fast, removals slow
    R->>W: followable set
    Note over W: intersect with compiled rules<br/>and the admitted namespaces
    W->>S: claimed ∩ followable, one stream per collection
    S->>K: WATCH sendInitialEvents=true
    K-->>S: ADDED replay, then initial-events-end
    S->>G: desired set + mark-and-sweep
    K-->>S: live events
    S->>G: per-object writes
```

Three gates can stop a type before it reaches a stream:

1. **Followability.** The type must serve `get`, `list`, and `watch`, resolve to a unique kind, and
   come from trusted discovery. A degraded group version keeps its last-known record and is
   `Retained`, never treated as withdrawn.
2. **The claim.** Some rule attached to the GitTarget must select it, and the GitTarget's namespace
   must be admitted by the `KubeProvider`.
3. **The acceptance gate.** The Git folder must be one the operator can own. A refusal is recorded
   as `GitPathAccepted=False` and nothing is committed. Writes are not the only thing that runs it:
   the periodic refresh reads the folder too, so content pushed by somebody else is reported
   without waiting for a write to discover it.

## How the controllers wake each other

Each reconciler watches the objects its decision reads, so a dependent reconciles soon after a spec
it depends on changes. The watches use narrow predicates: a generation change for the operator's own
kinds, a label change for a `Namespace`, and a `Ready` transition for a `KubeProvider`.

- **`GitTargetReconciler`** watches `GitBranch`, `GitProvider`, `KubeProvider`, `Namespace` labels,
  `WatchRule` and `ClusterWatchRule`, and the `FluxClaim` and `ArgoCDClaim` its `GitTarget`s name, for
  `ApplierClaimReady`. It does not watch encryption Secrets, so their recovery is picked up by the
  periodic reconcile instead of keeping every Secret value in the cache.
- **`ApplierClaimReconciler`**, one per claim kind, watches its claims, the `GitTarget`s that name
  them, `GitBranch`es, `GitProvider`s, `KubeProvider`s and `Namespace` labels, and the other claims of
  its kind that wait in line for the same applier. It does not watch the appliers: it reads the
  `Kustomization` or `Application` on its tick, so a cluster without the Flux or Argo CD CRDs needs no
  informer for them.
- **`WatchRuleReconciler` and `ClusterWatchRuleReconciler`** watch `GitTarget`, `KubeProvider` and
  `Namespace` labels, plus the watch manager's stream events for `StreamsRunning`. They fill the rule
  store and start the rule-change reconcile.
- **`GitBranchReconciler`** watches `GitProvider`s, `Namespace` labels and the `GitTarget`s naming it,
  plus its branch worker's events. It proves the credential with a push session, keeps the branch
  claim, and publishes the worker's `status.remote`.
- **`KubeProviderReconciler`** validates the connection, decides whether the provider may be used at
  all (the installation's `inCluster` consent, and which namespace holds its audit route), and wakes
  the other providers on the same route when one is created, deleted or moved. It also writes
  `CommitRequestsServed` from the `CommitRequest` server's reports.
- **`GitProviderReconciler`** and **`GitReceiverReconciler`** watch only their own objects: the first
  checks reachability and manages the signing key, the second publishes `status.webhookPath` once its
  token Secret holds a token.
- **`CommitRequestReconciler`** serves the control cluster's `CommitRequest`s through the shared core,
  four at a time, so one request's wait for its author does not hold up the others. The
  `CommitRequest` server serves the source clusters' requests through the same core, with one watch per
  `KubeProvider` that reconciles them.

## Startup sequence

[`cmd/main.go`](../cmd/main.go) assembles everything onto one controller-runtime manager, in this
order. Three flags change what is built: `--receiver-bind-address` (the push receiver),
`--redis-addr` (watch resume cursors) and `--author-attribution` (the audit ingress and the fact
pipeline).

```mermaid
flowchart TD
    A[Parse flags, logger, build info] --> B[Telemetry and metrics server]
    B --> C[Controller-runtime manager]
    C --> D[Rule store]
    D --> E[Worker manager, and the store of what applier claims read]
    E --> R{--receiver-bind-address set?}
    R -->|yes| Ri[Push receiver: deliveries wake branch workers]
    R -->|no| Rj[No receiver: a moved branch is found by a push or the refresh]
    Ri --> F
    Rj --> F
    F[Watch manager and event router] --> P[Apply dispatcher and claim status writer, wired to the workers]
    P --> G[WatchRule and ClusterWatchRule controllers]
    G --> H{--redis-addr set?}
    H -->|yes| Hi[Cursor store, and a readiness gate on Redis]
    H -->|no| Hj[No cursor store: every reconnect replays]
    Hi --> Hq{--author-attribution?}
    Hj --> Hq
    Hq -->|yes| I[Fact transport, index and follower;<br/>audit server and author resolver]
    Hq -->|no| J[No fact pipeline; every commit by the committer]
    I --> K[Register the watch manager]
    J --> K
    K --> L[The other controllers, and the CommitRequest server]
    L --> M[Certificate watchers and health checks]
    M --> N[mgr.Start]
```

`--author-attribution` defaults to on in the binary, and the Helm chart sets it off, so a first
install runs without audit. The fact transport is `--author-attribution-transport`: `redis`, the
default, needs `--redis-addr`; `memory` keeps the streams in the process and is refused unless
`--replica-count` is 1.

## Where to read next

- [`architecture.md`](architecture.md) for how the pieces work together, starting at Ground Rules
  and Mental Model.
- [`design/target-watch-plan.md`](design/target-watch-plan.md) for the implementable plan that
  replaces wholesale stream replacement with an incremental diff.
