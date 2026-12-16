# Plan: folder-apply leaves an object alone when it changed since GitOps Reverser asked

> **Status: proposed, not built.** The problem is described in
> [a second edit before a `Repair`](../facts/second-edit-before-a-repair.md).

The Kubernetes API wins. So when somebody edits an object while an apply runs, the applier should not write over it.
folder-apply can do that, with a small addition: GitOps Reverser sends along which version of each object it
knew, and folder-apply skips an object that is no longer that version.

```text
Today:    Alice sets a2 -> the apply writes a1 -> Bob edits -> a2 is lost
Planned:  Alice sets a2 -> the apply skips it  -> Bob edits -> both are there
```

**Git ends up the same as today.** When a push and an API edit touch one object, the API's version already wins in
Git: the whole object is written over the pushed one. Today the cluster takes a detour to get there, through the
older value and a `Repair`. Without the detour there is nothing to lose.

## What we already have

| Needed | Already there |
|---|---|
| Know what each object held when we last looked | The branch worker sees every change, and the watch already compares a hash of the cleaned-up object to drop status updates |
| See the live object before writing | folder-apply reads every whole object before its dry run |
| Never write over a change made after that read | folder-apply writes with the `resourceVersion` it read. On a 409 it reads again |
| Skip one object and still keep it in the inventory | `configbutler.ai/reconcile: disabled` does that |

One thing is wrong for this case: after the 409, folder-apply writes anyway. It has nothing to compare the new
version with. That is the missing piece.

## How it works

1. **GitOps Reverser sends a base.** For each object it knows in the folder: the uid, the `apiVersion`, and a hash of
   the cleaned-up object. An object with an edit that is not in the commit yet is marked as edited.
2. **folder-apply compares, each time it reads an object:**

   | Live object | What folder-apply does |
   |---|---|
   | Its hash is the base's | Applies it, as today |
   | Its hash differs, or the base marks it as edited | Leaves it alone |
   | It is gone, the base has it, and folder-apply applied it before | Does not create it again: somebody deleted it |
   | The base does not know its uid | Applies it, as today |

   The same check comes before it prunes an object.
3. **The answer lists what was left alone.** The rest of the folder is applied, and the apply succeeds.
4. **GitOps Reverser pushes the edit and asks once more**, with the `Repair` that exists today. Git and the cluster
   then agree on the object, so that apply normally writes nothing.

**Why a hash and not the `resourceVersion`:** a status update changes the `resourceVersion` too. A `Deployment` that
keeps restarting would then never get its fix applied.

**Why only that object and not the whole apply:** one person who keeps editing would otherwise keep the whole folder
from being applied.

## What to build

One PR, in this order:

1. **The hash and the base.** Move the hash to a place both programs can use. The branch worker keeps uid,
   `apiVersion` and hash for each object, from every event and snapshot it decides, also the applier's own writes.
   No behavior changes yet.
2. **folder-apply.** `base` in the request, `kept` in the answer, and the check at every read: the first one, the one
   after a 409, and the one before a prune. The answer also gives the hash of each object it wrote, so the next base is
   right before the watch has delivered those writes.
3. **GitOps Reverser.** Send the base, ask for a `Repair` when the answer lists kept objects, log them, and count them
   as `kept` in folder-apply's object metric.
4. **The docs.** This is the first place where folder-apply is deliberately stricter than Flux, so its guide says so.

There is no new setting and no CRD change. Both sides ignore a JSON field they do not know, so an old version beside a
new one behaves as today.

### Tests, by use case

- Alice edits before the read, between the read and the write, and after the write.
- Alice edits and Bob edits after her: both values are in Git and in the cluster. This is the test that fails today.
- A push changes the object that Alice edits: hers wins. A push changes another object: it is applied.
- A `Deployment` gets status updates during the apply: it is applied.
- Somebody deletes an object during the apply: it stays gone. Somebody edits one that the commit deletes: it stays.
- A refused edit with `spec.onRefusal: Reapply` is still put back.
- A manifest says `autoscaling/v1` and the watch reads `autoscaling/v2`: it is applied.

## What can go wrong

- **The two hashes differ without an edit.** The object would be skipped at every apply. It is never overwritten, but it
  is never updated either. Two things guard against it: folder-apply reads the object in the `apiVersion` of the
  base, and an object kept twice with no new change seen in between counts as a failed apply. That makes it visible, and
  slows the retries down with the backoff that exists.
- **The change is in the cluster and we have not seen it yet.** Then it is skipped once, and the next apply gets it right.
- **Somebody creates an object while a commit adds one of the same name.** The base does not know it, so it is
  overwritten and repaired as today.

## The other way: merge, as krm-stream does

[krm-stream](https://github.com/ConfigButler/krm-stream) compares a base with two versions and merges them. The same can
be done here, and **it does not need the audit stream**. The watch delivers all three versions:

| | Version | Object |
|---|---|---|
| A | Alice's edit | `a2`, `b1` |
| Base | What the applier wrote over it | `a1`, `b1` |
| B | Bob's edit | `a1`, `b2` |

From base to B only `b` changed. Put on top of A that gives `a2`, `b2`, which is what everybody wanted. Audit is needed
for one thing only, and does it already: to know that the middle version is the applier's.

| | Skip the write (this plan) | Merge |
|---|---|---|
| Works with | folder-apply | Every applier |
| The edit in the cluster | Never disappears | Disappears until the `Repair` |
| What Git gets | An object that was in the cluster | An object we put together, which was never in the cluster |
| Somebody sets `a1` on purpose | Works | Ignored: it looks like no change |
| Two people edit one list | Works | One of them can lose |
| On a real conflict | There is none | krm-stream asks the person. We have nobody to ask |

The last rows are the reason to skip. krm-stream merges in front of a person, who sees the conflict and decides. GitOps
Reverser would have to decide alone, and [the architecture](../architecture.md#ground-rules) says that it never works out
what an object should be. It also had such a merge, and
[#554](https://github.com/ConfigButler/gitops-reverser/pull/554) removed it.

## What this does not solve

**Flux and Argo CD** have no place to send a base to. For them the edit is still overwritten, repaired, and possibly
lost, and `apply_edits_possibly_lost_total` counts that. If the count shows that it happens in practice, there are two
options: the merge above, or a policy in the API server that refuses the write (#62 in [TODO.md](../TODO.md)).
