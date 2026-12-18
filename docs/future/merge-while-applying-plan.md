# Plan: folder-apply merges a push into the live object

> **Status: all [three steps](#steps) are built:** folder-apply merges, GitOps Reverser asks it first, and the merge
> in Git for Flux and Argo CD is gone. How it works is in [the
> spec](../spec/merge-edits-by-field.md#how-a-push-and-an-edit-meet).

**The Kubernetes API is the source of truth, so an apply must never take an edit away.** Today it does: folder-apply
writes Git's version over the edit, and a `Repair` brings the edit back later. And when a push and an edit meet, Git
gets the two together before any API server accepted them.

Both go away when the merge happens where the write happens: in folder-apply, against the live object.

```text
Today:    push b9 -> Git gets a2 + b9 -> the apply writes it -> refused? -> Git is put back
          Alice edits during the apply -> written over -> Repair -> her edit is back
Planned:  push b9 -> folder-apply puts b9 in the live object, which holds a2 -> accepted -> Alice's a2 goes to Git
```

## The idea: a push is a draft

The voter app already works this way, through [krm-stream](https://github.com/ConfigButler/krm-stream). Somebody types
in a form while the object changes underneath, and Save sends only their changes, with the version they were made on.
After a `409` it reads again, merges again and sends again.

**A pushed commit is such a draft, and the apply is its Save button:**

| | Voter | folder-apply |
|---|---|---|
| Base | The last object from the server | The last version of the object in the cluster that Git had too |
| Draft | What the person typed | That version, with what the push changed |
| Incoming | The object as it is now | The object as it is now |
| Save | Only at the version that was merged | Only in the content that was merged: a status update does not matter |
| It changed meanwhile | Read, merge, send again, three attempts | Read, merge, send again, three retries |
| Both changed one field | Ask the person | **The API wins** |

The last row is the only difference that matters. Nobody sits in front of an apply, so one fixed rule decides. It is
the rule we have today.

## What folder-apply does with an object

It writes only objects that the push changed:

| The push | The object in the cluster | folder-apply |
|---|---|---|
| Changed it | Was not edited | Writes the push's change |
| Changed it | Was edited in other fields | Writes the push's change, and the edit stays |
| Changed it | Was edited in the same field | Keeps the edit in that field, and writes the rest |
| Changed it | Was deleted | Leaves it deleted |
| Changed it | Was deleted and made again (another `uid`) | Leaves it as it is |
| Deleted it | Was edited | Keeps it ([why, and how you see it](#a-push-deletes-an-object-that-somebody-edited)) |
| Deleted it | Was not edited | Deletes it |
| Added it | Does not exist | Creates it |
| Added it | Was made by somebody too, and is not in Git | Writes the push's fields that the object does not have |
| Did not touch it | Anything | Writes nothing, or only [its mark](#what-building-step-1-showed) |

**"Edited" means: in a way that is not in Git yet.** An edit that was committed before the push is part of what the push
started from, so the push may change or delete it. A status update is no edit.

The API server checks each merged object as a whole, in the dry run that each stage starts with. When it refuses one,
**the cluster keeps running what it ran**, with the edit in it.

## What changes in GitOps Reverser

**Apply first, then push.** Today the worker puts the waiting edits on top of a push, pushes the result, and asks for an
apply. For folder-apply the order turns around:

```mermaid
sequenceDiagram
    participant D as Developer
    participant G as Git
    participant W as Branch worker
    participant F as folder-apply
    participant K as API server
    participant P as Alice
    P->>K: a2
    K-->>W: a2, b1: waits for its commit
    D->>G: push b9
    W->>G: fetch
    W->>F: apply the push, with what it changed from
    F->>K: read: a2, b1
    F->>K: write a2, b9, only at that version
    K-->>F: accepted
    F-->>W: done
    W->>G: Alice's commit: a2
```

Git then holds `a2`, `b9`, which the cluster runs already.

**Alice's commit holds only what she changed.** GitOps Reverser compares her version with the version before it, and puts
that difference on the document in Git. That is what it does today, and it becomes much simpler: an apply no longer
changes the object back in between, so one comparison for each commit is enough. It needs no list of edits for each
event, and no record of what did not reach Git.

Writing the whole object would be simpler still, but then every edit also brings the API server's default values into
the file, under the name of whoever made the edit.

**When the API server refuses the two together,** the push to that object is taken back in a commit by GitOps Reverser
that names the fields, and Alice's commit follows. The mix is never in Git. A push that is refused on its own, with no
edit waiting, stays in Git as today: whoever pushed it has to correct it.

**The request gets two fields,** and the answer one:

| Field | Holds |
|---|---|
| `before` in the request | The files that the push changed, as they were before it. With `files`, this shows what the push changed |
| `known` in the request | For each object that the push changed, the last version in the cluster that Git had too |
| `kept` in the answer | The objects and fields where the edit won, without values, for the log, the commit and a metric |

[The protocol](folder-apply-protocol.md#what-the-push-changed) has them in full.

`before` and `known` are set when the worker finds a push, and kept until an apply of it succeeds. So a second push, or
a restart of folder-apply, does not lose them.

**Why `known`, when `before` is there.** The API server fills in defaults. A push that adds `replicas: 3` to a file
without `replicas` meets a live `replicas: 1` that nobody set. Compared with the file, that looks like an edit, and the
push would be lost. Compared with `known`, it is no change. The branch worker already keeps the last version of each
object, and has to hold on to it while an edit of that object waits for its commit. For a `Secret` there is no `known`:
folder-apply decrypts `before` and uses that.

## What becomes simpler

For a folder that folder-apply applies:

- **No `Repair`.** An apply no longer writes over an edit, so there is nothing to bring back.
- **No edit lost to a second edit, also for a `Secret`.** folder-apply can read the encrypted file, so it can merge it.
  The merge in Git cannot.
- **No taking over of `kubectl`'s fields** at each apply. What a push removed is known from the push, and no longer from
  who owns the field.
- **One comparison for each commit** in GitOps Reverser, in place of the edits it collects for each event today.
- **Less to write.** An object that the push did not touch needs no dry run and no write.

**The merge itself exists.** It is [`fieldmerge`](../../internal/fieldmerge/change.go), used twice: put the push's change
on `known`, and then put the API's change on that. Its rules for lists and maps stay the same. It also says
[which fields were in conflict](../facts/krm-stream-and-fieldmerge.md#what-gitops-reverser-can-take-from-krm-stream).

What stays: the list of what an apply wrote. Without it, a late event of that write could undo a newer push.

## The same merge in krm-stream

krm-stream protects an edit **until** somebody saves it, and this plan **after** that. Its merge is TypeScript, so there
is no code to share. It gives the same content as `fieldmerge` in 4,989 of 5,000 random cases, and
[both sides can learn something](../facts/krm-stream-and-fieldmerge.md). This plan takes two things from it:

- The merge returns the conflicts, with the value that lost. `kept` names the fields, and leaves the values out.
- After a `409`, compare the `uid` first, and merge again from the push.

## Flux and Argo CD

**Decided: B, and maybe C as a last step.** People also run GitOps Reverser in a cluster of their own, where Flux or Argo
CD is already there. They keep working as in v0.64.0, without a merge.

They write Git's version over an edit, and they have no place for a base to merge with. For them,
[#575](https://github.com/ConfigButler/gitops-reverser/pull/575) merges in Git instead. It is in `main`, and about 6,500
lines: 2,300 of code, 3,400 of tests, and the rest documentation. That is a lot to keep for appliers that still write over
the edit first.

| | A. They keep the merge in Git | **B. Only folder-apply merges** | C. Only folder-apply applies back |
|---|---|---|---|
| Flux and Argo CD | As now, with #575 | As in v0.64.0: whole objects, default values included, and a `Repair` | Deploy what nobody edits through the API. The `FluxClaim` and `ArgoCDClaim` go |
| An edit during an apply | Written over, then put back | The same | Stays |
| A second edit before the `Repair` | Both are kept | **The first is lost.** The log and a metric say so | Both are kept |
| A push to an object that somebody edits | Both are kept | **The push can be undone**, and nothing counts that | Both are kept |
| Ways to merge | Two | One | One |
| Code | All of #575, and this plan on top | About 1,000 lines of #575 go, with their tests | Also about 4,000 lines of code and 9,000 of tests |

The numbers for B and C are estimates. For C they count only the files that are named after Flux or Argo CD.

### B: what it means

- **Nobody has to change anything** to keep Flux or Argo CD, and the claims stay.
- **The promise differs for each applier,** and the docs have to say it in one table: with folder-apply an edit is never
  written over, and with Flux or Argo CD it can be, and then a push or an edit can be lost.
- **It is a step back from what is in `main`.** Flux and Argo CD lose what #575 gave them. When 0.65.0 is released before
  that, the [upgrade notes](../UPGRADING.md) have to say so.

### C: what we win

- **One promise.** An edit is never written over, for everybody. Today the answer starts with "which applier do you have?"
- **The hard parts go:** suspending and resuming a `Kustomization`, switching automated sync off and back, finding out
  who the applier writes as, and telling its writes from edits with audit facts. Audit then only names authors, and a
  missing fact costs a name instead of an edit.
- **Less to test.** The slow end-to-end specs that run Flux and Argo CD in both directions go.
- **Our first product goes the same way.** gitops-api already plans to take Flux out of its customers' path.

### C: what it costs

- **A team has to take a folder away from Flux or Argo CD** before people can edit it through the API. Today they keep
  their applier and add a claim. This is the largest cost: "it works with what you have" is an important reason to try it.
- **Such a folder loses what folder-apply does not do:** Helm, `postBuild`, `patches`, `dependsOn`, health checks, hooks,
  the Argo CD page of the application, and SOPS with a cloud key instead of age.
- **We own the applier.** A bug in it is ours, and it is young: v0.64.0 is its first release.
- **Nothing stops a Flux `Kustomization` that applies the same folder** by itself. It writes over edits, and Git then gets
  the older value. Without a claim we no longer hold it, so the `GitTarget` has to detect this and say it.

**Flux and Argo CD do not disappear.** They keep installing everything else, folder-apply and its `FolderApplier`s too.
GitOps Reverser still mirrors a cluster that they deploy to. Only a folder that is changed from both sides gets another
applier.

### The order

1. **Build the live merge for folder-apply.** Flux and Argo CD do not change, and use the merge of #575 until step 2.
2. **Then B: take the merge in Git away from Flux and Argo CD,** with its fallback.
3. **Maybe C,** when it turns out that nobody needs it, or that two promises are too hard to explain.

The order matters: the other way round, folder-apply would lose its merge before it has the new one.

folder-apply then does something that Flux does not. [Its plan](folder-apply-plan.md#the-bar-is-flux) says "what Flux
does, and no more", and this is a deliberate exception: not losing an edit is what this product is for.

## A push deletes an object that somebody edited

| | The edit wins (decided) | The deletion wins |
|---|---|---|
| The rule | The same everywhere: the API wins | An exception to it |
| What can go wrong | An object that should be gone keeps running, and may cost money or leave access open | An edited object is gone, with what it ran. A deletion cannot be undone in the cluster |
| To correct it | Delete it again, in Git or in the cluster | Create it again from the history of Git. The edit was never in Git, so it is lost |
| Who notices | Nobody, unless we say it | Whoever made the edit |

**The edit wins, because that mistake can be corrected.** It is also rare: only an edit that was not in Git yet when the
push came counts, so normally one from the last seconds. The second attempt normally works, since the edit is in Git by
then. A program that writes an object all the time is the exception: it can keep an object alive at every attempt.

It is annoying for the person who pushed, because their commit succeeded and the object is still there. So it must be easy
to see:

- **In Git:** the file comes back in a commit by GitOps Reverser, `Keep <object>: it was edited while its deletion was
  applied`, with who edited it. The edit's own commit follows.
- **In the log:** the object, the commit that deleted it, and who edited it.
- **In a metric:** see below.

## What we count

**Deletions get a metric of their own,** `folder_apply_not_deleted_total`. It counts every object that left the folder and
was not deleted, by `FolderApplier` and `reason`:

| `reason` | The object is still there because |
|---|---|
| `edited` | Somebody edited it. Counted once for each push |
| `refused` | The API server refused the deletion. The run fails with `PruneFailed`, and each attempt counts |
| `protected` | It is a `Namespace` or a CRD, or its annotation says so |
| `other_owner` | Another applier applies it, or somebody made it again under the same name |

Today `refused` is only visible as a failed run, and the last two only in the log.

**`apply_push_dropped_total` counts what else a push did not get.** It counts each object once for each
push, by `GitBranch` and `what`:

| `what` | Means |
|---|---|
| `field` | The push and an edit changed the same field, and the edit stayed |
| `object` | The push changed an object that was deleted in the cluster |
| `refused` | The API server refused the push and the edit together, and the push to the object was taken back |

Alert on `edited` and `refused` deletions: somebody thinks that an object is gone. The others are for a dashboard. A rising
`field` count says that people and Git work on the same settings, and that is a conversation between teams.

## What can still go wrong

| Case | What happens |
|---|---|
| A push waits for an apply that cannot run, because the folder does not build | After the failed apply, edits go to Git with the push's change in them. The mix can then be in Git before it was accepted |
| Two edits of an object wait in two commits, and the push changed the field of the second | Between the two commits, Git holds the pushed value beside the first edit |
| A `Secret` has edits waiting when a push to it is applied | GitOps Reverser cannot read the file, so it writes the last version once, in the last editor's commit. When that apply fails, the edit undoes the push |
| Somebody pushes a correction of an edit while an earlier push is still not applied | The correction wins when the edit is in Git. Otherwise the API's value wins, also when the push is newer |
| GitOps Reverser restarts with a push that is not applied | `known` is gone, and the cluster's version wins as a whole, as today |
| A file of a type that GitOps Reverser does not follow leaves Git while it is down | The object is not deleted: nobody can tell that a push took it out |
| `spec.onRefusal: Reapply`, and the refused commit held more than one edit | All of its edits are put back |
| The file and the watch use another `apiVersion` | No merge: Git's version is written, as today |
| An encrypted custom resource gets a value for a field that had its default until now | The default wins: it looks like an edit, since the file did not hold it, and GitOps Reverser keeps no other version of an encrypted object. `kept` names the field |
| The folder of the commit applied last no longer builds: its files cannot be decrypted any more, say | Nobody can tell what the push changed. folder-apply writes nothing (`BeforeNotBuilt`); the edits are pushed, and then the whole folder is written |
| GitOps Reverser does not follow a type that is in the folder | Git's version is written, as today: no edit of it would reach Git |
| Somebody edits an object faster than folder-apply can write | The apply fails after three retries, and is asked again. A status update does not count: [the write tests the content](idea-content-version.md#what-we-do-the-write-says-what-it-depends-on), and not the version |
| An object that the push deletes changes faster than folder-apply can delete, also only in its status | The same. A deletion can only test the version |
| Two changes are accepted together and do not work together | Nothing notices, as today |

**The price is a short wait.** An edit that is made while a push waits reaches Git after the apply instead of before it.
It is live in the cluster all the time.

## What was tried

A throwaway test ran the merge with `fieldmerge` against a real API server:

- A push changed an image, and an edit changed an environment variable between folder-apply's read and its write. The
  write got a `409`, and the second attempt kept both.
- Both changed the image: the edit stayed, and the push's other change was in the merged object.
- The edit was in Git already, and then somebody pushed another image: the merged object had the pushed image.
- `minReplicas: 5` from a push and `maxReplicas: 3` from an edit: refused, and the cluster kept the edit.
- A push added `replicas: 3`. With the file as base it was lost, and with `known` it was written.
- A push removed a key that `kubectl` had created: it was removed.

## What building step 1 showed

The tests run against a real API server, also for a `Secret`, a custom resource, and a deletion on either side
([`push_test.go`](../../internal/folderapply/push_test.go)). Four things were missing from this plan, and step 2 needs
them:

- **`known` has to move on after a run that failed halfway.** The run wrote a first push to one object, and then
  somebody pushes a newer value. Compared with the old `known`, the first push's value looks like an edit, and it wins
  from the newer push. But the version that was written is not the right one either when it holds an edit that Git does
  not have: that edit would then be written over. So `known` becomes the version that was written, with the fields of
  the edits that still wait set back to what they were.
- **`known` has to be the whole object.** The worker keeps a cleaned one today. A field that is missing there, such as
  `reclaimPolicy` of a `StorageClass`, looks like an edit, and a push to it loses.
- **An object made through the API needs a mark.** folder-apply deletes only objects that name their `FolderApplier`. An
  object that the push did not change gets no write, so it would never get that name, and deleting its file would leave
  it running. It now gets the annotation and nothing else.
- **A new `targetNamespace` needs a request without `before`.** The push changed nothing then, so nothing would move.

**How large a request gets** when a push changes every object:

| Each object | Its file | Its `known` | Its part of the request | That part today |
|---|---|---|---|---|
| A `ConfigMap` with two keys | 74 bytes | 218 bytes | 0.5 KB | 0.1 KB |
| A small `Deployment` | 270 bytes | 849 bytes | 1.7 KB | 0.4 KB |
| A `Deployment` with 8 containers | 4.6 KB | 4.2 KB | 16.5 KB | 6.2 KB |

So such a request is 3 to 4 times as large, and a folder near the old limit of 8 MiB would no longer fit. A request may
therefore be 32 MiB, and its files still 5.4 MiB. Four of the largest at once take 670 MiB in folder-apply, where
the same without `before` take 600, so the chart gives it 768 MiB instead of 512.

## What building step 2 showed

A random model of edits, pushes and failing applies found most of this
([`folder_apply_model_test.go`](../../internal/git/folder_apply_model_test.go)). The first version of this step kept failing
it, and [why](reconsidering-the-record-per-object.md) is on a page of its own:

- **What Git had too is "the old version with the push in it" after an apply,** also in the fields where the edit stayed.
  With the version that was written, an edit that is set back later leaves the pushed value in Git for ever.
- **folder-apply has to answer what Git and the cluster agree on** (`agreed`). Worked out from events afterwards, it
  was wrong whenever something came in another order.
- **After an apply that failed halfway, a request has to say so for each object** (`unfinished`). The files of a
  revert are the same as before the push, and the cluster is not.
- **An edit has to be planned on the tip.** On an older tree it can look like no change, and is dropped.
- **All refused objects have to be named at once,** so folder-apply's dry run goes on after the first. Otherwise the
  edits of the others reach Git beside a push that nobody checked.
- **A refused edit cannot be put back with `before` and `known` alone.** Without its file a kustomize folder does not
  build, and then the whole folder is written over every edit. Hence `reapply`.
- **A `GitTarget` that names its claim later needs a fresh snapshot first:** the worker kept nothing of its objects.
- **It is more code, not less, until step 3:** about 1,700 lines, since Flux and Argo CD still need the merge in Git.

## Steps

Three pull requests, each merged before the next one starts:

1. **folder-apply merges: built.** One function in `fieldmerge` that takes the three versions, and returns the merged
   object and the conflicts. `before`, `known` and `kept` in [the protocol](folder-apply-protocol.md). The table of
   [what folder-apply does](#what-folder-apply-does-with-an-object) as tests against a real API server. A request without
   `before` works as today, so nothing changes yet.
2. **GitOps Reverser uses it: built.** Apply first, then push, for a folder that folder-apply applies, with the commits,
   the log lines and [the metrics](#what-we-count) for what a push did not get. No `Repair` and no taking over of
   fields there any
   more. `spec.onRefusal: Reapply` still puts a refused edit back, and then only for that object. With Flux on the same
   branch, folder-apply goes first, then the push, then Flux.
3. **B: edits under Flux and Argo CD go to Git as whole objects again: built.** The merge in Git and its fallback are
   gone. The log line and the metric for a lost edit stay.

Each one updates [architecture.md](../architecture.md), [the spec](../spec/merge-edits-by-field.md),
[the guide](../bi-directional-folder-apply.md) and the [upgrade notes](../UPGRADING.md) for what it changes.

## To decide

1. **May Flux and Argo CD use the one comparison for each commit too?** It is the same code as for folder-apply, so it
   costs nothing extra. Their files then stay short, and a push to another field stays in Git. But Git can then hold an
   edit and a push together that the API server refuses, and nothing puts that back. Look at it in step 3. Until then:
   whole objects.

Decided: B, with C as a possible last step. When a push deletes an object that somebody edited, the edit wins, and it is
counted. Test cases are shared with krm-stream, and code is not.
