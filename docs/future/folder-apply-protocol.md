# How the operator and folder-apply talk

Status: **built, and not for production yet.** The parts marked *not built* name their step in
[the plan](folder-apply-plan.md#steps), which also holds the reasons and the decisions. This page is
the protocol: the calls, the report, who may ask, and what happens when one side stops.

Two processes, each with its own objects, and only HTTP between them. The operator decides when a
folder is applied, and sends the commit and the files its build reads. The applier applies them, and
answers with a stream that says what each write made. Neither reads the other's objects, and they
share no secret.

## Who holds what

```mermaid
flowchart LR
    subgraph op["Operator pod"]
        GT["GitTarget<br/>spec.applierClaimRef"]
        CL["FolderApplyClaim<br/>which FolderApplier to ask"]
        BW["Branch worker<br/>decides when to apply"]
        GITCRED["Git write credentials"]
    end

    subgraph ap["folder-apply pod"]
        FA["FolderApplier<br/>path, identity, prune"]
        APP["Build, apply, prune"]
    end

    API["API server<br/>of the applied cluster"]
    GIT["Git"]

    GT --> CL
    CL --> BW
    BW -- "describe, apply, runs<br/>ServiceAccount token, over TLS" --> APP
    APP -- "report stream" --> BW
    FA --> APP
    APP -- "server-side apply, delete" --> API
    API -- "watch events" --> BW
    BW -- "push" --> GIT
    GITCRED --> BW
```

The line between the two pods is the trust boundary. The operator's pod needs no write access to the
applied cluster, and the applier's pod holds no Git credential.

| Object | Read by | Says |
| --- | --- | --- |
| `GitTarget` | Operator | Which claim applies its folder: `spec.applierClaimRef` |
| `FolderApplyClaim` | Operator | Which `FolderApplier` to ask, in its own namespace. `status.operation` is the operator's record of the apply it asked for |
| `FolderApplier` | Applier | What to apply, as whom, and whether to prune. Its status is the applier's store: the operation, the plan and the inventory |

## The calls

Every URL starts with where folder-apply is served (the operator's `--folder-apply-url`, which the
chart sets to the Service it renders), then `/appliers/<namespace>/<name>` of the `FolderApplier`.

| Call | RBAC verb | Asked | Answer |
| --- | --- | --- | --- |
| `GET {url}` (describe) | `describe` | When the claim is checked, before each apply, and while a run is followed | What the applier applies, and its last run |
| `POST {url}/apply` | `apply`, or `plan` for `mode: plan` | For an apply the branch worker decided | [The report](#the-report), streamed |
| `GET {url}/runs/{id}` | `describe` | When a report broke off | The run as recorded: its operation and its events |

| Status | Means | The operator |
| --- | --- | --- |
| `400` | The body is no request, or is longer than 8 MiB | Asks again, 15 seconds later at the earliest: only a change of configuration helps |
| `404` | Not allowed, not known, or a request for another repository, branch or protocol version. One answer for all, so it tells a stranger nothing | As for `400` |
| `408` | The request took over a minute to arrive | As for `409` |
| `409` | Another run is going: a `FolderApplier` runs one at a time | Asks again after its backoff |
| `429` | As many runs are going as the process takes, 4 by default ([limits](folder-apply-plan.md#limits)) | As for `409` |
| `500` | The applier could not read its own state, and started nothing | As for `409` |

### Describe

```json
{
  "protocol": 1,
  "repository": "https://git.example.com/team-a/platform.git",
  "branch": "main",
  "path": "apps/web",
  "prune": true,
  "reports": true,
  "operation": {"id": "2026-12-14T10:02:11.48Z", "commit": "9d1e4b2", "mode": "apply", "phase": "Succeeded"}
}
```

The operator checks that every `GitTarget` naming the claim writes that repository and branch, inside
that path. It follows a run by `operation`, whose `phase` is `Running`, `Succeeded`, `Failed` or
`Interrupted`. One that did not succeed has [a `cause`](#why-a-run-failed) and a `reason` in words. Any
other answer leaves the claim not `Configured`.

`prune` says whether an apply deletes what left the folder. The operator does not use it yet (step 6).
*Not built:* the public `recipients` of the applier's keys (step 7).

### Apply

```json
{
  "protocol": 1,
  "id": "2026-12-14T10:07:40.12Z",
  "repository": "https://git.example.com/team-a/platform.git",
  "branch": "main",
  "commit": "c0ffee1",
  "reason": "ForeignCommit",
  "mode": "apply",
  "expectKey": "<32 random bytes, base64>",
  "takeOver": [
    {"object": {"apiVersion": "v1", "kind": "ConfigMap", "namespace": "team-a", "name": "flags"}, "from": "team-a/api"}
  ],
  "files": {
    "apps/web/kustomization.yaml": "<base64>",
    "apps/web/deployment.yaml": "<base64>"
  }
}
```

| Field | Meaning |
| --- | --- |
| `id` | Names the run in describe and in `runs/{id}` |
| `mode` | `apply`; `plan`, which dry-runs and writes nothing; or `recover`, which applies without force. The operator does not send `recover` yet (step 6) |
| `planOf` | With `mode: plan`, the mode to plan for. `recover` dry-runs as a recovery writes: without force, leaving the fields another manager changed |
| `takeOver` | The objects this run may take from another `FolderApplier`, each with the one that applies it now, as `<namespace>/<name>`. An object that names another `FolderApplier` than `from` fails the run, and so does one that is not listed, unless `spec.takeOverFrom` names its owner ([one applier per object](folder-apply-plan.md#one-applier-per-object)). The operator does not send it yet (step 6) |
| `expectKey` | Keys the hashes in the report's [expected values](#expected-values). New for each request, and never stored by the applier |
| `files` | The files the build reads, from that commit, by path from the repository root. A request may be 8 MiB, in which base64 leaves room for 5.4 MiB of files |

A run goes on when the caller goes away, or stops reading the report for 10 seconds. `spec.timeout`
bounds it, and a write that cuts off is reported as `unknown`.

### The report

The answer is `200` with `Content-Type: application/x-ndjson`, one event per line:

```text
{"event":"plan","object":{"apiVersion":"apps/v1","kind":"Deployment","namespace":"team-a","name":"web"},"action":"apply","uid":"6d0c…","readVersion":"48211"}
{"event":"write","object":{"apiVersion":"apps/v1","kind":"Deployment","namespace":"team-a","name":"web"},"uid":"6d0c…","readVersion":"48211","version":"48230"}
{"event":"plan","object":{"apiVersion":"v1","kind":"ConfigMap","namespace":"team-a","name":"old-flags"},"action":"prune","uid":"91ab…","readVersion":"47002"}
{"event":"delete","object":{"apiVersion":"v1","kind":"ConfigMap","namespace":"team-a","name":"old-flags"},"uid":"91ab…","readVersion":"47002","result":"accepted"}
{"event":"end","phase":"Succeeded"}
```

| Event | Sent | What the operator does with it |
| --- | --- | --- |
| `plan` | Before an object's write or delete | Keeps the version read, for a write whose answer is lost |
| `take` | After the applier took over the fields another manager held, before the object's own `write` ([a field that leaves Git](folder-apply-plan.md#a-field-that-leaves-git)) | `(uid, version)` is the applier's too. The object stays held, since its `write` follows |
| `write` | After each write that changed the object | `(uid, version)` is the applier's |
| `unknown` | A write got no answer, and something wrote the object since | Holds the object until its content decides |
| `delete` | After each delete the API server accepted (`accepted`), or found done (`gone`) | Every later version of that `uid` is the applier's |
| `end` | Last | Decides what is still held. Its `phase` is `Succeeded`, or `Failed` with a `cause` and a `reason` |

- **An apply sends no dry run**, so its `plan` says only `take`, `create` or `apply`
  ([why](folder-apply-plan.md#speed-and-why-the-request-count-decides-it)). In plan mode the action is
  `create`, `update` or `unchanged`, with the changed fields in `paths` as JSON pointers, never their
  values. `skip` is an object a prune leaves, with the `reason`.
- **Every `plan` is stored before the write it announces**, so an object with no `plan` was never
  written.
- **`end` says what the run did to the cluster**, and is sent also when storing that failed. Describe
  then answers it from memory until it is stored. If the process dies first, the run is
  `Interrupted`.

#### Why a run failed

The `cause` is the same in `end`, in describe and in the `FolderApplier`'s status. The `reason` beside
it is for people, and is cut after 4 KiB.

| `cause` | The run did not succeed because |
| --- | --- |
| `BuildFailed` | The folder does not build, or holds an object that is still encrypted. Nothing was written |
| `TooLarge` | The record of its objects does not fit the `FolderApplier`'s status. Nothing was written |
| `OwnedByAnother` | Objects name another `FolderApplier`. `ownedByAnother` lists each `object` and its `owner`. Nothing of their stage was written |
| `WriteRefused` | The API server refused a write, or a read a write needs, or an object is being deleted and cannot be written yet |
| `NoAnswer` | The API server did not answer a read or a write |
| `PruneFailed` | Every write succeeded, and a delete did not |
| `TimedOut` | `spec.timeout` ran out, or a `Namespace` or a CRD of the folder was not ready within a minute |
| `StateNotStored` | The plan or the inventory could not be stored before a write |
| `Interrupted` | The applier stopped in the run |

#### Expected values

`expect` on a `plan` or `unknown` event holds the values the write leaves, from a dry run: one for
each field the applier owns, named as `managedFields` names it, list items by key. The operator
compares them with a version it cannot place ([a lost answer](folder-apply-plan.md#a-write-whose-answer-is-lost)).
A `Secret`'s values, and any value over 64 bytes, are HMACs keyed with the request's `expectKey`. When
a report carries none, the operator asks for them with a `plan` request of the same commit. The `plan`
of a `take` holds up to four values the object has *before* the apply, which a take leaves as they are.

## Who may call, and who answers

**The caller is a ServiceAccount, checked by the API server.** The operator sends a token the kubelet
issues for the audience `folder-apply` and renews. For each call, the applier asks the API server:

1. whose token it is, for that audience (a `TokenReview`);
2. whether that identity may use the call's verb on this `FolderApplier` (a `SubjectAccessReview`).

It keeps an answer for 10 seconds, and a no is a `404`. So there is no key to create or rotate, the
grant is plain RBAC, and a token that leaks from one side opens nothing on the other.

The chart grants the operator all three verbs on every `FolderApplier` (`folderApply.allowOperator`).
To grant them per namespace, turn that off and write a `Role`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: gitops-reverser-may-apply
  namespace: team-a
rules:
  - apiGroups: ["configbutler.ai"]
    resources: ["folderappliers"]
    verbs: ["describe", "apply", "plan"]   # no get: the operator cannot read the object
```

**The answerer is known by its certificate**, which cert-manager mints for the applier's Service. The
operator trusts only the CA the chart mounts, follows no redirect and uses no proxy. Keep TLS on: a
token protects neither the request nor the report on the way, and a forged `write` event would make
an edit look like the applier's.

**Both run in one cluster**, since a `TokenReview` can only check a token of its own. The cluster the
applier writes to may become another one (`spec.kubeConfig`, step 8).

## A normal apply

```mermaid
sequenceDiagram
    participant W as Operator
    participant A as folder-apply
    participant K as API server

    W->>W: push commit c0ffee1, then hold pushes and versions
    W->>A: POST apply (files of c0ffee1)
    A->>A: record the run, build, store the superset inventory
    A->>K: read the metadata of the stage's objects
    A->>A: store the plan
    A-->>W: plan web, read at 48211
    A->>K: apply web, only at 48211
    K-->>W: watch event: web 48230
    K-->>A: uid 6d0c, version 48230
    A-->>W: write web, 48230
    W->>W: 48230 is the applier's: not mirrored
    A->>K: delete old-flags, only at its uid and version
    A-->>W: delete old-flags, accepted
    A->>A: store the inventory and the end
    A-->>W: end Succeeded
    W->>W: decide what is still held, push again
```

The watch can be faster than the report, as here. So the operator holds every object of the
applier's folders from the moment it asks, and not from the `plan` line.

## What the operator decides about a version

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Held: an apply runs
    [*] --> Edit: no apply runs
    Held --> Applier: reported as its write or delete
    Held --> Edit: the run ended, and did not report it
    Held --> Unknown: no answer, or the report broke off
    Unknown --> Applier: the run's record, or the content, says so
    Unknown --> Edit: the run's record, or the content, says so
    Applier --> [*]: not mirrored
    Edit --> [*]: mirrored
```

Nothing goes from `Unknown` to `Edit` by default. A write of the applier's that is mirrored as an edit
would also cancel the `Repair` of the edit it reverted. The exact rules are in
[the plan](folder-apply-plan.md#telling-the-appliers-writes-from-edits).

## When something stops

| What stops, mid-apply | What happens |
| --- | --- |
| The connection | The applier carries on. The operator asks describe until the run has ended, then reads `runs/{id}`, which has every event |
| The applier | On start it marks its run `Interrupted`. `runs/{id}` then holds the stored plan and no writes: an object without a `plan` was not written, and the content decides the others. The operator asks again after its backoff |
| The operator | The applier finishes the run and records it. The new operator holds the folder's objects before the first live event, and follows the run by describe and its record |
| Both | *Not built* (step 6): the operator's snapshots can revert part of the commit in Git ([recovery](folder-apply-plan.md#recovery-after-a-crash)) |

The applier keeps the last run that applied anything, in memory and in the `FolderApplier`'s status. A
`plan` run is not kept.

## The objects, side by side

```yaml
# Operator side: which FolderApplier to ask.
apiVersion: configbutler.ai/v1alpha3
kind: FolderApplyClaim
metadata:
  name: web
  namespace: team-a
spec:
  kubeProviderRef:              # the cluster the FolderApplier applies to
    name: local
    namespace: gitops-reverser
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
  # ... gitBranchRef and kubeProviderRef, as for any GitTarget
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
  prune: true                   # the default
```

The two sides agree through describe, not through each other's objects.
[configuration.md](../configuration.md#folder-apply-folderapplyclaim) has the claim's conditions and
grants.
