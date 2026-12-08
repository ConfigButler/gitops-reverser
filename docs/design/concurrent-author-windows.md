# Design: one commit window per author, open at the same time

Status: **built and ready to release.** Stages 1 to 3 are built (`internal/git/window_set.go`,
`window_admission.go`), stage 4 was decided against, and stage 5 is proposed. Which windows may stay
open side by side is no longer decided by the footprints this page describes: the dependency graph
decides it, from each window's plan (`window_touch.go`, step 3 of
[the dependency graph in production](../future/dependency-graph-in-production.md#step-3-window-admission-from-the-graph)).
Two windows stay apart unless one reaches what the other changes or reads. The close reasons are
`path_conflict`, `reaches` and `reach_unknown`, and a commit is checked against its window's plan
(`plan_fallback`). The rules below about revisions, close triggers, commit order and saves stand. Stage 2
is on with no startup flag, so stage 3 gated the release; its last part, the outage e2e spec, passed in
CI on PR #476. [How it is proven](#how-it-is-proven) lists the tests. Raised by
gitops-api's review of the source-side save (PR #456):
with saves created straight from a browser, a second person's edit splits the first person's change
into two commits. This page sets out the change that fixes that, the rules it must keep, how to test
it, and the stages to ship it in.

It splits authors by **destination**: two people editing different objects in different files get
one commit each. Two follow-ups that go further (splitting one object by field, and letting an
incoming Git commit leave windows open) carry different correctness risks (and the first reopens the decided
[field-ownership spec](../spec/manifestedit-field-ownership-spike.md)), so they live on their own
page, [window-field-ownership-and-apply-hold.md](window-field-ownership-and-apply-hold.md).
Neither is needed for the benefit this page delivers.

## The problem

Before stage 2, a branch worker held **one** open commit window at a time (`branchWorkerEventLoop.openWindow`). A
window belongs to one author on one `GitTarget`, and a write that is anyone else's cannot join it
(`openWindow.canAppend`). It closes the window first, with close reason `identity_change`, and opens
its own.

```mermaid
sequenceDiagram
    participant A as Alice
    participant B as Bob
    participant W as Branch worker
    A->>W: edit cm/a
    Note over W: window 1 opens (Alice)
    B->>W: edit cm/b
    Note over W: window 1 closes (identity_change)
    Note over W: commit 1 by Alice: cm/a, generated message
    Note over W: window 2 opens (Bob)
    A->>W: edit cm/c
    Note over W: window 2 closes (identity_change)
    Note over W: commit 2 by Bob: cm/b, generated message
    Note over W: window 3 opens (Alice)
    A->>W: CommitRequest "fix(shop): cart limit"
    Note over W: the request attaches to window 3
    Note over W: window 3 closes on its timers
    Note over W: commit 3 by Alice: cm/c, her message
```

Alice's change is three files and one save. Git gets two commits for her: `cm/a` under the generated
message, `cm/c` under hers. Nothing fails; the history is wrong about what belongs together.

gitops-api avoids it today by serializing every save and its edits behind one lock in its server
(`commitGate`). A client that creates `CommitRequest`s on a source cluster from the browser has no
such lock, so the split comes back.

What this page delivers is **commit grouping**: when different authors edit files it can prove
independent, each gets a commit of their own. It is not a transaction. A save still collects the
writes that reach its author's window before its timers close it; events and the save arrive
independently, so a deadline can still split a save, and nothing proves a save holds every edit its
author meant. A footprint proves that two windows change different files, not that two objects in
those files are consistent with each other. "This save is exactly these edits" needs explicit
membership and a completion signal, which longer timers cannot give.

Two saves by **one** author on one `GitTarget` are a different problem, and it is already handled.
A window carries one message, so the second save is refused with `SaveInProgress` while the first
still waits for a window or collects one. That stays true under this proposal, which changes only
how different authors interleave.

## The proposal

Keep a window per **(GitTarget, author, attribution class)** instead of one per worker. A write joins
the open window with its identity, or opens one. Writes by others no longer close it, **when the
worker can prove the two writes land in different places in Git** (see
[conflict footprint](#a-write-has-a-conflict-footprint)). Each window keeps its own timers, its own
attached request and its own message. Commits stay whole-object writes, as today.

```mermaid
sequenceDiagram
    participant A as Alice
    participant B as Bob
    participant W as Branch worker
    Note over W: cm/a, cm/b and cm/c each sit alone in their own file
    A->>W: edit cm/a
    Note over W: Alice's window opens, footprint {cm/a}
    B->>W: edit cm/b
    Note over W: footprint {cm/b} is disjoint from {cm/a}
    Note over W: Bob's window opens, Alice's stays open
    A->>W: edit cm/c
    Note over W: joins Alice's window, footprint {cm/a, cm/c}
    A->>W: CommitRequest "fix(shop): cart limit"
    Note over W: the request attaches to Alice's window
    Note over W: Bob's window closes (idle_timeout)
    Note over W: commit 1 by Bob: cm/b, generated message
    Note over W: Alice's window closes on the request's timers
    Note over W: commit 2 by Alice: cm/a and cm/c, her message
```

Writes that name no author keep sharing one window, as today: they have no author to tell apart.

The loop itself does not change shape: one event-loop goroutine, and the ordered pending-write
pipeline after it. Closing a window still produces one pending write; only the number of windows
that can be open in front of the pipeline changes.

## What has to stay true

### A write has a conflict footprint

Today the single window gives a simple guarantee: commits land in the order their writes arrived,
so the last write to a file is the one Git ends with. With several open windows, that breaks unless
something keeps it:

1. Alice edits `cm/x` (her window).
2. Bob edits `cm/x` after her (his window).
3. Bob's window closes first, then Alice's: Git ends with Alice's **older** `cm/x`.

**Rule: a write whose footprint is not proven disjoint from every other open window's closes those
windows first.** Bob's edit of `cm/x` closes Alice's window, so her commit lands before his. The
close reason is new, `path_conflict`.

The footprint is **the set of Git files a write may change**. It is a different thing from the key a
window coalesces events by, and the two must stay separate:

- **The coalescing key** is `windowPathKey`: the `GitTarget`'s path joined with the file name
  `generateFilePath` would give the object (`internal/git/open_window.go`). It is a per-object key,
  and it stays exactly that. Replacing it with a physical file name would be wrong in the other
  direction: several objects in one YAML file would then replace each other in `pathToEvent`.
- **The footprint** is where the write lands, which the generated name only guesses. The write plan
  (`planEventsToWorktree`, `writeBatch`) resolves the destination when the window is committed:
  an existing document wherever it already lives, a file shared with other objects, a generator
  source such as a `configMapGenerator` literal in `kustomization.yaml`, and the files a removal
  touches.

The footprint has to be known when a write **arrives**, before any plan has run, so the first
release proves independence only where it is cheap and certain, and serializes everywhere else.
A write is **proven independent** only when all of these hold:

- the `GitTarget` folder that holds the object is governed by no kustomization, and `useKustomize`
  is off, so the write registers nothing in a `kustomization.yaml` and creates none (a new file is
  always added to the kustomization governing it, and `useKustomize` creates one on the first new
  document);
- an object with a document already is written where that document lives, at any path; a new
  object's destination is the built-in path, with no `placement.byType` or `placement.default`
  template for its type: a template can bundle several objects into one file (`all.yaml`);
- the destination file holds only this object's document, or does not exist yet. The built-in
  path has no API version, so two versions of one object share a file: they count as one object.

| Write | Footprint | Can open a window beside others |
| --- | --- | --- |
| Update or delete, proven independent, of a document the index places alone in its own file | that file | yes |
| Create, proven independent, with no document for the object yet | the built-in path | yes, unless another open window's footprint holds that path |
| An object in a file with other documents | unknown | no |
| A create or delete that registers or unregisters a file in a kustomization, or creates one | unknown | no |
| A create under a placement template | unknown | no |
| An object under a kustomization, a generator source, or any layout the worker renders | unknown | no |
| An object the index cannot place | unknown | no |

"No" closes every other open window of the same `GitTarget` first, reported as
`unproven_footprint` (`identity_change` before the split into precise reasons). The rule never
guesses inside a folder: unknown overlaps every file of it. Shared files and kustomize layouts are
the obvious next candidates once the base change is measured; each needs its own proof.

### An unknown footprint is bounded by its folder

Every file a `GitTarget`'s commit changes is inside its folder: the write plan refuses a write that
escapes `spec.path` (`pathScopePrecondition`), the bootstrap files and `.sops.yaml` land in it, and
a write that changes nothing takes back the bootstrap files it staged, since the index is shared by
every `GitTarget` of the branch and they would otherwise ride the next commit. So an unknown
footprint is "any file inside this folder", and it overlaps another window's footprint only when
that one has a file in the folder, or is unknown in a folder that nests with it. Two `GitTarget`s of
a branch never nest (the GitTarget controller refuses equal or nested paths), so their windows stay
open side by side whatever their layouts. The worker does not rely on that refusal: the overlap
compares folders, and a nested pair, in the moment before the controller refuses the later one,
overlaps and stays serial.

A few causes reach outside the folder, and stay unknown everywhere, overlapping every window of the
branch. What the folder reads is decided first, before any cause inside it: an overlay over a base
another `GitTarget` owns depends on that target's windows even when its placement settings or a
missing bootstrap file would make its own writes unknown anyway. Were it scoped to its folder, the
overlay's window could collect beside the base's, its last edit could match the base Git still holds
and be dropped as a no-op, and the base's commit, landing after, would show through the overlay.

| Cause | Why it is not bounded by the folder |
| --- | --- |
| The folder reads files outside `spec.path` (a kustomize base, a `configMapGenerator` input) | what it renders depends on another folder's files |
| The `GitTarget` cannot be read or resolved | its folder is not known |
| The repository is not checked out | nothing says what the first checkout holds |
| The folder cannot be scanned | it may read anything |
| The checkout does not hold every decided write yet, and the `GitTarget`'s last index is of another generation, a reset ago, or reached outside | nothing current says the folder stays inside |

Every other cause is about where in the folder a write lands, and is unknown inside it:
`placement.useKustomize`, `placement.default`, a `placement.byType` template, a bootstrap file not
in Git yet, a `configMapGenerator` fed from the folder, a kustomization the writer does not model, a
field patch, an encrypted type, a document under a kustomization or in a shared file, a new document
at a taken path. The check before a commit holds such a window to its folder: a commit that changes
a file outside it is refused, as for a proven footprint.

### A footprint proof is tied to a revision

A proof is made against the worker's placement index, and the index changes under open windows:
the worker's own commits add and remove files, a replay onto a foreign commit brings in another
tree, and a `GitTarget` spec change (placement templates, `useKustomize`) changes where a create
goes. A proof that was true at arrival can be false when the window is committed.

So every footprint records the **revision** it was proven against: the tree the index was built
from, plus the `GitTarget` generation. The invariant:

> A write may join or open a window beside others only while every open window's footprint is
> proven against the current revision.

When the revision changes (an own commit, a replay, a fetched foreign commit), the worker
recomputes every open window's footprint against the new index **before** the next write is
admitted beside others. A footprint that now overlaps another window's closes the windows involved,
oldest first, with `path_conflict`, or `unproven_footprint` when an unknown one is involved.

A `GitTarget` spec change is not decided at admission: it is an event of its own. The `GitTarget`
reconcile sends the worker each new spec (generation and UID) onto the same queue as the writes,
before any of its gates can stop it, and the worker closes every open window of that `GitTarget`
that opened under another spec, with `target_changed`, whether or not another window is open beside
it. Writes queued before the change still join the closing window; writes after it open a new one.
The other targets' windows stay open. Admission only proves the windows again against the new spec,
like any other revision change.

The change ends collection; it does not snapshot configuration. The closed window is committed
under the `GitTarget`'s configuration when its commit is planned, the new one, refusals and
suspension included, as every window is. A new object's file follows the new placement.

A last check runs at materialization, **before the commit**: every path the write's commit would
change must be inside the window's footprint, or inside its folder for a footprint unknown there.
That is the whole batch's changed files; `writeBatch.touched` covers one event at a time and is not
enough. A write that changes more is a
footprint bug, and committing it could put an older value over a newer one, so the worker refuses
it: it undoes the worktree, fails the window's save with the paths in its message, falls back to
one window for the rest of its life, and asks a resync of the `GitTarget`, which brings Git back to
the cluster without depending on the order of the windows. The reference model treats it as a test
failure.

### Every close trigger keeps its exceptions

Today's close triggers are about the branch, not about one author. They do not all close
unconditionally, and the first release must keep each exception. In particular, a window carrying
a `CommitRequest` is protected from two of them, and a blanket "close everything" would let an
unrelated push split a save that is protected today.

| Trigger | Which windows close | Exception that stays |
| --- | --- | --- |
| `foreign_commit` (`closeWindowForPushHint`) | every window **without** an attached `CommitRequest`, on a branch where a `GitTarget` names an applier | a window carrying a request stays open for its save; a branch with no applier closes nothing |
| `apply_due` (`flushed`) | every window, when the flush begins and takes the flush mark | the flush does not begin while any request is registered (`writeBusy`) |
| `resync_before_apply` | every window of the resynced `GitTarget`; a window of another `GitTarget` when it depends on the resynced folder or what its builds read, in either direction; every window when the checkout does not hold every decided write | none |
| `shutdown` | every window | none |
| `buffer_limit` | every window | none |
| `path_conflict` | the windows that change an object, a document or a file the new write changes | none |
| `reaches` | the windows whose change reaches what the new write changes or reads, or that the write's change reaches | none |
| `reach_unknown` | the windows the graph cannot tell apart from the new write | none |
| `plan_fallback` | every window but the newest, when a commit that differs from its window's plan makes the worker hold one window at a time | none |
| `target_changed` | every window of a `GitTarget` opened under an older spec, when its reconcile reports the new one | none |
| `single_window` | every other window, once the worker holds one window at a time | none |
| `idle_timeout`, `max_duration`, `attach_next` | that window only | none |

Why the first two exist matters for every later change to them:

- **`foreign_commit` is how a busy branch learns about a push.** A push notice is a hint, and with a
  window open the worker reads nothing from the remote first (the refresher skips a busy branch,
  `noteBusyPushNotice`). Closing the windows and publishing is what discovers the move: the push is
  rejected, the worker fetches and replays onto the foreign commit, and an apply becomes due. Without
  the close, the push would be found only when a window closed on its own timers. That matters only
  for the apply: Git takes the replay whenever the window publishes, and its commit still says what
  the cluster runs. So a branch where no `GitTarget` names an applier keeps its windows open on a
  push notice, and a push to one folder does not split the commits of people editing in others.
- **`apply_due` is the flush** ([S1 in applier-echoes.md](applier-echoes.md#s1-flush-then-apply)).
  It closes the windows, takes the flush mark, and publishes every write up to the mark. An edit
  decided after the mark does not hold the apply back: the applier's apply window records it, so an
  apply that overwrites it is withheld and repaired. That replaced the old "quiet branch" wait, which
  starved the apply for as long as someone kept editing. Several windows must not bring that wait
  back.

**Order:** when one trigger closes several windows, they close in opening order, oldest first. Two
windows opened in the same wake are ordered by a sequence number taken when each opened, never by
map iteration or by time, so the order is deterministic and testable.

### Commit order is close order

Commits land in the order their windows close, not the order their first writes arrived. With Alice
open since 10:00 and Bob since 10:01, Bob's commit can come first. Together with the footprint rule
above, no file ever goes back in time, but `git log` no longer reads as one timeline of edits. That
is the point of the change, and `docs/configuration.md` says so.

### Saves

- A save attaches to the open window of its identity, by lookup instead of comparison with the one
  window. `matchesWindow` keeps its rules.
- `WindowMismatch` loses most of its meaning: it said "only another author's window was open", and
  with a window per author another author's window no longer stands in a save's way. A save that
  finds no window of its own reports `NoWindow`.
- `SaveInProgress` is unchanged: it is already per author and `GitTarget`.
- Each request settles exactly once, whichever trigger closes its window.

### The window decisions have specific names

Concurrent windows do not depend on persistence: they keep explicit identities, deadlines and
decision reasons, and leave how a restart recovers them to the
[event model](branch-worker-event-model.md#commands-facts-and-effects) and the HA plan. Each decision
gets a specific name, used in log lines, close reasons and the reference model. A log line carries
the branch with the window ID, since the ID resets with the worker; the ID is never a metric label.

| Decision | Logged with | When |
| --- | --- | --- |
| `WindowOpened` | window ID, author, `GitTarget`, footprint, revision, opening time | a write opens a window |
| `WriteJoinedWindow` | window ID, the write, the footprint after it | a write joins an open window |
| `FootprintReproved` | window ID, new revision, the footprint or unknown | the revision changes under an open window |
| `WindowClosed` | window ID, close reason, the writes it holds | a window closes |
| `SingleWindowFallback` | the paths a plan touched outside its footprint | the materialization check fails |

The window ID is the opening sequence number, unique for the life of one worker. Deadlines follow
from the opening time, the latest write and the timers.

## How to test it: a reference model

"Git equals the cluster at the end" is too weak a check for this change. A later write can repair a
temporary revert or a wrongly credited commit, so the end state looks right while the history was
wrong in between. And it is the wrong check in places: an incoming Git edit that is not applied yet
is supposed to survive in Git, and a no-op edit is supposed to produce no commit.

So the test is a **reference model**: a small, independent implementation of the rules on this page,
fed the same random sequence of inputs as the worker, with the worker's output checked against it.

**Inputs:** accepted writes (with author, `GitTarget`, object, footprint), deletes and recreates,
undos (a write that puts back an earlier value), no-op writes, saves (including `attach_next` and a
zero `maxDuration`), foreign commits, `GitTarget` spec changes, applies, resyncs, failed
publications and replays, buffer pressure, shutdown, and clock steps from a controllable clock.

**Checked on every commit the worker makes:**

- its author and message are the ones the model says the closing window has;
- the files it changes are inside that window's footprint, proven against the revision current when
  it was committed;
- **an older accepted write never lands after a newer conflicting one.** Two writes conflict when
  their footprints overlap; acceptance order is the order the worker accepted them. The check is
  about the order of writes, never about content: an undo that puts back an earlier value is a newer
  write, and it is correct for Git to end with that value;
- a save's request settles exactly once, with the outcome the model expects.

**Checked after every step, not only at the end:** the retained-byte charge equals the model's
expected charge for what is open and pending at that moment. A charge that is right at the end can
still have been too low in between, and an undercharge lets the worker pass its cap.

**Checked when the worker is drained:** Git's tree is the model's tree, and the retained-byte
charge is zero.

The model and the controllable clock come **first**, in stage 1, while the worker still has one
window, so they are proven against today's behavior before they are used to judge the new one.

## Stages

Stages 1, 2 and 3 are built; stage 4 was decided against, and stage 5 is proposed. Stage 3 gated the
release, because stage 2 shipped without a flag.

1. **Built. Extract window management without changing behavior.** Move the window bookkeeping
   (`openWindow`, its timers, attach and finalize) behind one type that holds a set of windows, with
   one window allowed. Add the controllable clock, the opening sequence number, and the reference
   model. Every existing test passes unchanged.
2. **Built. Allow several windows for proven-independent destinations.** Writes keep whole-object commits
   and apply behavior stays as it is. Writes of another `GitTarget` kept closing other windows
   (`other_target`) until G3 bounded an unknown footprint by its folder (see
   [An unknown footprint is bounded by its folder](#an-unknown-footprint-is-bounded-by-its-folder)),
   and every layout in the footprint table's "no" rows stays serial within its folder.
3. **Built. Test the failure boundaries.** Both close orders,
   conflicting writes, delete and recreate, `attach_next`, zero-duration windows, resync, shutdown,
   failed publication and replay, and buffer pressure, each against the reference model, which
   keeps work pending across failed pushes and retries. See [What stage 3 built](#what-stage-3-built).
4. **Decided against (2026-10-28): no startup flag.** Stage 2 is always on, so stage 3's tests gate
   the release instead of a default-off rollout. What the flag's measurement period was for is read
   from the metrics: `git_commit_windows_open` shows windows open side by side,
   `git_commit_windows_single` a worker that fell back to one at a time, and
   `git_commit_windows_total` by `close_reason` the forced splits (`path_conflict`,
   `unproven_footprint`, `target_changed`, `single_window`, `footprint_fallback`). Memory is not
   measured yet: the retained-byte budget charges windows and pending writes, but not the footprint
   indexes, the accepted versions or the withheld-field records.
5. **Proposed. Reconsider the follow-ups** in
   [window-field-ownership-and-apply-hold.md](window-field-ownership-and-apply-hold.md), using those
   measurements. Field ownership and the apply hold are separate changes, each with its own
   state-machine review.

### What stage 2 built

The rules above, with these choices where the page left room:

- **A window is proven once it has company.** A window that never sat beside another has no
  footprint ("unproven") and its commit is not checked; proving costs a scan of the folder per
  revision, and a lone window needs no proof. From the first write admitted beside it, a window's
  footprint covers every write it collects.
- **The proof also needs the folder's bootstrap files committed**, the checkout to hold every decided
  write, a whole object (not a field patch) and a type that is not encrypted. Anything else is
  unknown. The revision is the count of the worker's resets and own commits, with the generation.
- **The check before the commit uses a proof of the commit's own tree.** The windows a write's
  admission closes commit before it and can move what it changes (a delete committed first turns
  its update into a create), so the decided write is proven again once the checkout holds every
  write before it. After a reset or a `GitTarget` change the proof is of another tree, and the
  commit is not checked. A refusal fails the write as terminal: the worktree is undone, its save
  fails with the paths, the worker logs `SingleWindowFallback` and holds one window at a time until
  it restarts, closing every open window but the newest (`footprint_fallback`), and a resync of the
  `GitTarget` is asked for. Each commit checked logs `FootprintChecked` with its tree, and the
  reference model requires one for every commit it gave a footprint.
- **A request's own author's window stands in no one's way.** A save waiting while another author's
  window is open records a mismatch only when no window of its own author is open.
- **The window ID** (`window`) is in the open, close and finalized log lines, with the branch.

### What stage 3 built

The reference model keeps work across wakes. A decided write is committed at the end of the wake
that decided it, unless it needs a connection while a failed attempt waits for its retry (a resync
during an outage), and published by a push that the cooldown spaces after the last one that landed;
a save and an apply's flush push at once. A failed push keeps every write for the retry, 10s doubling
to 5m. The push cooldown runs on the worker's clock, as the window timers and the retry already did,
and the test driver delivers the push and retry timers too.

- **Checked after every step:** the pending writes in order (which carry a save, which are a resync,
  which are committed), what each is charged, the total retained charge, and all four timers.
- **Inputs added:** a Git outage that starts and ends (every push, fetch and sync fails), a restart
  mid-run (a new worker on an empty checkout), a timer overdue while an item is handled first, an
  applier's write that lands over a newer edit (withheld, and a Repair asked for), and a push from
  outside that moves one author's document into another's file under their open windows.
- **Profiles:** wide, concurrent (authors keep to their own files) and outage (short clock steps, so
  windows stay open across the cooldown and the retries). CI runs 20 seeds of 60 steps, about 15 s.
- **Reach floors:** the search must reach, across its seeds, each of shutdown, flush and push hint
  with several windows open, `attach_next` beside another window, a reproof that finds windows
  overlap, `path_conflict`, a failed push, the cooldown and a retry wait with several windows open, a
  commit waiting for its retry, a replay with a window open, buffer pressure with several windows
  open, an apply waiting for the retry, a restart, an overdue timer, and a withheld applier write.
- **Found:** no fault of the worker. The model learned four rules it never met while it pushed at
  once: a pending resync holds every applier back (the barrier) and ends the flush; a resync's edits
  are the newest writes of their objects; a save that changes nothing commits nothing, so it adds no
  bootstrap files; a push that lands makes the base trusted again.

## How it is proven

Three layers, each catching what the one below cannot:

| Layer | Where | What it proves |
| --- | --- | --- |
| Reference model | `internal/git/window_model_test.go` | Random runs of every input above, with several windows open, against an independent implementation: author, message and files of every commit, no older write landing after a newer conflicting one, each save settled once, the retained charge after every step. 20 seeds of 60 steps in CI, with the reach floors of stage 3. |
| Admission unit tests | `internal/git/window_admission_test.go`, `internal/git/window_targets_test.go` | Each rule on its own: disjoint authors keep a window each, a write to another window's file closes it first, unproven writes stay serial within their folder, windows of two `GitTarget`s stay open side by side (kustomize layouts, shared files, a first commit with its bootstrap files, a save in each, keyed windows), a folder that reads outside `spec.path` stays serial, a footprint bug is refused and the worker falls back, a commit outside its folder is refused, a reset proves the open windows again, a `GitTarget` change closes that target's windows, shutdown closes oldest first, the gauges. |
| e2e, label `concurrent-authors` | `test/e2e/concurrent_authors_e2e_test.go` | The whole path: kubectl as each person, audit attribution, watch, branch worker, Gitea, a `CommitRequest` per save. Two authors interleave and each save is one commit; three authors hold three windows at once (`git_commit_windows_open` reads 3), save in the reverse of the order they started, and Git's history is that close order; a write to a file in another author's open window closes that window first (`path_conflict`), its commit lands first with the older copy, and Git ends with the newer one. Two people in two `GitTarget`s of one branch hold a window each and save one commit each, within their own folders (`concurrent_targets_e2e_test.go`). |
| e2e, label `concurrent-authors-outage` | `test/e2e/concurrent_authors_outage_e2e_test.go` | Two saves made while Git refuses every push stay pending, neither gives up, and the retry publishes both as one commit each once Git is back. |

## What it costs

- **The loop's state.** A set of windows with an opening order; the close timer is the earliest of
  their deadlines, and every reader of the open window (attach, finalize, the apply window, resync
  cut-off, metrics) names which window, or all.
- **Footprints at arrival.** The worker builds a placement index of the `GitTarget` subtree, rebuilt
  whenever its revision changes, every own commit included: about 3.5 ms and 3.9 MB allocated for 100
  small manifests, 33 ms and 37 MB for 1,000 (`docs/TODO.md` tracks measuring it on production-sized
  repositories).
- **Memory.** One window per active author. The byte cap stays global, but it does not charge the
  footprint indexes, the accepted versions or the withheld-field records.
- **Metrics.** `git_commit_windows_total` has `close_reason="path_conflict"`, `"target_changed"` and
  `"footprint_fallback"`; `git_commit_windows_open` shows how often authors overlap at all, and
  `git_commit_windows_single` a worker that fell back to one window.

## Potential problems

Most failures here are **silent**: Git gets a plausible commit with the wrong content or the wrong
author, and nothing reports an error. That is why every unknown is treated as overlapping, and why
the reference model checks every commit.

- **P1. A footprint that is too small.** A write lands somewhere its footprint did not name (an
  existing document in an unexpected file, a generator source, a removal that edits a shared file),
  and two windows commit to one file in the wrong order. *Mitigation:* footprints are proven or
  unknown, never guessed; the table's "no" rows stay serial within their folder; the check before
  the commit refuses a write that changes more than its footprint, or a file outside its folder;
  the reference model includes shared files, generator layouts and a second `GitTarget`.
- **P2. A close trigger loses its exception.** A push hint or an apply flush that closes a window
  carrying a save splits a save that is protected today. *Mitigation:* the trigger table above is the
  specification, and each exception has a test in stage 3.
- **P3. Nondeterministic order.** Windows that close in the same wake in map order give a different
  history run to run, and a flaky test. *Mitigation:* the opening sequence number.
- **P4. A request settles twice, or never.** With several windows, a request can be seen by two close
  paths, or by none. *Mitigation:* the reference model checks exactly-once settling on every run.
- **P5. Retained bytes drift.** Charges taken when a window opens or a message attaches, released on
  a different window's close, leave the cap wrong. *Mitigation:* the model checks the charge after
  every step, as well as once drained.
- **P6. A stale footprint proof.** A proof made against one tree is used after an own commit, a
  replay or a `GitTarget` change moved the index. *Mitigation:* proofs carry their revision, are
  recomputed before the next concurrent admission, and the check before the commit refuses a write
  that changes a file outside its footprint.
- **P7. The flush starts waiting again.** A change that makes `apply_due` wait for windows to close
  on their own reintroduces the starvation S1 removed. *Mitigation:* the flush closes every window
  at once, as today; only the save exception holds it.
- **P8. `git log` stops being a timeline.** *Mitigation:* document it with the close-order note in
  `docs/configuration.md`.

## Alternatives

1. **Keep one window, and let clients serialize.** What gitops-api does today. Correct, and costs a
   server on the save path, which is what creating `CommitRequest`s on the source cluster set out to
   remove.
2. **Per-author windows without the footprint rule.** Simpler, and wrong: a file can go back in time
   with no error.
3. **Merge concurrent windows into one commit with several authors.** Git has one author per commit;
   `Co-authored-by` trailers would blur exactly the attribution the product exists for.

## Open questions

Settled by the build: `buffer_limit` closes every window; the proof at arrival is the placement
index, with its cost under [what it costs](#what-it-costs).

1. Do windows of different `GitTarget`s on one branch stay open side by side later? **Answered
   (G3):** yes. A commit stays within one `GitTarget`, and an unknown footprint is bounded by its
   folder, so another target's write closes no window by itself, unless a footprint reaches outside
   its folder for one of the causes in
   [an unknown footprint is bounded by its folder](#an-unknown-footprint-is-bounded-by-its-folder).
2. Is a cap on open windows needed beyond the byte cap, such as one per `GitTarget`?
3. When a save's own window is closed early by `path_conflict`, it commits with the save's message
   and less than the person meant to save. Is that acceptable, or should the save report it?
   **Answered:** the save reports it, for this and every other close a write outside the window
   causes (`unproven_footprint`, `target_changed`, `single_window`, `footprint_fallback`). The request
   ends as before, and its `Ready` and `Reconciling` messages add why the window closed early, so its
   edits after that are not part of the save.
