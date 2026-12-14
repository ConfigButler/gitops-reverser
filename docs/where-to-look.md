# Where to look: which object answers which question

Several objects meet at every write, and each one answers a different question about it. When
something does not reach Git, or does not reach the cluster, start from the question and read the
object that answers it. Each object reports only what it can prove itself, so a green condition on
one object says nothing about the questions another one answers.

| Question | Read | Proved by |
| --- | --- | --- |
| Can this repository be reached with this credential? | the `GitProvider`'s `Ready` and `status.lastVerifiedAt` | the `GitProvider` controller's connectivity check |
| May this `GitBranch` write its branch? | the `GitBranch`'s `Ready` (`BranchConflict`, `PushSessionFailed`, `NamespaceNotAuthorized`) | the `GitBranch` controller, opening a push session with the `GitProvider`'s credential |
| Where is the branch on the remote, and when was that proved? | the `GitBranch`'s `status.remote`, written at most once a minute | the branch worker, from each push and fetch |
| What is this repository used for? | `kubectl get gitbranch`, and each one's `status.gitTargetCount` | the `GitBranch`es that name the `GitProvider` |
| Does the source cluster send its audit events? | the `KubeProvider`'s `AuditFactsReceived` | the audit ingress, once a fact arrives on the provider's route |
| Do my rules select what I meant? | the `WatchRule`'s or `ClusterWatchRule`'s `ResourcesResolved` | rule resolution against the source cluster's discovery |
| Is this folder accepted, watched and in line with the cluster? | the `GitTarget`'s `GitPathAccepted` and `StreamsRunning`, `Ready` (reason `SnapshotsPending` until every watched collection's first snapshot is in Git, `SnapshotFailed` while one's last snapshot failed), and `status.placement` | the watch plane and the branch worker, per `GitTarget` |
| Are this folder's writes reaching Git? | the `GitTarget`'s `Ready`: during an outage it is `False` with `Reconciling=True`, saying since when and what failed | the branch worker, for every `GitTarget` on the branch |
| Did my save land? | the `CommitRequest`'s `Ready` and `Pushed`, and `status.lastCommit` | the branch worker, once the push is accepted |
| Can the applier be asked at all? | the applier claim's `Configured`, and the `GitTarget`'s `ApplierClaimReady` | the applier claim controller, reading the `Kustomization` or `Application` in its cluster |
| Does the applier need to apply, and has it? | the applier claim's `status.operation`, and its `ApplyRequested` Events | the branch worker, which decides every apply |

## A branch fact is not a folder fact

`GitBranch.status.remote` says where the branch is. A fresh `lastVerifiedAt` there means the branch
tip was proved recently. It does not mean that a folder on that branch was scanned, that its
documents were published, or that its watches are running: those are the `GitTarget`'s conditions.

## Delivery is not publication

The branch worker tells its `GitBranch` every time it proves where the branch is, on each push and
fetch. Writing that to the status is an etcd write that every watcher of the type pays for, so the
`GitBranch` publishes `status.remote` at most once a minute. A push that landed a few seconds ago can
be missing from it; the push itself is in the `CommitRequest` that saved it, or in the branch's
history.

## Read next

- [Status and conditions guide](spec/status-conditions-guide.md): what every condition and reason
  means.
- [Interpreting metrics](interpreting-metrics.md): the same questions, answered over time.
- [Architecture](architecture.md): why the pieces are split this way.
