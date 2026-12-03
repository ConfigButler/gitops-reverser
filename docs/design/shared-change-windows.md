# Design: shared changes, one commit with co-authors

Status: **built** in #514 as `spec.commit.window.otherAuthors: Join`, with the departures in
[as built](#as-built). Who may join a window is set by the [grouping page](commit-window-grouping.md#other-peoples-writes),
narrowed to related work in #517 ([the `Join` change](join-related-work.md)). This page
covers what happens once people share a window: whom the commit credits, who may save it, and what
Git and the record say. The user guide is [sharing windows](../configuration.md#sharing-windows-speccommitwindowotherauthors).

## Use cases

Some changes are made by more than one person, and they want one commit for it. From the
[catalog](../future/commit-window-use-cases.md#several-people-one-change):

| # | Who, doing what | What they expect |
| --- | --- | --- |
| U22 | A pair builds one change in a browser editor, both sending its change key | One commit naming both, under the message of whoever saves |
| U23 | A reviewer fixes a value in a colleague's open change | One commit, the reviewer a co-author |
| U24 | A workshop audience edits a handful of shared objects from their phones (k8s-trail) | A commit per burst on an object, naming everyone who changed it |
| U25 | An agent and the person driving it, under two identities | One commit naming both |
| U27 | Nine people write in one change | A commit names at most eight |

Without sharing, each of them gets windows of their own. When Alice and Bob both edit `cm/a` under
key `checkout-limits`, Bob's write closes Alice's window (`path_conflict`): Git gets two commits
with generated messages, and Alice's save finds nothing to finish. Nothing went wrong by the
`Separate` rules, which keep a commit to one author and treat a copied key as the copier's own
change. Those rules protect U13 and U19, and they are exactly what stops U22.

With `otherAuthors: Join` the same story is one commit:

```mermaid
sequenceDiagram
    participant A as Alice
    participant B as Bob
    participant W as Branch worker
    A->>W: edit cm/a (key checkout-limits)
    Note over W: window opens: author Alice, key checkout-limits
    B->>W: edit cm/a (key checkout-limits)
    Note over W: the same key: joins, Bob becomes a co-author
    B->>W: edit cm/b (key checkout-limits)
    Note over W: the same key: joins, footprint {cm/a, cm/b}
    A->>W: CommitRequest "feat(shop): checkout limits", key checkout-limits
    Note over W: the request attaches (Alice is a participant)
    Note over W: the window closes on the request's timers
    Note over W: one commit, author Alice, Co-authored-by Bob, her message
```

## Who joins

The [grouping page](commit-window-grouping.md#other-peoples-writes) has the rules. In short, under
`Join` another person's write joins a window when it carries the window's change key, or writes an
object the window holds under no other key. Someone who is not in the window never enters it by an
unrelated write: the repository layout never establishes a relationship, though a layout that cannot
prove writes apart can close a window before someone joins it. Someone already in the window keeps
writing in it, related or not, until they write the object or the key of another window ([J9,
J10](commit-window-grouping.md#sequences)). A write whose author was not found never joins anyone.

`Separate` stays the default. A team turns sharing on per `GitTarget`, where people edit the same
objects together.

## Who the commit credits

- **The commit's author is the window's first writer**, the author of the write that opened it.
  It is set when the window opens and never changes, so `CommitWindow.status.author` is final from
  the first status write on. The author is established from audit facts, as every author is.
- **Every other participant is a co-author,** in the order of their first write to the window. A
  participant is a resolved author with at least one write in the window. Writing the same object
  twice, or several objects, adds a person once.
- **The saver does not become the author.** A save is a decision to finish, with a message; it does
  not move credit. A saver who is not yet a participant cannot save the window (below).
- **A commit names at most eight people:** its author and seven co-authors. A ninth person's write
  closes the window first (`AuthorLimit`) and opens the next one, with them as its author (U27).
  Eight is more than a change has in practice, and the bound keeps what the window, its record and
  the change history keep of people small, without leaving anyone out of a commit they wrote in.
- **A split change can have a different author per piece.** When something closes a shared window
  early (a timer, a flush, an overlapping write outside the change), the next write opens the next
  window, and its writer is that window's author. `status.earlierCommitWindows` on the save names
  the earlier pieces.

## How a shared window is saved

- **Any participant can save it.** A save attaches to the window its author is in, as under
  `Separate` ([saves](commit-window-grouping.md#saves)). In a shared window that is everyone's
  work: a participant's save gives the window its message and replaces its timers for everyone in
  it.
- **A save from someone who wrote nothing in the window waits.** It attaches if its author then
  writes into the window. If no window of theirs comes, it ends `WindowMismatch` when another
  person's window was open, and `NoWindow` otherwise. Their message never lands on other people's
  commit with no write of theirs in it.
- **One save per window.** When two participants save, the second is refused with `SaveInProgress`
  while the first holds the window: the window carries one message.
- **`attach: Next` from a participant closes the window for everyone in it**, and waits for the
  author's next window. From someone who wrote nothing in it, `Next` closes nothing
  ([S7](commit-window-grouping.md#sequences)).

## What the commit says

- **`Co-authored-by: <name> <email>` lines,** one per co-author, built the way the author signature
  is built (`authorName`, `authorEmail` in [commit.go](../../internal/git/commit.go)): the OIDC
  display name and email claim when present and safe, the Kubernetes username and a constructed
  address otherwise. GitHub and GitLab both render the trailer.
- **The operator appends them, and a template cannot drop them.** The Git author field names the
  first writer alone, so a template that left the co-authors out would credit everyone's edits to
  that one person with no trace in Git. The lines are added after the rendered message, in its last
  trailer block when it ends with one and as a block of their own otherwise, because Git and the
  forges read trailers only from the last paragraph. A team trying `Join` sees them with no
  template work.
- **A save's message may carry its own `Co-authored-by` lines.** People type them to credit a pair
  by hand, and the operator's lines are appended whatever the message says.

## What the record says

`CommitWindow` has two things that are empty on a window of one person:

- `status.coAuthors`: the co-authors, in the commit's order, each as `CommitWindowAuthor`.
- `status.objects[].requests[].username`: who made each request. In a shared window, "who changed
  which object" lives here; the commit names only the people.

Per-object credit is therefore weaker than on a window of one person, and only as durable as the
record. A record's request lists are cut first when its status outgrows its size limit
(`status.truncated`), and the record is deleted when its retention ends (48 hours by default). The
`Audit-ID-*` trailers stay in Git, but they name requests, not people: once the record is gone,
Git holds who took part (the author and co-authors) and not who changed which object. Templates can
print it: each request record carries `.Username`, which the default template does not print.

## Security: who can join

Under `Separate`, a key is a name: matching is person plus key, so copying a key gets you nothing.
Under `Join`, two things let someone into a window:

- **Sending its change key.** Anyone who can write to the target's objects and set an `Audit-ID`
  header (a browser client, a script, an agent) or the `configbutler.ai/change-key` annotation
  (`kubectl annotate` included) can join a change by its key.
- **Writing an object it holds.** Anyone who can write that object joins the window, unless they
  send another key.

A team that needs a history of its own, apart from other people's commits, uses a `GitTarget` of its
own.

The consequences, and why they are acceptable as an opt-in:

- **Joining is visible.** The joiner is a co-author in Git and in the record, and their requests
  carry their username. Nobody joins anonymously: unresolved writes never join.
- **Joining cannot take credit.** The author is the first writer, and a later participant never
  replaces them.
- **Joining can put a write into someone's commit.** That is the feature. It takes a relationship
  someone could see coming: the key they chose to share, or the object they are editing. Writing
  something unrelated in the same target never does it.
- **A key is not a secret,** and this design does not make it one. Keys are guessable names
  (`checkout-limits`), shown in the `Change` trailer and on a record label. A team that needs a
  change kept to one person keeps `Separate`, which is the default, and the owner of the
  `GitTarget` decides.

## The three design statements

Checked against [commit-window-use-cases.md](../future/commit-window-use-cases.md#design-statements):

1. **Every commit is explainable from the branch queue.** Who joins is a function of the writes in
   queue order: their keys and objects. Author and co-authors follow from the same order: the first
   write's author, then each new resolved author in turn.
2. **The API is the source of truth.** Sharing decides only how writes are cut into commits and who
   each one credits, never what Git converges to.
3. **One queue per branch; a commit stays within one `GitTarget`.** The setting is per `GitTarget`,
   and windows of different targets stay side by side.

## Alternatives

1. **The saver is the author.** A save is deliberate, so it is tempting. But the saver may have
   written least, a save can come from a participant who only fixed a typo, and the author would
   change at the last moment, after the record already showed someone else.
2. **The participant with the most writes is the author.** Unstable until the window closes, and
   "most writes" counts retries and GUI keystrokes, not contribution.
3. **The first writer opts in per change,** with a second `Audit-ID` form that marks a change
   shareable. Finer than a `GitTarget` setting. It adds a second key grammar every client must
   learn, and a target owner still needs a way to forbid it. A later refinement, if a client asks.
4. **Everyone writing in the target shares one window.** Every write in a quiet period becomes one
   commit with co-authors. #514 did this for keyless writes and #515 for every write, and the
   [`Join` plan](join-related-work.md) withdraws it: a stranger's unrelated edit joined a named
   change and could save it (U19), and two named changes cut each other on every write (U20).
   Unrelated people's edits shared a commit nobody chose, which
   [alternative 3 of concurrent-author-windows.md](concurrent-author-windows.md#alternatives) had
   already turned down.
5. **Keep it as is, and link the commits.** Two commits, each with the `Change` trailer, and a
   reader groups them. It leaves the save without a window to finish and the message on neither
   commit.

## As built

Built in #514, after [change carriers](change-carriers.md) (#513), which let any client name a
change with an annotation. Departures from the first proposal, which this page no longer repeats:

- **The setting is `spec.commit.window.otherAuthors: Separate | Join`**, beside the timers, with
  `Separate` the default. The proposal had `grouping: Exclusive | SharedChanges`. `Exclusive`
  suggested a lock, and `SharedChanges` that only keyed changes share. The branch first built
  `spec.commit.grouping: PerAuthor | Shared`; it moved before any release
  ([why](commit-window-grouping.md#names)).
- **No key is made up for a message.** The first build of change carriers keyed a message-only write
  `msg-<hash of the sentence>`. Under sharing, two people who typed the same sentence would have
  become one change's co-authors. A message-only write saves the window it joins, in either mode.
  One message per window stays: a co-author's write with another message closes the window first
  (`MessageChanged`).
- **No `.CoAuthors` template field.** The trailers are automatic. Per-object credit is template data
  through each request record's `.Username`.
- **`attach: Next` binds to the next window its author opens or joins.** The participant check runs
  when the request would attach, so a save made before its author's first write waits, and attaches
  the moment that write joins the window.
- **Who joins moved twice.** #514 shared keyless writes target-wide and kept keyed changes apart;
  #515 made the whole target one window. #517 replaced both with the relationship rules of the
  [grouping page](commit-window-grouping.md#other-peoples-writes) ([the `Join` change](join-related-work.md)).
