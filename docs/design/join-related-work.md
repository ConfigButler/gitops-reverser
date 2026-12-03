# Join related work: improving `otherAuthors: Join`

Status: **built** in [PR #517](https://github.com/ConfigButler/gitops-reverser/pull/517), stacked
on #515, 2026-12-03. It changes what `spec.commit.window.otherAuthors: Join` does before the setting
reaches a release, and adds `spec.commit.window.concurrency: Serial | Concurrent`. None of the PRs
involved (#514, #515, #517) is released, so no user has relied on the old meaning; release 0.60.0
waits for them. The contract is on the [grouping page](commit-window-grouping.md), and the use cases
it answers are in the [use-case catalog](../future/commit-window-use-cases.md#the-use-cases).

## What a user saw on #515

When people shared windows, #515 made a commit group out of the whole `GitTarget`: there was one
open window for everyone, and a write without a key joined it, whatever it touched. Three runs on
PR #515 (`de8ca5d6`) show what that meant for the people involved. Two independent reviews reproduced
the first two, and one of them the third.

**A stranger joins a named change and saves it**
([U19](../future/commit-window-use-cases.md#several-people-separate-work)). In a `Join` target,
Alice starts change `fix-db` on the ConfigMap `x`. Carol, who knows nothing about it, edits the
unrelated ConfigMap `z` and saves her work.

| | What Git gets |
| --- | --- |
| Expected | Two commits: Carol's `z` under her message, and Alice's `x` under hers |
| #515 | One commit authored by Alice, holding `x` and `z`, with Carol's message and `Change: fix-db`. Alice's own save is refused with `SaveInProgress` |

**Two named changes cut each other on every write** (U20). Alice works on change `a` and Dave on
change `b`, in different files, alternating six writes.

| | What Git gets |
| --- | --- |
| Expected | Two commits, one per change |
| #515 | A window per write: each write closes the window before it (`ChangeKeyChanged`), so every write that changes something is a commit of its own |

**A participant's waiting save gets the wrong answer.** Bob files a save, which waits. Alice writes
with a commit-message annotation, which files a save of its own and reserves the window. Bob then
writes into that window. Bob is now a participant, and his save should be refused at once with
`SaveInProgress`, naming Alice's save. It waited instead, and ended `WindowMismatch`: the check that
refuses an overtaken save ran when a window took a key, and not when it gained a participant.

The first two followed from the design #515 was asked to build, so green tests could not settle
them. They show that "wrote in the same `GitTarget`" is too weak a reason to share a commit. A
commit is what a reader reverts. Combining unrelated edits means one person's change can no longer
be undone without undoing someone else's.

## The contract

**Sharing follows a relationship the people can see: the same change key, or the same object.**
Writing in the same `GitTarget` is not such a relationship. Neither is a storage layout that cannot
prove two writes apart.

For a write by one person, while another person's window is open in a `Join` target:

| How the write relates to that window | What happens |
| --- | --- |
| The same change key | The write joins the window, whatever object it touches (U22, U25) |
| The same object, and the keys agree (equal, or one of them has none) | The write joins the window. A key the write carries names a window that has none (U23, U24) |
| The same object, under a different key | No join: the window closes first, `PathConflict` where the files are proven, `UnprovenFootprint` where they are not (U26) |
| Different objects, proven apart | No join: each person keeps a window, side by side (U19, U20) |
| Different objects that cannot be proven apart (a kustomize folder, a shared file) | No join: the window closes first (`UnprovenFootprint`), as under `Separate` (U15, U16) |

**A key decides before an object does.** Two different keys never share a window, even on one
object. A write whose key matches one window and whose object another window holds joins the
window of its key. The other window closes for the overlap (J11).

**The repository layout never establishes a relationship that lets someone join; it can close a
window before someone joins it.** A layout that cannot prove two writes apart closes their windows,
as under `Separate`, and never makes anyone a co-author. It can change who ends up together, though:
Alice writes `x`, Carol writes the unrelated `z`, then Bob writes `x`. In plain files Alice's window
survives Carol's write and Bob joins it; in a kustomize folder Carol's write closes it first, and Bob
opens his own.

**A person is in at most one window at a time.** When a write takes its author into someone else's
window, the window they were in closes first, under the close reason `JoinedAnotherWindow`
(`joined_another_window`), for everyone in it (J7, J10). Their later writes without a key follow
them into the window they joined, unless they write an object another window holds, which takes them
there. Membership ends when the window closes.

**A refused join leaves the writer where they were.** The window a write would join is checked
before anything moves. When it refuses the write (another commit message, `MessageChanged`, or a
ninth person, `AuthorLimit`), it closes, and the write goes to the window its author is in, which
stays open when its own key and message rules allow (J12, J13). It is never sent on to another
person's window, even one that holds its object; that window closes for the overlap instead (J14).
The first build looked the write's window up again after the refusal, and moved the writer into the
window holding its object, closing their own: a second review found it with three windows open.

**Joining decides how someone enters a window.** Someone already in a window keeps writing in it,
related or not, until they write the key or an object of another window (J9, J10).

Unchanged:

- `Separate` stays the default, and behaves exactly as #515 built it.
- A write whose author was not found never joins anyone, under either setting.
- One person's own writes follow #515's one-window rule: a key names a keyless window, and a
  different key closes it (`ChangeKeyChanged`).
- Saves follow #515's rules. A save without a key saves the window its author is in. A save with a
  key waits until that window has the key. Only a participant may save a shared window. Saves take
  turns per person and key, and one save attaches per window.
- At most eight people per commit (`AuthorLimit`). The first writer is the author, and the others
  are `Co-authored-by` lines no template can drop.

### Invariants

Under `Join`, the open windows of a `GitTarget` keep three properties after every write:

1. A person is in at most one open window.
2. A change key names at most one open window.
3. An object is held by at most one open window. This is already true under `Separate`, because two
   windows holding one object overlap.

Properties 2 and 3 make the joining rule deterministic. A write has at most one window of its key,
and at most one window holding its object, so there is never a choice between candidates to make by
age or order.

## How a write finds its window

`forWrite` decides it: under `Join`, the window of the write's key, then a window that holds its
object under a key that agrees, then the window its author is in; under `Separate`, only the last.
Admission runs after the footprint proofs, as every close before a write does:

```text
admit(write):
  own := the window the author is in
  d := forWrite(write)
  if d is another person's:
    if d refuses the write: close d; d := own              # MessageChanged, AuthorLimit
    else: close own; join d                                 # JoinedAnotherWindow
  if d is own and refuses the write: close it; d := none   # ChangeKeyChanged, MessageChanged
  close every other window the write overlaps              # PathConflict, UnprovenFootprint
  if d is none and the target is Serial: close its window  # Serial
  join d, or open a window
```

The destination is decided once and handed to the write: a refused join is not looked up again, so
it closes nothing of the writer's and sends them nowhere else. A write that joins someone else's
window, or names a window, may make a waiting save match it. When that window already carries a save
(one a write's message filed for it, or a request attached to it), the waiting save is refused with
`SaveInProgress` at once, whether the write named the window or made the save's author a
participant, and whichever came first (J8).

## One window at a time: `concurrency: Serial`

A second request came with the review: a target whose commits keep the order of the writes. The
first sketch was a number, `maxOpenWindows`; a number reads as a resource limit, and a bound of 3 or
8 names no history anyone can rely on. The choice is a policy, so it is an enum beside `otherAuthors`:

```yaml
spec:
  commit:
    window:
      concurrency: Serial     # omitted: Concurrent
      otherAuthors: Separate
```

| Setting | Meaning |
| --- | --- |
| `Concurrent` (default) | Windows of people whose writes can be told apart collect side by side, and each commits when it closes |
| `Serial` | One window of the target collects at a time. A write that needs another window closes the open one first (`Serial`) |

For unrelated work arriving as Alice₁, Bob₁, Alice₂, `Concurrent` commits Bob₁, then Alice₁ and
Alice₂ together; `Serial` commits Alice₁, Bob₁, Alice₂. That is the choice a user makes: a person's
change kept together, or the order of the observed work kept. `otherAuthors` stays independent: it
decides whether a write may join the open window, and under `Serial` a write that joins closes
nothing.

The contract is narrow on purpose. **`Serial` keeps concurrent windows from reordering this
`GitTarget`'s observed writes into separate commits; writes within a window may still be combined.**
It does not promise more:

- The order is the one the worker saw. Across watch streams the API server's own order is not
  guaranteed ([A2](../future/commit-window-use-cases.md#a2-the-branch-queue-sees-inputs-in-the-order-the-api-server-accepted-them)).
- Batching still collapses intermediate edits: five changes by one person can be one commit.
  `idleTimeout: 0s`, a separate choice, closes a window after each write, unless a save attached to
  it brings its own timers. So `Serial` has no "zero" value.
- It orders one target. Other targets on the branch keep their own setting.
- A record of every API request is the API server's
  [audit log](https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/).

## How the structure changed

On #515, the worker asked one question: "which window is this group's?" Under `Join` the group was
the whole target, so a single lookup sufficed. This change keeps the person as the unit, as
`Separate` already did, and adds the relationship lookups for `Join` only. The code that chose
between one person's windows, which #515 removed, stays removed.

| Piece | #515 | Now |
| --- | --- | --- |
| Commit group | `admits`: the author's window, or under `Join` any resolved write's window on the target | Retired. `ownedBy`/`ownWindow`: the window the author is in (author or co-author), under both settings |
| Finding a write's window | `forWrite`, the group lookup | `forWrite`: key (`sameKey`), then object (`sameObject`), then `ownWindow` |
| Same object | `holds`, used only by tests since #515 | `holds` again, through `sameObject` |
| Moving a person | Not possible | `closeBeforeJoining` closes the author's own window after the destination accepted the write, `JoinedAnotherWindow` |
| `closeBeforeJoining` | Checks the group's window: key, message, eight people | Returns the destination. `joinRefusal` checks it with the same three cases in the same order; a refused destination closes, and only the author's own window is checked next |
| Overtaken saves | Refused when a write's message reserves a window, or a keyed write names it | Also when a write adds a participant, and when the window's filed request has attached already |
| One window at a time | Only the worker's own fallback, branch-wide | `concurrency: Serial` per target, [window_serial.go](../../internal/git/window_serial.go) |
| Saves | `wouldSave`, `saves`, `ofSaver`, `forRequest`, `foreignTo` | Unchanged: they already look at the window the saver is in |
| Change history | Shared changes keyed by target and key | Unchanged: invariant 2 makes target and key one change |

`Separate` and every save path stay as simple as #515 left them. `Join` gained two lookups, one move
and a precedence order, which is more code than #515's single group lookup. It is the code a
relationship needs, and it lives in `forWrite` and `closeBeforeJoining`, with one table of tests.

## Tests

- **The sequences** of the [grouping page](commit-window-grouping.md#sequences), one test per row on
  the default timers: S7 rewritten (Bob writes the object Alice's window holds), and J1 to J13 in
  [commit_window_join_sequences_test.go](../../internal/git/commit_window_join_sequences_test.go).
  J1, J2 and J8 are the three findings; J10 to J14 came from the reviews (a move out of a shared
  window, a key against an object, the refused joins, and a refused join with a third window open).
  J8 covers both delivery orders: the write that joins before, and after, the filed request attaches.
- **`Serial`**: the Alice, Bob, Alice order under both settings, that a write which joins the open
  window closes nothing, and that it closes nothing of another `GitTarget` on the branch.
- **Content**: random writes in a `Join` target, drained, leave main holding the last value written
  to each object, checked against a plain map of the writes.
- **Invariants**: a randomized test drives four people, two keys and five objects through the worker
  under `Join`, and checks the three invariants after every write, plus that each write lands in the
  window its author is then in. The plan first asked for a `Join` profile in the reference model;
  the model has no shared windows, and reproducing their whole machinery there would double the code
  it checks, so the invariants are checked against the worker itself.
- Disabling each rule fails its tests: the participant refusal (J8, both orders), the move (J7, J10,
  invariants), the key lookup (J3, J11, invariants), the refused-join fallback (J14) and `Serial`.
- **Existing tests** in [window_sharing_test.go](../../internal/git/window_sharing_test.go) that had
  a second person write an unrelated object now have them write the shared one.
- **e2e**: [shared_windows_e2e_test.go](../../test/e2e/shared_windows_e2e_test.go) gains a spec in
  which two people create unrelated Deployments in a `Join` target and get a commit each.

## Docs

- User docs: [configuration.md](../configuration.md#sharing-windows-speccommitwindowotherauthors)
  (the relationship table, moves, refused joins, and
  [one window at a time](../configuration.md#one-window-at-a-time-speccommitwindowconcurrency)),
  [definitions.md](../definitions.md) ("commit group" replaced by "join"),
  [interpreting-metrics.md](../interpreting-metrics.md) (`joined_another_window`, `serial`), and the
  `otherAuthors` and `concurrency` doc comments.
- Design pages, use cases first: the [use-case catalog](../future/commit-window-use-cases.md#the-use-cases),
  the [grouping page](commit-window-grouping.md) and [shared windows](shared-change-windows.md).

## What this does not do

- **Merge windows.** When a person moves, their own window commits what it holds. Merging it into
  the joined window would put their unrelated earlier edits into someone else's change.
- **Join by anything finer than an object.** Two people on different fields of one object share a
  window under `Join` and split under `Separate`, as before.
- **Change `Separate`.** Every joining rule applies to `Join` only.
- **Read intent from the layout.** A kustomize folder keeps people one at a time, as it does under
  `Separate`, unless they share a key or an object.
- **Order the branch.** `Serial` orders one target's commits.
