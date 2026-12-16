# Fact: audit cannot save an edit that was written over before the next edit

> **reference**: durable background. Index: [`../INDEX.md`](../INDEX.md)

In a folder that is applied back, somebody edits an object while an apply runs, the applier writes its older value
over the edit, and the object is edited again before a `Repair` put the first edit back. The second edit then carries
the applier's older value. Written to Git as a whole object, it takes the first edit away, and Git and the cluster
agree on the older value.

**For most objects that does not happen:** GitOps Reverser compares the second edit with the version before it, and
writes [only the fields it changed](../spec/merge-edits-by-field.md). It still happens for an object that is
[written whole](../spec/merge-edits-by-field.md#when-the-whole-object-is-still-written), such as an encrypted
`Secret`. This page is about that case, and about why audit alone is not enough.

**Audit does its job here: it names the right author for every write.** What gets lost is a value. The
second edit is somebody's own edit, and the object it leaves behind contains the applier's older value. Audit
says whose version it is. It does not say which fields that person meant to change.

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

The request is not even needed for that merge. The watch delivered all three versions, and comparing step 3 with step
2 shows that only `b` changed. GitOps Reverser does that for every edit it can: it writes the fields that changed, and
leaves the rest as Git has it. It cannot read Git's version of an encrypted file, so such an object is written whole.

## Why nobody is stopped by a 409

Kubernetes refuses a write with `409 Conflict` when the write names a `resourceVersion` and the object has moved
on since. That protects a newer version from a writer who has not seen it. Here the writer who has not seen the
newer version is **the applier**, in step 2, and it does not ask for that protection:

| Write | 409? | Why |
|---|---|---|
| 1. Alice sets `a2` | No | Nothing is wrong yet. Her save succeeds, and no 409 can reach her afterwards |
| 2. Flux applies `a1` | No | It sends no `resourceVersion`, and forces its fields. An apply means that Git wins |
| 2. folder-apply applies `a1` | Sometimes | It sends the version it read a moment before. After a 409 it reads again, and writes `a1` all the same |
| 3. Bob, who read before step 2 | Only if he sends the version | He reads again, finds `a1`, sets `b2`, and that save succeeds |
| 3. Bob, who read after step 2 | No | He has the newest version. It holds `a1` |

So Bob's 409 keeps him from overwriting the applier. It does not bring Alice's value back, because the version he
has to read again is the one that lost it. Many writes never get that far: `kubectl edit` and `kubectl patch` send
no version unless you put one in the patch, and with an applier writing while the editor was open, `kubectl edit`
saved without an error.

## Use a watch, so somebody can see it

A client that reads an object once keeps showing `a2` after the cluster went back to `a1`. A client with a
**watch** gets the applier's write as it happens:

```text
$ kubectl get configmap x --watch -o jsonpath='{.metadata.resourceVersion} {.data}{"\n"}'
239 {"a":"a2","b":"b1"}
240 {"a":"a1","b":"b1"}
```

Alice sees her own value jump back. Then either of these keeps it:

- **Wait for the `Repair`.** If nobody saves the object meanwhile, `a2` comes back by itself.
- **Set `a2` again.** The new version holds `a2`, so that is what Git gets and what the `Repair` applies. It is
  counted as possibly lost all the same, since nothing compares the values.

For an application that edits objects, this comes down to three rules:

1. Show the object from a watch, and not from one read at the start.
2. Save only the fields that the person changed, with the `resourceVersion` the view holds. After a 409, show what
   changed, and let the person save again. Sending the old save again with a newer version defeats the check.
3. Remember what was saved last, and say so when the watch brings an older value back.

[krm-stream](https://github.com/ConfigButler/krm-stream) does the first two for browser applications. The third is
up to the application: once a save is done, the field has no unsaved change, so the view follows the server to
`a1` without calling it a conflict.

A watch makes the overwrite visible. It prevents nothing by itself: somebody, or the application, has to act
on it. A program that writes without looking loses the value as before, and Bob, who never saw `a2`, has nothing
to notice.

## What GitOps Reverser does: it says so

At step 3 the branch worker knows that the applier wrote over the object's last edit, and that no `Repair` has
written the object since. When it writes Bob's version as the whole object, it then:

- **logs** `An edit may be lost`, with the object, both authors, both audit IDs and both `resourceVersion`s. The
  fields that start with `lost` are of the first edit;
- **counts** one in `gitopsreverser_apply_edits_possibly_lost_total`, by `GitBranch`.

A deletion counts for every object: the applier makes a deleted object again, and an edit of it brings it back to Git.

It says *may*. Bob can have set `a2` again himself, and nothing compares the values. It also stays silent in a
few cases where an edit can be lost:

- both edits changed one field, and the last one wins. A list that does not merge by item, such as `args`, is one field,
  so this holds for two edits of different items in it;
- the operator restarted between the two edits, because open edits live in memory;
- the second edit was seen in a snapshot, after a watch had to start over, and not as an event;
- Flux reported the end of the `Repair` before the second edit's event was handled;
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
| Write only the fields an edit changed | **Built.** It prevents it for every applier: Bob's edit changed `b`, so `a2` stays in Git. An encrypted `Secret` is left out ([how it works](../spec/merge-edits-by-field.md)). |
| folder-apply leaves an object alone that changed since the apply was asked for | Prevents it for folder-apply alone, for encrypted objects too. Possible later. |
| Refuse the applier's write in step 2, at the API server | Prevents it for Flux and Argo CD too, with more to set up. It is open, as #62 in [TODO.md](../TODO.md). |
| Make it rarer | Faster applies shorten the time. folder-apply, like Flux, also [skips the write](../../cmd/folder-apply/README.md) of an object that would not change. Neither makes it impossible. |

Two people who edit one `Secret` while a push is being applied should look at the result.

## Where this is tested

- [`second_edit_test.go`](../../internal/git/second_edit_test.go) runs the first table for an encrypted object, and for
  a deletion. [`merge_edits_test.go`](../../internal/git/merge_edits_test.go) runs it for an object that is written by
  field, with a real Git repository: for two people, for one, and for folder-apply. Nothing is lost there.
- [`apiserver_facts_test.go`](../../internal/folderapply/apiserver_facts_test.go) shows on a real API server that
  Bob's version holds the applier's value, also when a 409 made him read again, and that a `Repair` writes over
  his edit if he is made to wait.
