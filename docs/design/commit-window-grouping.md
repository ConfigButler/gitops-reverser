# Commit window grouping

Status: **built** in [PR #515](https://github.com/ConfigButler/gitops-reverser/pull/515), which is
stacked on #514 and ships in 0.60.0; the release waits for it. Decided 2026-12-03. [As built](#as-built) lists
where the code departs from the text.

The decision, in three parts:

1. **One open window per group.** A group is one author on one `GitTarget` (or, where authors
   share windows, everyone on it). A change key no longer opens a second window beside the first:
   it names the window it lands in, and only a write with a *different* key starts the group's
   next window.
2. **A save finishes its group's window.** A save without a key saves whatever its author has open,
   so "save my work" means what it says again.
3. **`spec.commit.window.otherAuthors: Separate | Join`**, beside the timers, in place of the
   scalar `grouping: PerAuthor | Shared` before it reaches a release.

Namespace and label grouping stay deferred, and [timing defaults](commit-window-timing-defaults.md)
are decided separately (the target's `maxDuration` stays `1m`). This narrows the [grouping discussion](../future/commit-window-use-cases.md#what-else-could-a-window-group-by)
and builds on [shared windows](shared-change-windows.md#as-built).

## Use cases

Each row is a situation a client or a demo has, and whether it needs one author to hold two open
windows on one `GitTarget` at once.

| # | Who, doing what | What they need | Two open windows of one author? |
| --- | --- | --- | --- |
| U1 | A person runs `kubectl apply`, then files a save (the README example) | One commit with their message | No |
| U2 | A person saves from a settings editor, with a reason; they have a second tab open | One commit per save. The client that does this already shows `SaveInProgress` for the second tab, and accepts it | No: the editor writes only when the person clicks save, and files the save with those writes, so two tabs interleave only when both save at the same moment ([sequence S9](#sequences)) |
| U3 | Two people edit unrelated custom resources at the same time ([concurrent author windows](concurrent-author-windows.md), built) | A commit each, under their own name, that can be reverted on its own | No: a group per person (`otherAuthors: Separate`) |
| U4 | A room edits the same few objects ([k8s-trail](https://github.com/ConfigButler/k8s-trail)) | One commit naming everyone | No: one shared window |
| U5 | A person puts the reason on the write: `configbutler.ai/commit-message` or `kubernetes.io/change-cause` ([change carriers](change-carriers.md)) | The commit says why, with no separate save | No |
| U6 | Automation runs several jobs at once under one service account | One commit per run | **Yes** |

U3 and U4 pull in opposite directions, which is why `otherAuthors` is a setting. With `Join`, the
two people of U3 share one window, and their unrelated edits become one commit that cannot be
reverted for one of them alone. So `Separate` is the default, and `Join` is for a target where people
edit the same objects together.

Only U6 needs one author to hold two windows, and no client has asked for it. The client that asked
for change keys asked for *membership*: a way to say which writes belong to a save. It did not ask to
keep two of one person's changes open side by side.

**U6 is out of scope, by decision.** Concurrent runs under one identity may split into several
commits, cut where they interleave, and one commit per run is not supported for now. The content is
right and only the grouping is worse, which is the kind of cost
[statement 2](../future/commit-window-use-cases.md#2-the-api-is-the-source-of-truth) allows: a window decides
how a change is cut into commits, never what Git converges to. An identity per run avoids the split
under `Separate`, but it is a workaround, not an equivalent: a service account names the actor
correctly, a key would name the run, and under `Join` separate identities share a window anyway.
Writes and saves already carry the key, so a later U6 would have its input. It would still need a
way to opt into different grouping, which is a new setting, and the multi-window save contract
deferred below.

## Before: a change key opened a window of its own

This section describes #514, before the one-window rule. A window was keyed by `GitTarget`, author and
change key, or, with `grouping: Shared`, by `GitTarget` and change key
([window_set.go](../../internal/git/window_set.go)). So one author has several open
windows on one target exactly when they use several keys. A key comes from the `Audit-ID` header
(`chg-<key>.<n>`, or a `GitTarget`'s own pattern) or from the `configbutler.ai/change-key`
annotation. Carriers are described in [naming a change on the write](../configuration.md#naming-a-change-on-the-write).

Each rule on its own is sound. Together they make a reader learn three selectors to predict where a
write or a save lands, and they produce three defects. These were found by reading the code; no test
pins them yet.

- **"Save my work" misses keyed work.** A save without a key attaches only to the keyless window
  ([`matchesWindow`](../../internal/git/commit_request_attach.go)). A keyless write of an object a
  keyed window holds joins that keyed window instead of the keyless one. A person who applies a
  folder can therefore have part of it in a keyed window, and their keyless save commits only the
  rest.
- **An empty commit while the work is open elsewhere.** A waiting save counts only *another*
  author's window as a mismatch (`expiryOutcome`). With only its own author's other-key windows
  open, it ends `NoWindow`. With `whenNothingToCommit: CommitEmpty` it then records its message in
  an empty commit, and the real edits commit separately under another message. The
  [timing design](commit-timing-surface.md#whennothingtocommit-commitempty) refuses exactly that for
  a mismatch, because the history would claim more than happened.
- **A save loses its window to a save created from a write.** A person's save is waiting, and a write
  that carries a commit message opens the window. The worker files a save for that write first, which
  reserves the window ([save_filing.go](../../internal/git/save_filing.go)). The waiting save no
  longer matches the window and does not count it as foreign. It runs out its `attachTimeout` and
  ends `NoWindow`, or makes an empty commit with `CommitEmpty`. The refusal at registration
  (`saveInProgress`) covers only a save filed *after* the reservation.

The first two exist only because one author can hold several windows. The third does not depend on
it, and is fixed under either model ([below](#fix-either-way-a-save-overtaken-by-a-write)).

The deferred "keyless save over several windows" (below) also exists only because of this. It
would need several commits per save, and `status.commit` holds one.

## One open window per group

### Groups

A **commit group** is computed from each write and the target's policy:

```text
commit group = (GitTarget UID, attribution class, author)    otherAuthors: Separate (default)
             = (GitTarget UID, attribution class, everyone)  otherAuthors: Join
```

Writes whose author was not found keep a group of their own, as today: they never join a named
person's window. Store the parts as structured fields; a readable form such as
`<target-uid>/resolved/alice` is only for display. Windows carry the target UID already, but
matching on it needs writes, requests and history resolved the same way, with tests that recreate a
target. [`changeOf`](../../internal/git/change_key.go) holds most of this identity today, by target
name and namespace.

### Rules

- **A group has at most one open window.** Windows of different groups stay open side by side, as
  concurrent author windows do now (U3).
- **A write without a key joins its group's open window, whatever key that window has.** That is
  the default today for a person who sends no key. It replaces the held-object rule, which only
  existed to choose between two windows of one author.
- **A write with a key names a window that has none, and joins one that has the same key.** With
  another key, the window closes first (new close reason `ChangeKeyChanged`, as `MessageChanged`
  does for a carried message), and the write opens the group's next window under its key
  ([decided below](#decided-a-key-names-the-window-it-lands-in)).
- **Every other close keeps its meaning**: the timers, `PathConflict`, `AuthorLimit` (a ninth person
  in a shared window), the flush and the buffer limit.

In one sentence: **a window takes the first key that lands in it, and two keys never share a
window.**

**A key becomes a window's name and a split trigger, not a membership boundary.** Today an
author's keyless write stays out of a keyed change unless it touches an object the change holds
([what a save can promise](../future/commit-window-use-cases.md#what-a-save-can-promise), point 2).
Under this rule it joins: a Deployment written with key `A`, then an unrelated `ConfigMap` written
without a key, then a save of `A`, is one commit of both under the save's message ([S1](#sequences)).
That is the price of one window per author, and it is accepted: the clients that send keys send them
on every write, and a person's keyless writes in the same window come from another terminal in the
same minute. The use-case page's point 2 changes with it when this is built.

A key still names the change in the message, the `Change:` trailer and the `CommitWindow` record. It
still links the windows of one change across closes (`status.earlierCommitWindows`), and it still
lets a save check that it finishes the change it means.

### Saves

- **A save without a key saves its group's open window**, whatever that window's key. This is
  "save my work".
- **A save with a key saves the group's window once the window has that key**, which includes a
  keyless window that a write then names. Until then it waits, as it waits today when no window is
  open. If none comes before its `attachTimeout`, it ends `NoWindow`: **no matching open window**.
  That is not "the change saw no writes": its writes may have committed in an earlier window, which
  the save's status lists ([S3](#sequences)). `CommitEmpty` still records the message then, by
  choice.
- **`attach: Next` closes the group's open window, whatever its key, if its author participates in
  it**, and waits for the next. Under `Separate` the author always does. In a shared window a
  non-participant's `Next` closes nothing, so it cannot cut other people's commit; its first write
  then joins the window they are in, earlier work included ([S7](#sequences)). A clean start is
  guaranteed under `Separate` only.
- **Saves take turns per person and key, and attach one per window** (`SaveInProgress`), as today:
  - A person's second save of the same key is refused while their first waits. A save without a key
    takes turns with every save of that person, since it saves whatever they have open. Two saves
    with different keys wait side by side: each attaches only to a window of its own key
    ([S9](#sequences)).
  - While their first collects, a second `CurrentOrNext` save is refused, and a second `Next` save
    closes the window under the first save's message, then waits for its own.
  - A window that already carries a participant's save refuses another participant's
    `CurrentOrNext` save.
  - A waiting save holds no window, so a non-participant's waiting save in a shared target blocks
    nobody. A save that committed and waits for its push holds nothing either.

  Under `Separate` a group is one person, so this is the timing design's per-author rule, split by
  key as keyed saves (#504) already split it.

The timing design says "the author's window" throughout. Under this rule that is true again, read as
"the group's window". It needs one amendment, for shared windows ([below](#shared-windows-a-save-acts-for-everyone-in-the-window)).

### Sequences

Time runs left to right; each row is also an acceptance test. Timers are the defaults: the target's
`idleTimeout: 5s` and `maxDuration: 1m`, and a save's `attachTimeout: 5s` and `maxDuration: 2s`, whose
clock starts at the attach, as the [timing design](commit-timing-surface.md#clock-rules) says.

| # | Sequence | Outcome | Timing |
| --- | --- | --- | --- |
| S1 | Write Deployment key `A`; write an unrelated `ConfigMap`, no key; save `A` | One commit of both, under the save's message | The save attaches at once and the window closes 2s later |
| S2 | `kubectl apply` of a folder: keyless writes first, then writes keyed `A` | One window, named `A` at its first keyed write; one commit | Closes 5s after the last write, or 1m after the first |
| S3 | Write key `A`; write key `B`; save `A` | `B` closes `A`'s window (`ChangeKeyChanged`), which commits under the generated message. The save waits for a window of `A`, ends `NoWindow` and lists that window. With `CommitEmpty`, an empty commit with its message follows `A`'s commit | `A` closes at `B`'s write, not on its idle timer; the save ends 5s after it was registered |
| S4 | Write key `A`; keyless save | The save attaches to `A`'s window and finishes change `A`, earlier windows included | Closes 2s after the attach |
| S5 | Keyless window open; save `A` filed; write key `A` | The window takes key `A`; the save attaches at that write, with the earlier keyless writes in it | Only if the write comes within the save's 5s `attachTimeout` |
| S6 | Write with a commit message (a save is filed for it); write key `A` | The window takes key `A`; the filed save keeps it and commits under the write's message, with `Change: A` | As for any `CommitRequest`: the target's timers until the filed request attaches, its own from then on ([change carriers](change-carriers.md#questions-answered)) |
| S7 | `Join`: Alice's window open; Bob saves with `Next`; Bob writes | Bob's `Next` closes nothing. His write joins Alice's window and his save attaches to it, with her earlier work | Bob's timers replace the target's from his attach, so a window Alice opened 59s earlier closes at 61s, past the target's 1m |
| S8 | `Join`: Bob's save waits; Alice saves | Alice's save attaches. Bob's attaches only to a window that carries no save, and a window he was not in was open, so it ends `WindowMismatch` | Bob's save ends 5s after it was registered |
| S9 | Two tabs of one person, keys `A` and `B`; their deliveries overlap: write `A`, write `B`, save `A`, save `B` | `B`'s write closes `A`'s window, which commits under the generated message. Save `A` waits for another window of `A` and ends `NoWindow`, listing that window. Save `B` attaches to `B`'s window, since saves with different keys do not take turns, and `B` commits under its message. If each save follows its own write instead, both commits get their messages | Save `A` ends 5s after it was registered. The editor files each save right after its write, so this order needs a later write to overtake a save across streams, which the [save barrier](../future/commit-window-use-cases.md#a2-the-branch-queue-sees-inputs-in-the-order-the-api-server-accepted-them) does not prevent |
| S10 | Write with a commit message; its filed request attaches 1s later; a write with the same message 1s after the attach | One window and one commit, under the write's message. Filing holds nothing; the attach replaces the target's timers with the request's | Closes 2s after the attach. A write with the same message 3s after the attach lands in a second window: a second commit with the same message, and a request of its own |
| S11 | A write opens the window at 0s; a write with a commit message at 59.9s; its filed request has not attached at 1m | The target's `maxDuration` closes the window at 1m, under the write's message. The request, when it arrives, takes that commit as its outcome | Filing restarts no deadline: the window closes at 1m. A request that attached before 1m would run its 2s from the attach, as in S7 |
| S12 | The target has `idleTimeout: 0s`; a folder applied with one message on every manifest | Each write closes its window before its request can attach: a commit per write, each under the message, each with a request that takes its outcome | One commit per write, as the target asks for without a message |

### Decided: a key names the window it lands in

A keyed write that reaches a window without a key gives it that key, rather than closing it. Decided
on 2026-12-03. Naming a change after it started feels odd at first, but five things settle it:

1. **One `kubectl apply` mixes keyed and keyless writes.** The `configbutler.ai/change-key`
   annotation gives a write a key only when that write sets or changes it
   ([change carriers](change-carriers.md)). Re-apply a folder after adding the annotation to two
   manifests, and only those two writes carry it. kubectl sends its writes in the order it reads the
   files. Closing would make the commits depend on that order: a keyless write first splits the apply
   into two commits, one under the generated message, and another file order gives one. Adopting
   gives one commit in every order.
2. **Closing enforces only half a boundary.** Keyless writes after the key join the named change
   anyway (the second rule). Excluding only the ones before it buys little, and exact membership was
   never on offer: a commit holds whole objects, and the `Audit-ID` trailers list every write it
   holds either way.
3. **Naming later is what a save already does.** A `CurrentOrNext` save attaches to a window that
   already holds writes, and names it. A key mid-window is the same act, made by a write. Git works
   the same way: the message is written last.
4. **A clean start has its own tool.** Under `Separate`, a client that must not take earlier edits
   files its save with `attach: Next` and its key before it writes. That closes whatever is open, so
   starting clean stays explicit. In a shared window a clean start is not on offer
   ([S7](#sequences)).
5. **A waiting save attaches sooner.** A keyed save filed before a mixed-order apply attaches as soon
   as the window takes its key, instead of to the second half of a split.

The cost: the author's keyless edits from earlier in that window join the named change and carry its
`Change:` trailer. `maxDuration` bounds how far back that reaches (one minute by default), and it is
the same person's work, or, in a window others joined, the shared work `Join` asks for.

Naming a window that already exists needs three things the code does not do today:

- **The record follows.** Taking a key updates the window's `CommitWindow` record: its
  `status.changeKey`, and the `configbutler.ai/change-key` label, which today is set only when the
  record is created ([writer.go](../../internal/commitwindow/writer.go)).
- **A save finishes the window's change, whatever its own spec says.** A keyless save attached to a
  named window, and a filed save whose window took a key, finish that change: they list its earlier
  windows and clear its history. Today `finishChange` skips a request without a key
  ([commit_request_attach_loop.go](../../internal/git/commit_request_attach_loop.go)). The request's
  spec stays immutable; its effective change is read from the window it attached to.
- **A filed save keeps its window.** It is bound to the window, so the key changes its change, not
  its window.

### What it gives up

- **U6**: one identity running several changes at once. They are cut where they interleave, and a
  keyed save carries its message on its last window only; its earlier windows take the generated
  message and are listed in the save's status.
- **Two named changes at once in a shared target.** In a shared target a new key closes everyone's
  window. No use case combines sharing with several keys.

### How this simplifies the worker

Today the worker asks "which of this author's windows?" in several places, each with its own answer.
Under the rule there is one question with one answer: **the group's open window, or none.** A write,
a save, `attach: Next` and a message carried on a write all find their window by that one lookup, and
then decide only whether to join it or close it first. Every piece of code that chooses between two
windows of one group goes, rather than being kept for a case that can no longer happen:

- **Finding a write's window.** [`forWrite`](../../internal/git/window_set.go) loses the held-object
  pass, which sent a keyless write to a keyed window holding its object, and becomes the group
  lookup. Keys no longer decide where a write goes, only whether the window closes first.
- **Keying a carried message.** `changeKeyForMessage` and the `rekey` path through
  `keyMessageWrite` and `closeBeforeJoining` ([save_filing.go](../../internal/git/save_filing.go))
  go. They picked which of the author's windows a message was about, and picked again after each
  close. `closeBeforeJoining` stops being a loop: it checks the one window (another message, another
  key, a ninth person), closes it or not, and the write opens the next.
- **Finding a save's window.** `forRequest` and `ofChange` become the one lookup, so the window a
  save attaches to and the one `attach: Next` closes can no longer differ. `matchesWindow` keeps the
  participant check and compares a key only when the save names one.
- **Refusing a second save.** Two checks, kept apart. A person's saves take turns: `sameSaver`
  compares `GitTarget`, attribution class, the requesting author and the key, where a save without a
  key matches every key. That is today's check, plus the keyless case. A window
  takes one save: `savedBefore` checks the window the save would attach to, including its
  reservation for a save a write filed, and loses its key match. Neither compares groups, so under
  `Join` Bob's waiting save never blocks Alice ([S8](#sequences)).
- **Telling a mismatch from no window.** `foreignTo` loses the case for an author's own windows under
  other keys. The second defect then cannot be reached by a keyless save. A keyed save that finds its
  group's window under another key still ends with no matching open window ([S3](#sequences)), and
  says so.

What stays: the footprint proofs and closes between groups (U3), the eight-person limit, the
reservation of a window for a save a write filed, and the change history that lists a key's earlier
windows. The keyed reference-model test changes with the rule: it generates interleaved keys of one
author today, which now cut windows instead of running side by side.

## Fix either way: a save overtaken by a write

Decided: when a write's message reserves a window that a waiting save would have attached to, the
worker refuses the waiting save at once with `SaveInProgress`, naming the filed request. That keeps
the rule that a write's own message wins ([change carriers](change-carriers.md#as-built)) and removes
the silent `NoWindow` and the empty commit. Letting the save filed earlier win was set aside: it
reopens a settled choice, and no use case asks for it.

## Shared windows: a save acts for everyone in the window

With `otherAuthors: Join`, a participant's save gives the window its message, replaces its timers,
and with `attach: Next` closes it, for every participant. A non-participant's save does none of these
([S7](#sequences)). A `CurrentOrNext` save also attaches,
once its author has written in it, to a window someone else opened. That is the point of U4, and
every participant is credited with `Co-authored-by`. It does contradict principle 6 of the
[timing design](commit-timing-surface.md#principles), which says a save finalizes "its own
submitter's work and nobody else's". The amended principle:

> A save never widens which windows match. It finalizes only a window its submitter wrote in, and in
> a shared window that is everyone's work.

## Names

**People in a window.** The **author** is the first writer, fixed when the window opens, and
named as the commit's author. A **co-author** is anyone who wrote after them, credited with Git's
own `Co-authored-by`. **Participants** are both together: the people who may save the window. Add
all three to [definitions.md](../definitions.md). "Contributor" is a forge's word and vague, and
"joiner" names an act, not a role.

**The setting** says what happens to another person's write:

| Candidate | Verdict |
| --- | --- |
| `grouping: PerAuthor \| Shared` (the branch) | Clear, but `PerAuthor` and `Shared` name the grouping rather than what happens to another person's write, and it would sit apart from the timers |
| `grouping.authors: PerAuthor \| Shared` | An object, but `authors: PerAuthor` repeats itself |
| `grouping.otherAuthors: Separate \| Join` | Right words, but with namespace and label grouping deferred, `grouping` is an object for one field |
| `whenAnotherAuthorWrites: …` | Follows `whenNothingToCommit`, but there is no single consequence to name: the other person may already have a window, or a path conflict may close one |
| `window.coAuthors: Separate \| Join` | The word people see in Git, but a co-author is by definition someone who wrote in another person's window, so `coAuthors: Separate` contradicts itself. And `CommitWindow.status.coAuthors` is already the list of those people |
| **`window.otherAuthors: Separate \| Join`** | **Chosen** |

`otherAuthors` names who the setting is about, relative to the author, who is the one fixed person in
a window. `Join` is the verb the docs already use for a write entering a window. `Separate` is true
of the other person's write in every layout ([below](#what-separate-promises)). A third value such as
`JoinNamedChanges`, sharing only keyed changes, fits the YAML, but it would need grouping rules of
its own: the YAML has room to grow, and the save contract is where the cost of growing lives.

**Under `window`.** The `GitTarget` block then describes the whole window: who writes in it, and
when it closes. The two kinds' `window` blocks already differ: `CommitRequest.spec.window` has
`attach` and `attachTimeout`, which a target has no use for. The
[timing design](commit-timing-surface.md#principles) promises only that the two collection timers
mean the same on both kinds. A save may never change who joins (principle 6), so `otherAuthors`
stays target-only, as `attach` stays request-only. The Go type `CommitWindowTimers` no longer names
what it holds: rename it, for instance to `CommitWindowSettings`. That is a Go rename, not an API
change.

### What `Separate` promises

`Separate` promises that another person's write never enters your window. It does not promise that
your window stays open, and it does not close it either. Whether it closes depends on whether their
write could overlap yours, which the footprint rules of
[concurrent author windows](concurrent-author-windows.md) decide, not this setting:

| The other person writes… | Your window |
| --- | --- |
| An object in a file of its own, in a plain folder | Stays open beside theirs |
| An object your window holds | Closes first (`PathConflict`) |
| Into a file of several objects, a kustomize folder, or a placement template | Closes first (`UnprovenFootprint`): overlap cannot be ruled out |

So with one object per file, people work side by side. In a kustomize repository, many real ones
included, `Separate` in practice means one person at a time. A name that said "close" would be wrong
in the first case, and one that said "side by side" in the second; `Separate` names what holds in
both. The consequence goes in the field's doc comment and the user docs, with where it shows: each
closed window's `CommitWindow` record carries its close reason, and a save whose window was cut short
says "the window closed early, because …" in its `Ready` message.

A draft doc comment, within the 76-character width `kubectl explain` prints whole:

```go
// OtherAuthors decides where another person's write goes while a
// window is open:
//
// - "Separate": into a window of their own, so each commit has one
//   author. The open window stays open beside it while the two
//   provably touch different files, and closes first otherwise. A
//   kustomize folder, a file of several objects or a placement
//   template proves nothing, so there people's windows close one
//   another.
// - "Join": into the open window. The first writer is the commit's
//   author; everyone after gets a Co-authored-by trailer.
//
// Omitted, "Separate". Only writes whose author is known join.
```

It names the trade a team is choosing between: in a kustomize repository, `Separate` gives commits
of one author that cut each other short, and `Join` gives one commit with co-authors.

Other names stay:

| Concept | Name | Meaning |
| --- | --- | --- |
| Client-supplied name | `changeKey` | Names a change on writes, saves and commit messages |
| Author policy | `spec.commit.window.otherAuthors` | Whether other people's writes join an open window |
| Resolved identity | Commit group; internal `CommitGroup` | What a window was cut for, on every window |
| One collection | The window's ID and its `CommitWindow` | One short-lived instance of a group |

Rejected: a public `groupingKey` beside `changeKey`; `changeID`, which suggests uniqueness a reusable
name lacks; `batchKey`, which blurs the group with one window; `session`, which suggests a long-lived
collection.

## API shape

```yaml
spec:
  commit:
    window:
      idleTimeout: 5s
      maxDuration: 1m
      otherAuthors: Join     # omitted: Separate
```

The scalar `grouping` exists only on the #514 branch, so this replaces it with no upgrade procedure.
Test that an omitted `window`, `{}`, a block with only timers, and both values behave as described,
and that `CommitRequest.spec.window` refuses `otherAuthors`.

## Build plan

1. **In #514 (built):** `window.otherAuthors: Separate | Join` replaces the
   `grouping` field, with today's sharing behavior, and `CommitWindowTimers` is now
   `CommitWindowSettings`, so the field never reaches a release in its old shape. A save created
   from an annotation now has a `CommitRequest`'s timing, without the 5s hold
   ([change carriers](change-carriers.md#questions-answered)).
2. **#515 (built)**, stacked on #514, in this order:
   1. **Pin the timing of a save created from an annotation**, as #514 built it:
      [S10 to S12](#sequences) as tests (an attach that comes later than the write, a `maxDuration`
      that runs out before the attach, a zero idle timer). They test code that exists today, so they
      come first, and whatever they find is fixed before the rule changes.
   2. **The fix for [a save overtaken by a write](#fix-either-way-a-save-overtaken-by-a-write)**,
      with a test that fails without it. The defect exists under either model.
   3. **The one-window rule**, with the [simplification](#how-this-simplifies-the-worker): the group
      lookup, the close reason `ChangeKeyChanged` (`change_key_changed`), the save rules, and the
      keyed reference-model test rewritten so interleaved keys of one author cut windows.
   4. **Naming a window:** the [record and history work](#decided-a-key-names-the-window-it-lands-in),
      so the `CommitWindow` label and `status.changeKey` follow a key the window takes, and a save
      finishes the change of the window it attached to.
   5. **[S1 to S9](#sequences) as tests**, S9 with both saves' outcomes.
   6. **The docs:** [configuration.md](../configuration.md) (which change a message saves, and
      saving one change of several), [definitions.md](../definitions.md) (author, co-author,
      participant), the use-case page's [boundary promise](../future/commit-window-use-cases.md#what-a-save-can-promise),
      and the timing design's principle 6, amended as [above](#shared-windows-a-save-acts-for-everyone-in-the-window).

Co-authors need no template work: the operator appends a `Co-authored-by` line after every template,
default or custom, whenever a window has them, so a team trying `Join` sees them with no
configuration ([commit messages](../commit-messages.md)).

## As built

Pull request #515 built step 2 in the order above. The sequences are tests in
[commit_window_sequences_test.go](../../internal/git/commit_window_sequences_test.go), one per row, on
the default timers and a clock the test steps; S10 to S12 passed against #514 unchanged. The
reference model follows the rule, with new reach floors for a key that closes its author's window and
a keyed write that names a keyless one, and agrees with the worker over 150 seeds of the keyed and
two-target profiles. Departures from the text:

- **The group is what `admits` already compared.** A write's group is its `GitTarget` by name and
  namespace, its attribution outcome and its author, or its `GitTarget` and a known author where
  writers share windows. There is no structured `CommitGroup` type and no matching on the target's
  UID: a recreated `GitTarget` is a spec change, which closes the old target's windows anyway
  (`TargetChanged`). `forWrite` is the group lookup, and `canAppend`, which routed by key, is gone.
- **One check before joining, in a fixed order.** `closeBeforeJoining` looks at the group's one
  window: another key closes it first (`ChangeKeyChanged`), then another message (`MessageChanged`),
  then one person too many (`AuthorLimit`). The re-keying loop and `changeKeyForMessage` are gone.
- **One predicate for the window a save would take** (`wouldSave`): its author's window, or a shared
  one they wrote in, with no key or the save's key. It decides attaching, `SaveInProgress` at
  registration (`savedBefore`), and the refusal of a waiting save that a write's message overtakes.
  So a keyed save keeps waiting while a keyless window is reserved for a filed save, and is refused
  only if a write then names that window with its key (S6).
- **`attach: Next` closes the author's window whatever its key** (`ofSaver`, which replaced
  `ofChange`).
- **A refused save finishes no change.** A request that ends `SaveInProgress` leaves the change's
  history to the save that took its place.
- **The record follows the key** through the `WindowWrite` update of the write that named the window.
  The record writer patches the `configbutler.ai/change-key` label of a record created before that,
  conditional on its resourceVersion.
- **The e2e specs that held two keys of one person open** now assert the rule: the
  concurrent-authors spec names a window with its first key and closes it at another, and the
  change-carriers spec saves its annotated change before the header write of another key.

## Deferred: namespace and label grouping

Grouping by namespace or by an object label would give one author several open windows again, which
this page removes. So it waits for a use case strong enough to bring back what that costs: a keyless
save that finishes several windows, with several commits, several messages and partial failures in
its status. If one comes, use a common value for objects that lack the label, rather than a group per
unlabeled object. Tell missing from empty, and define what a label change or a delete does. There is
no grouping template, and an expression language waits for a workflow that bounded options cannot
serve.

## What this is not

- **Not a change to concurrency between people.** Two people still get two windows side by side
  (U3), on the footprint rules of [concurrent author windows](concurrent-author-windows.md).
- **Not a lock.** A key is still a name. A key used again later starts a new change in all but name.
- **Not below one object.** Fields of one object still go to one window.
- **Not a way to declare or edit a window.** A client acts on a window only through a save; a
  `CommitWindow` stays a record the operator writes
  ([decision](../future/decision-commitrequest-and-commitwindow.md#declared-windows-rejected)).
