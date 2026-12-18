# With folder-apply, an edit writes the fields it changed

> **spec**: current behavior. The code depends on this page; change one, change the other. Code:
> [`version_line.go`](../../internal/git/version_line.go), [`cluster_versions.go`](../../internal/git/cluster_versions.go),
> [`applier_push.go`](../../internal/git/applier_push.go) and [`fieldmerge`](../../internal/fieldmerge/change.go).
> Index: [`../INDEX.md`](../INDEX.md)

A watch event carries a whole object, also the fields that nobody edited. Written to Git as it came, it takes other
people's changes away. **In a folder that [folder-apply](../bi-directional-folder-apply.md) applies, GitOps Reverser
writes only what an edit changed, and no edit and no push is lost.** Where both sides changed one field, the Kubernetes
API wins.

**With Flux or Argo CD, an edit writes the whole object.** They write Git's version over the cluster without looking at
what is there, so a merge in Git would reach the cluster only after the edit was written over. What that means:

| | folder-apply | Flux and Argo CD |
|---|---|---|
| An edit during an apply | Stays | Written over, and [put back by a `Repair`](../bi-directional.md#what-each-applier-does-with-an-edit) |
| A second edit before that `Repair` | Both stay | The first can be lost. [The log and a metric say so](../facts/second-edit-before-a-repair.md) |
| An edit of an object with a push that is not applied yet | Both stay | The push to that object is undone. Nothing counts that |
| What an edit adds to the file | The fields that were edited | Also the defaults that the API server filled in |

A folder that is only mirrored gets whole objects too: nothing would bring a pushed field to the cluster there.

## How a push and an edit meet

**Apply first, then push.** Somebody pushes `b9` while Alice's `a2` waits for its commit:

1. GitOps Reverser asks folder-apply to apply the push, and pushes nothing until the answer is in.
2. folder-apply puts `b9` in the live object, which holds `a2`, and the API server accepts the two together.
3. Alice's commit follows, with `a2` alone. Git holds what the cluster runs.

### What a push is compared with

**A push is compared with the last commit that folder-apply applied with success,** not with the commit before it. Each
request carries the folder as it was at that commit, and folder-apply builds the folder at both commits. The commit
moves on only when an apply succeeds, and a commit that was applied did build. So a push that fails, or that breaks the
folder, does not move it:

1. Somebody pushes a file that does not build. The apply fails with `BuildFailed`, and the cluster keeps what it ran.
2. Meanwhile an administrator takes a right away from somebody through the Kubernetes API. That edit waits while the
   folder cannot be read, or reaches Git beside the broken push.
3. Somebody pushes the fix. folder-apply compares it with the last commit that built. The edit is not part of what
   changed since, so it stays, in the cluster and in Git.

**When the folder of that commit no longer builds,** folder-apply writes nothing and answers `BeforeNotBuilt`. That
happens when the key of an encrypted file is gone, or when a newer folder-apply refuses what an older one built.
GitOps Reverser then pushes the edits that wait, and asks for the whole folder, which now holds them. Once that apply
succeeds, the next push is compared with it again.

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
object next. A snapshot is not written over Git while a push waits for its apply, however long that fails. So the push
stays, and edits that the events did tell of keep their authors.

An edit that is set back before its commit is no edit, and gets no commit.

### What folder-apply can still write over

Git's version is written, over any edit that is not in Git:

- **A type or namespace that no `WatchRule` watches,** and an object that only a label selector can pick and nobody saw
  yet. No edit of those would reach Git.
- **The file and the watch use another `apiVersion`.** The two versions cannot be compared.
- **The whole folder is written:** the `FolderApplier` gets another `targetNamespace` or `path`, or the folder of the
  commit applied last [no longer builds](#what-a-push-is-compared-with). The waiting edits are pushed first, so the
  folder holds them. An edit that is made during that one apply can be lost: the log says `An edit may be lost`, and
  `apply_edits_possibly_lost_total` counts it.
- **A refused edit, when `spec.onRefusal` is `Reapply`:** that is what it asks for. Every edit of the refused commit goes.

### When Git holds what no API server saw together

- **After an apply that failed,** edits go to Git beside a push that was not applied. The next apply is tried after 2
  seconds, and then after longer.
- **When two edits cancel each other out in two commits,** Git can hold the first one beside a push for a moment. The
  second commit corrects it.
- **When two edits wait in two commits** and the push changed the field of the second: until that one is in, Git holds
  the pushed value beside the first edit.
- **When GitOps Reverser stops** while a push waits for its apply, the edits go out first.

After a restart, GitOps Reverser does not know which commit was applied last. Edits stay all the same. An object of a type
that is not watched, and whose file left Git meanwhile, is not deleted.

**When folder-apply restarts after an apply that failed halfway,** it no longer knows what it wrote to an encrypted
object. Reverting that push leaves the pushed value in the cluster, although the apply succeeds. folder-apply logs
`What a failed run wrote to an encrypted object cannot be taken out`, with the object. Set the value in the cluster to
correct it: a new push to that field loses, since the old value looks like an edit ([how to fix that](../TODO.md)).

## Design choices

| We chose this | Why |
|---|---|
| The API wins when both sides changed one field | One rule that needs no person and no waiting |
| What an edit changed is what the watch shows: the object before it and after it, with what admission webhooks and defaults made of it | It is what the API server stored. What somebody meant cannot be seen |
| A list merges by item only when its type declares that, and a map that is declared atomic is one value | [Kubernetes declares both](#lists), and guessing would break some of them |
| Two changes that each were fine can be wrong together. Only a refusal by the API server is taken back | Whether a configuration works is for the API server, health checks and people to say |
| Each object is merged and taken back on its own | Kubernetes has no transaction over objects |

This is built for configuration that people and programs edit through an API, and it
[puts speed, ease of use and truth before a guarantee for every race](../architecture.md#what-the-design-optimizes-for).

## How two changes merge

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

### When the whole object is written

- **Git does not have the object,** or it was deleted and made again.
- **The document is encrypted.** GitOps Reverser cannot read the fields in it. folder-apply can, so it merges the push in
  the cluster, and the commit of the edit then writes the result.
- **The watch or the file uses another `apiVersion`** than the version before.
- **A snapshot is written:** after a start, and for a type or namespace that is watched for the first time.

**Setting the old value on purpose is not seen.** If Bob finds `a1` and saves `a1`, nothing changed for Kubernetes.

**Memory.** Two versions of every object are kept while an edit waits, and one otherwise. For 5,000 small `Deployment`s
one is 3.5 MiB as JSON. The content of an encrypted type is not kept.

## How it is tested

- [`fieldmerge_test.go`](../../internal/fieldmerge/fieldmerge_test.go) has a case for every rule of
  [maps](#fields-and-maps) and [lists](#lists). [`property_test.go`](../../internal/fieldmerge/property_test.go) checks
  thousands of random `Deployment`s with the declarations of a real API server (the order of items only when nothing was
  pushed), also against `structured-merge-diff`, the
  library behind server-side apply, where the rules are the same.
- [`edit_in_file_test.go`](../../internal/git/edit_in_file_test.go) puts an edit beside a push in each kind of file: plain
  YAML, a kustomization that sets an image, a `configMapGenerator`, and a custom resource.
- [`applier_push_test.go`](../../internal/git/applier_push_test.go) has a test for each use case with folder-apply.
- **[Scenarios](../../internal/git/testdata/folder-apply) are short scripts of what people and programs do,** such as "Alice
  edits, somebody pushes, the apply fails halfway". Each is one that went wrong once. They run on a fake cluster, and with
  the real folder-apply on a real API server.
- [Random scenarios](../../internal/git/folder_apply_model_test.go) look for new ones. `task test-model-search` runs
  hundreds, `task test-model-replay` shows one, and `task test-model-shrink` makes a failure as short as it can, to keep
  as a scenario.
- [`version_line_test.go`](../../internal/git/version_line_test.go) checks that the worker believes the same whatever it
  hears first.
- [The folder-apply e2e](../../test/e2e/folder_apply_e2e_test.go) has an API server refuse a push and an edit of a
  `HorizontalPodAutoscaler`.

`structured-merge-diff` reads the declarations, and the merge itself is our own. As a merge the library does not follow
the rules on this page: it does not see a new order, it puts every new item last, and one field that the schema does not
know stops the merge of the whole object.
