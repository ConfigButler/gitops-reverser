# Upgrading

Breaking changes and the steps to adopt them, newest first. The machine-generated per-release
summary lives in [`CHANGELOG.md`](../CHANGELOG.md); this file is the human-written migration
guidance that the changelog's breaking-change entries link to.

We are pre-1.0, so breaking changes bump the **minor** version (release-please is configured with
`bump-minor-pre-major`) rather than the major. Read the relevant entry before upgrading across it.

## `serializeNamespace: false` refuses a folder with a document of another namespace

A `GitTarget` with `serializeNamespace: false` reports `GitPathAccepted=False`, reason `DocumentInOtherNamespace`, when
a document in its folder belongs to another namespace than the one its `WatchRule`s watch: a `metadata.namespace` of
its own, or the `namespace:` of a nested `kustomization.yaml` that lists it. The message names the file. Nothing is
written to the folder until it is fixed.

Such a folder was accepted before, and broke later: the operator never matched the document to its live object, so the
first edit or snapshot of that object wrote a second file, and an applier with `targetNamespace` (folder-apply, Flux)
then failed every apply with `namespace transformation produces ID conflict`.

To fix a refused folder, take the namespace out of the document or the kustomization, or move the file out of
`spec.path`. A document of the watched namespace itself is still accepted; its first edit takes the line out.
`pkg/manifestanalyzer.ScanRepo` gives the same verdict with `WithSerializeNamespace(false)`.

In the same folder, a Secret route `byType["v1/secrets"]` no longer needs `{namespace}`: `"secret-{name}.yaml"` is
accepted, because the folder holds one namespace.

## folder-apply and GitOps Reverser have to be of one release

They now speak version 2 of their protocol, and each refuses the other version. The chart upgrades both at once, so there
is nothing to do. During the upgrade a `FolderApplyClaim` can say `Configured=False`, `ProtocolNotSupported`, for about
a minute, and no apply is asked for then. If you pin the two images yourself, upgrade both.

folder-apply's memory limit is now 768 MiB instead of 512 (`folderApply.resources.limits.memory`), since a request can be
larger. If you set that value yourself, raise it when you apply folders of several MiB.

## With folder-apply, an edit is never written over

In a folder that folder-apply applies, a push is applied before the edits that wait go to Git, and folder-apply writes
only what the push changed. Nothing has to be set. What you can notice:

- **An edit stays in the cluster,** where it was written over for a moment before. `Repair` is gone for these folders.
- **An edit that is made while somebody pushes reaches Git after the apply,** and not before it.
- **An object that somebody edited can survive the deletion of its file.** The file comes back in a commit `Keep ...`,
  and `folder_apply_not_deleted_total{reason="edited"}` counts it. Delete it again once the edit is in Git.
- **A push can be taken back by GitOps Reverser,** in a commit `Take back the push to ...`, when the API server refuses
  it together with an edit of the same object. Alert on `gitopsreverser_apply_push_dropped_total{what="refused"}`.
- **An object that the push did not change is not written,** also when the cluster has something else in it. So a value
  that GitOps Reverser cannot mirror, in a type that no `WatchRule` watches, stays until somebody pushes to that object.
- **`spec.onRefusal: Reapply` puts back the refused edits alone,** and no longer the whole folder.
- **Fields the API server fills in no longer come to Git with every edit,** and a push to another field of an edited object
  is kept.
- **A push stays in Git for as long as its apply fails.** It is no longer undone after 5 minutes, and
  `gitopsreverser_apply_stale_snapshots_total{outcome="used"}` no longer counts for these folders. Alert on
  `gitopsreverser_apply_failures_total` instead.

Lists merge by the keys that their type declares, which both read from the source cluster at `/openapi/v3`. Every
authenticated user may read that by default (`system:discovery`). Without it, a list is one field. See
[how an edit merges](spec/merge-edits-by-field.md).

Nothing changes for a folder that Flux or Argo CD applies.

## The operator needs the `FolderApplyClaim` CRD, also without folder-apply

GitOps Reverser watches `FolderApplyClaim`s whether or not you use folder-apply. Since 0.64.0 it does not stay
up without the CRD, or without the permission to read it: it exits about 2 minutes after each start, with
`timed out waiting for cache to be synced`. Before you upgrade:

- **Apply the release's CRDs.** `helm upgrade` never adds or changes a CRD, so this holds for the chart too:

  ```bash
  kubectl apply -f https://github.com/ConfigButler/gitops-reverser/releases/download/<tag>/crds.yaml
  ```

- **If you write the operator's ClusterRole yourself, add these rules.** The chart's own role and `install.yaml`
  have them.

  ```yaml
  - apiGroups: ["configbutler.ai"]
    resources: ["folderapplyclaims"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["configbutler.ai"]
    resources: ["folderapplyclaims/status"]
    verbs: ["get", "update", "patch"]
  ```

The kind that the last error names can be another one, such as `ClusterWatchRule`. The cause is in an earlier
line: `no matches for kind "FolderApplyClaim"`, or `folderapplyclaims.configbutler.ai is forbidden`.

## A kustomization that names a URL is refused, whichever field names it

GitOps Reverser builds the kustomizations of a repository without reaching the network. A folder
whose build reaches a kustomization that names a URL or a Git repository in a field kustomize loads
is refused as `render-failed`, and the message names the kustomization file, the field and the URL.
That covers `patches`, `patchesStrategicMerge`, `patchesJson6902`, `replacements`, `configurations`,
`crds`, `openapi.path`, `transformers`, `generators`, `validators`, `helmCharts` and the files and
env files of `configMapGenerator` and `secretGenerator`, in the folder's own kustomization and in
every base and component it reaches, whatever the file is named. Only `resources:` was checked
before; every other field was fetched, from inside the cluster. A file named like a kustomization
that the build only copies, as the input of a `configMapGenerator` or `secretGenerator`, is data
and is not checked.

A `transformers:`, `generators:` or `validators:` entry that names a kustomization is refused too,
and so is plugin configuration, inline or in a file, that holds a URL in any field but its
`metadata`. To keep such a folder, put the file in the repository and name it by its path.

## `RenderMatchesLive` is gone; a write over a `${...}` token is refused like any other

GitOps Reverser no longer writes a `RenderMatchesLive` condition, and `kubectl get gittarget -o wide`
has no column for it. A `GitTarget` that had one keeps it as the earlier version last wrote it: nothing
updates or reads it, so ignore it. A write that would put a live value where the folder holds a `${...}`
token the live object does not match is refused, as before. It now shows as `GitPathAccepted=False` with reason
`RenderDoesNotMatchLive`, and `Ready=False`, `Stalled=True` with the same reason. The message names the
object, the file, the token and the field. It clears like every other refusal: the next snapshot of that
collection that writes cleanly clears it. A refused `GitTarget` is checked again on each reconcile, and
the `reconcile.configbutler.ai/requestedAt` annotation asks for a check at once.

Only the refused write is left out. Edits of other objects in the folder are written; they used to be
dropped until a recheck measured the whole folder clean. A live edit made while the operator starts, or
while a collection lists, is written as it arrives, where it used to be held until its collection had
replayed.

`Ready` still waits for every watched collection's first snapshot to reach Git, with reason
`SnapshotsPending` and a message that names the collections; the reason was `Rechecking`. A snapshot
that failed to reach Git holds `Ready=False` with reason `SnapshotFailed`, naming the collection and the
error, and every reconcile takes it again. Read `Ready` where you waited for `RenderMatchesLive=True`.

`git_writes_dropped_total` has no `render_fidelity_pending` or `render_fidelity_diverged` series. A
refused live write is counted in `git_commit_failures_total{reason="refused"}`. A `CommitRequest` no
longer fails because render fidelity was not established.

A custom resource whose CRD serves `/scale` is mirrored like any other type. It was refused as not
followable, with reason `scale-path-unresolved`, so a rule that selected it watched nothing of it.

## Applying a folder back requires audit, and the applier's writes are told by it

A folder whose `GitTarget` names an applier claim is applied back only when the `GitTarget`'s source
cluster sends its audit events to GitOps Reverser, with author attribution on. Its `KubeProvider` shows
it: `AuditFactsReceived=True`. Until then the `GitTarget` is `ApplierClaimReady=False`, reason
`AuditRequired`, and no apply is asked for; the applier claim keeps its applier held. Mirroring needs no
audit, as before.

Cover the types the folder holds at `RequestResponse` level: the join reads the `resourceVersion` a write
made from the audit event's `responseObject`. See
[applying a folder back needs `RequestResponse`](attribution-setup-guide.md#applying-a-folder-back-needs-requestresponse).
A cluster whose audit you cannot configure, such as AKS, EKS or GKE, can be mirrored one way.

While an apply GitOps Reverser asked for runs, it pushes nothing to the branch, for 5 minutes at most.
Edits made meanwhile are committed and pushed once the apply ends, so a `CommitRequest` made during an
apply is `Committed` after it.

A write is the applier's when its audit fact names the user the applier writes as, and such a write is
never mirrored. `managedFields` decide nothing any more. The applier claim reads that user from the
applier:

- **Flux:** the ServiceAccount `spec.serviceAccountName` names; else the user of the kubeconfig
  `spec.kubeConfig.secretRef` names, read from that Secret (its client certificate's common name, or its
  ServiceAccount token's subject); else kustomize-controller's own ServiceAccount. The applier claim's
  `KubeProvider` identity needs `get` on that Secret.
- **Argo CD:** the application controller's ServiceAccount, for an `Application` whose destination is
  the cluster Argo CD runs in.

A user that cannot be read, such as a kubeconfig with an exec plugin or an `Application` that syncs to
another cluster, makes the `GitTarget` `ApplierClaimReady=False`, reason `ApplierIdentityUnknown`, and
nothing is applied. Set `spec.serviceAccountName` on such a `Kustomization`. An `Application` that syncs
with `ServerSideApply=true` gets the same reason: sync it with the default client-side apply.

`apply_echoes_total`, `apply_window_collisions_total` and `apply_window_barriers_total` are gone, with
the apply window they counted. `barrier_list_duration_seconds` has no `barrier="apply"` series any more.
`apply_requests_total{reason="Repair"}` counts the applies that put a reverted edit back.

## An applier the repository does not declare is checked too

GitOps Reverser reads what a claimed `Kustomization` or `Application` applies from the object in its
cluster when the repository does not declare it. A push or an apply then closes only the commit windows it
overwrites, as for a declared one. It still closes every window when what the applier applies is not known:
its spec renames objects (`spec.namePrefix`), or changed since its last apply.

It also checks the folder. A `GitTarget` whose applier claim holds an undeclared applier of another folder
was `Ready`; it is now `ApplierClaimReady=False`, reason `PathNotApplied`. Point the claim at the applier
that applies the `GitTarget`'s `spec.path`.

## `pkg/manifestanalyzer` gives a file that is too large a code of its own

A YAML or JSON file over 10 MiB, or another generator input over 1 MiB, is refused as `file-too-large`
(`IssueFileTooLarge`), where it was `foreign-file`. A consumer that offers to ignore a `foreign-file` no
longer offers it for a file that may hold manifests. The same code is in the `GitTarget`'s message.

`ScanRepo` takes `spec.ignoredFiles` lines (`WithIgnoredFiles`), and each candidate carries the lines
`new-target` would suggest, with whether they are enough: there is no need to delete files and scan again.

## `CommitRequest.status` describes the commit, and is no longer trusted

`status.lastCommit` replaces `status.commit` on a `CommitRequest`. It is the commit the request made, as
Git holds it, where `status.commit` was the hash alone:

```yaml
status:
  author:
    username: oidc:alice
    attribution: Resolved
  lastCommit:
    hash: 4a183373e097305619a1f2091f719bf5bda4ef5e
    message:
      subject: "Raise the log level"
    author:
      name: Alice Jansen
      email: alice@example.com
    committedAt: "2026-12-09T09:14:02Z"
```

| Was | Is |
| --- | --- |
| `status.commit` | `status.lastCommit.hash` |
| `status.author.name`, `status.author.email` | `status.lastCommit.author`, for the commit's author |
| `status.author` omitted | `status.author.attribution` says why there is no `username` |
| `status.gitTargetUID` | gone |

**Upgrade for this if anybody but you can write `commitrequests/status`.** Earlier versions read the
request's author back from its status. Whoever could write that status, which includes every
administrator of a source cluster that serves `CommitRequest`s, could save under another person's name,
and past a `GitTarget` that did not admit the request. Both are now kept in memory.

To upgrade:

1. Let the saves in progress finish. Finished requests can stay: they are still readable, without
   their commit.
2. Apply this release's `commitrequest-crd.yaml` on each source cluster that serves `CommitRequest`s
   (`spec.commitRequests` on its `KubeProvider`). It is at schema revision 7, and an older CRD rejects
   the new `status.author`, so a request there is never claimed.

## `CommitRequest.spec.catchUp` is gone

`spec.catchUp`, the `Applied` condition and `status.appliedRevision` are removed. A save is finished when
it is in Git: the cluster already runs it, and an apply right after it changed nothing there, while it
closed other people's open commit windows and could lose their messages.

Leave `catchUp` out of the requests you create; an API server that validates strictly refuses it.
Wait for `Ready=True` with `Pushed=True` where you waited for `Applied`. To keep a `Kustomization`'s
`status.lastAppliedRevision` level with the branch, use the `FluxClaim`'s `spec.catchUpAfter`, which is
[off by default](#fluxclaimspeccatchupafter-is-off-by-default).

## `FluxClaim.spec.catchUpAfter` is off by default

The default is `0s`, where it was `1m`. A `Kustomization` is no longer applied a minute after a push of
GitOps Reverser's own: the cluster already holds that edit, and the apply closed open commit windows and
could revert an edit made while it ran. Applies that bring something to the cluster are unchanged.

- **If something reads `status.lastAppliedRevision` or the `GitRepository`'s artifact,** such as a commit
  status or a step that publishes what was applied, set `catchUpAfter: 1m` on the `FluxClaim`.
- **A `FluxClaim` that exists keeps `1m`.** The API server stored the old default in it. Set
  `catchUpAfter: 0s` to turn it off.

## `serializeNamespace: false` counts only the namespaces that are watched

A `GitTarget` with `serializeNamespace: false` whose `WatchRule`s all watch one other namespace is
accepted. It was refused with `MultipleSourceNamespaces`, because the `GitTarget`'s own namespace was
counted too.

Changing the only rule's `sourceNamespace` on such a target is therefore no longer refused. It re-points
the folder: its documents then stand for the objects of the new namespace. See
[whether documents carry their namespace](configuration.md#whether-documents-carry-their-namespace-specserializenamespace).

## A restart ends a save

A `CommitRequest` that was claimed and not finished when GitOps Reverser stops no longer continues
afterwards. It ends `Ready=False` with `Stalled=True`, reason `Interrupted`. Saves that are collecting
their window at a graceful stop are still committed and reported, as before. No edit is lost; save again
if the message is missing. See [A restart ends a save](configuration.md#a-restart-ends-a-save).

## `AuthorUnresolved` is a failure

A `CommitRequest` that no audit event names, on a cluster that sends audit events, ends `Ready=False`
with `Stalled=True`. It was `Ready=True`, which reads as success, although the save's message is lost.
A client that handles `Stalled=True` needs no change.

## Encrypted files are rewritten once, then survive a restart

Every file the operator encrypts starts with a comment that names the live version it was written from:
`# configbutler.ai/source: uid=… resourceVersion=…`. After a restart, a file whose version is still live
is kept, where every restart used to encrypt every Secret again and commit the result.

Files written by an earlier version have no comment, so the first start after the upgrade encrypts each
of them once more: expect `chore: reconcile` commits in every repository that mirrors Secrets. Nothing
needs to be done.

A restart no longer re-encrypts files after `.sops.yaml` changed. Run `sops updatekeys` on the existing
files, as in [Rotation](sops-age-guide.md#rotation-new-recipientkey).

## `spec.ignoredFiles` replaces `.gittargetignore`

The files in a `GitTarget`'s folder that the operator leaves alone are listed in the `GitTarget`,
in `spec.ignoredFiles`: one `.gitignore` line per entry, relative to `spec.path`. The operator no
longer reads `<spec.path>/.gittargetignore`, and a folder's bootstrap files no longer include one.

To upgrade, move each folder's patterns into its `GitTarget`, and delete the file:

```yaml
spec:
  path: apps/shop
  ignoredFiles:
    - scripts/
    - legacy/*.yaml
    - "!legacy/keep.yaml"
```

A `.gittargetignore` left in a folder refuses nothing, and its patterns are no longer applied. The
operator logs a warning once when it finds one: move any active patterns to `spec.ignoredFiles`,
then delete the file.

A pattern that matches every file or every manifest (`*`, `**`, `/`, `**/*`, `*.yaml`, `*.yml`,
`**/*.yaml`, `**/*.yml`) is rejected when the `GitTarget` is applied. A refusal that named
`.gittargetignore` names `spec.ignoredFiles`, and the operator is the one to fix it, since the
patterns are the `GitTarget`'s. A Helm chart in the folder needs no pattern: its files are read,
and never managed or written.

Documentation, licenses and Git files need no entry either: default patterns, read before
`spec.ignoredFiles`, ignore `*.md`, `*.markdown`, `LICENSE`, `LICENCE`, `COPYING`, `NOTICE` (each
also with `.txt`), `.gitignore`, `.gitattributes`, `.gitkeep` and `.keep`. An entry overrides a
default as in any `.gitignore`: `!docs/guide.md` takes one file back, `!*.md` every Markdown file.
A file a `configMapGenerator` reads (`files:`, `envs:`) is read whatever the patterns say, so a
generator that reads `docs/guide.md`, or an env file under a folder an entry ignores, needs no
entry. The operator's own `README.md`, `.sops.yaml` and `kustomization.yaml` are never ignored
either.

A key added to a generated ConfigMap whose entry reads only `files:` is written to a new file named
after the key, in the folder of those files (beside the kustomization for an entry with no inputs),
and listed in `files:`; inputs in more than one folder, or a file or folder already at that path,
refuse it. A removed `files:` key leaves `files:`, and its file is deleted when nothing else reads
it. Both were refused before.

An ignored file is not hidden from Flux or Argo CD, so a watched object it declares is refused
rather than written a second time: the write or resync that would create it fails with reason
`WriteBoundaryRefused`, naming the object and both files. Leave the object out with the
`WatchRule`'s `objectSelector` to keep the file by hand, or remove the pattern so the operator owns
the file.

## A window closes early only when the graph ties the two writes together

Commit windows stay open side by side unless one window's change reaches what the other changes or
reads, in the dependency graph of the branch's tree. Two documents of one file, two files under one
kustomization, and an overlay beside a folder it does not read each keep a window now.

The close reasons say why. `UnprovenFootprint` is gone, on a `CommitWindow`'s `status.closeReason`
and as `close_reason="unproven_footprint"` on `gitopsreverser_git_commit_windows_total`. Two
values replace it:

- `Reaches` (`reaches`): one change reaches what the other changes, such as an edit of a base and
  an edit of the overlay that renders it. The branch worker's log names the chain.
- `ReachUnknown` (`reach_unknown`): the graph cannot tell the two apart, such as a write whose reach
  meets a remote base, or one made while the checkout does not hold every decided write.

`FootprintFallback` is now `PlanFallback` (`plan_fallback`): a commit that changes other files than
its window's plan makes the worker hold one window at a time. A query or alert on an old value
matches nothing; replace it with the new ones. A `CommitRequest`'s `Ready` message names the new
reasons too.

## Commit window timers are capped at five minutes

`GitTarget.spec.commit.window.idleTimeout` and `maxDuration` accept at most `5m`, down from
`24h`. All three `CommitRequest.spec.window` timers already have the same `5m` ceiling. Defaults
remain `5s` idle and `1m` maximum on targets, and `5s` attach and `2s` maximum on requests.
A save still replaces the target's timers when it attaches; each limit applies to its own timer,
not to the total time from the first write through a successful push.

Before upgrading, inspect target settings:

```bash
kubectl get gittargets -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,IDLE:.spec.commit.window.idleTimeout,MAX:.spec.commit.window.maxDuration'
```

Reduce values above five minutes in both the live targets and their Git manifests or Helm values,
keeping `idleTimeout <= maxDuration`. Use a few seconds for interactive editing. The CRD refuses a
value above the ceiling from then on, so a manifest that still carries one fails to apply.

A stored target is not rewritten, and the controller keeps using a larger value it holds until you
lower it. An API server that ratchets CRD validation (Kubernetes 1.30 and later) still accepts an
update that leaves the field in place; an older one rejects every write to the target but a status
update until the value is lowered.

## Annotations name a change and save it

With attribution on, the Helm chart installs the `change.configbutler.ai` `ValidatingAdmissionPolicy`
(`attribution.changePolicy.enabled`, on by default), and so does `config/`. It changes what some
writes do
([naming a change on the write](configuration.md#naming-a-change-on-the-write)):

- **A write that sets or changes `kubernetes.io/change-cause` is a save.** `kubectl annotate` of a
  change-cause, a manifest that sets one, or kubectl's deprecated `--record` now commits the
  author's change under that text, through a `CommitRequest` GitOps Reverser creates, where it used
  to wait for the window's timers and a generated message. The commit closes about 2 seconds after
  the request GitOps Reverser files for the write attaches. To keep the old behavior, set
  `attribution.changePolicy.enabled: false`, or delete the policy.
- **A bad `configbutler.ai/change-key` or `configbutler.ai/commit-message` is refused** by the API
  server, with a message that says why. Neither annotation meant anything before, so only an object
  that already carries one with a value that breaks the rules is affected, and only when a write
  changes that value.
- **The operator creates `CommitRequest`s** in a `GitTarget`'s namespace: its role gains `create` on
  `commitrequests`.
- **A source cluster** needs the release's `change-policy.yaml` applied for its writes to carry
  annotations; without it nothing changes there.

The default `liveTemplate` subject now names a keyed change: `chore: sync 1 resource in change
<key>`. A keyless commit's subject is as before.

## Commit messages end with trailers

A commit's message ends with its [trailers](commit-messages.md#commit-trailers) after a blank line:
an `Audit-ID-Strong: <id> (<match>)` line for each API request a strong match links to an object
the commit writes, an `Audit-ID-Weak: <id> (<match>)` line for each one a weak match links, the
`Audit-Strong-Count`, `Audit-Weak-Count` and `Audit-Unattributed-Count` record counts, and a
`Commit-Request` line when a save is attached, whether or not it set the message. The built-in `liveTemplate`
renders them, and a save without a `requestTemplate` is its message followed by them. A
`liveTemplate` or `requestTemplate` of your own has them only where it renders `{{.Trailers}}`;
leave it out to keep messages as they were. Templates also receive `.Requests`, `.Account`, and
`.Requests` on each resource. A tool that compares a save's commit message with the request's
`spec.message` should compare the part before the trailers.

A `CommitRequest`'s `spec.message` may not contain a line starting with any `Audit-` key or
`Commit-Request` followed by a colon, in any case, nor git's scissors line
(`------------------------ >8 ------------------------`), which hides the trailers after it: the API
server refuses it, and a stored request that has one fails.

A `CommitRequest` waits, before it attaches, until the watch has queued every write made before it,
up to 10 seconds. It is best effort: a save can still miss an earlier write, or hold a later one (see
[the save request](configuration.md#commitrequest)). A request that did not wait says so on its
`Ready` message.

## Attribution tiers are named for their evidence

`gitopsreverser_attribution_resolutions_total{tier}` takes new values, the same words a commit's
[trailers](commit-messages.md#matches-and-their-strength) use for the match:

| Old `tier` | New `tier` |
| --- | --- |
| `exact` | `uid_version` |
| `delete_sticky` | `delete_uid` |
| `deletecollection_body_uid` | `collection_uid` |
| `latest` | `delete_uid_fallback` |
| `resource_version` | `version_only` |
| `name` | `name_only` |
| `deletecollection_scope` | `collection_scope` |
| `absent` | `absent` |

A query, alert or dashboard that filters on an old value matches nothing; replace it with the new
one. A query on `tier!="absent"`, the coverage rate, is unchanged.

A `CommitRequest`'s creator, counted under `exact` before, is counted under its own value,
`create_uid`: that lookup checks the UID alone, so it is not a version match. A query for
`tier="uid_version"` that should still count saves' creators adds `create_uid`.

## `close_reason="identity_change"` is three reasons

`gitopsreverser_git_commit_windows_total` no longer has `close_reason="identity_change"`. What it
counted is now one of three values: `other_target` (a write of another `GitTarget` on the same
branch), `unproven_footprint` (another author wrote where the files cannot be proven apart), or
`single_window` (another author wrote after the worker fell back to one window at a time). A query or
alert on `identity_change` matches nothing; sum the three for the old total. See
[interpreting metrics](interpreting-metrics.md).

A `CommitRequest` whose window a write outside it closed early this way, or by `path_conflict` or
`footprint_fallback`, still ends with the same reason, and its `Ready` message says why it closed.

## A `CommitRequest`'s `status.author` is an object

`status.author` names the request's creator as `username`, plus the `name` and `email` their login
carried (an OIDC name and email claim), when the audit event has them:

```yaml
status:
  author:
    username: oidc:alice
    name: Alice Jansen
    email: alice@corp.example
```

It was the username alone. Read `.status.author.username` where you read `.status.author`; the
`Author` column of `kubectl get commitrequests` already does. With the name and email kept, an empty
commit (`whenNothingToCommit: CommitEmpty`, when no write reached the save in time) is authored as
`Alice Jansen <alice@corp.example>`, like the person's other commits, instead of by username. Its
message is also framed by the target's `requestTemplate`, as every other save's is.

A stored `CommitRequest` whose `status.author` is still a string cannot be read by this release, and
one such object stops every `CommitRequest` on that cluster from being served, not only itself.
Finished requests stay for 48 hours, so there usually are some. Before upgrading, let the saves in
progress finish, then delete every `CommitRequest` on the cluster GitOps Reverser runs in and on
each source cluster that serves them (`spec.commitRequests` on its `KubeProvider`):

```bash
kubectl delete commitrequests --all --all-namespaces
```

The `CommitRequest` CRD is at schema revision 2. On each such source cluster, apply this release's
`commitrequest-crd.yaml` too: a revision 1 CRD rejects the new `status.author`, so a request there
is never claimed.

## An empty repository gets its default branch first

In an empty repository with `spec.parentBranch` omitted, a `GitBranch` whose `spec.branch` is not
the repository's default branch no longer creates `spec.branch` as the repository's first branch.
The default branch the server names (`main` on GitHub, Gitea and Forgejo) is created first, with one
empty commit authored and signed like the provider's other commits, as soon as the worker picks up
work for the branch, and `spec.branch` starts from it once there is a change. On Gitea and Forgejo
the first branch pushed became the default branch, so a review branch used to become the default,
and later branches built on it.

That is a write to the default branch, so the provider's `spec.allowedGitBranches` must allow it for
the `GitBranch`'s namespace. If it does not, the `GitBranch` reports `Ready=False`, `Stalled=True`,
reason `DefaultBranchCreationNotAllowed`, its `GitTarget`s report `GitBranchNotReady`, and nothing is
written until you allow the branch or push a first commit to it:

```yaml
allowedGitBranches:
  - consumerNamespaces: {from: Same}
    branchPatterns: ["main", "reverser/edits"]
```

A `GitBranch` whose `spec.branch` is the default branch, as in the quickstart, is unaffected. So is
a server that does not name its default branch (Git protocol v0), where `spec.branch` is still
created as the first branch. `status.remote.parent.branch` now names the default branch of an empty
repository when the server reports it.

## A `CommitRequest` reports each phase as the worker reaches it

A request's progress and outcome are written as soon as its branch worker reports them, instead of
at a two-second poll. Once the worker has registered a request, the poll is only a ten-second
fallback.

A client that waits for its request to be registered before it writes, as `SaveInProgress` asks,
learns of the registration sooner. It used to learn of it up to two seconds late, which is the whole
default `maxDuration`, so the window often closed on the earlier writes under the save's message,
and the save's own writes committed under the generated message, or under the next save's message.
That is less likely now, not ruled out: the window's `maxDuration` still runs from the attach,
whatever the client does, so a write delivered late (its audit fact names its author late), or a
write of another author or `GitTarget` that closes the window, can still split a save. A save that
must hold every write gives its request a longer `spec.window.maxDuration`.

`SaveInProgress` is decided when the worker registers the request, after its author was found. A
client that relies on it to keep two of its saves apart waits for the `Reconciling` reason
`WaitingForWindow` or `CollectingWindow` before it makes the save's edits, not only for
`Ready=Unknown`.

## A source-cluster request no path can serve ends `NotAllowed`

A `CommitRequest` on a source cluster whose `GitTarget` mirrors another cluster, either the cluster
GitOps Reverser runs in or one whose `KubeProvider` serves no `CommitRequest`s, ends `Ready=False`
with reason `NotAllowed`, naming both clusters. It used to keep no status at all. It finishes, so on
a `KubeProvider` with `commitRequests: ReconcileAndDeleteFinished` it is deleted after the TTL.

## A save is pushed at once

A push that a `CommitRequest` waits on no longer waits out the five-second push cooldown, as a push
an apply waits on already did not. Two saves in a row each resolve as soon as their commit is
pushed. Commits that no save waits on still share one push per cooldown.

## Upgrading from 0.54.0: drain the `CommitRequest`s first

Existing providers, branches, targets and claims keep running across this upgrade; none of the
0.53.0 recreation [below](#upgrading-from-0530-recreate-the-connection-objects-in-one-pass) applies.
What needs ordering is the `CommitRequest`s that are in progress: 0.54.0 wrote progress conditions
this release does not take over, so a request still open when it starts can stay open for good.

1. Stop creating `CommitRequest`s: pause the automation and people that create them.
2. Wait for every request to end. This lists the ones that have not, and should come back empty
   once each has passed its `spec.window` bounds:

   ```bash
   kubectl get commitrequests -A -o json | jq -r '.items[]
     | select([.status.conditions[]? | select((.type == "Ready" or .type == "Stalled")
         and .status == "True")] | length == 0)
     | "\(.metadata.namespace)/\(.metadata.name)"'
   ```

3. Adjust the audit policy and values, as the [entry below](#the-admission-webhook-is-gone-a-commitrequests-author-comes-from-audit)
   describes: `commitrequests` `create` and `patch` at `RequestResponse` level, and no
   `servers.admission` or `--admission-webhook*` settings.
4. Apply the release's `crds.yaml`, then upgrade, as the
   [chart's upgrade steps](../charts/gitops-reverser/README.md#upgrading) describe.
5. Remove the admission webhook's leftovers.
   - **Helm** deletes the `ValidatingWebhookConfiguration` and the `Certificate` it rendered, but
     not the Secret cert-manager wrote for that certificate. Delete it:

     ```bash
     kubectl -n gitops-reverser delete secret gitops-reverser-admission-server-cert --ignore-not-found
     ```

   - **`install.yaml`** is applied with `kubectl apply`, which removes nothing. Delete the three
     resources yourself:

     ```bash
     kubectl delete validatingwebhookconfiguration gitops-reverser-validate-operator-types --ignore-not-found
     kubectl -n gitops-reverser delete certificate gitops-reverser-admission-server-cert --ignore-not-found
     kubectl -n gitops-reverser delete secret gitops-reverser-admission-server-cert --ignore-not-found
     ```

   The names are those of a release named `gitops-reverser` in namespace `gitops-reverser`; use
   yours if they differ.
6. Run the command from step 2 again. A request it still lists was open across the upgrade and may
   never end; one made on the cluster GitOps Reverser runs in, for a `GitTarget` that mirrors another
   cluster, certainly will not. Delete each, and create it again: on the cluster the `GitTarget`
   mirrors, for such a `GitTarget`. Then resume creating requests.

## The admission webhook is gone; a `CommitRequest`'s author comes from audit

GitOps Reverser installs no admission webhook. The chart no longer renders the
`ValidatingWebhookConfiguration`, its `Certificate` and Secret, or port `9443` on the controller
`Service`, and the command-author records in Redis (`author:v1:command:*`) are no longer written;
those that remain expire on their own.

- **Values and flags.** Drop `servers.admission` from your values, and the `--admission-webhook`,
  `--admission-webhook-bind-address` and `--admission-webhook-cert-*` flags from a hand-written
  Deployment: the controller refuses to start with one of them.
- **cert-manager is needed only for a certificate.** The chart renders its self-signed `Issuer` only
  when it mints one: the audit ingress certificates with `attribution.enabled`, or the metrics
  certificate with `servers.metrics.tls.enabled`. The default install needs no cert-manager.
- **A request's author.** A `CommitRequest`'s author comes from its own audit event, as a write's
  does, and is reported in `status.author`. The `AuthorAttributed` condition is gone. Keep `create`
  and `patch` of `commitrequests` in your audit policy at `RequestResponse` level: the author is
  matched by the uid and resourceVersion in the response, which `Metadata` level leaves out, and
  server-side apply creates with a `patch`. The write catch-all of the
  [tuned policy](../test/e2e/cluster/audit/policy.yaml) covers both. A request no audit event names, on
  a cluster that sends audit events, ends `Ready=True` with reason `AuthorUnresolved` and saves
  nothing. With attribution off, a request names nobody, as it did with the webhook off.
- **Status while it runs.** A `CommitRequest` in progress is `Ready=Unknown`, reason `Saving` until the
  branch worker reports a phase, rather than `Ready=False`. Automation that waits for `Ready=True` or
  `Stalled=True` is unaffected.
- **`spec.window.attachTimeout` defaults to `5s`**, since the request now waits for its own audit event
  as its edits do. A request that sets it keeps its value.
- **A request is registered once its author is found**, no longer at creation. A client that creates a
  request and then makes the edit it saves, on a `GitTarget` whose windows close on the first silence
  (`idleTimeout: "0s"`), waits for `Ready=Unknown` before the edit, or the edit can commit alone.
- **A `GitTarget` that mirrors another cluster.** A `CommitRequest` on the cluster GitOps Reverser runs
  in, for such a `GitTarget`, is refused with reason `NotAllowed`. Create it on the cluster the
  `GitTarget` mirrors instead, as described in
  [serving the `CommitRequest`s of a source cluster](configuration.md#serving-the-commitrequests-of-a-source-cluster).

A `CommitRequest` may also name a `GitTarget` in another namespace now, in
`spec.gitTargetRef.namespace`, which that `GitTarget` admits in `spec.allowedCommitRequests`. Omitted,
the list admits the `GitTarget`'s own namespace, as before.

## A `FluxClaim` applies the tip a minute after GitOps Reverser's own pushes

A push of GitOps Reverser's own asks no apply at once, and in 0.54.0 asked none at all, so a
`Kustomization`'s `status.lastAppliedRevision` and its `GitRepository`'s artifact stayed at the last
commit somebody else pushed. `spec.catchUpAfter` sets when that lag is caught up: once the applier
has stayed behind the tip that long, an apply of the tip is asked for, one for a whole burst of
saves. A `FluxClaim` defaults to `1m`; set `0s` to keep 0.54.0's behaviour. An `ArgoCDClaim`
defaults to `0s`. A `CommitRequest` that sets `catchUp: AfterPush` has the tip applied right after
its commit is pushed, whatever the claim's interval, and reports the outcome in its `Applied`
condition and `status.appliedRevision`.

## `kube-root-ca.crt` is not mirrored

The `kube-root-ca.crt` ConfigMap the cluster writes into every namespace is never mirrored, whatever
a `WatchRule` selects: it holds that one cluster's CA, and the cluster overwrites any other value.
A copy already in Git is left like any document the cluster does not hold. Under prune mode
`Always` the next resync removes it; under `OnEvent` (the default) delete it from Git yourself. If an
applier applied that folder, it prunes the ConfigMap when the file goes, and the cluster recreates
it at once.

## Upgrading from 0.53.0: recreate the connection objects in one pass

**Breaking, with no in-place conversion.** The objects that connect a folder to a cluster, a
repository and an applier are reshaped, and the entries below say how. `ClusterProvider` is a
namespaced `KubeProvider`, a repository branch is a `GitBranch`, the push receiver is a
`GitReceiver`, `FluxTrigger` and `ArgoCDTrigger` are `FluxClaim` and `ArgoCDClaim`, and grants say
who may use each provider and branch. Every `GitTarget` and applier claim is recreated, because
the references they gain are required and immutable. A `GitTarget`'s folder in Git is untouched:
the new object takes it over on its first snapshot.

1. Record what you have, against the running 0.53.0 operator. The new CRDs no longer serve the old
   fields.

   ```bash
   kubectl get clusterproviders -o yaml > clusterproviders.yaml
   kubectl get gitproviders,gittargets,fluxtriggers,argocdtriggers -A -o yaml > before-upgrade.yaml
   ```

2. Delete every `FluxTrigger` and `ArgoCDTrigger` while 0.53.0 still runs. A `FluxTrigger` removes
   its finalizer and hands its `Kustomization` back to Flux, resumed, so Flux applies it on its own
   until step 6. An `ArgoCDTrigger` holds no finalizer and changes nothing on delete: its
   `Application` keeps automated sync off, as you set it for 0.53.0, so Argo CD syncs it only when
   someone starts a sync until step 6. Then delete their CRDs:
   `kubectl delete crd fluxtriggers.configbutler.ai argocdtriggers.configbutler.ai`.
3. Upgrade the CRDs, the operator and its permissions. Remove `clusterProvider` from your Helm
   values first: the chart's schema rejects it. `clusterProvider.createDefault` is
   `kubeProvider.create`, `clusterProvider.default.kubeConfig.secretRef` is `kubeProvider.secretRef`,
   and `accessFrom` and `allowCrossNamespace` are `kubeProvider.allowedGitTargets` and
   `kubeProvider.allowedApplierClaims` (see the grants entry). The provider the chart renders is a
   `KubeProvider` named `local` (the default of `kubeProvider.name`; use yours where you set it) in
   the release namespace, where 0.53.0's was the `ClusterProvider`
   `default`, and it admits only the release namespace's own objects until you set its grants.
4. Create the new connection objects:
   - a `KubeProvider` for each other `ClusterProvider`, in the namespace that should own the
     credential, with its kubeconfig Secret copied into that namespace;
   - for each `GitProvider`, in one write: remove `spec.receiver` and replace `spec.allowedBranches`
     with `spec.allowedGitBranches`. For a provider that had a receiver, create a `GitReceiver` in
     its namespace **with the provider's name**, so the Git host's webhook path stays the same;
   - a `GitBranch` for each repository branch your `GitTarget`s wrote, from their `gitProviderRef`,
     `branch` and `parentBranch`.
5. Delete each `GitTarget` and create it again with `spec.gitBranchRef` and `spec.kubeProviderRef`,
   and `spec.applierClaimRef` where it had `spec.applyTriggerRef`. `spec.kubeProviderRef` is
   required: a `GitTarget` whose `spec.clusterProviderRef` named `default`, which 0.53.0 filled in
   when it was omitted, now names the chart's provider,
   `{name: local, namespace: <release namespace>}` (your `kubeProvider.name` in place of `local` where
   you set one), which admits a `GitTarget` in another
   namespace only through a grant.
6. Create a `FluxClaim` or `ArgoCDClaim` for each trigger you deleted: the same `spec`, with the
   required `spec.kubeProviderRef` in place of `spec.clusterProviderRef`, named as in step 5, and
   without `spec.quietPeriod`. It takes hold of its applier again once a `GitTarget` names it.
7. Point each API server's audit webhook at its provider's new route, or set
   `spec.attribution.auditRoute` to the route it posts under today.
8. Delete the old CRD, which Helm leaves installed: `kubectl delete crd clusterproviders.configbutler.ai`.

Check the result with `kubectl get kubeproviders,gitbranches,gitreceivers,gittargets,fluxclaims,argocdclaims -A`.
`NamespaceNotAuthorized` anywhere means a grant is missing.

## `KubeProvider` replaces `ClusterProvider`; every reference names one with `spec.kubeProviderRef`

The source cluster is a namespaced `KubeProvider`. The cluster-scoped `ClusterProvider` kind is
gone, and nothing converts one: a CRD cannot change its scope. `GitTarget`, `FluxClaim` and
`ArgoCDClaim` name their provider with the required, immutable `spec.kubeProviderRef`, whose
omitted namespace means the referrer's own. There is no provider named `default` that an omitted
reference falls back to. `spec.clusterProviderRef` is gone from the schema: `kubectl apply` refuses
it as an unknown field, and a client that does not validate fields strictly has it pruned.

```yaml
kind: KubeProvider
metadata: {name: prod-eu-1, namespace: platform}
spec:
  secretRef:
    name: prod-eu-1-kubeconfig   # a Secret in this namespace; key defaults to value, then value.yaml
  allowedGitTargets:             # see "Grants say who may use a provider or a branch"
    - consumerNamespaces:
        from: Names
        names: [team-a]
      sourceNamespaces: ["{consumer.namespace}"]
---
kind: GitTarget
metadata: {name: apps, namespace: team-a}
spec:
  gitBranchRef: {name: platform-main, namespace: platform}
  kubeProviderRef: {name: prod-eu-1, namespace: platform}
  path: apps
```

**The kubeconfig Secret is read from the provider's own namespace**, where 0.53.0 read the
operator's. `spec.kubeConfig.secretRef` is `spec.secretRef`. The chart's values are `kubeProvider.create`,
`kubeProvider.name`, `kubeProvider.secretRef`, `kubeProvider.allowedGitTargets` and
`kubeProvider.allowedApplierClaims`.

**The operator's own identity is an explicit arm, and the installation must allow it.** A provider
that omitted `kubeConfig` used the operator's identity. A `KubeProvider` sets exactly one of
`spec.secretRef` and `spec.inCluster: {}`, and `spec.inCluster` is honored only for a provider listed
by exact `namespace/name` in `--in-cluster-kube-providers`. The chart lists the provider it renders,
and `controllerManager.inClusterKubeProviders` adds others. Any other provider that sets
`spec.inCluster` reports `Validated=False` and `Stalled=True` (`InClusterNotAuthorized`) and is never
used. `spec.client` is refused beside `spec.inCluster`, where it was ignored.

**`accessFrom` and `allowCrossNamespace` are replaced by grants.** Omitted, a `KubeProvider`'s
`spec.allowedGitTargets` and `spec.allowedApplierClaims` admit only its own namespace; a written list
is the whole policy, and `[]` admits nobody. See "Grants say who may use a provider or a branch".

**Audit routes default to `<namespace>.<name>`, so the audit webhook URL changes.** The chart's
provider posts under `/audit-webhook/<release namespace>.local`, `/audit-webhook/gitops-reverser.local`
for a release in `gitops-reverser`. Point each API server's audit webhook configuration at its
provider's new route, or set `spec.attribution.auditRoute` on the provider to the route it posts under
today. A route belongs to one namespace: the namespace its first segment names, when a provider there
carries it, and otherwise the namespace of the oldest provider carrying it. A provider in another
namespace that carries it reports `Stalled=True` (`AuditRouteConflict`), and nothing mirrors or
applies through it, so one tenant cannot read another namespace's attribution facts. Providers in one
namespace may share a route, which several connections to one API server need.

The reasons and conditions are renamed with the kind: `ClusterProviderNotFound` is
`KubeProviderNotFound`, and a `GitTarget`'s `ClusterProviderReady` condition is `KubeProviderReady`,
with reason `KubeProviderNotReady`. The resource-condition metrics report the kind as
`KubeProvider`, and the `source_cluster` label carries `<namespace>/<name>` instead of the provider's
name, so two providers with one name in two namespaces are two series.

## `GitBranch` holds a repository branch; a `GitTarget` names one with `spec.gitBranchRef`

A repository branch is its own object, `GitBranch`, claiming the branch through the `GitProvider`
whose credential writes it. A `GitTarget` names one with the required, immutable
`spec.gitBranchRef`, and `spec.gitProviderRef`, `spec.branch` and `spec.parentBranch` are gone from
`GitTarget`'s schema: `kubectl apply` refuses them as unknown fields.
`GitTarget.status.remote` is now `GitBranch.status.remote`, and `GitProvider.status.branches` is
gone; `kubectl get gitbranch -A` answers what it did.

```yaml
kind: GitBranch
metadata: {name: platform-main, namespace: platform}
spec:
  gitProviderRef: {name: platform}    # namespace: omitted means this one
  branch: main
  # parentBranch: develop             # was GitTarget.spec.parentBranch
  allowedGitTargets:                  # who may write through it; see the entry on grants
    - consumerNamespaces: {from: Same}
---
kind: GitTarget
metadata: {name: apps, namespace: platform}
spec:
  gitBranchRef: {name: platform-main}
  kubeProviderRef: {name: platform-cluster}   # a KubeProvider in this namespace, which its omitted
  path: apps                                  # grants admit
```

**One `GitBranch` holds a repository branch.** It holds it once a grant on its `GitProvider` admits
it and the provider's credential opens a push session on the remote; the oldest such `GitBranch`
holds it, keeps it through a later credential failure, and every other `GitBranch` for the same
repository branch (compared as URLs, so an `https://` and an SSH spelling of one repository are one)
reports `Stalled=True` (`BranchConflict`) and writes nothing. Create one `GitBranch` per repository
branch, and point every `GitTarget` on that branch at it.

**The push session is a new check, and it needs a credential that may push.** A `GitProvider` with
no `secretRef` on a public repository used to be enough to write; its `GitBranch` now reports
`Ready=False` (`PushSessionFailed`) and holds nothing. On GitHub and GitLab opening the session
takes push permission. On Gitea and Forgejo it takes only a valid credential that can read the
repository, because their AGit flow accepts pushes from readers and checks a branch write when it
arrives. On a host that offers push sessions anonymously it proves only that the repository is
reachable.

**A repository branch can be shared across namespaces.** A `GitBranch` may name a `GitProvider` in
another namespace with `spec.gitProviderRef.namespace`, and a `GitTarget` may name a `GitBranch` in
another namespace with `spec.gitBranchRef.namespace`, each as far as the grants on the named object
admit it. The tenant namespace holds no copy of the credential.

New reasons follow from it. A `GitTarget` whose `GitBranch` does not exist reports
`Validated=False` (`GitBranchNotFound`, which replaces `ProviderNotFound`); one whose `GitBranch` does
not hold its branch, or is not `Ready`, reports `GitBranchReady=False` (`GitBranchNotReady`) and
waits. That condition replaces `GitProviderReady`. `BranchNotAllowed`, `ParentBranchNotFound` and
`RecoveringParentBranch` are now reported by the `GitBranch`, and `GitTarget`s on it show them in
the `GitBranchReady` message. `TargetConflict` now means only overlapping paths on one `GitBranch`.
A `WatchRule` or `ClusterWatchRule` no longer reads the GitProvider and no longer reports
`GitProviderNotFound`; it follows its `GitTarget`'s readiness. The chart's quick start renders a
`GitBranch` (`quickstart.gitBranch.name`, `quickstart.gitBranch.branch`), and
`quickstart.gitTarget.branch` is gone.

Deleting a `GitBranch` stops its branch worker after it has pushed or refused every pending write and
settled every `CommitRequest` it held. It never deletes the branch on the remote.

The branch worker's metrics are labeled by the `GitBranch`; see the metrics entry below. Log lines
name a branch as `repository@branch`.

## Metrics: the branch worker's series name their `GitBranch`, and three apply series are renamed

**Every series a branch worker records carries `gitbranch_namespace` and `gitbranch_name`, and no
longer carries `branch`.** `provider_namespace` and `provider_name` stay. That is the
`git_commits_total`, `git_pushes_total`, `git_push_retries_total`, `git_push_duration_seconds`,
`git_fetches_total`, `git_queue_refusals_total`, `git_commit_failures_total`,
`git_writes_dropped_total` and `git_materialization_failures_total` counters; the
`git_queue_depth`, `git_retained_bytes`, `git_retained_writes`, `git_intake_paused`,
`git_oldest_retained_write_timestamp_seconds` and `git_next_retry_timestamp_seconds` gauges; and
the apply window and echo series below. Select a branch by its `GitBranch`:

```promql
# 0.53.0: gitopsreverser_git_pushes_total{provider_namespace="platform", branch="main"}
gitopsreverser_git_pushes_total{gitbranch_namespace="platform", gitbranch_name="platform-main"}
```

`git_branch_targets` maps each `GitTarget` to its `GitBranch` (`gitbranch_namespace`,
`gitbranch_name`) and no longer carries the provider or the branch.

**Three apply series are renamed** so that every apply series starts with `apply_`:

| 0.53.0 | Now |
| --- | --- |
| `appliers_held` | `apply_appliers_held` |
| `stale_snapshots_total` | `apply_stale_snapshots_total` |
| `claimed_resource_reconciled_total` | `apply_claimed_resource_reconciled_total` |

**Labels that changed elsewhere:**

- `git_resync_failures_total` gains `reason`: `error` and `timeout` are a snapshot that did not
  land; `refused` and `deferred` are counted too, and lose nothing. Alert on
  `reason=~"error|timeout"`.
- `git_fetches_total` no longer has `reason="bootstrap"`, which never emitted.
- `git_commit_failures_total` and `git_writes_dropped_total` no longer carry `kind`, and
  `git_commit_windows_total` no longer has `close_reason="atomic_before_apply"`: the atomic write
  path they described had no producer, and is gone.
- `attribution_resolution_wait_seconds` carries only `tier` and `event_kind`; the type is on
  `attribution_resolutions_total`.
- `apply_requests_total` and `apply_revision_mismatches_total` gain `gitbranch_namespace`,
  `gitbranch_name`, `provider_namespace`, `provider_name`, `claim_namespace` and `claim_name`;
  `audit_events_total` gains `audit_route`; `secret_encryptions_total` gains
  `gittarget_namespace` and `gittarget_name`; `watch_sessions_ended_total`,
  `watch_replay_duration_seconds` and `watch_event_handling_seconds` gain `source_cluster`. A query
  that sums over these reads as before.

## Grants say who may use a provider or a branch; `allowedBranches` is `allowedGitBranches`

Who may use a `GitProvider`, a `GitBranch` or a `KubeProvider` is a list of grants on that object.
**On a `GitBranch` and a `KubeProvider`, an omitted list is one grant for the object's own
namespace**, filled in by the API server; **a written list is the whole policy**, with nothing
added to it, and `[]` admits nobody. A `GitProvider`'s list has no default, because which branches
may be claimed is always written: omitted or empty, it admits no `GitBranch`.

| Grant list | Admits | Replaces |
|---|---|---|
| `GitProvider.spec.allowedGitBranches` | `GitBranch`es claiming its `branchPatterns` | `spec.allowedBranches` |
| `GitBranch.spec.allowedGitTargets` | `GitTarget`s writing through it | nothing: a `GitTarget` named a `GitProvider` in its own namespace |
| `KubeProvider.spec.allowedGitTargets` | `GitTarget`s mirroring its `sourceNamespaces` and `clusterResources` | `ClusterProvider.spec.accessFrom` and `spec.allowCrossNamespace.sources` |
| `KubeProvider.spec.allowedApplierClaims` | applier claims holding an applier in its `applierNamespaces` | `ClusterProvider.spec.accessFrom` and `spec.allowCrossNamespace.appliers` |

Every grant has a required `consumerNamespaces` block with a required `from`: `Same` (the namespace
of the object holding the grant), `Names` with `names`, `Selector` with a non-empty `selector`, or
`All`. Beside the block sits the scope the grant gives. A grant's scope names the object asking for
access, the consumer, with `{consumer.namespace}`; a branch pattern may add `{consumer.name}`
beside it. See [the consumer variables](configuration.md#the-consumer-variables).
`spec.allowedBranches`, `spec.accessFrom`, `spec.allowCrossNamespace` and their chart values are
gone, and the API server prunes them.

What 0.53.0 allowed, written as grants: a `GitTarget` wrote any `allowedBranches` branch of a
`GitProvider` in its own namespace, and the chart's `default` provider admitted every namespace
(`accessFrom.selector: {}`), each reaching only its own namespace.

```yaml
kind: GitProvider
spec:
  allowedGitBranches:            # was allowedBranches: [main]; no default: omitted admits nobody
    - consumerNamespaces: {from: Same}
      branchPatterns: [main]
---
kind: GitBranch
spec: {}                         # allowedGitTargets omitted: this namespace's GitTargets, as before
---
kind: KubeProvider
spec:
  allowedGitTargets:             # was accessFrom: {selector: {}} without allowCrossNamespace:
    - consumerNamespaces: {from: All}   # every namespace's GitTargets, each mirroring its own
      sourceNamespaces: ["{consumer.namespace}"]
  allowedApplierClaims:
    - consumerNamespaces: {from: All}
      applierNamespaces: ["{consumer.namespace}"]
```

The omitted defaults are, written out:

```yaml
kind: GitBranch
spec:
  allowedGitTargets:
    - consumerNamespaces: {from: Same}
---
kind: KubeProvider
spec:
  allowedGitTargets:             # no clusterResources
    - consumerNamespaces: {from: Same}
      sourceNamespaces: ["{consumer.namespace}"]
  allowedApplierClaims:
    - consumerNamespaces: {from: Same}
      applierNamespaces: ["{consumer.namespace}"]
```

- **Branch patterns match the whole branch name**, `*` crosses `/`, and
  `teams/{consumer.namespace}/*` gives each namespace its own prefix. A branch outside the patterns
  is `BranchNotAllowed`.
- **Who writes a branch is the `GitBranch`'s decision.** A `GitTarget` in another namespace writes
  through it only while its `spec.allowedGitTargets` admit that namespace; otherwise the target
  reports `Validated=False` (`NamespaceNotAuthorized`).
- **The chart's `local` provider admits only the release namespace** unless
  `kubeProvider.allowedGitTargets` and `kubeProvider.allowedApplierClaims` say otherwise; `[]` there
  admits nobody. `quickstart.enabled=true` adds a grant for exactly the quickstart namespace; with
  the lists unset, that grant replaces the default rather than joining it. To keep 0.53.0's open
  default, every namespace mirroring its own, install
  with the chart's `values-playground.yaml`, which sets the `KubeProvider` grants above.
- **The default trusts the object's own namespace.** Whoever may create a `GitTarget` or an applier
  claim beside a `KubeProvider` may use its credential within the default scope. Keep a provider in
  a namespace of its own, or write `[]`, where administering it and using it are separate roles.
- **A `ClusterWatchRule` needs `clusterResources`.** It mirrors only the types the grant admitting
  its `GitTarget` names (`clusterroles.rbac.authorization.k8s.io`, a bare `nodes`, or `"*"`), and
  one type outside them refuses the whole rule (`ClusterResourceNotAllowed`). No default grants any,
  the chart's included, so a `ClusterWatchRule` through `local` stops mirroring until a grant does.
- **A `WatchRule`'s own namespace is in scope through a grant**, the default one included:
  `sourceNamespaces: ["{consumer.namespace}"]`. An explicit list is the whole scope, the union
  across the admitting grants, and
  `sourceNamespace: "*"` needs `"*"` in at least one of them: it is refused, never narrowed.
- **An applier claim refused by `allowedApplierClaims` hands its applier back** (`InControl=False`,
  `Revoking`), as one no eligible `GitTarget` references does. A `GitBranch` no grant admits any more
  gives up its branch after its branch worker pushed or refused what it held, and keeps its
  finalizer.
- `SourceNamespaceAuthorized` is `True` with reason `SourceNamespaceAllowed` for every admitted
  rule; `LegacySourceNamespace` is gone.

See [configuration.md](configuration.md#sharing-connections-across-namespaces) for the full model,
including a platform and its tenants.

## `FluxTrigger` and `ArgoCDTrigger` are `FluxClaim` and `ArgoCDClaim`

The kinds are renamed, with every name that carried them. Nothing converts the old objects; step 2
and step 6 of the upgrade above delete and recreate them.

| 0.53.0 | Now |
|---|---|
| `FluxTrigger`, `ArgoCDTrigger` | `FluxClaim`, `ArgoCDClaim` |
| `GitTarget.spec.applyTriggerRef` | `GitTarget.spec.applierClaimRef` |
| `spec.clusterProviderRef` | `spec.kubeProviderRef` (see the `KubeProvider` entry) |
| `GitTarget` condition `ApplyTriggerReady`, reason `ApplyTriggerNotFound` | `ApplierClaimReady`, `ApplierClaimNotFound` |
| condition `Held`, printer column `Held` | condition `InControl`, printer column `Control` |
| reason `HeldByAnotherTrigger` | `HeldByAnotherClaim` |
| finalizer `configbutler.ai/flux-trigger` | `configbutler.ai/flux-claim`; an `ArgoCDClaim` holding its switch carries `configbutler.ai/argocd-claim` |
| `FluxTrigger.status.source.otherConsumers` | `FluxClaim.status.source.alsoAppliedBy` |
| `FluxTrigger.spec.quietPeriod`, `status.source.prefetch` | gone, with nothing in their place |

Server-side apply and `kubectl`'s strict field validation reject a `FluxClaim` manifest that sets
`spec.quietPeriod`. See [applier claim](definitions.md#applying-back).

## An applier claim applies once the branch is published, and an `ArgoCDClaim` holds automated sync off

**An apply waits for publishing, not for a quiet branch.** The branch worker publishes what is
pending on the branch, then applies; no apply goes out before every initial snapshot of the
`GitTarget`s naming the claim is published. A claim asks for an apply when somebody else pushes to
the branch, after a refusal or a reverted edit, to adopt an object created through the API in the
folder (Flux prunes only what it applied, so such an object would otherwise survive the deletion of
its file in Git), and to converge, once when the operator starts and once when a `GitTarget` first
names the claim. An API edit asks for no apply. A `GitTarget` that names a claim has its folder
created before it is applied: a resync into a folder the branch does not hold yet commits the
folder's bootstrap files (`README.md`, `.gittargetignore`, and `.sops.yaml` with encryption) even
when there is nothing to mirror. An `Application` is asked to sync for the same reasons as a
`Kustomization`, so its hooks also run after an API create in the folder.

**Naming a claim narrows what the folder mirrors.** An object another applier owns, one whose Flux
owner labels (`kustomize.toolkit.fluxcd.io/name` and `kustomize.toolkit.fluxcd.io/namespace`) or Argo
CD tracking annotation (`argocd.argoproj.io/tracking-id`) name an applier other than the claim's, is
no longer mirrored into that folder, and a resync leaves its document in Git alone. Mirrored, it
would be applied by two appliers, which fight each other. After naming a claim, read
`gitopsreverser_apply_ownership_conflicts_total` and the log line `Not mirroring an object another
applier owns`: each object they report was mirrored before, and belongs to one applier only. See
[objects another applier owns](bi-directional.md#objects-another-applier-owns).

**An `ArgoCDClaim` switches automated sync off itself**, where an `ArgoCDTrigger` only checked that
you had: a server-side apply of `spec.syncPolicy.automated.enabled: false` under the field manager
`gitops-reverser`, applied again when somebody switches it on, and handed back as it was before
(`status.previousSuspendState`) when the claim is deleted or no longer named. `InControl` is `True`
with reason `AutomatedSyncOff`. Argo CD before 3.1, which has no `enabled`, is not supported: the
claim reports `ArgoCDVersionNotSupported`, is Stalled and never Ready, and writes nothing.
`AutomatedSyncEnabled` is gone. Automated sync on is refused only where the switch is somebody
else's: `OwnedByApplicationSet` for an `Application` an `ApplicationSet` generated, and
`AutomatedSyncOwnedElsewhere` for a switch another field manager applies. The operator now needs
`patch` on `applications` as well as `get` and `update`: Helm `applierAccess.argocd: true` grants it;
grant it yourself where you applied `config/rbac/argocd-applier-role.yaml` or hold a remote
cluster's role. See [bi-directional GitOps with Argo CD](bi-directional-argocd.md).

**A `FluxClaim` records `status.previousSuspendState` too:** a `Kustomization` that was suspended
before the claim held it stays suspended on hand-back, where a `FluxTrigger` resumed it. Both kinds
record a `ClaimedResourceReconciled` Event when they put back what somebody changed of the applier
they hold: automated sync switched on, or a `flux resume`. It replaces the Flux Event
`ResumedElsewhere`.

## `GitReceiver` replaces `GitProvider.spec.receiver`

The push receiver is a namespaced kind of its own, `GitReceiver`, and nothing names it: a delivery
wakes every `GitProvider`, in any namespace, whose `spec.url` names the repository the delivery
reports. One `GitReceiver` therefore serves every repository its Git host delivers for, so a GitHub
App or an organization webhook, which has one endpoint for many repositories, needs one route.
`GitProvider.status.webhookPath` is gone; the path is the `GitReceiver`'s `status.webhookPath`.

```yaml
kind: GitReceiver
metadata: {name: platform, namespace: team-a}   # the provider's name keeps the webhook's path
spec:
  type: github                           # the old spec.receiver.type
  secretRef: {name: platform-receiver}   # the old spec.receiver.secretRef, in this namespace
```

**Give the `GitReceiver` the provider's name** and create it in the provider's namespace: the path
is the same HMAC of the namespace and name, keyed by the same token, so the Git host's webhook needs
no change. A receiver under another name publishes a new `status.webhookPath`; register that one.
`kubectl get gitreceiver` shows `Ready=True` once its token is readable and the listener is on, and
after the next push the `GitBranch`'s `status.lastPushNoticeAt` shows the delivery reached it.

`GitProvider.spec.receiver` is gone from the schema: `kubectl apply` refuses it as an unknown field,
and a client that does not validate fields strictly has it pruned. Nothing is served on its old
path.

**A delivery is routed by the repository it names.** The repository URLs in the payload
(`repository.clone_url`, `ssh_url` and `html_url` from GitHub and Gitea, `project.git_http_url` and
`git_ssh_url` from GitLab) are compared with every provider's `spec.url` as a branch claim compares
repositories. A provider that reaches the host under another name, such as an SSH alias
(`ssh.github.com:443`), is not matched, and its foreign pushes are found by the next rejected push or
the periodic refresh instead.

**Any namespace's `GitReceiver` can wake any matching provider.** Waking only makes a branch worker
read the remote with its own provider's credential, so a delivery cannot choose what is read, and a
worker holds at most one pending look however many deliveries arrive. That bounds the queue, not the
rate: a token holder who keeps delivering can keep a matching worker reading its remote
continuously. That availability cost is accepted; there is no per-worker cooldown.

**A `generic-hmac` body must name its repository.** One without `repository` is refused with `400`,
because a receiver cannot tell which provider it is for.

**A verified delivery is answered `202` with no body.** The `{"matched": N}` body is gone: any
namespace can hold a `GitReceiver`, and a count would tell its token holder whether another namespace
tracks a repository. A relay that read it reads the metric below or `lastPushNoticeAt` instead.

**`ListenerDisabled`.** A `GitReceiver` reports `Ready=False` with this reason while the operator runs
without `--receiver-bind-address` (chart value `servers.receiver.enabled=false`).

**The delivery metric is per receiver.** `gitopsreverser_receiver_deliveries_total` gains the
`receiver_namespace` and `receiver_name` labels, and its `unmatched` outcome is split into
`unknown_repository` (no `GitProvider` has the repository the delivery names) and `unknown_branch`
(one has, but no branch worker writes that branch). A query that read `outcome="unmatched"` reads
both.

## `eventTemplate` and `groupTemplate` are gone from the schema

`GitTarget.spec.commit.message.eventTemplate` and `groupTemplate` are removed from the schema.
Earlier releases kept them only to refuse them, after `liveTemplate` replaced them.

- `kubectl apply` refuses either field as unknown. A client that does not validate fields
  strictly has them pruned, without an error.
- A stored `GitTarget` that still carries one loses it and returns to `Validated=True`. It then
  commits with its `liveTemplate`, or with the built-in template.

To keep a template's wording, [move it to `liveTemplate`](#one-live-commit-message-template)
before you upgrade.

## `allowAnySourceNamespace` is gone; `allowCrossNamespace.sources` replaces it

**Breaking.** `ClusterProvider.spec.allowAnySourceNamespace` is no longer read.
`spec.allowCrossNamespace.sources` takes its place, beside `spec.allowCrossNamespace.appliers` for
apply triggers. A cross-namespace `WatchRule` (a `rules[].sourceNamespace` other than its own
namespace, `"*"` included) that relied on the old field stops mirroring and reports
`SourceNamespaceAuthorized=False` (`SourceNamespaceNotAllowed`), and the message names
`allowCrossNamespace.sources`. Set it after the upgrade, on each provider that set the old field:

```yaml
spec:
  allowCrossNamespace:
    sources: true
  # allowAnySourceNamespace: true   <- remove this line
```

For the chart-rendered `default` provider, set `clusterProvider.default.allowCrossNamespace.sources:
true`. A provider that still stores `allowAnySourceNamespace: true` is read as if the line were not
there, and any change to its `spec` is refused ("allowAnySourceNamespace was removed; set
allowCrossNamespace.sources") until the line is removed or set to `false`. `false`, which the old
default stored on every provider, is accepted.

## `onRefusal: PushEmptyCommit` is now `onRefusal: Reapply`, and needs an apply trigger

This entry is as 0.53.0 shipped it, with 0.53.0's names. Upgrading past 0.53.0, read
`FluxTrigger`, `ArgoCDTrigger` and `spec.applyTriggerRef` as the claims of
[the rename above](#fluxtrigger-and-argocdtrigger-are-fluxclaim-and-argocdclaim), and step 3's
`allowCrossNamespace.appliers` as a grant in `allowedApplierClaims`.

**Breaking.** `GitTarget.spec.onRefusal` accepts `Ignore` and `Reapply`. `PushEmptyCommit` is gone:
GitOps Reverser no longer moves the branch with an empty commit when an edit is refused. With
`Reapply` it asks the target's applier to apply the current tip once the branch holds no open
commit window and no pending writes. The applier is the Flux `Kustomization` a `FluxTrigger` holds,
or the Argo CD `Application` an `ArgoCDTrigger` holds, and the `GitTarget` names the trigger in the
new `spec.applyTriggerRef`. Only that applier applies, rather than every applier watching the
branch; a `GitRepository` that has to fetch the tip wakes only the consumers no trigger holds. An
allowed edit still in a commit window is published before the apply instead of being
reverted with the refused one. The API rejects `Reapply` without `spec.applyTriggerRef`.

A stored `GitTarget` that still says `PushEmptyCommit` reads as `Ignore`. The new CRD no longer
lists the value: an API server that ratchets CRD validation (Kubernetes 1.30 and later) still
accepts an update that leaves it in place, and an older one rejects every write to the target but a
status update until the field changes. The old CRD rejects `Reapply`, so move in this order:

1. Before upgrading, set `onRefusal: Ignore` on those targets.
2. Upgrade the CRDs, the controller and its permissions.
3. Create a `FluxTrigger` or `ArgoCDTrigger` for each applier, name it in each target's
   `spec.applyTriggerRef`, and wait for `ApplyTriggerReady=True`. A trigger whose applier is in
   another namespace than its own, such as `flux-system` or `argocd`, needs
   `allowCrossNamespace.appliers: true` on its `ClusterProvider` (Helm:
   `clusterProvider.default.allowCrossNamespace.appliers`), or it reports
   `ApplierNamespaceNotAllowed`.
4. Set `onRefusal: Reapply` where you want it.

See [who applies this folder](configuration.md#who-applies-this-folder-specapplierclaimref) and
[reverting a refused edit](configuration.md#reverting-a-refused-edit-speconrefusal).

A trigger also changes what else applies the folder. A `FluxTrigger` holds its `Kustomization`
suspended, so Flux applies it only when GitOps Reverser resumes it: when somebody else pushes to the
branch, after a refusal or a reverted edit, and to catch up with its own pushes, or with the branch
once a `GitTarget` first names the trigger, after the branch has been quiet for the trigger's
`quietPeriod`. `flux get ks` shows it `Suspended`, and while the
operator is down it waits suspended: a graceful stop suspends one it had resumed, and after a crash
the next process does. Remove `spec.suspend` from whatever applies the
`Kustomization`'s manifest (the trigger reports `SuspendOwnedElsewhere` otherwise) and any Git-host
webhook into a Flux `Receiver` for the repository, as [the Flux guide](bi-directional-flux.md)
describes. A trigger acts only while an eligible `GitTarget` names it, so create the two in any
order: until one names it, it is `Ready` (`NotReferenced`) and holds nothing. Deleting the trigger,
or the last `GitTarget` naming it, hands the `Kustomization` back to Flux. The operator needs `get`,
`list` and `patch` on `kustomizations`, `list` on `helmreleases` and `helmcharts`, `get` and `patch`
on `gitrepositories`, and `create` on `selfsubjectaccessreviews`, in the trigger's cluster: Helm
`applierAccess.flux: true` grants them for the operator's own cluster.

For an Argo CD `Application`, GitOps Reverser starts every sync, so switch its automated sync off
(`spec.syncPolicy.automated.enabled: false`, keeping `prune`) before its trigger holds it; one with
automated sync on reports `Configured=False` (`AutomatedSyncEnabled`) on the trigger and is never
synced. The operator needs `get` and `update` on `applications`: Helm `applierAccess.argocd: true`.
See [bi-directional GitOps with Argo CD](bi-directional-argocd.md).

## `git_queue_drops_total` is now `git_queue_refusals_total`

`gitopsreverser_git_queue_drops_total` is renamed `gitopsreverser_git_queue_refusals_total`, with the
same labels (`provider_namespace`, `provider_name`, `branch`, `kind`). A refused item is no longer
lost: the watch keeps its cursor and delivers a refused write again, the controller re-sends a save,
a refused resync is gathered again, and the next reconcile asks for a refresh again. Only a watch
cursor that expires before the write comes back costs something: that write's own commit, and under
`prune.mode: OnEvent` a deleted object's removal from Git. The counter counts both a full queue and
a branch that has paused intake through a Git outage.

Update every dashboard and alert that names the old series; nothing emits it any more. The suggested
alert now fires on a healthy branch only:
`rate(gitopsreverser_git_queue_refusals_total[5m]) > 0 unless on(provider_namespace, provider_name,
branch) gitopsreverser_git_intake_paused == 1`, `for: 10m`. See
[Interpreting metrics](interpreting-metrics.md).

## A `GitTarget` says when its branch cannot publish

While a branch worker cannot publish to its Git remote (the remote cannot be reached, or it refuses
the push), every `GitTarget` on that branch reports `Ready=False` with reason `Progressing`,
`Reconciling=True` and `Stalled=False`. The message says since when, what the last attempt met, and
whether intake of new changes is paused. It used to report `Ready=True` through such an outage,
and, once intake paused, `Stalled=True` with `WatchError`, because the refused streams were graded
as broken watches. A stream waiting for its branch to reopen intake now reports `BranchIntakePaused`.
The message changes only when the cause or the pause does, so a long outage does not write status
on every retry. A missing parent branch is still reported as `ParentBranchNotFound`.

`kubectl wait --for=condition=Ready` therefore waits through a Git outage, where it used to return,
and an alert on `Stalled=True` no longer fires for one. A save waiting for its push keeps
`WaitingForPush`, and its message now says why.

New metrics describe the backlog without a status write per attempt:
`gitopsreverser_git_retained_bytes`, `gitopsreverser_git_retained_writes`,
`gitopsreverser_git_intake_paused`, `gitopsreverser_git_oldest_retained_write_timestamp_seconds`,
`gitopsreverser_git_next_retry_timestamp_seconds`, and the counter
`gitopsreverser_git_materialization_failures_total`. See
[Interpreting metrics](interpreting-metrics.md).

## A `GitTarget` watches each object through one collection

**Breaking.** One `GitTarget` may no longer watch a type both in all namespaces
(`sourceNamespace: "*"`) and in a named namespace, even with the same `objectSelector`; overlapping
collections with different selectors were already refused. The older rule keeps its collections;
the newer one is refused as a whole with `ResourcesResolved=False` and reason `CollectionOverlap`,
which replaces `ObjectSelectorConflict`. The message names both rules and both scopes. Exact
duplicates are still allowed and share one stream, and different `GitTarget`s never conflict. See
[overlapping collections](configuration.md#overlapping-collections).

Before upgrading, find targets that hold a `"*"` item and a named-namespace item for the same type,
and remove the redundant one, or move the narrower one to its own `GitTarget`. Otherwise the newer
rule stops mirroring after the upgrade. Alerts or scripts that match `ObjectSelectorConflict` must
match `CollectionOverlap`.

An update whose Git-visible content did not change is now also filtered right after a replay, so
`gitopsreverser_watch_events_total{outcome="unchanged"}` rises and fewer status-only updates reach
the branch worker.

## A Git server that stops answering no longer holds a branch

Every call to a Git server has a deadline: two minutes for one advertisement, fetch or push
session, and five minutes for a whole push cycle, contention retries included. A server that accepts
a connection and then stops answering used to hold the branch worker, and every `GitTarget` on that
branch, indefinitely: no saves, withdrawals or later writes were handled, and over SSH even a
shutdown waited for the connection to die. The same bound applies to the `GitProvider` controller's
connectivity check.

A call that runs out of time fails like any other unreachable remote. The writes stay pending, a
save stays `WaitingForPush`, and the retry schedule attempts them again; the error names
`context deadline exceeded`. A push whose reply was lost after the server took it is recognized on
the next look at the remote, when the branch is still at the commits it sent, and published as is,
so a save's empty commit does not land twice. When another writer has pushed on top in the
meantime, the writes are replayed as for any other contention.

## A save survives a remote that cannot be reached

A `CommitRequest` whose window closes while the remote cannot be reached stays `WaitingForPush` and
resolves `Committed` once the remote is back, with its own message and author. It used to resolve
`Ready=False` with `FinalizeFailed`, and the window's changes waited for the next resync. The window
is kept as well when no request rides it, so `gitopsreverser_git_commit_failures_total` no longer
counts an unreachable remote. Automation that treated `FinalizeFailed` as "the remote is down, try
again" now sees the request wait instead.

A configured `spec.parentBranch` that the remote does not carry holds writes back the same way:
they are kept and published once the parent exists, with their own authors and messages, instead of
being dropped and re-derived from a snapshot of the cluster. A save on such a target waits too.

The kept work is bounded at intake. During an outage, work that would take a branch past its
retained-byte budget (`controllerManager.branchBufferMaxSize`) pauses the worker's intake: it refuses
new writes, saves and resyncs the way a full queue does until a push lands, so
`gitopsreverser_watch_events_total{outcome="route_failed"}` and
`gitopsreverser_git_queue_refusals_total` rise during such an outage. The budget counts queued work and
every kept item, empty saves included. A paused branch's watch streams wait for it to reopen instead
of reconnecting every two seconds, and deliver what was refused once it does. See
[Interpreting metrics](interpreting-metrics.md).

## A save on a target that may not be written fails

A `CommitRequest` on a suspended `GitTarget`, or on one whose render fidelity is not established,
resolves `Ready=False` with `FinalizeFailed` and the reason, whatever `whenNothingToCommit` says.
It used to resolve `Ready=True` (`NoWindow` or `AlreadyPresent`) with nothing written, or record an
empty commit under `CommitEmpty`. Automation that waits for a save's `Ready` condition now sees the
failure; unsuspend the target, or wait for `RenderMatchesLive=True`, and create the request again.
A commit made before the target was suspended is still pushed, and its request resolves with it.

## Commit windows get a `window` block on both kinds; `closeDelay` is gone

**Breaking.** Two fields change shape, and the rules around them are new.

| Was | Is |
|---|---|
| `GitTarget.spec.commit.window: "5s"` | `GitTarget.spec.commit.window.idleTimeout: "5s"`, plus `maxDuration` (default `1m`) |
| `CommitRequest.spec.closeDelay: "2s"` | `CommitRequest.spec.window.attachTimeout: "2s"` and `window.maxDuration: "2s"` |
| chart value `quickstart.gitTarget.commit.window: "5s"` | `quickstart.gitTarget.commit.window.idleTimeout: "5s"` and `.maxDuration: "1m"` |
| Ready reason `NoWindowInGrace` | `NoWindow` |
| progress reason `WaitingForCloseDelay` | `Progressing`, then the worker's phase: `WaitingForWorker` (the GitTarget has no branch worker yet), `WaitingForWindow`, `CollectingWindow`, `WaitingForPush` |

What behaves differently:

- **A target's window now closes after at most `1m`**, even under continuous activity. Before, only
  the memory limit ended a window that kept receiving writes. Set `maxDuration` up to `24h` to keep
  the old behavior; `idleTimeout` may not exceed it.
- **A request's timers replace the target's** for the window it attaches to, shorter or longer. The
  target's silence timer no longer cuts a request's collection short.
- **A request whose wait ran out never takes a later window.** Before, an overdue request could still
  attach to a window that opened on the same wake and commit it at once with its message.
- **New:** `window.attach: Next` for a save created before its writes, `window.idleTimeout` for
  rolling collection, and `whenNothingToCommit: CommitEmpty` to record the message in an empty
  commit. See [the request window](configuration.md#the-request-window-specwindow).

**The upgrade procedure.** The one hazard is a stored `GitTarget` whose `commit.window` is still a
string: once the new CRD is served, that object cannot be decoded, and a single one breaks listing
every `GitTarget`. A removed `closeDelay` cannot break listing, but it is not always refused:
`kubectl apply` refuses it by name, while a client that does not validate fields strictly (a
controller, or a script using a typed or dynamic client) has it pruned silently, and its request
then collects for the `2s` default. In order:

1. **Remove the old field while the old schema is still served**, noting each value:

   If GitOps manages the `GitTarget`, first pause the reconciler that applies it: the Flux
   `Kustomization` or `HelmRelease`, or automated sync on the Argo CD `Application`. Keep that
   pause in the managing configuration too if another controller would undo it. Suspending only
   a Flux `GitRepository` leaves the applying reconciler able to use its existing artifact.
   Alternatively, remove the field from the Git source and wait for that revision to apply.
   Keep the old string out of the cluster until step 4; restoring it before the CRD upgrade
   recreates the listing failure.

   ```bash
   kubectl get gittargets -A -o json \
     | jq -r '.items[] | select(.spec.commit.window != null)
         | "\(.metadata.namespace)\t\(.metadata.name)\t\(.spec.commit.window)"'
   kubectl -n <namespace> patch gittarget <name> --type=json \
     -p '[{"op": "remove", "path": "/spec/commit/window"}]'
   ```

   The running controller uses its `5s` default meanwhile.

2. **Clear finished requests** rather than carrying them across: `kubectl delete commitrequests -A
   --all` once in-flight saves have resolved.
3. **Upgrade** the chart: new CRDs and new controller together.
4. **Restore the timing** on the targets noted in step 1, as `commit.window.idleTimeout`. A value
   over `1m` also needs `commit.window.maxDuration` raised to at least that value (at most `24h`),
   or admission refuses it. Update anything that creates `CommitRequest`s to set `window` instead of
   `closeDelay`. Update the Git-managed manifests or chart values before resuming their
   reconciler, then confirm the restored object has the new `window` block.

A GitOps source that still carries `window: "5s"` is refused at apply once the new CRD is in place;
update it in step 4 along with the rest.

## A `CommitRequest`'s `closeDelay` restarts when it claims a window

> Superseded by the entry above, which replaces `closeDelay` altogether.

`closeDelay` used to be one deadline counted from when the worker received the request. Time spent
waiting for a matching window came out of it. It now bounds two phases: the request waits up to
`closeDelay` from receipt for a matching window, and a window it claims keeps collecting for
`closeDelay` from the claim. The field, its default and its bounds are unchanged.

A request whose window is already open when it arrives behaves as before. A request created before
the writes it is saving now gets the whole delay after its first write, instead of whatever was left.
Its commit can be finalized up to one `closeDelay` later than it was, and the worst case from receipt
to the finalize is twice the delay; the push follows as before. If you had raised `closeDelay` to make
room for a slow first write, it now only needs to cover the longer of that gap and the span of the
save's writes. See [sizing the request window](configuration.md#sizing-the-request-window).

## Finished CommitRequests are deleted after 48 hours

A `CommitRequest` that finishes after the upgrade gets a `configbutler.ai/delete-after` annotation
set the configured TTL ahead (48 hours by default), and the controller deletes it once that time
has passed. Requests that finished
before the upgrade have no annotation and are kept. To keep new ones as well, set
`controllerManager.commitRequestTTL: "0"` (flag `--commit-request-ttl=0`). See
[finished requests](configuration.md#finished-requests-are-deleted-after-48-hours).

The manager's ClusterRole includes the `patch` and `delete` verbs on `commitrequests`. A deployment
that renders its own RBAC must add them. Without `patch` no annotation is written and requests
are kept, and each such failure is logged. Without `delete`, requests stay after their time has
passed, and the controller logs a `Reconciler error` with a Forbidden cause for each one it tries to
delete.

## Placement `source="canonical"` is now `source="builtin"`

The last rung of the placement ladder, `{namespace}/{group}/{resource}/{name}.yaml`, is called the
**built-in path** throughout the docs and code. "Default path" was avoided on purpose, because
`spec.placement.default` is a path you declare. The one externally visible change is the label
value on `gitopsreverser_placements_total`: the rung reports `source="builtin"`, where it reported
`source="canonical"`. Update any dashboard or alert that selects on the old value. Where files are
written does not change.

## A removal in a Kustomize folder is one edit, whatever caused it

`rules[].objectSelector` is new and optional; a rule without it selects what it did before. Three
behaviors changed for every target writing a supported Kustomize folder:

- A snapshot under `prune.mode: Always` removes a document the way an observed deletion does. An
  object an overlay inherits from its base gets a `$patch: delete` in the overlay, and a file whose
  last document goes loses its `resources:` entry. A snapshot used to remove only the YAML
  document, which left an inherited object rendered and could leave the root unbuildable.
- The `$patch: delete` files the operator writes start with a comment naming it as their owner.
  When the object is back, the operator removes the file and its `patches:` entry. The comment is
  the only proof of ownership: a delete patch written before this release has no comment, so it
  is treated as yours. If the object it removes comes back, the write is refused until you
  remove the patch and its `patches:` entry, or add the comment.
- A file at that path that the operator did not write, or an owned patch someone edited, refuses
  the write with `GitPathAccepted=False`, reason `WriteBoundaryRefused`. It used to skip the
  removal silently. Rename or remove the file. The same refusal applies when an object is back in
  the cluster but a `$patch: delete` the operator does not own, under any name, keeps it out of the
  render: remove that patch.

A delete the API server answers with a `Status` rather than the object (an immediate deletion, or a
garbage-collector cascade) is attributed by the uid the `Status` names. Such a removal, previously
counted under `attribution_resolutions_total{tier="name"}`, is counted under
`tier="delete_sticky"`. Who is named does not change.

## Rules select whole resource collections: `rules[].operations` is gone

> [!WARNING]
> **Breaking, in place, in `v1alpha3`.** `WatchRule` and `ClusterWatchRule` no longer have
> `spec.rules[].operations`. A rule that listed a subset such as `[CREATE]` now also mirrors updates
> and removals. If Git documents must survive removals from the cluster, set the target's
> `spec.prune.mode` to `Never` **before** upgrading.

A rule selects resource collections, and every selected collection is observed through its whole
lifecycle: creates, updates, and deletions. What an observed removal does to Git is the
`GitTarget`'s [deletion policy](configuration.md#deletion-policy-specprunemode), and nothing else:

| `spec.prune.mode` | Observed removal | Absent from a complete snapshot |
|---|---|---|
| `Never` | Git document kept | Git document kept |
| `OnEvent` (default) | Git document removed | Git document kept |
| `Always` | Git document removed | Git document removed |

The filter never described the object set consistently. It was applied only to live events after
the API server delivered them, so a create-only rule still wrote every existing object during
initialization, and excluding `DELETE` never stopped `Always` from sweeping an absent document.

### Before you upgrade

Find the rules that set the field:

```bash
kubectl get watchrules,clusterwatchrules -A -o json \
  | jq -r '.items[] | select(any(.spec.rules[]; has("operations")))
      | "\(.kind)\t\(.metadata.namespace // "-")\t\(.metadata.name)"'
```

For each one that relied on dropping `DELETE`, set `spec.prune.mode: Never` on its `GitTarget`.
The policy covers the whole target; a target fed by several rules cannot keep one rule's removals
and apply another's. There is no replacement for a create-only or update-only mirror.

### After the upgrade

Remove `operations` from your manifests and Helm values. A leftover field is not deletion
protection, and whether it fails loudly depends on how it is applied:

- A request with [field validation](https://kubernetes.io/docs/reference/using-api/api-concepts/#field-validation)
  `Strict` (the `kubectl` default) is **refused** with `unknown field "spec.rules[0].operations"`.
- `Warn` and `Ignore` **accept** the request and
  [prune](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#field-pruning)
  the field, so the rule observes every event.
- The chart's `quickstart.watchRule.rules[]` refuses the key in `values.schema.json`, which fails
  `helm install`, `upgrade`, and `template`.

Each running watch starts with a complete snapshot, so current objects converge after the upgrade.
A snapshot cannot recover a deletion the old filter discarded: under `OnEvent` a document for an
object deleted while `DELETE` was filtered stays in Git, and `Always` removes it on its next sweep.

### Metrics and logs

`gitopsreverser_watch_events_total` no longer has the `operation_filtered` outcome. The remaining
outcomes and their meanings are unchanged.

Log fields that named the watched object set use the Kubernetes term:

| Old key | New key |
|---|---|
| `cell` | `collection` |
| `sourceCell` | `sourceCollection` |
| `keepCells`, `startCells`, `restartCells`, `stopCells` | `keepCollections`, `startCollections`, `restartCollections`, `stopCollections` |

Plan descriptions in those logs drop the operation suffix: a collection renders as
`configmaps in team-a@v1` rather than `configmaps in team-a=[*]@v1`.

## One name per concept: reasons, columns, status fields and one spec block are renamed

> [!WARNING]
> **Breaking, in place, in `v1alpha3`.** There is no conversion and no alias for any old spelling.
> One item changes behavior: a `ClusterProvider` that still stores `spec.qps` or `spec.burst` loses
> its throttle and talks to its source cluster at the built-in default. Run the check under
> [Before you upgrade](#before-you-upgrade) first.

Every change here is a name, and the controllers decide nothing differently; the exceptions are the
moved throttle above and the two removed flags at the end. The rules the names now follow are in
[`definitions.md`](definitions.md).

### Before you upgrade

`ClusterProvider.spec.qps` and `spec.burst` are `spec.client.qps` and `spec.client.burst`. The old
spellings are **refused at admission**, naming the new ones, so a manifest that still sets them
fails to apply rather than dropping the throttle without a word.

A provider **already stored** with them is not refused until its spec is next edited, but the
operator no longer reads them, so from the upgrade on it runs at the built-in default of 20 QPS,
burst 30. On a provider you throttled below that on purpose, that is more traffic. Find them
before upgrading:

```bash
kubectl get clusterproviders -o json \
  | jq -r '.items[] | select(.spec.qps != null or .spec.burst != null)
      | "\(.metadata.name)\tqps=\(.spec.qps)\tburst=\(.spec.burst)"'
```

```yaml
# before
spec:
  qps: 20
  burst: 40
# after
spec:
  client:
    qps: 20
    burst: 40
```

Apply the new spelling right after the upgrade, from the same manifest.

### Condition reasons

A reason no longer restates its condition type. Where a condition is `True` with nothing more to
say, its reason is `Succeeded`, the shared Flux reason `Ready=True` already carries.

| Kind | Condition | Old reason | Reason |
| --- | --- | --- | --- |
| `WatchRule`, `ClusterWatchRule` | `Ready` | `GitRepoConfigNotFound` | `GitProviderNotFound` |
| `WatchRule`, `ClusterWatchRule` | `ResourcesResolved=True` | `Resolved` | `Succeeded` |
| `WatchRule`, `ClusterWatchRule` | `ResourcesResolved=False` | `UnresolvedResources` | `CatalogNotReady` |
| `GitTarget` | `GitPathAccepted=True` | `GitPathAccepted` | `Succeeded` |
| `GitTarget` | `RenderMatchesLive=True` | `RenderMatchesLive` | `Succeeded` |
| `GitTarget` | `GitProviderReady=True` | `GitProviderReady` | `Succeeded` |
| `GitTarget` | `ClusterProviderReady=True` | `ClusterProviderReady` | `Succeeded` |
| `WatchRule`, `ClusterWatchRule` | `GitTargetReady=False`, from a stalled target with no reason of its own | `Stalled` | `Failed` |
| `CommitRequest` | `Pushed=True` | `Pushed` | `Succeeded` |
| `ClusterProvider` | `Validated=True`, remote provider | `Validated` | `Succeeded` |

`Validated=True` on the in-cluster `default` provider is still `InCluster`, and `Suspended` is
unchanged.

**A reason is also a metrics label.** `gitopsreverser_resource_condition` carries the `reason` of
`Ready`, `Reconciling` and `Stalled`, and three of the old reasons reach those on a rule:
`GitRepoConfigNotFound`, `UnresolvedResources` and `Stalled`. A dashboard or alert selecting one of
them **goes empty rather than erroring**; select `GitProviderNotFound`, `CatalogNotReady` or
`Failed`. The `True`-state reasons never reached the metric, because `Ready=True` was already
`Succeeded`, but anything matching them in `kubectl` output or in `status.conditions` has to match
on the condition type and status instead, which is what those reasons were restating.

### Status fields

| Kind | Old field | Field |
| --- | --- | --- |
| `CommitRequest` | `status.sha` | `status.commit` |
| `GitTarget` | `status.remote.revision` | `status.remote.commit` |
| `GitTarget` | `status.placement.resolvedAtRevision` | `status.placement.resolvedAtCommit` |
| `GitTarget` | `status.retention.lastChangedTime` | `status.retention.lastChangedAt` |
| `GitProvider` | `status.branches[].gitTargets` | `status.branches[].gitTargetCount` |

Each holds the same value as before. The old field disappears as soon as the new CRDs are applied,
and the new one appears on the next reconcile. Anything reading the old path reads empty.

**A `CommitRequest` that had already finished keeps an empty `status.commit`.** The controller
never reconciles a finished request again, so it still reads `Pushed=True` with no commit on it.
Nothing is lost: the commit is in Git, which is the record. If you want the value on the object,
read it before upgrading. `GitTarget.status.streams` also carries `pendingSample`, the bounded list of
types not yet streaming that the rule kinds already reported, and `status.retention.mode` is
validated against `Never`, `OnEvent` and `Always`, the values `spec.prune.mode` already allows.

### Printer columns

| Kind | Old column | Column |
| --- | --- | --- |
| `GitTarget` | `ProviderReady`, `ClusterProviderReady` | removed |
| `WatchRule`, `ClusterWatchRule` | `GitTargetReady` | removed |
| `WatchRule`, `ClusterWatchRule` | `Target` | `GitTarget` |
| `ClusterProvider` | `Facts` | `FactsReceived` |
| `GitProvider`, `ClusterProvider`, `GitTarget` | `Status` | `Message` |
| `CommitRequest` | `SHA` | `Commit` |
| `WatchRule`, `ClusterWatchRule`, `CommitRequest` | | `Message` added, wide |
| `WatchRule`, `ClusterWatchRule` | | `ResourcesResolved` added, wide |

The removed columns only projected another object's `Ready`. The conditions are still set, still
in `kubectl describe`, and still decide `Ready`, whose reason names the dependency when it is the
cause. `Message` is second to last on every kind, immediately before `Age`.

### Flag and chart values

| Old | New |
| --- | --- |
| `--allow-insecure-git-http` | `--insecure-allow-git-http` |
| `controllerManager.allowInsecureGitHTTP` | `controllerManager.insecureAllowGitHTTP` |
| `controllerManager.gitRefreshInterval` | `git.refreshInterval` |
| `--source-cluster-qps`, `--source-cluster-burst` | removed; set `ClusterProvider.spec.client` |

The chart's values schema refuses the old keys, so `helm upgrade` fails naming them rather than
ignoring them. A hand-written Deployment still passing `--allow-insecure-git-http` or either
`--source-cluster-*` flag fails to start with `flag provided but not defined`. The chart never set
the `--source-cluster-*` flags; their defaults, 20 QPS and burst 30, are now built in, and
`spec.client` on a remote `ClusterProvider` is the one way to change them.

## `GitTarget.status.remote` is sampled, and a `GitProvider` lists its branches

**Not breaking for any field, and a change of promise for one.** `status.remote.revision` is a
**sampled** value: a target publishes what it holds when it reconciles, and writes the stanza at
most once a minute, so a push followed immediately by a `kubectl get` can still show the previous
revision. It used to be written on every change, which
meant ten folders sharing a branch turned one commit into ten status writes — each an etcd write
that invalidates the cached copy every watcher of the type holds.

Nothing about what is *proved* changed. An observation still reaches every `GitTarget` on the
branch the instant a push or a fetch proves it, and the tuple stays internally consistent: one
observation from one moment, never the newest revision beside a stale clock.

Two things skip the once-a-minute write floor, and neither skips the reconcile: the **first**
observation is published by the next reconcile rather than waiting out a floor it has not earned,
and **taking back** a revision that names a repository the target no longer points at is published
the moment a reconcile sees it. A push still wakes nobody.

### What to change

**Automation that reads `status.remote.revision` to confirm its own push has landed needs a
timeout of minutes, not seconds**, or should read Git instead: that field answers "where is my branch",
not "did my write go through". A `CommitRequest`'s own status is what answers the second question.

### What you gain

`GitProvider.status.branches` lists the branches the namespace's `GitTarget`s are configured to
write, and how many reference each:

```yaml
status:
  branches:
    - name: main
      gitTargetCount: 2
```

`Ready=True` beside `branches: []` now reads as **configured and unused** rather than looking the
same as a repository nothing can reach. It follows the configuration, not the remote: a suspended
or blocked target still counts, and a branch that only exists on the remote never appears.

## Every duration in the API is a Go duration string

**Breaking for `CommitRequest.spec.closeDelaySeconds`, which no longer exists.** Every time-valued
field in these CRDs is a Go duration string with a mandatory unit, validated by the API server:

| Field | Was | Is |
| --- | --- | --- |
| `CommitRequest.spec.closeDelaySeconds` | `2` (integer seconds, 0–300) | `CommitRequest.spec.closeDelay`: `"2s"` (duration, at most `"5m"`) |
| `GitTarget.spec.commit.window` | `"5s"` (unvalidated string) | unchanged spelling, validated and typed, at most `"24h"` |

The pattern is Flux's, widened to Go's own units so that the accepted set is closed under
serialization: `^([0-9]+(\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$`. `"750ms"`, `"1.5m"`, `"1m30s"` and
`"500µs"` are all valid. `30`, `"30"`, `"0"`, `".5s"`, `"5 seconds"` and `"-1s"` are rejected **at
admission**, naming the field, instead of being stored and misread later. A CEL rule bounds each
field as well — `"5m"` for `closeDelay`, `"24h"` for `window` — which is also what refuses a value
like `"999999999h"` that matches the pattern and then overflows `time.ParseDuration`.

### What to change

**`spec.commit.window` needs an edit in three cases**, and only the first is about spelling:

1. **A spelling the schema refuses** although `time.ParseDuration` accepts it: a bare `"0"` (write
   `"0s"`), a leading-dot fraction such as `".5s"` (write `"0.5s"`), a leading sign such as `"+5s"`
   (write `"5s"`), a trailing dot such as `"1.s"` (write `"1s"`), and anything with no unit.
2. **A window longer than `"24h"`**, which the previous check allowed and the bound refuses.
3. **A window too large for `time.ParseDuration` at all**, such as `"999999999999s"`. This is the
   one that bites hardest and the one a spelling check cannot see: it matches the pattern, so it
   was stored, and it overflows int64 nanoseconds, so **no typed client can decode the object**.
   A `LIST` fails as a whole, which takes the GitTarget informer down with it — one object
   stopping every controller that watches the kind.

Every other value that was valid before is still valid. Because a regular expression cannot decide
magnitude, the command below **computes** each window rather than matching it, and prints anything
that fails the pattern or exceeds 24 hours:

```bash
kubectl get gittargets -A -o json | jq -r '
  def secs($n; $u):
    $n * (if $u=="ns" then 1e-9 elif $u=="us" or $u=="µs" or $u=="μs" then 1e-6
          elif $u=="ms" then 1e-3 elif $u=="s" then 1 elif $u=="m" then 60 else 3600 end);
  .items[] | select(.spec.commit.window != null) | . as $t | $t.spec.commit.window as $w
  | ($w | [scan("([0-9]+(?:\\.[0-9]+)?)(ns|us|µs|μs|ms|s|m|h)")]) as $parts
  | (if ($parts|length) == 0 then null
     else ($parts | map(secs(.[0]|tonumber; .[1])) | add) end) as $total
  | select(
      ($w | test("^([0-9]+(\\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$") | not)
      or $total == null or $total > 86400)
  | "\($t.metadata.namespace)/\($t.metadata.name)\t\($w)"'
```

A value that fails the new schema is **not** rewritten by the upgrade: it stays in storage until
something updates the object, and the CRD change means a typed read of it fails. Fix the ones the
command above prints before upgrading, not after.

`closeDelaySeconds` must be renamed. **A removed field is pruned on write, not refused**, so a
manifest that still sets it applies cleanly and the request finalizes after the default `"2s"`
rather than the delay it asked for. Find them before upgrading:

```bash
kubectl get commitrequests -A -o json \
  | jq -r '.items[] | select(.spec.closeDelaySeconds != null)
      | "\(.metadata.namespace)/\(.metadata.name)\t\(.spec.closeDelaySeconds)"'
```

```yaml
# before
closeDelaySeconds: 8
# after
closeDelay: "8s"
```

The bound is unchanged in value and moves from `maximum: 300` to a CEL rule, because the field is a
string to the API server: the pattern decides whether a value is a duration at all, and only CEL
can compare two that are. An explicit `"0s"` still means "finalize immediately", and an omitted
field is still defaulted server-side.

## `--base-trust-max-age` is gone; an idle target refreshes itself

**Breaking only if you set the flag by hand.** `--base-trust-max-age` is removed. No Helm value
mapped to it and the chart passes a closed list of arguments, so a chart install could not set it;
a hand-written Deployment that sets it fails to start with `flag provided but not defined`.

What replaces it is on by default and costs less. `--git-refresh-interval` (Helm:
`controllerManager.gitRefreshInterval`, default `10m`) has an idle `GitTarget` re-prove where its
branch is: one ref advertisement per interval, and a fetch only when the branch has actually moved.
A target that is publishing pays nothing at all, because its own push already proves the remote.

The mechanism is the reason for the change. Expiring trust could only make an idle target act by
forcing a full re-check, which drives a **resync** — a cluster snapshot with mark-and-sweep — so the
flag's real price was a snapshot per target per interval. The refresher renews the knowledge
instead of revoking it, and writes nothing.

### What to change

Drop the flag. If you had set it, set `--git-refresh-interval` to the cadence you wanted instead:

```yaml
# before
- --base-trust-max-age=30m
# after
- --git-refresh-interval=30m
```

Set `--git-refresh-interval=0` to keep the previous default behaviour, where nothing holds a timer
against your Git host and an idle target generates no Git traffic.

### What you gain

`GitTarget.status.remote` publishes where the branch is, when that was last proved, and whether a
push or a fetch proved it — proved again by every push, at no cost, and published on the sampled
cadence described above.
`GitProvider.status.lastVerifiedAt` does the same for the credential. Both have a `Verified` printer
column under `kubectl get -o wide`.

## `reconcileTemplate`'s `Revision` is now `ResourceVersion`

**Breaking, and only for a custom `reconcileTemplate`.** The reconcile commit-message field
`{{.Revision}}` is renamed to `{{.ResourceVersion}}`. A template still naming the old spelling is
**rejected**, not quietly pruned: the `GitTarget` reports `Validated=False` with reason
`InvalidConfig` and a message naming both spellings, and it stops gating its rules until the
template is fixed.

Nothing changes if you never set `reconcileTemplate`. The default template is renamed with the
field and its output is byte-identical — still
`chore: reconcile 4 configmaps in team-a (last resourceVersion: 1331)`.

### Why

`Revision` meant three different things in this project: a Git commit (`LayoutReport.Revision`, the
`GitTarget`'s `resolvedAtRevision`), an internal watch-plan counter, and — only in this one
user-facing place — a Kubernetes `resourceVersion`. A commit message about Git is the last place
"revision" should mean something other than a commit.

The rename lands in the same release as the new per-resource
[`Resources[i].ResourceVersion`](commit-messages.md#naming-the-state-a-commit-wrote) on
`liveTemplate`, so the vocabulary changes once: **`Revision` is a Git commit, `ResourceVersion` is a
Kubernetes version.**

### What to change

Rename the field in any `reconcileTemplate` that uses it:

```yaml
spec:
  commit:
    message:
      # before
      reconcileTemplate: "chore: reconcile {{.Count}}{{if .Revision}} at {{.Revision}}{{end}}"
      # after
      reconcileTemplate: "chore: reconcile {{.Count}}{{with .ResourceVersion}} at {{.}}{{end}}"
```

Find them before upgrading:

```bash
kubectl get gittargets -A \
  -o jsonpath='{range .items[?(@.spec.commit.message.reconcileTemplate)]}{.metadata.namespace}{"/"}{.metadata.name}{"\t"}{.spec.commit.message.reconcileTemplate}{"\n"}{end}' \
  | grep -F '.Revision'
```

The meaning is unchanged: it is the snapshot `LIST`'s `resourceVersion`, one value for the whole
reconcile, and empty for a pure sweep.

## `CommitRequest.spec.closeDelaySeconds` defaults to 2 seconds

**Breaking.** A `CommitRequest` that omits `closeDelaySeconds` now sets its finalize deadline two
seconds out instead of finalizing immediately. Two seconds is an upper bound, not a wait: a normal
flush trigger can still close the attached window earlier, carrying the request's message with it.
The old default could not work, because the write a save exists to publish reaches the branch worker
*after* the request does.

A watch event is held in the watch path until the API server's audit fact for that write arrives,
bounded below by `--audit-webhook-batch-max-wait` plus the attribution join. A request created the
moment the write is accepted was therefore evaluated, resolved, and finalized before its own write
opened a commit window. The visible symptom was a save that reported success and did nothing: the
request resolved `Ready=True` with reason `NoWindowInGrace` ("nothing was pending to save"), and the
edit committed seconds later under the target's `liveTemplate` instead of the message the user
typed.

### What to change

Nothing, if you relied on the old default and it was not working. The new default is the fix.

If you already set `closeDelaySeconds` explicitly, your value is unchanged. A value of `2` is now
redundant and can be dropped.

If you deliberately want the old immediate finalize — you know the window is already open, and you
want no collect — say so explicitly:

```yaml
spec:
  gitTargetRef:
    name: example-target
  closeDelaySeconds: 0
```

An explicit `0` is preserved, which is the point of the next change.

### The field is now a pointer in the Go API

`CommitRequestSpec.CloseDelaySeconds` is `*int32` rather than `int32`. Go code that constructs a
`CommitRequest` with the typed client needs a pointer helper such as `k8s.io/utils/ptr`, and code
that reads the field needs a nil check:

```go
// before
cr.Spec.CloseDelaySeconds = 30
// after
cr.Spec.CloseDelaySeconds = ptr.To(int32(30))
```

YAML, `kubectl`, and any unstructured client are unaffected.

The pointer is what keeps an omitted field and an explicit `0` distinguishable once the default is
stored. On a bare `int32` a typed Go client could no longer express "finalize immediately" at all,
because its zero value is not serialized and the schema default would replace it with `2`.

### Sizing the value

`2` clears the reference audit configuration (`--audit-webhook-batch-max-wait=1s`) with headroom to
spare. A loaded or distant cluster may want `4` to `5`. Do **not** size the delay against
`--author-attribution-grace`: when that grace expires with no fact, the write still ships as a
window naming no actor, which a request naming a submitter can never claim, and no amount of waiting
changes the `WindowMismatch`. See
[configuration.md](./configuration.md#sizing-the-request-window).

### Check your integration's assertion

The timing failures described above are all benign no-commit outcomes, so they resolve `Ready=True`:
`NoWindowInGrace` for a request that found no window, `WindowMismatch` for one it could not claim.
An integration that only checks the request went green therefore passes in both the working and the
broken case. Assert on the commit message instead.

This is narrower than "a failure sets `Ready=False`". A finalize that actually errors resolves
`Ready=False` with `Stalled=True` and reason `FinalizeFailed`, which is a real failure and does need
to be caught. It is the *silent* cases above that green-checking misses.

## Save messages can be framed by the GitTarget

**Not breaking.** `GitTarget.spec.commit.message.requestTemplate` is new and optional; omit it and
`CommitRequest.spec.message` is committed verbatim exactly as before.

Until now a save request's message REPLACED the commit template, so supplying one lost the resource
body `liveTemplate` would have produced. `requestTemplate` composes them:

```yaml
spec:
  commit:
    message:
      requestTemplate: |-
        {{.RequestMessage}}

        {{range .Resources -}}
        - [{{.Operation}}] {{.APIVersion}}/{{.Resource}}/{{.Namespace}}/{{.Name}}
        {{end -}}
```

`CommitRequest.spec.message` stays literal and is still never parsed as a template — it arrives as
`.RequestMessage` and is committed unaltered. A `requestTemplate` that never renders it is rejected
with `Validated=False`.

`git_commits_total` gains two `message_source` values, `commit_request_framed` and
`commit_request_fallback`. The existing `commit_request` keeps its meaning (a verbatim message with
no `requestTemplate` configured), so dashboards reading it are unaffected. Alert on the fallback
rate: it is a successful commit, so it is the only signal that a template has stopped applying.

## Watch reconnects no longer report as failures

**Not breaking, but two observable surfaces move.** Neither needs a manifest change; both may need
an alert rule updated.

### `watch_sessions_ended_total` gains `reason="closed"`

The API server ends every watch on its own randomized timeout, and the stream reconnects from its
cursor in about two seconds. That ending used to be counted as `reason="error"`, so on a healthy
cluster the `error` series was almost entirely the protocol working. It is now `closed`.

An alert on `reason="error"` gets quieter and more accurate; nothing needs to change for it to be
correct. A dashboard panel split by reason gains a series. If you want to catch a stream that is
reconnecting in a hot loop, alert on the `closed` rate — see
[interpreting-metrics.md](./interpreting-metrics.md).

The reconnect itself no longer touches stream readiness at all. A clean session end says only that
the session ended; whether anything is wrong is the next open's answer, and a failing open still
marks the stream `Blocked`/`WatchError` one backoff later. This removes a `Ready=False` flip that
used to occur roughly every forty minutes per watched type on a completely healthy cluster — which
also means `kubectl wait --for=condition=Ready` and CI gates built on it are no longer racing it.

A mid-stream `410` is now graded `Replaying`/`ExpiredResourceVersion` rather than
`Blocked`/`WatchError`, matching how the cursor-resume path has always graded the same expiry.

### Event severity is graded by `Stalled`

Kubernetes Events for a persisted `Ready` transition on `GitTarget`, `WatchRule`,
`ClusterWatchRule`, `GitProvider` and `ClusterProvider` used to be `Warning` for anything that was
not `Ready=True`. They are now `Warning` only when `Stalled=True` — a human is needed — and `Normal`
for everything progressing: streams still replaying after a restart, a rule waiting on a GitTarget
that is still coming up.

**If you route alerts on Event `type=Warning` for these kinds**, you will stop seeing startup
replays and dependency waits. That is the intent: previously essentially every `Warning` on a
healthy cluster was the system working, so a real block arrived indistinguishable from the routine
ones. Alerting that wants the old breadth should route on the `Ready` condition rather than on
Event severity, which is the more durable signal in any case. Match on `Ready != True`, not on
`Ready=False`: a progressing gate that has not been established at all publishes `Ready=Unknown`
(a GitTarget whose source cluster has not yet reported reachability does exactly this), and
`kstatus` treats both as in progress.

## `{namespaceOrCluster}` is gone; `{namespace}` renders `_cluster`

**Breaking for a placement template that names `{namespaceOrCluster}`.** There is now one
namespace-position variable instead of two.

`{namespace}` renders the resource's namespace, or the literal `_cluster` when the resource is
cluster-scoped — the value `{namespaceOrCluster}` used to render, and the one the built-in
canonical path has always used. Rename the variable:

```yaml
placement:
  default: "{namespace}/{groupPath}/{resource}/{name}.yaml"   # was {namespaceOrCluster}
```

A GitTarget still naming `{namespaceOrCluster}` goes `Validated=False` with `InvalidConfig` and a
message that names the replacement, so it fails at the gate rather than writing anything.

**What changes for a template that already said `{namespace}`:** only cluster-scoped resources, and
only newly created files. `{namespace}` used to render empty for one, and an empty segment is
dropped, so `{namespace}/{resource}/{name}.yaml` filed a ClusterRole at `clusterroles/admin.yaml`
and scattered cluster-scoped resources into the directory above the one the template named. It now
files it at `_cluster/clusterroles/admin.yaml`. Placement is match-first, so nothing already in Git
moves; only resources first written after the upgrade land in the new place.

Why collapse the two: an empty render is the one thing a path variable must never do, since it
folds resources onto a path the template did not describe. `{namespaceOrCluster}` existed only to
avoid that fold, which made the safe spelling the longer one and the short, obvious spelling the
trap. One variable that always renders a scope removes the trap instead of documenting it.

**To name that bucket something other than `_cluster`**, write `{namespace|_global}`. The
`|fallback` form that `{label:key}` already supported now works on `{namespace}` too, under the
same rules: at most 63 characters of `[A-Za-z0-9._-]`, never `.` or `..`. An empty `{namespace|}` restores the old
collapsing behavior for cluster-scoped resources, spelled out in the spec rather than happening by
accident. See [Naming the bucket yourself](./configuration.md#naming-the-bucket-yourself-fallback).

## Commit message templates can read the kind, the scope sentinel, and labels

**Not breaking**: existing templates render unchanged; these are additional fields.

Each `Resources` entry in `liveTemplate` gains `Kind`, `Labels` and a `Label` accessor, the
template itself gains `LabelValues` / `LabelValue`, and `Namespace` gains the scope sentinel
described below:

```yaml
liveTemplate: |-
  chore: sync {{.Count}} resource{{if ne .Count 1}}s{{end}}{{with .LabelValue "team"}} for {{.}}{{end}}

  {{range .Resources -}}
  - [{{.Operation}}] {{.Kind}} {{.Namespace}}/{{.Name}}
  {{end -}}
```

`Namespace` renders `_cluster` for a cluster-scoped resource, the same value the `{namespace}`
placement variable and the canonical path use, so a body line no longer has to guard an empty
namespace by hand. The default template stops doing so, which changes one line of a default commit
message: a cluster-scoped resource reads `- [CREATE] v1/nodes/_cluster/node-1` where it used to
read `- [CREATE] v1/nodes/node-1`.

Read a label with `{{.Label "team"}}`, not `{{.Labels.team}}`: these templates render with
`missingkey=error`, so indexing a label a resource does not carry fails the render, and a failed
render fails the commit. The accessor renders empty instead. A template using the dotted form is
rejected at admission with `Validated=False`, because the sample render includes a resource that
carries no labels.

`LabelValue "team"` renders a value only when **every** resource in the commit carries that label
with that value; one unlabeled resource in the window leaves the subject unnamed rather than
attributing the whole commit to the only team in it. `LabelValues "team"` is the sorted, distinct
set and skips the unlabeled, which is what a body line ranging over teams wants.

A `DELETE` event carries no object, so `Kind` and `Labels` are empty for one; every identity field
is unaffected. That makes `LabelValue` empty for any commit containing a `DELETE`.

`reconcileTemplate` gains no fields, but its **default** now names the namespace of a
namespace-scoped reconcile: `chore: reconcile 4 configmaps in team-a (last resourceVersion: 1331)`.
A reconcile runs per (type, namespace) resource collection, so that run covered exactly one namespace, and without
the name a target watching one type in several namespaces wrote identical subjects for each. A
whole-target or all-namespaces reconcile is unchanged, because an empty `Namespace` there means the
run was not namespace-scoped at all — a fact no single word states truthfully, so the subject
states none.

## Placement templates can read a label, and a stray `{…}` is now an error

**Not breaking for any valid template**, and listed here because one previously-tolerated
spelling now fails a gate that used to let it through.

`spec.placement.byType` and `spec.placement.default` accept `{label:key}`, which renders the
value of that label on the resource being placed:

```yaml
placement:
  byType:
    v1/configmaps: "{label:app.kubernetes.io/instance}/configmaps.yaml"
```

A few things to know before you use it:

- A resource that does not set the label — or sets it to the empty string, which Kubernetes
  allows — is still placed: it renders the built-in `_unlabeled` bucket, mirroring how
  `{namespace}` renders `_cluster` for a cluster-scoped resource — a fixed, documented
  value no real label could ever hold. Use `{label:team|unassigned}` to name your own bucket
  instead; `unassigned` renders whenever the label is absent.
- A fallback is at most 63 characters of `[A-Za-z0-9._-]` and may be neither `.` nor `..`, so it
  can introduce no directory and escape no path. It may start with `_` — `{label:team|_none}`
  names a bucket no real label value can reach, where `{label:team|unassigned}` shares one with
  resources genuinely labeled `team: unassigned` — and it may be empty: `{label:team|}` renders
  nothing, so the segment collapses and unlabeled resources land one directory up.
- Where a resource lands is decided once, when its file is created. Labeling it later does not
  move it out of `_unlabeled/`, and changing the label does not move it to the new bucket.
- A label is not identity, so `{label:key}` never satisfies the identity-completeness a
  sensitive (Secret) route requires. Keep `{name}` and a scope variable in those templates.

`{annotation:key}` is deliberately not supported: an annotation value has no length or character
limit of its own, so it is not a path segment the way a 63-character label value is.

What to check before upgrading: a placement template containing a brace that is not part of a
variable. Recognizing `{label:app.kubernetes.io/name}` means the template scanner now matches any
`{…}`, where it previously matched only `{word}` and left everything else in the path as literal
text. Two shapes are now refused at the GitTarget's `Validated` gate with `InvalidConfig` instead
of being written into your repository:

- a complete `{…}` that names no variable, such as a misspelled `{namspace}`. The message names the
  placeholder.
- a brace belonging to no complete variable at all, such as `{namespace}/{label:team/{name}.yaml`
  (the label placeholder never closes) or a nested `{label:{name}}`. These were the more dangerous
  half: an unclosed placeholder is not a placeholder, so it used to render verbatim, and the
  example above resolved to `app/{label:team/cache.yaml` — a clean relative `.yaml` path that every
  later check accepted, so the writer created a directory literally named `{label:team`.

Nothing moves a file already committed at such a path.

## A `CommitRequest` refused by someone else's window now says so

**Not breaking for readiness**, and listed here because it is a status value that starts appearing
where it never has. A `CommitRequest` that saw another author's (or another GitTarget's) commit
window during its grace, and never got one it could claim, now resolves as `WindowMismatch` rather
than `NoWindowInGrace`.

The trigger is what the request **observed while it was waiting**, not what happens to be open at
the end. A foreign window runs on its own timer and is usually finalized before the waiting
request's grace elapses, so a rule that looked only at expiry would report most of these refusals as
benign — intermittently. The converse also holds: a window that opens after the grace has already
run out refused nothing, and stays `NoWindowInGrace`.

`WindowMismatch` has been declared, surfaced by the controller and documented since the feature
shipped, but nothing produced it: the eager-attach refactor replaced the one-shot finalize signal —
which refused a foreign window on sight — with a request that parks and waits, and the refusal was
never re-raised at the point the wait gives up. Every such refusal has therefore reported as
`NoWindowInGrace`, which is the same value as the benign "nothing was pending to save".

The two are worth separating because only one of them is user-visible: the author's edits went into
somebody else's commit, carrying a generated message instead of the sentence they typed.

What to check:

- Anything switching on `status.conditions[?(@.type=="Ready")].reason` sees a new value.
  `Ready=True`, `Pushed=False` and `Stalled=False` are unchanged, so kstatus stays `Current` and no
  readiness gate moves.
- `gitopsreverser_commit_requests_total{outcome="no_window"}` loses the mismatch population to
  `outcome="window_mismatch"`. An alert on `no_window` that was standing in for "saves are being
  refused" should move to `window_mismatch`, which is the population it was reaching for.

## The metric surface is rebuilt around the pipeline (breaking for dashboards and alerts)

Every metric name below carries the `gitopsreverser_` prefix. Nothing else in the operator changes:
this is an observability change, and no mirror behaves differently because of it.

### Renamed

| Was | Is | Note |
|---|---|---|
| `commits_total` | `git_commits_total` | and it now counts commits that **reached the remote**. It was recorded at local commit creation while claiming to count pushed commits, so a dead remote and a healthy one drew the same graph. A query that expects the old timing sees commits appear on the push rather than on the commit; a branch that cannot push now reports zero, which is the point |
| `branch_worker_queue_depth` | `git_queue_depth` | same labels, and read at scrape time rather than published by the worker loop, so it no longer reports 0 while a stalled loop holds work |
| `objects_written_total`, `resync_sweep_deletes_total`, `prune_retained_documents_total` | `git_documents_total{outcome}` | one counter over one population. `outcome` is `written` / `deleted_live` / `deleted_sweep` / `unchanged` / `retained`. The old counters measured input EVENTS in a flush, not documents, so the numbers change as well as the names |
| `resync_background_failures_total` | `git_resync_failures_total` | same labels |
| `target_reconcile_completed_total{trigger}` | `watch_recovery_total{mode}` | `mode` is `cursor_resume` / `type_reconcile` / `replay` / `list_fallback`. The old `trigger` label documented a value (`rule_change`) the code never emitted. It carries `group` and `resource` but no `version`: a recovery covers a resource collection, which has no served version |
| `watched_types` | `watch_types{state}` | `state` is `streaming` / `replaying` / `blocked`; `sum by (gittarget_name)` is the old value, and `state="blocked"` is the difference between resolved and running |
| `watch_plan_oldest_dirty_age_seconds` | `watch_plan_oldest_dirty_since_timestamp_seconds` | a Unix timestamp, so read it as `time() - <gauge>`. The age froze during exactly the stall it was there to report, because the loop that publishes it was the loop that was stuck |
| `secret_encryption_{attempts,success,failures,cache_hits,marker_skips}_total` | `secret_encryptions_total{outcome}` | `outcome` is `encrypted` / `failed` / `cached`. The old `cache_hits / attempts` "cache effectiveness" ratio divided over disjoint populations and could exceed 1; use `sum by (outcome) (rate(...))` |

### Removed

| Removed | Use instead |
|---|---|
| `git_operations_total` | `git_documents_total` — it was an exact duplicate of `objects_written_total`, incremented with the same value four lines away |
| `audit_eventlists_total{outcome}` | `audit_eventlist_duration_seconds_count{outcome}` — a histogram ships its own observation count, so this counter published the same numbers under a second name |
| `audit_eventlist_events_total{outcome}` | `audit_events_total` — it counts the same event items once each, with `group`/`version`/`resource`/`verb` on them |
| `api_catalog_generation` | `api_catalog_refresh_total{outcome="changed"}` |
| `watch_plan_triggers_coalesced_total` | `watch_plan_triggers_total{coalesced="true"}` — a label, so the coalescing ratio is one metric's business |

### New labels on metrics that kept their names

- `api_catalog_resources`, `api_catalog_group_versions`, `api_catalog_refresh_total` and
  `api_catalog_refresh_duration_seconds` gain **`source_cluster`**, and are now recorded for every
  source cluster rather than only the local one. A `GitTarget` mirroring a remote cluster through
  `spec.kubeConfig` used to produce no catalog signal at all, so a degraded `APIService` there was
  invisible. **Existing queries now sum across clusters**: add `{source_cluster="default"}` to keep
  the old scope.
- `audit_eventlist_duration_seconds` gains three `outcome` values — `bad_method`, `bad_path`,
  `bare_endpoint_disabled` — for requests refused before decoding. An apiserver posting to the wrong path
  used to look exactly like an apiserver posting nothing.
- `watch_plan_triggers_total` gains `coalesced`.
- `watch_types` gains **`source_cluster`**, so type counts and session counts read on the same axis.
  Existing queries now sum across clusters; add `{source_cluster="default"}` to keep the old scope.

### New

`watch_events_total{gittarget_*,group,version,resource,outcome}` is the ingest census, and the stage
that had no instrument at all. Alongside it: `watch_event_handling_seconds`,
`watch_sessions_ended_total{reason}`, `watch_replay_duration_seconds`,
`git_pushes_total{outcome}`, `git_push_retries_total{reason}` and `git_push_duration_seconds`.

`watch_streams_open{source_cluster,gittarget_*}` answers the question a cluster admin asks before
installing this operator: how many watch connections will it hold against my API server?
`watch_types` cannot, because a GitTarget watching one type across three namespaces resolves **one
type** and opens **three watches**.

Two of them count work that used to disappear with only a log line:

- `git_queue_drops_total{kind}` — a full worker queue threw the item away.
- `git_commit_failures_total{kind,reason}` — a commit failed and its whole window was dropped. This
  happens after routing and before pushing, so no other counter could see it; the mirror falls
  behind for every object in that window until a resync re-derives them. `reason="refused"` is a Git
  path a human has to fix and will not clear on its own.

`resource_condition{kind,resource_namespace,resource_name,type,status,reason}` is the configuration
state, and the question the rest of the surface leaves unanswered: not *is the pipeline flowing* but
*was my configuration accepted*. It publishes the kstatus trio — `Ready`, `Reconciling`, `Stalled` —
of every `GitTarget`, `WatchRule`, `ClusterWatchRule`, `GitProvider` and `ClusterProvider`, as one
series per possible status of which exactly one is `1`, so alerts compare `== 1`:

```promql
gitopsreverser_resource_condition{type="Ready", status="False"} == 1
```

Conditions used to be readable only with a kubeconfig, so a target held at `Ready=False` could page
nobody. `Unknown` is published rather than omitted, because "not reconciled yet" is a state; a
deleted object stops publishing rather than reporting its last value forever. `CommitRequest` is not
on it — one is created per save, so a series per object would churn continuously; read
`git_commits_total{message_source="commit_request"}` and the object's own conditions instead.

### `GitTarget.status` loses one field and renames another

**`lastPushTime` is removed.** It was declared and never written — the only assignment in the tree
set it to `nil` — so anything reading it was reading an absence. This is a schema break with no
behavioral change, because there was no behaviour.

To be clear about what this is *not*: a `lastPushTime` is a perfectly ordinary field for a
Git-writing controller, and Flux's `ImageUpdateAutomation` exposes both `lastPushTime` and
`lastPushCommit`. It is removed here because it never worked, not because the idea is wrong. See
[`design/metrics-observability-plan.md`](design/metrics-observability-plan.md) for why re-adding it
is a separate design question rather than a fix.

**`status.retention.observedTime` becomes `status.retention.lastChangedTime`**, and the rename is
the point: the field advances only when the retained count or the effective prune mode changes, not
when retention is evaluated. It always behaved that way after the status-write fix; the old name
invited clients to read it as a freshness signal, which it is not and never was. An old timestamp is
equally consistent with stable retention and with nothing having measured it since — use
`gitopsreverser_git_resync_failures_total` and `gitopsreverser_watch_recovery_total` for that
question.

The full reasoning is in
[`design/metrics-observability-plan.md`](design/metrics-observability-plan.md), and the operator's
guide to every live metric is [`interpreting-metrics.md`](interpreting-metrics.md).

## One live commit message template

This is a breaking minor-release change. `GitTarget.spec.commit.message.liveTemplate` replaces
`eventTemplate` and `groupTemplate` for every live window. The legacy fields remain in the schema
for one migration release so clients, including `fieldValidation: Ignore` clients, receive migration
errors instead of silently losing configuration. Stored legacy values report `Validated=False`;
status updates remain available. They have no runtime fallback.

Before upgrading, inventory stored targets and the manifests your generators emit:

```bash
kubectl get gittargets -A -o json | jq '.items[] | select(.spec.commit.message.eventTemplate != null or .spec.commit.message.groupTemplate != null) | {namespace: .metadata.namespace, name: .metadata.name, message: .spec.commit.message}'
```

Copy a group-only template to `liveTemplate`. Move event resource fields into `range .Resources`
and replace outer `Username` with `Author`. Combine distinct singleton and grouped wording with a
`Count` conditional. Remove both legacy fields in the same apply or patch that sets `liveTemplate`.
Update generator output too. Keep `reconcileTemplate`, window duration, and literal request messages.
Verify the installed CRD serves `liveTemplate` before applying replacement manifests; an older schema
can prune it. Confirm targets return to `Validated=True` after migration.

The default live subject is `chore: sync N resource(s)` with singular agreement and one retained
resource per body line, including singleton commits. Reconcile defaults use `chore: reconcile`.
Counts describe retained input before comparison with Git. See the
[commit message reference](commit-messages.md).

CommitRequest messages reject whitespace-only text and preserve all accepted Unicode and surrounding
spaces. The 1024-character bound is no longer a byte truncation. A request deadline starts at the
worker's first receipt, including time waiting for a window. Stop automation on `Stalled=True` as well
as `Ready=True`; require `Pushed=True` and `status.sha` for proof of a pushed commit.

## Safe upgrade order for the GitTarget API changes

Fields are **removed outright** in this release, across five kinds. There is no shim, no
conversion webhook and no refusal to catch you: a removed field is pruned from the schema, so the
entries below are the whole migration and they are yours to apply by hand.

| Kind | Removed |
|---|---|
| `GitTarget` | `spec.allowedSourceNamespaces` |
| `GitProvider` | `spec.push.commitWindow`, `spec.commit.message` |
| `ClusterProvider` | `spec.allowedNamespaces` (renamed), `spec.allowSourceNamespaceOverride` (renamed) |
| `ClusterWatchRule` | `spec.rules[].scope` |
| every reference field | the `group` and `kind` sub-fields |
| `GitTarget`, `WatchRule`, `ClusterWatchRule`, `CommitRequest` | `providerRef` / `targetRef` are **renamed** to `gitProviderRef` / `gitTargetRef` |

The rename is the one every object needs, and the only one no client can get silently wrong; it has
[its own entry](#every-reference-names-the-kind-it-points-at). The two rows above it need no value
migration at all — nothing you set is lost, because every value
those fields could hold was the only one they accepted. Delete the lines and move on. Everything
above them is a real value that has somewhere new to be.

**Take the inventory FIRST, before you upgrade anything.** This is not a stylistic preference. Once
the new CRDs are applied, the old values are no longer returned by the API server at all — not
after a write, but immediately, because a field outside the structural schema is not served. Your
own manifests in Git are then the only record of what you had. If you upgrade before taking the
inventory, recover the values from your repository or from an etcd backup.

```bash
# 1. INVENTORY — run this against the CURRENT cluster, before applying the new CRDs.
kubectl get gittargets -A -o json |
  jq -r '.items[] | select(.spec.allowedSourceNamespaces)
    | "gittarget \(.metadata.namespace)/\(.metadata.name): \(.spec.allowedSourceNamespaces)"'

kubectl get clusterproviders -o json |
  jq -r '.items[] | select(.spec.allowedNamespaces or .spec.allowSourceNamespaceOverride == true)
    | "clusterprovider \(.metadata.name): accessFrom<-\(.spec.allowedNamespaces)
       allowAny<-\(.spec.allowSourceNamespaceOverride)"'

kubectl get gitproviders -A -o json |
  jq -r '.items[] | select(.spec.push or .spec.commit.message)
    | "gitprovider \(.metadata.namespace)/\(.metadata.name): window<-\(.spec.push.commitWindow)
       message<-\(.spec.commit.message)"'

# The reference fields and the ClusterWatchRule scope, which carry no information to migrate but
# will be pruned out from under a manifest that still sets them. Every *Ref on every kind, not
# just the two obvious ones:
kubectl get gittargets,watchrules,clusterwatchrules,commitrequests,gitproviders -A -o json |
  jq -r '.items[]
    | . as $o
    | [ (.spec.providerRef, .spec.clusterProviderRef, .spec.targetRef,
         .spec.secretRef, .spec.encryption.secretRef, .spec.commit.signing.secretRef)
        | select(. != null) | select(has("kind") or has("group")) ]
    | select(length > 0)
    | "\($o.kind) \($o.metadata.namespace // "-")/\($o.metadata.name): drop group/kind under \(length) reference(s)"'

kubectl get clusterwatchrules -o json |
  jq -r '.items[] | select(any(.spec.rules[]?; has("scope")))
    | "clusterwatchrule \(.metadata.name): drop spec.rules[].scope"'

# The rename affects EVERY GitTarget and every rule, so it needs no select: see its own entry for
# the conversion.

# The rules whose MEANING changes even though their YAML does not:
kubectl get watchrules -A -o json |
  jq -r '.items[] | select(.spec.rules[]?.sourceNamespace == "*")
    | "watchrule \(.metadata.namespace)/\(.metadata.name) -> target \(.spec.targetRef.name)"'
```

Keep that output. It is the input to every step below.

**2. Decide what each `sourceNamespace: "*"` rule should become.** This is the only step that needs
judgement rather than transcription, and the only one where getting it wrong is not obvious
afterwards. `"*"` keeps its spelling and changes its meaning — see
[its own section below](#sourcenamespace--keeps-its-spelling-and-changes-its-meaning). A rule whose
target had an `allowedSourceNamespaces` list will start mirroring **every namespace its credential
can read** unless you either enumerate those namespaces in `rules[].sourceNamespace` or tighten the
credential's RBAC to match the list you had.

**3. Upgrade the controller and CRDs.** What happens next depends on which field a given object was
carrying, and the two outcomes are opposites:

- A target whose **`ClusterProvider`** policy was pruned **stops writing**. An absent `accessFrom` is
  deny-by-default, so the provider admits no namespace and every `GitTarget` through it goes
  `Validated=False`. Same for a pruned `allowSourceNamespaceOverride: true`, which stalls the
  cross-namespace `WatchRule`s it used to permit. Loud, and it clears in step 4.
- A target carrying a pruned **`GitTarget`** or **`GitProvider`** field **keeps writing**, under the
  new defaults — and for a `"*"` rule, under the new meaning. Nothing stalls and nothing warns.

The second is the one to hurry for, because it is the one that is not telling you anything. Go
straight to step 4.

**4. Re-apply every migrated object in one sync.** There is no ordering requirement between them,
so do not stage it: a single apply makes the stall in step 3 one reconcile long.

Ordering is unnecessary because nothing here reads its migrated value from another object. Each
`GitTarget` now carries its own `spec.commit`, read from the target at write time rather than from
the `GitProvider` — that is the whole point of the move — so a provider applied first buys a target
nothing. What a `ClusterProvider` *does* control is whether its targets are admitted at all, which
is why applying it alongside them is what lifts the stall.

Your manifests should already carry the new spellings from steps 1 and 2.

**5. Confirm the new fields took effect**, which for half the cases matters more than a green
condition. A pruned `ClusterProvider` policy shows up in the status, so `Ready` catches it. A pruned
`GitTarget` or `GitProvider` field does not: the object is `Ready=True` either way, and only reading
the value back distinguishes migrated from silently defaulted.

```bash
kubectl get clusterproviders -o custom-columns=\
NAME:.metadata.name,ACCESS_FROM:.spec.accessFrom,ALLOW_ANY:.spec.allowAnySourceNamespace

# Read back the whole spec.commit, not just the window: a pruned message template is otherwise
# invisible, since a target with no templates commits perfectly happily under the built-in ones.
kubectl get gittargets -A -o custom-columns=\
NS:.metadata.namespace,NAME:.metadata.name,COMMIT:.spec.commit
```

`<none>` in `ACCESS_FROM` or `COMMIT` on an object you meant to migrate means the value was pruned:
the manifest still carries an old spelling. Check `COMMIT` renders **both** halves you migrated —
a `map[window:...]` with no `message:` key means the templates did not come across.

**Whether you get a warning depends on the client, and the one that matters is the quiet one.**
`kubectl apply` asks for strict field validation by default (since 1.25), so a manifest still
carrying a removed spelling is REJECTED and names the field:

```text
error: ... strict decoding error: unknown field "spec.allowedSourceNamespaces"
```

A client that does not ask for strict validation — `kubectl apply --validate=ignore`, and any
controller applying with `fieldValidation: Ignore`, which includes some GitOps tooling — is
**accepted with the value silently pruned**, and the mirror carries on under the new defaults with
nothing reporting it. So if you apply by hand you will be told; if Flux or Argo CD applies your
manifests for you, check what your tool does before assuming a green sync means a migrated object.

Either way the inventory is step 1 rather than a footnote, because a pruned value is not recoverable
from the API. The two removal strategies are priced in
[`facts/crd-upgrade-strategies.md`](facts/crd-upgrade-strategies.md).

**A pruned value still has no in-band signal, and that is an open gap rather than a settled
position.** `ClusterWatchRule.spec.rules[].scope` was retained for a release as a loud rejection
before being deleted, precisely because deleting a field outright is the silent option. That
treatment was not extended to the value-carrying deletions in this release
(`allowedSourceNamespaces`, `push.commitWindow`, `commit.message`), so for those the inventory and
your own tests are the whole safety net. Extending retain-and-reject to value-carrying deletions, or
publishing a condition or event on an object applied with a field the CRD no longer serves, is
deferred, not declined.

### If a controller writes your CRs

Every step above assumes you apply manifests by hand. If your `GitProvider`/`GitTarget`/`WatchRule`
objects are generated by a controller or an installer of your own, three of them change shape:

- **The inventory is a code search, not a cluster query.** `kubectl ... | jq` tells you what is
  deployed today, which you already know: whatever your generator emits. Grep the generator for the
  old spellings instead, and treat its templates as the artifact to migrate.
- **The apply happens on the controller's schedule, not yours.** There is no single-sync moment you
  control, so the fix is a code change plus a redeploy, and the objects converge whenever your
  reconciler next writes them. Plan for a window where old and new spellings are both in flight.
- **The verification step is a test, not a `kubectl get`.** A controller that applies with
  `fieldValidation: Ignore` is the quiet client described above: it is accepted and pruned, and the
  object stays `Ready=True`. Assert the **absence** of the old spelling in your own test suite,
  because nothing in the object's status distinguishes migrated from silently defaulted.

That last point is the one worth spending a test on. It is the difference between finding out at
upgrade time and finding out when a value you thought you had set turns out never to have applied.

## Every reference names the kind it points at

Four fields are renamed. This is the same change as the one below, seen from the other side: once a
reference carries only a `name`, the FIELD NAME is the only thing left saying what it points at, so
a field called `providerRef` sitting next to `clusterProviderRef` stops being readable.

| Kind | Was | Is |
|---|---|---|
| `GitTarget` | `spec.providerRef` | `spec.gitProviderRef` |
| `WatchRule` | `spec.targetRef` | `spec.gitTargetRef` |
| `ClusterWatchRule` | `spec.targetRef` | `spec.gitTargetRef` |
| `CommitRequest` | `spec.targetRef` | `spec.gitTargetRef` |

Unchanged, because each already names its referent or its role: `GitTarget.spec.clusterProviderRef`,
`GitProvider.spec.secretRef` and `spec.commit.signing.secretRef`, `GitTarget.spec.encryption.secretRef`,
`GitProvider.spec.knownHostsRef`, and the `configMapRef` / `secretRef` inside
`ClusterProvider.spec.kubeConfig`.

### This one cannot be applied silently wrong

Every other removal in this release can be pruned quietly by a non-strict client. These four cannot,
because the new name is **required**: an object naming only the old one is rejected by every client,
strict or not.

| Client | Applying the old spelling after the upgrade |
|---|---|
| `kubectl apply` (strict, the default) | rejected: `unknown field "spec.providerRef"` |
| `--validate=ignore`, a controller applying with field validation off | rejected: `spec.gitProviderRef: Required value` |

So there is no silent-damage case to hunt for. What there IS, and what makes this the entry to read
before you upgrade, is a **stall**: a stored object stops serving the old value the moment the new
CRDs land, so every `GitTarget` and every rule is missing its reference until you re-apply. Writes
stop; nothing is lost. This is the same stall [step 4](#safe-upgrade-order-for-the-gittarget-api-changes)
already asks you to close in one sync — it now applies to every object rather than only to the ones
using the fields that moved.

### Inventory

Every object of these four kinds is affected, so the inventory is a conversion rather than a search:

```bash
# Everything that needs the edit, which is everything:
kubectl get gittargets,watchrules,clusterwatchrules -A -o json |
  jq -r '.items[] | "\(.kind) \(.metadata.namespace // "-")/\(.metadata.name)"'
```

### `CommitRequest` is the one that needs a drain

An earlier revision of this entry said `CommitRequest` needed no migration because they are one-shot
objects. That is wrong in the one case that matters, and it is the only part of this release with a
window you have to plan around.

A `CommitRequest` that is still pending when the new CRDs land serves an EMPTY `gitTargetRef`, like
every other object. Unlike every other object, it **cannot be repaired**: `CommitRequest.spec` is
wholly immutable, so no apply can put the name back. The request names no `GitTarget`, so it can
never finalize.

The operator no longer retries such a request forever. It fails it terminally with
`Stalled=True, reason=GitTargetRefPruned` and a message saying to delete it, because an empty name
is otherwise unreachable: admission refuses one on every path, so the only thing that can produce it
is this upgrade.

**Before you upgrade, drain.** Stop creating `CommitRequest`s and wait until every existing one is
terminal — `Ready=True` or `Stalled=True`:

```bash
kubectl get commitrequests -A -o json |
  jq -r '.items[]
    | select([.status.conditions[]? | select(.type == "Ready" or .type == "Stalled")
              | select(.status == "True")] | length == 0)
    | "still pending: \(.metadata.namespace)/\(.metadata.name)"'
```

An empty result means the drain is complete. If you upgrade without draining, nothing is lost from
Git — an unfinalized request only means its writes were not flushed early, and the next commit
window picks them up — but the request objects themselves are stuck, and the fix is to delete them:

```bash
kubectl get commitrequests -A -o json |
  jq -r '.items[]
    | select(any(.status.conditions[]?; .type == "Stalled" and .reason == "GitTargetRefPruned"))
    | "-n \(.metadata.namespace) \(.metadata.name)"' |
  xargs -r -L1 kubectl delete commitrequest
```

### Conversion

A mechanical rename in your manifests, then one apply:

```bash
# In your GitOps repository, not against the cluster.
grep -rl 'providerRef:\|targetRef:' . |
  xargs sed -i 's/\bproviderRef:/gitProviderRef:/g; s/\btargetRef:/gitTargetRef:/g'
```

Check the result before committing: `clusterProviderRef` must NOT become `clusterGitProviderRef`
(the `\b` above is what prevents that, but a review costs nothing).

### `GitTarget` migrates in place, and that took a guard

`spec.gitProviderRef` is immutable, and the apply that migrates a stored `GitTarget` is also the
apply that sets that immutable field for the first time. Written as a plain equality, the
immutability rule would reject exactly that apply — `oldSelf` has no such field — and the only way
out would be deleting and recreating every target.

The rule is therefore guarded: `!has(oldSelf.gitProviderRef) || self.gitProviderRef == oldSelf.gitProviderRef`.
It opens a one-way door for objects stored before the rename and cannot loosen anything afterwards,
because a required field is never absent on an object created from this release on. Both halves are
measured in `TestRenamedRequiredField_StoredObjectCanAdoptIt`, so **you do not need to delete and
recreate anything**: re-apply your manifests and the targets adopt the new name.

## Every reference is `{name}` — `group` and `kind` are gone

Six reference shapes become two, and both are Flux's own
([`fluxcd/pkg/apis/meta`](https://pkg.go.dev/github.com/fluxcd/pkg/apis/meta)):
`meta.LocalObjectReference` for a reference into the same namespace, and
`meta.NamespacedObjectReference` where the namespace has to be spelled out.

```yaml
# Before                          # After
spec:                             spec:
  providerRef:                      providerRef:
    group: configbutler.ai            name: platform
    kind: GitProvider
    name: platform
```

The same edit applies to every reference on every kind:

| Kind | Reference fields |
|---|---|
| `GitTarget` | `spec.gitProviderRef`, `spec.clusterProviderRef`, `spec.encryption.secretRef` |
| `GitProvider` | `spec.secretRef`, `spec.commit.signing.secretRef` |
| `WatchRule` | `spec.gitTargetRef` |
| `ClusterWatchRule` | `spec.gitTargetRef` |
| `CommitRequest` | `spec.gitTargetRef` |

(Spelled with the new names, because [the rename](#every-reference-names-the-kind-it-points-at)
lands in the same release: you make both edits in one pass.)

**Nothing is lost.** Each of those `group` and `kind` fields was an enum with exactly one member and
a default equal to it, so no manifest could ever say anything but `configbutler.ai` and the one kind
the field accepts. What the sub-fields cost was four near-identical Go types and a schema that
implied a choice nobody had.

**They are removed, not refused.** `kubectl apply` will therefore reject a manifest that still sets
them, naming the field (`unknown field "spec.gitProviderRef.kind"`), while a client applying with
field validation off accepts it and prunes. Nothing breaks either way, since the pruned value was
the only legal one — but a strict apply will stop until you delete the lines.

`GitProvider.spec.knownHostsRef` keeps its `kind`, and that is not an oversight: it chooses between
a ConfigMap and a Secret, which is a real choice rather than an enum of one.

## `ClusterWatchRule.spec.rules[].scope` is removed

The field has accepted only `Cluster` since 0.39.0, where it was kept in the schema so that
re-applying a manifest still saying `Namespaced` would fail loudly rather than be silently pruned.
That shim has done its release, and four more besides. It is now gone, along with the
`ClusterScopeOnly` compile refusal that backed it.

```yaml
spec:
  rules:
    - resources: [customresourcedefinitions]
      apiGroups: [apiextensions.k8s.io]
      # scope: Cluster        <- delete this line
```

A `ClusterWatchRule` watches cluster-scoped types and a `WatchRule` watches namespaced ones; which
you write **is** how scope is chosen, and has been since 0.39.0. If you still have a manifest
setting `scope: Namespaced`, it has not been mirroring anything since then, and the migration is the
same one that entry describes: a `WatchRule` in the tenant namespace with
`spec.rules[].sourceNamespace`.

From this release the value is no longer part of the schema, so `kubectl apply` reports it as an
unknown field and a non-strict client prunes it silently. Either way it stops being a rejection with
a message that names the replacement, which is what the shim bought and what the
[inventory](#safe-upgrade-order-for-the-gittarget-api-changes) now stands in for.

## The placement metric reports which declaration answered (breaking for dashboards)

`gitops_reverser_placements_total`'s `source` label had one value, `declared`, covering both an
exact `placement.byType` entry and the catch-all `placement.default`. It now has two:

| Was | Is |
|---|---|
| `source="declared"` | `source="by_type"` — an exact `placement.byType` entry named this type |
| `source="declared"` | `source="default"` — no `byType` entry named it, so `placement.default` answered |

`kustomize_root` and `canonical` are unchanged.

The split exists because the two were the one thing this metric is asked to tell apart. A `default`
template quietly answering for a type you meant to name explicitly produces a working mirror at a
path you did not intend, and reported as `declared` it looked exactly like the `byType` line you
added doing its job.

**Any query selecting `source="declared"` returns no data after the upgrade** rather than failing,
which is the failure mode worth knowing about. Replace it with `source=~"by_type|default"` to keep
the old meaning, or split the panel to get the new one.

## Commit batching and message templates are GitTarget fields

`GitProvider.spec.push.commitWindow` and `GitProvider.spec.commit.message` are now
`GitTarget.spec.commit.window` and `GitTarget.spec.commit.message`. The message shape is unchanged:
`liveTemplate` and `reconcileTemplate`. See [template migration](#one-live-commit-message-template).

`GitProvider` is the connection — a URL, a credential, the branches it will accept. How a folder's
writes are batched and how those commits are phrased describe the folder, and two `GitTarget`s
sharing one `GitProvider` had no way to disagree about either. They can now: an RBAC folder that
wants a commit per change and an app folder that wants a burst coalesced no longer have to be two
connections.

`commit.committer` and `commit.signing` stay on `GitProvider`. Both describe the identity that talks
to the remote — the signing key is a Secret in the provider's namespace, and the committer is the bot
the platform sees.

**Both old fields are removed, not retained.** A `GitProvider` that still sets either is accepted
and the value is pruned, so the folder carries on committing at the default `5s` cadence under the
default message templates — with nothing anywhere reporting it. That is why the
[inventory](#safe-upgrade-order-for-the-gittarget-api-changes) comes first.

Move them per target:

```yaml
# GitProvider: delete spec.push, and spec.commit.message if you set one.
apiVersion: configbutler.ai/v1alpha3
kind: GitProvider
spec:
  commit:
    committer:
      name: GitOps Reverser
---
# GitTarget: the values land here, once per folder that needs them.
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
spec:
  commit:
    window: "5s"
    message:
      liveTemplate: "chore: sync {{.Count}} resource{{if ne .Count 1}}s{{end}}"
```

A `GitTarget` that sets no `spec.commit` batches over a 5s rolling silence window and uses the
built-in templates, which is what an omitted `spec.push` gave you before. So a `GitProvider` that
never set either field needs one edit only if it set `spec.commit.message`; otherwise nothing to do.

The chart moves the value with the field: `quickstart.gitProvider.push.commitWindow` is
`quickstart.gitTarget.commit.window`.

## Source-namespace scope is the ClusterProvider's, and `sourceNamespace: "*"` is cluster-wide

Four changes to how a target's source namespaces are bounded, and they ship together because the
last one is defined in terms of the first.

| Was | Is |
|---|---|
| `GitTarget.spec.allowedSourceNamespaces` | **removed** |
| `ClusterProvider.spec.allowSourceNamespaceOverride` | `ClusterProvider.spec.allowAnySourceNamespace` |
| `ClusterProvider.spec.allowedNamespaces` | `ClusterProvider.spec.accessFrom` |
| `sourceNamespace: "*"` = every namespace the `GitTarget` admits | every namespace the source credential can read, as one cluster-wide watch |

All three are **removed from the schema**, so an object still setting one is accepted with the
value pruned. Nothing warns you, which is the whole reason the
[inventory](#safe-upgrade-order-for-the-gittarget-api-changes) is step 1.

The consequences differ, and only one of them is quiet:

| Old field, left in place | What happens |
|---|---|
| `GitTarget.spec.allowedSourceNamespaces` | pruned. A `"*"` rule under that target **widens** to every namespace the credential can read |
| `ClusterProvider.spec.allowedNamespaces` | pruned, so `accessFrom` is absent. That is deny-by-default: **no `GitTarget` is admitted** and every one of them stalls |
| `ClusterProvider.spec.allowSourceNamespaceOverride: true` | pruned, so the delegation is **revoked** and every cross-namespace `WatchRule` through it stalls |

The two `ClusterProvider` rows fail closed and are loud — stalled objects with conditions you can
read — so they are an outage rather than a hazard. The `GitTarget` row is the one to be careful
about: it fails **open**, widening what a `"*"` rule mirrors into your repository, with no condition
to notice. Treat it as the reason to do step 1 properly.

### The two renames

Mechanical. Same type, same default, same semantics; rename the key.

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: ClusterProvider
metadata:
  name: prod-eu-1
spec:
  accessFrom:                    # was allowedNamespaces
    names: [team-a]
  allowAnySourceNamespace: true  # was allowSourceNamespaceOverride
```

`accessFrom` keeps doing exactly what it did: it is the deny-by-default policy for which
**control-cluster** namespaces may reference this provider from a `GitTarget`, matched against
control-cluster `Namespace` labels. It is the one namespace policy that survived, because the
boundary it draws is available nowhere else — source-cluster RBAC bounds what a credential may
*read*, and cannot express which control-plane tenant may *wield* it.

`allowAnySourceNamespace` keeps `Source` in its name on purpose: this object carries two namespace
planes, and an `allowAnyNamespace` sitting directly beneath `accessFrom` would read as a modifier on
it.

### Removing `allowedSourceNamespaces`

Delete the field. What it bounded is bounded by the source credential's own Kubernetes RBAC: a
namespace the credential cannot read fails with a clean 403 instead of being refused by a policy
field that restated the credential in the one place that could not revoke it.

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
spec:
  # allowedSourceNamespaces: {...}   <- delete this
```

After the edit, a `WatchRule` item naming a namespace other than its own needs two things instead of
three: the `GitTarget`'s namespace admitted by its `ClusterProvider`'s `accessFrom`, and that
provider setting `allowAnySourceNamespace: true`.

**`allowAnySourceNamespace: false` is not exactly your previous posture**, and it is worth saying
plainly rather than papering over. A declared `allowedSourceNamespaces` could deny a rule's **own**
namespace: it was exhaustive once declared, with no self-namespace exception. The new default
matches the *no-policy* path — every rule keeps its own namespace, and nothing else — which is what
a default install ran. If you declared a policy that deliberately excluded a co-resident rule's own
namespace, that exclusion is gone and that rule now watches its own namespace again.

**Source-side label selectors are lost, and there is no replacement.** Admitting every namespace
carrying a label, and following namespaces as they appear, has no RBAC equivalent short of a
`RoleBinding` per namespace. This is the real capability cost of the change and it is accepted
rather than overlooked: an N-way restriction costs N objects wherever it is expressed. If you ran
`allowedSourceNamespaces: {selector: {...}}`, enumerate the namespaces in `rules[].sourceNamespace`,
or use `"*"` and bind the credential to exactly the namespaces you mean.

The operator now needs **no `Namespace` access at all** in a source cluster. If you granted a remote
`ClusterProvider`'s identity `namespaces` `get`/`list`/`watch` only for a selector policy, you can
take it back.

### `sourceNamespace: "*"` keeps its spelling and changes its meaning

This one has no shim, because there is nothing to rename: the value is still `"*"` and it still
parses. Read this paragraph even if you change no YAML.

`"*"` used to mean *every namespace this `GitTarget` admits* — resolved live through
`allowedSourceNamespaces` into a concrete set, then planned as one watch stream and one list per
namespace. That field is gone, so the definition had to move. `"*"` is now **one cluster-wide list
and one cluster-wide watch**, bounded by the source credential's RBAC and by nothing else, and
**refused outright while `allowAnySourceNamespace` is false**.

For a target that declared no `allowedSourceNamespaces`, `"*"` already resolved to whatever the
credential could see, so the widening is narrower in practice than it reads. For a target that
declared one, it is real: **a `"*"` item now mirrors namespaces that policy excluded.** Before you
upgrade, find them:

```bash
kubectl get watchrules -A -o json |
  jq -r '.items[]
    | select(.spec.rules[]?.sourceNamespace == "*")
    | "\(.metadata.namespace)/\(.metadata.name) -> \(.spec.targetRef.name)"'
```

For each one, either name the namespaces explicitly in `rules[].sourceNamespace`, or keep `"*"` and
make the credential's RBAC the fence you meant the policy to be.

**If you granted the reverser broad RBAC *because* the destination policy was doing the fencing,
re-read your ClusterRole: it is now the fence.** The tenancy boundary did not disappear in this
release, it relocated. It used to be declared by the destination, visible on the `GitTarget`, and
reviewable in a pull request alongside the rule it constrained. It is now a property of the
credential, expressed in RBAC and reviewed wherever you review RBAC. A narrow, hand-written
ClusterRole that was defence-in-depth before this release is load-bearing after it, and the
packaged `*/*` role fences nothing at all. This is worth writing down next to the role itself, so
that nobody widens it later on the assumption that something downstream is still checking.

Two things get better. A `"*"` rule over a type in a hundred-namespace cluster was a hundred watch
connections and a hundred list calls at warm-up, each with its own cursor and its own share of the
apiserver watch cache; it is one of each now, and the saving grows with the cluster. And its failure
mode is a clean 403 rather than a silently empty set.

A later release refuses a `"*"` item and a named-namespace item for the same type on one target;
see [A `GitTarget` watches each object through one collection](#a-gittarget-watches-each-object-through-one-collection).

## A GitTarget must cover exactly one kustomize render root

A `GitTarget` whose `spec.path` covers more than one kustomize render root — an app root above a
`base/` and several `overlays/`, rather than one leaf overlay — no longer places new documents. It
reports `LayoutResolved=False` with reason `Ambiguous`, naming the roots it covers, and refuses the
write with `GitPathAccepted=False`, reason `AmbiguousLayout`.

Before this, such a target wrote the new document to the built-in canonical path inside the folder
it covered, where it belonged to no render root and no deployer would ever apply it.

**Who is affected.** Only a target pointed at a folder with several kustomizations under it. A
folder with one kustomization, or none at all, is untouched. **Existing documents are untouched
either way**: a resource that already has a document in Git is edited where it lives, whatever the
folder covers, so nothing stops being mirrored and nothing moves.

**Find them before you upgrade.** For each `GitTarget`, count the `kustomization.yaml` files under
its `spec.path` in the branch it writes to:

```bash
kubectl get gittargets -A \
  -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name,PATH:.spec.path
# then, in a checkout of each target's branch:
find <spec.path> -name kustomization.yaml
```

Two or more, and that target is affected — unless all but one of them are referenced by another
(a `base/` that every overlay lists is not itself a root).

**What to do about it.** Point the target at one leaf, and declare the other environments as their
own `GitTarget` objects:

```yaml
spec:
  path: apps/checkout/overlays/prod    # not apps/checkout
```

One target is one environment is one write partition, which is what makes authorization, audit and
review line up with the environment boundary. The reasoning is in
[`layout-corpus/shapes/README.md`](../test/fixtures/layout-corpus/shapes/README.md#why-only-a-leaf-can-be-a-kustomize-target).

`status.placement.mode` and `status.placement.renderRoot` report what the scan resolved, and both
are published before a target has written anything — so a target you have just declared already
says whether it found one root, none, or several.

## New resources land where you declare, not where the folder's other documents live

Sibling inference is gone. A resource with no document in Git yet is placed by the first of three
things that applies, and nothing else:

1. the GitTarget's `spec.placement.byType` entry for its type, or `spec.placement.default`;
2. the folder's one supported `kustomization.yaml`, when the whole folder has exactly one — the file
   lands beside it and joins its `resources:` list;
3. the built-in canonical path, `{namespace}/{groupPath}/{resource}/{name}{sensitiveSuffix}`:
   `{namespace}` renders the literal `_cluster` for a cluster-scoped resource, a core resource
   omits the group segment, there is no version segment, and a sensitive resource gets `.sops.yaml`
   instead of `.yaml`.

Before this, a folder with no declared placement was read for its layout: a new ConfigMap was appended
to the bundle the other ConfigMaps shared, or written beside them one-per-file. That is what changes.

**Who is affected.** A target whose repository this operator created is **unaffected** — such a folder
already used canonical paths, which inference also produced. A target pointed at a **hand-authored**
folder with a layout of its own is affected: a resource of a type that folder already holds, in a
namespace or with a name it has never held, now gets the canonical path instead of joining the
existing file or directory. Nothing already in Git moves — an existing document is still edited in
place at its current location, forever.

**What to do about it.** Declare the layout the folder means:

```yaml
spec:
  placement:
    byType:
      v1/configmaps: "all.yaml"                      # keep bundling ConfigMaps into one file
      v1/secrets: "team-a/secrets/{name}.sops.yaml"  # one encrypted file per Secret
```

A declared template does everything inference did and says so on the page. A **kustomize** folder needs
no declaration: step 2 already places new files where that folder builds them.

**One shape worth expecting.** In a folder that kustomize builds, a bundle file is no longer extended
by default. A new resource gets a file of its own beside the `kustomization.yaml` and an entry added to
its `resources:` list, so the build file changes where it previously did not (the bundle was already
listed, so extending it needed no entry). Both outcomes mirror the resource and both render; the new
one keeps a resource the operator placed out of a file a human curated, and it is undone by declaring
the bundle in `byType`.

**How to tell whether it affects you**, before or after upgrading — every placement is counted, by
GitTarget and by type:

```promql
sum by (gittarget_namespace, gittarget_name, group, version, resource) (
  increase(gitopsreverser_placements_total{source="canonical"}[24h]))
```

Each series is a type that took the built-in path. For a canonical-layout folder that is simply the
layout. For a folder with a convention of its own it is the `byType` line to add. The declared
sources (`by_type` and `default`, one value `declared` in the release this entry describes) and
`source="kustomize_root"` need no attention. Two companions ship with it:
`gitopsreverser_placement_refusals_total{reason}` (resources the writer declined to place — each one
is absent from the mirror) and `gitopsreverser_placement_kustomization_entries_total{outcome}`, whose
`failed` value is a new file committed outside every render. See
[interpreting-metrics.md](interpreting-metrics.md).

**Why the feature was removed rather than made switchable.** It let an edit to the *repository* change
where the operator writes, with no Kubernetes object changing and nothing in status recording the move
— delete enough of one namespace's documents from a shared bundle and the next new one takes a
different path. Its namespace-safety guard had also failed once by cascading: one wrong append made a
per-namespace file look namespace-agnostic, which legitimized it for every later resource, which
collapsed a whole type into one file. There is deliberately **no** `spec.placement.mode` flag to turn
inference back on: an off-switch for a removed feature is a permanent API field bought to solve a
temporary problem. The full argument is in
[`open-asks-priority.md`](design/open-asks-priority.md).

**One related fix.** A new document in a directory whose kustomization sets `namespace:` omits
`metadata.namespace` only when the transformer names the resource's **own** namespace. When it names a
different one the namespace is now written explicitly — omitting it would have handed the namespace to
kustomize and rendered a different object than the one being mirrored. This also now applies to a path
you declared, which previously wrote a `namespace:` line the rest of that folder omits.

## 0.41.1: the Go floor rises for module consumers (patch release; breaking for module consumers)

`v0.41.1` raises the `go` directive in `go.mod` from `1.26.5` to `1.27.0`, in a release whose
changelog entry reads only *"let's release some security updates"*. The floor rises again after it.
The directive in [`go.mod`](../go.mod) is always the source of truth for the current floor.

**If you run the image, this does not affect you.** The toolchain is baked into the build.

**If you import this repo as a Go module** — `pkg/manifestanalyzer` is the usual reason — it affects
you before any other step on this page, because it stops the build rather than the migration:

```console
$ go get github.com/ConfigButler/gitops-reverser@v0.43.0
go: github.com/ConfigButler/gitops-reverser@v0.43.0 requires go >= 1.27.0
    (running go 1.26.5; GOTOOLCHAIN=local)
```

The official `golang` images set `GOTOOLCHAIN=local`, so the container's Go is the only Go there is
and this is a hard stop, not a download prompt. It also cascades into linting: `golangci-lint`
refuses a target newer than the Go it was built with, and reports it as a config-load error rather
than as a finding, which reads like a broken config file rather than a version floor:

```console
Error: can't load config: the Go language version (go1.26) used to
build golangci-lint is lower than the targeted Go version (1.27.0)
```

### Migration

Move the pinned Go toolchain **and** the pinned `golangci-lint` in your build image together, before
starting any other migration on this page. Upgrading one without the other trades the first error
for the second.

### Going forward

A `go` directive move is treated as consumer-breaking for module users. It gets an entry here and a
line in the release notes even when it ships in a patch release, so it is never again something you
discover from a failing build.

## 0.41.0: attribution facts travel on a selectable transport, and Redis is no longer implied

Attribution stopped meaning Redis. The audit receiver appends its facts to a per-type **stream**,
the watch side follows the streams for the types it watches into a bounded in-process index, and
which stream implementation carries them is a choice:

| `attribution.transport` (`--author-attribution-transport`) | Store | When |
|---|---|---|
| `redis` — the default, and the previous behaviour | Redis streams, per type | any install; the only one that survives a restart |
| `memory` | an in-process ring | a single-replica install with no Valkey; every fact is lost on restart, by design |

**A default upgrade needs no action.** `redis` is the default, `queue.redis.addr` keeps its meaning,
and the same events resolve to the same authors.

Two things to know if you look closely:

- **Facts in flight across the upgrade lose their author.** The v1 fact keyspace is gone, and the
  streams are a new keyspace rather than a migration of it, so a fact written by the old version is
  not read by the new one. A watch event whose fact was written moments before the restart resolves
  `absent` and its commit is authored `unknown (attribution unresolved)`. The window is one fact TTL
  at most, and mirroring is unaffected — attribution changes the author, never the state.
- **`attribution.transport=memory` requires `queue.redis.addr` to be empty-able, and a single
  replica.** The chart refuses `redis` without an address at render time, and the binary refuses
  `memory` with `--replica-count` above 1 at startup, because the audit receiver and the resolver
  must be one process for in-process facts to be visible at all. Redis is still required for the
  admission webhook's command-author capture, which has no in-process counterpart.

New tuning knobs, all with behaviour-preserving defaults: `attribution.maxFactsPerType` (4096),
`attribution.maxFacts` (65536), `attribution.collectionWindow` (30s), `attribution.collectionUIDCap`
(10000). They bound the in-process index and the collection join; see
[configuration.md](configuration.md).

## 0.41.0: the attribution metrics are relabeled and partly renamed (breaking for queries)

The `result` label is **gone** from `gitopsreverser_attribution_resolutions_total` and
`gitopsreverser_attribution_resolution_wait_seconds`. It crammed two orthogonal questions into one
value — which evidence answered, and who it named — and hid a third, so it is replaced by two labels
on the counter and a different second label on the histogram. Four metric families are renamed in the
same change, while the surface is moving.

Nothing else in the pipeline changes: the same events resolve to the same authors, and the same
commits are written. Only the names a query selects on change.

| Old | New |
| --- | --- |
| `attribution_resolutions_total{result}` | `attribution_resolutions_total{tier, actor_kind}` |
| `attribution_resolution_wait_seconds{result}` | `attribution_resolution_wait_seconds{tier, event_kind}` |
| `attribution_fact_events_total{op}` | `attribution_facts_total{op}` |
| `attribution_fact_index_size` | `attribution_fact_index_entries` |
| `attribution_collection_degraded_total{reason}` | `attribution_collection_without_uidset_total{reason}` |

`attribution_fact_index_evictions_total{reason}` and `attribution_fact_stream_gaps_total{stream}`
are unchanged.

The values move too. `tier` carries what `result` said about evidence, and `weak` splits in two,
because it covered two different kinds of it:

| Old `result` | New |
| --- | --- |
| `exact_user` | `tier="exact"`, `actor_kind="user"` |
| `exact_serviceaccount` | `tier="exact"`, `actor_kind="serviceaccount"` |
| `weak` (a UID-latest match) | `tier="latest"` |
| `weak` (the RV-only escape hatch) | `tier="resource_version"` |
| `collection_uid` | `tier="deletecollection_body_uid"` |
| `collection_scope` | `tier="deletecollection_scope"` |
| `name`, `absent` | `tier=` the same value |

The two collection values are renamed for the **verb that produced the fact** and how it matched, the
convention the three removal-only tiers now share: `delete_sticky`, `deletecollection_body_uid`,
`deletecollection_scope`. `body` is in the second because the uid set comes from the response body,
which is the part the API server may not send; when it does not, the same fact resolves at
`deletecollection_scope` instead. `latest` and `name` keep their names, because either can hold a
delete fact or a write and so cannot claim a verb.

`delete_sticky` is a value `result` never had at all, and it comes with a behaviour change. A
finalized deletion — a human deletes, a controller clears the finalizer — is attributed to the human
and resolves at `tier="delete_sticky"`. Before this release it named the controller and was counted
on the exact path (`result="exact_user"` or `result="exact_serviceaccount"`), because the finalizer
patch's fact carries the resourceVersion the *deletion* stamped and overwrote the deleter's under
the same key. A dashboard therefore sees the exact path shift toward `delete_sticky` for types that
carry finalizers, and `commits_total{author_kind}` shift from `serviceaccount` toward `user`. A query
that enumerates tiers explicitly needs the three new values; `tier!="absent"` covers them already.

`actor_kind` is `user`, `serviceaccount`, or `none`, the vocabulary
`gitopsreverser_commits_total{author_kind}` already uses, and it is available on **every** tier
rather than on the exact one alone. `event_kind` on the wait histogram is `write` or `removal`: a
removal holds a fallback and keeps waiting for evidence about the deletion where a write does not,
so `{event_kind="removal"}` is the distribution `--author-attribution-grace` is tuned from.

**Rewrite match coverage as `tier!="absent"`.** A query kept as `result=~"exact_.*"` — or ported to
`tier=~"exact.*"` — reads the collection and name tiers as misses, and those tiers named an actor.

Four signals are new in the same release, so a query is worth writing against them at the same time:

- `attribution_fact_stream_decode_errors_total{transport}` — an entry the follower refuses is
  skipped and its facts lost, and this is the one loss path with no other symptom. It covers both a
  payload that is not JSON and one that breaks the fact contract by naming nobody (`author` is
  required and non-empty).
- `attribution_fact_follower_errors_total{transport}` and
  `attribution_fact_follower_last_success_timestamp_seconds`. Alert on **both** arms of the
  timestamp: it is not published until the follower's first successful read, so
  `time() - <gauge>` returns no series for a follower wedged since startup rather than a large
  number. The expression that covers that case is in the field guide.
- `attribution_transport_info{transport}` — an info gauge, always 1, naming the transport in force.
  It is a legend rather than a threshold: a burst of unresolved commits after a restart is expected
  under `memory` and a bug under `redis`.

`gitopsreverser_audit_events_total` also gains a `no_attribution_fact` outcome in the `dropped`
category, for an accepted event that produces no fact — a population previously counted `queued`.
The `category="error"` invariant is unaffected.

Every one of these is documented in
[interpreting-metrics.md](interpreting-metrics.md#audit-attribution-optional).

## `summary.fleetRoot` is gone from the analyzer report (breaking JSON change)

`manifest-analyzer --mode scan-repo` no longer emits `status.summary.fleetRoot`, the text
report no longer prints `fleet-root=true`, and `pkg/manifestanalyzer`'s `RepoSummary` no
longer has a `FleetRoot` field. A reader that indexed the key gets nothing back; there is no
replacement key to switch to, and none is needed — the field never changed which folders the
scan offers.

It was a guess, and not one a better heuristic could rescue. It required top-level
`clusters/` + `apps/` + `infra/` directories, so it read `false` on the layout Flux's own
documentation and reference repository use (`infrastructure/`) and `true` on any repository
that happens to use those three names. The deeper problem is that fleet-rootness is not a
property of a repository at all: a directory is a cluster entry point because some cluster is
*pointed at* it — a `FluxInstance.spec.sync.path`, a `flux bootstrap` somebody ran once — and
a read-only scan of the tree cannot see that. The same repository is zero cluster entry
points, one, or twelve, depending on who syncs it.

Nothing branched on it, here or downstream, and the repository root is not offered as a
candidate with or without it. When the question needs answering — *is this folder somebody's
bootstrap directory rather than their app?* — the answer will come from the documents a
candidate folder holds (a `FluxInstance`, a `flux-system` bootstrap `Kustomization`), which is
decidable rather than guessed. See
[orchestrator-knowledge-boundary.md](design/support-boundary/orchestrator-knowledge-boundary.md).

## The analyzer report is a KRM document (breaking JSON change)

The two published scan modes (`manifest-analyzer --mode scan-folder|scan-repo --format json`)
and the `pkg/manifestanalyzer` report types emit a KRM envelope. (`--mode analyze` is unaffected:
it renders the engine's own structural report, which is not part of the published contract.)
`schemaVersion` is gone; `apiVersion` and `kind` replace it, the scan request lives in `spec`, and
everything the scan found lives in `status`:

```json
{
  "apiVersion": "manifestanalyzer.configbutler.ai/v1alpha1",
  "kind": "RepoReport",
  "spec": { "root": "/repo", "mode": "scan-repo" },
  "status": {
    "generator": { "name": "manifest-analyzer", "version": "v0.39.1" },
    "candidates": [],
    "summary": {}
  }
}
```

A bespoke `schemaVersion` left three questions open: what a bump asserts, whether a reader should
refuse a version it does not know, and what bumps it at all. The Kubernetes API conventions already
answer all three, in a document every consumer of a GitOps tool has read, so the report cites that
contract instead of writing its own: `v1alpha1` may change incompatibly in any release, a reader
that does not know the version it is handed should refuse it rather than best-effort parse, and
adding a field is still not a bump. The report is never served, never registered, and not
applyable, which is why it carries no `metadata`.

Three things come with the envelope:

- **`status.generator`** names the build that produced the report (`{name, version}`), so a
  document that outlives the process that made it still says which release decided its contents.
  It is never empty: ldflags when the release build sets them, otherwise the module version the Go
  toolchain records for `go install ...@vX.Y.Z`, otherwise the literal `"dev"`.
- **`manifest-analyzer --version`** prints that release and the report `apiVersion` together, so
  one exec answers both questions.
- **Every refusal says whether it can be solved.** `solvable` is a boolean, and `actor`
  (`repository-author` or `platform-operator`) names who can solve it. See below.

### Refusals say whether they can be solved, and three more codes are published

`Issue` and `RefusalReason` carry `solvable` (always present) and `actor` (set only when
`solvable`). They are decided by the check that raised the refusal, because only that check knows:
`unsupported-kustomize` is solvable for a build file the author broke and not for a generator, and
no per-code table can express that. `solvable` describes the release you are running and makes no
promise about the future, so read it on every scan rather than caching a mapping from it.

`pkg/manifestanalyzer` also publishes `IssueRenderRefused`, `IssueRenderDoesNotMatchLive` and
`IssueUnplaceableEdit`. The engine could already raise all three, but only a live write does, so
they reached a consumer through GitTarget status with no exported constant to match on.
`RefusalReason.Code` is typed `IssueKind` rather than `string`, which makes "a candidate's refusal
is the acceptance gate's own issue" compile-checked rather than merely stated.

### Migration

- Read `apiVersion` where you read `schemaVersion`, and refuse a version you do not know.
- Move field accesses under `spec`/`status`: `report.Accepted` becomes `report.Status.Accepted`,
  `report.Root` becomes `report.Spec.Root`, `report.Candidates` becomes `report.Status.Candidates`,
  and so on. Golden fixtures generated from the old shape need regenerating.
- If you inferred from the code whether a refusal can be solved (for example, treating
  `refused-structural` as hopeless and everything else as "not supported yet"), delete that mapping
  and read `solvable`. A report from a build that predates the field carries no `solvable` key at
  all; treat that as "nobody said", not as `false`.
- Record the `status.generator.version` you consumed a report with, if you pin our release
  elsewhere. That is the whole point of the field.

## 0.39.2: status vocabulary and two removed status fields (status-only change)

Nothing in `spec` changed and no manifest you wrote needs editing. Three things a **reader of
status** may notice:

**1. The generic condition reason is now `Succeeded`, not `OK` or `Ready`.** A reason that restates
the condition type (`Ready=True, reason=Ready`) answers nothing. The generic reasons are now aliases
of [`github.com/fluxcd/pkg/apis/meta`](https://pkg.go.dev/github.com/fluxcd/pkg/apis/meta)
(`Succeeded`, `Failed`, `Progressing`, `DependencyNotReady`), so one alerting rule works across every
kind here and across every Flux kind in the same cluster. Domain reasons (`UnsupportedContent`,
`WriteBoundaryRefused`, `NoAdmittedSourceNamespaces`, …) are unchanged.

If you match on a reason string, update:

| Was | Now |
|---|---|
| `Ready=True`, reason `OK` (GitTarget, `Validated` too) | reason `Succeeded` |
| `Ready=True`, reason `Ready` (GitProvider, ClusterProvider, WatchRule, ClusterWatchRule) | reason `Succeeded` |

Matching on `status` rather than `reason` (the usual case, and what
`kubectl wait --for=condition=Ready` does) needs no change.

**2. `GitTarget.status.lastReconcileTime` and `status.streams.observedTime` were removed.** Both were
stamped with the current time on every pass, which made every reconcile a status write, and every
status write a fresh watch event that re-queued the object. A condition's `lastTransitionTime` plus
the `controller_runtime_reconcile_total` metric answer the same question without making every object
mutable on read. `status.lastPushTime` (a real event) and `status.retention.observedTime` (the
data plane's own observation time, which you need to tell a stale zero from a live one) both stay.

**3. A GitTarget with no WatchRules now reports `Ready=True`.** It used to sit at
`Ready=False`/`Reconciling=True`/`NoResolvedTypes` forever, a state the documented setup flow passes
through, since you create the GitTarget before its rules. Nothing was pending and nothing ever would
be, so `kubectl wait --for=condition=Ready` never returned and the object re-reconciled every 10
seconds for its whole life. "Nothing to mirror" is a converged state. `status.streams.summary` still
reads `0/0` and `StreamsRunning` still carries reason `NoResolvedTypes`, so the zero stays visible.

If you have automation that treats "GitTarget Ready" as "GitTarget is mirroring something", assert
`status.streams.total > 0` as well.

**Also in this change, with no action needed:** GitTarget's `kubectl get` output drops to four
columns (`Ready`, `Reason`, `Streams`, `Age`); `Provider`, `Branch` and `Path` moved to
`-o wide`. And every controller now emits a Kubernetes Event on each persisted `Ready` transition,
visible in `kubectl describe` and routable by anything that consumes Events. The operator's
ServiceAccount gained `create`/`patch` on `events` for it, which `helm upgrade` applies.

## 0.39.0: a resync no longer deletes Git documents by default (behavior change)

**`GitTarget` gained `spec.prune.mode`, and its effective default changes what a resync does.**
Previously every resync mark-and-swept: a managed document whose resource was absent from the
desired snapshot was deleted. That is now opt-in.

| Mode | Explicit source DELETE | Resync mark-and-sweep |
|---|---|---|
| `Never` | kept | kept |
| `OnEvent` — the effective default | mirrored | kept |
| `Always` — the previous behavior | mirrored | swept |

**Deleting a resource in the cluster still deletes its file.** Only the *inferred* deletion changes:
the operator no longer concludes "Git has a document, the snapshot does not list it, therefore delete
it". That inference is only as good as the snapshot's scope — a watch rule narrower than you
intended, or version skew against a controller that does not understand a newer scope field, both
produce a complete-looking snapshot that is smaller than reality. (A snapshot the operator could not
*finish* is already handled: a failed list or watch enqueues no resync, so an outage stops a sweep
rather than shrinking one.)

### What you have to do

**Nothing, to be safe.** An existing `GitTarget` has no `spec.prune` and resolves to `OnEvent`
without being edited — Kubernetes does not retro-fill defaults into stored objects, so the operator
applies the default itself.

**To keep the old behavior**, declare it on each target that needs full convergence:

```yaml
spec:
  prune:
    mode: Always
```

The field is mutable, so you can switch a target to `Always` after confirming its watch scope
without recreating it. The switch re-lists that target's watched scopes, so the documents a resync
had been keeping are swept on the edit rather than at some later replay.

### How to tell whether it affects you

```console
$ kubectl get gittarget acme -o jsonpath='{.status.retention}'
{"mode":"OnEvent","retainedDocuments":3,"observedTime":"2026-07-21T13:20:00Z"}
```

A non-zero `retainedDocuments` means the mirror holds documents a converged one would not — the
configured outcome, not a fault, so no condition goes `False` for it. `0` means a resync ran and
found nothing to retain; an absent `retention` block means none has reported yet. The same event
logs a throttled line naming the target and increments
`gitopsreverser_prune_retained_documents_total`, labeled by GitTarget and mode. See
[configuration.md](configuration.md#seeing-what-was-kept).

This ships in the **same release** as the rule-kind scope change below, and is what makes that
migration non-destructive: a converted `WatchRule` that resolves to a narrower set of namespaces than
you intended leaves the affected documents in Git instead of deleting them.

## 0.39.0: scope is now carried by the rule kind (breaking)

**Scope moved from a per-rule field onto the rule KIND.** `WatchRule` is the namespaced surface and
gained `spec.rules[].sourceNamespace`; `ClusterWatchRule` is cluster-scoped only and lost its scope
choice. There is deliberately **no migration tool**: the conversion is cross-kind, so a conversion
webhook cannot perform it.

```yaml
# WatchRule — each rule item names the source namespace it watches.
spec:
  rules:
    - resources: [configmaps]              # omitted → this WatchRule's own namespace
    - resources: [secrets]
      sourceNamespace: repo-config         # one admitted source namespace
    - resources: [deployments]
      sourceNamespace: "*"                 # every namespace the GitTarget admits, live
```

### Two capabilities are removed on purpose

- **Platform-authored namespaced mirroring from outside the tenant namespace.** A `ClusterWatchRule`'s
  cross-namespace `targetRef` let a platform team mirror a tenant's namespaced resources with no
  object in that tenant's namespace. A platform administrator may still own the manifest, but it must
  now live in the tenant namespace.
- **Rule-author-declared all-namespace watching.** `scope: Namespaced` let the rule author reach every
  namespace. The replacement is destination-declared:
  `GitTarget.spec.allowedSourceNamespaces: {selector: {}}` plus `sourceNamespace: "*"` — same reach,
  declared by the `GitTarget` owner rather than by the rule author, and legible on the target.

### `ClusterWatchRule.spec.rules[].scope` is retained for one release as a loud rejection

> **Superseded.** The shim described here did its job and the field is now **deleted** — see
> [its own entry above](#clusterwatchrulespecrulesscope-is-removed). What follows is why it existed.

The field was not deleted at the time, because deleting it is the **silent** option: CRD pruning
happens on write, so a re-applied legacy manifest would be accepted with the value dropped — no
error anywhere — and the rule would quietly stop mirroring namespaced objects.

It was made optional, defaulting to `Cluster`, with an enum accepting only `Cluster`. Applying
`scope: Namespaced` was **rejected at apply time**, and a stored one refused at compile with
`ClusterScopeOnly`.

No such shim exists for `WatchRule.spec.sourceNamespace`, and none is needed: that field never
reached a release, so no stored object can carry it and no manifest in the wild sets it. It is simply
absent — the source namespace lives on `spec.rules[].sourceNamespace`.

### `ClusterProvider.spec.allowWatchRuleSourceNamespaceOverride` → `allowSourceNamespaceOverride`

A plain rename with no deprecation shim: the field never reached a release, so no stored object can
carry the old key. Semantics, and the `false` default, are unchanged. It is required for **every**
cross-source-namespace request, including `sourceNamespace: "*"`.

### Migration

List every affected object and its target:

```bash
kubectl get clusterwatchrules -o json | jq -r '
  .items[]
  | select(any(.spec.rules[]; .scope == "Namespaced"))
  | "\(.metadata.name)\ttarget=\(.spec.targetRef.namespace)/\(.spec.targetRef.name)\tnamespaced-rules=\(
      [.spec.rules[] | select(.scope == "Namespaced") | (.resources | join(","))] | join(" | ")
    )"'
```

For each one:

1. **Split it.** Any cluster-scoped items stay behind in a revised `ClusterWatchRule` (drop their
   `scope:` line — it defaults to `Cluster`). If none remain, delete the object.
2. **Create a `WatchRule` in the TENANT namespace** — the namespace of the `GitTarget` the rule
   targets — carrying the namespaced items. Each becomes `sourceNamespace: "*"` to keep cluster-wide
   reach, or an explicit name where you know the one namespace you meant.
3. **Declare the target's policy.** This is the step to get right:
   **a `GitTarget` that declares no `allowedSourceNamespaces` admits NOTHING to a `"*"` item, and a
   declared policy is exhaustive with no self-namespace exception.** Converting without also
   declaring the policy therefore *narrows production data*. Use `selector: {}` for "every source
   namespace", `names: [...]` for an explicit set, and remember to include any co-resident legacy
   `WatchRule`'s own namespace.
4. **Delegate on the provider.** Set `allowSourceNamespaceOverride: true` on the `ClusterProvider`
   the target mirrors through; without it every non-own-namespace item, `"*"` included, is refused.

A narrowing that slips through is visible rather than silent — `SourceNamespaceAuthorized=False`,
`Stalled=True`, streams stopped, and a message naming the failing item — but the documents already in
Git are governed by `GitTarget.spec.prune.mode`, which ships in the same release and defaults to
`OnEvent`: prior documents are **left in place** rather than swept. (The two changes are never
released apart.) Verify with `kubectl get watchrules -o wide`, whose `SourceAuthorized` column carries
the verdict.

### Rolling back

**Rolling the controller back past this release is unsupported while migrated manifests exist.** The
previous controller neither understands `rules[].sourceNamespace` (so a rule resolves to its own
namespace — a *narrower* desired set) nor has `prune.mode` (so a resync sweeps). Together that
deletes the mirrored namespaces' documents. If a rollback is unavoidable, remove or narrow the
affected `WatchRule`s **first**.

The same skew exists inside a rolling upgrade: CRDs are cluster-wide, so an old leader can observe a
new `WatchRule`, ignore `rules[].sourceNamespace`, and mirror the wrong namespace's content into Git.
**Complete the controller rollout before applying migrated manifests.**

## 0.39.0: unresolved attribution is visible in Git (author identity changes)

When `attribution.enabled=true` and the operator cannot match a live watch event to an audit fact within
`attribution.grace`, the Git author is now:

```text
unknown (attribution unresolved) <attribution-unresolved@gitops-reverser.invalid>
```

Previously, this case used the configured committer identity, making an attribution miss
indistinguishable from configured-author mode. The Git **committer** remains the configured operator
identity in both cases.

Configured-author mode is unchanged: when attribution is disabled, the configured committer is still both
the Git author and committer. A real Kubernetes actor is unchanged too. Only a live event for which
attribution ran but did not resolve now has the explicit author above.

Update any automation that treats `GitOps Reverser` as meaning "attribution was not configured". Monitor
`gitopsreverser_commits_total{author_kind="unresolved"}` after the upgrade. For a live mutation that should
be attributable, this author normally means the audit policy, webhook route, source identity, Redis
connectivity, or grace window is not configured correctly. It can also represent a change with no usable
audit actor, so use the audit metrics before assigning a cause.

## 0.37.0: a `patches:` block no longer refuses the folder (more folders accepted)

A kustomization declaring `patches:` used to refuse the whole `GitTarget`. Not the edit — the
**target**. A folder whose patch touched a replica count also lost `images:`/`replicas:`
edit-through, which the patch had nothing to do with.

A patch is now **tolerated as read-only build context**:

- the folder is **accepted**, and what it renders is mirrored;
- the patch file is **retained, never managed** — it is a build input, not a manifest. (It is a KRM
  document, so without this the operator would index it as one: match a live object to it, mirror a
  whole Deployment over the sparse patch, or sweep it away as an orphan.)
- `images:` / `replicas:` edit-through works in a patched folder exactly as it does anywhere else;
- an edit to a field **the patch owns** is refused *per object* — `WriteBoundaryRefused`, naming the
  file and the object — because authoring a patch is still not supported.

**Tolerating a patch is not authoring one.** Nothing is ever written into a patch file.

Exactly one shape is tolerated. The rest are refused **by name**, so the message says what to fix:

| Shape | Verdict |
|---|---|
| `patches: [{path: patch.yaml}]` — a sparse KRM document inside the tree | **tolerated** |
| `patches: [{patch: "..."}]` — inline (including an inline JSON6902 op list) | refused: `patches-inline` |
| `patches: [{path: json-patch.yaml}]` where the file is an `op`/`path`/`value` list | refused: `patches-json6902` |
| a `path:` naming no file in the tree, or escaping it | refused: `patches-outside-tree` |
| `patchesStrategicMerge:`, `patchesJson6902:` (deprecated spellings) | refused under their own names |

## 0.37.0: the build's output stops leaking into the build's input (bug fix + behavior change)

**If your kustomization declares `labels:`, `commonLabels:`, `commonAnnotations:` or `namespace:`,
the operator has been writing those injected values into your source manifests.** Measured, on a
folder we accept today, with nothing changed in the cluster and nothing changed in the render:

```yaml
# kustomization.yaml (yours)          # deployment.yaml, after one reconcile (ours)
labels:                               metadata:
  - pairs:                              labels:
      env: prod                           env: prod      # <- the OVERLAY's, absorbed into the BASE
commonAnnotations:                      annotations:
  owner: platform                         owner: platform
```

The writer mirrors a live object into the file that produced it — but under kustomize that file is
not what the cluster runs, and mirroring the live object straight back writes the build's own
output into the build's input. Every reconcile of an unchanged folder produced a commit, and the
file was left wrong: delete the kustomization later and the injected values are now yours forever.
In a base shared by two overlays, the value baked in is **one environment's**.

The fix needs no model of any transformer, and it is now the rule the writer follows:

> **Where the live object and the render agree, the source keeps its bytes. Where they disagree,
> the user changed something, and that is what we write.**

**Nothing needs migration** — this is a fix, and it makes the operator stop rewriting files it
should have left alone. If a past reconcile has already baked injected metadata into a manifest,
the operator will not remove it for you; remove it by hand and it will not come back.

**Two behavior changes go with it.**

*The re-render now runs for any document a kustomization produces*, not only for one an
`images:`/`replicas:` entry governs. A change to a field the build supplies (relabelling a live
object whose label a `labels:` block sets, say) cannot be expressed in the repository: the source
file cannot hold it, because the build would stamp its own value straight back. That write now
**refuses the flush** — `GitPathAccepted=False` / `WriteBoundaryRefused`, naming the file and the
object — where before it was committed and silently never converged.

*A live change the projection cannot place is refused* (`unplaceable-edit`). It fires when the
build and the live object have **both** rewritten one list whose elements carry no unique `name:`
to pair them by — the source's `args:` rewritten by a patch, for example. There is no honest way
to say which of the source's bytes you meant to keep, and pairing the lists by position is
measurably wrong (kustomize *prepends* a container a patch adds), so the operator refuses rather
than guesses.

## 0.36.0: kustomize decides what it renders, and what it touched (bug fixes + behavior change)

The write path no longer contains a re-implementation of kustomize's image and replica
transformers. It asks kustomize what a folder renders to, and — by rendering a second time
with a unique nonce written into every override entry — which entry supplied each value.
`renderImage`, `imageSuppliers`, `simulateImageRender` and `isReplicaKind` are deleted.

**Three shipped bugs go with them.** Each was a case where we believed a folder rendered
one thing while kustomize rendered another, and the projection then wrote the difference
into your source manifest as though you had typed it there.

| | If your repo has… | What was happening |
|---|---|---|
| **B1** | an `images:` entry whose `name:` is not a literal — `- name: "ap."`, `- name: ".*"`, `- name: app:v1` | A kustomization `name:` is a **regular expression**, and kustomize matches on it as one. Our matcher was string equality, so we thought the entry matched nothing while kustomize rewrote the image. We read the difference as a user edit and wrote the *rendered* value into the source manifest — which then no longer matched the entry, silently killing the override. |
| **B2** | a `replicas:` entry naming a **ReplicationController** | kustomize's replica fieldspec is `[Deployment, StatefulSet, ReplicaSet, ReplicationController]` — it says so in its own error message. Ours listed three of the four. A scale on an RC was written into the source document, where the transformer overrode it right back: non-converging drift, on every reconcile, forever. |
| **B3** | an OCI **`volumes[].image.reference`**, or an **`ephemeralContainers`** entry | kustomize rewrites volume image references (measured) and does **not** rewrite ephemeral containers (measured). We had it backwards on both: we never looked at volume images, so the rendered value was mirrored back into your source file; and we treated ephemeral containers as override-governed when the source file owns them. |

**Nothing here needs migration** — these are fixes, and they make the operator stop
rewriting files it should have left alone. Check `git log` on your manifests if you want to
see whether a past reconcile touched an image or a replica count you did not change.

**Deleting a resource now also removes its `resources:` entry.** Previously the manifest was
deleted and the entry was left behind, pointing at a file that no longer exists — which
kustomize refuses to build over (*"accumulating resources … doesn't exist"*), so the folder
became undeployable and the `GitTarget` was refused on the next reconcile. Registering the
entry when a resource is created was only half the job.

The entry is removed **only when the file itself is actually gone**. A file holding several
documents survives the deletion of one of them, and its entry stays — pulling it would
un-deploy every other resource in that file.

**One more behavior change.** A write routed through a kustomization is now
re-rendered with kustomize before it is committed, and must reproduce the live object
exactly while leaving every other rendered object untouched. A write that fails that check
**refuses the flush** — `GitPathAccepted=False` / `WriteBoundaryRefused`, naming the file
and the object — rather than being committed.

This is deliberate, and it is the safe direction: a write that does not survive the
re-render is one the override entry overrides straight back on the next render, so
committing it would leave the resource permanently un-mirrored while looking like it
worked. If you see this refusal, the live state cannot be expressed in the repository as it
stands — most often because something we do not model (a `patches:` block, a
`replacements:` entry) owns the field. The refusal names it.

## 0.36.0: a folder kustomize cannot build is now refused (behavior change)

The analyzer now **builds** every render root with kustomize, instead of only parsing the
kustomization structurally. A root that fails to build refuses the `GitTarget`, quoting
kustomize's own error.

This refuses folders that were previously accepted, and all of them were folders no GitOps
controller could deploy:

- a `resources:` entry that does not resolve (a manifest that was moved or renamed);
- a **diamond** — one render root reaching a shared base through two overlays — which
  kustomize rejects outright with *"may not add resource with an already registered id"*;
- a **cycle** — `a` referencing `b` referencing `a`. A cycle has no render root at all
  (every directory in it is referenced by another), so it used to be invisible rather than
  refused: nothing was built, nothing failed, and the folder passed. It is now built, and
  kustomize says *"cycle detected"*;
- an `images:` entry whose `name:` is not a valid **regular expression** — `- name: "ngin["`.
  A kustomization `name:` is a regex, not a literal string. Kustomize up to api v0.21.1, the
  version Flux's kustomize-controller builds with, compiles it without checking the compile
  error and **panics** inside the build; from v0.21.2 it treats the name as matching nothing.
  Either way the entry does not do what it says, so we refuse the folder before the build.
  (Note the corollary, which is not new but is easy to miss: `- name: "ngin."` **matches**
  `nginx`, because it is a regex.)

**Why this is a safety fix, not just strictness.** The override chain, and therefore the
write-fan-in guard, is derived from the render. A root that does not build yields no chain,
so no ambiguity is recorded, so the fan-in precondition never fires — and the operator would
write straight through into a base shared by two render paths, which is the one edit
`fan-in = 1` exists to forbid. Silently accepting an unbuildable folder disarmed the guard
protecting it.

### Migration

- Run `kustomize build` on the folder your `GitTarget` points at. If it fails, the operator
  now fails the target with `GitPathAccepted=False` / `UnsupportedContent` instead of writing
  into a folder whose render it cannot know. Fix the build.

## 0.36.0: a `digest:` override no longer strips the tag out of your source file (bug fix)

**If any of your kustomizations use `images:` with `digest:`, or `newTag:` on an image
that carries a digest, the operator has been rewriting your source manifests. This stops.**

kustomize's image transformer treats tag and digest as mutually exclusive — its own code
says *"overriding tag or digest will replace both original tag and digest values"*. Our
re-implementation set the two components independently, so:

| Source image | `images:` entry | kustomize renders | We believed |
|---|---|---|---|
| `app:1.0.0` | `digest: sha256:bbb` | `app@sha256:bbb` | `app:1.0.0@sha256:bbb` |
| `app@sha256:old` | `newTag: "2.0"` | `app:2.0` | `app:2.0@sha256:old` |

Believing the wrong render, the projection compared the real live object against it,
concluded the user had *removed* the tag, and wrote the tag out of the source document —
`app:1.0.0` became `app`. On every reconcile, silently, with no refusal and no diagnostic.

### Migration

- **Check the affected files.** Any manifest referenced by a kustomization whose `images:`
  entry sets `digest:` may have lost its tag in Git. The fix stops the rewrite but does not
  restore what was already written; recover the tag from history if you need it.
- Nothing to configure. The behaviour is simply correct now, and pinned against a real
  `kustomize build` so it cannot regress.

## 0.36.0: `kustomization.yaml` is now read by kustomize itself (behavior change)

The analyzer used to decode `kustomization.yaml` with a hand-written walk over a generic
YAML map, checked against a hand-maintained list of 17 unsupported keys. It now decodes with
kustomize's own type (`sigs.k8s.io/kustomize/api/types.Kustomization`) and runs the same
`Unmarshal` + `FixKustomization` sequence kustomize's builder runs, and it derives the
unsupported set by reflecting over that type: **anything not explicitly modelled refuses the
folder.**

Five verdicts change as a result. Each was verified against a real `kustomize build`, and in
every case the new behaviour is the one that agrees with the renderer:

| Kustomization contains | Before | After |
|---|---|---|
| `vars:` | **accepted** — and `$(VAR)` in a source file was silently overwritten with its substituted value | **refused** (`vars`) |
| `validators:` (plugin code) | **accepted**, unmodelled | **refused** (`validators`) |
| a `kustomization.yaml` kustomize cannot decode (e.g. `resources:` is a string, or the file is really a Flux `Kustomization` CR) | **accepted**, and written into | **refused** (`unparseable`, quoting kustomize's own error) |
| `imageTags:` / `bases:` (deprecated spellings) | `imageTags` ignored; `bases` read | both **normalised** into `images`/`resources`, as the builder does |
| a case-variant key (`newtag:`), or a blank optional component (`newName: ""`) | **refused** | **accepted** — kustomize honours both, so folders that render fine are no longer refused |

### Migration

- **The first three refuse folders that previously worked.** All three were unsafe: two let
  the operator write into a folder whose render it had misunderstood, and the third let it
  write into a folder no GitOps controller can build at all. If a `GitTarget` starts failing
  with `GitPathAccepted=False` / `UnsupportedContent`, the refusal detail now names the
  feature — and for `unparseable`, quotes kustomize's decode error verbatim.
- **`vars` has no supported replacement.** A value derived at render time has no single home
  in Git; edit the source field instead.
- Nothing to do for the last two rows: they only ever accept more.

## 0.35.0: `pkg/manifestanalyzer`: the overlay fan-out refusal code was renamed (breaking for consumers)

One refusal reason changed its name, in both the Go constant and the machine-readable
value it carries:

| | Before | After |
|---|---|---|
| Go constant | `ReasonOverlayFanOutNeedsF2` | `ReasonOverlayFanOutUnsupported` |
| `RefusalReason.Code` (JSON) | `overlay-fan-out-needs-f2` | `overlay-fan-out-unsupported` |

The meaning is unchanged: a kustomize overlay whose base is shared by more than one
render root is refused, and the refusal is a *forward-looking* one — it flips to accepted
when render-root scoping ships, unlike `refused-structural`, which is the permanent
boundary. The old name encoded an internal roadmap label (`F2`) that meant nothing outside
our planning docs; the new one says what it means.

### Migration

- **Go consumers** get a compile error naming the constant. Rename and rebuild.
- **Consumers matching the JSON `code` string get no error.** This is the one to look for:
  a `switch` or `if` on `"overlay-fan-out-needs-f2"` simply stops matching, and the refusal
  falls through to whatever your default branch does. Grep for the old string.

## 0.34.0: the wildcard cluster read moved to its own, droppable ClusterRole (behavior change)

The shipped RBAC now says what the binary actually does. Nothing is taken away from a default
install; what changes is that the parts can be separated.

**The manager ClusterRole no longer contains `apiGroups: ["*"], resources: ["*"]`.** The types a
`WatchRule` may read now come from a ClusterRole of their own, rendered from the new
`rbac.watchTypes` and bound to the same ServiceAccount. The default (`mode: any`) reproduces the old
wildcard exactly, so the default install keeps the same effective permissions. The split exists
because RBAC is additive: while the wildcard sat in the manager role, no chart value could remove the
cluster-wide Secret read it implied.

**The manager role's `secrets` rule narrowed from `get,list,watch,create,update,patch` to
`get,create,update`.** The operator has held no Secret informer since `v0.31.0` — Secrets are
excluded from the manager cache, so every read is a direct `get` of a Secret a `GitProvider` or
`GitTarget` names — but the marker was never updated to match. It never used `list`, `watch` or
`patch`.

**The manager role gained explicit `get,list,watch` on `customresourcedefinitions` and
`apiservices`.** They were previously reachable only through the wildcard. The API-resource catalog
and its trigger informers read both.

### Migration

- Default installs (`rbac.watchTypes` unset): no action. Helm creates `<release>-watch-any` and its
  binding; `kubectl apply` of `dist/install.yaml` includes the same pair.
- To run least-privilege, set `rbac.watchTypes.mode: selected` and list the types your `WatchRule`s
  name. The chart renders the ClusterRole; verbs are always `get,list,watch`. See [`rbac.md`](rbac.md).

  ```yaml
  rbac:
    watchTypes:
      mode: selected
      selected:
        - apiGroups: [""]
          resources: ["configmaps"]
        - apiGroups: ["apps"]
          resources: ["deployments"]
  ```

- If you hand-wrote a role because the shipped one was too broad, you can now drop it along with the
  parts that duplicate `<release>-manager-role`.

**Related behavior change.** A trigger informer (`customresourcedefinitions`, `apiservices`) that
the API server serves but RBAC denies is now **stopped** after the first `403`, logged once, and
re-armed automatically on a later catalog refresh if the permission is granted. Previously the
reflector retried the denial forever. Discovery reports what the server serves, not what the caller
may read, so a narrowed role reached this path — which is exactly the path this release makes easy
to enter.

## 0.34.0: `manifest-analyzer` scan modes renamed, and `--format json` now emits a versioned contract (breaking)

The analyzer's machine-readable output moved to the new public
[`pkg/manifestanalyzer`](../pkg/manifestanalyzer), which is a supported Go API and the single
definition of the JSON documents the CLI prints. Freezing that contract is also the moment to name
the CLI modes after the question each answers, so the CLI, the Go API and the docs use one pair of
nouns — **folder** and **repo**.

**Modes renamed. There are no back-compat aliases: the old names now exit 2 (usage error).**

| Before | After | Answers |
|---|---|---|
| `--mode scan` | `--mode scan-folder` | May **this folder** become a `GitTarget`? (`ScanFolder`) |
| `--mode repo-walker` | `--mode scan-repo` | Which folders under **this repo root** could? (`ScanRepo`) |

`repo-walker` named an internal traversal phase rather than a contract, and a bare `scan` was
asymmetric once a repo-level scan existed. `--mode analyze` and `--mode discovery` are unchanged.

The JSON documents also gained a `schemaVersion` field, and one field was dropped.
(`schemaVersion` is itself gone in a later release — see "The analyzer report is a KRM
document" above, which replaces it with `apiVersion`. Read this entry as the history of a
release you are upgrading *across*, not as current advice.)

- `--mode scan-folder --format json` no longer carries `plan`. In folder-scan mode the analyzer has
  no cluster state and no desired resources, so `plan` was structurally always
  `{"counts":{},"actions":null}` — it never carried information. The meaningful fields (`accepted`,
  `issues`, `retained`) are unchanged, and `issues` now marshals as `[]` rather than `null` when
  there are none.
- `--mode scan-repo --format json` is otherwise unchanged.
- Retained entries now omit `identity` for a whole-file retention (an ordinary
  `kustomization.yaml`, which names no resource) instead of emitting a zero-valued object. It is
  still present for the refused mixed-file case, where a named resource hides inside a build
  directive.
- `--mode analyze` and every `--format text` output are unchanged.

### Migration

- Replace `--mode scan` with `--mode scan-folder`, and `--mode repo-walker` with `--mode scan-repo`.
  A stale invocation fails loudly rather than falling back to the default `analyze` mode.
- Read `schemaVersion` and ignore fields you do not know; new fields get added. The report is
  pre-1.0 and carries no compatibility guarantee — pin a version.
- If you exec'd the binary only to reach the acceptance verdict, prefer importing
  `pkg/manifestanalyzer` and calling `ScanFolder` / `ScanRepo`. They run the same acceptance gate the
  operator's writer enforces, so a tool built on them cannot drift from the operator that will later
  adopt (or refuse) the folder.
- If you parsed `plan` from folder-scan mode, you were reading an empty object; drop the field.

## 0.32.0: chart defaults now run Redis-free (behavior change)

The Helm chart now defaults to the simple, Redis-free `configured-author` path, so a bare
`helm install` comes up healthy without external infrastructure:

- `queue.redis.addr` now defaults to `""` (was `valkey:6379`) and `queue.redis.auth.existingSecret`
  to `""` (was `valkey-auth`). Without a Redis endpoint the operator runs `configured-author` and
  watches cold-replay on restart.
- `servers.admission.enabled` stays `true` by default, but the validate-operator-types admission
  webhook no longer requires Redis. Without `queue.redis.addr` it runs as a no-op: CommitRequests
  claim no actor (`AuthorAttributed=False`), while the Redis-free installation's matching windows are
  configured-author. It captures submitters once Redis is configured. Previously enabling admission
  without Redis failed startup.
- The chart still rejects one invalid combination at render time: `attribution.enabled=true` without
  `queue.redis.addr` fails `helm install`/`upgrade` with an actionable message (attributed-author mode
  cannot run without Redis) instead of crash-looping the pod.
- `quickstart.namespace` now defaults to `gitops-reverser-quickstart-demo` (was `default`), and a new
  `quickstart.createNamespace` (default `false`) controls whether the chart creates it.

### Migration

- To keep the previous behavior, set the values explicitly: `--set queue.redis.addr=valkey:6379
  --set queue.redis.auth.existingSecret=valkey-auth --set servers.admission.enabled=true`.
- `helm upgrade --reuse-values` preserves your existing settings, so reused-value upgrades are
  unaffected; only fresh installs (or upgrades that re-specify values) pick up the new defaults.

## 0.29.0: API group version bumped `v1alpha2` → `v1alpha3` (breaking)

The served API version moved from `configbutler.ai/v1alpha2` to `configbutler.ai/v1alpha3` to
reflect the accumulated schema and status changes on this branch. `v1alpha2` is **removed**, not
co-served — there is no conversion webhook, so the old version stops being recognized once the new
CRDs are applied.

### Migration

- Update every manifest, GitOps source, and client to `apiVersion: configbutler.ai/v1alpha3`
  (`GitProvider`, `GitTarget`, `WatchRule`, `ClusterWatchRule`, `CommitRequest`). The kinds, field
  names, and semantics are otherwise unchanged from `v1alpha2` except where noted in the entries
  below.
- Re-apply the CRDs (or upgrade the Helm chart), then re-apply your objects under the new
  `apiVersion`. Because the group version changed, existing `v1alpha2` objects are not converted in
  place; recreate them as `v1alpha3`.
- `kubectl` commands that pin the version (`kubectl get gittargets.v1alpha2.configbutler.ai`) must
  switch to `v1alpha3`. Unqualified short names (`kubectl get gittargets`) need no change.

## 0.29.0: first-run and status surface cleanup (breaking)

This branch changes the default install to be easier to try, and it tightens the v1alpha3 status
surface around conditions. Existing installs should check the items below before upgrading.

### 1. Helm installs now start configured-author by default

The chart default for `attribution.enabled` changed from `true` to `false`. A default install no longer
renders the audit receiver Service or audit TLS Secrets, and mirrored-resource commits are authored by
the configured committer identity.

Redis/Valkey is optional in configured-author mode. Set `--redis-addr` to store watch resume cursors (warm
restart); leave it empty to cold-replay from scratch on restart. Attributed-author mode still requires a
non-empty `--redis-addr`.

#### Migration

- If you want the easier configured-author install, no chart value is needed.
- If you currently rely on kube-apiserver audit delivery for named commit authors, set:

  ```yaml
  attribution:
    enabled: true
  ```

  Then re-run `helm get notes <release> -n <namespace>` and verify your kube-apiserver audit webhook
  kubeconfig still points at the rendered audit Service.

### 2. `CommitRequest.spec.delaySeconds` became `closeDelaySeconds`

`CommitRequest.spec.delaySeconds` was renamed to `spec.closeDelaySeconds` to describe what the field
does: after the request author is known, the worker waits this long before closing the matching open
commit window.

#### Migration

Before:

```yaml
spec:
  targetRef:
    name: example-target
  delaySeconds: 2
```

After:

```yaml
spec:
  targetRef:
    name: example-target
  closeDelaySeconds: 2
```

Because the old field is no longer in the CRD schema, server-side validation rejects it when strict
field validation is enabled. Update manifests, UI payloads, and tests that create `CommitRequest`
objects.

### 3. `CommitRequest.status.phase` moved to conditions

`CommitRequest.status.phase`, `reason`, `message`, and `observedTime` were removed. Automation should
read conditions instead.

The common replacements are:

| Old check | New check |
| --- | --- |
| `.status.phase == "Committed"` | `Ready=True` with reason `Committed`; `Pushed=True`; read `status.sha` |
| `.status.phase` benign no-commit values | `Ready=True` with reason `NoWindowInGrace`, `WindowMismatch`, or `AlreadyPresent` |
| failed finalize phase/reason | `Ready=False` with reason `FinalizeFailed`; `Stalled=True` |
| old `Attributed` condition | `AuthorAttributed` condition |

Use:

```bash
kubectl wait --for=condition=Ready commitrequest/<name> -n <namespace> --timeout=120s
kubectl get commitrequest/<name> -n <namespace> -o jsonpath='{.status.sha}'
```

`AuthorAttributed=True` with reason `AttributedFromAdmission` means the internal commands admission
webhook captured the submitter. `AuthorAttributed=False` with reason `CommitterFallback` means capture
ran but found no record; `AuthorCaptureDisabled` means capture is not configured. Neither is a failed
request.

### 4. `GitTarget.status.phase` and materialization rollups moved to stream conditions

`GitTarget.status.phase` and the old materialization status fields were replaced by condition-first
status plus a bounded `status.streams` summary.

The main automation replacements are:

| Old check | New check |
| --- | --- |
| target phase/current-style checks | `Ready=True` |
| materialization or source-liveness checks | `StreamsRunning=True` and `status.streams` |
| human-fixable blocks | `Stalled=True`, with domain conditions such as `GitPathAccepted=False` |

For workflows that must wait until live watch events are flowing, use:

```bash
kubectl wait --for=condition=StreamsRunning=true gittarget/<name> -n <namespace> --timeout=120s
```

`WatchRule` and `ClusterWatchRule` use the same condition vocabulary for source readiness
(`StreamsRunning`) and referenced target readiness (`GitTargetReady`).

## 0.29.0: Config flag naming pass (breaking)

Controller command-line flags were renamed to follow
[`config-flag-conventions.md`](config-flag-conventions.md). The Helm chart and the
bundled `config/` manifests were updated in lockstep, so **chart/manifest users
who don't override these flags need no action.** Direct-binary users and anyone
templating their own manifests must adopt the new names:

| Old flag | New flag |
| --- | --- |
| `--admission-webhook-enabled` | `--admission-webhook` |
| `--admission-webhook-port=N` | `--admission-webhook-bind-address=:N` |
| `--audit-listen-address=H` + `--audit-port=N` | `--audit-bind-address=H:N` |
| `--branch-buffer-max-bytes` (env `BRANCH_BUFFER_MAX_BYTES`) | `--branch-buffer-max-size` (env `BRANCH_BUFFER_MAX_SIZE`) |
| `--redis-tls` | `--redis-insecure` (see below) |

**Behavioural change — Redis now defaults to TLS.** `--redis-tls` (opt *in* to
TLS) became `--redis-insecure` (opt *out* of TLS), so the binary now connects to
Redis/Valkey over TLS unless told otherwise. The Helm chart
(`queue.redis.tls.enabled: false`) and the `config/` manifests pass
`--redis-insecure` automatically, so default installs keep talking plaintext to an
in-cluster Valkey. **If you run the controller directly against a plaintext Redis,
add `--redis-insecure`** — otherwise startup fails on a TLS handshake.

## 0.28.0: Git credentials interop (breaking)

Two user-visible breaking changes land together. Both come from
[`design/git-credentials-interop.md`](finished/git-credentials-interop.md).

### 1. `providerRef` no longer advertises a Flux `GitRepository`

`GitTarget.spec.providerRef` (the shared `GitProviderReference`) previously listed
`source.toolkit.fluxcd.io` in its `group` enum and `GitRepository` in its `kind` enum. That input
never worked — the controller always resolved a `GitProvider`, so a `providerRef` pointing at a
`GitRepository` failed at runtime with `Referenced GitProvider '<ns>/<name>' not found`. Those enum
values are now **removed from the CRD**, so such a manifest is rejected at apply time instead.

`group` and `kind` keep their typed fields but now have a single legal value each, supplied by
CRD defaulting:

- `group` defaults to `configbutler.ai`
- `kind` defaults to `GitProvider` (a single-value enum)

#### Migration

- If your `GitTarget` only sets `providerRef.name` (the common case), **no change is needed.**
- If you set `providerRef.group` or `providerRef.kind` explicitly, drop them or set them to the
  defaults above:

  ```yaml
  spec:
    providerRef:
      name: my-git-provider   # group/kind now default; omit them
  ```

- If any `GitTarget` pointed at `kind: GitRepository`, it was already non-functional. Point it at a
  real `GitProvider` instead.

**Not breaking, but new in the same change:** the credentials-Secret reader now also accepts
Flux- and Argo-CD-authored credential Secrets directly and adds HTTP **bearer-token** auth
(`bearerToken`). Existing Flux/Argo users can reuse their Secret unchanged — see
[`configuration.md`](configuration.md) and [`security-model.md`](security-model.md).

### 2. SSH host-key opt-out moved from a Secret key to a controller flag

The per-Secret `insecure_ignore_host_key` key is **removed**. It is no longer read; a Secret that
still carries it is treated as if it were absent. SSH now **fails closed** unless a valid
`known_hosts` is supplied through one of:

1. the credentials Secret's own `known_hosts` key (unchanged; Flux-shaped Secrets keep working),
2. `GitProvider.spec.knownHostsRef` — a namespace-local ConfigMap or Secret holding `known_hosts`
   (also reads `ssh_known_hosts`, for data copied out of Argo's `argocd-ssh-known-hosts-cm`),
3. an install-level default known-hosts ConfigMap in the controller's namespace.

Two further tightenings:

- A new controller flag **`--insecure-allow-missing-known-hosts`** (default **off**, dev/throwaway
  clusters only) permits SSH **only when no host-key source produced any `known_hosts` at all.** It
  is deliberately narrower than the old key.
- A `known_hosts` that **is** present but fails to parse is now a **hard error regardless of the
  flag.** The old key silently swallowed an unparseable value; it no longer does.

#### Migration

- **Recommended:** add a real `known_hosts` to the credentials Secret, or supply it via
  `GitProvider.spec.knownHostsRef` / an install-level default ConfigMap, then delete the obsolete
  `insecure_ignore_host_key` key.
- **Dev/throwaway clusters only:** set `--insecure-allow-missing-known-hosts` on the controller and
  remove the Secret key. Never set this flag in production.
- If you relied on the old key to mask a malformed `known_hosts`, fix the `known_hosts` content — it
  must now parse.
