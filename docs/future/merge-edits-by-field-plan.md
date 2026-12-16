# Plan: write the fields an edit changed, not the whole object

> **Status: proposed, not built.** A prototype works, see [what was tried](#what-was-tried).

Today every edit in the Kubernetes API writes the **whole object** to Git. So it also writes fields that nobody
edited, with whatever value the cluster had at that moment. That is how edits get lost.

The plan is to write only what the edit changed:

1. **Take what the edit changed:** compare the object before and after the edit. The watch delivers both.
2. **Put only those fields into Git.** Every other field stays as Git has it.
3. **When Git changed the same field, the Kubernetes API wins.**

**The promise:** in a folder that is applied back, an edit changes in Git only the fields it changed in the cluster.
It holds while GitOps Reverser has followed the object without a gap and the document can be merged. In every other
case the whole object is written, as today, and a change can still be lost:
[the full list](#when-the-whole-object-is-still-written).

## What it fixes

The cluster and Git start with `a1`, `b1`.

| What happens | Git today | Git with this plan |
|---|---|---|
| Alice sets `a2`, an apply writes `a1` back, Bob sets `b2` | `a1`, `b2`: Alice's edit is lost | `a2`, `b2` |
| Somebody pushes `b9`, and Alice sets `a2` before it is applied | `a2`, `b1`: the push is undone | `a2`, `b9` |
| Somebody pushes `a9`, and Alice sets `a2` | `a2` | `a2`: the API wins |
| Alice sets `a2`, an apply writes `a1` back, Bob sets `a3` | `a3` | `a3`: the last edit wins |
| Somebody pushes `a9`, and Alice sets `a2` and then `a1` again | `a1` | `a1`: she did set it, so the API wins |

The first row is [a second edit before a `Repair`](../facts/second-edit-before-a-repair.md). The second row does not
even need an apply to go wrong: it can happen with every push to an object that somebody edits at the same time.

### What the commits look like

**Every edit in the Kubernetes API ends up in an ordinary commit by the person who made it.** In the first row,
Alice's commit sets `a2` and Bob's commit sets `b2`. Today Bob's commit also takes `a2` away, under his name.

- **The apply's own write still gets no commit.** It holds older values from Git, so writing it to Git is how `a2` would
  be lost. It is no longer ignored, though: GitOps Reverser remembers it, and compares Bob's edit with it. That is how it
  knows that Bob changed only `b`.
- **There is no special message for a merge.** The commit holds exactly what its author changed, so it needs no
  explanation. A push that was kept is an earlier commit, with its own author. Alice and Bob have done what two people
  do who commit to the same file.
- **The log says it.** When Git held other values in the fields that were kept, the object in Git was never in the
  cluster in that form. The worker logs the object and those fields, for the case that
  [the mix does not work](#what-can-go-wrong).

## Why this is simpler than it was

The repository has a [deferred design](git-api-three-way-comparison.md) for this. It got stuck on one question: which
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
- **The cluster follows.** The result gets to the cluster with the apply that follows a push or a `Repair`, as today.
  Until then, snapshots of the cluster are already discarded, so they do not undo the merge.

The merge is a small function. **Keeping the version before right is the hard part**, and most of the review should go
there:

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

**A discarded snapshot has a cost.** A snapshot does not say who wrote an object. During an apply, a difference is most
likely the applier's, so it must not count as part of the next edit. But it can also be an edit that was made while the
watch was down. That edit then has to wait for the fresh snapshot, and an apply in between can write over it. Today the
next edit of the object would have brought it along.

### Several edits in one commit window

**The edits are put on Git one after the other, in the order they were made.** Comparing only the first and the last
version of the window is not the same, and it is wrong in two ways:

- **An edit that sets a value back would disappear.** Alice goes from `a1` to `a2` and back to `a1`, and Git holds a
  pushed `a9`. The first and the last version are equal, so `a9` would stay. In order, Git gets `a1`, the same as when
  both edits had a commit of their own.
- **An apply between two edits would hide the first.** Alice sets `a2`, an apply writes `a1` back, and Alice sets `b2`.
  Comparing the first version with the last shows only `b2`, and `a2` is lost.

So where a commit window ends does not decide what Git holds. The window does not need to keep every version: for each
field that changed, the last value is enough. A test then checks that this gives the same as putting the edits on Git
one by one.

One case stays as it is today: when the edits end at what Git already holds, there is nothing to commit. A push that is
found only after that is kept.

### Fields and maps

- **Both sides add to something that was not there:** both are kept. Nothing, an empty map and an empty list are the same
  starting point.
- **Git removed what the edit changed:** it comes back, whole, as the API has it. A part of it could be invalid.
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
needs only the types in folders that are applied back, reads them again when a CRD changes, and keeps only the
declarations: one document can be more than 1 MiB. When it cannot be read, every list is one field, and the log says so.

**When the items do not fit the declaration,** because a key is missing or occurs twice in one of the three versions
(before the edit, after it, and in Git), that list is one field too. A key that has a default is not missing: a file can
leave out `protocol: TCP`, which the cluster always fills in.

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
- **The file and the cluster use another `apiVersion`.**
- **The last write of the object was refused or failed.** Otherwise that edit would never be written again.
- **The folder is not applied back.** Nothing would bring the pushed field to the cluster there, so Git has to mirror the
  cluster, as today.

### After a restart

The first snapshot of a collection is used even when Git is ahead of the cluster, and this plan does not change that. No
apply is asked for before it is in Git, so waiting for an apply would never end. And nobody knows whether a difference is
a push that was not applied yet, or an edit that was made while GitOps Reverser was down. So the API wins, for whole
objects, and two things can be lost:

- a push that was not applied yet;
- an edit that an apply had written over, when its `Repair` had not run yet.

The snapshot is also the new version before, so the first edit after it is merged again. To do better, the versions have
to survive a restart. That belongs to the work on [restarts](../architecture.md#assumptions) (assumption 8).

## What was tried

The prototype is about 165 lines. It runs the branch worker with a Git server:

- The first four rows above give the planned result. The first one also does when both edits are in one commit window.
- A push that is found only because our own push is rejected is kept as well.
- After the merge, a second edit keeps the pushed field, and a snapshot taken before the apply is discarded.
- The existing tests of the Git, watch and controller packages pass, except four. Three pin the loss that this fixes.
  The fourth expects that a repeated write that changes nothing undoes a push. With this plan it does not, which is
  better.

It does not do everything on this page yet:

- It compares only the first and the last version of a commit window, so the fifth row gives `a9`.
- It matches list items by `name`, and does not read the schema.
- It ignores a new order of such a list, and puts every new item last.
- When both sides add a list or a map that was not there, it keeps only the API's.
- When the edit removes the last item of a list and the list is gone, it also removes the items that only Git has.

Reading the schema was tried apart from it, with `structured-merge-diff`: the Go library behind server-side apply, which
is already in our build. It matches container ports, volume mounts and the lists of a custom resource right, also when
the file leaves out `protocol`. **We should use it to read the declarations, and keep the merge itself our own.** As a
merge it does not follow the rules on this page:

- It does not see a new order, and puts every new item last.
- An item that Git removed comes back with only the fields that the edit changed.
- When the edit removes the last item, the items that only Git has go too.
- One field in the file that the schema does not know stops the merge of the whole object.

[krm-stream](https://github.com/ConfigButler/krm-stream) makes the same choice for edits in a browser: it takes the keys
from the schema, has a merge of its own, and treats every list without a key as one value.

Neither was tried with an applier in a cluster, with a kustomize overlay of its own, or at scale.

## What can go wrong

- **A mix that does not work.** We accept this one: keeping both changes cannot also promise that they fit together.
  Each side was fine, and together they are not: a push sets `minReplicas: 5` and an edit sets `maxReplicas: 3`. Or a
  push makes a volume a `Secret` and an edit makes it a `ConfigMap`, and the result has both. The API server then
  refuses the object, and the apply fails until somebody fixes it. That is the same as after a bad push today, but
  nobody wrote this one. Whole objects do not have this problem, since the API server accepted them.

  So the failure has to be easy to find. The applier reports the API server's error, the `GitTarget` gets an
  `ApplyFailed` event with it, and `apply_failures_total` counts it. The worker's log then says which fields came from
  Git. An edit or a push that corrects one of the fields solves it.
- **Setting the old value on purpose is not seen.** If Bob finds `a1` and saves `a1`, nothing changed for Kubernetes.
  Git keeps `a2`, and the `Repair` brings it back.
- **An apply that keeps failing.** Snapshots wait for it for 5 minutes at most. Then one is used anyway, as today, and
  it writes whole objects. That undoes the pushes that were not applied, also the good ones.
- **Memory.** The version before is kept for every object in a folder that is applied back. For 5,000 small
  `Deployment`s that was 3.5 MiB as JSON and 28 MiB as Go objects, so it should be kept as JSON.
- **Reading Git has a trap.** One of our two YAML readers turns a plain `y` or `on` into `true`. The merge has to read
  with the one the writer uses, or it changes values that nobody edited.
- **The schema is one more thing to read from the cluster.** It can be missing for a moment, or change with a CRD. Both
  make the merge of a list coarser or finer, and never write an item twice. Not checked yet: what kcp serves per
  workspace.

## What we promise changes

This is a decision, and more than a fix. **GitOps Reverser starts to use Git as a source of object content, and to work
out what an object in Git becomes.** [The architecture](../architecture.md#ground-rules) says today that it does neither.
These rules change, for a folder that is applied back:

| The architecture today | With this plan |
|---|---|
| "GitOps Reverser never reads Git as object state" | It reads the fields that an edit did not change from Git. What an edit changed still comes from the watch alone |
| It "never works out what an object should be" | It works out what Git should hold: Git's object with the edit on it. It does not check the result. The API server does, at the next apply |
| "only where an API edit and a Git commit touch the same object does the API's version win" | The same **field** |
| "Git is a mirror of the API's desired state" | It is again as soon as the apply is done |
| "Object content comes from the watch alone" | What an edit changed comes from the watch alone |

What stays: GitOps Reverser does not write to the cluster, audit only says who wrote a version, and a write by the
applier is never an edit.

These pages change too:

- [Field ownership](../spec/manifestedit-field-ownership-spike.md): "whole-object truth" holds for a folder that only
  mirrors. There is still no setting, and no list of fields that somebody owns. That page asks for a worked use case
  before this is reopened: the table at the top is it.
- [Bi-directional GitOps](../bi-directional.md#when-both-sides-edit-the-same-object),
  [API-first publication](../api-first-publication.md) and the [README](../../README.md) say that the API wins a whole
  object, and that there is no merge.

It also replaces the reason for [field-owned
windows](../design/window-field-ownership-and-apply-hold.md#part-1-a-window-owns-fields) for the most part. Two people
editing one object still get their windows closed one after the other, and each commit then holds only its own change.
One rule is different: that design drops a field that is set back in the same window, and this plan
[writes it](#several-edits-in-one-commit-window).

## What to build

One PR, in this order:

1. **The merge**, as a function of its own, with a test for every row and rule of [lists](#lists) and
   [maps](#fields-and-maps). It asks one question of the schema: how does the list or map at this path merge? Where the
   rules are the same, `structured-merge-diff` is an independent check of the result.
2. **The declarations**, from `/openapi/v3` of the source cluster.
3. **The version before**, with a test for every row of [its table](#how-it-works).
4. **Use it** when a document is written and when several edits fall in one window, with the exceptions above.
5. **The docs, the log line and the counter.** `apply_edits_possibly_lost_total` then counts only what still writes the
   whole object, such as a `Secret`.

Tests by use case, beside the five rows:

- a push and an edit of one container, and two pushes and an edit;
- a push and an edit of one custom resource, in a list that its CRD keys by another field than `name`;
- a value that is set and set back, in one window and in two, with a push to the same field;
- an apply between two edits in one window;
- an edit after a refused one;
- a restart between two edits, a restart before a push is applied, and a restart before a `Repair`: these pin
  [what is still lost](#after-a-restart);
- an edit that only a discarded snapshot shows;
- a push and an edit that do not fit together: the apply fails, and the event and the log name the object;
- a kustomize overlay, and a folder that is only mirrored.

Then one e2e test with Flux on kcp and one with folder-apply, where a push and an edit change two fields
of one object.

## Considered: folder-apply skips an object that changed

An earlier version of this page had folder-apply leave an object alone when it changed since the apply was asked for. It
keeps an edit from disappearing for a moment in the cluster. But it works only with folder-apply, and a push to
the same object is still lost. With the merge, the edit stays in Git and the `Repair` brings it back, so this is a
possible refinement for later.
