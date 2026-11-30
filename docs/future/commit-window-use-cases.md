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

Where the membership could come from, each with its cost:

- **The save names its objects**, with their `resourceVersion`s. Checkable by equality, but a
  version exists only after the write, so a client cannot file the save first; a no-op apply
  answers with the previous writer's version.
- **The save names its writes by audit ID** (gitops-api ask #45). A client that controls its HTTP
  requests sends an `Audit-ID` header, and kube-apiserver takes a client-sent value as the event's
  own `auditID`; gitops-api measured it through kcp's front-proxy, and our facts already store it
  (`AuthorFact.AuditID`, which the join does not read yet). Known before the write, but not unique:
  any client can send any string.
- **The write carries a reason** (gitops-api ask #48): an annotation that a
  `ValidatingAdmissionPolicy` copies into the write's audit annotations, so `kubectl` can use it.
  The sentence is the key; it gives no list, so no completion signal.
- **The window opens on the save.** Ruled out by the decided principle that only writes open a
  window ([commit-timing-surface.md](../design/commit-timing-surface.md)).

None of them can make a save exactly its edits.
[Saving: what a change set can promise](#saving-what-a-change-set-can-promise) works out why, and
what a save can promise instead.

## Saving: what a change set can promise

A save cannot promise "exactly these edits". A commit holds whole objects
([statement 2](#2-the-api-is-the-source-of-truth)), so the version of an object a save commits
holds every edit made to it before that version, named or not, and an edit made to it afterwards
cannot be held back. Naming writes can give three things, and no more:

1. **A completion signal:** the save knows when every write it named has reached the queue, instead
   of guessing with an idle timer.
2. **A start boundary:** the author's writes to other objects that the save did not name stay out,
   which `attach: Next` only approximates.
3. **An account:** every named write ends with an outcome the client can read, so a write that
   missed the save is visible instead of silent.

### How a named write misses its save

Each case below happens with a running reverser and no restart. "Lands" is where the write's
content ends up in Git.

| Case | What the queue sees | Where the content lands |
| --- | --- | --- |
| The write failed (a 4xx) | Nothing: no fact, no event | Nowhere; nothing changed |
| A no-op write | A fact, but no watch event, and facts do not reach the branch queue | Nowhere; nothing changed |
| Its audit event was dropped, or came after the grace window | An event with no author and no audit ID | In the unattributed window's commit, under no one's name |
| A watch gap: the type was listed again, and only a later version arrived | A later version, joined to the later writer's fact | In whichever window holds the later version, credited to its writer |
| The author wrote the object again without naming it, before or between named writes | The unnamed version, then the named one | In the save's commit: the named version contains the unnamed edit |
| Another author wrote the object in between | Their write, which closes the save's window (`path_conflict`) | Split: the save's first commit holds the earlier version, and the rest commits after theirs |
| The write was sent before the save registered | An event the worker put in an ordinary window before it knew the ID | In that window's commit, with a generated message |
| Two open saves of one author name the same ID | One event, two claims | Ambiguous, unless the rules refuse the second save |

So a save can miss edits it named and hold edits it did not, and neither can be prevented: the
content is the cluster's, and the cluster does not know about saves. What the design can do is
make every such case visible.

### Coping: account, never promise

If named writes are built, these rules keep them honest:

- **Every named ID ends with one outcome**, in the save's status, each derived from queue entries
  (statement 1):
  - `Committed`: its version is in the save's commit;
  - `CommittedElsewhere`: its version went into another commit, named by hash (a split, or a write
    sent before the save registered);
  - `Unchanged`: the write changed nothing (needs facts without an event to enter the queue);
  - `NotObserved`: no event with that ID reached the queue before the save's deadline, with what
    the worker knows (no fact at all, an unattributed event, a list of the type in between).
- **A save holds objects, not edits.** A write of the save's author to an object the save holds
  joins the save, named or not, because its content cannot be held back anyway. The commit says so:
  its `Audit-ID` trailers (#46) list every write whose version it holds, named or not.
- **The deadline still bounds the save.** Membership can end a save early, never keep it open past
  its `maxDuration`.
- **Matching is author plus ID**, never the ID alone, so nobody can stall or take another person's
  save with a copied ID (gitops-api's rule 2).
- **An ID belongs to one open save of its author.** A second save naming an ID an open save holds is
  refused.

Under these rules the answer to "it could skip edits" is: yes, and the save says which, and the
commit says what it holds.

### Options, compared

| Option | Completion | Start boundary | Account | Cost |
| --- | --- | --- | --- | --- |
| Trailers only (#46), today's timers | No: timers | `attach: Next` | Per commit: the trailers say which writes a commit holds, and a client can check its own IDs | Small: the audit ID joins the event, plus trailers |
| Named audit IDs (#45), with the rules above | When every ID has an outcome | By naming | Per save, per ID | Medium: a window per change set, facts without an event in the queue, the outcome per ID in status |
| Named objects with `resourceVersion` | By equality | By naming | Per save | Medium, and a client cannot file the save first |
| A reason on the write (#48) | No: timers | By sentence | Per commit | Small in the reverser, plus an admission policy; waits on gitops-api's kcp spike |

**Recommended order:** trailers first. They are decided (on by default, 2026-11-30), they serve every
commit, and they turn the open question into a measurement: with `Audit-ID` trailers, gitops-api's
editor can check after each save which of its IDs landed in the save's commit, which in another,
and which in none. If that shows saves missing or sweeping writes often, build named audit IDs with
the rules above, scoped to completion and account. If it shows they rarely do, the timers are good
enough and #45 is not worth its cost.

### Decided

- **Commit trailers are on by default** (2026-11-30): one `Audit-ID` line per write whose version a
  commit holds, a `Commit-Request` line with the request's UID when a save gave the message, and a
  cap with a count of the lines left out. A `GitTarget` field can turn them off.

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

1. **Membership becomes checkable, not guaranteed.** Statement 1 makes the arrival-order problem
   reproducible, not solved: a save processed before its writes still misses them. Naming writes
   makes membership something the queue can check, and
   [saving: what a change set can promise](#saving-what-a-change-set-can-promise) works out what
   that can and cannot give.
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
2. After the trailers, are named writes worth building? The measurement in
   [options, compared](#options-compared) decides it. If they are: does a write of the save's
   author to an object the save holds join the save (the rule above), or close it? And does a write
   sent before the save registers stay `CommittedElsewhere`, or may the save take the window holding
   it?
3. Which of the inputs outside the queue moves in first? Deadlines are the cheapest and remove the
   most reads of the clock; configuration changes need an effective point the event model has not
   fixed yet. Named writes add one: facts with no watch event, for `Unchanged`.
4. For G1, is document order inside a shared file allowed to follow close order, or must a create
   keep arrival order?
5. When the grouping question moves up to branches (review-first flows), does the same key (author,
   or change set) decide the branch, or something the cluster declares, such as the namespace of a
   test environment?
