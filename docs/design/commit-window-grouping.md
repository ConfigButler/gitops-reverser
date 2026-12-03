# Commit window grouping

Status: **built**, in two parts, decided 2026-12-03. One open window per person is built in
[PR #515](https://github.com/ConfigButler/gitops-reverser/pull/515). Who joins another person's
window under `otherAuthors: Join`, and `concurrency: Serial`, are built in
[PR #517](https://github.com/ConfigButler/gitops-reverser/pull/517), stacked on it
([the `Join` change](join-related-work.md)). Release 0.60.0 waits for both. [As built](#as-built)
lists where the code departs from the text.

This page answers one question for a person writing to the cluster: **whose commit does my write
end up in?** It starts from the use cases in the
[catalog](../future/commit-window-use-cases.md#the-use-cases), cited by number, and derives the
rules from them. How a shared commit credits people is in
[shared-change-windows.md](shared-change-windows.md).

## What people should find in Git

The use cases this page serves, and what each person expects:

| # | Who, doing what | What they expect |
| --- | --- | --- |
| U1 | A developer applies a folder | One commit |
| U3 | A person edits, then saves | One commit, their message |
| U4 | A person saves first (`attach: Next`), then edits | One commit, with nothing from before the save |
| U5 | A person puts the reason on the write | The commit says why |
| U6 | An editor names each save with a change key | One commit per save |
| U7 | Two tabs of one person save two changes at once | A commit per tab, as far as the order of their writes allows |
| U13 | Two people edit unrelated objects | One commit each |
| U18 | Two people edit one object without working together | The later write wins, and the first person learns their commit was cut short |
| U19 | Someone makes an unrelated edit while another person's change is open, in a target that lets people join | Their edit stays out of that change |
| U20 | Two named changes run at once in a target that lets people join | One commit per change |
| U22 | A pair builds one change, both sending its key | One commit naming both |
| U23 | A reviewer fixes a value in a colleague's open change | One commit, the reviewer a co-author |
| U26 | Two people edit one object under two different keys | Two changes, two commits |
| U33 | A reader bisects a target's history | Commits in the order the writes came, at the cost of splitting a person's change |

Two needs pull against each other. U13 and U19 want people kept apart: a commit is what a reader
reverts, and someone else's work in your commit means a revert of yours undoes theirs. U22 and U23
want people together, because they chose to work on one change. The setting
`spec.commit.window.otherAuthors` lets a `GitTarget` choose. The default, `Separate`, keeps people
apart. `Join` brings people together only when their writes are related in a way they can see: the
same change key, or the same object. A third need, U33, is about order rather than people:
`spec.commit.window.concurrency: Serial` collects one window at a time
([below](#one-window-at-a-time)).

One situation stays out of scope: automation that runs several jobs at once under one identity
(U8). It needs one person to hold several open windows, which the rules below give up for
simplicity ([what it gives up](#what-it-gives-up)).

## Rules

### Your own writes

- **A person has one open window per `GitTarget`.** Windows of different people stay open side by
  side while their footprints are proven not to overlap, as
  [concurrent author windows](concurrent-author-windows.md) built them (U13).
- **A write without a key joins your open window, whatever key it has** (U1, U3).
- **A write with a key names your window when it has none, and joins it when it has the same key.**
  A window takes the first key written in it, so a `kubectl apply` that mixes keyed and keyless
  manifests is one commit in any file order (U1, U6).
- **A write with another key closes your window first** (`ChangeKeyChanged`), and opens your next
  one under the new key. Two keys never share a window (U7).
- **A write with another commit message closes your window first** (`MessageChanged`). A window
  commits one message (U5).

In one sentence: **a window takes the first key that lands in it, and two keys never share a
window.**

A key is a window's name and a reason to split, and it is no boundary inside your own work: your
keyless writes join your keyed change, and a save of that change commits them ([S1](#sequences)).
The writes of one person in one minute are one person's work. When a client must not take earlier
edits, it files its save with `attach: Next` before it writes (U4).

### Other people's writes

Under `Separate` (the default), another person's write never enters your window. Whether your
window stays open beside theirs depends on whether the two can be proven apart
([what Separate promises](#what-separate-promises)).

Under `Join`, another person's write joins your window when it is related to it:

| How their write relates to your window | What happens |
| --- | --- |
| The same change key | It joins, whatever object it touches (U22) |
| The same object, and the keys agree (equal, or one of them has none) | It joins. A key it carries names your window if it has none (U23) |
| The same object, under a different key | No join: your window closes first, `PathConflict` where the files are proven, `UnprovenFootprint` where they are not (U26) |
| Different objects, proven apart | No join: a window each, side by side (U19, U20) |
| Different objects that cannot be proven apart (a kustomize folder, a shared file) | No join: your window closes first (`UnprovenFootprint`) (U15, U16) |

Four rules make the table predictable:

- **A key decides before an object does.** A write whose key matches one window and whose object
  another window holds joins the window of its key, and the other window closes for the overlap
  ([J11](#sequences)).
- **The layout never establishes a relationship that lets someone join; it can close a window
  before someone joins it.** Where the files cannot be proven apart, unrelated windows close each
  other, as under `Separate`, and nobody becomes a co-author for it. That can change who ends up
  together: Alice writes `x`, Carol the unrelated `z`, then Bob `x`. In plain files Alice's window
  survives Carol's write and Bob joins it; in a kustomize folder Carol's write closes it first, and
  Bob opens his own.
- **A person is in one window at a time.** When a write takes its author into someone else's
  window, the window they were in closes first (`JoinedAnotherWindow`), for everyone in it (J7, J10).
  Until the joined window closes, their keyless writes go there, as a person's keyless writes always
  go to their one window, unless they write an object another window holds, which takes them there.
- **A refused join leaves the writer where they were.** The window a write would join is checked
  before anything moves. When it refuses the write (another message, or a ninth person), it closes,
  and the write goes to the window its author is in, which stays open when its own rules allow. It is
  never sent on to another person's window, even one that holds its object: that window closes for
  the overlap instead (J12 to J14).

A write whose author was not found never joins anyone, under either setting.

### Saves

- **A save without a key saves the window its author is in**, whatever that window's key. This is
  "save my work" (U3).
- **A save with a key saves that window once it has the key**, which includes a keyless window a
  write then names. Until then it waits. If no such window comes before its `attachTimeout`, it ends
  `NoWindow`: **no matching open window**. That does not mean the change saw no writes: they may
  have committed in an earlier window, which the save's status lists ([S3](#sequences)).
  `CommitEmpty` still records the message then, by choice.
- **`attach: Next` closes the window its author is in, whatever its key**, and waits for the next
  (U4). In a shared window it closes the window for everyone in it. Someone who wrote nothing in a
  shared window closes nothing with `Next` ([S7](#sequences)).
- **Only someone who wrote in a window may save it.** A save from anyone else waits, and attaches if
  its author writes into the window.
- **Saves take turns per person and key, and one save attaches per window** (`SaveInProgress`):
  - A person's second save of the same key is refused while their first waits or collects. A save
    without a key takes turns with every save of that person, since it saves whatever they have
    open. Two saves with different keys wait side by side, each for a window of its own key
    ([S9](#sequences)).
  - A window that already carries a save refuses another participant's `CurrentOrNext` save.
  - A save that a write's commit message overtakes is refused at once, naming the save the write
    filed. That holds when the write reserves the window, names it with the save's key, or makes the
    save's author a participant ([J8](#sequences)).
  - A waiting save holds no window, so someone else's waiting save blocks nobody (S8).

### Shared windows: a save acts for everyone in the window

In a shared window, a participant's save gives the window its message, replaces its timers, and
with `attach: Next` closes it, for every participant. That is the point of U22 and U23, and every
participant is credited with `Co-authored-by`. It amends principle 6 of the
[timing design](commit-timing-surface.md#principles), which said a save finalizes "its own
submitter's work and nobody else's":

> A save never widens which windows match. It finalizes only a window its submitter wrote in, and in
> a shared window that is everyone's work.

## Sequences

Time runs left to right; each row is also an acceptance test, one test per row in
[commit_window_sequences_test.go](../../internal/git/commit_window_sequences_test.go). Timers are
the defaults: the target's `idleTimeout: 5s` and `maxDuration: 1m`, and a save's
`attachTimeout: 5s` and `maxDuration: 2s`, whose clock starts at the attach, as the
[timing design](commit-timing-surface.md#clock-rules) says.

### One person

| # | Sequence | Outcome | Timing |
| --- | --- | --- | --- |
| S1 | Write Deployment key `A`; write an unrelated `ConfigMap`, no key; save `A` | One commit of both, under the save's message | The save attaches at once and the window closes 2s later |
| S2 | `kubectl apply` of a folder: keyless writes first, then writes keyed `A` | One window, named `A` at its first keyed write; one commit | Closes 5s after the last write, or 1m after the first |
| S3 | Write key `A`; write key `B`; save `A` | `B` closes `A`'s window (`ChangeKeyChanged`), which commits under the generated message. The save waits for a window of `A`, ends `NoWindow` and lists that window. With `CommitEmpty`, an empty commit with its message follows `A`'s commit | `A` closes at `B`'s write, before its idle timer; the save ends 5s after it was registered |
| S4 | Write key `A`; keyless save | The save attaches to `A`'s window and finishes change `A`, earlier windows included | Closes 2s after the attach |
| S5 | Keyless window open; save `A` filed; write key `A` | The window takes key `A`; the save attaches at that write, with the earlier keyless writes in it | Only if the write comes within the save's 5s `attachTimeout` |
| S6 | Write with a commit message (a save is filed for it); write key `A` | The window takes key `A`; the filed save keeps it and commits under the write's message, with `Change: A` | As for any `CommitRequest`: the target's timers until the filed request attaches, its own from then on ([change carriers](change-carriers.md#questions-answered)) |
| S9 | Two tabs of one person, keys `A` and `B`; their deliveries overlap: write `A`, write `B`, save `A`, save `B` | `B`'s write closes `A`'s window, which commits under the generated message. Save `A` waits for another window of `A` and ends `NoWindow`, listing that window. Save `B` attaches to `B`'s window and commits under its message. If each save follows its own write instead, both commits get their messages | Save `A` ends 5s after it was registered. The editor files each save right after its write, so this order needs a later write to overtake a save across streams, which the [save barrier](../future/commit-window-use-cases.md#a2-the-branch-queue-sees-inputs-in-the-order-the-api-server-accepted-them) does not prevent |
| S10 | Write with a commit message; its filed request attaches 1s later; a write with the same message 1s after the attach | One window and one commit, under the write's message. Filing holds nothing; the attach replaces the target's timers with the request's | Closes 2s after the attach. A write with the same message 3s after the attach lands in a second window: a second commit with the same message, and a request of its own |
| S11 | A write opens the window at 0s; a write with a commit message at 59.9s; its filed request has not attached at 1m | The target's `maxDuration` closes the window at 1m, under the write's message. The request, when it arrives, takes that commit as its outcome | Filing restarts no deadline: the window closes at 1m. A request that attached before 1m would run its 2s from the attach, as in S7 |
| S12 | The target has `idleTimeout: 0s`; a folder applied with one message on every manifest | Each write closes its window before its request can attach: a commit per write, each under the message, each with a request that takes its outcome | One commit per write, as the target asks for without a message |

### Several people, `otherAuthors: Join`

Rows S7 and S8 exist on #515; S7 was rewritten in #517, since an unrelated write no longer joins. Rows
J1 to J13 are new with it, in
[commit_window_join_sequences_test.go](../../internal/git/commit_window_join_sequences_test.go). J1, J2
and J8 are the three findings that started the change; J10 to J14 came from its reviews. Every object
is in a file of its own, so footprints are proven, except in J6.

| # | Sequence | Outcome | Timing |
| --- | --- | --- | --- |
| S7 | Alice's window holds `x`; Bob saves with `Next`; Bob writes `x` | Bob's `Next` closes nothing: he wrote nothing in the window. His write of `x` joins Alice's window and his save attaches to it, with her earlier work | Bob's timers replace the target's from his attach, so a window Alice opened 59s earlier closes at 61s, past the target's 1m |
| S8 | Bob's save waits; Alice saves | Alice's save attaches. Bob's attaches only to a window that carries no save, and a window he was not in was open, so it ends `WindowMismatch` | Bob's save ends 5s after it was registered |
| J1 | Alice writes `x` with key `fix-db`; Carol writes the unrelated `z`, no key, and saves; Alice saves `fix-db` | Two commits: Carol's `z` under her message, and Alice's `x` under hers, `Change: fix-db`. Both saves `Committed` | Each closes 2s after its save attaches |
| J2 | Alice (key `a`, object `x`) and Dave (key `b`, object `z`) alternate six writes | Two windows side by side; two commits, one per key. No `ChangeKeyChanged` | Each closes 5s after its own last write |
| J3 | Alice writes `x` with key `k`; Bob writes `z` with key `k`; Alice saves `k` | One window: author Alice, Bob a co-author. One commit of both, under Alice's message | Closes 2s after the attach |
| J4 | Alice writes `x`, no key; Bob writes `x`, no key | One window, Bob a co-author; one commit | Closes 5s after Bob's write |
| J5 | Alice writes `x` with key `a`; Bob writes `x` with key `b` | No join: Alice's window closes first (`PathConflict` here, with `x` in a file of its own; `UnprovenFootprint` in a kustomize folder), and Bob's opens under `b`. Two commits | Alice's closes at Bob's write |
| J6 | Where writes cannot be proven apart (a kustomize folder, a shared file; the test uses a placement template): Alice writes `x`; Carol writes the unrelated `z` | No join: Alice's window closes first (`UnprovenFootprint`), as under `Separate`. Two commits | Alice's closes at Carol's write |
| J7 | Bob's window holds `y`, no key; Alice's window has key `k` and holds `x`; Bob writes `z` with key `k` | Bob's window closes first (`JoinedAnotherWindow`) and commits `y`. Bob joins Alice's window: one commit of `x` and `z`, Bob a co-author | Bob's window closes at his write |
| J8 | Bob's save waits; Alice writes `x` with a commit message (a save is filed for it); Bob writes `x`, before or after Alice's filed request attaches | Bob joins the window, which carries the save Alice's write filed. His save is refused at once with `SaveInProgress`, naming it. The window commits under Alice's message, Bob a co-author | At Bob's write, in either order. #515 left it waiting, to end `WindowMismatch` |
| J9 | Alice's window holds `o3`; Bob applies `o1`, `o2`, `o3`, `o4` without a key | `o1` and `o2` open Bob's window. `o3` takes Bob into Alice's window, which closes his (`JoinedAnotherWindow`, a commit of `o1` and `o2`). `o4` follows him there. Two commits | An apply that touches someone's open change is split where it reaches it |
| J10 | Alice and Bob share a window holding `x`; Carol's window holds `y`; Bob writes `y`, no key | The object decides before the window Bob is in: the shared window closes (`JoinedAnotherWindow`) and commits for Alice and Bob, and Bob joins Carol's. Two commits, each with Bob a co-author | At Bob's write |
| J11 | Alice's window has key `k` and holds `x`; Carol's holds `z`; Bob writes `z` with key `k` | The key decides first: Bob joins Alice's window, and Carol's closes for the overlap (`PathConflict`). Two commits: Carol's `z`, then Alice's `x` and Bob's `z` | Carol's closes at Bob's write |
| J12 | Alice's window holds `x` and saves message "Alice's change"; Bob's holds `y` and saves "Bob's change"; Bob writes `x` with "Bob's change" | Alice's window refuses the join and closes (`MessageChanged`); Bob's window stays open and takes the write. Two commits, Bob's holding `x` and `y` under his message | At Bob's write |
| J13 | Eight people share a window holding `x`; a ninth person's window holds `y`; they write `x` | The full window refuses them and closes (`AuthorLimit`); their own window stays open and takes the write. Two commits | At the ninth person's write |
| J14 | Alice's window has key `k` and saves "Alice's change"; Carol's holds `z`; Bob's saves "Bob's change"; Bob writes `z` with key `k` and "Bob's change" | Alice's window refuses and closes (`MessageChanged`). The write is not sent on to Carol's window: it goes to Bob's own, which takes key `k`, and Carol's closes for the overlap (`PathConflict`) | At Bob's write |

## What it gives up

- **Concurrent runs under one identity (U8).** They share their author's one window and are cut
  where they interleave. A keyed save carries its message on its last window only; its earlier
  windows take the generated message and are listed in the save's status. An identity per run
  avoids the split, as a workaround: a service account names the actor correctly, and a key would
  name the run. Writes and saves already carry the key, so a later U8 would have its input. It would
  still need a way to opt into different grouping, and a save that finishes several windows.
- **Two tabs of one person (U7)** are cut where their writes interleave (S9).
- **Under `Join`, an apply that reaches someone's open change is split there** (J9). Joining by
  object follows each write, and an apply is many writes.
- **Under `Join`, people editing unrelated objects at the same time get a commit each** (U24).
  Writing at the same time in the same target is not taken as working together. People who want one
  commit across objects send one change key; a team that wants a history of its own uses a
  `GitTarget` of its own.
- **Under `Serial`, a person's change splits wherever someone else writes** (U33). That is the trade
  it makes for keeping the order of the writes.

## One window at a time

`spec.commit.window.concurrency` decides whether a target's windows may collect side by side
(U33). Concurrent windows keep a person's change in one commit while others write, and commit in
close order: unrelated work arriving as Alice₁, Bob₁, Alice₂ commits as Bob₁, then Alice₁ and Alice₂
together. A reader who bisects, or who reads `git log` as what happened in order, wants Alice₁, Bob₁,
Alice₂.

| Setting | Meaning |
| --- | --- |
| `Concurrent` (default) | Windows of people whose writes can be told apart collect side by side, and each commits when it closes |
| `Serial` | One window of the target collects at a time. A write that needs another window closes the open one first (`Serial`) |

`otherAuthors` stays independent: it decides whether a write may join the open window, and under
`Serial` a write that joins closes nothing. The contract is narrow: **`Serial` keeps concurrent
windows from reordering this target's observed writes into separate commits; writes within a window
may still be combined.** The order is the one the worker saw, which across watch streams need not be
the API server's ([A2](../future/commit-window-use-cases.md#a2-the-branch-queue-sees-inputs-in-the-order-the-api-server-accepted-them)).
Other targets on the branch keep their own setting. `idleTimeout: 0s`, a separate choice, closes a
window after each write, unless a save attached to it brings its own timers; a record of every
request is the API server's audit log.

It is an enum and not a number. A first sketch had `maxOpenWindows`, with 1 for this and 0 for a
commit per write. A number reads as a resource limit, a bound of 3 or 8 names no history anyone can
rely on, and 0 mixed a batching choice into an ordering one.

## What `Separate` promises

`Separate` promises that another person's write never enters your window. It does not promise that
your window stays open, and it does not close it either. Whether it closes depends on whether their
write could overlap yours, which the footprint rules of
[concurrent author windows](concurrent-author-windows.md) decide:

| The other person writes… | Your window |
| --- | --- |
| An object in a file of its own, in a plain folder | Stays open beside theirs |
| An object your window holds | Closes first (`PathConflict`) |
| Into a file of several objects, a kustomize folder, or a placement template | Closes first (`UnprovenFootprint`): overlap cannot be ruled out |

So with one object per file, people work side by side. In a kustomize repository, many real ones
included, `Separate` in practice means one person at a time. Under `Join` the same table holds for
unrelated writes; only a shared key or object turns a close into a join.

## Names

**People in a window.** The **author** is the first writer, fixed when the window opens, and
named as the commit's author. A **co-author** is anyone who wrote after them, credited with Git's
own `Co-authored-by`. **Participants** are both together: the people who may save the window.
"Contributor" is a forge's word and vague, and "joiner" names an act, not a role.

**The setting** is `spec.commit.window.otherAuthors: Separate | Join`. It names who the setting is
about, relative to the author, who is the one fixed person in a window. `Join` is the verb the docs
use for a write entering a window, and the doc comment says when it does. Rejected:
`grouping: PerAuthor | Shared`, which named the grouping rather than what happens to another
person's write; `window.coAuthors: Separate | Join`, since a co-author is by definition someone who
joined, so `coAuthors: Separate` contradicts itself; and `whenAnotherAuthorWrites`, which has no
single consequence to name.

**Under `window`.** The `GitTarget` block describes the whole window: who writes in it, and when it
closes. A save may never change who joins (principle 6), so `otherAuthors` is target-only, as
`attach` is request-only.

The doc comment as built, within the 76-character width `kubectl explain` prints whole (the
`concurrency` field beside it is in [gittarget_types.go](../../api/v1alpha3/gittarget_types.go)):

```go
// OtherAuthors decides whether another person's write may join an open
// window:
//
// - "Separate": never. Each commit has one author. The open window stays
//   open beside theirs while the two provably touch different files,
//   and closes first otherwise. A kustomize folder, a file of several
//   objects or a placement template proves nothing, so there people's
//   windows close one another.
// - "Join": when it is related to the window: it carries the window's
//   change key, or writes an object the window holds under no other
//   key. An unrelated write behaves as under "Separate". The first
//   writer is the commit's author, everyone after gets a Co-authored-by
//   trailer, and any of them can save the window. A person is in one
//   window at a time, and a commit names at most eight people.
//
// Omitted, "Separate". Only writes whose author is known join. Changing
// it closes the windows already open.
```

## As built

Pull request #515 built one window per person in this order: tests that pin the timing of a save
created from an annotation (S10 to S12, which passed against #514 unchanged), the fix for a save
overtaken by a write, the one-window rule, a record that follows the key its window takes, and S1 to
S9 as tests. The reference model follows the rule and agrees with the worker over 150 seeds of the
keyed and two-target profiles. Departures from the text:

- **Under `Join`, #515 made the whole `GitTarget` one group:** one window for everyone, which any
  write without a key joined. That is the behavior J1 and J2 show. #517 replaced it with the
  relationship table above ([the `Join` change](join-related-work.md)): `forWrite` looks for the
  window of the write's key, then one holding its object, then the window its author is in, and
  `closeBeforeJoining` checks the destination's refusals before it moves anyone.
- **There is no group type.** A write's own window is found by its `GitTarget` by name and
  namespace, its attribution outcome and its author (`ownedBy`), or by participation in a shared
  window. There is no structured group type and no
  matching on the target's UID: a recreated `GitTarget` is a spec change, which closes the old
  target's windows anyway (`TargetChanged`).
- **One check before joining, in a fixed order.** `closeBeforeJoining` looks at the one window:
  another key closes it first (`ChangeKeyChanged`), then another message (`MessageChanged`), then
  one person too many (`AuthorLimit`).
- **One predicate for the window a save would take** (`wouldSave`): its author's window, or a shared
  one they wrote in, with no key or the save's key. It decides attaching, `SaveInProgress` at
  registration, and the refusal of a waiting save that a write's message overtakes. So a keyed save
  keeps waiting while a keyless window is reserved for a filed save, and is refused only if a write
  then names that window with its key (S6).
- **A refused save finishes no change.** A request that ends `SaveInProgress` leaves the change's
  history to the save that took its place.
- **The record follows the key** through the `WindowWrite` update of the write that named the window.
  The record writer patches the `configbutler.ai/change-key` label of a record created before that,
  conditional on its resourceVersion.
- **The e2e specs that held two keys of one person open** now assert the rule.

Before #515, a change key opened a window of its own beside its author's others. A keyless save then
missed keyed work, a waiting save could end in an empty commit while its author's work sat in another
window, and a save filed earlier lost its window silently to one a write filed. One window per person
removes the first two, and the third is fixed under either model.

## Build plan

1. **#515 (built):** one window per person, as above.
2. **#517 (built), [the `Join` change](join-related-work.md):** the overtaken-save fix for a new
   participant (J8), joining by key and by object with `JoinedAnotherWindow`, `concurrency: Serial`,
   the sequences J1 to J14 and S7 rewritten, randomized tests of the three invariants and of the
   content that reaches Git, and the user docs.

## Deferred: namespace and label grouping

Grouping by namespace or by an object label would give one person several open windows again. So it
waits for a use case strong enough to bring back what that costs: a keyless save that finishes
several windows, with several commits, several messages and partial failures in its status. If one
comes, use a common value for objects that lack the label, rather than a group per unlabeled object.
Tell missing from empty, and define what a label change or a delete does. There is no grouping
template, and an expression language waits for a workflow that bounded options cannot serve.

## What this is not

- **Not a lock.** A key is a name. A key used again later starts a new change in all but name.
- **Not below one object.** Fields of one object go to one window.
- **Not across `GitTarget`s.** A commit stays within one target, and so within one cluster.
- **Not a way to declare or edit a window.** A client acts on a window only through a save; a
  `CommitWindow` stays a record the operator writes
  ([decision](../future/decision-commitrequest-and-commitwindow.md#declared-windows-rejected)).
