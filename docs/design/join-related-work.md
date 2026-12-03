# Join related work: improving `otherAuthors: Join`

Status: **plan**, written 2026-12-03 and not built yet. It changes what
`spec.commit.window.otherAuthors: Join` does before the setting reaches a release. #514 and #515 are
unreleased, so no user has relied on today's meaning. Release 0.60.0 waits for #515 already. This
plan proposes that it waits for this change too, so `Join` ships with the meaning it keeps. The
contract itself is on the [grouping page](commit-window-grouping.md); the use cases it answers are in
the [use-case catalog](../future/commit-window-use-cases.md#the-use-cases).

## What a user sees today

When people share windows, #515 made a commit group out of the whole `GitTarget`: there is one open
window for everyone, and a write without a key joins it, whatever it touches. Three runs on #515
(`de8ca5d6`) show what that means for the people involved. Two independent reviews reproduced the
first two, and one of them the third.

**A stranger joins a named change and saves it**
([U19](../future/commit-window-use-cases.md#several-people-separate-work)). In a `Join` target,
Alice starts change `fix-db` on the ConfigMap `x`. Carol, who knows nothing about it, edits the
unrelated ConfigMap `z` and saves her work.

| | What Git gets |
| --- | --- |
| Expected | Two commits: Carol's `z` under her message, and Alice's `x` under hers |
| #515 | One commit authored by Alice, holding `x` and `z`, with Carol's message and `Change: fix-db`. Alice's own save is refused with `SaveInProgress` |

**Two named changes cut each other on every write** (U20). Alice works on change `a` and Dave on change
`b`, in different files, alternating six writes.

| | What Git gets |
| --- | --- |
| Expected | Two commits, one per change |
| #515 | A window per write: each write closes the window before it (`ChangeKeyChanged`), so every write that changes something is a commit of its own |

**A participant's waiting save gets the wrong answer.** Bob files a save, which waits. Alice writes
with a commit-message annotation, which files a save of its own and reserves the window. Bob then
writes into that window. Bob is now a participant, and his save should be refused at once with
`SaveInProgress`, naming Alice's save. It waits instead, and ends `WindowMismatch`. The check that
refuses an overtaken save ([`attachAfterWrite`](../../internal/git/branch_worker.go)) runs when a
window takes a key. It does not run when a window gains a participant. This defect is independent of
the rest of the plan and is fixed first.

The first two follow from the design #515 was asked to build, so green tests cannot settle them.
They show that "wrote in the same `GitTarget`" is too weak a reason to share a commit. A commit is
what a reader reverts. Combining unrelated edits means one person's change can no longer be undone
without undoing someone else's.

## The contract

**Sharing follows a relationship the people can see: the same change key, or the same object.**
Writing in the same `GitTarget` is not such a relationship. Neither is a storage layout that cannot
prove two writes apart.

For a write by one person, while another person's window is open in a `Join` target:

| How the write relates to that window | What happens |
| --- | --- |
| The same change key | The write joins the window, whatever object it touches (U22, U25) |
| The same object, and the keys agree (equal, or one of them has none) | The write joins the window. A key the write carries names a window that has none (U23, U24) |
| The same object, under a different key | No join: the window closes first (`PathConflict`), as under `Separate` (U26) |
| Different objects, proven apart | No join: each person keeps a window, side by side (U19, U20) |
| Different objects that cannot be proven apart (a kustomize folder, a shared file) | No join: the window closes first (`UnprovenFootprint`), as under `Separate` (U15, U16) |

**A key decides before an object does.** Two different keys never share a window, even on one
object. A write whose key matches one window and whose object another window holds joins the
window of its key. The other window closes for the overlap.

**Who ends up in your commit never depends on how the repository stores files.** The layout still
decides whether two unrelated windows may stay open side by side, as it does under `Separate`. It
never makes someone a co-author.

**A person is in at most one window at a time.** When a write takes its author into someone else's
window, the author's own open window closes first, under the new close reason `JoinedAnotherWindow`
(`joined_another_window`). From then on their writes without a key go to the window they joined, as
a person's keyless writes always go to their one window. Membership ends when that window closes.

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

Under `Join`, every open window of a `GitTarget` keeps three properties. The rules above preserve
them, and the reference model checks them after every input:

1. A person is in at most one open window.
2. A change key names at most one open window.
3. An object is held by at most one open window. This is already true under `Separate`, because two
   windows holding one object overlap.

Properties 2 and 3 are what make the joining rule deterministic. A write has at most one window of
its key, and at most one window holding its object, so there is never a choice between candidates
to make by age or order.

## How a write finds its window

One function decides it. It runs after the footprint proofs, as every close before a write does
today:

```text
destination(write):
  if the write is unresolved, or the target is Separate:
      return the author's own window                       # #515, unchanged
  if the write has key k and a window has key k:
      return that window                                    # the key decides first
  if another window holds the write's object and the keys agree:
      return that window                                    # the same object
  return the author's own window, or none (open one)

admit(write):
  d := destination(write)
  if the author is in a window other than d: close it      # JoinedAnotherWindow
  close d first if the write may not join it               # ChangeKeyChanged, MessageChanged, AuthorLimit
  close every other window the write overlaps              # PathConflict, UnprovenFootprint
  join d, or open a window
```

A write that joins someone else's window, or names a window, may make a waiting save match it. When
that window is reserved for a save a write filed, the waiting save is refused with `SaveInProgress`
at once. That is the fix for the third finding.

## How the structure changes

On #515, the worker asks one question: "which window is this group's?" Under `Join` the group was
the whole target, so a single lookup sufficed. This plan keeps the person as the unit, as
`Separate` already does, and adds the relationship lookup only for `Join`. The code that chooses between one person's
windows, which #515 removed, stays removed.

| Piece | #515 | After |
| --- | --- | --- |
| Commit group | `admits`: the author's window, or under `Join` any resolved write's window on the target | Retired as a concept. `ownWindow`: the window the author is in (author or co-author), under both settings |
| Finding a write's window | `forWrite`, called again after each close in `admitWrite` | `destination`, computed once in `admitWrite` and handed to `appendLiveEvent` |
| Same key | Not looked up | `byKey`: the window of a key, under `Join` only |
| Same object | `holds`, used only by tests since #515 | `holds` again, through `byObject`: the window that holds the object |
| Moving a person | Not possible | Close the author's own window first, `JoinedAnotherWindow` |
| `closeBeforeJoining` | Checks the group's window: key, message, eight people | Checks the destination, with the same three cases in the same order |
| Overtaken saves | Refused when a write's message reserves a window, or a keyed write names it | Also when a write adds a participant to a reserved window |
| Saves | `wouldSave`, `saves`, `ofSaver`, `forRequest`, `foreignTo` | Unchanged: they already look at the window the saver is in |
| Change history | Shared changes keyed by target and key | Unchanged: invariant 2 makes target and key one change |

The honest balance: `Separate` and every save path stay as simple as #515 left them. `Join` gains
two lookups, one move and a precedence order. That is more code than #515's single group lookup. It
is the code a relationship needs, and it lives in one function with one table of tests.

### Files

- [`window_sharing.go`](../../internal/git/window_sharing.go): `admits` becomes `ownWindow` (by
  participation), and `byKey`, `byObject` and `destination` live here beside it.
- [`window_admission.go`](../../internal/git/window_admission.go): `admitWrite` computes the
  destination once, closes the author's other window, and returns the destination with the
  footprint.
- [`branch_worker.go`](../../internal/git/branch_worker.go): `appendLiveEvent` joins the
  destination it is handed. `attachAfterWrite` refuses overtaken saves for a new participant, and
  the new close reason joins `closedEarly` and the metric labels.
- [`window_set.go`](../../internal/git/window_set.go): `forWrite` goes. Its callers use
  `destination` or `ownWindow`.
- [`commitwindow_types.go`](../../api/v1alpha3/commitwindow_types.go): the close reason
  `JoinedAnotherWindow`. The `otherAuthors` doc comment in
  [`gittarget_types.go`](../../api/v1alpha3/gittarget_types.go) is rewritten. It still describes
  #514's windows per key.
- [`commitrequest_finalize.go`](../../internal/controller/commitrequest_finalize.go): the `Ready`
  note for a save whose window closed this way: "one of its people joined another window".

## Tests

The [sequences](commit-window-grouping.md#sequences) are the acceptance tests, one test per row, on
the default timers, as #515 does it. S1 to S12 stay. S7 changes so that Bob writes the object
Alice's window holds, since an unrelated write no longer joins. The `Join` rows J1 to J9 are new;
J1, J2 and J8 are the three findings above. Each new test is checked to fail with its rule disabled.

The reference model ([window_model_test.go](../../internal/git/window_model_test.go)) gains a `Join`
profile on its own random source, so existing profiles replay unchanged. It checks the three
invariants after every input, and generates the relationships: shared keys, shared objects,
different keys on one object, and unrelated writes in a kustomize folder.

The unit tests in [window_sharing_test.go](../../internal/git/window_sharing_test.go) that assume
target-wide joining are rewritten to the table. The e2e spec
([shared_windows_e2e_test.go](../../test/e2e/shared_windows_e2e_test.go)) needs no change: Bob labels
the Deployment Alice created, which is the same object. One spec is added: two people on unrelated
objects in a `Join` target get a commit each.

## Docs

User docs change in the same PR as the code, since they describe behavior that exists:

- [configuration.md](../configuration.md#sharing-windows-speccommitwindowotherauthors): the sharing
  section states the contract table, and the security paragraph names who can join (anyone who can
  send the key, or write the object).
- [definitions.md](../definitions.md): "commit group" goes. "Participant" stays, and "join" is
  defined by the relationship.
- [interpreting-metrics.md](../interpreting-metrics.md): `joined_another_window`.

The design pages are rewritten in this PR, use cases first: the
[use-case catalog](../future/commit-window-use-cases.md#the-use-cases), the
[grouping page](commit-window-grouping.md) and [shared windows](shared-change-windows.md).

## Build order

1. **The overtaken-save fix for a new participant**, with J8 failing first. Independent of the rest.
2. **`ownWindow` by participation**, with no behavior change under `Separate`.
3. **`destination`**: key, then object, then own window. The move with `JoinedAnotherWindow`, and
   the API enum value.
4. **Tests**: J1 to J9, S7 rewritten, the `Join` model profile, and the e2e spec.
5. **User docs and the CRD doc comment.**

Each step ends with `task lint` and `task test` green, and is pushed. CI runs e2e.

## What this does not do

- **Merge windows.** When a person moves, their own window commits what it holds. Merging it into
  the joined window would put their unrelated earlier edits into someone else's change.
- **Join by anything finer than an object.** Two people on different fields of one object share a
  window under `Join` and split under `Separate`, as today.
- **Change `Separate`.** Every rule here applies to `Join` only.
- **Read intent from the layout.** A kustomize folder keeps people one at a time, as it does under
  `Separate`, unless they share a key or an object.
