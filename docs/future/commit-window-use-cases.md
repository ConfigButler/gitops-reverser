# Commit windows: who they serve, and what each situation should give

Status: **exploration.** The design statements are decided (2026-11-30); everything after them is
open. For now the plan assumes GitOps Reverser does not restart: restart recovery, the journal and
HA are out of scope, and rows about a crash are kept only to mark them so.

This page steps back from how commit windows work
([concurrent-author-windows.md](../design/concurrent-author-windows.md) has that) and asks what they
are for: which people depend on them, which outcome each person expects in which situation, where
today's behavior falls short, and whether "author" is the only thing a window should group by.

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
pushes every window. The journal itself is out of scope for now: the plan assumes no restarts, and
statement 1 applies to how decisions are made. The statement sets the direction of each step; what ships now is unchanged.

Today a window decision also reads inputs that are not queue entries:

| Input outside the queue | Where it is read | As a queue entry |
| --- | --- | --- |
| The clock | window timers and the attach deadline (`w.now()`, injectable but not recorded) | `DeadlineFired` for an idle, max-duration or attach deadline, with the window it is for |
| `GitTarget` configuration | timers snapshotted at window open; generation read for every proof | a configuration change with its effective point in the queue |
| The checkout's tree | the footprint proof reads files and the placement index | derived: the tree follows from earlier commits and recorded remote observations, so the proof is a function of the queue up to that point |
| Remote Git | push results, fetches, replays onto a foreign commit | the observation or result, recorded as the entry that caused the next decision |
| Write gates | render fidelity read from a shared gate | the gate state the decision used |
| Shutdown | a separate signal | an entry like any other, so a shutdown close is ordered against the writes before it |

The reference model ([window_model_test.go](../../internal/git/window_model_test.go)) is already
this shape: a pure implementation of the window rules, fed one input at a time, with time stepped
by a controllable clock. Making the worker match it means moving the inputs in the left column into
the queue.

What the statement does **not** give: arrival order in the queue is not the order a person acted
in. A save can reach the queue before the write it meant to cover, because the watch and the
`CommitRequest` controller are independent streams. "Explainable from the queue" makes that
outcome reproducible; making it right takes an
[explicit change set](#an-explicit-change-set).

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

### 3. One queue per branch, and the branch is the unit of a commit

Every `GitTarget` that writes a branch feeds the same branch worker, through one ordered queue. A
commit is a change to the branch, so nothing about Git forces a commit to stay inside one target's
folder. A window should be keyed by **branch and author**, and one person's change across two
folders of one branch should be one commit.

Today it is not: windows are keyed by `GitTarget` and author, and a write of another target closes
every open window (`other_target`). That rule is not about ordering. Two `GitTarget`s on one branch
never write the same or nested folders (the controller refuses the later one), so their footprints
are disjoint by construction. The rule exists because some commit settings are per target:

| Per-target setting | What a window across targets needs |
| --- | --- |
| Commit timers (`spec.commit.window`) | One rule for the window's timers: the opening target's, or the shortest of the targets it holds |
| Message templates (`spec.commit.message`) | One template for a generated message, or a message that lists each target's part |
| Encryption and bootstrap | Already applied per write and per folder, not per commit |
| Write gates (suspension, render fidelity) | A decision for a commit whose targets are not all open: fail it whole, or commit the open part |
| Save scope (`CommitRequest.spec.gitTargetRef`, `allowedCommitRequests`) | A save that names a branch or several targets, and a grant check for each |
| The placement index for proofs | One per target already; a window's footprint is the union |

None of these is a correctness obstacle; each is a rule to choose. [G3](#g3-one-save-across-gittargets)
carries the work.

## What a commit window is for

A commit window turns a stream of API writes into commits a person can read and act on. Four
reasons stand behind it, in order of how much the rest of the product leans on them:

1. **One commit is one change a person meant.** A `git revert` of that commit undoes that change
   and nothing else. One commit per API write would make a `kubectl apply` of five objects five
   commits, and a revert would undo a fifth of the change. One commit per minute would merge
   unrelated changes, and a revert would undo too much.
2. **One commit has one author.** Git records one author per commit, and attribution is the reason
   the product exists. So a window never holds two people's writes, whatever else it groups by.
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
| Reader | Reviews, audits, bisects, reverts | Each commit is one person's whole change, revertable on its own |

The demo in [k8s-trail](https://github.com/ConfigButler/k8s-trail), where a room of people changed
one cluster from their phones, is the settings editor at its most concurrent: dozens of authors, the
same few kinds, often the same file.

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

## Which situations should give which commits

"Expected" is what each persona above would call right. "Today" is the behavior on `main` after
concurrent windows stage 3 (0.58.0). Rows marked with a gap link to [the gaps](#the-gaps).

### One person

| Situation | Expected | Today |
| --- | --- | --- |
| `kubectl apply` of five objects | One commit | One commit |
| A GUI toggle flipped five times, ending on a new value | One commit, the final value | One commit |
| The same, ending on the value Git holds | No commit | No commit |
| Edit, then save with a message | One commit, their message | One commit, their message |
| Save first, then edit (`attach: Next`) | One commit, their message | One commit, their message |
| Two saves in a row on one target | Two commits, two messages | The second save fails with `SaveInProgress` while the first collects; the client creates it again once the first resolves |
| One save covering objects in two `GitTarget`s on one branch | One commit | Two commits: a save names one target, and a write of another target closes the window (`other_target`). [G3](#g3-one-save-across-gittargets) |
| A slow apply of 500 objects | One commit | Splits at `maxDuration` (default `1m`) or the buffer limit |
| The operator is redeployed while a save collects | The save lands whole | A clean shutdown closes the window early (`shutdown`) and pushes it with the save's message, when it finishes within its 10s grace period; edits after that are not in the save |
| The operator crashes while a save collects | The save still lands | Out of scope for now. The window and the save's message are lost. [G5](#g5-a-crash-loses-the-open-window) |

### Several people, one branch

| Situation | Expected | Today |
| --- | --- | --- |
| Two people, different objects, each object in its own file | One commit each | One commit each |
| Three people, as above, saving in the reverse order they started | One commit each, in close order | One commit each, in close order |
| Two people, different objects **in one file** (a multi-document file, or a `placement.default` such as `all.yaml`) | One commit each | Serial: the second write closes the first window (`unproven_footprint`). [G1](#g1-different-objects-in-one-file) |
| Two people, different objects under a kustomization | One commit each | Serial (`unproven_footprint`). [G2](#g2-kustomize-layouts) |
| Two people, each in a different `GitTarget` of one branch | One commit each | Serial: a write of another target closes every open window (`other_target`). [G3](#g3-one-save-across-gittargets) |
| Two people, one object, different fields | Arguable: one commit each, or a split with an honest report | The second write closes the first window (`path_conflict`); the first save reports that it closed early. [G4](#g4-one-object-different-fields) |
| Two people, one object, one field | The later write wins in Git, as in the cluster | Same, by `path_conflict` |
| A controller writes an object with no audit fact, while a person edits | The person's commit stays theirs | The unattributed write gets a window of its own and sits beside the person's when footprints allow |

### Git and the applier

| Situation | Expected | Today |
| --- | --- | --- |
| A Git push arrives while a person edits, no save attached | Their change stays one commit, and the push applies | The push hint closes the window (`foreign_commit`): their change can split. [G6](#g6-incoming-commits-split-windows) |
| The same, with a save attached | Their save stays one commit | The window carrying the save stays open |
| An apply is due while people edit | The apply goes out promptly, without undoing their edits | The flush closes every window and publishes; a later edit the apply would undo is withheld and repaired |
| The reader reverts one person's commit in Git | The cluster loses that change only | With file-disjoint windows the revert touches only that person's files, so it applies cleanly and the applier applies it |
| The reader checks out a commit between two concurrent ones | A state the cluster ran | Not always: with Alice's window open since 10:00 and Bob's closing first, Bob's commit holds Alice's old files next to his new ones, a tree the cluster never ran. See [the trade](#the-trade-concurrency-makes) |

### The trade concurrency makes

Concurrent windows give up one property to get another. Before them, history was one timeline:
every commit's tree was a state the cluster had run, and `git bisect` walked through real states.
With a window per author, every commit is one person's change and nobody else's, so `git revert`
of it touches no one else's work, but a tree between two concurrent commits can be a mix the cluster
never held. One commit per intent stays a goal: a window still holds every write of its author until
it closes, so two unrelated tasks one person did inside it revert together. Only an
[explicit change set](#an-explicit-change-set) separates those.

For the personas above, the second property is the one they ask for: readers revert and audit far
more often than they bisect, and nobody can read a person's intent out of a timeline that slices it
wherever someone else typed. The design pages say this for field ownership (problem F3 in
[window-field-ownership-and-apply-hold.md](../design/window-field-ownership-and-apply-hold.md)); it
is already true at the file level, and the user-facing docs should say so next to the close-order
note in [configuration.md](../configuration.md).

## What else could a window group by

Today a window is keyed by **(`GitTarget`, author, attribution outcome)**. A new key can move in two
directions, and they are not equally open:

- **Coarser**, so one window holds more than today. Merging two authors is ruled out by the one
  author per commit rule; only dropping a key that is not the author is possible.
- **Finer**, so one author's writes split into several windows by something about the write.

| Key | Direction | What it would give | Verdict |
| --- | --- | --- | --- |
| Author | (today) | One commit per person | Keep; the floor everything else stands on |
| `GitTarget` | Drop for the branch, coarser | One person's change across two folders of one branch is one commit | Follows from [statement 3](#3-one-queue-per-branch-and-the-branch-is-the-unit-of-a-commit); [G3](#g3-one-save-across-gittargets) |
| Explicit change set | Finer | A client says which writes belong to which save, so two tabs or two tasks of one person stay apart, and a save is exactly its edits | The most valuable new key; needs a carrier ([below](#an-explicit-change-set)) |
| Application or owner (`app.kubernetes.io/part-of`, an Argo CD `Application`, a Flux `Kustomization`) | Finer | One person touching two apps gets a commit per app | Useful for reverts, but the label is often absent and the key must not change mid-window; later, and opt-in |
| Session or credential | Finer | Two terminals of one person stay apart | Weak: people do not think in credentials; an explicit change set covers the need better |
| Namespace | Finer | A commit per namespace | Little value on its own; a person who changed two namespaces at once meant one change |
| Kind | Finer | A commit per kind | No persona asks for it; it splits a Deployment from its ConfigMap, which belong together |
| Time only | Coarser, drops author | Fewer commits | Ruled out: loses attribution |

### An explicit change set

A save today attaches to whatever its author's window holds when it arrives. The design page says
the limit plainly: "nothing proves a save holds every edit its author meant", and "this save is
exactly these edits" needs explicit membership and a completion signal. An explicit change set is
that membership, and it is also a grouping key: two change sets of one author are two windows.

The membership can be stated in two directions:

- **A save lists its writes**, by audit ID (gitops-api ask #45) or as objects with their
  `resourceVersion`s. One entry in the queue then refers to other entries, and the worker has to
  join them: a no-op write has a fact but no watch event, a version can be skipped by a list of the
  type, and the save can arrive before or after what it names.
- **Each write says which change it belongs to.** Every entry carries its own grouping value, and
  grouping is a plain key, like the author today. This is the direction
  [the design below](#saving-a-change-key-on-every-write) takes.

The window never opens on the save: only writes open a window
([commit-timing-surface.md](../design/commit-timing-surface.md)).

## Saving: a change key on every write

Status: **direction decided (2026-11-30), details open.** Grouping lives on the writes. Each write
carries what it belongs to, and no queue entry refers to other entries. This section designs saving
from that rule and the three design statements, and then checks it against every gitops-api ask.

### What a save can promise

A commit holds whole objects ([statement 2](#2-the-api-is-the-source-of-truth)), so the version of
an object a save commits holds every edit made to it before that version, and an edit made to it
afterwards cannot be held back. No design makes a save exactly its edits. Grouping can give:

1. **A boundary:** writes that belong to another change, or to none, stay out of the commit, unless
   they changed an object the change holds.
2. **A message that belongs to the change**, not to whatever window happened to be open.
3. **An account:** every commit says which writes it holds (the trailers below), so a write that
   missed its change is visible instead of silent.

### The model

- **A change key.** A write may carry a change key, an opaque string the client chooses. A write
  carries it on the request itself (see [carriers](#how-a-key-travels)), so it reaches the queue
  inside the write's own entry, joined from the audit fact like the author.
- **The window key gains it.** A window is keyed by branch, author, attribution outcome and change
  key ([statement 3](#3-one-queue-per-branch-and-the-branch-is-the-unit-of-a-commit) for the branch).
  A write with no key behaves as today: it joins its author's keyless window.
- **Matching is author plus key.** A key copied by someone else is their own change, so nobody can
  join, stall or take another person's change by sending its key.
- **Only writes open a window**, as today. The first write with a new key opens its window;
  nothing else does.
- **The message comes with the change.** Either every write carries it (a reason on the write), or
  a `CommitRequest` names the key and gives the message and the timers. A save that names a key
  attaches to that change's window, whenever it arrives: before the first write (it waits for the
  window, as `attach: Next` does today) or after the last. Without either, the commit gets the
  generated message.
- **A change closes on its own timers.** Only writes with its key restart its idle timer, so a long
  idle timeout costs that change's own latency and nobody else's. The flush, `path_conflict` and
  the other close reasons keep their meaning.
- **A change can span targets.** With windows per branch, one key across two folders of one branch
  is one commit ([G3](#g3-one-save-across-gittargets)).

Every decision is a function of the worker's state and the next entry: the key and the message
travel in the write's entry, and the save is an entry that names a key. That is statement 1 with no
join between entries.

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

### Rules where changes meet

| Situation | Rule | Why |
| --- | --- | --- |
| The change's author writes an object the change holds, without the key | The write joins the change (decided 2026-11-30) | Its content is in the object's version anyway; the trailers list it |
| The author writes, under another key, an object this change holds | The earlier change closes first (`path_conflict`), and the save reports the split | Two changes of one author on one object are two people for ordering purposes |
| Another author writes an object the change holds | As today: `path_conflict`, reported on the save | Unchanged |
| A write with the key arrives after its change closed | It opens a new window with the same key; the save reports a second commit | Only writes open windows; the key is not a lock |
| Two writes with one key carry different messages | Open question | The sentence-as-key carrier avoids it by construction |

### How a keyed write can still miss its change

With grouping on the writes, the misses that are left are the ones where the key never reaches the
queue:

| Case | What happens | How it shows |
| --- | --- | --- |
| The write's audit event was dropped, or came after the grace window | It arrives with no author and no key, and lands in the unattributed window | Its `Audit-ID` is in no commit's trailers |
| A list of the type skipped the version | The later version arrives, under the later writer | The trailers name the later write |
| The client sent no key (a `kubectl delete`, a forgotten header) | It joins the author's keyless window, or the change, when it touches an object the change holds | Trailers |

A no-op write needs nothing: it changes no file, so there is nothing to group.

### Commit trailers

Decided (2026-11-30): **on by default**, and a `GitTarget` field can turn them off. Each commit ends
with one `Audit-ID` line per write whose version it holds, a `Change` line with the key when it has
one, and a `Commit-Request` line with the request's UID when a save gave the message, with a cap and
a count of the lines left out. They make the account above readable by anyone with the repository,
long after the facts expire.

### The asks, checked against the design

| Ask or workaround | Under this design |
| --- | --- |
| #45, a save lists its writes by audit ID | Replaced: the writes carry the key in their `Audit-ID`, and the save names the key |
| #46, trailers | Built as part of it, on by default |
| #48, a reason on the write | One carrier of the key, and the message source for clients that cannot create a save |
| Their editor waits about 1 s for the save to register before writing | Not needed: the writes open the change's window, and the save attaches by key whenever it arrives |
| `attach: Next`, to keep stray writes out | Not needed for keyed writes: a write without the key stays out unless it touches an object the change holds |
| A 500 ms `idleTimeout` | Can be as long as the client likes: only the change's own writes keep it open |
| One save at a time per author (`SaveInProgress`) | Two keys are two windows: two saves of one author run side by side on different objects |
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
| Entering the queue | `Attach` on the branch FIFO, sent by the controller | Stays; the entry records the request's UID, author and timing policy, as `CommitRequested` in the event model |
| Attach, refusal, no window | Decided by the worker (`SaveInProgress`, `NoOpenWindow`, `WindowMismatch`) | Stays, recorded as a decision with the window ID it is about |
| Timers (`attachTimeout`, `idleTimeout`, `maxDuration`) | In-memory timers on the worker's clock | Absolute deadlines recorded at registration; a firing is an entry, ordered against the writes around it |
| Withdrawal past the controller's safety window | A `Withdraw` command; the worker decides whether it is still possible | Stays: it is already a command the worker answers |
| A window closed early | The `Ready` message says why (`path_conflict`, `unproven_footprint`, ...) | Stays: the close reason is a recorded decision, projected into the message |
| `Committed`, with branch and commit | Polled by the controller from an outcome the worker keeps 15 minutes (`commitRequestOutcomeTTL`) | A recorded decision, made once the push result is an entry; status is projected from it and retried from it, never decided again |
| A redelivered request (relist, restart, #490 and #495) | The controller serves a finished request from the delivered object, so it does not ask the worker again | The command's UID finds its recorded decision; the same answer comes back however often it is delivered |

Three implications reach the API, and each is a decision for later:

1. **A save names a change key.** Statement 1 makes the arrival-order problem reproducible, not
   solved, while saves attach by time. With a key on every write
   ([saving: a change key on every write](#saving-a-change-key-on-every-write)), the save attaches to
   its change whenever it arrives, and the order stops mattering.
2. **A save can name its branch.** Statement 3 keys windows by branch; a save's command then names a
   branch, or several targets, instead of one `spec.gitTargetRef` (G3).
3. **Status can name the decision.** A `status` field with the window ID, unique for the life of
   the worker, lets a person match their save to the log lines and the commit, which is statement 1
   made visible to the user. The `Commit-Request` trailer does the same from the commit's side.

What does not change: a save still only attaches, and never opens a window
([commit-timing-surface.md](../design/commit-timing-surface.md)). Opening a window on a save would
make a window without writes, and the history would hold a decision nothing in the cluster caused.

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

### G2: kustomize layouts

Anything under a kustomization stays serial, because a new file registers in a
`kustomization.yaml`, a generator input can feed several objects, and a patch can target a
document. The render oracle already guards the content; what is missing is a proof of
independence at arrival. Updates of a document in a plain resource file under a kustomization, with
no patch naming it, are the cheap first case. After G1, because the same per-document check carries
over.

### G3: one save across GitTargets

A person who changes two folders of one branch in one save gets two commits, and two people who
each edit a different target of one branch split each other, because any write of another target
closes every open window (`other_target`). [Statement 3](#3-one-queue-per-branch-and-the-branch-is-the-unit-of-a-commit)
says the window belongs to the branch. The work:

- key windows by branch, author and attribution outcome, and drop `other_target`; footprints of
  different targets are disjoint by the folder overlap rule, so the proof needs nothing new;
- choose the rules in the per-target settings table under statement 3: timers, message template,
  write gates;
- let a save name its branch, or a list of targets, with the `allowedCommitRequests` grant checked
  for each.

Different authors in different targets is the cheaper half: it needs only dropping `other_target`
when the authors differ, and none of the per-target rules, because each window still holds one
target. It could ship first.

### G4: one object, different fields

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

A Git push closes every window without a save attached. The apply hold (part 2 of
[window-field-ownership-and-apply-hold.md](../design/window-field-ownership-and-apply-hold.md)) is
the proposal; `git_commit_windows_total` with `close_reason="foreign_commit"` says whether it is
worth its latency.

## Open questions

1. Is the trade in [the trade concurrency makes](#the-trade-concurrency-makes) the right default for
   every `GitTarget`, or does a repository that bisects need a way to ask for one timeline (a single
   window per branch)?
2. For the change key: when two writes of one key carry different messages, which wins, or does
   the change split? Does the keyless, time-based attach stay for clients that cannot send a key,
   or is it retired once keys exist? What syntax does a key take inside `Audit-ID`?
3. Which of the inputs outside the queue moves in first? Deadlines are the cheapest and remove the
   most reads of the clock; configuration changes need an effective point the event model has not
   fixed yet.
4. For G1, is document order inside a shared file allowed to follow close order, or must a create
   keep arrival order?
5. When the grouping question moves up to branches (review-first flows), does the same key (author,
   or change set) decide the branch, or something the cluster declares, such as the namespace of a
   test environment?
