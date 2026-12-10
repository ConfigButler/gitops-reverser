# The last commit in status, and who a save belongs to

> **built** (2026-12-10), except [the author setting](#later-one-setting-for-author-details), which is a
> proposal. Ask #51 of the gitops-api team, and a security fix in `CommitRequest` that changed the same
> status. The same on every object is [a separate page](last-commit-on-objects.md). What a reader of the
> status needs is in [configuration.md](../configuration.md#the-last-commit-statuslastcommit). Index:
> [`../INDEX.md`](../INDEX.md)

## Short answer

- **One object, `status.lastCommit`, on three kinds:** the commit a `CommitRequest` made, the tip of a
  `GitBranch`, and the newest commit that reached a `GitTarget`'s folder.
- **Recorded while GitOps Reverser runs, never calculated back.** A commit it was not there for is missed.
  The field descriptions say so.
- **A `CommitRequest`'s status only informs people.** The controller read the author of a save back from
  it, so whoever could write that status could save as somebody else. It now keeps the author in memory.

## The object

```yaml
lastCommit:
  hash: 4a183373e097305619a1f2091f719bf5bda4ef5e
  message:
    subject: "update app: data.logLevel"
  author:
    name: Alice Jansen
    email: alice@example.com
  committedAt: "2026-12-09T09:14:02Z"
```

- **`message` is an object with one field on purpose.** A body or trailers can be added later without
  moving `subject`, which is the first line, cut at 256 characters.
- **`hash`, not `sha`.** [`definitions.md`](../definitions.md) rules out `sha` as a name.
- **It is read from the commit itself,** by one function for all three kinds, so they cannot disagree
  about the same commit.

| | Which commit | Written |
| --- | --- | --- |
| `CommitRequest` | The one this request pushed | Once, when the request ends |
| `GitBranch` | The branch's tip | With `status.remote`, at most once a minute |
| `GitTarget` | The newest that reached the folder | When such a commit arrives |

**Why both the `GitBranch` and the `GitTarget`?** On a branch with ten folders, nine out of ten changes are
about somebody else's folder, so the `GitBranch` alone does not say whether yours moved.

`CommitWindow` keeps its bare `status.commit`. It can get the same object when somebody asks.

## GitTarget: which commit counts

**The newest that changed a file in the folder, or a file its kustomize builds read.** The second half is
there for overlays: `overlays/prod` renders `../../base`, so a commit to the base changes what the
folder produces while the folder itself does not move. The dependency graph lists those files
(`ReadScope`, [`queries.go`](../../internal/depgraph/queries.go)).

- **The list as it is now answers for every commit of a stretch.** Which files a build reads can only
  change through a file that is on the list already, such as a `kustomization.yaml` that gains a base.
- **It says "could have", not "did".** A changed comment in the base counts. For a whole folder, a commit
  too many is harmless.
- **What happens after the folder is not seen,** such as `patches` on a Flux `Kustomization`.

Each time the branch's tip moves, by our push or somebody else's, the worker reads the commits between
the old tip and the new one from its checkout, and tells each `GitTarget` the newest that reached it
([`commit_follow.go`](../../internal/git/commit_follow.go)). A commit writes only the `GitTarget`s it
reaches.

**What this gives up,** in exchange for no extra fetch:

- The first tip the worker sees is where it starts. A commit pushed while it was down is missed.
- The checkout is fetched with depth 1, so of several commits somebody else pushed at once it holds
  the last alone. That one is named for everything they changed.

**Considered and dropped:** a second repository with the whole history and no file contents
(`blob:none`). It would answer exactly, also for what happened before the start, and it is small: 2.3 MB
for this repository's 1,133 commits, against 39 MB with contents. But it is a second fetch to run,
bound and repair, and not every server supports the filter. It can be added later behind the same
field.

## CommitRequest: what changed

| Field | Change | Why |
| --- | --- | --- |
| `lastCommit` | New, replaces `commit` | The worker made the commit, so describing it costs nothing |
| `author.username` | Stays, now optional | Who asked for the save |
| `author.attribution` | New: `Resolved`, `Unresolved` or `NotAttempted` | Says why a username is missing. `CommitWindow.status.author` has the same type |
| `author.name`, `author.email` | Removed | A restarted operator signed an empty commit with them. The audit fact has them |
| `gitTargetUID` | Removed | Only the controller used it, and it must not trust it |

**The two authors can be different people.** In a shared window
(`spec.commit.window.otherAuthors: Join`) anyone who wrote in it can save it, and the commit's author is
its first writer.

**`lastCommit` as the name here too,** although a request makes only one commit. It gives every kind one
path, `.status.lastCommit.hash`. Turning `commit` from a string into this object would be worse: the
operator could no longer read the requests already stored, and one of those fails a whole typed list.

## CommitRequest: who a save belongs to

### What went wrong

A request's first status write is its claim: `Ready=Unknown`, the author the audit event named, and the
UID of the `GitTarget` that admitted it. From then on the controller trusted what it found there:

| It found | It concluded |
| --- | --- |
| `Ready=Unknown` | I claimed this before, so I need not look up the author |
| `status.author` | This is the person whose window it may save |
| `status.gitTargetUID` equal to the `GitTarget`'s | This `GitTarget` admitted it, so I need not check the grant |

Nothing proved the controller wrote them. In a unit test, a request whose status was filled in
beforehand with somebody else's name was attached **as that person**, with no audit lookup. With the
`GitTarget`'s UID filled in, it was also accepted by a `GitTarget` that admits nobody. That UID was no
secret: it was in the status of every earlier request.

The result was somebody's open work committed under another person's message, or, with
`whenNothingToCommit: CommitEmpty`, a commit in a person's name that they had no part in. The
[security model](../security-model.md) said the opposite: the author comes "never from a name it
carries".

**Who could do it.** It took `update` or `patch` on `commitrequests/status`. The `create` a person needs to
file a request was not enough. But an administrator of a source cluster has it, and so does anyone whose
role names `*` for resources. Where each tenant administers their own kcp workspace, one colleague can
sign as another.

### The rule: nothing is decided from what the status says about a person or a commit

**The author lives in memory, by the request's UID,** from the claim until the request ends, with name
and email, and with the UID of the `GitTarget` that admitted it. The controller already remembers every
request it has in flight, so this adds two facts to an existing record.

**After a restart it asks again.** A request that says it is claimed, and that this process does not know,
goes through the same two checks as a new one:

1. **The grant,** which reads the `GitTarget` as it is now.
2. **The author,** from the audit fact of the request's own creation. That lookup uses the request's UID,
   so later writes to the request do not disturb it.

| Situation | Before | Now |
| --- | --- | --- |
| No restart | Author from status | Author from memory |
| Restart within ten minutes | Author from status | Author from the audit fact, name and email included |
| Longer, or facts kept in memory only | Author from status | `AuthorUnresolved`, nothing saved |
| Attribution off | Nobody, or whoever the status names | Nobody |
| Status filled in by somebody else | Believed | Ignored, and overwritten with the truth |

Little is lost in the third row. Redis keeps facts for ten minutes, and a restart also ends the open
windows, so a resumed request usually has no window left to save.

**`lastCommit` follows the same rule.** Somebody who can write the status can still put a false commit in
it, as in any Kubernetes status, but it saves nothing and signs nothing, and the request's own outcome
writes over it.

**Requests GitOps Reverser files itself,** for a write that carried its message, need one extra rule. Their
creation fact names the operator, not the author. After a restart the operator no longer knows whose
write it was, so such a request ends without saving and points to its `CommitWindow`, which says how
that write ended. It is recognized by its `configbutler.ai/message-from` annotation. That proves
nothing, so it may only end a request, never save one: a person who set it on their own request gets
no save across a restart.

**Considered and dropped:** signing the status, so the controller can recognize its own. It needs a key
to manage, and still leaves the decision in an object others can write.

## Later: one setting for author details

Whoever can read one of these objects sees the name and email of the commit's author, also without
access to the repository. That question is larger than this field, because usernames are in the
`CommitWindow` status and in about 20 log messages too.

**Proposal: one flag and chart value, `--author-details=full|none`,** with `full` as the default and
today's behavior. `none` leaves people out of every status and log line:

| | `full` (default) | `none` |
| --- | --- | --- |
| `lastCommit.author`, on all three kinds | Name and email | Left out |
| `CommitRequest.status.author`, `CommitWindow.status.author` and `coAuthors` | Username and `attribution` | `attribution` only |
| Usernames on a `CommitWindow`'s requests | Shown | Left out |
| The operator's logs | Usernames | Left out |
| The commit in Git | Names its author | Names its author |

- **For the installation, not per `GitTarget`.** Logs have no `GitTarget` to ask, and this is the platform
  team's decision, so a tenant should not be able to widen it.
- **No value that hides only the email.** With many login setups the username *is* the email address, so
  it would promise something it does not do.
- **The commit is not covered.** Naming the author in Git is the product, and
  `--author-attribution=false` already turns that off.
- **It changes no save,** because a save never reads `status.author`. So it breaks nothing and can wait
  until somebody asks.
