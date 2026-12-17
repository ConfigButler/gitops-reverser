# What GitOps Reverser does not do

Each entry is a decision, with its reason and what to do instead. Work that is planned is in
[`TODO.md`](TODO.md), and the limits of the current release are in the
[README](../README.md#limits-before-10).

## Notice that an undeclared applier changed while the operator was down

An applier is undeclared when the repository does not hold its `Kustomization` or `Application`. GitOps
Reverser then reads it from its cluster, and keeps what it read in memory.

If someone points such an applier at another folder while the operator is down, the operator has nothing
to compare with when it starts. The applier's next apply can delete objects the old folder applied. An
edit of such an object that still waits in an open commit window can be lost with it, because the window
is not committed before that apply.

Treating every first reading as a change would prevent this. It would also close every commit window on
the branch at the first apply of each undeclared applier, after every restart, for a change few people
make.

**Instead:** declare the applier in the repository, where its history is in Git. Or let it apply once
after you change it, before people edit the old folder's objects.

## Apply a folder back on a cluster that sends no audit events

A folder that is applied, and that GitOps Reverser writes, must not have the applier's writes
mirrored as edits. Each one carries a commit Git already holds, and one that lands over a newer edit would
put the older value back in Git. Only the audit fact of a write says who made it, so applying back needs
the source cluster's audit events, at `RequestResponse` level for the types the folder holds. AKS, EKS and
GKE do not let you point the API server's audit at a webhook.

[folder-apply](bi-directional-folder-apply.md), GitOps Reverser's own applier, lists what it wrote, so it
could do without. It does not: one rule holds for every applier, and an edit on a folder that is applied
back has an author.

Reading `managedFields` instead was tried. A write that only removes a field leaves no trace of its author
there, entries are stamped to the second, and an undo leaves an earlier apply's entry as the newest: each
case needed its own rule, and some were still wrong.

**Instead:** mirror such a cluster one way. Or run the API that is applied back on a cluster or control
plane whose API server you configure, such as kcp, k3s or kubeadm.

## Keep an apply's edits safe when an audit fact does not arrive

Applying back trusts the source cluster's audit: every write's fact arrives, in the order the API server
answered, within the attribution grace period. A write whose fact does not arrive is mirrored as an
unknown author's. When that write is the applier's revert of an edit made during the apply, Git gets the
reverted value, and no `Repair` puts the edit back.

Holding every write of an unknown author until its fact shows up, or treating it as the applier's, would
guard against a broken audit setup with rules that are themselves a source of lost or late edits.

folder-apply's writes are told by the list in its answer, so there a missing fact costs only an edit's
author. What costs the same is a write of which the API server's answer was lost: it is not in the list.

**Instead:** send the folder's types at `RequestResponse` level, and look into any commit by
`unknown (attribution unresolved)` on a branch that is applied back: on a working setup there are none.

## Move an object between folder-apply's folders by itself

An object belongs to one `FolderApplier`, and another one's apply fails when it meets it. A conflict does not
say whether the object moved or two folders hold it by mistake, so GitOps Reverser does not guess. A move in
one commit deletes the object and creates it again.

**Instead:** [remove its annotation](bi-directional-folder-apply.md#move-an-object-to-another-folder)
`configbutler.ai/folder-applier` with `kubectl`, and then move it.

## Make folder-apply a replacement for Flux

folder-apply applies a folder that GitOps Reverser writes, when asked. It has no sources, intervals, drift
correction, Helm, `dependsOn`, health checks, hooks or notifications. Its
limits are Flux's: it does not recover an apply after a crash, and it can write over an edit made during one to
an object the commit changes.
Encrypted files are opened with age keys only.

**Instead:** use Flux, with [a `FluxClaim`](bi-directional-flux.md) for the folders GitOps Reverser writes.

## Follow an apply across a restart, or across a change to its applier claim

The branch worker keeps in memory which user each applier writes as, and whether it may ask that applier.
After a restart that is empty until the applier claim reads its applier again, and a `GitTarget` that loses
its audit facts or its grant stops being asked. An apply that is still running at such a moment is not
followed: the worker does not hold the pushes for it, and its writes are mirrored as edits.

GitOps Reverser does not yet survive a restart in the middle of its work: nothing it holds in memory is
persisted. A durable branch history is where this gets fixed, for every case at once.

**Instead:** restart the operator, and change an applier claim's grant or audit route, while its applier
is not applying.

## Keep a log of every event

Git holds the state of the selected resources, not each step on the way there. A commit window groups a
burst of edits, and recovery after a restart records the cluster as it is then.

**Instead:** use the API server's audit log when you need every request.

## Choose who wins when Git and the cluster change one field together

The policy is fixed: the API wins, for the field that both sides changed. Git cannot be made to win, a conflict does
not wait for a person, and two values are never kept side by side. A push that reached the cluster before the edit was
made is no conflict.

Another policy would have to stop an edit that the API server already accepted, or leave Git and the cluster apart until
somebody decides. A fixed rule keeps edits fast, and it can be explained in one sentence.

The rule is for an edit that is [merged by field](spec/merge-edits-by-field.md). Where
[the whole object is written](spec/merge-edits-by-field.md#when-the-whole-object-is-still-written), the API wins for all
of it.

**Instead:** agree which side people edit for a given field, or
[hand the field to one side](bi-directional.md#the-split-ownership-alternative).

## Make an edit, its commit and its apply one transaction

An edit is live when the API server accepts it, its commit follows, and an apply brings Git's version to the cluster
after that. Between those moments the cluster and Git can differ, an apply can write an older value over an edit until
the `Repair`, and edits of two objects are not undone together.

Ruling that out would need a lock that the API server, everybody who pushes and the applier all take. Every edit would
wait for it, and would fail while the Git host is down. See
[what the design optimizes for](architecture.md#what-the-design-optimizes-for).

**Instead:** watch the object for what is live. To know when a change is in Git, save it with a
[`CommitRequest`](configuration.md#commitrequest) and read its outcome: `NoWindow` says that it saved nothing, for
example because the edit arrived [after it stopped waiting](configuration.md#sizing-the-request-window). `Committed` says
that a window was saved, and not which edits were in it: for one particular edit, look in the commit.

## Render or edit Helm charts

GitOps Reverser edits the `HelmRelease` or `Application` that installs a chart, never the chart's
templates. A live change to a rendered object has no single place in a template to go back to. See
[documents, not chart inflation](installing-apps-as-krm.md#the-boundary-documents-not-chart-inflation).

**Instead:** change the values in the `HelmRelease` or `Application`.

## Validate with an admission webhook

A refused object is accepted by the API server and reports the reason in its status. A webhook sees an
object once, when it is written, and can block writes when it fails. The reconciler checks again whenever
a policy changes. See [where validation lives](spec/where-validation-lives.md).

**Instead:** wait for the `Ready` condition after you apply an object.

## Share one cluster between two instances

One instance serves many namespaces, and grants on the providers separate the teams.

**Instead:** run one instance, and give each team its own namespace.

## Guess the `GitTarget` of a `CommitRequest` on a source cluster

A request made on a source cluster has to name the namespace of its `GitTarget`. Two `KubeProvider`s can
connect to the same cluster from two namespaces, so a request without one could mean two `GitTarget`s.

**Instead:** set `spec.gitTargetRef.namespace`.
