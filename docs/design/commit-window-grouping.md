# Commit window grouping

Status: **proposal.** Today's behavior is built on the branch in
[PR #514](https://github.com/ConfigButler/gitops-reverser/pull/514); nothing on this page is.

Recommendation, in three parts:

1. **One open window per group.** A group is one author on one `GitTarget` (or, where authors
   share windows, everyone on it). A change key no longer opens a second window beside the first. A
   write with another key starts the group's next window, and a write without a key never does.
2. **A save finishes its group's window.** A save without a key saves whatever its author has open,
   so "save my work" means what it says again.
3. **`spec.commit.window.otherAuthors: Separate | Join`**, beside the timers, in place of the
   scalar `grouping: PerAuthor | Shared` before it reaches a release.

Namespace and label grouping stay deferred, and [shorter timing defaults](commit-window-timing-defaults.md)
are a separate proposal. This narrows the [grouping discussion](../future/commit-window-use-cases.md#what-else-could-a-window-group-by)
and builds on [shared windows](shared-change-windows.md#as-built).

## Use cases

Each row is a situation a client or a demo has, and whether it needs one author to hold two open
windows on one `GitTarget` at once.

| # | Who, doing what | What they need | Two open windows of one author? |
| --- | --- | --- | --- |
| U1 | A person runs `kubectl apply`, then files a save (the README example) | One commit with their message | No |
| U2 | A person saves from a settings editor, with a reason; they have a second tab open | One commit per save. The client that does this already shows `SaveInProgress` for the second tab, and accepts it | No: the editor saves one change at a time |
| U3 | Several people edit different files at once ([concurrent author windows](concurrent-author-windows.md), built) | One commit each | No: one window per person |
| U4 | A room edits the same few objects ([k8s-trail](https://github.com/ConfigButler/k8s-trail)) | One commit naming everyone | No: one shared window |
| U5 | A person puts the reason on the write: `configbutler.ai/commit-message` or `kubernetes.io/change-cause` ([change carriers](change-carriers.md)) | The commit says why, with no separate save | No |
| U6 | Automation runs several jobs at once under one service account | One commit per run | **Yes** |

Only U6 needs it, and no client has asked for it. The client that asked for change keys asked for
*membership*: a way to say which writes belong to a save. It did not ask to keep two of one person's
changes open side by side.

U6 has a better answer than a key: one identity per run. A commit's author should name the actor
that made the change, and a run that shares its identity with other runs makes the author line
ambiguous before grouping comes into it. A run that shares one anyway gets commits cut wherever the
runs interleave. Their content is right and their grouping is worse, which is the kind of cost
[statement 2](../future/commit-window-use-cases.md#2-the-api-is-the-source-of-truth) allows: a window decides
how a change is cut into commits, never what Git converges to.

## Today: a change key opens a window of its own

A window is keyed by `GitTarget`, author and change key, or, with `grouping: Shared`, by `GitTarget`
and change key ([window_set.go](../../internal/git/window_set.go)). So one author has several open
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

## Proposal: one open window per group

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
- **A write with a key joins the window when the window has that key.** With another key, or when
  the window has none, the window closes first (new close reason `ChangeKeyChanged`, as
  `MessageChanged` does for a carried message). The write then opens the group's next window under
  its key.
- **Every other close keeps its meaning**: the timers, `PathConflict`, `AuthorLimit` (a ninth person
  in a shared window), the flush and the buffer limit.

A key now marks where a change starts. From there until another key or the window's end, the author's
writes belong to it. It still names the change in the message, the `Change:` trailer and the
`CommitWindow` record. It still links the windows of one change across closes
(`status.earlierCommitWindows`), and it still lets a save check that it finishes the change it means.
A key no longer keeps two of one author's changes open at once.

### Saves

- **A save without a key saves its group's open window**, whatever that window's key. This is
  "save my work".
- **A save with a key saves the group's window only when the window has that key.** Otherwise it
  waits for a window of that key, as it waits today when none is open. It ends `NoWindow` if none
  comes. With `CommitEmpty` the empty commit then records a change that really saw no writes,
  because the open window belongs to another change.
- **`attach: Next` closes the group's open window, whatever its key**, and waits for the next.
- **One save per group at a time** (`SaveInProgress`), as the
  [timing design](commit-timing-surface.md#attach-currentornext-or-next) already states per author.

The timing design says "the author's window" throughout. Under this rule that is true again, read as
"the group's window". It needs one amendment, for shared windows ([below](#shared-windows-a-save-acts-for-everyone-in-the-window)).

### What it gives up, and what it removes

Given up:

- **U6**: one identity running several changes at once. They are cut where they interleave, and a
  keyed save carries its message on its last window only; its earlier windows take the generated
  message and are listed in the save's status.
- **Two named changes at once in a shared target.** In a shared target a new key closes everyone's
  window. No use case combines sharing with several keys.

Removed from the worker: the held-object rule in `forWrite`; the split between the window a save
attaches to (`forRequest`) and the one `Next` closes (`ofChange`); `foreignTo`'s case for an author's
own other-key windows; and the per-key `sameSaver` and `savedBefore` matches. The change history
stays.

## Fix either way: a save overtaken by a write

When a write's message reserves a window that a waiting save would have attached to, the worker
should refuse the waiting save at once with `SaveInProgress`, naming the filed request. That keeps
the decision that a write's own message wins
([change carriers](change-carriers.md#as-built)) and removes the silent `NoWindow` and the empty
commit. The alternative is to let a save filed earlier win, on the grounds that it came first in the
queue. That reopens a settled choice, and no use case asks for it.

If the one-window rule is not adopted, the second defect needs its own fix as well. A save that
expires while its author has other windows open on the target should end with a reason of its own,
such as `OtherChangeOpen`, and list those windows in its `Ready` message. Like `WindowMismatch`, it
should never fall back to an empty commit.

## Shared windows: a save acts for everyone in the window

With `otherAuthors: Join`, a participant's save gives the window its message, replaces its timers,
and with `attach: Next` closes it, for every participant. A `CurrentOrNext` save also attaches,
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
| `grouping: PerAuthor \| Shared` (the branch) | Clear, but a scalar: adding a field later is a breaking change from a string to an object, which the `window` field already went through once |
| `grouping.authors: PerAuthor \| Shared` | An object, but `authors: PerAuthor` repeats itself |
| `grouping.otherAuthors: Separate \| Join` | Right words, but with namespace and label grouping deferred, `grouping` is an object for one field |
| `whenAnotherAuthorWrites: …` | Follows `whenNothingToCommit`, but there is no single consequence to name: the other person may already have a window, or a path conflict may close one |
| `window.coAuthors: Separate \| Join` | The word people see in Git, but a co-author is by definition someone who wrote in another person's window, so `coAuthors: Separate` contradicts itself. And `CommitWindow.status.coAuthors` is already the list of those people |
| **`window.otherAuthors: Separate \| Join`** | **Recommended** |

`otherAuthors` names who the setting is about, relative to the author, who is the one fixed person in
a window. `Join` is the verb the docs already use for a write entering a window. `Separate` is true
of the other person's write in every layout ([below](#what-separate-promises)). A likely third value
fits without strain: `JoinNamedChanges`, sharing only keyed changes, the original scope of
[shared windows](shared-change-windows.md).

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

## Open question

- **A keyed write into a keyless window: close, or adopt the key?** This page closes it, so a named
  change holds only what came after it was named. Adopting the key would keep one commit, and would
  move the author's earlier, unnamed writes into the named change.
