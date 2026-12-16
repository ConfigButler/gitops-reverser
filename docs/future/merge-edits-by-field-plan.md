# Plan: write the fields an edit changed, not the whole object

> **Status: proposed, not built.** A prototype works, see [what was tried](#what-was-tried).

Today every edit in the Kubernetes API writes the **whole object** to Git. So it also writes fields that nobody
edited, with whatever value the cluster had at that moment. That is how edits get lost.

The plan is to write only what the edit changed:

1. **Take what the edit changed:** compare the object before and after the edit. The watch delivers both.
2. **Put only those fields into Git.** Every other field stays as Git has it.
3. **When Git changed the same field, the Kubernetes API wins.**

## What it fixes

The cluster and Git start with `a1`, `b1`.

| What happens | Git today | Git with this plan |
|---|---|---|
| Alice sets `a2`, an apply writes `a1` back, Bob sets `b2` | `a1`, `b2`: Alice's edit is lost | `a2`, `b2` |
| Somebody pushes `b9`, and Alice sets `a2` before it is applied | `a2`, `b1`: the push is undone | `a2`, `b9` |
| Somebody pushes `a9`, and Alice sets `a2` | `a2` | `a2`: the API wins |
| Alice sets `a2`, an apply writes `a1` back, Bob sets `a3` | `a3` | `a3`: the last edit wins |

The first row is [a second edit before a `Repair`](../facts/second-edit-before-a-repair.md). The second row does not
even need an apply to go wrong: it can happen with every push to an object that somebody edits at the same time.

It also makes the history right. Today Bob's commit in the first row takes `a2` away, under his name. With this plan his
commit holds only `b2`.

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
- **Two edits in one commit window** are combined in the same way, instead of keeping only the last object.
- **The cluster follows.** The result in Git was never in the cluster in exactly that form. It gets there with the
  apply that follows a push or a `Repair`, as today. Until then, snapshots of the cluster are already discarded, so
  they do not undo the merge.

### When the whole object is still written

- The object is new, deleted or made again, or there is no version before.
- The document is encrypted. GitOps Reverser cannot read the fields in it, so a `Secret` gains nothing.
- The file and the cluster use another `apiVersion`.
- The last write of the object was refused or failed. Otherwise that edit would never be written again.
- The folder is **not** applied back. Nothing would bring the pushed field to the cluster there, so Git has to
  mirror the cluster, as today.

### Lists

A list whose items all have a unique `name` (containers, environment variables, volumes) is merged by item. So a push
of a new image and an edit of an environment variable both survive. Every other list counts as one field: when both
sides changed it, the API's list wins.

## What was tried

The prototype is about 165 lines. It runs the branch worker with a Git server:

- All four rows above give the planned result, also when both edits are in one commit window.
- A push that is found only because our own push is rejected is kept as well.
- After the merge, a second edit keeps the pushed field, and a snapshot taken before the apply is discarded.
- The existing tests of the Git, watch and controller packages pass, except four. Three pin the loss that this fixes.
  The fourth expects that a repeated write that changes nothing undoes a push. With this plan it does not, which is
  better.

It was not tried with an applier in a cluster, with a kustomize overlay of its own, or at scale.

## What can go wrong

- **A mix that does not work.** Each side was fine, and together they are not: a push sets `minReplicas: 5` and an
  edit sets `maxReplicas: 3`. Or a push makes a volume a `Secret` and an edit makes it a `ConfigMap`, and the result
  has both. The API server then refuses the object, and the apply fails until somebody fixes it. That is the same as
  after a bad push today, but nobody wrote this one. Whole objects do not have this problem, since the API server
  accepted them.
- **Setting the old value on purpose is not seen.** If Bob finds `a1` and saves `a1`, nothing changed for Kubernetes.
  Git keeps `a2`, and the `Repair` brings it back.
- **An apply that keeps failing.** After 5 minutes a snapshot of the cluster is used anyway, as today, and it
  writes whole objects.
- **Memory.** The version before is kept for every object in a folder that is applied back. For 5,000 small
  `Deployment`s that was 3.5 MiB as JSON and 28 MiB as Go objects, so it should be kept as JSON.
- **Reading Git has a trap.** One of our two YAML readers turns a plain `y` or `on` into `true`. The merge has to read
  with the one the writer uses, or it changes values that nobody edited.

## What we promise changes

This is a decision, and more than a fix. Two pages say the opposite today and change with it:

- [The architecture](../architecture.md#ground-rules): "only where an API edit and a Git commit touch the same
  **object** does the API's version win" becomes "the same **field**".
- [Field ownership](../spec/manifestedit-field-ownership-spike.md): "whole-object truth" holds for a folder that only
  mirrors. In a folder that is applied back, it holds again as soon as the apply is done. There is still no setting,
  and no list of fields that somebody owns. That page asks for a worked use case before this is reopened: the table
  above is it.

It also replaces the reason for [field-owned
windows](../design/window-field-ownership-and-apply-hold.md#part-1-a-window-owns-fields) for the most part. Two people
editing one object still get their windows closed one after the other, and each commit then holds only its own change.

## What to build

One PR, in this order:

1. **The merge**, as a function of its own, with its tests: maps, named lists, other lists, removed fields.
2. **The version before**, on every update, from live events and from every snapshot, also one that is discarded.
3. **Use it** when a document is written and when two edits fall in one window, with the exceptions above.
4. **The docs and the counter.** `apply_edits_possibly_lost_total` then counts only what still writes the whole object,
   such as a `Secret`.

Tests by use case, beside the four rows: a push and an edit of one container; two pushes and an edit; a field that one
side removes and the other changes; an edit after a refused one; a restart between two edits; a kustomize overlay; a
folder that is only mirrored. Then one e2e test with Flux on kcp and one with folder-apply, where a push and an edit
change two fields of one object.

## Considered: folder-apply skips an object that changed

An earlier version of this page had folder-apply leave an object alone when it changed since the apply was asked for. It
keeps an edit from disappearing for a moment in the cluster. But it works only with folder-apply, and a push to
the same object is still lost. With the merge nothing is lost anymore, so it is a possible refinement for later.
