# Direction: every change has an author

> Status: proposal, 2026-12-12. It sharpens direction B of
> [direction-and-configuration-surface.md](direction-and-configuration-surface.md) (configuration as
> data) and turns it into three decisions and a long-term shape. Nothing here binds until it is
> scheduled.

GitOps Reverser is the engine behind a platform that offers a Kubernetes API and keeps that API's
state in Git. Every write through the API becomes a commit that names who made it. Every commit
somebody pushes reaches the cluster through a GitOps applier that GitOps Reverser decides for. Three
decisions follow from that:

1. **The primary user builds such a platform.** They own the API server, often one kcp workspace per
   customer, and so they own its audit configuration. Installing GitOps Reverser into an existing
   managed cluster to mirror it stays supported, as a one-way mirror.
2. **Applying back requires audit.** A coordinated folder (one with an applier claim) is offered only
   on a source cluster that sends its audit events. Who wrote each version of an object is read from
   the audit fact for that version. `managedFields` stop being evidence.
3. **Every incoming commit is classified.** A commit that only changes content updates the dependency
   graph in place. A commit that changes structure has the graph rebuilt from the new tree before any
   live event is mapped to a file again.

Behind all three is one shape. A branch worker is a fold over one ordered history of events: cluster
writes with their authors, Git moves, and apply results. Every decision it makes is a function of
that history.

## Ground assumptions

These are taken as given. Each was tested at length, or is a choice the design builds on:

- **A watch delivers its writes in order.** Within one watch, the events of a collection arrive in the
  order the API server stored them. Every rule below reads that order and nothing else for "before"
  and "after".
- **An event completes in one of two ways.** Its audit fact is joined to it, and it continues with
  its author. Or the grace runs out, and it continues with an unknown author and is still written.
  There is no third way, and no part of the product treats an unknown author differently from any
  other author that is not the applier.
- **GitOps Reverser never fixes the cluster.** Putting the cluster in line with Git is the job of
  Flux or Argo CD. GitOps Reverser never works out what an object should be, and never compares an
  object with Git to find out. It decides only when an applier applies.
- **Everything is designed around the branch worker.** One branch worker owns one branch and handles
  that branch's events one at a time, in one pod. Several pods can run GitOps Reverser, but a branch
  is always in exactly one of them: its events cannot be handled in parallel. Once a branch worker's
  queue is durable, a restart loses nothing. That is not the case yet, and some details will be
  hard, but nothing else has to be durable for it.

## What is not settled

- **Where "structural" ends.** The list in [classifying a commit](#classifying-a-commit) is a first
  cut. The dependency graph is what can answer it: it knows which files a build reads. It has to be
  checked against the corpus in `test/fixtures/gitops-layouts/`.
- **How much of the apply window goes.** The claim below is that its judging and its barriers go.
  That holds only once the e2e suite passes with the audit-based check alone.

## Who it is for

| Use | Audit | Appliers | Where it runs |
| --- | --- | --- | --- |
| **A platform that offers an API.** Customers or teams edit settings through the Kubernetes API. Git holds the history, and pull requests carry the review. | Required | Yes: Git changes are applied back | Clusters and control planes whose API server the platform configures: kcp, k3s, kubeadm, Talos, RKE2 |
| **Seeing how a GitOps setup is built.** The onboarding scan and the dependency graph show which applier applies which folder, what each build reads, and where a live object would land. | Not needed | Not needed | Anywhere: it reads a repository |
| **Mirroring a cluster one way.** Changes made with `kubectl`, a GUI or a CI job end up in Git as commits. | Optional: names the author when present | No | Any cluster, managed ones included |

The first row is where the product is going, and it is the one that makes hard decisions. The second
is the way in: it shows a team its own setup before it changes anything. The third keeps working
where it works today, but it no longer sets the limits of the first.

This is a defensible line. People who want changes to flow both ways are the people who build the
API, so they control its audit configuration. AKS, EKS and GKE do not let you point the API server's
audit at a webhook. Their users get the mirror, and a clear reason why they don't get applying back.

## Every change has an author

### Why audit should decide as well as name

Today the author of a commit comes from audit, and the decision whether a write is an edit comes from
`managedFields`. These are two kinds of evidence for one question: who wrote this version.

`managedFields` were not made to answer it, and the code shows that. To tell an applier's write from
a person's, the apply window has to handle all of these:

- A write that only removes fields moves no entry, not even its author's.
- Entry times have a resolution of one second, so two writes in one second look like one.
- The API server's clock and the operator's clock differ.
- An undo leaves an earlier apply's entry as the newest.
- A first event, or one the watch delivers again, has no version before it to compare with.

Handling those cases takes about 2,700 lines: the apply window, its tests, the write trace, and the
[applier-echoes design](../design/applier-echoes.md) that explains them. It still has a documented
case it gets wrong.

An audit fact names the writer of one `(uid, resourceVersion)`, after the write was stored. It is the
record the question needs. GitOps Reverser already reads it, and already joins it to the watch event.

### The rule it allows

The applier's identity is known from the applier itself:

- **Flux:** the `kustomize-controller` ServiceAccount, or the ServiceAccount in the `Kustomization`'s
  `spec.serviceAccountName`. Audit names the impersonated user, and so does the fact.
- **Argo CD:** the application controller's ServiceAccount, or the one it impersonates for the
  `Application`'s destination.

With the writer known exactly, the judgement becomes one rule: **a write by the applier is never an
edit.** It is never mirrored, whatever it holds. Its content is from a commit, so Git has it already.

One case needs more than that rule. A person edits an object, and an apply that was asked for an
older commit then writes the same object. The edit is in Git, or on its way there, but the cluster
no longer has it. GitOps Reverser does not look at what the apply wrote. It sees only the order: an
edit, then a write by the applier, from an apply of a commit that did not hold the edit yet. That
order is enough to ask the applier to apply the tip again (a `Repair`). The applier does the fixing.
A held applier applies only when it is asked, so without that request the edit would stay reverted
on the cluster until the next apply.

What goes: the judging in `internal/git/apply_window.go`, `internal/watch/field_writes.go`,
`Event.LastFieldManagers` and `LastFieldManagedAt`, and the barrier that waits for the watch before a
window closes. What stays: the `Repair` request, the flush before every apply request, and the
applier claim.

### How much slower

Not much. The [attribution setup](../attribution-setup-guide.md) asks for audit batches of at most one
second, and each live event already waits for its fact, up to the 3-second grace. A coordinated
folder pays that second on every change. A commit window lasts seconds anyway, so the wait does not
show in the commits.

The cost is in the tail. An event whose fact is late waits the full grace, and its stream waits with
it. That is today's behavior with attribution on, and the attribution metrics already measure it.

### An event without its fact

An event whose fact does not arrive within the grace continues with an unknown author, as every
event does today (see [ground assumptions](#ground-assumptions)). An unknown author is not the
applier, so the write is mirrored. If it was the applier's, Git gets a commit of what it applied,
under an unknown author, where the attribution metrics show it.

Snapshots and relists carry state without a write behind it, so no fact names an author. They stay
what they are today: reconciled, and authored as the configured committer.

## Classifying a commit

A commit somebody else pushes can change anything. It can move a kustomization, rename a folder, add
a `Kustomization`, change a generator's inputs, or replace `.sops.yaml`. Most commits change a value.
Some change the structure, and the mapping from a live object to its file belongs to one tree.

Today this is implicit. `graphAt` falls back to the checkout's graph when it cannot build the graph of
the commit an applier applied. An incoming change is judged with the checkout's graph, and only a
change that reaches a gap in that graph closes every window. The proposal makes the classification
explicit:

- **Content-only:** every changed file is a document the current graph already places, and no file
  is added, removed or renamed in a folder a build reads. The graph is updated in place.
- **Structural:** anything else, in particular a change to a file a build reads to find others
  (`kustomization.yaml`, a `Kustomization` or `Application`, generator inputs, `.sops.yaml`, ignore
  patterns). The graph of the new tip is built before any live event of the branch is mapped again.
  Events wait in order meanwhile. Pending writes are planned again on the new tree, never carried
  over as diffs. A `GitTarget` whose objects map to other files gets a fresh snapshot.

Each structural commit is recorded as an Event on the `GitBranch`, with its reason, and counted by
class. Structural commits should be rare. When one happens, it must be handled exactly.

## The shape behind it: one history per branch

```mermaid
flowchart LR
    W["Cluster write<br/>object, resourceVersion, author"] --> H
    G["Git move<br/>from, to, class"] --> H
    A["Apply result<br/>asked, landed, failed"] --> H
    S["Save request,<br/>timer"] --> H
    H["Branch history<br/>one order"] --> F["Fold:<br/>state = f(state, event)"]
    F --> D["Decisions:<br/>commit, push, apply request, status"]
```

A branch worker already is most of this. It has one queue per branch, it handles every event of the
branch in one order, and audit facts already travel as streams with a retention window. What is
missing is that the inputs are not kept as a history, and the decisions also read clocks and caches
that are not in it.

Making the history explicit buys four things:

- **Tests are histories.** A recorded e2e run or a mutation-lab scenario becomes a unit test that
  replays it, instead of an e2e spec that reconstructs the timing.
- **Every commit explains itself.** The events that led to it are a list, which commit trailers and
  the `CommitWindow` record can point at.
- **A restart replays.** Once the branch worker's queue is durable, recovery reads it back instead
  of reconciling from a snapshot and losing the authors of what changed while the operator was down.
  The pod that takes a branch over after a restart, or from another pod, starts where the queue
  stands.
- **The picture is the same data.** The dependency graph says how a setup is built. The history says
  what happened to it. Both can be shown, which is the graphical overview.

It costs things too:

- The history needs retention and compaction.
- Timers must become events, or a replay decides differently.
- Object bodies are large, so the history keeps references and hashes, and the bodies only until
  they are committed.

There are no users to migrate, so the cost of changing the format is low now and grows later.

## Steps

Each step is a pull request that can ship on its own:

1. **Shadow.** Read the audit author beside the `managedFields` verdict, and count where they
   disagree. Run it through the e2e suite and the bi-directional corner. The kcp e2e cluster needs its
   audit events sent for this.
2. **Require audit for applying back.** An applier claim on a source cluster without audit reports
   why, and asks for no apply. The `README`, the platform-team page and
   [what we do not do](../what-we-do-not-do.md) say so.
3. **Decide by author.** Switch to the rule above, and delete the `managedFields` inference and the
   window's judging and barriers.
4. **Classify commits.** Content-only or structural, with the graph rebuilt before mapping.
5. **Keep the history.** Make the branch worker's inputs a recorded history, and its decisions
   functions of it. Replay tests come first.
6. **Make the branch worker's queue durable.** Restart by replay, and a branch that moves to another
   pod without losing its place.
