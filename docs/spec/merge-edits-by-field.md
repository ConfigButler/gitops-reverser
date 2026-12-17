# An edit writes the fields it changed, not the whole object

> **spec**: current behavior. The code depends on this page; change one, change the other. Code: [`fieldmerge`](../../internal/fieldmerge/change.go);
> for folder-apply [`version_line.go`](../../internal/git/version_line.go),
> [`cluster_versions.go`](../../internal/git/cluster_versions.go) and
> [`applier_push.go`](../../internal/git/applier_push.go); for Flux and Argo CD
> [`object_versions.go`](../../internal/git/object_versions.go), [`object_edit.go`](../../internal/git/object_edit.go)
> and [`merged_objects.go`](../../internal/git/merged_objects.go). Index: [`../INDEX.md`](../INDEX.md)

A watch event carries a whole object, also the fields that nobody edited, with whatever value the cluster had at that
moment. Written to Git as it came, it takes other people's changes away. So in a folder that is applied back, GitOps
Reverser writes only what the edit changed:

1. **Take what the edit changed:** compare the object before and after the edit. The watch delivers both.
2. **Put only those fields into Git.** Every other field stays as Git has it.
3. **When Git changed the same field, the Kubernetes API wins.**
4. **When the API server refuses the two together, Git goes back to the version in the cluster.** That is logged and
   [counted](#when-the-api-server-refuses-the-two-together).

**The promise:** in a folder that is applied back, an edit changes in Git only the fields it changed in the cluster.
It holds when three things are true:

- **GitOps Reverser has followed the object without a gap,** so it knows the version before the edit.
- **The document can be merged.** An encrypted one cannot.
- **The audit facts arrive in time.** They tell the writes of Flux or Argo CD from edits. When the fact of such a write
  is late or missing, it looks like an edit that sets the older values back, and Git gets them
  ([why that is accepted](../what-we-do-not-do.md#keep-an-applys-edits-safe-when-an-audit-fact-does-not-arrive)).
  folder-apply lists its own writes.

Without the first two, the whole object is written, and a change can still be lost:
[the full list](#when-the-whole-object-is-still-written).

**folder-apply promises more:** an edit is never written over, and the merge with a push happens in the cluster instead
of in Git. [Its part of this page](#in-a-folder-that-folder-apply-applies) comes first. What follows it is for Flux and
Argo CD, but the rules for [maps](#fields-and-maps) and [lists](#lists), which are the same.

## In a folder that folder-apply applies

**Apply first, then push.** Somebody pushes `b9` while Alice's `a2` waits for its commit:

1. GitOps Reverser asks folder-apply to apply the push, and pushes nothing until the answer is in.
2. folder-apply puts `b9` in the live object, which holds `a2`, and the API server accepts the two together.
3. Alice's commit follows, with `a2` alone. Git holds what the cluster runs.

### What the branch worker remembers

For each object, the worker keeps the versions that Git and the cluster are still apart by, in order
([`version_line.go`](../../internal/git/version_line.go)):

```mermaid
flowchart LR
    G["Agreed<br/>a1, b9"] -- "Alice's commit: a2" --> C["Commit that waits<br/>a2, b9"]
    C -- "Bob's open window: c3" --> L["Live<br/>a2, b9, c3"]
```

**A commit writes the difference between two neighbors,** so it holds what its own author changed. **folder-apply takes
every difference from the agreed version for an edit,** and leaves it alone.

| What happens | What it changes |
|---|---|
| The watch or a snapshot shows the object | Live |
| A commit is pushed | Agreed becomes the version of that commit |
| folder-apply applied a push | The push goes through the whole line, but for the fields that were edited. folder-apply says what is agreed then, since it had the push and the edit both in hand |
| The API server, or GitOps Reverser, refuses something | Agreed stays. What was refused stays an edit |

Each side has one owner, and `resourceVersion` says what came first. So it does not matter whether the worker hears of a
write before or after the answer about it, and nothing has to wait for an event. The exception is an encrypted object,
which is written whole: the commit of an edit waits for the event of the push beside it, 10 seconds at most.

**After an apply that failed halfway,** some objects have the push and others do not. The worker then also keeps what was
agreed at the last commit that was applied. So a revert of that push takes out what was written, and a newer push wins
from the older one.

**An edit that no event told of has no author.** It happens when the watch starts again and a snapshot shows a change.
That change gets a commit by [an unknown author](attribution.md), and not a place in the commit of whoever edits the
object next.

An edit that is set back before its commit is no edit, and gets no commit.

### What folder-apply can still write over

Git's version is written, over any edit that is not in Git:

- **A type or namespace that no `WatchRule` watches,** and an object that only a label selector can pick and nobody saw
  yet. No edit of those would reach Git.
- **The file and the watch use another `apiVersion`.** The two versions cannot be compared.
- **The folder did not build before the push,** so nobody can tell what the push changed.
- **The `FolderApplier` gets another `targetNamespace` or `path`.** The waiting edits are pushed first. One that is made
  during that apply can be lost: the log says `An edit may be lost`, and `apply_edits_possibly_lost_total` counts it.
- **A refused edit, when `spec.onRefusal` is `Reapply`:** that is what it asks for. Every edit of the refused commit goes.

### When Git holds what no API server saw together

- **After an apply that failed,** edits go to Git beside a push that was not applied. The next apply is tried after 2
  seconds, and then after longer.
- **When two edits wait in two commits** and the push changed the field of the second: until that one is in, Git holds
  the pushed value beside the first edit.
- **When GitOps Reverser stops** while a push waits for its apply, the edits go out first.

After a restart, GitOps Reverser does not know which commit was applied last. Edits stay all the same. An object of a type
that is not watched, and whose file left Git meanwhile, is not deleted.

## Design choices and limits

This is built for configuration that people and programs edit through an API, and it
[puts speed, ease of use and truth before a guarantee for every race](../architecture.md#what-the-design-optimizes-for).

| We chose this | Why |
|---|---|
| The API wins when both sides changed one field | One rule that needs no person and no waiting |
| What an edit changed is what the watch shows: the object before it and after it, with what admission webhooks and defaults made of it | It is what the API server stored. What somebody meant cannot be seen |
| A list merges by item only when its type declares that, and a map that is declared atomic is one value | [Kubernetes declares both](#lists), and guessing would break some of them |
| Two changes that each were fine can be wrong together. Only a refusal by the API server is put back | Whether a configuration works is for the API server, health checks and people to say |
| Each object is merged and put back on its own | Kubernetes has no transaction over objects |

| A limit today | What it costs |
|---|---|
| Encrypted objects are [written whole](#when-the-whole-object-is-still-written) | A push to the same `Secret` that is not applied yet can be undone, and so can an edit that an apply wrote over |
| [A restart](#after-a-restart) or a gap in the watch loses the version before | The same, for the objects that differ at that moment |
| A schema that cannot be read makes every list one value | The API's list wins as a whole until it can be read |
| In one commit window, [a pushed item can land in another place](#several-edits-in-one-commit-window) | Order can matter, for init containers and environment variables |

Two things remain possible with all of this in place. **The cluster can run an older value for a moment,** when an
apply writes over an edit, until the `Repair`. And **what is put back or written whole can take a good change with
it,** which then has to be made again. A change that was committed is still in the history of Git. One that had no
commit yet, such as an edit just before a restart, may be gone.

## What it fixes

The cluster and Git start with `a1`, `b1`.

| What happens | Git with whole objects | Git with the fields an edit changed |
|---|---|---|
| Alice sets `a2`, an apply writes `a1` back, Bob sets `b2` | `a1`, `b2`: Alice's edit is lost | `a2`, `b2` |
| Somebody pushes `b9`, and Alice sets `a2` before it is applied | `a2`, `b1`: the push is undone | `a2`, `b9` |
| Somebody pushes `a9`, and Alice sets `a2` | `a2` | `a2`: the API wins |
| Alice sets `a2`, an apply writes `a1` back, Bob sets `a3` | `a3` | `a3`: the last edit wins |
| Somebody pushes `a9`, and Alice sets `a2` and then `a1` again | `a1` | `a1`: she did set it, so the API wins |

The first row is [a second edit before a `Repair`](../facts/second-edit-before-a-repair.md). The second row does not
even need an apply to go wrong: it can happen with every push to an object that somebody edits at the same time.

### What the commits look like

**Edits in the Kubernetes API end up in ordinary commits by the people who made them.** A commit holds what its author
changed in one [commit window](../configuration.md#the-commit-window-speccommitwindow), as the API server
stored it. In the first row, Alice's commit sets `a2` and Bob's commit sets `b2`. With whole objects, Bob's commit also
takes `a2` away, under his name.

- **The apply's own write gets no commit.** It holds older values from Git, so writing it to Git is how `a2` would
  be lost. GitOps Reverser does remember it, and compares Bob's edit with it. That is how it knows that Bob changed
  only `b`.
- **Not every edit has a commit of its own.** Several edits in one window become one commit that holds the last value of
  each field. An edit that leaves Git as it is has none. An edit whose author is not known in time is committed under
  [an unknown author](attribution.md), and a commit that [writes the whole object](#when-the-whole-object-is-still-written)
  can also hold values that its author did not touch.
- **There is no special message for a merge.** The commit holds its author's changes and nothing of the push, so it needs
  no explanation. A push that was kept is an earlier commit, with its own author. Alice and Bob have done what two people
  do who commit to the same file.
- **The log says it.** When Git held other values in the fields that were kept, the object in Git was never in the
  cluster in that form. The worker logs the object and those fields, as `keptFromGit`. A list of which Git has only
  another order counts too, as `spec.initContainers (order)`. Two spellings of one quantity, such as `1` and `1000m`, do
  not, and only where the type declares a quantity: in a `ConfigMap` they are two texts. In a custom resource, a quantity
  is a field with the `pattern` that `controller-gen` writes for one. `x-kubernetes-int-or-string` alone declares none.

## When the API server refuses the two together

Each side was fine, and together they can be refused: a push sets `minReplicas: 5` and an edit sets `maxReplicas: 3`.
Or a push makes a volume a `Secret` and an edit makes it a `ConfigMap`, and the result has both. Nobody wrote that
object, and every apply of the folder would fail on it until somebody noticed.

**GitOps Reverser then puts the object back to the version the cluster runs,** which the API server accepted as a
whole. It does so for an object that was merged and that the applier names as refused, and for no other:

| What happens | What Git gets |
|---|---|
| The API server refuses a merged object | The version in the cluster, in a commit by GitOps Reverser. The push to that object is dropped |
| The apply fails over another object, or before it wrote anything | Nothing. It says nothing about the merge, and the push may be good |
| Flux refuses the object in another commit than the one it was asked to apply | Nothing. Flux is asked again |
| The object was written, and its health check fails | Nothing. The cluster runs it already |
| Somebody pushed a newer commit meanwhile | Nothing yet. That commit may be the correction, so it is applied first |
| The `GitTarget` is suspended, or its folder cannot be written | Nothing yet. The next apply that refuses the object puts it back |
| Somebody edits the object meanwhile | Their commit first, and then the version in the cluster |

- **The commit says what was dropped:** `Put back <object> to the version in the cluster`, with the fields.
- **The log says why:** `An applier refused an object that holds an edit and a push together`, with the object, the
  fields as `droppedFromGit`, and the API server's reason.
- **`apply_merged_objects_total` counts it.** `outcome` is `written` for each merged object that was pushed, and then
  `applied` or `fell_back`. Alert on `fell_back`, and compare it with `written` to see how rare it is.

The applier names the object in its own way: Flux in the `Ready` message of the `Kustomization`, Argo CD in the sync's
result of each resource, and folder-apply in the reason of the run. An error that names no object is not acted on. Flux
does not name the API group, so when two merged objects differ in nothing else, neither is put back.

Two `GitTarget`s can hold one object, each in its own folder. What is refused or fails in one of them changes nothing for
the other.

What goes back is the whole object, so what is dropped can also be an earlier edit that the applier had written over.
The commit names that field too, and the edit's own commit is in the history.

## Why no common baseline is needed

There is a [deferred design](../future/git-api-three-way-comparison.md) for this. It got stuck on one question: which
version do Git and the cluster have in common? That is hard to know.

**When the API wins every conflict, we do not need to know it.** It is enough to know what the edit changed, and that
takes two versions from one watch. Nothing has to be known about Git, and the audit stream is not needed for it either.
Audit keeps its one job: telling who wrote a version, so the applier's own writes stay out of Git.

## How it works

- **The version before.** The branch worker keeps the last version it saw of each object, whoever wrote it. The
  applier's writes count too, and that is what solves the first row: Bob's edit is compared with the object after the
  applier wrote it, so only `b` changed.
- **The merge** happens in the one place where an existing document is written. A push that is found late makes the
  worker plan its writes again on the new commit, so the merge is made again there by itself.
- **The cluster follows.** The result gets to the cluster with the apply that follows a push or a `Repair`.
  Until then, snapshots of the cluster are discarded, so they do not undo the merge.

**Keeping the version before right is the hard part:**

| What the worker sees | What goes into Git | The version before is then |
|---|---|---|
| An edit | The fields it changed | The edited object |
| A write by the applier | Nothing | The object as the applier wrote it |
| A new object, or one that was made again | The whole object | That object |
| A deletion | The document is removed | None |
| A snapshot that is used | Whole objects | The objects in the snapshot |
| A snapshot that is discarded | Nothing. A fresh one is asked for | The objects in the snapshot |
| An edit whose write is refused or fails | Nothing | The edited object, and the next write is a whole object |
| Its own push is rejected | The same edits, on the new commit | The same |
| A restart | See [below](#after-a-restart) | None, until the first snapshot |
| The folder is no longer applied back | Whole objects, as in any folder that is only mirrored | None |

**A discarded snapshot has a cost.** A snapshot does not say who wrote an object. During an apply, a difference is most
likely the applier's, so it must not count as part of the next edit. But it can also be an edit that was made while the
watch was down. That edit then has to wait for the fresh snapshot, and an apply in between can write over it.

### Several edits in one commit window

**The edits are put on Git one after the other, in the order they were made.** Comparing only the first and the last
version of the window is not the same, and it is wrong in two ways:

- **An edit that sets a value back would disappear.** Alice goes from `a1` to `a2` and back to `a1`, and Git holds a
  pushed `a9`. The first and the last version are equal, so `a9` would stay. In order, Git gets `a1`, the same as when
  both edits had a commit of their own.
- **An apply between two edits would hide the first.** Alice sets `a2`, an apply writes `a1` back, and Alice sets `b2`.
  Comparing the first version with the last shows only `b2`, and `a2` is lost.

So where a commit window ends does not decide which fields and items Git holds. The window does not need to keep every
version: for each field that changed, the last value is enough. [A test](../../internal/fieldmerge/property_test.go)
checks that this gives the same as putting the edits on Git one by one.

**The place of a pushed item is the exception.** The test leaves order out when there is a push, because an item that
only Git has goes after the item that it follows, and that one can move or go:

| | Init containers |
|---|---|
| The cluster | `a`, `b` |
| Git, with a push that is not applied yet | `a`, `x`, `b` |
| The edits: first the order `b`, `a`, and then `a` is removed | `b` |
| Git, when each edit has a commit of its own | `b`, `x` |
| Git, when one window holds both | `x`, `b` |

The API's own items are in the API's order either way, and nothing is lost. But `x` runs before `b` in one case and after
it in the other. It takes a push that is not applied yet, a new order and a removal in one window, and nothing in the API
says where `x` belongs. The log names `x` as kept from Git. When the place of an item matters, look at the file after
such an edit, or change the order in Git.

One case writes nothing: when the edits end at what Git already holds, there is nothing to commit. A push that is
found only after that is kept.

### Fields and maps

- **Both sides add to something that was not there:** both are kept. Nothing, an empty map and an empty list are the same
  starting point.
- **Git removed what the edit changed:** it comes back, whole, as the API has it. A part of it could be invalid. A map
  that is there and empty was not removed, so only the changed field is put in it.
- **The edit removed what Git changed:** it goes, with everything in it. When Alice replaces a volume's `emptyDir` with
  a `configMap`, a pushed `emptyDir.sizeLimit` must not stay behind. The price: an edit that removes the last label also
  removes a label that was pushed in the meantime.
- **Some maps are one value.** Kubernetes declares that too (`x-kubernetes-map-type: atomic`), for a `secretKeyRef` or a
  label selector. The API's map then wins as a whole, so a reference is never half of one and half of the other.

### Lists

**Kubernetes already says how each list merges, in the schema of its type.** Server-side apply uses the same
declaration, and it works for custom resources as well:

| `x-kubernetes-list-type` | How we merge it | For example |
|---|---|---|
| `map`, with its keys in `x-kubernetes-list-map-keys` | By item, matched on those keys | Containers and environment variables by `name`, volume mounts by `mountPath`, container ports by `containerPort` and `protocol` |
| `set` | By value: what the edit added or removed | Finalizers |
| `atomic`, or not declared | As one field: when both sides changed it, the API's list wins | `args`, the `subjects` of a `RoleBinding` |

A push of a new image and an edit of an environment variable then both survive.

**We do not guess from a field called `name`.** Of the 67 keyed lists in the built-in types of our test cluster, only 27
have `name` as their key. Two mounts of one volume have the same `name`, so guessing would not merge them. And the
subjects of a `RoleBinding` have names, while Kubernetes says the list is one value. A custom resource gets a better merge
when its CRD declares the key, and that improves server-side apply at the same time.

**Where the declaration comes from.** The cluster that the object lives in serves it at `/openapi/v3`, per group and
version, for built-in types and custom resources alike. Every authenticated user may read that by default. The worker
needs only the types that are edited in folders that are applied back, and keeps only the declarations: one document can
be more than 1 MiB. It reads them at the first edit, and again when the hash of the document changes, which it looks
at with each refresh of the API resource catalog: at a CRD change, and every 30 seconds. The first edit of a type waits
for its document for 5 seconds at most. While a document cannot be read, every list is one field, and the log says so.

**When the items do not fit the declaration,** because a key is missing or occurs twice in one of the three versions
(before the edit, after it, and in Git), that list is one field too. A key that has a default is not missing: a file can
leave out `protocol: TCP`, which the cluster always fills in. The exception is a required key whose default is empty or
zero: the built-in types declare that for keys the API server never fills in, so it counts as no default.

For a list that is merged by item:

| What happens | What Git gets |
|---|---|
| Both sides change one item | The item, merged by field |
| The edit removes an item that Git changed | The item goes: the API wins |
| Git removed an item that the edit changed | The item comes back, whole, as the API has it |
| Only Git has the item | It stays, also when the edit removes every item that the API had |
| The edit changes the key of an item, such as its name | The old item goes, also when Git changed it, and the new one is written as the API has it |
| The edit adds an item | It goes after the item that it follows in the API, or first when there is none |
| The edit changes the order | The API's order. An item that only Git has goes after the item that it follows in Git |
| Only Git changed the order | Git's order |

**A new order is an edit,** because it can change what runs: init containers run in their order, and an environment
variable can only use the ones above it.

The API server can leave out a list that became empty. So a list that is gone counts as an empty list, and a list that
ends up empty is written as the API has it: empty, or not there.

### When the whole object is still written

Nothing is merged here. A push to the object that is not applied yet can be undone, and so can an edit that an apply
wrote over:

- **There is no version before:** the object is new or made again, or GitOps Reverser just started.
- **A snapshot of the cluster is used.** That happens after a start, for a type or namespace that is watched for the first
  time, and when applies have kept snapshots waiting for 5 minutes.
- **The document is encrypted.** GitOps Reverser cannot read the fields in it, so a `Secret` gains nothing.
- **The watch or the file uses another `apiVersion`** than the version before.
- **The last write of the object was refused or failed,** or its `GitTarget` was suspended. Otherwise that edit would
  never be written again.
- **The folder is not applied back.** Nothing would bring the pushed field to the cluster there, so Git has to mirror the
  cluster.

### After a restart

The first snapshot of a collection is used even when Git is ahead of the cluster. No
apply is asked for before it is in Git, so waiting for an apply would never end. And nobody knows whether a difference is
a push that was not applied yet, or an edit that was made while GitOps Reverser was down. So the API wins, for whole
objects, and two things can be lost:

- a push that was not applied yet;
- an edit that an apply had written over, when its `Repair` had not run yet.

The snapshot is also the new version before, so the first edit after it is merged again. To do better, the versions have
to survive a restart. That belongs to the work on [restarts](../architecture.md#assumptions) (assumption 8).

## What can go wrong

- **A mix that the API server accepts and that does not work.** Keeping both changes cannot promise that they fit
  together, and only [a refusal](#when-the-api-server-refuses-the-two-together) is put back. The log line of the merge
  names the fields that came from Git.
- **A good push that is dropped.** The API server can refuse a merged object for a reason that lies in neither side, such
  as a quota that is full. The push then has to be made again. The commit and the log name it. An API server that gives
  no answer, or fails itself, refuses nothing, and neither does an admission webhook that cannot be called.
- **A field that a push removed** is not seen as a difference, because a file usually leaves out what the API server
  fills in. Items of a keyed list, and their order, are. So an object that is refused only since a push removed a
  plain field is not put back.
- **Setting the old value on purpose is not seen.** If Bob finds `a1` and saves `a1`, nothing changed for Kubernetes.
  Git keeps `a2`, and the `Repair` brings it back.
- **An apply that keeps failing.** With every applier, snapshots wait for it for 5 minutes at most. Then one is used
  anyway, and
  it writes whole objects. That undoes the pushes that were not applied, also the good ones.
- **Memory.** The version before is kept for every object in a folder that is applied back. For 5,000 small
  `Deployment`s that is 3.5 MiB as JSON and 28 MiB as Go objects, so it is kept as JSON. An encrypted type is not kept.
- **The schema is one more thing to read from the cluster.** It can be missing for a moment, or change with a CRD. Both
  make the merge of a list coarser or finer, and never write an item twice.

## How it is tested

- [`fieldmerge_test.go`](../../internal/fieldmerge/fieldmerge_test.go) has a case for every rule of
  [maps](#fields-and-maps) and [lists](#lists). [`property_test.go`](../../internal/fieldmerge/property_test.go) checks
  thousands of random `Deployment`s with the declarations of a real API server (the order of items only when nothing was
  pushed), also against `structured-merge-diff`, the
  library behind server-side apply, where the rules are the same.
- [`merge_edits_test.go`](../../internal/git/merge_edits_test.go) and
  [`merged_objects_test.go`](../../internal/git/merged_objects_test.go) run the branch worker with a Git server, one test
  for each use case on this page, and check what Git holds and what each commit changed.
- [`window_model_test.go`](../../internal/git/window_model_test.go) compares the worker with an independent model over
  random inputs.
- [`applier_push_test.go`](../../internal/git/applier_push_test.go) has a test for each use case with folder-apply.
- **[Scenarios](../../internal/git/testdata/folder-apply) are short scripts of what people and programs do,** such as "Alice
  edits, somebody pushes, the apply fails halfway". Each is one that went wrong once. They run on a fake cluster, and with
  the real folder-apply on a real API server.
- [Random scenarios](../../internal/git/folder_apply_model_test.go) look for new ones. `task test-model-search` runs
  hundreds, `task test-model-replay` shows one, and `task test-model-shrink` makes a failure as short as it can, to keep
  as a scenario.
- [`version_line_test.go`](../../internal/git/version_line_test.go) checks that the worker believes the same whatever it
  hears first.
- [The folder-apply e2e](../../test/e2e/folder_apply_e2e_test.go) has a real API server refuse a push and an edit of a
  `HorizontalPodAutoscaler`, and [the kcp e2e](../../test/e2e/source_cluster_e2e_test.go) pushes and edits one object with
  Flux applying.

`structured-merge-diff` reads the declarations, and the merge itself is our own. As a merge the library does not follow
the rules on this page: it does not see a new order, it puts every new item last, and one field that the schema does not
know stops the merge of the whole object.
