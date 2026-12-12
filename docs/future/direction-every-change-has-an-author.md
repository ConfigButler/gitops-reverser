# Direction: every change has an author

> Status: steps 1–4 built in #554, as an exploration on `main`; steps 5–7 are proposals. It sharpens
> direction B of [direction-and-configuration-surface.md](direction-and-configuration-surface.md)
> (configuration as data) and turns it into four decisions and a long-term shape.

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
   on a source cluster that sends its audit events at `RequestResponse` level for the types it
   applies back. Who wrote each version of an object is read from the audit fact for that version.
   `managedFields` stop being evidence.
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
- **How long a hold may last.** A stuck apply must not hold a branch's pushes forever. Five minutes
  is today's bound for an operation. The e2e suite and the kcp setup should show how long applies
  really take, and whether a shorter bound is enough.
- **Whether the hold needs to be scoped.** The [applier's own window](#not-built-the-apply-as-the-appliers-own-window)
  pays only where one branch carries many appliers whose applies wait for health. Whether platforms
  lay out one branch per customer or one branch for all decides whether it is built.

## Found while building steps 1–4

What steps 5–7 need to know, and what is still open from the build in #554:

- **A no-op write's fact can take over a person's version.** The fact index keeps the last fact of a
  `(uid, resourceVersion)`. A server-side apply that sends an unchanged object (Argo CD with
  `ServerSideApply=true`) is answered with the version a person just wrote, its fact names the
  applier, and the person's edit is kept out of Git. Flux skips unchanged objects after its dry run,
  and a client-side apply sends nothing for one. Until the index keeps the first fact of a version, or
  drops a fact whose request made no write, an Argo CD `Application` with `ServerSideApply=true` is not
  applied back ([`TODO.md`](../TODO.md)). The index keeping the last fact is a recorded decision of the
  [commit account](../design/commit-account.md), so changing it is a decision of its own.
- **Who the applier writes as is read, not configured.** Flux's `spec.serviceAccountName`, the user
  of its `spec.kubeConfig` (read from the Secret: a client certificate's common name or a
  ServiceAccount token's subject), or kustomize-controller's own ServiceAccount in any namespace; Argo
  CD's application controller for an in-cluster destination. The controller's own ServiceAccount
  matches its name in any namespace, since its namespace is not read. Not readable: an exec-plugin kubeconfig,
  kustomize-controller's `--default-service-account`, Argo CD's remote destinations and its sync
  impersonation. Those folders are not applied back (`ApplierIdentityUnknown`). No field was added.
- **One user, many Kustomizations.** Every `Kustomization` without its own ServiceAccount writes as
  kustomize-controller, so a write over an open edit asks each applier of that cluster for a `Repair`.
  Correct, and some applies too many; a ServiceAccount per `Kustomization` avoids it.
- **Open edits live in memory.** An edit pushed before a restart, that no apply holding it has ended
  for yet, is not open after the restart: a late write of the applier's over it asks for nothing. The
  startup converge waits for the initial snapshots, so edits made while the operator was down are
  safe; this case is the narrow one in between, and step 7 closes it.
- **Which edits an apply holds is the worker's own knowledge at the send**: every open edit not
  waiting in a commit window, the render-fidelity hold or an unpushed write. Step 6 can replace it with
  commit ancestry over the recorded history. Step 5 must keep the hold's promise that nothing of the
  worker's reaches the branch during an apply when it rebuilds the graph for a structural commit.
- **Step 1 became an e2e check.** The shadow check was not built. The kcp corner gives Flux an
  identity of its own, and checks that no commit touching the objects it races on is authored by Flux.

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

### Not built: the apply as the applier's own window

The hold covers the whole branch, but it only has to keep edits still in flight out of the commit
the applier applies. So the apply could be a commit window of its own, owned by the applier: every
file its build reads, and every object it applies in R and in the commit it applied last. Other
windows would then wait only where they overlap it, the rule commit windows already follow.

That pays only where one branch carries many appliers whose applies wait for health: a Flux
`Kustomization` with `wait: true` or `healthChecks`, or an Argo CD sync with hooks and waves. There,
one customer's rollout would hold every other customer's saves for minutes. On a branch per customer
it gains nothing. It is not built unless that layout shows up.

A `CommitRequest` that finishes only once its change is healthy came out of the same example. It is
kept apart, as [an idea](idea-commitrequest-finish-when-healthy.md), because of the API it would add.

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

The apply window's judging, the record of fields a withheld apply reverted, and the barrier that
waits for the watch take over 3,000 lines of code and tests, and most of the
[applier-echoes design](../design/applier-echoes.md) explains them. They still have documented
cases they get wrong.

An audit fact names the writer of one `(uid, resourceVersion)`, after the write was stored. It is the
record the question needs. GitOps Reverser already reads it, and already joins it to the watch event.

Take a person removing an annotation from an object the applier wrote a moment before. In
`managedFields`, the removal moves nothing: the person's entry, if it owned only that annotation,
is dropped, and the newest entry left is the applier's. The removal looks like the apply, and is
not mirrored. Telling it apart from `managedFields` takes the version before it, each manager's
time, and a rule for when that version is unknown. In audit, the removal is a `PATCH` by that
person, and its fact names the version it made. Every case in the list above goes the same way:
none needs a version before, a time, or a clock.

The `resourceVersion` is the key of that join. The join needs the version in the fact, which the API
server writes only into the response body, so audit at `RequestResponse` level for the types applied
back. The event may keep its version, as provenance. But once an event carries its author, no
decision reads its version again:
"before" and "after" are the watch order, and whether an apply holds an edit is a question of
commit ancestry.

### The rule it allows

The applier's identity is known from the applier itself:

- **Flux:** the `kustomize-controller` ServiceAccount, or the ServiceAccount in the `Kustomization`'s
  `spec.serviceAccountName`. Audit names the impersonated user, and so does the fact.
- **Argo CD:** the application controller's ServiceAccount, or the one it impersonates for the
  `Application`'s destination.

With the writer known exactly, the judgement becomes one rule: **a write by the applier is never an
edit.** It is never mirrored, whatever it holds. Its content is from a commit, so Git has it already.

Known exactly means the fact was joined on the object's own identity: its `(uid, resourceVersion)`
for an update, its uid for a create or a delete, whose facts carry no version of their own. A fact
found any other way (by name, or by a collection's scope) names an author for the commit, but never
makes a write the applier's: the event is mirrored, as for an unknown author.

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

What it gives up: a second edit to the same object before the `Repair` lands. A person edits field
`a` during an apply, the applier writes the object and reverts `a`, and then someone edits field
`b`. That event carries the whole object, with the old `a`, and it is mirrored as it came. Git gets
the old `a`, and the `Repair` applies it. The first edit is lost on both sides, and Git still
matches the cluster. Today a record of the fields a withheld apply reverted sets `a` back. That
record compares an object with what the applier wrote, which GitOps Reverser no longer does (see
[ground assumptions](#ground-assumptions)), so it goes. Audit cannot recover the edit either,
short of reading request bodies to work out what the object should be. The case needs two edits
to one object inside one apply, and it is accepted.

What goes:

- the judging in `internal/git/apply_window.go`, and `Event.LastFieldManagers` and
  `LastFieldManagedAt`;
- the record of reverted fields in `internal/git/withheld_fields.go`;
- the 10-second grace, and the barrier that waits for the watch before a window closes
  (`internal/git/apply_barrier.go` and `internal/watch/apply_barrier.go`).

What stays: the `Repair` request, the flush before every apply request, and the applier claim. What
is new: the hold.

Nothing should be added on the `managedFields` side meanwhile. A fix for the removal case that keeps
the version before each object, its managers and their times, would only be deleted again in step 4.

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

Each structural commit is recorded as an Event on the `GitBranch`, with its reason. Structural
commits should be rare. When one happens, it must be handled exactly.

## The shape behind it: one history per branch

```mermaid
flowchart LR
    W["Cluster write<br/>object, author,<br/>resourceVersion"] --> H
    G["Git move<br/>from, to"] --> H
    A["Apply result<br/>asked, landed, failed"] --> H
    S["Save request,<br/>timer"] --> H
    H["Branch history<br/>one order"] --> F["Fold:<br/>state = f(state, event)"]
    F --> D["Decisions:<br/>commit, push, apply request, status"]
```

A cluster write is the object, its author, its place in the order and its `resourceVersion`. The
history is event-sourced, so the version is part of the record and costs little to keep. It is
provenance: it says which stored version a commit came from, and it lets a replay or a debugging
session match the history to the API server. No decision reads it. Order comes from the watch, and
whether an apply holds an edit is a question of commit ancestry. A Git move is the two commits; its
class is worked out again from them, not stored.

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

1. **Shadow, in the e2e suite only.** Built as an e2e check that no write of the applier's reaches
   Git; the kcp e2e cluster sends its audit events at `RequestResponse` level. (#554)
2. **Require audit for applying back.** An applier claim on a source cluster without audit reports
   why, and asks for no apply. The `README`, the platform-team page and
   [what we do not do](../what-we-do-not-do.md) say so. (#554)
3. **Hold pushes while an apply runs.** Flush, ask one round, and push nothing until every applier
   in it has reported or the bound has passed. This does not need audit, so it can also ship first.
   Until step 4, though, telling the applier's write from an edit still uses the `managedFields`
   judging: the hold alone removes no code. (#554)
4. **Decide by author.** Switch to the rule above, and delete the `managedFields` inference, the
   window's judging and barriers, and the record of reverted fields. (#554)
5. **Classify commits.** Content-only or structural, with the graph rebuilt before mapping.
6. **Keep the history.** Make the branch worker's inputs a recorded history, and its decisions
   functions of it. Replay tests come first.
7. **Make the branch worker's queue durable.** Restart by replay, and a branch that moves to another
   pod without losing its place.
