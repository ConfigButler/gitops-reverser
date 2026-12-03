# Commit windows: who they serve, and what each situation should give

Status: **living catalog.** The use cases below lead every design for commit windows: a design page
names the use cases it serves by number, and a rule that serves none of them needs a use case first.
The assumptions and the design statements are decided (2026-11-30; statement 3 narrowed
2026-12-01). What is built and what comes next is at the end, in
[where this stands](#where-this-stands).

A commit window decides how a stream of API writes becomes commits, and whose names they carry.
This page starts from the people on the other end: what they do, and what they expect to find in
Git afterwards. How windows work is in
[concurrent-author-windows.md](../design/concurrent-author-windows.md), who shares a window is in
[commit-window-grouping.md](../design/commit-window-grouping.md), and how a shared commit credits
people is in [shared-change-windows.md](../design/shared-change-windows.md).

## What a commit window is for

A commit window turns a stream of API writes into commits a person can read and act on. Four
reasons stand behind it, in order of how much the rest of the product leans on them:

1. **One commit is one change a person meant.** A `git revert` of that commit undoes that change's
   files and nothing else's. Separate files prove that two changes do not overwrite each other;
   they do not prove the changes independent: a Deployment can depend on someone else's
   `ConfigMap` in another file, and reverting one can still break the other. One commit per API
   write would make a `kubectl apply` of five objects five commits, and a revert would undo a fifth
   of the change. One commit per minute would merge unrelated changes, and a revert would undo too
   much.
2. **A commit credits the people who made it, and only them.** Git records one author per commit,
   and attribution is the reason the product exists. So a window holds one person's writes, unless
   people chose to work on one change together, in a target that allows it. Then the first writer
   is the author and the others are `Co-authored-by` lines. Someone who did not take part in a
   change never lands in its commit.
3. **A commit can say why.** A save (`CommitRequest`) attaches a message to a window, so the commit
   carries the person's reason instead of a generated list of objects.
4. **History stays readable.** A GUI toggle flipped five times is one commit with the final value,
   or no commit when the final value is what Git already holds.

Everything below is a consequence of those four. The one that costs the most is the second: it is
why two people editing at once need two windows, and why the hard part of concurrency is proving
that two windows cannot write over each other.

## Personas

The [platform team](../for-platform-teams.md) and [application team](../for-application-teams.md)
pages name the two kinds of team that install GitOps Reverser. The people who produce and consume
commits are more varied than that:

| Persona | How they change things | What they need from a commit window |
| --- | --- | --- |
| Platform engineer | Runs the operator, owns the GitOps repo and the applier | An audit trail they can trust; drift captured; the applier never fighting live edits |
| Application developer | `kubectl`, sometimes during an incident | Their fix becomes one commit under their name, not reverted at the next apply |
| Settings editor | A browser app the application team built, through the Kubernetes API with their own token | Their save is one commit with their reason, even while colleagues edit at the same time |
| Application team (API offerer) | Builds that browser app, and the CRDs behind it | No lock or server of their own to keep users from splitting each other's commits |
| Automation | A CI job, a portal, an AI agent, under a service account | A batch of writes is one commit; the message says which run or request it came from |
| Git-side author | Pushes YAML to the branch directly | Their push applies promptly, and a live edit on the same branch does not undo it |
| Reader | Reviews, audits, bisects, reverts | Each commit is one change, by the people who made it, revertable on its own |

The demo in [k8s-trail](https://github.com/ConfigButler/k8s-trail), where a room of people changed
one cluster from their phones, is the settings editor at its most concurrent: dozens of authors, the
same few kinds, often the same file.

## The use cases

Each row is a situation one of the personas above is in, and what they should find in Git
afterwards. "Expected" is what that persona would call right. "Behavior" is what the 0.60.0
candidate does: `main` with shared windows (#514), one window per person (#515) and
[related work only, with `concurrency`](../design/join-related-work.md) (#517). Rows #517 changed
say what #515 did instead. A gap links to [the gaps](#the-gaps).

The numbers are stable. Design pages cite them, and a new situation gets the next free number in
its section.

### One person

| # | Situation | Expected | Behavior |
| --- | --- | --- | --- |
| U1 | A developer runs `kubectl apply` on a folder of five objects | One commit | One commit, 5s after the last write (`idleTimeout`) |
| U2 | A settings editor flips a toggle five times, ending on a new value | One commit, with the final value. None when the final value is what Git holds | The same |
| U3 | A person edits, then saves with a message (the README example) | One commit, their message | The same |
| U4 | A person saves first (`attach: Next`), then edits | One commit, their message, with nothing from before the save | The same: `Next` closes their open window first |
| U5 | A person puts the reason on the write (`configbutler.ai/commit-message` or `kubernetes.io/change-cause`) | The commit says why, with no separate save | The same ([change carriers](../design/change-carriers.md)) |
| U6 | An editor names each save with a change key, and files it right after its writes | One commit per save, with its message and a `Change` trailer | The same |
| U7 | A person has two tabs open, and both save a different change at nearly the same moment | A commit per tab | Cut where the two changes' writes interleave; the save that lost its window lists it ([S9](../design/commit-window-grouping.md#sequences)) |
| U8 | Automation runs several jobs at once under one service account | One commit per run | Out of scope: runs share their author's one window and cut each other. An identity per run avoids it |
| U9 | A slow apply of 500 objects | One commit | Splits at `maxDuration` (default `1m`) or at the buffer limit |
| U10 | One save covers objects in two `GitTarget`s of one branch | Two commits, one per target ([statement 3](#3-one-queue-per-branch-a-commit-stays-within-one-gittarget)) | The same |
| U11 | The operator is redeployed while a save collects | The save lands whole | A clean shutdown closes the window (`shutdown`) and pushes it with the save's message, when it finishes within its 10s grace period |
| U12 | The operator crashes while a save collects | The save still lands | Out of scope for now: the window and the save's message are lost ([G5](#g5-a-crash-loses-the-open-window)) |

### Several people, separate work

The same under `otherAuthors: Separate` and `Join`, except where a row says otherwise.

| # | Situation | Expected | Behavior |
| --- | --- | --- | --- |
| U13 | Two people edit different objects, each object in its own file | One commit each | One commit each, side by side |
| U14 | Three people as above, saving in the reverse order they started | One commit each | One commit each, in close order |
| U15 | Two people edit different objects in one file (a multi-document file, or a `placement.default` such as `all.yaml`) | One commit each | Serial: the second write closes the first window (`unproven_footprint`). Never one commit, under either setting ([G1](#g1-different-objects-in-one-file)). #515 joined them under `Join` |
| U16 | Two people edit different objects under a kustomization | One commit each | Serial, as U15 ([G2](#g2-kustomize-layouts)). #515 joined them under `Join` |
| U17 | Two people edit in two `GitTarget`s of one branch | One commit each | One commit each, side by side ([G3](#g3-windows-of-different-gittargets-side-by-side)), unless one folder reads the other's files (an overlay and its base) |
| U18 | Two people edit one object without meaning to work together (`Separate`) | The later write wins in Git, as in the cluster, and the first person learns their commit was cut short | The second write closes the first window (`path_conflict`), and the first save says so ([G4](#g4-one-object-different-fields)) |
| U19 | In a `Join` target, someone makes an unrelated edit and saves it while another person's named change is open | Their edit and their save stay out of that change | A commit each. #515 put both edits in one commit under the stranger's message, and refused the change's own save |
| U20 | In a `Join` target, two named changes are in progress at once, in different files | One commit per change | One commit per change, side by side. #515 cut both on every alternating write |
| U21 | A controller writes an object with no audit fact while a person edits | The person's commit stays theirs | The unattributed write gets a window of its own, beside the person's when footprints allow |

### Several people, one change

These need `otherAuthors: Join`. The commit's author is the first writer, the others are
`Co-authored-by` lines, and any of them may save ([shared windows](../design/shared-change-windows.md)).

| # | Situation | Expected | Behavior |
| --- | --- | --- | --- |
| U22 | A pair builds one change in a browser editor, both sending its change key, on different objects | One commit naming both, under the message of whoever saves | The same key joins, whatever object it touches |
| U23 | A reviewer fixes a value in a colleague's open change, on an object the change holds | One commit, the reviewer a co-author | The same object joins. Under `Separate`, U18 instead |
| U24 | A workshop audience edits a handful of shared objects from their phones at the same time (the k8s-trail demo) | A commit per burst on an object, naming everyone who changed it | Writes to an object someone's window holds join it, so each object's burst is one commit naming its editors. Unrelated objects get a commit each; people who want one commit across objects send one key (U22), and a group that wants a history of its own uses a `GitTarget` of its own |
| U25 | An agent and the person driving it, under two identities, on one change | One commit naming both | As U22, by sending the change's key |
| U26 | Two people edit one object under two different keys | Two changes, never one commit | The second write closes the first window (`path_conflict`) |
| U27 | Nine people write in one change | A commit names at most eight | A ninth person's write closes the window (`author_limit`) and starts the next |

### Git and the applier

| # | Situation | Expected | Behavior |
| --- | --- | --- | --- |
| U28 | A Git push arrives while a person edits, no save attached | Their change stays one commit, and the push applies | The push hint closes the window (`foreign_commit`), so their change can split ([G6](#g6-incoming-commits-split-windows)) |
| U29 | The same, with a save attached | Their save stays one commit | The window carrying the save stays open |
| U30 | An apply is due while people edit | The apply goes out promptly, without undoing their edits | The flush closes every window and publishes; a later edit the apply would undo is withheld and repaired |
| U34 | A developer pushes to one team's folder while a person edits another team's folder | The person's window stays open | The push hint closes every window on the branch, and so does the flush when the push makes an apply due ([G6](#g6-incoming-commits-split-windows)) |
| U31 | A reader reverts one person's commit in Git | The cluster loses that change only | With file-disjoint windows the revert touches only that person's files, so it applies cleanly and the applier applies it |
| U32 | A reader checks out a commit between two concurrent ones | A state the cluster ran | Not always: see [the trade](#the-trade-concurrency-makes) |
| U33 | A reader bisects a target's history, or reads `git log` as what happened in order | Commits in the order the writes came | With `concurrency: Serial`: one window collects at a time, so unrelated work arriving as Alice, Bob, Alice commits in that order. Writes within a window are still combined, and the order is the one GitOps Reverser saw (A2). The default, `Concurrent`, commits in close order |

### The trade concurrency makes

Concurrent windows give up one property to get another. Before them, one window collected at a
time, so the commits followed the order in which the writes arrived, and `git bisect` walked them
in that order.
With a window per person, every commit is one change and nobody else's, so `git revert` of it
touches no one else's work, but a tree between two concurrent commits can be a mix the cluster
never held. With Alice's window open since 10:00 and Bob's closing first, Bob's commit holds Alice's
old files next to his new ones (U32). One commit per intent stays a goal: a window still holds every
write of its author until it closes, so two unrelated tasks one person did inside it revert
together. Only a [change key](#saving-a-change-key-on-every-write) separates those.

For the personas above, the second property is the one they ask for: readers revert and audit far
more often than they bisect, and nobody can read a person's intent out of a timeline that slices it
wherever someone else typed. So it is the default, and a target that bisects asks for the other with
`concurrency: Serial` (U33), which slices a person's change wherever someone else writes. The design
pages say this for field ownership (problem F3 in
[window-field-ownership-and-apply-hold.md](../design/window-field-ownership-and-apply-hold.md)); it
is already true at the file level, and the user-facing docs should say so next to the close-order
note in [configuration.md](../configuration.md).

### Still to settle

Research questions for later work. Each row names the decision it tests.

| Situation | Decision it tests |
| --- | --- |
| The push succeeds, but the `CommitWindow` or `CommitRequest` status write fails | Commit success against diagnostic completeness: the record ends `Interrupted`, the commit stands |
| Two objects in separate files, one depending on the other (a Deployment and its `ConfigMap`) | Content independence against a usable intermediate state: separate files are not separate changes |
| Many keys open while the push or status writes are slow | Memory bounds, fairness between keys, and behavior under overload |

## Should several people share one branch?

Yes, wherever the branch mirrors a live cluster, because the cluster is already shared. A
`GitTarget` writes what one cluster runs. When two people edit that cluster at once, their changes
are live at once, and the branch has to record both. Giving each person a branch of their own would
not isolate their changes; it would only hide from Git that the cluster combined them.

So concurrency on a branch is not a feature choice. It follows from the cluster being shared, and
the commit window's job is to keep each person's part of it separate in history.

Separate branches make sense in a different situation: a change that is **not live yet**. That is
the review-first flow (the coffee menu on its own branch, the
[application-editing idea](idea-application-editing.md)): a test environment or a draft area,
where an intent should travel to its own branch and pull request. There the isolation has to exist
in the cluster too (a namespace, a kcp workspace, a test cluster), and the branch follows it. The
grouping question then moves up a level: not "which writes form a commit" but "which commits form a
branch".

## Assumptions

Two assumptions and one limit of scope hold for everything on this page. The design builds on them; a case where one
fails is bounded by the timers and reported, never made exact by more machinery.

### A1. GitOps Reverser does not restart

Restart recovery, the journal and HA are out of scope for now. A clean shutdown still closes and
pushes every open window; rows about a crash are kept only to mark them out of scope.

### A2. The branch queue sees inputs in the order the API server accepted them

A `CommitRequest` is watched like any other object, on the API server its writes go to, and it
waits for its own audit proof whenever author attribution is on, as a write does. Before it
attaches, it also waits until the watch has queued every write the API server accepted before it
(the save barrier,
[commit-trailers-and-watched-saves.md](../design/commit-trailers-and-watched-saves.md#step-1-a-save-waits-for-the-writes-before-it)).
A person who writes and then saves therefore puts the save **after** the writes in the queue, and
the design relies on that.

The barrier places a save after the writes before it. It does not keep the writes after it behind
it, and it gives no total order. While the save waits for a slow stream, for example a Deployment
write still waiting for its audit fact, a faster stream can deliver a `ConfigMap` write made
**after** the save, and that write joins the window before the save attaches. Nothing failed for
that to happen ([save-barrier.md](../design/save-barrier.md#what-it-does-not-promise)). A save
closes its window at its place in the queue; that place is after its earlier writes, and not
necessarily before its later ones.

Kubernetes promises order within one watch, not across the watches of two types: a `ConfigMap` and
a `CommitRequest` arrive on different streams. On one API server both streams deliver within
moments of the write, and the audit wait applies to both in the same way, so the order holds so
often that it is worth building on. Two things keep it that likely:

- **The same audit wait for every input.** Writes and saves wait for their facts in the same way,
  within the same grace, so neither has a faster lane by design.
- **Waiting keeps order.** An entry that waits for its audit fact must not be overtaken by an entry
  that arrived after it. Within one watched type the stream keeps it; across types the save barrier
  does: a stream still waiting for a write's fact holds the save.

**The API server never fully guarantees it.** Order is promised within one watch only. Two types
are two streams; a watch can lag, end and list its type again; an audit event can arrive late or
not at all; aggregated APIs and kcp shards add streams of their own. Nothing GitOps Reverser does
can turn that into a guarantee, so A2 is an assumption about what happens almost always, never a
promise the design may lean on for correctness.

That is why **timers stay**. Every window keeps its idle and maximum timers, and every save its
attach and collection timers, with sensible defaults. A2 makes the common case exact; the timers
bound every case, including the ones A2 gets wrong. When the order fails (one watch lags, a list of
a type after a gap, an audit fact that never comes and holds an entry until its grace ends), the
outcome is still explainable from the queue (statement 1), the save reports what its commit holds,
and its timers close it. It is not what the person meant, and that is the accepted cost.

A2 needs the save and its writes on **one** API server, and every save that is served is on its
writes' one: the control-cluster path serves a `CommitRequest` only for an in-cluster
`KubeProvider`, and a source-cluster path only for its own cluster. A `CommitRequest` on the control
cluster for writes to a remote source cluster is refused, with a message to create it on that
cluster.

### Not aimed for now: precision below one object

The unit of a change is a whole object (decided 2026-11-30). Two people editing different fields of
one object get split, as today, and no design on this page tries to give them a commit each. It is
technically possible (field ownership, in
[window-field-ownership-and-apply-hold.md](../design/window-field-ownership-and-apply-hold.md)),
but it reopens a decided spec, needs a repair commit and a second view of every object, and serves
the uncommon case of [time-based windows](#time-based-windows-already-serve-most-situations). It
stays out until a measured need brings it back.

## Design statements

Three statements come before any use case. Every answer on this page has to agree with them, and a
use case that needs one of them broken is out of scope. The first one leads: when an architectural
choice weighs one against another, it decides.

### 1. Every commit is explainable from the branch queue

The events in the branch queue should explain every commit: which writes it holds, whose name and
message it carries, and when and why its window closed. Given the queue's entries in order, a
reader (or a test) should be able to derive the commits, with no input the queue does not show.
This is the event-sourcing direction of the
[branch worker event model](../design/branch-worker-event-model.md#commands-facts-and-effects),
applied to windows: a window decision is a function of the worker's state and the next entry.

This statement leads (decided 2026-11-30). Where an architectural choice could go either way, it
goes the way that keeps the branch's history of entries the source of truth for the worker's
state:

- **Storage follows it.** When restart recovery is built, it persists the branch's history (a
  journal of commands, observations and decisions, with checkpoints), and the worker's state is
  rebuilt from it. A checkpoint of current state is a cache of that history, kept to make a restart
  fast. This settles the question the event model left open.
- **New behavior enters as an entry.** A feature that needs the worker to know something (a
  deadline, a configuration change, a remote observation) adds an entry to the queue, rather than a
  read inside a handler.
- **Statuses are projections.** What a `CommitRequest` or `GitBranch` reports is written from
  recorded decisions, so a lost status update is retried from the history and never decides again.

Until the journal is built, everything stays in memory as today; a clean shutdown still closes and
pushes every window. The journal itself is out of scope for now ([A1](#a1-gitops-reverser-does-not-restart)),
and statement 1 applies to how decisions are made. The statement sets the direction of each step;
what ships now is unchanged.

Today a window decision also reads inputs that are not queue entries:

| Input outside the queue | Where it is read | As a queue entry |
| --- | --- | --- |
| The clock | window timers and the attach deadline (`w.now()`, injectable but not recorded) | `DeadlineFired` for an idle, max-duration or attach deadline, with the window it is for |
| `GitTarget` configuration | timers snapshotted at window open; UID and generation read for every proof; the current configuration read when a commit is planned | partly built (#505): a spec change is a `TargetChange` entry that ends the collection of the windows opened under the old spec; proofs and finalization still read the configuration |
| The checkout's tree | the footprint proof reads files and the placement index | derived: the tree follows from earlier commits and recorded remote observations, so the proof is a function of the queue up to that point |
| Remote Git | push results, fetches, replays onto a foreign commit | the observation or result, recorded as the entry that caused the next decision |
| Write gates | render fidelity read from a shared gate | the gate state the decision used |
| Shutdown | a separate signal | an entry like any other, so a shutdown close is ordered against the writes before it |
| Saves | a controller path of its own: the `CommitRequest` reconciler or source-cluster server looks up the author, claims the request and sends `Attach` | built: the save barrier orders the `Attach` after the writes before it ([A2](#a2-the-branch-queue-sees-inputs-in-the-order-the-api-server-accepted-them)) |

The reference model ([window_model_test.go](../../internal/git/window_model_test.go)) is already
this shape: a pure implementation of the window rules, fed one input at a time, with time stepped
by a controllable clock. Making the worker match it means moving the inputs in the left column into
the queue.

Statement 1 makes an outcome reproducible; it does not make the queue's order the order a person
acted in. [A2](#a2-the-branch-queue-sees-inputs-in-the-order-the-api-server-accepted-them) supplies
that: a save took its own controller path and could reach the queue before the writes it meant to
cover; with the save barrier, it attaches after them.

### 2. The API is the source of truth

The cluster decides what Git ends with; a commit window decides only **how that change is cut into
commits and who each commit credits**. Grouping, ordering and attribution can never change the tree
Git converges to, in the same way author attribution can never change what is written. When Git and
the API disagree on one object, the API wins
([API-first publication](../api-first-publication.md)).

Two consequences run through the rest of the page:

- A window holds the latest live object of each thing it changed. That is why closing
  windows in a different order than they opened needs a proof (the footprint): the content is
  whole objects, so the order decides which copy lands last.
- Sharing a branch between people is not a choice the product makes. The cluster is shared, so the
  branch that records it is shared too ([below](#should-several-people-share-one-branch)).

### 3. One queue per branch; a commit stays within one `GitTarget`

Every `GitTarget` that writes a branch feeds the same branch worker, through one ordered queue. A
commit stays within one `GitTarget`: a window never holds two targets' writes. This was decided on 2026-12-01
([the decision](decision-commit-windows-per-gittarget.md)): few known cases need one commit across
targets, and since each `GitTarget` watches one cluster, such windows would also cross clusters,
where one username need not be one person.

Windows of different `GitTarget`s do not have to close each other, though, and since
[G3](#g3-windows-of-different-gittargets-side-by-side) they don't: two `GitTarget`s on one branch
never write the same or nested folders (the controller refuses the later one), so their windows
stay open side by side, each committing within its own target, while both footprints stay inside
their folders. Separate write folders do not make two targets independent when one reads the
other's files, as an overlay reads its base: such a folder's footprint reaches every window.

## Saving: a change key on every write

Status: **built** (#504, with the annotation carrier in #513), and revised by one window per
person (#515): a key now names the window it lands in, and no longer opens a second window beside
it. Serves U3, U5, U6 and U7. Grouping lives on the writes. Each write
carries what it belongs to, and no queue entry refers to other entries. This section designs saving
from that rule and the three design statements, and then checks it against every gitops-api ask.

### What a save can promise

A commit holds whole objects ([statement 2](#2-the-api-is-the-source-of-truth)), so the version of
an object a save commits holds every edit made to it before that version, and an edit made to it
afterwards cannot be held back. No design makes a save exactly its edits. Order and grouping can
give:

1. **An end:** a save filed after its writes closes its change at its place in the queue. Every
   write of the change before it is in, and no idle timer guesses when the person is done. A write
   made after the save can still be in, when it reached the queue before the save did
   ([A2](#a2-the-branch-queue-sees-inputs-in-the-order-the-api-server-accepted-them)).
2. **A boundary between people, and between keys:** another person's writes stay out of the
   commit unless they share its key or edit an object it holds, in a target that lets people join
   (U19, U22, U23). A write under another key never shares the window. A person's own keyless writes
   do join it, whatever its key: a person has one open window
   ([grouping](../design/commit-window-grouping.md#rules)).
3. **A message that belongs to the change**, not to whatever window happened to be open.
4. **An account:** every commit says which writes it holds (the trailers below), so a write that
   missed its change is visible instead of silent.

Order alone covers the common case, one person who writes and then saves: the save is the end of
their window. The change key names the change, so a save can check that it finishes the change it
means, and a reason can be given on the write itself. Two changes of one author open at once (two
tabs, two tasks) are cut where their keys interleave: one window per person
([grouping](../design/commit-window-grouping.md#what-it-gives-up)).

### Time-based windows already serve most situations

Windows group by person and time, and in most practical situations that is all a person
needs. One person makes a change, stops, and the idle timer closes it into one commit; a save adds
the message. Several people editing at once mostly edit different objects, which concurrent windows
already keep apart. Several authors editing **the same objects** at the same moment is uncommon,
and it is the case where every design here has to split anyway, because a commit holds whole
objects.

So the refinements on this page sharpen edges rather than replace the base: the save as the end of
a change (A2) removes the guess at the end of the common case, and the change key separates the
less common case of one person with two changes open. Timers remain the default and the fallback
for everything else.

### The model

- **A change key.** A write may carry a change key, an opaque string the client chooses. A write
  carries it on the request itself (see [carriers](#how-a-key-travels)), so it reaches the queue
  inside the write's own entry, joined from the audit fact like the author.
- **The key names the window it lands in.** A person has one open window per `GitTarget`
  ([statement 3](#3-one-queue-per-branch-a-commit-stays-within-one-gittarget) for the `GitTarget`).
  The window takes the first key written in it, and a write under another key closes it first
  (`ChangeKeyChanged`). A write with no key joins the person's open window, whatever its key.
- **Matching is person plus key under `Separate`.** A key copied by someone else is their own
  change, so nobody can join, stall or take another person's change by sending its key. Under
  `otherAuthors: Join`, sending a change's key is how people join it, on purpose (U22).
- **Only writes open a window.** The first write of a person with no open window opens one;
  nothing else does.
- **The save is a watched entry.** A `CommitRequest` reaches the queue as a watch event with its
  author from its own audit fact, in order with the writes (A2). It names a key, or none for the
  author's keyless window, and gives the message.
- **A save after its writes ends the change.** It attaches to the window its author is in, once
  that window has the save's key (a save without a key takes it whatever its key), and closes it at
  that point in the queue. Its timers still bound the wait for a window, for when A2 does not hold.
  A save filed before its writes (`attach: Next`) closes its author's open window and attaches to
  the next, which then closes on the save's timers.
- **The message comes with the change.** From the save, or from the writes themselves (a reason on
  the write). Without either, the commit gets the generated message.
- **A change without a save closes on its own timers.** The writes in its window restart its idle
  timer, so a long idle timeout costs that window's own latency and nobody else's. The flush,
  `path_conflict` and the other close reasons keep their meaning.
- **A change stays within one target.** One key used in two `GitTarget`s of a branch is two
  changes, one commit each ([statement 3](#3-one-queue-per-branch-a-commit-stays-within-one-gittarget)).

Every decision is a function of the worker's state and the next entry: the key and the message
travel in the write's entry, and the save is an entry that names a key. That is statement 1 with no
join between entries.

### Changes, windows and saves

Three things that are often one, and sometimes are not:

- **A change** is what a person meant, named by its key. It is logical: the worker holds no object
  for it.
- **A window** is one collection of writes. Each opening is a new window instance, a
  `CommitWindow` of its own ([idea-commit-window-records.md](idea-commit-window-records.md)),
  with the key in its status. A window ends once, in one commit or none.
- **A commit** is what one window published.

One change can produce several windows and several commits: anything that closes a window before
the person is done splits the change, and the next keyed write opens a new window of the same key.

```text
write(key=A) -> idle timeout closes window 1 (commit 1) -> write(key=A) opens window 2 -> save(key=A)
```

The rules, all within one process lifetime, with no recovery machinery:

| Situation | Rule |
| --- | --- |
| A save names a key its author's open window has | It attaches to that window and gives it the message. Its status names that `CommitWindow`, and only that one |
| The change was split before the save (window 1 above) | The save describes window 2 only. Window 1's commit carries the generated message. The save's status lists the earlier windows of its key it knows of, so the split is visible |
| A save arrives after every window of its key closed | As today with no window: it waits up to its `attachTimeout` for the next window of its key, then ends `NoOpenWindow`, with the closed windows of its key listed |
| Two saves of one person and key | The second is refused while the first waits or collects (`SaveInProgress`). A save without a key takes turns with all of that person's saves |
| A key is used again later | A key is a name, not a lock: a new write opens a new window, a new change in all but name |
| Every write of the change matched Git already | The window ends `NoChange`, and the save `AlreadyPresent`, as today |

### How a key travels

The key has to reach the audit event, because that is the only per-request record the reverser
sees with the author.

| Carrier | Clients | Deletes | Notes |
| --- | --- | --- | --- |
| `Audit-ID` header, structured as the key plus a per-request suffix | Clients that set their own headers: a browser app, a script, an agent | Yes | kube-apiserver takes a client-sent value as the event's `auditID` (measured by gitops-api through kcp). Keep the suffix unique: audit consumers pair a request's stages by `auditID` |
| An object annotation that a `ValidatingAdmissionPolicy` copies into the write's audit annotations | Any client, `kubectl apply` and Helm included | No: a delete sends no object | gitops-api ask #48. The annotation is stripped from Git. The key can be the message itself: same sentence, same change |
| Impersonation extras (`Impersonate-Extra-*`) | A proxy with impersonation rights | Yes | Changes who the audit event names as the user; not for end users |

A key in `Audit-ID` and a reason in an annotation compose: a browser app uses the header, `kubectl`
uses the annotation, and both name a change.

**An annotation outlives its request.** A header belongs to one request; an annotation stays on the
object. A later, unrelated edit of the same object, by `kubectl apply` of a file that still carries
it or by any update that keeps it, sends the old key again, and the policy copies it into that
edit's audit event. The policy has to copy the key only when the request set or changed it
(`object` against `oldObject`), and even then a re-apply of the same file looks like no change.
The header is the reliable carrier; the annotation is the one that works with every client.

### Rules where changes meet

| Situation | Rule | Why |
| --- | --- | --- |
| The change's author writes without the key, any object | The write joins the change | A person has one open window; the trailers list the write |
| The author writes under another key, any object | The change's window closes first (`ChangeKeyChanged`), and the save reports the split | A window takes one key |
| Another person writes an object the change holds | Under `Separate`: the window closes first (`path_conflict`), reported on the save. Under `Join`: the write joins the change, unless it carries another key (U23, U26) | A shared object is a relationship; another key is a different change |
| Another person writes the change's key, any object | Under `Separate`: their own change. Under `Join`: the write joins it (U22) | The key is how people agree to share |
| Another person writes something unrelated | Never joins. Their window stays beside the change's, or closes it when the two cannot be proven apart | Writing in one target is no relationship (U19) |
| A write with the key arrives after its change closed | It opens a new window with the same key, and commits without the save's message | It came after the save in the queue (A2), so it is not part of it; the key is not a lock |
| Two writes with one key carry different messages | The window closes first (`MessageChanged`), and the second write opens the next | One window commits one message |

### How a keyed write can still miss its change

With grouping on the writes, a write can still miss its change in two ways: its key never reaches
the queue, or its window closed before it came:

| Case | What happens | How it shows |
| --- | --- | --- |
| The write's audit event was dropped, or came after the grace window | It arrives with no author and no key, and lands in the unattributed window | Its audit ID is in no commit's trailers; the commit counts it in `Audit-Unattributed-Count` |
| A list of the type skipped the version | The later version arrives, under the later writer | The trailers name the later write |
| The client sent no key (a `kubectl delete`, a forgotten header) | It joins the author's open window, keyed or not | Trailers |
| The key arrived, but the window closed before the next write: idle or maximum timer, `path_conflict`, an apply's flush, the buffer limit | The change splits: the next write opens a new window of the same key | Two `CommitWindow`s with one key, and the save names the one it closed ([changes, windows and saves](#changes-windows-and-saves)) |

A no-op write needs nothing: it changes no file, so there is nothing to group.

### Commit trailers

Decided (2026-11-30): **on by default, through the commit templates.** The trailers are template
data (`.Trailers`), and the default templates end with them; a `GitTarget` with its own template
decides whether and how to include them. As built ([commit-account.md](../design/commit-account.md)),
the block holds an `Audit-ID-Strong` line per request a strong match links to an object the commit
writes and an `Audit-ID-Weak` line per request a weak match links, each with its match, a record
count per strength and for the unattributed, and a `Commit-Request`
line with the request's UID when a save is attached, with no cap, and a `Change` line with the
change key (#504). They make the account above readable by anyone with the repository, long after the
facts expire.

### The asks, checked against the design

| Ask or workaround | Under this design |
| --- | --- |
| #45, a save lists its writes by audit ID | Replaced: the writes carry the key in their `Audit-ID`, and the save names the key |
| #46, trailers | Built as part of it, on by default |
| #48, a reason on the write | One carrier of the key, and the message source for clients that cannot create a save |
| Their editor waits about 1 s for the save to register before writing | Not needed: the editor writes, then saves, and the save arrives after the writes (A2) |
| `attach: Next`, to keep stray writes out | Still the tool for a clean start: a person's keyless writes join their open window whatever its key, and `Next` closes it first (U4) |
| A 500 ms `idleTimeout` | Not needed: a save after the writes ends the change at once |
| One save at a time per author (`SaveInProgress`) | Saves take turns per person and key: two saves of different keys wait side by side, each for a window of its own key. A person has one open window, so their two changes are cut where they interleave (U7) |
| The durable worker queue (their vote) | Out of scope: the plan assumes no restarts |

### Rejected

- **A save that lists its writes** (#45 as asked): an entry that refers to other entries, which the
  worker must join; it needs facts without events in the queue for no-op writes, and it waits on
  writes that a list or a lost audit event can make it never see.
- **Objects with their `resourceVersion`s:** the same join, and a client cannot file the save before
  it writes.
- **Field managers as the key** (`--field-manager` is in every request and every client): a manager
  per change would fill `managedFields` and change server-side apply conflicts, which is what field
  managers are for.

## What statement 1 means for `CommitRequest`

A `CommitRequest` is the one input a person sends to the branch queue on purpose, so it is where
statement 1 is most visible. Read through it, a save is a **command** in the queue, every answer it
gets is a **decision** the worker recorded, and its `status` is a **projection** of those decisions.
Much of that shape exists already; the table says what stays and what moves.

| Part of a save | Today | Under statement 1 |
| --- | --- | --- |
| The spec | Immutable after creation (CEL) | Stays: the spec is the command's payload, and the history depends on it never changing |
| Entering the queue | The `CommitRequest` reconciler or source-cluster server finds the author from the request's audit fact, claims the request with a status write, and sends `Attach` on the branch FIFO | Built: before the claim, the save barrier waits until the writes before the request are queued, so the `Attach` follows them (A2) |
| Attach, refusal, no window | Decided by the worker (`SaveInProgress`, `NoOpenWindow`, `WindowMismatch`) | Stays, recorded as a decision with the window ID it is about |
| Timers (`attachTimeout`, `idleTimeout`, `maxDuration`) | In-memory timers on the worker's clock | Absolute deadlines recorded at registration; a firing is an entry, ordered against the writes around it |
| Withdrawal past the controller's safety window | A `Withdraw` command; the worker decides whether it is still possible | Stays: it is already a command the worker answers |
| A window closed early | The `Ready` message says why (`path_conflict`, `unproven_footprint`, ...) | Stays: the close reason is a recorded decision, projected into the message |
| `Committed`, with branch and commit | Polled by the controller from an outcome the worker keeps 15 minutes (`commitRequestOutcomeTTL`) | A recorded decision, made once the push result is an entry; status is projected from it and retried from it, never decided again |
| A redelivered request (relist, restart, #490 and #495) | The controller serves a finished request from the delivered object, so it does not ask the worker again | The command's UID finds its recorded decision; the same answer comes back however often it is delivered |

Four implications reach the API, and all four hold as built:

1. **A save names a change key** (#504). Statement 1 makes the arrival-order problem reproducible, not
   solved, while saves attach by time. With a key on every write
   ([saving: a change key on every write](#saving-a-change-key-on-every-write)), the key settles
   which change a write belongs to. Arrival order still decides which window of that change the
   save finds open ([changes, windows and saves](#changes-windows-and-saves)).
2. **A save names one `GitTarget`, as today.** A commit stays within one target (statement 3), so
   `spec.gitTargetRef` stays the save's scope.
3. **Every served save shares its writes' API server.** The control-cluster path serves only
   in-cluster `KubeProvider`s; a request for a remote source cluster is created on that cluster.
4. **Status can name the decision.** Built (#501): `status.commitWindow` names the `CommitWindow`
   the save attached to, so a person can match their save to the window, the log lines and the
   commit, which is statement 1 made visible to the user. The `Commit-Request` trailer does the same
   from the commit's side ([idea-commit-window-records.md](idea-commit-window-records.md)).

What does not change: a save still only attaches, and never opens a window
([commit-timing-surface.md](../design/commit-timing-surface.md)). Opening a window on a save would
make a window without writes, and the history would hold a decision nothing in the cluster caused.

## What else could a window group by

A window is cut for **one person on one `GitTarget`**, and closed by time, by a change of key, or by
an overlap it cannot sit beside. The person is whoever the audit fact named, at any match strength:
a write linked by a weak match joins the same window as one linked by a strong match, and the commit
account tells the two apart. A write whose author was not found counts as a person of its own
(unresolved), so it never lands in a named person's commit. A person has one open window at a time
([grouping](../design/commit-window-grouping.md)).

Grouping can move in two directions, and they are not equally open:

- **Coarser**, so one window holds more than one person's writes. Only a relationship the people
  can see may do that: the same change key or the same object, in a target that allows it
  (`otherAuthors: Join`, U22 to U24). Writing in the same target at the same time is not enough
  (U19, U20).
- **Finer**, so one person's writes split into several windows by something about the write. Every
  such key brings back several open windows per person, and with them a save that has to finish
  several windows at once. Each waits for a use case strong enough to need that.

| Key | Direction | What it would give | Verdict |
| --- | --- | --- | --- |
| Person | (built) | One commit per person | Keep; the floor everything else stands on |
| Change key | (built) | Names the window, and splits a person's changes where the key changes | Built in #504, one window per person since #515 |
| A shared key or object, across people | Coarser, opt-in | People working on one change get one commit with co-authors | Built under `otherAuthors: Join` ([the `Join` plan](../design/join-related-work.md)) |
| Everyone on the target, by time | Coarser | Fewer commits | Ruled out: unrelated people's edits share a commit nobody can revert alone. #515 built it under `Join`, and the `Join` plan withdraws it |
| `GitTarget` | Drop for the branch, coarser | One person's change across two folders of one branch is one commit | Ruled out by [statement 3](#3-one-queue-per-branch-a-commit-stays-within-one-gittarget): a commit stays within one target |
| Several change keys of one person at once | Finer | Two tabs or two tasks of one person stay apart (U7), and concurrent runs under one identity (U8) | Out of scope: needs a save that finishes several windows, with several commits and messages in its status |
| Application or owner (`app.kubernetes.io/part-of`, an Argo CD `Application`, a Flux `Kustomization`) | Finer | One person touching two apps gets a commit per app | Useful for reverts, but the label is often absent and the key must not change mid-window; later, and opt-in |
| Session or credential | Finer | Two terminals of one person stay apart | Weak: people do not think in credentials; a change key covers the need better |
| Namespace | Finer | A commit per namespace | Little value on its own; a person who changed two namespaces at once meant one change |
| Kind | Finer | A commit per kind | No persona asks for it; it splits a Deployment from its ConfigMap, which belong together |
| Time, per person | (built) | A burst of one person's edits is one commit | Keep: it serves most situations, and stays the fallback under every other key ([time-based windows](#time-based-windows-already-serve-most-situations)) |

### An explicit change set

Before change keys, a save attached to whatever its author's window held when it arrived. The
design page said the limit plainly: "nothing proves a save holds every edit its author meant", and
"this save is exactly these edits" needs explicit membership and a completion signal. An explicit
change set is that membership. The change key built it, with one window per person: a key names the
window, and a different key closes it, so two change sets of one person are cut where they
interleave.

The membership can be stated in two directions:

- **A save lists its writes**, by audit ID (gitops-api ask #45) or as objects with their
  `resourceVersion`s. One entry in the queue then refers to other entries, and the worker has to
  join them: a no-op write has a fact but no watch event, a version can be skipped by a list of the
  type, and the save can arrive before or after what it names.
- **Each write says which change it belongs to.** Every entry carries its own grouping value, and
  grouping is a plain key, like the author. This is the direction
  [the change key](#saving-a-change-key-on-every-write) took.

The window never opens on the save: only writes open a window
([commit-timing-surface.md](../design/commit-timing-surface.md)).

## How windows find overlap

Windows may stay open side by side when their commit order preserves the result of processing
accepted intents in queue order. The current footprint rules prove a conservative subset of that
independence. Resyncs, configuration changes, capacity limits, and shutdown also close windows;
those boundaries do not need a more precise overlap test to be useful.

### Today: a prediction, proven where it is cheap

At arrival, a write gets a footprint: the files it may change
([internal/git/footprint.go](../../internal/git/footprint.go)). Rules prove it only where that is
cheap and certain: the document is alone in its file, no kustomization governs it, no placement
template, the bootstrap files are in place, a whole object of a type that is not encrypted.
Everywhere else the footprint is unknown, and covers the whole `GitTarget` folder, or the whole
branch when the folder reads files outside `spec.path`. Before the commit, a check compares the
files the commit changes with the footprint; a commit outside it makes the worker fall back to one
window at a time.

This costs two things. Every layout that should become concurrent needs a proof of its own (G1,
G2). And each proof is a second copy of what the write plan decides, which can drift from it: the
check before the commit is there for that drift.

### Proposed spike: compare planned output and preserve intent

Use the existing planner to construct candidate trees on an isolated base revision, including
bootstrap files, creates, deletes, generator edits, and kustomization entries. The write batch
holds edits in memory before `flush`
([internal/git/plan_flush.go](../../internal/git/plan_flush.go)), but planning without side effects
still needs a tested boundary: preconditions run inside `flush`, and bootstrap staging happens
outside the batch. A candidate must pass the same checks as a committed write.

Keep the accepted intents alongside the candidate, including an intent that currently produces no
diff. The question is whether closing windows in a different order preserves the result of
processing those intents in queue order. Two independently planned patches merging cleanly is
only one check of that result.

The base/overlay regression in #505 shows why:

1. Git's base image is `6.3`; alice has an open window changing it to `6.5`.
2. Bob's later overlay edit asks for `6.3`. Against the old base, that can produce no diff.
3. If bob's empty candidate finishes first and alice's base commit lands after it, the overlay
   renders `6.5`. Git sees no conflicting patch, but bob's later intent was lost.

Planning bob's intent after alice's change must preserve his requested `6.3` in the overlay. Keep
this case in the spike, alongside a read whose changed input leaves the relevant result unchanged.

### Reads trigger revalidation

Reading a file does not by itself prove a conflict. When another window changes an input, replan
and check the relevant rendered result. If the windows still preserve their intents and the
ordered result, the read need not force a close. Unknown dependencies keep the conservative
fallback.

`scanRenderScope` provides a starting point for tracking inputs. Its `renderBase` is the common
ancestor used to express paths, not a precise set of dependencies. Treating every file under that
ancestor as a conflicting read would keep independent writes in one folder serial, and can cover
the entire repository for sibling base and overlay folders. The spike must establish which inputs
matter, including missing files and directory membership when those affect placement.

Use these checks together:

| Observation | What it establishes |
| --- | --- |
| Candidate trees merge cleanly | Git can combine their file changes |
| A changed input is read by another candidate | That candidate needs revalidation |
| Replanning and rendering preserve intents and the ordered result | Evidence the tested windows are independent |
| Two writes target the same object | Keep today's serialization policy, including delete and recreate |
| Planning or dependency tracking is incomplete | Keep the conservative close |

Candidate trees are enough for the merge experiment; publishing commits is unnecessary. Git's
`merge-tree` command can check a merge with an explicit base tree without changing the worktree or
index. Its answer cannot replace the planner's render checks or the intents absent from a diff.

### What the spike must establish

1. **Isolation and parity.** Planning and validation leave the live worktree, index, and published
   status untouched. Include bootstrap and encryption behavior, and ensure the eventual commit
   follows the same plan and checks.
2. **The ordered reference result.** Extend the model with kustomize and multi-document fixtures.
   Compare final rendered state and attribution as well as file changes. Include an empty diff
   that later needs a patch, harmless input changes, shared-file edits, and delete/recreate.
   Keep precision below one object out of scope.
3. **Invalidation.** Define when plans become stale: own commits, fetched trees, resets, target
   configuration, and any resolved configuration outside the target's generation. Revalidate
   before a stale candidate can be used to admit or commit a window.
4. **Cost.** Measure planning per write and revalidation across open windows on large folders and
   busy branches. Identify safe cache keys, and account for encryption randomness when comparing
   results. Folder scans alone must not become the permanent conflict test.

The deliverable is evidence and a bounded implementation proposal. It does not promise to replace
all of `footprint.go` or solve most of G2. Keep the final commit footprint check as a safeguard.
Implement the cases the spike proves independently; leave unsupported cases conservative.

### First results (2026-12-03)

The spike plans a candidate with the code a commit is planned by: `planBatch`, split out of
`planEventsToWorktree`, and `writeBatch.preconditions`, the checks `flush` runs before it writes
([internal/git/planned_candidate.go](../../internal/git/planned_candidate.go)). The tree is copied
into a scratch directory, planned there, and never flushed, so the checkout is not touched; a test
checks that a candidate leaves the bytes the worktree flush leaves, and refuses what it refuses.
`manifestanalyzer.RenderedView` is what a tree deploys, object by object, so two trees compare
whatever their bytes and document order.

For two windows A and B over one base, the tests
([internal/git/planned_output_spike_test.go](../../internal/git/planned_output_spike_test.go))
plan each alone, each over the tree the other leaves, and every write in queue order, one commit per
write. A pair is **independent** when each window commits the same change, object by object, in
both orders, and both orders deploy what the queue order deploys.

| Layout | Today | Read set says | Git merge | Same change both orders | Deploys as queued | Bytes agree | Verdict |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Plain files, two `GitTarget`s | apart | apart | nothing shared | yes | yes | yes | independent |
| Two files under one kustomization (G2) | serial | overlap | nothing shared | yes | yes | yes | independent |
| Two documents of one file (G1) | serial | overlap | clean | yes | yes | yes | independent |
| Base and overlay; the overlay pins the field the base changes | serial | overlap | nothing shared | yes | yes | yes | independent |
| Base and overlay; the overlay's write relies on the base's old value (#505) | serial | overlap | nothing shared | no: after the base, the overlay pins `6.3.0` | no | no | dependent |
| Two creates under one kustomization | serial | overlap | conflict in `kustomization.yaml` | yes | yes | no: `resources:` follow close order | independent |

What this establishes:

- **Replanning finds what a merge misses.** In the #505 case nothing is shared and Git merges
  cleanly, but the overlay's window commits nothing before the base change and pins `6.3.0` after
  it. Planned after the base, it commits what the queue order commits.
- **A read set alone keeps too much serial.** In every kustomize case each plan reads the other's
  files, because the scan reads the whole render scope. Only replanning tells the two cases apart.
- **Merging candidates is the wrong tool.** Two creates under one kustomization conflict in Git,
  and are independent: the planner appends each entry to the tree it is given. Replan, never merge.
- **Bytes may follow close order.** Two creates deploy the same objects in either order, and their
  `resources:` entries come out in close order. That answers open question 3 for kustomize entries,
  if the answer is accepted: only what is deployed must follow the queue.

**Cost**, one candidate on a 16-core devcontainer, one write to one `ConfigMap`:

| Files in the folder | Plain files | Under one kustomization |
| --- | --- | --- |
| 10 | 0.9 ms | 4.7 ms |
| 100 | 5.8 ms | 34 ms |
| 1000 | 53 ms | 830 ms |

The scratch copy is 15 ms of the 53 ms at 1000 files. The kustomize cost is the oracle, which
builds every render root twice. A pair check plans six candidates (each window alone, each over
the other, and two writes in queue order): about 0.2 s per pair in a 100-resource kustomize folder,
or 70 ms with each window's plan alone cached, on the worker's one loop. Too much to run on every
write unconditionally.

Not established yet:

- **Invalidation** (item 3): when a cached candidate goes stale, and a cache key for it (the
  render scope's tree, the window's events, the target's generation).
- **The reference model** (item 2): the tests are fixtures, not the randomized model, which still
  runs one file per object and no kustomize.
- **Parity at the edges** (item 1): bootstrap files, encrypted types (their bytes differ on every
  write), delete and recreate, placement templates and generator inputs are not in the spike.
- **A candidate read from the Git tree** instead of a scratch copy.

**Proposal, bounded:** keep the footprint rules as the fast path. Where they close a window with
`unproven_footprint` and both windows are in one render scope, check the pair as above: plan the
new write's window over the other window's tree and the reverse, and compare with each window's
plan alone. Check again on every write to either window, and close as today when a check fails or
cannot be made. Cache each window's plan alone by the render scope's tree. Keep the check before
the commit. Start with G2's two-files case and G1's two-documents case, which step 4 should show
are common, and leave the rest conservative.

## The gaps

Ranked by how often a persona above would hit them, most often first.

### G1: different objects in one file

**Who hits it:** settings editors on a layout that streams every object into one file
(`placement.default: all.yaml`, or a `byType` template without `{name}`), and anyone in a repo
with hand-written multi-document files. The k8s-trail room is the worst case: every edit lands in
a few shared files, so every second write closes another person's window.

**Why it is serial today:** the footprint unit is the **file** (`footprint.paths` in
[internal/git/footprint.go](../../internal/git/footprint.go)). `aloneIn` proves a write only when
its document is the only one in its file, and `wholeTargetUnproven` gives up on the whole target
when `placement.default` is set. Two windows that both write one file could commit in either order,
and at file granularity the worker cannot tell whether the second commit carries an older copy of
the first one's part.

**Why it can be proven anyway:** a commit does not write a file whole. The write plan edits one
document in place (`manifestedit`), and leaves the other documents of the file as Git holds them.
So two windows that write **different documents** of one file can commit in either order without
either putting an older value over a newer one, the same argument that makes different files safe.

**What a document-level footprint needs:**

- **The unit becomes (file, object identity).** Two footprints overlap when they share a file and an
  object, or when either touches the file as a whole (below). Versions of one object stay one
  identity, as today.
- **Creates under a template.** A new document appended to a shared file is the new identity in
  that file. Two concurrent creates both append; the order of the documents in the file then follows
  close order. The file not existing yet is the same case: whichever commits first creates it.
- **File-level effects stay whole-file.** A delete that removes the last document removes the file;
  a write that rewrites the file's header comment or separators; anything under a kustomization (a
  new file is registered there). These keep overlapping everything in that file.
- **The check before the commit gets finer.** Today it compares the commit's changed paths with
  the footprint (`stagedPaths`, `outside`). For a shared file it must index the file before and
  after (`manifestedit.IndexFile`) and require that every document outside the window's identities
  is byte-identical, and that the bytes between documents are unchanged apart from an appended
  separator.
- **The reference model and e2e grow a shared-file profile.** The model today runs on one file per
  object; a profile with a bundling `placement.default` and with hand-written multi-document files
  would cover it, and the `concurrent-authors` e2e label gets a spec with two authors in one file.

Encrypted types are unaffected: they never share a file.

The planned-output spike found two windows that write different documents of one file
independent, and Git merges them cleanly ([first results](#first-results-2026-12-03)). Replanning
is an alternative to the document-level footprint above, at a cost per check.

### G2: kustomize layouts

Anything under a kustomization stays serial, because a new file registers in a
`kustomization.yaml`, a generator input can feed several objects, and a patch can target a
document. The render oracle already guards the content; what is missing is a proof of
independence at arrival. The planned-output spike
([how windows find overlap](#how-windows-find-overlap)) tests which layouts can become concurrent.
Two independent resource edits under one kustomization are an initial case; base/overlay edits
must also preserve the later intent when it initially produces no diff. The first results found
both: two resource edits under one kustomization are independent, and the base/overlay case with no
diff is caught ([first results](#first-results-2026-12-03)). Choose the order of G1 and G2 from step
4's `unproven_footprint` causes, keeping unsupported layouts conservative.

### G3: windows of different GitTargets side by side

**Built (#505), released in 0.60.0.** See [Where this stands](#where-this-stands) for
how the build answered it, and
[the decision](#decided-the-folder-scope-stays) for how far it reaches.

Two people who each edited a different `GitTarget` of one branch split each other, because any write
of another target closed every open window (`other_target`). A commit stays within one target
([statement 3](#3-one-queue-per-branch-a-commit-stays-within-one-gittarget)), but the folders of two
targets on one branch never overlap, so their windows could stay open side by side, each committing
within its own target, as long as neither folder reads the other's files.

Dropping `other_target` alone is not enough. A window whose footprint is unknown (a kustomize
layout, a file several objects share) overlaps every other window by the current rule
(`footprint.overlaps`), so the close would only change its name to `unproven_footprint`, and the
targets would stay serial. The work is a proof that target folders are enough:

- **A footprint scoped to a folder.** An unknown footprint inside one target is "anything in this
  target's folder", not "anything at all", and two such footprints of different targets do not
  overlap.
- **Every file a commit writes is inside its target's folder.** That includes the bootstrap files
  and the encryption configuration a target's first commit adds. A file outside the folder makes
  the footprint unknown everywhere again.
- **A change to a `GitTarget`'s configuration** closes its collection windows when the queue
  handles the notification. Finalization resolves current configuration. The API makes the path
  immutable; recreation under the same name changes the UID, which is part of every proof's revision
  and closes the old `GitTarget`'s windows too.
- **Tests:** two authors in two targets on one branch commit side by side, with kustomize and
  shared-file layouts in each target; a target's first commit, with its bootstrap files, beside
  another target's open window; a mutable configuration change while another target's window is
  open; conservative resync closes in both base/overlay directions; the reference model with two
  targets.

It can start where the authors differ, the case above. One person's edits in two targets stay two
commits either way: that is the decision, not a gap
([decision-commit-windows-per-gittarget.md](decision-commit-windows-per-gittarget.md)).

### G4: one object, different fields

Not aimed for now ([precision below one object](#not-aimed-for-now-precision-below-one-object)).
Two people editing one object get split, and the first save reports that it closed early. Field
ownership would avoid the split, but it reopens the decided
[field-ownership spec](../spec/manifestedit-field-ownership-spike.md) and carries the gate in
[window-field-ownership-and-apply-hold.md](../design/window-field-ownership-and-apply-hold.md).
Settings objects are where it would matter most: one `CoffeeConfig` edited by two people. Measure
how often `path_conflict` fires on one object before reopening it.

### G5: a crash loses the open window

Out of scope for now: the plan assumes no restarts. A clean shutdown that finishes within its
grace period (10s) closes and pushes every open window, saves included; a crash, or a shutdown that
runs past it, drops them. The fix is the journal statement 1 points to, which the
[HA plan](ha-gittarget-distribution-plan.md#durable-write-journal) owns.

### G6: incoming commits split windows

A commit pushed by someone else should close only the windows it concerns. Today it can close every
window on the branch.

**What closes windows today.** Two triggers, both in
[internal/git/applier_claim.go](../../internal/git/applier_claim.go):

- **`foreign_commit`**: a push notice from the Git host closes every open window a `CommitRequest`
  does not hold, so the publication finds the move now (`closeWindowForPushHint`). Until #519 it
  ran on every branch, applier or not: `cmd/main.go` always sets the apply requester, the only
  thing the close checked.
- **`apply_due`**: when an apply is due, `ForeignCommit` included, the flush closes every window on
  the branch (`flushed`), so the apply cannot revert an edit that is live and not yet in Git.

**Git never needs the close.** A closed window is planned over whatever the branch holds when it
is published, and a rejected push replays it onto the move. The spike planned windows over the
tree before and after a push:

| The push changes | Replan needed | Window commits the same change |
| --- | --- | --- |
| Another `GitTarget`'s folder | no: it reads nothing the push changed | yes |
| Another file of the window's kustomize folder | yes | yes |
| The base, where the window's overlay pins the field | yes | yes |
| The base, where the window's write relies on its old value | yes | no: after the push, the window pins its own value in the overlay |
| The object the window holds | yes | the same object: the window's commit puts the live value back |

The last two change what the window commits, and both come out as statement 2 asks: the commit
holds what the cluster runs, wherever the push left the branch. Neither is a reason to close.

**The apply is what needs the close.** An applier applies its whole folder, so an apply of the new
tip puts back every object an open window changed under it, whether or not the push touched it.
That decides which windows a push concerns:

1. **A branch with no applier: none.** Nothing is applied, so the push-notice close only moves a
   publication forward. Skip it when no `GitTarget` on the branch names an applier claim. This
   needs no spike, and is built in #519.
2. **A window no due applier applies: none.** Today the flush closes every window on the branch.
   Scoping it to the windows under the due appliers needs each applier's path (a Flux
   `Kustomization`'s `spec.path`, an Argo CD `Application`'s source path), which the operator does
   not read: the `GitTarget`s that name an applier do not bound what it applies. An applier whose
   path is unknown keeps today's whole-branch flush.
3. **An applier whose render the push does not change.** `ForeignCommit` asks every applier on the
   branch. With the incoming commit fetched (part 2's busy-branch fetch) and each applier's path
   known, compare what its folder deploys before and after the push (`RenderedView`, as the spike
   does): an applier whose render did not change needs no apply, and its windows need no flush.
4. **Under an applier the push concerns:** a window holding an object the push changed closes now;
   the others hold the apply, with its own deadline, until they close (part 2 of
   [window-field-ownership-and-apply-hold.md](../design/window-field-ownership-and-apply-hold.md)).

`git_commit_windows_total` with `close_reason="foreign_commit"` and `"apply_due"` says how much each
step is worth; step 1 is worth doing whatever they show.

## Where this stands

Checked on 2026-12-03, after 0.60.0 was released. The aim is windows a client can target: a write
says which change it belongs to, and a save finishes that change, and only that change.

Everything in the table below shipped in 0.60.0 (#502, which carries #501 through #517).

### Built

| Step | What it gives | Where |
| --- | --- | --- |
| The design statements and the change-key direction | Event history leads; grouping lives on the writes, never on a save that lists them | #497, this page |
| The commit account | Every commit says which requests it holds and how strongly each was linked (`Audit-ID-Strong`, `Audit-ID-Weak`, counts, `Commit-Request`), on by default through the templates | #498, [commit-account.md](../design/commit-account.md) |
| The save barrier | A save attaches after the writes the API server accepted before it, a deletion just before it included ([A2](#a2-the-branch-queue-sees-inputs-in-the-order-the-api-server-accepted-them)) | #498, #500, [save-barrier.md](../design/save-barrier.md) |
| A `CommitWindow` per window | Every window is visible, with what it collected, why it closed and what it published, including windows that end without a commit; linked both ways with the `CommitRequest` that finished it (`CommitRequest.status.commitWindow`) | #501, [idea-commit-window-records.md](idea-commit-window-records.md) |
| One owner for the records | Every change to a record is made from one loop; a record is bound to the UID of the `GitTarget` that opened its window; CommitRequests and CommitWindows share `internal/retention` | #503 |
| Two decisions | A commit stays within one `GitTarget`; `CommitRequest` and `CommitWindow` stay two kinds, and clients never create a `CommitWindow` | [decision-commit-windows-per-gittarget.md](decision-commit-windows-per-gittarget.md), [decision-commitrequest-and-commitwindow.md](decision-commitrequest-and-commitwindow.md) |
| Keyed writes and keyed saves | A write names its change in its `Audit-ID` (`chg-<key>.<n>`); `CommitRequest.spec.changeKey` finishes one change; `status.earlierCommitWindows`, `CommitWindow.status.changeKey` and its label, and a `Change` trailer report it | [saving one change of several](../configuration.md#saving-one-change-of-several) |
| [G3](#g3-windows-of-different-gittargets-side-by-side): windows of different `GitTarget`s side by side | A write of another `GitTarget` closes no window by itself (`other_target` is gone); an unknown footprint is bounded by its folder; a `GitTarget` spec change is an event on the branch queue, and closes that target's windows opened under the old spec, alone or not (`target_changed`); a resync closes its own target's windows, and another target's only when the proofs cannot keep them apart | #505, [concurrent-author-windows.md](../design/concurrent-author-windows.md#an-unknown-footprint-is-bounded-by-its-folder) |
| Request counts that do not trust the audit ID | A client may send any `Audit-ID`, so `CommitWindow.status.requestCount` counts a request by its audit ID and the time the API server completed it | #512 |
| A change named and saved on the write | A key from the `configbutler.ai/change-key` annotation or a target's own `Audit-ID` pattern; a reason in `configbutler.ai/commit-message` or `kubernetes.io/change-cause` makes the write a save, through a `CommitRequest` the operator creates and times as any other; the `change.configbutler.ai` policy refuses a bad key or message at the terminal | #513, [change-carriers.md](../design/change-carriers.md#as-built) |
| Shared windows | `spec.commit.window.otherAuthors: Join`: people share a window; the first writer authors the commit, the others are `Co-authored-by` lines no template can drop, at most eight people per commit; window timers capped at `5m`. Who joins is narrowed by the [`Join` plan](../design/join-related-work.md) | #514, [shared-change-windows.md](../design/shared-change-windows.md#as-built) |
| One window per person | A key names the window it lands in, and a different key closes it (`ChangeKeyChanged`); a save without a key saves what its author has open; a save overtaken by a write's message is refused at once | #515, [commit-window-grouping.md](../design/commit-window-grouping.md#as-built) |
| Related work only, and `Serial` | Under `Join`, another person's write joins only by the window's key or an object it holds; a person moves between windows (`JoinedAnotherWindow`); `concurrency: Serial` collects one window at a time | #517, [join-related-work.md](../design/join-related-work.md) |
| The checkout boundary and the ciphertext cache | No read, write, bootstrap or delete goes through a symlink in the checkout, and a `GitTarget` under one is refused; the `Secret` ciphertext cache keeps the last version per object, within a byte budget | #510 |

How G3 answered what its design left open:

- **Which unknown causes stay global:** a folder that reads files outside `spec.path` (a base, or a
  `configMapGenerator` input), a `GitTarget` that cannot be read or resolved, a repository not
  checked out, a folder that cannot be scanned, and a proof made while the checkout lags with no
  current index of the folder. Every other cause is bounded by the folder; the table is in
  [concurrent-author-windows.md](../design/concurrent-author-windows.md#an-unknown-footprint-is-bounded-by-its-folder).
- **A folder that reads files outside `spec.path`** is unknown everywhere whatever else makes its
  writes unknown: the read outside is decided first. A review found the first build deciding
  placement settings and missing bootstrap files before it, which let an overlay collect beside the
  base it reads and lose its last edit.
- **`OtherTarget` is gone from the `CommitWindow` enum.** v0.59.0, the latest release, had no
  `CommitWindow` kind, so no stored record holds the value.
- **The close on a configuration change** is a new reason, `target_changed`. It fires on any
  generation change of the `GitTarget` (placement, encryption; `spec.path` and `spec.gitBranchRef`
  are immutable) and on a `GitTarget` created again under the same name, on every window of that
  `GitTarget`, alone or not. The change is an event on the worker's queue, sent by the `GitTarget`
  reconcile before any of its gates can return, so a change a gate refuses still ends collection.
  It snapshots nothing: the closed window is committed under the configuration in force when its
  commit is planned, with the existing refusal and suspension rules.
- **A resync closes every window of its own `GitTarget`**, whatever the author or change key. A
  window of another `GitTarget` stays open only when the existing proofs, made against the current
  revision, keep it apart from the resync's whole folder in both directions: an overlay's resync
  and its base's window close each other either way. With no current proof (a lagging checkout,
  the single-window fallback, an unreadable `GitTarget`), every window of the branch closes.
- **A proof names its `GitTarget` by UID and generation.** A `GitTarget` deleted and created again
  under its name starts again at the same generation, with another spec; a proof of the old one is
  never used for the new one (the cached index, window reproofs, the lagging-checkout fallback and
  the check before a commit). Review found the generation alone let a recreated overlay keep its
  base's window open and lose its intent.
- **The promise is qualified where it is made:** another `GitTarget`'s write closes no window while
  both footprints stay inside their folders.
- **Nested folders:** the worker does not rely on the GitTarget controller refusing them; the
  overlap compares folders, so a nested pair overlaps and stays serial until the later target is
  refused.
- **A save that finds only another `GitTarget`'s window** ends `NoWindow`, not `WindowMismatch`: that
  window never holds the save's edits.
- **Found on the way:** a write that changes nothing left its folder's bootstrap files staged, and
  the next commit, possibly another `GitTarget`'s, carried them. Such a write now takes them back.

How the keyed step answered what the design left open:

- **Key syntax:** a DNS label, at most 63 characters, after the prefix `chg-` and before the first
  `.`. Anything else in an `Audit-ID` is keyless. A key is also a valid label value, which is what
  lets a client select its `CommitWindow`s with `configbutler.ai/change-key=<key>`.
- **A keyed save that finds only its author's other windows** ends `NoWindow`, not `WindowMismatch`:
  those windows stand in no other author's way.
- **The earlier windows a save lists** are the change's windows that closed before the save finished
  it, remembered by the branch worker (up to 10 per change, 256 changes), and forgotten when the
  save finishes the change, so a key used again lists none of the previous change's.
- **Source clusters:** the `CommitRequest` schema is at revision 5, compatible from 5. Nothing reads
  the floor at runtime yet, so a client that sends keys creates its requests with strict field
  validation; an older CRD then refuses `spec.changeKey` instead of dropping it.

### Next

The plan, in order. Each step is a PR of its own unless it says otherwise. Steps 1 to 3 are done
and released in 0.60.0, so step 4 measures the release clients now run.

1. **Cross-target concurrency: decided, the folder scope stays**
   ([below](#decided-the-folder-scope-stays)), as #505 shipped it.
2. **One open window per person: released in 0.60.0** (#515,
   [as built](../design/commit-window-grouping.md#as-built)).
3. **`Join` joins related work only, and `concurrency: Serial`: released in 0.60.0** (#517,
   [the change](../design/join-related-work.md)).
4. **Measure before the next gap**, on 0.60.0, which has steps 2 and 3: the close reason it reads below
   exists only from there. Where people work at the same time (the k8s-trail room, the
   settings editor): how often a change splits into several windows, and how long a save waits for
   its commit. This needs no new metrics or labels:
   - **Splits:** the close reason `change_key_changed` (`ChangeKeyChanged` on the record), which the
     [one-window rule](../design/commit-window-grouping.md#build-plan) adds, counts key transitions.
     That is a signal to investigate, not a count of splits: one change followed by the next before
     the first one's timer ran out closes the same way. A real split shows in the records or the
     logs as one person's `A`, `B`, `A`, which is the evidence for whether concurrent runs under one
     identity (U8) ever need support.
     `outcome="no_window"` on `commit_requests_total` is a signal in the same way: it counts late
     saves, and saves that never had a write.
   - **Save wait:** `commit_request_duration_seconds` and the stage durations.
   - **Anything else** is read ad hoc from the decision logs.

   These numbers set scope and performance; they do not establish correctness. Then read them:
   - `unproven_footprint` is high: inspect the causes and layouts to choose cases for step 5;
   - `path_conflict` is high on single objects: people edit the same objects, which is G4, not
     aimed for;
   - `foreign_commit` is high: G6, the apply hold;
   - `resync_before_apply` is high: distinguish expected closes within a target from the
     conservative branch-wide fallback before considering finer resync admission.
5. **Spike independence using planned output: started 2026-12-03**
   ([first results](#first-results-2026-12-03)). Candidates are planned by the commit's own code
   over a scratch copy of the tree, and six layouts and five incoming commits are checked against
   the queue order. Next in the spike: invalidation, the reference model, and a candidate read
   from the Git tree instead of a copy. Replace proof rules only for cases the spike demonstrates,
   with measured costs, and let step 4's `unproven_footprint` causes choose between G1 and G2.
6. **Incoming commits ([G6](#g6-incoming-commits-split-windows))**, after step 5's first results:
   a push closes no window on a branch with no applier (#519), then the apply hold of part 2 with
   the overlap computed from the rendered diff.

Not on this plan:

- restarts, crash recovery and HA ([A1](#a1-gitops-reverser-does-not-restart), G5). The 2026-12-02
  review asked to bring crash tests at the publication boundaries, and a recovery contract for
  saves, forward. Durable queues stay off the agenda for now, for reasons outside this page;
- precision below one object (G4);
- a commit across `GitTarget`s ([statement 3](#3-one-queue-per-branch-a-commit-stays-within-one-gittarget)).

Rejected (2026-12-03): declared or editable windows. A `CommitRequest` is the only kind a client
writes, and a `CommitWindow` stays a record the operator writes
([why](decision-commitrequest-and-commitwindow.md#declared-windows-rejected)).

### Decided: the folder scope stays

As built in #505, windows of different `GitTarget`s stay open side by side whenever their footprints stay inside
their folders, including when a footprint is unknown inside its folder: a kustomize folder, a
placement template, an encrypted type, a missing bootstrap file. The alternative is to keep
concurrency for proven plain writes only, and give every unproven write a window exclusive across
the branch.

| | Folder-scoped (#505) | Plain only |
| --- | --- | --- |
| Two kustomize `GitTarget`s on one branch | A window each | Serial |
| A `Secret` edit in an encrypted `GitTarget` beside another target's window | A window each | Serial |
| Plain manifests in two `GitTarget`s | A window each | A window each |
| What it rests on | Folders never nest, every commit stays in its folder (checked before each commit), and every read outside the folder is found | Only the proof rules of a plain file |
| Code | `folder`, `everywhere`, the global-cause classification, the unplanned-index rule | Unknown always means everywhere |

The risk the folder scope adds is a read it misses: a commit inside its folder whose content was
planned against another folder's stale files, which the check before the commit cannot see. The
reads are bounded by construction: the writer accepts only the kustomization fields it models,
and of those only `resources`, `patches` and `configMapGenerator` read files, which
`scanRenderScope` follows; any other field refuses the folder. What the folder scope also needs is
proofs that are as rigorous about which `GitTarget` they are of: the recreation bug fixed on #505
was a stale proof that stayed proven, which making unknown footprints branch-wide would not have
caught.

Decided on 2026-12-03: the folder scope stays, as merged in #505.

- **It protects the layout where concurrency matters most.** A platform team's repository is often
  one branch with a folder per team, many of them kustomize. Plain only would make every kustomize
  `GitTarget` serial across the branch, so one team's edit would close another team's window.
- **Counts cannot decide it.** Its risk is a missed read, which shows in no close counter. What
  guards against it is construction (the modeled kustomization fields, `scanRenderScope`, the check
  that every commit stays in its folder) and tests.
- **The places we measure would mislead.** A room or an editor with one `GitTarget` per branch shows
  almost no concurrency across targets, and would argue for removing what a shared repository
  needs.

It is reopened by a correctness finding, a missed read, not by counts. So no metric for crossing
targets is planned.

### Open

- **The rows in [still to settle](#still-to-settle).** Settled since: two writes with one key and
  different messages (the second closes the window, `MessageChanged`); a late save (it ends with no
  matching open window and lists the closed ones); a key that keeps going after a forced close (a
  new window of the same key); a key annotation that outlives its request (the policy copies it only
  when the write sets or changes it). The [grouping decision](../design/commit-window-grouping.md)
  settles how keys and windows meet.

## Open questions

1. `concurrency: Serial` gives a target one timeline (U33). Does a repository that bisects across
   several targets need it per branch as well?
2. Which of the inputs outside the queue moves in first? Saves as watched entries are the one A2
   needs. Deadlines are the cheapest and remove the most reads of the clock; configuration changes
   need an effective point. #505 gave spec changes one for collection: a `TargetChange` entry,
   sent before the reconcile's gates, ends the old spec's windows at its place in the queue; what a
   commit is planned under is still read when it is planned.
3. For G1, is document order inside a shared file allowed to follow close order, or must a create
   keep arrival order?
4. When the grouping question moves up to branches (review-first flows), does the same key (author,
   or change set) decide the branch, or something the cluster declares, such as the namespace of a
   test environment?
