# The last commit, on each object

> **design**: a problem statement and a direction (2026-12-10). Nothing is built here; #543
> keeps the annotation out of Git. Ask #52 of the gitops-api team. The version for a whole folder is
> [its own page](last-commit.md), and does not wait for this one. Index: [`../INDEX.md`](../INDEX.md)

## Short answer

- **The wish:** each object carries the commit that last changed it, so any client can show "last changed
  12 minutes ago, by Alice, because …".
- **The shape is easy:** one annotation holding the same JSON object as `status.lastCommit`. GitOps
  Reverser never writes it to Git.
- **Naming the right commit is the hard part.** For a folder, a commit too many is harmless. For an object
  it makes the answer useless, and in a kustomize folder the cheap rules name far too many, or miss the
  edits that matter.
- **A new cluster is not special** if the answer is always computed from Git, never from the cluster.
- **It belongs in a project of its own.** Start with folders of plain manifests, where the answer is exact
  and cheap.

```yaml
metadata:
  annotations:
    configbutler.ai/last-commit: >-
      {"hash":"4a18337…","message":{"subject":"update app: data.logLevel"},"author":{…},"committedAt":"2026-12-09T09:14:02Z"}
```

A client reads the annotation and the status with one decoder, and all values change together. The cost
is that `kubectl -o jsonpath` cannot select inside it; `jq` can.

## Which commit changed this object?

In a folder of plain manifests, the object is a document in a file, and the answer is the last commit
that changed that document. With kustomize an object is made from several files, and each rule fails in
its own way:

| Rule | Where it goes wrong |
| --- | --- |
| The last commit to the file that declares it | Misses patches, `images:` and `replicas:`. Those are the edits people make in an overlay, and the ones GitOps Reverser writes there |
| The last commit to any file its build reads, as the folder does | Adding one object adds a line to `kustomization.yaml`, so every object in the folder gets that commit |
| **The last commit after which the object renders differently** | Right by definition, and expensive: it renders the folder before and after each commit that touched it |

Only the third is worth showing to a person. What it costs depends on the direction:

- **Forward is cheap.** When a new revision arrives, render it, compare with the previous render, and
  stamp the objects that differ. Several commits at once are rendered one by one.
- **Backward is not.** On the first run every object needs an answer, and an object nobody touched for a
  year needs a year of renders. It also needs the contents of old files, which the history for
  `status.lastCommit` leaves out on purpose.

Two things soften the second. The answer depends only on Git, so it can be computed once and kept, for
every cluster that runs the folder. And it can be bounded: an object without an answer in the last N
commits gets no annotation, which is honest.

## A new cluster

On a new cluster the applier creates every object from Git, and Git does not hold the annotation. So
anything that stamps only when a commit is made leaves a new cluster empty until each object is next
edited.

Computed from Git, it is one pass, run whenever an applier reports a newly applied revision:

1. Read which objects the applier manages, and at which revision. A Flux `Kustomization` and an Argo CD
   `Application` both list them in their status.
2. Look up each object's last commit at that revision.
3. Patch the objects whose annotation differs.

A new cluster is the same pass with every annotation missing. So is a restored backup, a recreated
object, a push from outside, and the first run on an existing cluster. Nothing has to be told that the
cluster is new.

It also makes the annotation say the right thing: the commit **this cluster runs**. The newest commit in
Git is the `GitTarget`'s `status.lastCommit`.

## Keep it out of Git

**#543 does this, and has to be merged and released before a client stamps.** It puts the key on the
exact-match list in `isOperationalAnnotation` ([`sanitize/types.go`](../../internal/sanitize/types.go)),
next to `argocd.argoproj.io/tracking-id`. A
write that changes only this annotation is dropped as "no desired state changed", like a status update:
no commit, and nobody's open window is closed.

The annotation could not live in Git anyway. A commit cannot contain its own hash, and a second commit
that adds it becomes the file's last commit.

## Why a project of its own

- **It needs a permission we do not have.** A source cluster's credential only reads the mirrored
  objects. Stamping needs `patch` on every mirrored type, Secrets included: the widest grant in the
  product, for a label.
- **It needs nothing of ours.** A team with plain Flux or Argo CD has the same question.
- **It must be allowed to fail.** A stale annotation is harmless; a commit that did not happen is not.
  They should not share a process.

Others have pieces of this. Config Sync writes
[`configmanagement.gke.io/token`](https://docs.cloud.google.com/kubernetes-engine/config-sync/docs/reference/labels-and-annotations)
(a commit hash) and the source path on each object. Kustomize can write the source file
(`config.kubernetes.io/origin`), and
[an open Argo CD proposal](https://github.com/argoproj/argo-cd/issues/29160) asks for the same on plain
folders. I found none that adds the author and the subject.

### What the extra write costs

- **One `PATCH` per object on a new cluster**, then one per object that changed.
- **A new `resourceVersion` on each.** An editor that sends the old one gets a `409 Conflict` shortly
  after somebody's save, and has to read again. This matters most to gitops-api.
- **Copies.** A Deployment's annotations are copied to its ReplicaSets.

The alternative is to put the annotation into the manifests just before the apply, with a Flux
`ExternalArtifact` or an Argo CD plugin. That needs no extra writes, and objects are born with it. But it
sits in the deployment path, so when it breaks nothing deploys, and a `FluxClaim` accepts only a
`GitRepository`. Worth revisiting if the extra writes hurt.

## The first step

A spike in a repository of its own, for Flux and plain manifests only. It should answer:

- Whether Flux leaves the annotation alone on its next apply. Server-side apply should, since the field
  has another owner.
- Whether it runs safely beside GitOps Reverser. After a watch gap, the stamp can be the object's newest
  write, so author attribution and the apply window would see the stamper instead of the person or the
  applier. That needs a test here before we recommend the pair.
- What rendering backward costs on a real kustomize repository, before promising kustomize at all.

**What a client can do today.** For "somebody just changed this" in an editor, no history is needed: a
`CommitWindow` lists the `objects` written in it and its `commit`, for 48 hours by default. It lists
collected writes, not what the commit changed: an object changed and changed back is listed too, and a
long list is cut (`status.truncated`). It does not cover pushes from outside.

## Decisions for you

1. **Is "renders differently" the right definition**, with no annotation when the answer is not known?
2. **A spike in its own repository, plain manifests first?**
