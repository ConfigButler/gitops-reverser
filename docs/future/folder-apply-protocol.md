# How the operator and its applier talk

Status: **explainer for a plan, built through step 4**. The operator's side is the `FolderApplyClaim`
([configuration](../configuration.md#folder-apply-folderapplyclaim)), which presents a ServiceAccount
token; the applier is `cmd/folder-apply`, which serves every
`FolderApplier` of its cluster. It walks through the protocol that
[the folder-apply plan](folder-apply-plan.md) proposes, with diagrams. The plan holds the
reasons and the decisions; this page shows how the pieces fit.

## In one paragraph

Two processes, each with its own objects, and only HTTP between them. The operator decides when a
folder is applied and holds the Git write credentials. The applier applies a folder when asked and
holds the cluster write access and the SOPS keys. The operator sends a request carrying a
commit and the files its build reads; the applier answers with a stream that says, per object, what
it is about to do and what each write made. The operator never reads the applier's objects, and the
applier never reads the operator's. A custom resource on each side configures that side and records
its state; neither is a message channel. Who may call is Kubernetes' own business: the operator
presents its ServiceAccount token, and RBAC decides; the applier is recognized by its TLS
certificate. No secret is shared.

## Who holds what

```mermaid
flowchart LR
    subgraph op["Operator pod: ServiceAccount gitops-reverser"]
        GT["GitTarget<br/>spec.applierClaimRef"]
        WA["FolderApplyClaim<br/>which FolderApplier to ask"]
        BW["Branch worker<br/>decides when to apply"]
        DSP["Dispatcher<br/>sends requests, reads reports"]
        GITCRED["Git write credentials"]
    end

    subgraph ap["Applier pod: ServiceAccount gitops-reverser-folder-apply"]
        DA["FolderApplier<br/>path, identity, prune, decryption"]
        APP["Build, apply, prune"]
        KEYS["SOPS key Secret"]
    end

    API["API server<br/>of the applied cluster"]
    GIT["Git"]

    GT --> WA
    BW --> DSP
    DSP -- "POST apply or plan, GET describe<br/>ServiceAccount token, over TLS" --> APP
    APP -- "report stream" --> DSP
    DA --> APP
    KEYS --> APP
    APP -- "server-side apply, delete" --> API
    API -- "watch events, audit" --> BW
    BW -- "push" --> GIT
    GITCRED --> BW
```

The line between the two pods is the trust boundary: nothing in the operator's pod can read the
keys or write the applied cluster, and nothing in the applier's pod can push to Git.

| Object | Lives with | Read by | Says |
| --- | --- | --- | --- |
| `GitTarget` | Operator | Operator | Which applier applies its folder: `spec.applierClaimRef: {kind: FolderApplyClaim, name}` |
| `FolderApplyClaim` | Operator | Operator | Which `FolderApplier` to ask, in its own namespace. Its `status.operation` is the operator's record of the attempt it asked for |
| `FolderApplier` | Applier | Applier | What to apply (repository, branch, path), as whom, prune, decryption. Its status records the operation, the inventory, the last plan and the last run, for the applier and for a person with `kubectl` |
| Key Secret | Applier | Applier only | The SOPS private keys, in Flux's layout |

## The calls

Three calls, all under one URL: where the installation serves folder-apply (the operator's
`--folder-apply-url`, which the chart sets to its Service), then `/appliers/<namespace>/<name>` of the
`FolderApplier`, for example
`https://gitops-reverser-folder-apply.flux-system.svc:9443/appliers/team-a/web`. Every call carries the
operator's ServiceAccount token ([who may call](#who-may-call-and-who-answers)), so nothing a user
creates names that host, and the operator follows no redirect from it.

| Call | Who sends it | Answer |
| --- | --- | --- |
| `GET {url}` (describe) | The operator: when it reconciles the `FolderApplyClaim`, when a report breaks off, and on start | What the applier applies, whether it reports, the public recipients of its keys, and its last operation |
| `POST {url}/apply` | The dispatcher, for an attempt the worker decided | A report stream |
| `GET {url}/runs/{id}` | The operator, when a report broke off while the applier carried on | The run as recorded: every `plan`, `write`, `delete` and the `end` |

### Describe

```json
{
  "protocol": 1,
  "repository": "https://git.example.com/team-a/platform.git",
  "branch": "main",
  "path": "apps/web",
  "reports": true,
  "recipients": ["age1qyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqs3290gq"],
  "operation": {
    "id": "7f3c2e",
    "commit": "9d1e4b2",
    "mode": "apply",
    "phase": "Succeeded",
    "startedAt": "2026-12-14T10:02:11Z",
    "endedAt": "2026-12-14T10:02:12Z"
  }
}
```

The operator uses it three ways: the binding check (every `GitTarget` naming this applier writes
`branch`, inside `path`), the recipients the write path encrypts to, and the last operation, for
[a broken report](#when-the-report-breaks-off) and [a restart](#when-a-process-restarts). An answer
of anything but this shape leaves the `FolderApplyClaim` not `Configured`.

### Apply

The request names the operation, the commit and why, and carries the files the build reads, taken
from that commit:

```json
{
  "protocol": 1,
  "id": "8a41d0",
  "repository": "https://git.example.com/team-a/platform.git",
  "branch": "main",
  "commit": "c0ffee1",
  "reason": "ForeignCommit",
  "mode": "apply",
  "expectKey": "<32 random bytes, base64>",
  "files": {
    "apps/web/kustomization.yaml": "<base64>",
    "apps/web/deployment.yaml": "<base64>",
    "apps/web/db.sops.yaml": "<base64>"
  }
}
```

`takeOver: true`, absent here, lets the run change objects that name another `FolderApplier` as theirs
([one applier per object](folder-apply-plan.md#one-applier-per-object)). Without it such an object fails
the run. GitOps Reverser does not send it yet. It is planned as the one retry after a run that failed for
that reason, which needs a code beside the `end` event's text
([a failed apply says why](folder-apply-plan.md#a-failed-apply-says-why)).

`mode` is `apply`, `plan` (dry run only, nothing written) or `recover` (apply without force, after
both processes died; see [below](#when-a-process-restarts)). A `plan` request may add `planOf:
recover`, to dry-run as a recovery writes: without force, dropping the fields another manager owns.
`expectKey` keys the hashes among the expected values; the operator makes a new one for each request
and keeps it, and the applier uses it for that run and never stores it.

The answer is `200` with `Content-Type: application/x-ndjson`, one event per line:

```text
{"event":"plan","object":"apps/v1/Deployment/team-a/web","action":"update","readVersion":"48211","paths":["spec.replicas"]}
{"event":"plan","object":"v1/Secret/team-a/db","action":"unchanged","readVersion":"48190"}
{"event":"write","object":"apps/v1/Deployment/team-a/web","uid":"6d0c…","readVersion":"48211","version":"48230"}
{"event":"plan","object":"v1/ConfigMap/team-a/old-flags","action":"prune","readVersion":"47002"}
{"event":"delete","object":"v1/ConfigMap/team-a/old-flags","uid":"91ab…","result":"accepted"}
{"event":"end","phase":"Succeeded"}
```

| Event | When | What the worker does with it |
| --- | --- | --- |
| `plan` | After each object's dry run | Notes the version read; from here until a `write` or `end`, versions of this object are held, not judged |
| `write` | After each answered write | Adds `(uid, version)` to the attempt's set: that version is the applier's |
| `unknown` | A write got no answer from the API server | Keeps holding the object until the read, audit or the content rule decides |
| `delete` | After each delete the API server accepted, or found gone | Adds the `uid` to the pruned set |
| `end` | The run is over | Releases what is still held; ends the hold on pushes |

An encrypted object's `plan` names the changed paths, never values.

The applier sends an apply with no dry run before each write ([measured](folder-apply-plan.md#speed-and-why-the-request-count-decides-it)),
so its `plan` events carry the version each object's metadata was read at, the action `apply` (or
`create`), and no expected values; its `write` events carry no changed paths. It stores the `plan`
events before the writes they announce. An `unknown` event carries expected values from a dry run
made after the loss; after a crash the operator gets them from a
`plan` mode request of the same commit, and holds the objects until then, into the next attempt if
it must. Expected values name the fields the applier owns as `managedFields` names them, list items
by key. A `Secret`'s values, and any value over 64 bytes, are HMACs keyed by the request's
`expectKey`.

## Who may call, and who answers

Kubernetes already has both halves, and GitOps Reverser already uses them: its metrics endpoint
checks a caller with controller-runtime's `filters.WithAuthenticationAndAuthorization`, and its
chart mints serving certificates with cert-manager.

**The caller: a ServiceAccount token, checked by the API server.** The operator's pod mounts a
projected ServiceAccount token whose audience is `folder-apply`, which the kubelet
renews before it expires. Every call carries it as `Authorization: Bearer <token>`. The applier:

1. asks the API server who the token belongs to (a `TokenReview` for that audience), which answers
   `system:serviceaccount:gitops-reverser:gitops-reverser`, or refuses the token;
2. asks whether that identity may make this call on this `FolderApplier` (a `SubjectAccessReview`
   for the custom verb `apply`, `plan` or `describe` on `folderappliers`, by name and namespace);
3. answers the call only if both say yes. Anything else gets the same `404` as an unknown path.

```mermaid
sequenceDiagram
    participant O as Operator
    participant A as Applier
    participant K as API server

    O->>A: POST apply, Bearer token, over TLS
    A->>K: TokenReview, audience folder-apply
    K-->>A: system:serviceaccount:gitops-reverser:gitops-reverser
    A->>K: SubjectAccessReview: apply folderappliers/web in team-a
    K-->>A: allowed
    A-->>O: 200, the report stream
```

Who may ask which applier is then a `Role` like any other, visible to `kubectl auth can-i apply
folderappliers/web --as system:serviceaccount:gitops-reverser:gitops-reverser -n team-a`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: gitops-reverser-may-apply
  namespace: team-a
rules:
  - apiGroups: ["configbutler.ai"]
    resources: ["folderappliers"]
    verbs: ["describe", "apply", "plan"]   # custom verbs: no get, so the operator cannot read the object
```

What that buys over a shared signing Secret:

- **Nothing to create, hand out or rotate.** The token is short-lived, renewed by the kubelet, and
  dies with the pod it was issued to.
- **The grant is RBAC.** Per namespace, per `FolderApplier`, per verb. A CI job's ServiceAccount
  can be given `plan` and nothing else.
- **A token is good for one audience only.** The applier refuses the operator's ordinary API token,
  and the API server refuses the applier's audience, so a token that leaks from one side opens
  nothing on the other.

The applier needs `create` on `tokenreviews` and `subjectaccessreviews` (the built-in
`system:auth-delegator` role), as every endpoint that checks callers this way does.

**The answerer: TLS with a certificate from the chart.** The chart's cert-manager Issuer mints the
applier's serving certificate for its Service name, as it does for metrics and the audit receiver,
and the operator trusts that certificate's `ca.crt`, mounted as that one file. TLS is not optional
here even with tokens: a bearer token protects neither the request nor the report from someone on
the path, and a forged `write` event in the report would make an edit look like the applier's
write. Kubernetes' own pod certificates (`PodCertificateRequest`, with `ClusterTrustBundle` for
trust) would remove cert-manager from this, once they are stable.

**Where this stops.** A `TokenReview` can only check a token from the applier's own cluster. So the
operator and the applier run in the same cluster; the cluster the applier writes to can still be
another one, through `FolderApplier.spec.kubeConfig`. An applier in another cluster is not supported:
it would need a shared key, and with it a `Secret` somebody creates and rotates.

## A normal apply

```mermaid
sequenceDiagram
    autonumber
    participant W as Branch worker
    participant D as Dispatcher
    participant A as Applier
    participant K as API server
    participant S as Watch

    W->>W: flush and push commit c0ffee1
    W->>D: apply c0ffee1, hold pushes
    D->>A: POST apply (files of c0ffee1)
    A->>A: record operation, build, write superset inventory
    A->>K: dry run Deployment web
    A-->>D: plan web, read 48211
    A->>K: apply Deployment web, precondition 48211
    K-->>A: answer: uid 6d0c, version 48230
    A-->>D: write web, 48230
    K-->>S: MODIFIED web 48230
    S->>W: event web 48230
    W->>W: (6d0c, 48230) is in the set: the applier's, not mirrored
    A->>K: delete ConfigMap old-flags, preconditions uid and version
    A-->>D: delete old-flags, accepted
    A-->>D: end Succeeded
    D->>W: Succeeded, release the hold
```

Steps 10 and 11 can come before step 9: the watch can be faster than the stream. The worker
already held the object since its `plan` event (step 6), so the event waits a few milliseconds for
the `write` instead of being judged an edit.

## What the worker decides about a version

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Judged: object not in a running attempt
    [*] --> Held: object has a plan event in the attempt
    Held --> Applier: its version arrives in a write event
    Held --> Edit: attempt ends and version is not in the set
    Held --> Unknown: unknown event, or the report broke off
    Unknown --> Applier: read, audit or content rule says so
    Unknown --> Edit: read, audit or content rule says so
    Judged --> Edit: as today
    Applier --> [*]: not mirrored
    Edit --> [*]: mirrored with its author, or Repair if the apply reverted it
```

Nothing goes from `Held` or `Unknown` to `Edit` by default. That is the rule the whole design rests
on: a write of the applier's must never be mirrored as an edit, because that would also cancel the
`Repair` of the edit it reverted.

## When the report breaks off

The connection drops while the applier carries on:

```mermaid
sequenceDiagram
    participant W as Branch worker
    participant D as Dispatcher
    participant A as Applier
    participant K as API server

    D->>A: POST apply
    A-->>D: plan web, read 48211
    A--xD: connection drops
    A->>K: apply web
    K-->>A: version 48230
    A->>A: finishes, records run 8a41d0
    D->>W: report broken: web is unknown, still held
    D->>A: GET describe
    A-->>D: operation 8a41d0, Succeeded
    D->>A: GET runs/8a41d0
    A-->>D: plan, write web 48230, end
    D->>W: web 48230 is the applier's, release
```

If the applier died instead, describe fails or shows a restarted applier with operation `8a41d0`
marked `Interrupted`. Then the run's record is gone with the process, and each held version is
decided by audit when there is an audit route, or else by the content rule: the first version after
the one read that carries the dry run's values on every field the folder sets is the applier's.
Then the worker decides again, as after any failed apply.

## When a process restarts

| Who restarts mid-apply | What happens |
| --- | --- |
| The applier | Its report breaks off ([above](#when-the-report-breaks-off)). On start it marks the operation it did not finish `Interrupted`. The operator, which watched throughout, resolves what was not reported and asks again. Edits made in between were seen and judged as usual |
| The operator | The applier holds the files, finishes, and records the run. The new operator asks describe before its first snapshot and follows the operation until it ends, as it follows a Flux operation today, then takes its snapshots |
| Both | Describe shows the operation `Interrupted`. The operator starts no snapshot for the `GitTarget`s that name this applier, sends the recorded commit again in `recover` mode, which applies without force so edits made while both were down are kept, and takes its snapshots after `end` |

```mermaid
sequenceDiagram
    participant O as Operator, restarted
    participant A as Applier, restarted

    A->>A: on start: operation 8a41d0 Running, not mine to finish, mark Interrupted
    O->>A: GET describe
    A-->>O: operation 8a41d0 at c0ffee1, Interrupted
    O->>O: hold snapshots of the GitTargets naming this applier
    O->>A: POST apply, mode recover, files of c0ffee1
    A-->>O: plan, write, ... end
    O->>O: take the snapshots: edits kept by recover are mirrored as edits
```

## The objects, side by side

What a team writes for one folder:

```yaml
# Operator side: where to ask.
apiVersion: configbutler.ai/v1alpha3
kind: FolderApplyClaim
metadata:
  name: web
  namespace: team-a
spec:
  folderApplierRef:
    name: web
---
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: web
  namespace: team-a
spec:
  path: apps/web
  applierClaimRef:
    kind: FolderApplyClaim
    name: web
  # ... provider, branch and rules as today
---
# Applier side: what to apply, and how.
apiVersion: configbutler.ai/v1alpha3
kind: FolderApplier
metadata:
  name: web
  namespace: team-a
spec:
  repository: https://git.example.com/team-a/platform.git
  branch: main
  path: apps/web
  prune: true
  decryption:
    provider: sops
    secretRef:
      name: sops-age            # *.agekey entries, as for Flux
```

The two sides agree through describe, not through each other's objects: the operator checks that
the `FolderApplier`'s repository, branch and path match the `GitTarget`, and the applier refuses a
request for anything else. Nothing is shared between them, not even a Secret: the `Role`
[above](#who-may-call-and-who-answers) is the whole agreement on who may ask.

## What this is not

- **Not a message bus through custom resources.** The operator could have read the
  `FolderApplier`'s status instead of calling describe. It does not, for two reasons: the operator
  then needs no RBAC to read the applier's kinds, and there is exactly one way the two learn about
  each other.
- **Not a long-running watch.** One request per attempt, one stream per request, and describe when
  the operator needs to know where things stand.
- **Not Flux's notification protocol.** The request and the report are ours.
