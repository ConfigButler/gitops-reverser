# Design: shared changes, one commit with co-authors

Status: **built**, with the departures in [as built](#as-built): the setting is
`spec.commit.window.otherAuthors: Separate | Join`, and keyless writes share too. Raised on
2026-12-01, after keyed saves (#504) and windows of different `GitTarget`s side by side (#505). It
builds on both, and changes no rule of [concurrent-author-windows.md](concurrent-author-windows.md)
for a `GitTarget` that does not turn it on. The user guide is [sharing windows](../configuration.md#sharing-windows-speccommitwindowotherauthors).

A commit window holds one author's writes today. This page proposes a `GitTarget` setting that lets
several people work on **one change** and get **one commit**: the person who opened the window is
the commit's author, and everyone else who wrote in it is a `Co-authored-by` trailer. The default
stays as it is: a change is yours, and another person's write to it closes your window and commits
what you had.

## The problem

Two people sometimes build one change together: a pair editing the same app in a browser UI, a
reviewer fixing a value in a colleague's change before it is saved, an agent and the person driving
it under different identities. Today each of them gets windows of their own:

```mermaid
sequenceDiagram
    participant A as Alice
    participant B as Bob
    participant W as Branch worker
    A->>W: edit cm/a (key checkout-limits)
    Note over W: Alice's window opens, footprint {cm/a}
    B->>W: edit cm/a (key checkout-limits)
    Note over W: Bob's write overlaps Alice's window
    Note over W: Alice's window closes (path_conflict)
    Note over W: commit 1 by Alice: cm/a, generated message
    Note over W: Bob's window opens
    A->>W: CommitRequest "feat(shop): checkout limits", key checkout-limits
    Note over W: no window of Alice's with that key: NoWindow
    Note over W: Bob's window closes on its timers
    Note over W: commit 2 by Bob: cm/a, generated message
```

The change the two of them meant is one commit with Alice's message. Git gets two commits with
generated messages, and Alice's save finds nothing to finish. Nothing went wrong by today's rules:
a key is matched with its author, so nobody can join or save another person's change by copying its
key ([configuration.md](../configuration.md#saving-one-change-of-several)). That rule protects the
single-author case, and it is exactly what stops the shared one.

[Alternative 3 of concurrent-author-windows.md](concurrent-author-windows.md#alternatives) turned
down `Co-authored-by` for a different case: merging *unrelated* concurrent windows into one commit,
which would blur attribution nobody asked to blur. Here the people chose to work on one change, and
the target's owner chose to allow it.

## The proposal

A new field on `GitTarget.spec.commit`, `grouping`, with two values:

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
spec:
  commit:
    grouping: SharedChanges   # default Exclusive
```

- **`Exclusive`** (the default) is today's behavior: a window per `GitTarget`, author and change
  key.
- **`SharedChanges`**: a **keyed** write joins the open window of its `GitTarget` and change key,
  whoever opened it. A keyless write never opens or finds a shared window by key: it goes to its
  author's keyless window, as today, with one exception ([how writes join](#how-writes-join)): a
  participant's keyless write of an object the shared window already holds joins it.

Two things stay in every window's key, in both modes:

- **The `GitTarget`.** A commit never spans `GitTarget`s
  ([decision-commit-windows-per-gittarget.md](../future/decision-commit-windows-per-gittarget.md)).
- **The attribution class.** Only resolved authors share. A write whose author was not found
  carries no key anyway (the key arrives with the author, from the same audit event), and an applier
  (Flux, Argo CD) never becomes anyone's co-author.

The same story with `SharedChanges`:

```mermaid
sequenceDiagram
    participant A as Alice
    participant B as Bob
    participant W as Branch worker
    A->>W: edit cm/a (key checkout-limits)
    Note over W: window opens: author Alice, key checkout-limits
    B->>W: edit cm/a (key checkout-limits)
    Note over W: joins the window, Bob becomes a co-author
    B->>W: edit cm/b (key checkout-limits)
    Note over W: joins, footprint {cm/a, cm/b}
    A->>W: CommitRequest "feat(shop): checkout limits", key checkout-limits
    Note over W: the request attaches (Alice is a participant)
    Note over W: the window closes on the request's timers
    Note over W: one commit, author Alice, Co-authored-by Bob, her message
```

### Keeping it yours

Under `SharedChanges`, a change stays yours by not sharing its key: work keyless, or under a key
nobody else sends. Another person's write that overlaps your window then closes it first and
commits what you had (`path_conflict`), exactly as today. That is the cost of exclusivity, and it
is the behavior `Exclusive` already has for every change.

## The rules

### Who the commit credits

- **The commit's author is the window's first writer**, the author of the write that opened it.
  It is set when the window opens and never changes, so `CommitWindow.status.author` is final from
  the first status write on, as it is today. The author is established from audit facts,
  as every author is.
- **Every other participant is a co-author,** in the order of their first write to the window.
  A participant is a resolved author with at least one write in the window. Writing the same object
  twice, or several objects, adds a person once.
- **The saver does not become the author.** A save is a decision to finish, with a message; it does
  not move credit. A saver who is not yet a participant cannot save the change (below).
- **A split change can have a different author per piece.** When something closes a shared window
  early (a timer, a flush, an overlapping write outside the change), the next keyed write opens the
  next window, and its writer is that window's author. `status.earlierCommitWindows` on the save
  already names the earlier pieces.

### How writes join

- **A keyed write joins the open window of its `GitTarget` and key,** of any resolved author. The
  footprint rules are unchanged: the window's footprint is the union of every participant's writes,
  and a write that cannot sit beside another window still closes that window first.
- **A keyless write of an object a shared window holds joins it when the writer is a participant.**
  This extends today's rule (an author's keyless write of an object their own keyed change holds
  joins that change) from "the author" to "a participant". A keyless write of a non-participant to
  that object overlaps the window and closes it (`path_conflict`).
- **A keyed write under another key** that overlaps a shared window closes it, as two changes of
  one author do today.
- **The grouping a window opened under is part of its key.** Changing `spec.commit.grouping` is a
  generation change of the `GitTarget`, so its windows opened under the old generation close when
  the change reaches the worker (`target_changed`), and no window ever mixes the two modes.
  This proposal must retain that grouping choice for the window. #505's configuration-change
  boundary alone does not snapshot configuration: finalization resolves the current settings.

### How a shared change is saved

- **Any participant can save it.** A `CommitRequest` with `spec.changeKey` attaches to the shared
  window of its `GitTarget` and key when its author has written in that window. The author check in
  `sameAuthorAs` ([commit_request_attach.go](../../internal/git/commit_request_attach.go)) becomes a
  participant check for shared windows, and stays as it is for exclusive ones.
- **A save from someone who wrote nothing is refused** (`WindowMismatch`): their message would land
  on other people's commit with no write of theirs in it. They can write, and then save.
- **`SaveInProgress` is per `GitTarget` and key** for a shared change. When Alice and Bob both save
  it, the second save is refused while the first holds the window, which is the honest answer: the
  window carries one message.
- **`attach: Next`** binds to the next shared window of the key. The participant check runs when
  the request would attach; see [questions, answered](#questions-answered).

### What the commit says

- **`Co-authored-by: <name> <email>` lines,** one per co-author, built the way the author signature
  is built today (`authorName`, `authorEmail` in [commit.go](../../internal/git/commit.go)): the OIDC
  display name and email claim when present and safe, the Kubernetes username and a constructed
  address otherwise. GitHub and GitLab both render the trailer.
- **The operator appends them; a template cannot drop them.** Today every trailer is template data,
  and a `GitTarget` decides whether its templates print `.Trailers`. For co-authors that freedom is a
  hole: the Git author field names Alice alone, so a template that leaves the co-authors out credits
  Bob's edits to Alice with no trace in Git. The co-author lines are added after the rendered
  message, in its last trailer block when it ends with one and as a block of their own otherwise,
  because Git and the forges read trailers only from the last paragraph. Templates also get
  `.CoAuthors` (name, email, username) for prose such as "paired with".
- **A save's message may not carry a `Co-authored-by` line,** in either mode. `ValidateLiteralCommitMessage`
  already refuses the `Audit-`, `Change` and `Commit-Request` keys because the operator writes them;
  once it writes `Co-authored-by` too, a typed one could invent a co-author or hide among the operator's lines.

### What the record says

`CommitWindow` gains two things, both empty on exclusive windows:

- `status.coAuthors`: the co-authors, in the commit's order, each as `CommitWindowAuthor`.
- `status.objects[].requests[].username`: who made each request. On a shared window, "who changed
  which object" lives here; the commit names people, not their objects.

Per-object credit is therefore weaker than on an exclusive window, and only as durable as the
record. A record's request lists are cut first when its status outgrows its size limit
(`status.truncated`), and the record is deleted when its retention ends (48 hours by default). The
`Audit-ID-*` trailers stay in Git, but they name requests, not people: once the record is gone,
Git holds who took part (the author and co-authors) and not who changed which object. Keeping that
in Git needs the template data of [question 3](#questions-answered).

## Why a mode, and not a list of dimensions

The [grouping decision](commit-window-grouping.md) put this author policy beside the timers before
release, as `window.otherAuthors: Separate | Join`, and gives each group one open window. It defers
namespace and object-label dimensions, and adds no template. The mode below describes this
feature's original scope.

The first sketch was `grouping.by: [author, changeKey]`, with author as one option among others.
Only one combination is new: dropping `author` while keeping the key. Dropping both groups everyone
by time alone, which is the merge alternative 3 rejected. Keeping `author` and dropping the key
throws away what clients already send. Other dimensions people might want (by namespace, by an app
label) only **split** windows further: every resulting commit still has one author, so they need no
co-authors and no new trust rule, and they can be added later as a feature of their own. A list
would invite combinations that mean nothing; two named modes say what each does.

## Security: who can join

Under `Exclusive`, a key is a name: matching is author plus key, so copying a key
gets you nothing. Under `SharedChanges`, **a key is the change's whole identity**, and anyone who can
write to the target's source and send an `Audit-ID` header (a browser client, a script, an agent;
`kubectl` cannot) can join a change by sending its key. The consequences, and why they are
acceptable as an opt-in:

- **Joining is visible.** The joiner is a co-author in Git and in the record; their requests carry
  their username. Nobody can join anonymously, because unresolved writes carry no key.
- **Joining cannot take credit.** The author is the first writer, and a later participant never
  replaces them.
- **Joining can hold up a change, or put a write into someone's commit.** That is the feature. A
  team that does not want it keeps `Exclusive`, which is the default, and the owner of the
  `GitTarget` is the one who decides.
- **A key is not a secret,** and this design does not make it one. Keys are guessable names
  (`checkout-limits`), they appear in the `Change` trailer and on a record label.

## The three design statements

Checked against [commit-window-use-cases.md](../future/commit-window-use-cases.md#design-statements):

1. **Every commit is explainable from the branch queue.** Author and co-authors are a function of
   the writes in queue order: the first write's author, then each new resolved author in turn.
2. **API is the source of truth.** Grouping decides only how writes are cut into commits and who
   each one credits, never what Git converges to.
3. **One queue per branch; a commit stays within one `GitTarget`.** Unchanged: the mode is per
   `GitTarget`, and windows of different targets stay side by side.

## What this is not

- **Not keyless sharing.** A keyless write never opens or finds a shared window. The one keyless
  write a shared window takes is a participant's, of an object the window already holds.
- **Not across `GitTarget`s,** and so never across clusters, where one username need not be one
  person.
- **Not a lock or an access rule on keys.** A key stays a name; this changes who it matches.
- **Not field-level.** Precision stays one object; two participants writing one object leave its
  latest version, as one author writing it twice does today.
- **Not a change of author mid-window,** and not the saver taking credit.
- **Not grouping by namespace or label.** Splitting dimensions are a separate feature.

## Changes it needs

- API: `GitTarget.spec.commit.grouping` (enum `Exclusive`, `SharedChanges`; default `Exclusive`,
  so omitted means today). `CommitWindow.status.coAuthors`,
  `CommitWindowObjectRequest.username`. New optional fields, so not breaking
  ([UPGRADING](../UPGRADING.md) needs no entry).
- Worker: the window key gets the grouping; `forWrite` matches a shared window by `GitTarget` and
  key, and a participant's keyless write by object; the window keeps its participants in first-write
  order.
- Saves: a participant check for shared windows in `matchesWindow`, `sameSaver` and `foreignTo`;
  `changeHistory` keyed by `GitTarget` and key for shared changes.
- Commit: co-author lines appended after the template; `.CoAuthors` template data;
  `Co-authored-by` added to the keys a save's message may not carry.
- Docs: the definitions of commit window, change and change key in
  [definitions.md](../definitions.md) say "one author" and "matched with the author, never alone";
  both get a `SharedChanges` clause. [configuration.md](../configuration.md#saving-one-change-of-several)
  gets the mode and the security paragraph above.
- Tests: a two-author shared profile in the reference model, on its own rng so existing profiles
  replay unchanged; unit tests for the appended trailers with a template that omits `.Trailers`;
  one e2e spec with two users saving one change. Transitions each get a test of their own: a
  participant's and a non-participant's save, keyless write and keyed write under another key, in
  each window state; `attach: Next` binding before and after a second participant joins; and the
  grouping flipped in both directions while windows are open.

## Alternatives

1. **The saver is the author.** A save is deliberate, so it is tempting. But the saver may have
   written least, a save can come from a participant who only fixed a typo, and the author would
   change at the last moment, after the record already showed someone else.
2. **The participant with the most writes is the author.** Unstable until the window closes, and
   "most writes" counts retries and GUI keystrokes, not contribution.
3. **The first writer opts in per change,** with a second Audit-ID form (say `chgs-<key>.<n>`) that
   marks a change shareable. Finer than a `GitTarget` setting, and closer to "keep it yours" per
   change. It adds a second key grammar every client must learn, and a target owner still needs a
   way to forbid it. A later refinement on top of `SharedChanges`, if a client asks.
4. **Group by time across all authors.** Every write in a quiet period becomes one commit with
   co-authors. That is alternative 3 of concurrent-author-windows.md, and its reason holds:
   unrelated people's edits would share a commit they never chose.
5. **Keep it as is, and link the commits.** Two commits, each with the `Change` trailer, and a
   reader groups them. That is today. It leaves the save without a window to finish and the message
   on neither commit.

## Questions, answered

1. **`attach: Next` on a shared key** binds to the next window its author opens or joins (as
   built). A save from someone who has not written in a window closes nothing
   ([grouping, S7](commit-window-grouping.md#sequences)).
2. **"Saved by" in templates:** not now. Nobody has asked, and the request record names the saver.
3. **Per-object credit in templates:** the data is there (`.Resources[].Requests[].Username`), and the
   default template does not print it. Co-authors need no template: the operator appends a
   `Co-authored-by` line after every template whenever a window has them, so they show with no
   configuration.
4. **A cap on co-authors:** a commit names at most eight people (as built).

## As built

Built after [change carriers](change-carriers.md) (#513), which let any client name a change with
an annotation. The departures from the text above:

- **The setting is `spec.commit.window.otherAuthors: Separate | Join`**, beside the timers, with
  `Separate` the default. `Exclusive` suggested a lock, and `SharedChanges` that only keyed changes
  share, which is no longer true. The branch first built it as `spec.commit.grouping: PerAuthor |
  Shared`; it moved before any release ([why](commit-window-grouping.md#names)).
- **Keyless writes share too.** In a `Shared` target, writes without a key share one window, whoever
  makes them, as one person's writes always have: two people editing one ConfigMap get one commit,
  with no key to agree on first. This reverses "not keyless sharing" and takes up alternative 4 for
  a target that opts in. The rule is simpler to state: `Shared` takes the person out of the window's
  key, and nothing else changes. Keys still split: a keyed change is its own window, and a write
  under another key that overlaps it closes it first.
- **A keyless write of an object a keyed window holds joins it, whoever makes it,** not only a
  participant's. With keyless writes shared, the participant check would only send a newcomer's
  write to the shared keyless window, overlapping the keyed one and closing it.
- **No key is made up for a message.** The first build of change carriers keyed a message-only write
  `msg-<hash of the sentence>`. Under sharing, two people who typed the same sentence would have
  become one change's co-authors. A message-only write now saves the window without a key it joins,
  in either mode. One message per window stays: a co-author's write with another message closes the
  window first (`MessageChanged`). People share a change by sharing its key, or its window, not by
  annotating.
- **A save's message may carry `Co-authored-by`.** People type that line to credit a pair by hand.
  The operator's lines are appended whatever the message says, so refusing it protected nothing.
- **No `.CoAuthors` template field.** The trailers are automatic. Per-object credit is template data
  through each request record's `.Username`, which the default template does not print; the record
  shows it as `status.objects[].requests[].username`.
- **`attach: Next` binds to the next window of the key that its author opens or joins.** The
  participant check runs when the request would attach, so a save made before its author's first
  write waits, and attaches the moment that write joins the window.
- **A commit names at most eight people**: its author and seven co-authors. A ninth person's write
  closes the window first (close reason `AuthorLimit`) and opens the next window of its key, with
  them as its author. Eight is already more than a change has in practice, and the bound keeps what
  the window, its record and the change history keep of people small, without leaving anyone out
  of a commit they wrote in.
- **A shared target has one open window** (#515, the
  [grouping build](commit-window-grouping.md#build-plan)). Keys no longer split a shared target into
  windows side by side: the window takes the first key written in it, a keyless write joins it
  whatever object it touches, and a write of another key closes it for everyone and opens the next.
  The bullets above that speak of a key's window, or of a keyless write joining the keyed window
  that holds its object, describe #514.

The security paragraph above predates change carriers. `kubectl` can send a key now, with
`kubectl annotate` of `configbutler.ai/change-key`, and in a `Shared` target anyone who can write
to its objects joins its keyless window without one. It is still opt-in per `GitTarget`, and joining
is still visible.
