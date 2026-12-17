# GitOps Reverser architecture

GitOps Reverser watches a Kubernetes API and writes what it observes to Git, as commits by the people
who made each change. Flux, Argo CD or GitOps Reverser's own applier, folder-apply, can apply the same
folders back; GitOps Reverser then decides when they apply, so an edit made in the API is never reverted
before it reaches Git.

This page names what the design is built from: the inputs it reads, the assumptions it takes about
them, and the few rules every part follows. It describes the operator as it is today. Reference
detail lives elsewhere: fields in `kubectl explain` and [configuration.md](configuration.md),
components in [components.md](components.md), and each mechanism in the design records this page
links to. Where this page and the source disagree, the source wins.

***

## What the design optimizes for

GitOps Reverser is for managing configuration, and the GitOps repositories that hold it, through an API. The people,
GUIs, CI jobs and agents that use it change a few objects at a time, and they want to see the result now. The design
puts three things first:

- **Speed.** An edit is live as soon as the API server accepts it, and normally in Git within seconds. It never waits
  for a lock, for the Git host or for an applier.
- **Ease of use.** People use the Kubernetes API they already have, and nobody resolves a merge conflict. One fixed
  rule decides: the API wins, for the field that both sides changed.
- **Truth.** An edit in Git comes from a version that the API server accepted. An edit and a push together can make an
  object that it has not accepted yet; when it refuses that one, [Git goes
  back](spec/merge-edits-by-field.md#when-the-api-server-refuses-the-two-together). With
  [attribution](#optional-attribution) on, a commit names the identity that the API server authenticated, or says that
  it is not known; nobody can type a name in. When a change has to give way, a commit, a log line or a metric is meant
  to say so. The known cases where nothing does are written down ([an edit that may be
  lost](facts/second-edit-before-a-repair.md#what-gitops-reverser-does-it-says-so), [after a
  restart](spec/merge-edits-by-field.md#after-a-restart)).

**It is not a transactional database.** The API server, Git and the applier are three systems, and they agree after a
moment, not at every moment. A transaction over all three would need a lock that everybody takes, including whoever
runs `git push`, and edits would stop whenever the Git host is down. Kubernetes has no transaction over two objects
either.

**So it is for configuration of which each object can be edited on its own,** and whose owners can live with Git and the
cluster differing for a while. A workflow that needs a change of several objects to be atomic, or every change to survive
a restart or a missing audit fact, needs something else.

**Races are handled by how likely they are.** Two people who edit one object in GUIs that hold a watch see each other's
changes arrive, so they rarely collide. A watch does not help with a push that is not applied yet, with an edit made
while an apply runs, or with a program that does not look. Those are ordinary here, so they are solved:
[an edit writes the fields it changed](spec/merge-edits-by-field.md).
[What is left](spec/merge-edits-by-field.md#design-choices-and-limits) gets a simple outcome instead of a mechanism that
slows down every edit. How often it happens depends on the installation, such as on how often people edit a `Secret`.

So the question for a race that somebody finds is: **is the outcome simple, and can people see it?** A rare race may
have a simple outcome. It should not have a hidden one.

***

## Ground rules

**The Kubernetes API is the source of truth for what GitOps Reverser writes.** Watch is the only
source of object state. Other authors may push to the same branch, and their commits stay. Git is a mirror
of the API's desired state: at once in a folder that is only mirrored, where the API's version of an object
wins as a whole, and as soon as the apply is done in a folder that is applied back.

**An edit writes the fields it changed.** In a folder that is applied back, the fields an edit did not change
stay as Git has them, and the API wins only where both sides changed one field. What an edit changed comes
from the watch alone: the object before it and the object after it. The version before is kept in memory, and
[where it is not known](spec/merge-edits-by-field.md#when-the-whole-object-is-still-written) the whole
object is written.

**GitOps Reverser writes Git; an applier deploys.** It never puts the cluster in line with Git,
and never checks whether an object is right: the API server does. An object in Git that holds an edit beside
a push goes back to the version the cluster runs when the API server refuses the two together. Where a folder
is applied back, it decides only when the applier applies. folder-apply is an applier like the others: a
process of its own, which holds the write access to the cluster, where GitOps Reverser holds the Git
credentials.

**Audit decides who wrote a version, never what changed.** The audit fact of a write names its author.
For a folder that Flux or Argo CD applies back, it also decides whether a write is the applier's;
folder-apply says itself what it wrote. What an edit changed comes from the watch alone.

**Applying back requires audit, whichever applier it is.** Until a cluster's facts arrive, no apply is asked
for (`AuditRequired`).

**A write by the applier is never an edit.** Its content is from a commit Git already holds, so it is
never mirrored.

**An object belongs to one applier.** In a folder that is applied back, what another applier does to an
object is not mirrored. Nothing changes hands by itself.

**One branch worker owns a branch, and handles its events one at a time.** Live events, snapshots,
saves, refreshes and push hints for one branch enter one FIFO queue, on one goroutine, which owns the
checkout. Anything that needs to know what is decided, committed or published asks that goroutine.

**Nothing concludes about the remote without reaching it.** The worker plans onto its last push
without fetching. A push is a compare-and-swap on the ref, and a push that finds the remote moved
fetches, resets and replays the decided writes. So anything that resolves, commits or concludes
without reaching a push advertisement must fetch, or refuse to conclude.

**Sensitive resources are never written in plaintext.** Secrets and configured sensitive types are
encrypted before they touch the worktree. If encryption cannot be configured, the write fails.

**Behavior is deterministic and pinned by tests.** Given the same observed state, configuration and
Git base, the operator makes the same decisions.

***

## Inputs

Everything GitOps Reverser does is a function of these inputs. Nothing else is read.

| Input | Answers | Required | Trusted for |
|---|---|---|---|
| **Discovery** (`CustomResourceDefinition`, `APIService`) | which types exist, their scope and preferred version | yes | what can be watched; a group that blinks out keeps its last facts for a grace period, so a discovery wobble never deletes from Git |
| **Watch**, one per `(GitTarget, type, namespace)` with `sendInitialEvents=true` | what each object is now, and each change while connected | yes | object state, and the order of one collection's changes |
| **Audit facts**, posted to `/audit-webhook/<audit-route>` | who made a write | for applying back, and for authors | the author of a version, and whether a write is Flux's or Argo CD's |
| **The Git remote**: ref advertisements, fetches, push answers | where each branch is, and what others pushed | yes | the branch tip, through a compare-and-swap push |
| **Push hints** (a `GitReceiver` delivery, a Flux source that fetched another commit) | that a branch may have moved | no | nothing on their own: a hint only makes the worker read the advertisement |
| **The configuration objects** (the `configbutler.ai` kinds) | what to mirror, where, with which credentials | yes | intent; checked in status by reconcilers, never at admission |
| **The applier** (a Flux `Kustomization`, an Argo CD `Application` or a `FolderApplier`, through its claim) | what it applies, who it writes as, and how an apply ended | for applying back | its own report of an apply's end, its configured identity, and folder-apply's list of what it wrote |

The two Kubernetes paths are kept apart on purpose. Watch carries the object, audit carries a name, and
they meet in one place: the resolver that joins a watch event to its fact. Audit never creates or
repairs object state, and a watch event never names an author.

Admission is not an input. It sees attempts before they persist, and a request that passes it can still
fail at storage; at admission a write has no `resourceVersion` to join on. The audit
`ResponseComplete` event is emitted after the write persisted, and carries the version.

***

## Assumptions

These are taken as given. Each has been tested at length, in e2e runs against kind, k3s and kcp and in
the [mutation-capture lab](spec/mutation-capture-lab-design.md), which records what an API server
emits and pins it as a corpus. The design does not guard against them failing; where one fails, the
consequence is named, and [what-we-do-not-do.md](what-we-do-not-do.md) records the decision.

1. **One watch delivers one collection's changes in the order they were stored.** Every rule that says
   "before" or "after" reads this order and nothing else. A replay (`sendInitialEvents`) delivers the
   current state and ends with a bookmark, so absence can be inferred inside that collection.
2. **Different watches share no order.** Two collections, or two types, are not ordered against each
   other, and `resourceVersion`s are compared only for equality. Where an order across watches would
   help (a `CommitRequest` filed after its writes), it is likely but never relied on: timers bound it.
3. **Every write's audit fact arrives, in the order the API server answered, within the grace.** The
   grace is 3 seconds (`--author-attribution-grace`). A folder that is applied back needs its types
   audited at `RequestResponse` level, since the version is read from the response body. A fact that
   does not arrive costs an author (the commit reads `unknown (attribution unresolved)`); on a folder
   that is applied back, an edit the applier reverted can then be lost.
4. **One request makes a version, and an applier does not send unchanged objects.** A
   `(uid, resourceVersion)` is created by exactly one request. A later request that changes nothing (a
   no-op patch, a server-side apply of an unchanged object) is answered with that version, and its fact
   names it too. The fact index keeps the first fact of a version, which is usually the maker's, but
   the audit order is the order requests finished: a no-op that finishes while the maker is still
   sending its response comes first (measured in
   [the mutation lab](../test/mutationlab/e2e/noop_apply_order_test.go)). So an applier that sends an
   unchanged object, Argo CD with `ServerSideApply=true`, is not applied back. Flux skips an unchanged
   object after its dry run, and a client-side apply sends nothing for one.
5. **The applier's identity is not spoofed.** Whoever can write as Flux or Argo CD already controls what
   is deployed, so GitOps Reverser does not defend against it.
6. **A held applier applies only when asked, and reports how its apply ended.** A `Kustomization` held
   suspended and an `Application` with automated sync off apply nothing on their own, apply the commit
   they were asked for, and report the end. Someone who resumes one by hand takes over that decision. A
   `FolderApplier` has no schedule to hold.
7. **The configuration is what the operator meant.** Audit routes, grants and appliers are set up
   correctly. A folder is applied only by the applier its `GitTarget` declares; an undeclared applier is
   tolerated in narrow cases only.
8. **The operator does not restart in the middle of its work.** Branch-worker state is in memory. A
   clean shutdown commits and pushes everything and settles every save; a restart starts from fresh
   snapshots. A crash, or a restart during an apply, is not designed for yet. When it is, the branch's
   history becomes durable, and nothing else has to.
9. **One replica does the work.** The watch manager and the worker manager run under leader election.
10. **Our kustomize render is the applier's, except for `${...}` tokens.** Kustomize never resolves a
    `${...}` token, so a live value at a rendered token was substituted out of band (Flux
    `postBuild.substitute`). Such a write is refused rather than written over the token
    ([render fidelity](#render-fidelity)).

***

## Mental model

```mermaid
flowchart LR
    subgraph SOURCE["Source cluster"]
        API["Kubernetes API"]
    end
    subgraph OPERATOR["GitOps Reverser"]
        WATCH["Watches<br/>one per collection"]
        FILTER["Sanitize and<br/>drop no-op changes"]
        AUDIT["Audit facts<br/>stream and index"]
        RESOLVE["Resolver<br/>waits up to the grace"]
        BW["Branch worker<br/>one queue per branch"]
    end
    GIT[("Git branch")]
    APPLIER["Flux, Argo CD<br/>or folder-apply"]

    API -->|watch events| WATCH --> FILTER --> RESOLVE --> BW
    API -.->|audit events| AUDIT -.-> RESOLVE
    BW -->|commit, push| GIT
    BW -->|"apply request, after a flush"| APPLIER
    GIT --> APPLIER -->|applies| API
```

Follow one edit: someone runs `kubectl apply` on a ConfigMap a `GitTarget` watches.

1. **The watch delivers it.** The collection's watch gets a `MODIFIED` with the new object.
2. **No-op changes are dropped.** The event is sanitized (status, `managedFields` and volatile metadata
   stripped) and compared with the last version accepted for that object. A status bump ends here.
3. **The author is resolved.** The resolver waits up to the grace for the audit fact joined on the
   object's uid and `resourceVersion`. The wait is per event, on the watch's own goroutine, so it never
   reorders a collection.
4. **The branch worker decides.** A write of the applier's is dropped. Any other joins its author's
   open commit window for that `GitTarget`.
5. **The window commits.** After 5 seconds of silence (`spec.commit.window`), a `CommitRequest`, a
   buffer limit or a conflicting write, the writer patches the document in place, commits as the author,
   and pushes. A push that finds the remote moved fetches, resets and replays.

If the watch was lost, a reconnect resumes from its cursor when the API server still holds that
history, and otherwise replays current state, which a snapshot reconciles
([state ingestion](#state-ingestion-and-not-losing-deletes)).

***

## Configuration model

Thirteen kinds, group `configbutler.ai`, version `v1alpha3`, all namespaced except `ClusterWatchRule`:

| Kind | Role |
|---|---|
| `WatchRule` | which namespaced resources, in which source namespaces, route to a `GitTarget` |
| `ClusterWatchRule` | which cluster-scoped resources route to a `GitTarget` |
| `GitTarget` | one folder: a `KubeProvider` mirrored to a path on a `GitBranch` |
| `KubeProvider` | one source-cluster connection, its credential, and who may use it |
| `GitProvider` | one repository, its credential, committer and signing key |
| `GitBranch` | one branch of that repository, held for every `GitTarget` that writes it |
| `GitReceiver` | the endpoint a Git host's push webhook calls |
| `CommitRequest` | a one-shot "save my open window now", with an optional message |
| `CommitWindow` | the record of one commit window, written by GitOps Reverser |
| `FluxClaim` | the Flux `Kustomization` GitOps Reverser holds suspended and asks to apply |
| `ArgoCDClaim` | the Argo CD `Application` whose automated sync it holds off, and whose syncs it starts |
| `FolderApplyClaim` | the `FolderApplier` it asks to apply |
| `FolderApplier` | one folder that folder-apply applies, as whom, and with which decryption key; reconciled by folder-apply, and never read by GitOps Reverser |

Connections are namespaced because a credential belongs in the namespace of whoever owns it, which lets
a team start mirroring without a platform admin. Grants on each connection (`allowedGitTargets`,
`allowedGitBranches`, `consumerNamespaces`) admit other namespaces; omitted, a grant admits its own
namespace. References are checked in status, not at admission, so Flux or Argo CD can apply a folder
of these objects in any order. `GitTarget.spec.path`, its references and a provider's URL are
immutable, so a folder never silently moves. The operator's own identity is the one credential no
namespace owns: a `KubeProvider` asks for it with `spec.inCluster`, and gets it only when the
installation lists it in `--in-cluster-kube-providers`. Field reference: [configuration.md](configuration.md).

***

## State ingestion and not losing deletes

Each `GitTarget` claims a set of collections, a type in one namespace or in all of them, from its rules,
intersected with the types discovery says can be followed. Each claimed collection gets one watch. A
controller-owned type (`Pod`, `ReplicaSet`) is not followable and gets none. There is no periodic list
and no timer-driven drift sweep.

**The first attempt replays.** After a start, or when a watch is replaced, the watch asks for its initial
events and collects them up to the end bookmark. That collection becomes one snapshot, queued to the
branch worker before any later live event of the collection. A later reconnect may resume from the
cursor Redis holds; one the API server no longer has (`410 Gone`) replays again. An API server without
initial events gets a buffered watch and a list instead, with the same result.

**A snapshot decides once.** It reconciles only its own collection. Objects it holds are upserted; a
managed document of that collection that the snapshot lacks is removed only under
`spec.prune.mode: Always`, because absence is an inference and `Never` and `OnEvent` do not make it.
The upserts and removals its first commit decided are what a replay onto a newer tip applies, and the
sweep never runs again there, so a document someone added meanwhile survives. On a branch that is
applied back, a snapshot taken while Git is ahead of the cluster (a commit not applied yet) is
discarded and asked for again, because it would revert that commit.

**History is opportunistic.** While connected, each change can be its own commit. Across a replay,
every version in between collapses into current state. Git holds state; the audit log holds each
step.

### Mark and sweep resync

Before a snapshot or a live write touches a folder, a structure-only gate reads the folder: content the
operator cannot safely edit (an unsupported kustomize feature such as a `secretGenerator` or JSON6902
patches, a duplicate identity, invalid YAML) refuses the whole folder with `GitPathAccepted=False` until
a person fixes it. The gate reads structure only, never discovery, so a discovery blink cannot refuse a
folder. A write-boundary refusal is narrower: the folder is fine, but one edit has nowhere to land, and
`spec.onRefusal: Reapply` can ask the applier to put the cluster back. In a folder applied back, an
object another applier owns (Flux's owner labels, Argo CD's tracking annotation, folder-apply's
`configbutler.ai/folder-applier`) is left alone. See
[the support contract](design/support-boundary/support-contract.md) and
[reconcile via watchlist mark and sweep](spec/reconcile-via-watchlist-mark-and-sweep.md).

***

## Optional attribution

Attribution is off in a default Helm install, and every commit is then authored by the committer.
Turned on, the API server posts audit events to `/audit-webhook/<audit-route>`, where the route is
`KubeProvider.spec.attribution.auditRoute` (default `<namespace>.<name>`). Mirroring needs no audit; a
folder that is applied back does.

**Two halves that never call each other.** The receiver accepts only a completed, successful,
persisted mutation, reduces it to a fact (user, verb, uid, `resourceVersion`, namespace, name, stage
time) and appends it to that route's per-type stream: Redis Streams by default, or an in-process ring
on one replica. The watch side follows the streams for the types it watches into a bounded index whose
entries live 10 minutes. A watch event registers a waiter on every key that could answer it, looks
once, and sleeps until a fact lands or the grace ends.

**The index files a fact under the strongest key it has.** `(uid, resourceVersion)` keeps the first
fact of a version, usually its maker's (assumption 4). A deletion takes a uid-keyed slot no later write may replace, since
a finalizer patch carries the deletion's version too, and a creation has a slot of its own. Weaker
keys (version alone, name, a `deletecollection`'s scope) serve only facts that lack a uid. A
`deletecollection` is one fact that every removal in its scope joins. Which key answered is the match
tier on `attribution_resolutions_total`; the ladder is in [spec/attribution.md](spec/attribution.md).

**Certainty over a plausible guess.** Naming a person is a consequential claim. A weak, late or absent
fact produces the explicit unresolved author, never a guessed one, and a fact that arrives after its
commit shipped never rewrites it. The audit ingress requires a client certificate from the audit CA;
that certificate is not bound to one route, so routes are not a tenant boundary
([security model](security-model.md)).

### Audit decides who wrote a version

For a folder an applier applies back, the worker makes one judgement about each write: whether it is
the applier's. For Flux and Argo CD, the audit fact says so:

- **Who the applier writes as is read from the applier.** For Flux: the ServiceAccount
  `spec.serviceAccountName` names, else the user of the `spec.kubeConfig` Secret's kubeconfig, else
  kustomize-controller's own ServiceAccount. For Argo CD: the application controller's ServiceAccount,
  for an `Application` that syncs to its own cluster. A user that cannot be read stops the folder from
  being applied back (`ApplierIdentityUnknown`). It is kept in memory, never stored.
- **Only an exact join makes a write the applier's.** Its fact was joined on the object's uid and
  `resourceVersion` (uid alone for a create or delete) and names the applier's user. A fact found any
  other way names the commit's author, and the write is mirrored. `managedFields` are never read: a
  write that only removes a field moves no entry, entries are stamped to the second, and an undo leaves
  an older apply's entry newest.
- **Every other write is an edit, and stays open** until an apply of a commit that holds it has ended.
  The applier's write over an open edit asks that applier for a `Repair`, which applies the tip that
  holds the edit once the hold ends. Order is the watch's: an edit, then the applier's write, in that
  object's stream. No clock decides, so a write the watch delivers late costs at most one apply too
  many, never an edit.
- **A second edit to the same object before the `Repair` lands** carries the reverted value of the first. Audit
  names both authors right, and not which fields they changed. The versions say that, so Git gets only what the
  second edit changed, and the `Repair` applies both. When both edits changed one field, the second wins, and a list
  that does not merge by item, such as `args`, is one field. An object that is written whole, such as an encrypted
  one, loses the first edit: the worker logs and counts it, with a few exceptions
  ([a second edit before a `Repair`](facts/second-edit-before-a-repair.md)).

**folder-apply writes over no edit, so it needs no `Repair`.** The worker keeps the version that the cluster has of each
object, and the version that Git had too while an edit waits. With that, folder-apply merges a push into the live object
([how it works](spec/merge-edits-by-field.md#in-a-folder-that-folder-apply-applies)).

**folder-apply lists its writes.** Its answer names the uid and `resourceVersion` of every version an apply
made, and the uid of every object it deleted, so nobody has to know who it writes as. The answer comes when
the apply has ended, and the watch can be faster. So the worker holds the live events of that applier's
folders while the apply runs, which delays nothing, since nothing is pushed then. A listed version is the
applier's. Every other write is an edit, with the author its audit fact names.

Code: [applier_writes.go](../internal/git/applier_writes.go),
[writers.go](../internal/applier/writers.go), [applier_reports.go](../internal/git/applier_reports.go). Direction:
[every change has an author](future/direction-every-change-has-an-author.md).

### Author and committer identity in Git

A commit carries two identities, and GitOps Reverser uses both. The **committer** is always the
operator (`GitProvider.spec.commit.committer`, default `GitOps Reverser <noreply@configbutler.ai>`).
The **author** is the person or ServiceAccount the fact names, with the name and email from the OIDC
claims the API server maps into `user.extra`
([sign in as yourself](articles/sign-in-as-yourself.md)), or else the username with a derived
`noreply.cluster.local` email. With attribution off, and for a snapshot, which has no actor, the author
is the operator too. With attribution on and no usable fact, the author is
`unknown (attribution unresolved) <attribution-unresolved@gitops-reverser.invalid>`: deliberately not
the operator, so a lost actor is visible in the history.

***

## Git write architecture

**A branch worker per repository branch.** It is keyed by the normalized repository URL and the branch,
and writes for the `GitBranch` that holds it: the oldest admitted one whose credential opens a push
session, decided in memory and again after a restart. It owns a clone under
`/tmp/gitops-reverser-workers/<GitBranch UID>`, and trusts nothing it finds there: its first cycle
fetches and resets. A `GitProvider` recreated under its name replaces the worker rather than moving it.

**Commit windows.** Events collect in windows, one per author and `GitTarget` (and change key, for
saves). Several stay open side by side while the dependency graph of the tree proves their files
apart; a write that reaches another window's files closes that window first. A window commits on its
`idleTimeout` (default 5s) or `maxDuration` (default 1m), on a `CommitRequest`, on the branch buffer
limit (`--branch-buffer-max-size`, default 8Mi), or when a snapshot, push hint, shutdown or apply comes
due. Commits wait out a 5-second push cooldown; an apply's flush and a save push at once. See
[concurrent author windows](design/concurrent-author-windows.md) and the
[CommitRequest contract](spec/commitrequest-design.md).

**The writer edits documents, not files.** Each commit scans the folder into a manifest index keyed by
object identity, resolves each event to one action, and touches only the files that change. An existing
document is patched in place wherever it lives, so comments, ordering and sibling documents survive. In a
folder that is applied back, the patch is what the edit changed
([how it merges](spec/merge-edits-by-field.md)). A
live value produced by a kustomize `images:` or `replicas:` entry is written back to that entry. A new
object is placed by the folder's declared `spec.placement`, else beside its one kustomize root (with a
`resources:` entry), else at `{namespace}/{group}/{resource}/{name}.yaml`. The layout of the folder's
other documents is not an input, so a person's edit never changes where the operator writes next.

**Retry, replay and outages.** A decided write is retained until a push lands. A push that finds the
remote moved fetches, resets and replays each retained write's decided actions onto the new tip; an
action whose plan changed nothing is no action, so a replay never reverts a newer change. A deleted
branch is re-created the same way, and a branch that does not exist yet is created from its parent
only when a write has something to commit. When the remote cannot be reached, writes stay retained,
retried from 10 seconds doubling to 5 minutes, and intake pauses once the branch buffer is full; every
`GitTarget` on the branch reports the outage. See
[pending writes](design/gittarget-branch-worker-pending-writes.md).

**Learning that the branch moved.** A push answer, a `GitReceiver` delivery, a Flux source that fetched
another commit, or the periodic refresh (`--git-refresh-interval`, default 10m, for a branch that has
gone quiet) all end in one check of the advertisement on the worker's queue. A refresh never writes
content: it publishes `GitBranch.status.remote`, `status.placement`, and whether the folder can still
be written.

### Bootstrap, encryption, and signing

- **Bootstrap.** The first write to a folder adds a `README.md`, and a `.sops.yaml` when encryption is
  configured. A folder that is applied back is bootstrapped even with nothing to write, because the
  applier needs it to exist. Bootstrap files are never deleted.
- **Encryption.** Core Secrets, and types `--additional-sensitive-resources` names, are written as
  SOPS/age documents, never appended to a shared file. Encrypting twice gives different bytes, so an
  unchanged Secret is not rewritten: a cache keeps its ciphertext, and after a restart the comment each
  encrypted file starts with names the live version it came from ([SOPS guide](sops-age-guide.md)).
- **Signing.** Commits carry OpenSSH signatures from the key `GitProvider.spec.commit.signing` names or
  generates ([commit signing](commit-signing.md)).

***

## Applying back

A `GitTarget` that names a `FluxClaim`, `ArgoCDClaim` or `FolderApplyClaim` is applied back. The claim
holds its applier (a `Kustomization` suspended, an `Application` with automated sync off; a `FolderApplier`
needs no holding), and the branch worker asks it to apply. Only the worker can decide when, because only it
holds the edits that are live and not yet in Git.

**folder-apply goes first.** When somebody pushed, the worker asks folder-apply to apply that commit before it pushes
anything, and holds its own pushes until the answer is in. An apply that failed does not hold them: the edits go to Git,
and the push is tried again.

**Flush, then ask, then hold.** For every other apply: when it comes due, the worker closes the windows the apply would
overwrite, pushes every write decided so far, and asks every applier with an apply due to apply that
tip, in one round. Then it pushes nothing to the branch until each reports its apply ended, for 5
minutes at most. Windows still commit locally meanwhile. So an applier applies the commit it was
asked for, and an edit made during the apply is never in it: that edit stays open, and the applier's
write over it asks for a `Repair` ([audit decides who wrote a version](#audit-decides-who-wrote-a-version)).

```mermaid
sequenceDiagram
    participant P as Person
    participant W as Branch worker
    participant G as Git
    participant A as Applier
    participant K as Cluster
    W->>G: flush: push the decided writes (tip R)
    W->>A: apply R
    Note over W: hold: push nothing until A ends
    P->>K: edit x
    K-->>W: x by the person: an edit, kept open, committed locally
    A->>K: apply R, writing x's older value
    K-->>W: x by the applier, per its audit fact: not mirrored, Repair due
    A-->>W: apply ended
    W->>G: push the edit (tip R2)
    W->>A: Repair: apply R2
```

**Why an apply comes due.** `ForeignCommit`: somebody else pushed, and the commit reaches what the
applier applies; the decided writes are replayed onto it first, so one apply carries both sides.
`Refusal`: an edit was refused and the target set `spec.onRefusal: Reapply`. `Repair`: the applier
wrote over an open edit. `CatchUp`: an object the API created must be adopted by the applier, which
prunes only what it applied, or the applier must converge once at start and when a `GitTarget` first
names the claim. A push of the worker's own asks for nothing, unless the claim sets
`spec.catchUpAfter`. No applier is asked before every initial snapshot of its `GitTarget`s is
published, so edits made while the operator was down reach Git first.

**The dispatcher carries out one attempt off the queue.** It checks again that the applier applies
this repository and branch, has a Flux `GitRepository` fetch the commit, resumes the `Kustomization`
with a request token and suspends it again, sets an `Application` operation pinned to the commit, or sends
a `FolderApplier` the commit's files. It records the operation on the claim's `status.operation`, never
retries on its own, and reports back;
the worker decides any retry. See [the applier claim](design/apply-trigger.md).

**folder-apply is a process of its own.** It is `kubectl apply -k` behind one HTTP call, and its bar is Flux: it
builds, orders, prunes and decrypts as kustomize-controller does, and accepts the same limits. The request
carries the files the build reads, as Git holds them, so folder-apply needs no Git credential. An encrypted
file is sent encrypted, and folder-apply alone reads the key that opens it. GitOps Reverser proves who it is
with its ServiceAccount token, and RBAC on the `FolderApplier` decides whether it may ask. It applies to
the cluster it runs in, or to the one a kubeconfig names.

**One applier per object.** folder-apply writes the name of its `FolderApplier` on each object, as Flux and
Argo CD mark theirs. An apply that meets an object of another `FolderApplier` fails and changes nothing of
it, and a prune leaves it alone. A person moves an object by removing that name from it first. See
[bi-directional GitOps with folder-apply](bi-directional-folder-apply.md) and
[its protocol](future/folder-apply-protocol.md).

***

## Render fidelity

GitOps Reverser renders a folder with its own kustomize build, which is also folder-apply's. Flux or Argo CD
may apply it with context the folder does not hold: a Flux `postBuild.substitute` value for a `${var}` token, or an
Argo CD `spec.source.kustomize` override. Mirroring the live value would replace the token in Git.

**Every write checks its own document.** Each rendered `${...}` value is compared with the sanitized
live object, on every path that writes a document: a live window, a resync, a generator input. One
that differs refuses the write, and the token stays in Git. The refusal is `GitPathAccepted=False`,
reason `RenderDoesNotMatchLive`, for the collection the write came from, and the next snapshot of that
collection that writes cleanly clears it, as for every other refusal. When the applier claim's
`Kustomization` substitutes the token, the dependency graph predicts the value it lands, and a live
value equal to it keeps the token. A `${...}` that renders to the live value (a CRD description, a KRO
template, a shell script in a ConfigMap) is written as usual.

Nothing else waits on it: a refused write leaves out only its own window, and live edits are written as
they arrive, from the operator's start on. See [render fidelity](design/support-boundary/render-fidelity.md).

***

## Observability

Metrics are OpenTelemetry instruments, scraped from `/metrics` with the controller-runtime series, all
named `gitopsreverser_*`. They follow the architecture: `watch_*` for ingestion, `git_*` for the branch
worker, `apply_*` for applies, `audit_*` and `attribution_*` for the author lookup, and
`resource_condition` for the kstatus trio of every object a person declares. Watch and audit are
measured apart, each stage counts once with a bounded `outcome`, and a mirrored resource is never a
label. The instrument list, queries and alerts are in [interpreting-metrics.md](interpreting-metrics.md).

***

## Operational boundaries

- **One active replica.** HA needs Redis for cursors, branch leases and a durable branch history
  ([HA plan](future/ha-gittarget-distribution-plan.md)).
- **No restart recovery beyond fresh snapshots** (assumption 8). Resume cursors are best effort.
- **GitOps Reverser is the only path to a deployment** for a folder applied back: while it is down, a
  Git push reaches the cluster only through a manual sync or `flux resume`.
- **Only Flux, Argo CD and folder-apply can be appliers.** The identity Flux or Argo CD writes as must be
  readable.
- **An apply by Flux or Argo CD cannot reserve time.** An edit made during one is reverted on the cluster until the
  `Repair` lands. A second edit to the same object before then loses the first when the object is written whole.
- **The hold is branch-wide.** Every `GitTarget` and save on the branch waits for the slowest apply,
  up to 5 minutes, so the branch layout is also a performance choice.
- **No pull requests;** the operator writes directly to branches.

***

## Where to read more

- [where-to-look.md](where-to-look.md): which object's status answers which question.
- [components.md](components.md): which package holds which responsibility, how the controllers wake
  each other, and the startup sequence.
- [definitions.md](definitions.md): the vocabulary.
- [spec/attribution.md](spec/attribution.md): attribution, the tier ladder and the wait.
- [spec/watch-event-ordering-and-attribution-grace.md](spec/watch-event-ordering-and-attribution-grace.md):
  ordering under the grace.
- [spec/type-followability.md](spec/type-followability.md) and
  [spec/typeset-owns-discovery-grace.md](spec/typeset-owns-discovery-grace.md): which types are watched.
- [spec/status-conditions-guide.md](spec/status-conditions-guide.md): conditions.
- [design/push-notification-and-reconcile-trigger.md](design/push-notification-and-reconcile-trigger.md):
  how the worker reads the remote.
- [layout/new-file-placement-rules.md](layout/new-file-placement-rules.md): placement.
- [what-we-do-not-do.md](what-we-do-not-do.md): scope that is declined, and why.
