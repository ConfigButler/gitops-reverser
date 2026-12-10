# The last commit in status, and who a save belongs to

> **partly built** (2026-12-10). The `CommitRequest` half is built: `status.lastCommit`, and a fix for a
> status the controller trusted. The `GitBranch` and the `GitTarget` halves (ask #51 of the gitops-api
> team) and the author setting are proposals. The same on every object is
> [a separate page](last-commit-on-objects.md). Index: [`../INDEX.md`](../INDEX.md)

## Short answer

- **One object, `status.lastCommit`, on three kinds:** the commit a `CommitRequest` made, the newest
  commit that could have changed a `GitTarget`'s folder, and the tip of a `GitBranch`.
- **On a `CommitRequest` it replaced the bare hash** in `status.commit`. The worker made that commit, so it
  costs nothing to find.
- **The same change closed a security hole.** The controller believed the author it found in a request's
  status, so whoever could write that status could save as somebody else. It now keeps the author in
  memory. The status only informs people, and nothing is decided from it.
- **The two fit together.** `status.author` keeps who *asked*, as a username. `lastCommit.author` says
  whom *Git* names, with name and email.
- **Only the `GitTarget` needs new machinery:** commit history, fetched without file contents. That is
  2.3 MB for this repository.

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
- **`author` is the Git author**, and `committedAt` the committer's date.
- **It is read from the commit itself,** by one function for all three kinds, so they cannot disagree
  about the same commit.

| | Which commit | Moves | Needs |
| --- | --- | --- | --- |
| `CommitRequest` | The one this request pushed | Never, once set | The commit the worker just made |
| `GitBranch` | The branch tip | With `status.remote`, at most once a minute | The tip, which the worker has |
| `GitTarget` | The newest that could have changed the folder's outcome | With commits that reach the folder | History, and the dependency graph |

**Why both the `GitBranch` and the `GitTarget`?** On a branch with ten folders, nine out of ten changes are
about somebody else's folder, so the `GitBranch` alone does not answer #51. The `GitBranch` half is cheap,
and turns the hash in `status.remote.commit` into something a person can read.

We had a branch fact on every `GitTarget` before: `status.remote` moved to the `GitBranch` because ten
folders on one branch turned one commit into ten status writes. This does not bring that back. A
commit writes only the `GitTarget`s it reaches.

## CommitRequest: what changed (built)

```yaml
# before                                 # now
status:                                  status:
  author:                                  author:
    username: oidc:bob                       username: oidc:bob
    name: Bob de Vries                       attribution: Resolved
    email: bob@example.com                 lastCommit:
  commit: 4a183373…                          hash: 4a183373…
  gitTargetUID: 0c1e…                        message:
                                               subject: "Raise the log level"
                                             author:
                                               name: Alice Jansen
                                               email: alice@example.com
                                             committedAt: "2026-12-09T09:14:02Z"
```

| Field | Change | Why |
| --- | --- | --- |
| `lastCommit` | New | Set once the commit is pushed, an empty one included |
| `commit` | Removed | It is `lastCommit.hash` |
| `author.username` | Stays, now optional | Who asked for the save. The `Author` column reads it |
| `author.attribution` | New: `Resolved`, `Unresolved` or `NotAttempted` | Says why a username is missing. `CommitWindow.status.author` has this shape already, so both kinds share one type |
| `author.name`, `author.email` | Removed | They were there for a restarted operator to sign an empty commit with. The audit fact has them |
| `gitTargetUID` | Removed | Only the controller used it, and it must not trust it |

**The two authors can be different people,** as above. In a shared window
(`spec.commit.window.otherAuthors: Join`) anyone who wrote in it can save it, and the commit's author is
its first writer. Here Alice opened the window and Bob saved it. Bob then sees Alice's name and email in
his request, as he would in Git.

**The subject can differ from `spec.message`,** which the `GitTarget`'s `requestTemplate` may frame.

**`lastCommit` as the name here too,** although a request makes only one commit. It gives every kind one
path, `.status.lastCommit.hash`. Turning `commit` from a string into this object would be worse: the
operator could no longer read the requests already stored, and one of those fails a whole typed list.

**`spec` does not change.** In particular it gets no author field: a name the requester fills in proves
nothing. The schema revision goes from 6 to 7, compatible from 7, so a source cluster that serves
`CommitRequest`s needs the new CRD with the same release. A client that reads `status.commit` reads
`status.lastCommit.hash` instead.

**`CommitWindow` keeps its bare `status.commit`.** It can get the same object when somebody asks.

## CommitRequest: who a save belongs to (built)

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

## GitTarget: which commit counts

The obvious answer is the commit `git log -1 -- <spec.path>` prints, and it is wrong for an overlay.
`overlays/prod` renders `../../base`, so a commit to the base changes what the folder produces while
the folder itself does not move.

**Proposal: the newest commit that touched the folder, or any file its builds read.**

The graph has that list: `ReadScope`
([`queries.go`](../../internal/depgraph/queries.go)) names every file kustomize opened to build the
folder, inside it or outside. The writer already uses it to decide which commit windows depend on each
other. Tried on an overlay with a base, where the newest commits are, in order: an edit of the
overlay, an edit of the base, a README added to the base, and an unrelated file:

| Asked about | Answer |
| --- | --- |
| The folder | "edit overlay", which misses the base |
| **The folder and what its build reads** | **"edit base"** |

The README is left out, since no build reads it.

- **The list as it is now is enough,** for every older commit too. Which files a build reads can only
  change through a file that is on the list already, such as a `kustomization.yaml` that gains or loses
  a base. That commit is then found as well.
- **A folder without kustomize keeps the obvious answer.** It reads nothing outside itself, so it gets
  exactly what `git log` and the Git host show for the folder.
- **It says "could have", not "did".** A changed comment in the base counts. Proving a real change means
  rendering before and after, which is what makes [the per-object
  version](last-commit-on-objects.md) hard. For a whole folder, a commit too many is harmless.
- **Every file in the folder counts,** also one in `spec.ignoredFiles`.
- **What happens after the folder is not seen:** `patches` or `postBuild` on a Flux `Kustomization`, or
  an override on an Argo CD `Application`. They change what the cluster runs, not what the folder
  holds.
- **When the list is incomplete, the field is absent.** That is a build that fails, or one with a remote
  base, and the `GitTarget` already refuses the remote base.

## GitTarget: history without file contents

The worker fetches with depth 1: the tip and nothing before it. That shows *that* a file changed. It
does not show *which* commit changed it when one push brings several, or when the operator starts and
the newest commit is about another folder.

So the worker keeps a second, bare repository beside its checkout, fetched with the `blob:none`
filter: commits and directory listings, no file contents. Measured with our go-git version against
a local `git http-backend`, on this repository (1,133 commits):

| Fetch | On the wire |
| --- | --- |
| Today's depth 1, with contents | 7.0 MB |
| All history, with contents | 39 MB |
| **All history, `blob:none`** | **2.3 MB** |
| Newest 200 commits, `blob:none` | 0.9 MB |
| The next 5 commits, into an existing history | 0.09 MB |

Finding a folder's commit took 1 to 90 ms, up to 981 commits back, and gave the same answer as
`git log -1` for all five paths tried. Asking for a list of files walks the same history once.

### How it stays current

- **After the worker's own push** it needs no fetch. It made the commit, and compares its files with
  each `GitTarget`'s list: a commit to a base also counts for the overlays that read it.
- **After a push from outside** it fetches the new commits. It sees that push when it sees any: at once
  with a `GitReceiver`, otherwise at its next fetch.
- **It runs beside the worker's loop,** with its own repository and lock, so a slow or failed history
  fetch never delays a commit. Only the list of files comes from the loop, which owns the graph.
- **Depth is bounded.** It starts at 200 commits and deepens, up to 10,000, while a folder has no
  answer. Past that, the field is absent.
- **It is never knowingly wrong.** When something on the list changed and the commit cannot be named, the
  field is cleared.

**A server may not support the filter.** go-git then fails before it downloads anything. I propose no
fallback that downloads contents: 100 commits with contents cost 9.4 MB here against 0.6 MB without.
The `GitBranch` field still works there, and the `GitTarget` field appears after our own pushes. Which
hosts this affects, Azure DevOps first, is to be measured before building.

## Author details: one setting for the installation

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

## Order

1. **`CommitRequest`: built.** The trust fix, the removed fields, and `lastCommit` with its shared type.
   It is the only breaking step.
2. **`GitBranch.status.lastCommit`:** the same type, and no new fetch.
3. **`GitTarget.status.lastCommit`,** which is what #51 asks for: the history and the list of files.
4. **`--author-details`,** when somebody asks.

## Decisions

Decided on 2026-12-10:

- A commit to a base counts for the overlay's `lastCommit`, in the one field.
- A `CommitRequest` carries the same object, and `commit`, `author.name`, `author.email` and
  `gitTargetUID` are gone from its status.
- A save that was in progress when the operator went down for more than ten minutes ends
  `AuthorUnresolved`, and saves nothing.
- The field is `hash`. gitops-api asked for `sha`.
