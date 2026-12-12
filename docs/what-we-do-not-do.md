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

A folder that Flux or Argo CD applies, and GitOps Reverser writes, must not have the applier's writes
mirrored as edits. Each one carries a commit Git already holds, and one that lands over a newer edit would
put the older value back in Git. Only the audit fact of a write says who made it, so applying back needs
the source cluster's audit events, at `RequestResponse` level for the types the folder holds. AKS, EKS and
GKE do not let you point the API server's audit at a webhook.

Reading `managedFields` instead was tried. A write that only removes a field leaves no trace of its author
there, entries are stamped to the second, and an undo leaves an earlier apply's entry as the newest: each
case needed its own rule, and some were still wrong.

**Instead:** mirror such a cluster one way. Or run the API that is applied back on a cluster or control
plane whose API server you configure, such as kcp, k3s or kubeadm.

## Keep a log of every event

Git holds the state of the selected resources, not each step on the way there. A commit window groups a
burst of edits, and recovery after a restart records the cluster as it is then.

**Instead:** use the API server's audit log when you need every request.

## Decide who wins when Git and the cluster change one field together

There is no conflict policy. The outcome depends on which change arrives first. See
[what is still exposed](bi-directional.md#what-is-still-exposed-and-what-it-costs).

**Instead:** agree which side people edit for a given field.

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
