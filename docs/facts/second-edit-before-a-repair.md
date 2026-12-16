# Fact: audit cannot save an edit that was written over before the next edit

> **reference**: durable background. Index: [`../INDEX.md`](../INDEX.md)

In a folder that is applied back, one case still loses an edit. Somebody edits an object while an apply
runs, the applier writes its older value over the edit, and the object is edited again before a `Repair` put
the first edit back. Git and the cluster then agree, on the older value.

**Audit does its job here: it names the right author for every write.** What gets lost is a value. The
second edit is somebody's own edit, and the object it leaves behind contains the applier's older value. Audit says whose version it is. It does not say which fields that person meant to change.

## What happens, write by write

Git and the cluster hold `a: a1` and `b: b1`. GitOps Reverser has asked for an apply, which carries those
values, and it pushes nothing until the apply ends.

| # | Who writes | The request | The object afterwards | Audit says | GitOps Reverser does |
|---|---|---|---|---|---|
| 1 | Alice | set `a` to `a2` | **`a2`**, `b1` | Alice | Mirrors it. The edit stays open until an apply that holds it ends |
| 2 | The applier | apply `a1`, `b1` | `a1`, `b1` | The applier | Does not mirror it, and asks for a `Repair` |
| 3 | Bob | set `b` to `b2` | `a1`, **`b2`** | Bob | Mirrors it: an edit, by Bob |
| 4 | The applier (`Repair`) | apply what Git holds now | `a1`, `b2` | The applier | Nothing left to do |

Each decision is right, and `a2` is gone after step 3. Without step 3, the `Repair` in step 4 applies `a2`, and
nothing is lost.

Step 3 is where it goes wrong. Bob's request names `b` alone, but Kubernetes stores and sends whole objects.
The watch delivers `{a: a1, b: b2}`, GitOps Reverser writes that object to Git, and `a1` goes with it.

Alice and Bob can be one person who saves twice, or a program that keeps writing. The time in which it can
happen starts at step 2 and lasts until the `Repair` has written the object. With Flux on kcp that can be
a minute, because Flux applies slowly there.

## Why the audit log does not settle it

GitOps Reverser keeps a small fact of each audit event: who, which object, which version, when. It does not
keep the request. But suppose it did, and read Bob's request:

| How Bob writes | What the request holds | Does it tell that Bob left `a` alone? |
|---|---|---|
| A patch (`kubectl edit`, `kubectl patch`) | Only what changed | Yes |
| Server-side apply | Every field Bob's tool manages | Not for a field the tool sends every time |
| An update (`kubectl replace`, most controllers) | The whole object, `a1` included | No: the same bytes as choosing `a1` |

So the raw log has the answer for some writes and not for others. For the writes that do have it, GitOps
Reverser would have to work out each patch format and merge the result into Git itself. That is a merge of two
people's edits, and no longer a question of who wrote.

The request is not even needed for that merge. The watch delivered all three versions, and comparing step 3
with step 2 shows that only `b` changed. GitOps Reverser worked that way for a while, and it was removed with
the rest of the `managedFields` judging in
[#554](https://github.com/ConfigButler/gitops-reverser/pull/554). It had to guess in the same places: a
person who sets `a1` on purpose looks like one who left it alone, and a list counts as one field. Every guess
is a chance to write something to Git that nobody asked for.

## What GitOps Reverser does: it says so

At step 3 the branch worker knows that the applier wrote over the object's last edit, and that no `Repair` has
written the object since. It then:

- **logs** `An edit may be lost`, with the object, both authors, both audit IDs and both `resourceVersion`s. The
  fields that start with `lost` are of the first edit;
- **counts** one in `gitopsreverser_apply_edits_possibly_lost_total`, by `GitBranch`.

It says *may*. Bob can have set `a2` again himself, and nothing compares the values. It also stays silent in a
few cases where an edit can be lost:

- the operator restarted between the two edits, because open edits live in memory;
- the second edit was seen in a snapshot, after a watch had to start over, and not as an event;
- the audit fact of the applier's write did not arrive in time, so that write was taken for an edit;
- an apply that holds the first edit was already running when a late write of an earlier apply came in.

### Finding the lost value

Take `lostAuditID` from the log line, and look for its commit:

```bash
git log -p --grep="<lostAuditID>"
```

- **Two people:** the first edit has a commit of its own, with the value in it. The next commit takes it away
  again, under the second person's name.
- **One person, in one commit window:** a window commits the object as it was last, so the lost value is in no
  commit. The audit ID still is. The value itself is then only in the API server's own audit log, if that
  stores request bodies (`RequestResponse` or `Request` level) and is kept.

With a custom commit template that leaves out `{{.Trailers}}`, the audit IDs are not in Git.

## What would prevent it

| Idea | Verdict |
|---|---|
| Hold the second edit until the `Repair` wrote the object, then mirror what is there | **Moves the loss.** The `Repair` carries `b1`, so it writes over Bob's `b2`. Only a field that Git does not hold survives. |
| Put the first value back into the second edit | Removed in #554, for the guesses above. It would work for plain fields. |
| Refuse the applier's write in step 2, at the API server | **The one that prevents it:** the edit never disappears, so there is nothing to put back. It is open, as #62 in [TODO.md](../TODO.md). |
| Make it rarer | Faster applies shorten the time. folder-apply, like Flux, also [skips the write](../../cmd/folder-apply/README.md) of an object that would not change. Neither makes it impossible. |

A steady count is the argument for building the third one. Until then, two people who edit one object while a
push is being applied should look at the result.

## Where this is tested

- [`second_edit_test.go`](../../internal/git/second_edit_test.go) runs the table above with a real Git
  repository: for two people, for one, for a deletion, for folder-apply, and for an edit after the `Repair`, which
  loses nothing.
- [`apiserver_facts_test.go`](../../internal/folderapply/apiserver_facts_test.go) shows on a real API server that
  Bob's version holds the applier's value, and that a `Repair` writes over his edit if he is made to wait.
