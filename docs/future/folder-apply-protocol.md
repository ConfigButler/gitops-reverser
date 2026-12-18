# How the operator and folder-apply talk

Status: **built.** [The guide](../bi-directional-folder-apply.md) is how to use folder-apply, and
[the plan](folder-apply-plan.md) has the reasons and the decisions. This page is the protocol: the calls,
the answer, who may ask, and what happens when one side stops.

Two processes, each with its own objects, and only HTTP between them. The operator decides when a
folder is applied, and sends the commit and the files its build reads. The applier applies them, and
answers once: whether it succeeded, and which versions it wrote. Neither reads the other's objects, and
they share no secret.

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
    APP -- "one answer" --> BW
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
| `FolderApplier` | Applier | What to apply, as whom, and whether to prune. Its status is the applier's store: the last operation and the inventory |

## The calls

Every URL starts with where folder-apply is served (the operator's `--folder-apply-url`, which the
chart sets to the Service it renders), then `/appliers/<namespace>/<name>` of the `FolderApplier`.

| Call | RBAC verb | Asked | Answer |
| --- | --- | --- | --- |
| `GET {url}` (describe) | `describe` | When the claim is checked, and before each apply | What the applier applies, and its last run |
| `POST {url}/apply` | `apply` | For an apply the branch worker decided | [The run](#the-answer), once it has ended |
| `GET {url}/runs/{id}` | `describe` | When the connection broke before the answer, or the operator restarted | The same run, or that it is still `Running` |

| Status | Means | The operator |
| --- | --- | --- |
| `400` | The body is no request, is longer than 32 MiB, or its files hold more than 5.4 MiB | Asks again, 15 seconds later at the earliest: only a change of configuration helps |
| `404` | Not allowed, not known, a request for another repository, branch, path or protocol version, or one without its `files`. One answer for all, so it tells a stranger nothing | As for `400` |
| `408` | The request took over a minute to arrive | As for `409` |
| `409` | Another run is going: a `FolderApplier` runs one at a time | Asks again after its backoff |
| `429` | As many runs are going as the process takes, 4 by default ([limits](folder-apply-plan.md#limits)) | As for `409` |
| `500` | The applier could not read its own state, and started nothing | As for `409` |

### Describe

```json
{
  "protocol": 2,
  "repository": "https://git.example.com/team-a/platform.git",
  "branch": "main",
  "path": "apps/web",
  "prune": true,
  "targetNamespace": "shop",
  "ignore": "/docs/\n",
  "operation": {"id": "2026-12-14T10:02:11.48Z", "commit": "9d1e4b2", "phase": "Succeeded"}
}
```

The operator checks that every `GitTarget` naming the claim writes that repository and branch, inside
that path. `operation` is the last run, whose `phase` is `Running`, `Succeeded`, `Failed` or
`Interrupted`. One that did not succeed has [a `cause`](#why-a-run-failed) and a `reason` in words. Any
other answer leaves the claim not `Configured`.

`prune` says whether an apply deletes what left the folder, `targetNamespace` where every namespaced object of
the folder is put, and `ignore` which files are left out, in the `.gitignore` format. The operator's dependency
graph draws what they change.

### Apply

```json
{
  "protocol": 2,
  "id": "2026-12-15T10:07:40.12Z",
  "repository": "https://git.example.com/team-a/platform.git",
  "branch": "main",
  "path": "apps/web",
  "commit": "c0ffee1",
  "reason": "ForeignCommit",
  "files": {
    "apps/web/kustomization.yaml": "<base64>",
    "apps/web/deployment.yaml": "<base64>"
  }
}
```

`id` names the run in describe and in `runs/{id}`. `repository`, `branch` and `path` are the ones describe
answered, and the applier refuses any other.

`files` are all the files the folder is built from, at that commit, by path from the repository root
([which those are](folder-apply-plan.md#one-list-of-files)). It is never a diff: what the applier applied
before and the files no longer hold is deleted. So `files` is required. An empty object is a folder that holds
nothing to build, and has everything deleted. A request where it is missing or `null` is refused, and starts no
run. For a folder that is not in the commit at all the operator sends no request: it makes the folder again first.

The files are as Git holds them: an encrypted file is sent encrypted, and the applier alone reads the key
([encrypted files](../configuration.md#encrypted-files-specdecryption)). The files may hold
5.4 MiB, and the whole request 32 MiB.

#### What the push changed

Two more fields say what the push changed. folder-apply then puts only that in the objects as they are in the
cluster, so an edit made through the Kubernetes API is never written over
([how the operator makes them](../spec/merge-edits-by-field.md#how-a-push-and-an-edit-meet)). A request without
`before` writes every object as `files` has it.

```json
{
  "before": {
    "apps/web/deployment.yaml": "<base64>",
    "apps/web/added.yaml": null
  },
  "known": [
    {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "web", "uid": "6d0c…"}, "spec": {}}
  ]
}
```

- **`before`** holds each file that the push changed, as the build read it before the push, and `null` for one that
  it did not read then. `{}` is a push that changed nothing. The field left out, or `null`, is a request that does not
  say.
- **`known`** holds, for each object the push changed, added or deleted, the last version in the cluster that Git had
  too. What the cluster has otherwise is an edit. It is the whole object as the API server answered it, with the
  defaults. `status` and `managedFields` may be left out.

| An object of the push | Its entry in `known` | What folder-apply does |
| --- | --- | --- |
| GitOps Reverser follows it, and Git had it | The whole version | Merges the push into the object |
| GitOps Reverser follows it, and Git did not have it | `apiVersion`, `kind`, namespace and name, and the `uid` of one that it saw in the cluster | Creates it, or merges it into one that somebody made meanwhile. One it saw that is gone stays gone |
| It is encrypted in Git, or a `Secret` | The same, with the `uid`. It may also be left out | Merges, with the decrypted file from `before` as the last version. An entry with the whole version goes before that |
| Its file has another `apiVersion` than the watch | The whole version, which is not used | Writes it as `files` has it: the two versions cannot be compared |
| GitOps Reverser does not follow it | None | Writes it as `files` has it: no edit of it would reach Git |

**`unfinished`** lists the objects where `known` is not the version that went with `before`. That happens when the
last run failed after it wrote them, or when an edit reached Git beside a push that is not applied. Each entry has:

- `known`: the version that went with `before`, as above, and the object's name alone when Git did not have it;
- `wanted`: the `wanted` of [the answer](#what-git-and-the-cluster-agree-on) to the run that failed, when that had one.

What `files` want of such an object is then what changed since `before`, put in that older version. So reverting a push
takes out what the failed run wrote, although `files` and the files before the push are the same.

Another field, `reapply`, lists objects by `apiVersion`, `kind`, `namespace` and `name` that are written as `files` has
them, whatever the push did. They are edits that GitOps Reverser refused, in a `GitTarget` with
[`onRefusal: Reapply`](../configuration.md#reverting-a-refused-edit-speconrefusal). `before` cannot say this: without the
object's file, a folder with a kustomization does not build.

**An object that the push did not change is not written,** whatever the cluster holds. The one exception is an object
without the name of a `FolderApplier`, such as one that somebody made through the API. It gets that annotation and
nothing else. Otherwise it would not be deleted when its file is.

Only what the push took out of the folder is deleted. After a change of `targetNamespace`, the operator has to send a
request without `before`: that one moves the folder.

When the files of `before` do not build, and those of `files` do, nobody can tell what the push changed. The run fails
with `BeforeNotBuilt` and writes nothing: written as `files` has it, the folder would go over every edit that is not in
Git yet. The operator pushes those edits, and then sends a request without `before`. When the cluster gives no answer
about its schema, the run fails with `NoAnswer` and writes nothing to the objects it could not merge.

### The answer

The status comes at once: `200` when the run starts, or one of the refusals above. The body comes when
the run has ended:

```json
{
  "id": "2026-12-15T10:07:40.12Z",
  "commit": "c0ffee1",
  "phase": "Succeeded",
  "written": [{
    "object": {"apiVersion": "apps/v1", "kind": "Deployment", "namespace": "shop", "name": "web"},
    "uid": "6d0c…", "version": "48230"
  }],
  "deleted": ["91ab…"]
}
```

| Field | Meaning |
| --- | --- |
| `phase` | `Succeeded` or `Failed`. `runs/{id}` also answers `Running`, and `Interrupted` for a run the applier stopped in |
| `cause`, `reason` | Why it failed, [as a code](#why-a-run-failed) and in words: at most 4 KiB, with no decrypted value |
| `ownedByAnother` | The objects another `FolderApplier` applies, each with its `owner` |
| `written` | The versions the run made, each as the object, its `uid` and the `resourceVersion` the API server answered. An object it left unchanged has none. A run that failed lists what it wrote before that |
| `deleted` | The `uid` of each object it deleted |
| `agreed` | Of each object that the push changed, [what Git and the cluster agree on](#what-git-and-the-cluster-agree-on) since the run. Only for a request with `before` |
| `kept` | The objects where an edit won from the push, each with a `reason` and, for `FieldsEdited`, the `fields`. Only for a request with `before`. Each run of one push names them again |

| `reason` in `kept` | Means |
| --- | --- |
| `FieldsEdited` | The push and an edit changed the same fields, and the edit stayed in those. The rest of the push is written |
| `Deleted` | The push changed an object that was deleted in the cluster. It stays deleted |
| `Recreated` | The push changed an object that was deleted and made again. It stays as it is |
| `NotDeleted` | The push deleted an object that was edited. It is still there, and stays in the inventory |
| `Refused` | The API server, or an admission webhook, refused the push to an object that was edited. The run failed, and `fields` are those of the push. The operator takes the push to it back. The dry run asks about every object of a stage, so all of them are named |

#### What Git and the cluster agree on

Once folder-apply is done with an object, it says what the next request has to have as `known`: what the cluster has, with
the fields of every edit as Git wants them. folder-apply read the object, merged the push and got the answer of the API
server, so nobody else can say this as exactly. A run that failed says it of the objects it was done with.

| Field | Holds |
| --- | --- |
| `object` | `apiVersion`, `kind`, `namespace` and `name` |
| `uid` | The object's. Empty when Git does not have it any more |
| `version` | The `resourceVersion` at which the run left the object. Versions before it do not have the push. Empty when the object is not in the cluster |
| `content` | The version, whole. Left out for an object that can hold a decrypted value |
| `wanted` | The same before the API server filled in its defaults. Left out when that is `content` |

Of an encrypted object, folder-apply keeps `content` and `wanted` in memory until a run succeeds. When it restarts before
that, reverting a half-applied push to a `Secret` does not take out what was written. The run succeeds, and the log names
the object ([how to fix that](../TODO.md)).

No value is in `kept`, and for an object that can hold a decrypted value no item of a list is named.

A run goes on when the caller goes away, and `spec.timeout` bounds it. The lists of the last run are
kept in memory, and its end in the `FolderApplier`'s status.

#### Why a run failed

The `cause` is the same in the answer, in describe and in the `FolderApplier`'s status.

| `cause` | The run did not succeed because |
| --- | --- |
| `KubeConfigInvalid` | The kubeconfig of `spec.kubeConfig` cannot be read, or is refused. Nothing was written |
| `BuildFailed` | The folder does not build, or a file of it cannot be decrypted. Nothing was written |
| `BeforeNotBuilt` | The folder builds, and the files of `before` do not, so nothing tells what the push changed. Nothing was written. Ask again without `before` to have the whole folder written, once the edits that wait are in Git |
| `TooLarge` | The record of its objects does not fit the `FolderApplier`'s status. Nothing was written |
| `OwnedByAnother` | Objects name another `FolderApplier`. Nothing of their stage was written |
| `WriteRefused` | The API server refused a write, in the dry run of its stage or after it, or a read a write needs. Or it does not serve the kind, or an object is being deleted and cannot be written yet. A `500` is such an answer too: it is what a number in a `ConfigMap` gets |
| `NoAnswer` | The API server did not answer a read or a write: the connection broke, the call timed out, or a gateway answered `502`, `503` or `504`. Or a write got a `500`, and the object changed all the same |
| `PruneFailed` | Every write succeeded, and a delete did not |
| `TimedOut` | `spec.timeout` ran out, or a `Namespace` or a CRD of the folder was not ready within a minute |
| `StateNotStored` | The inventory could not be stored before a write |
| `Interrupted` | The applier stopped in the run |

## Who may call, and who answers

**The caller is a ServiceAccount, checked by the API server.** The operator sends a token the kubelet
issues for the audience `folder-apply` and renews. For each call, the applier asks the API server:

1. whose token it is, for that audience (a `TokenReview`);
2. whether that identity may use the call's verb on this `FolderApplier` (a `SubjectAccessReview`).

It keeps an answer for 10 seconds, and a no is a `404`. So there is no key to create or rotate, the
grant is plain RBAC, and a token that leaks from one side opens nothing on the other.

The chart grants the operator both verbs on every `FolderApplier` (`folderApply.allowOperator`).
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
    verbs: ["describe", "apply"]   # no get: the operator cannot read the object
```

**The answerer is known by its certificate**, which cert-manager mints for the applier's Service. The
operator trusts only the CA the chart mounts, follows no redirect and uses no proxy. Keep TLS on: a
token protects neither the request nor the answer on the way, and a forged `written` entry would make
an edit look like the applier's.

**Both run in one cluster**, since a `TokenReview` can only check a token of its own. The cluster the
applier writes to can be another one (`spec.kubeConfig`).

## A normal apply

```mermaid
sequenceDiagram
    participant W as Operator
    participant A as folder-apply
    participant K as API server

    W->>W: push commit c0ffee1, then hold pushes and events
    W->>A: POST apply (files of c0ffee1)
    A-->>W: 200, the run started
    A->>A: record the run, build, store the inventory
    A->>K: read the stage's objects
    A->>K: dry run of each object of the stage
    A->>K: apply web, which would change, only at the version read
    K-->>W: watch event: web 48230
    A->>K: delete old-flags, only at its uid and version
    K-->>W: watch event: old-flags deleted
    A->>A: store the inventory and the end
    A-->>W: Succeeded, written web 48230, deleted old-flags
    W->>W: both events are the applier's: not mirrored
    W->>W: push again
```

## What the operator decides about an event

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Held: an apply runs
    Held --> Applier: the answer lists it
    Held --> Edit: the answer does not, or none came in 5 minutes
    [*] --> Applier: no apply runs, and the last answers list it
    [*] --> Edit: no apply runs, and none lists it
    Applier --> [*]: not mirrored
    Edit --> [*]: mirrored
```

The reasons are in [the plan](folder-apply-plan.md#telling-the-appliers-writes-from-edits). Audit does not
decide this, but it has to work: it names the author of an edit, and without its facts no apply is asked
for (`ApplierClaimReady=False`, reason `AuditRequired`).

## When something stops

| What stops, mid-apply | What happens |
| --- | --- |
| The connection | The applier carries on. The operator asks `runs/{id}` until the run has ended |
| The applier | On start it marks its run `Interrupted`, and its lists are gone. What it wrote is mirrored, and holds what the commit holds. The operator asks again after its backoff |
| The operator | The applier finishes the run. The new operator holds its pushes until `runs/{id}` says the run has ended, and starts from fresh snapshots |
| Both | The operator's snapshots can revert part of the commit in Git ([recovery](folder-apply-plan.md#recovery-after-a-crash)) |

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
