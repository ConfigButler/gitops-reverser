# Direction: every change has an author

> Status: proposal, 2026-12-12. It sharpens direction B of
> [direction-and-configuration-surface.md](direction-and-configuration-surface.md) (configuration as
> data) and turns it into four decisions and a long-term shape. Nothing here binds until it is
> scheduled.

GitOps Reverser is the engine behind a platform that offers a Kubernetes API and keeps that API's
state in Git. Every write through the API becomes a commit that names who made it. Every commit
somebody pushes reaches the cluster through a GitOps applier that GitOps Reverser decides for. Four
decisions follow from that:

1. **The primary user builds such a platform.** They own the API server, often one kcp workspace per
   customer, and so they own its audit configuration. Installing GitOps Reverser into an existing
   managed cluster to mirror it stays supported, as a one-way mirror.
2. **GitOps Reverser holds the appliers.** A folder that is applied back is applied only when
   GitOps Reverser asks, and GitOps Reverser pushes nothing to the branch while that apply runs.
   Flux or Argo CD still does the work. Only GitOps Reverser can decide when, because only it sees
   the edits that are not in Git yet.
3. **Applying back requires audit.** A coordinated folder (one with an applier claim) is offered only
   on a source cluster that sends its audit events. Who wrote each version of an object is read from
   the audit fact for that version. `managedFields` stop being evidence.
4. **Every incoming commit is classified.** A commit that only changes content updates the dependency
   graph in place. A commit that changes structure has the graph rebuilt from the new tree before any
   live event is mapped to a file again.

Behind all four is one shape. A branch worker is a fold over one ordered history of events: cluster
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
- **How long a hold may last.** A stuck apply must not hold a branch's pushes forever. Five minutes
  is today's bound for an operation. The e2e suite and the kcp setup should show how long applies
  really take, and whether a shorter bound is enough.
- **Whether the hold needs to be scoped.** The [applier's own window](#refinement-the-apply-as-the-appliers-own-window)
  pays only where one branch carries many appliers whose applies wait for health. Whether platforms
  lay out one branch per customer or one branch for all decides whether it is built.

## Who it is for

| Use | Audit | Appliers | Where it runs |
| --- | --- | --- | --- |
| **A platform that offers an API.** Customers or teams edit settings through the Kubernetes API. Git holds the history, and pull requests carry the review. | Required | Held by GitOps Reverser: Git changes are applied back | Clusters and control planes whose API server the platform configures: kcp, k3s, kubeadm, Talos, RKE2 |
| **Seeing how a GitOps setup is built.** The onboarding scan and the dependency graph show which applier applies which folder, what each build reads, and where a live object would land. | Not needed | Not needed | Anywhere: it reads a repository |
| **Mirroring a cluster one way.** Changes made with `kubectl`, a GUI or a CI job end up in Git as commits. | Optional: names the author when present | No | Any cluster, managed ones included |

The first row is where the product is going, and it is the one that makes hard decisions. The second
is the way in: it shows a team its own setup before it changes anything. The third keeps working
where it works today, but it no longer sets the limits of the first.

This is a defensible line. People who want changes to flow both ways are the people who build the
API, so they control its audit configuration. AKS, EKS and GKE do not let you point the API server's
audit at a webhook. Their users get the mirror, and a clear reason why they don't get applying back.

## GitOps Reverser holds the appliers

### Why both directions

A platform that offers an API has two kinds of authors. Its customers write through the API. Its
operators write through Git: a reviewed pull request, a change across many workspaces, a rollout.
Both must reach the cluster, and both must end up in Git. Mirroring gives the first. The second
needs Git to be applied back onto the same objects the API writes. That is the hard part, and it is
what the product exists for.

### Nobody else can decide when to apply

An apply is safe only when nothing live is missing from the commit it applies. Between an edit and
its push, the edit is live and not in Git: it waits in a commit window or in the branch worker's
pending writes. Only the branch worker sees those. An applier on its own schedule (an interval, a
webhook, Argo CD's automated sync) applies without knowing about them, and writes Git's older value
over the edit.

So a folder that is applied back has its applier held, as
[bi-directional GitOps](../bi-directional.md) does today: a `FluxClaim` keeps its `Kustomization`
suspended, an `ArgoCDClaim` keeps automated sync off, and GitOps Reverser asks for each apply. Flux
and Argo CD still fetch, render, apply, prune and report health. They no longer decide when.

### Would audit make an unheld applier work?

It is tempting. With the author of every write known, a write by the applier is never mistaken for
an edit, whenever it comes. An applier on its own schedule would then only make things slower: an
edit it reverts would come back at its next apply of a commit that holds the edit.

It does not hold up:

- **The revert is visible.** The API accepts an edit, and an apply takes it away until the next
  one. With Argo CD's `selfHeal`, that happens within a second of every edit. For a platform whose
  product is the API, an accepted write that disappears for minutes is wrong, not slow.
- **Every push races an apply.** An unheld applier applies after every push, GitOps Reverser's own
  included. Under steady editing an edit is waiting whenever an apply runs, so the revert is the
  normal case, not a corner.
- **Nobody knows which commit an apply carries.** A commit pushed shortly after an apply started is
  not in it. Flux applies whatever artifact its source fetched last, not a pinned commit, so the
  commit an apply carried is known only afterwards, from the applier's status. When a write by the
  applier arrives, nobody can tell whether it reverted an edit or applied a Git-side change that
  was meant to win.

An unheld applier on a folder GitOps Reverser writes stays what it is today: it works, it is
exposed, and [bi-directional GitOps](../bi-directional.md) says so. Applying back is held, or it is
not offered.

### No push while an apply runs

Holding the applier allows one more simplification. When GitOps Reverser asks for an apply of
commit R, it pushes nothing to the branch until the apply has ended:

1. **Flush.** The branch worker pushes its pending writes. The tip is now R.
2. **Ask.** Every applier of the branch that has an apply due is asked for R, in one round.
3. **Hold.** Until each of them reports that its apply ended, the branch worker pushes nothing.
   Edits keep arriving, are joined to their authors, and wait. Commit windows may close and commit,
   but the commits stay in the checkout. A commit somebody else pushes is fetched and classified,
   and waits too.
4. **Release.** When the last applier has reported, the held commits are pushed, and the next round
   can start.

The applier reports the end itself. A `Kustomization` records the request it handled and the
revision it applied, and an Argo CD sync operation finishes with its revision. The applier claim's
`status.operation` already follows both.

What the hold buys:

- **The applier applies R.** Nothing GitOps Reverser writes reaches the branch during the apply, so
  Flux's source cannot fetch a newer commit of ours halfway through. Only a commit somebody else
  pushes can still move it, and that commit does not hold our edits either.
- **No held edit is in the applied commit.** That is true by construction, so recognizing a revert
  needs no revision: an edit to an object, followed in that object's watch by a write by the
  applier, was reverted. After the release, a `Repair` asks for the tip that holds the edit.
- **An apply has one end.** The branch worker no longer judges writes in a window that closes on a
  grace and a barrier.

What it costs:

- **Pushes wait for the apply.** An apply takes seconds, and so does a commit window. A
  `CommitRequest` made during an apply completes after it, because a save is finished when it is in
  Git.
- **A stuck apply would hold every push of the branch.** The hold also ends after a bound, the five
  minutes after which an operation is `Unresolved` today. Pushes then resume, and edits stay
  covered, because the `Repair` rule reads order, not time ([below](#the-rule-it-allows)).

### Refinement: the apply as the applier's own window

The hold above covers the whole branch. It only has to protect one thing: that no edit still in
flight reaches the commit the applier applies. That makes the apply a commit window of its own,
owned by the applier, and it can follow the rule every commit window already follows: **a window
waits for another only where they overlap.**

The applier's window holds everything the apply can touch:

- **Files:** every file the applier's build reads, as the dependency graph says. The flush already
  asks the graph this, and leaves open the windows of folders the applier does not apply.
- **Objects:** every object the applier applies, in R and in the commit it applied last, because a
  pruning apply deletes what that commit held. This is every object of the applier, not only the
  ones R changes. Whether Flux or Argo CD writes an object depends on whether it compared that
  object before or after an edit landed, so any edit among them can be reverted.

During the apply, a commit window that overlaps the applier's window waits for the apply to end. A
window that does not overlap commits and pushes as usual. Its push moves the tip, and Flux may then
apply R+1 instead of R, but the graph says R and R+1 render the same for that applier. Argo CD
syncs the pinned R anyway. When the graph cannot say, the applier's window overlaps everything, and
this is the whole-branch hold again, the same fallback the flush has today.

**When it matters.** Most applies take seconds, and then the whole-branch hold is enough. The end of
an apply is when the applier reports it, though, and that report can wait for the workload. A Flux
`Kustomization` with `wait: true` or `healthChecks` moves `lastAppliedRevision` only once its
health checks pass. An Argo CD sync ends only after its hooks have run, and waits for each sync
wave to become healthy before the next.

Take one branch that holds a folder per customer, each applied by its own `Kustomization` with
`wait: true`:

1. An operator merges a pull request that raises the version of customer A's database. GitOps
   Reverser asks A's `Kustomization` to apply it. The `StatefulSet` rolls one pod at a time, and the
   health checks pass after four minutes.
2. One minute in, customer B changes a setting in their own workspace through the API, and their
   portal sends a `CommitRequest` so that it can show the commit.
3. With the whole-branch hold, B's save waits three minutes for a rollout B has nothing to do with,
   and every other customer's saves wait with it. With the applier's window, B's folder is not read
   by A's build, so B's commit is pushed and the save finishes in seconds. Only an edit to A's own
   objects waits.

On a branch per customer, almost every window overlaps the applier's, and the refinement gains
nothing. It pays where one branch carries many appliers and the applies wait for health.

What it needs: an apply that sits in the branch worker's window set as one more window, so that
"overlap" means one thing for both. The graph's read set and the overlap rule exist already.

### Idea: a save that finishes when it is healthy

The example turns around as well. Customer B's portal may want to say more than "saved": that the
change runs, and that what it touches is healthy. Today a `CommitRequest` finishes when its commit
is in Git, and nothing waits for an applier. An option on the request could ask for more:

```yaml
kind: CommitRequest
spec:
  message: "Raise the connection limit"
  finishWhen: Healthy   # Pushed (default) | Healthy
```

With `Healthy`, the request does not finish when its commit is pushed. It finishes when every
applier that applies one of its objects has ended an apply of a commit that holds the save, and
reported it healthy. The applier judges health, as it does for any apply: a `Kustomization`'s
`wait: true` or `healthChecks`, an Argo CD sync's health and hooks. GitOps Reverser only asks for
the apply and reads the report, so it still never works out what the cluster should be.

The applier windows make the order follow without anything new. An apply already in flight for
that applier ends first: one apply at a time per applier. The apply of the save's commit comes
after it. In the example, B's request would then finish once B's own `Kustomization` has applied
the change and its health checks pass, whatever A's rollout does.

The save never keeps an edit out of Git. The edit runs on the cluster, and Git follows the
cluster, so the commit is pushed whatever the health. `Healthy` changes only when the request
finishes and what it reports: `Ready=True` once healthy, or `Failed` with the applier's reason, the
commit staying where it is. Fixing it is a new edit or a new commit, as always.

Open points:

- **What it asks of the applier.** Applying a commit that only holds edits the cluster already runs
  writes nothing, so the apply is cheap. It is an apply the branch would not have asked for
  otherwise, though, and it needs its own reason beside `CatchUp`. It has a wanted side effect:
  the applier's `lastAppliedRevision` then names the save's commit.
- **A folder without an applier claim.** Nothing applies it, so nothing can report health. The
  request is refused at once with a reason, rather than silently finishing at `Pushed`.
- **How long it may wait.** A rollout can take longer than a portal wants to wait. The request
  needs a bound, after which it ends `Failed`, with a reason that says the health was not reported
  in time, while the apply is still followed.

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

One case needs more than that rule: an edit that an apply writes over. With
[no push while an apply runs](#no-push-while-an-apply-runs), it has one shape. A person edits an
object while an apply runs, and the applier then writes the same object. The edit was not in the
commit the apply carried, so the cluster no longer has it. GitOps Reverser does not look at what the
apply wrote. It sees only the order: an edit, then a write by the applier. That order is enough to
ask the applier to apply the tip again (a `Repair`) once the held edit is pushed. The applier does
the fixing. A held applier applies only when it is asked, so without that request the edit would
stay reverted on the cluster until the next apply.

The order counts, not the moment it is seen. An apply can report its end before the watch has
delivered its writes, and a stuck apply can still land after its hold ended. So an edit stays open
until an apply of a commit that holds it has ended, and a write by the applier after an open edit
asks for a `Repair`, whenever that write arrives. A late write costs at most one apply too many,
never an edit.

What goes: the judging in `internal/git/apply_window.go`, `internal/watch/field_writes.go`,
`Event.LastFieldManagers` and `LastFieldManagedAt`, and the 10-second grace and the barrier that
wait for the watch before a window closes. What stays: the `Repair` request, the flush before every
apply request, and the applier claim. What is new: the hold.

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
3. **Hold pushes while an apply runs.** Flush, ask one round, and push nothing until every applier
   in it has reported or the bound has passed. This does not need audit, so it can also ship first.
4. **Decide by author.** Switch to the rule above, and delete the `managedFields` inference and the
   window's judging and barriers.
5. **Classify commits.** Content-only or structural, with the graph rebuilt before mapping.
6. **Keep the history.** Make the branch worker's inputs a recorded history, and its decisions
   functions of it. Replay tests come first.
7. **Make the branch worker's queue durable.** Restart by replay, and a branch that moves to another
   pod without losing its place.
