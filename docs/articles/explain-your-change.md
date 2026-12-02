# Explain your change where you make it

A commit can say who changed your cluster and what changed. Only the person who made the change can
say why, and GitOps Reverser asks them where they make it.

GitOps Reverser turns writes to the Kubernetes API into commits. The author comes from the audit
log and the diff comes from the object, so a machine can work both out. The reason is the part a
machine cannot, and without it the history fills up with subjects like `chore: sync 1 resource`.

## Before and after

An engineer on call scales the checkout for a traffic peak:

```console
$ kubectl scale deployment/checkout --replicas=6
$ git log -1 --format='%an  %s'
Alice Jansen  chore: sync 1 resource
```

The commit is correct, and it tells the next reader nothing they could not see in the diff. The
same change, with one annotation in the manifest:

```yaml
metadata:
  annotations:
    configbutler.ai/commit-message: scale checkout to 6 for the peak (INC-4211)
spec:
  replicas: 6
```

```console
$ kubectl apply -f checkout.yaml
$ git log -1 --format='%an  %s'
Alice Jansen  scale checkout to 6 for the peak (INC-4211)
```

No `CommitRequest` written by hand and no second step. GitOps Reverser files the request itself,
so the save has a status, an outcome, and a `Commit-Request` trailer, like one a person filed.

## Why the reason belongs on the write

GitOps Reverser exists so that not every piece of maintenance has to go through Git: people change
the cluster with `kubectl`, a GUI, a CI job, or an agent, and the commit follows. That skips the one
moment in a GitOps workflow where people explain themselves, which is writing the commit message.

The reason does not go away. It is in the head of the person making the change, at the moment they
make it. An hour later it is a guess, and in the incident review it is an archaeology project. The
only good time to ask is during the write, and the only channel every Kubernetes client already has
is the object's own metadata.

So the annotation travels with the write, and a write that carries a message is a save: the change
it belongs to commits under that message, right away.

## Two annotations

GitOps Reverser reads two annotations:

| Annotation | Role |
| --- | --- |
| `configbutler.ai/commit-message` | The message, when a write sets or changes it |
| `kubernetes.io/change-cause` | The fallback, when the write sets no `configbutler.ai/commit-message` |

`configbutler.ai/commit-message` is the one to use. It says what it does, it is checked against the
commit message rules at admission, so a bad one is refused at the terminal with a reason, and it is
kept out of Git, because it describes the write and not the object.

`kubernetes.io/change-cause` is Kubernetes' own, and it is current: `kubectl rollout history` shows
it in its `CHANGE-CAUSE` column, and the
[Deployment guide](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#checking-rollout-history-of-a-deployment)
tells you to set it. GitOps Reverser commits the write under that sentence:

```bash
kubectl annotate deployment/checkout kubernetes.io/change-cause="scale for the peak (INC-4211)"
```

It stays in Git with the rest of the manifest, because it belongs to the object.

What kubectl deprecated is the `--record` flag, which filled that annotation with the command line
that made the change
([deprecated in kubectl 1.22](https://github.com/kubernetes/kubernetes/pull/102873); kubectl 1.37
still accepts it, with a warning). It writes the same annotation, so it works here too, and the
command line becomes the subject:

```console
$ kubectl set image deployment/checkout app=shop:1.4.2 --record
Flag --record has been deprecated, --record will be removed in the future
$ git log -1 --format='%s'
kubectl set image deployment/checkout app=shop:1.4.2 --record=true
```

The diff already shows what the command did. A sentence of your own says why, and can name the
incident, so set the annotation yourself.

## Only the write that sets it

Annotations stay on the object. If GitOps Reverser read them from the object, the next unrelated
edit would commit under yesterday's reason.

So it reads them at admission. A `ValidatingAdmissionPolicy` that ships with GitOps Reverser sees
the object before and after each write, and copies an annotation into that write's audit event only
when the write set or changed it. Applying the same manifest again carries no message. A new change
needs a new sentence.

The policy also leaves out values that should not become commit messages: `change-cause` is never
read from a Secret, where `--record` keeps flag values as typed, nor from a ReplicaSet, where the
Deployment controller copies it.

## Limits

GitOps Reverser reads what a write did. A few cases show where that differs from what the person
meant.

- `kubectl rollout undo` restores an old reason. The Deployment controller copies the
  annotations onto each ReplicaSet, and the undo copies the old ReplicaSet's back. The annotation
  changed, so the rollback commits under the reason of the revision it restores. The content and
  the author are right, and a later annotation cannot change the subject: the reason has to come
  with the write. To roll back with a reason of its own, apply the earlier manifest with its own
  `commit-message`.
- Grouping depends on timing. A message save closes about 2 seconds after its `CommitRequest`
  attaches, which is usually well under a second after the first write. Writes with the same
  message after that start another window, so an apply slower than that becomes several commits
  under the same message. A `kubectl annotate` that explains a change only joins it while the
  change is still open; once it is committed, the explanation cannot reach back into that commit.
  For a change that takes longer, name it with `configbutler.ai/change-key` on each write and save
  it with a `CommitRequest` when you are done.
- The value is not checked for truth. A sentence copied from another manifest is still set or
  changed by that write, so it is the message.
- A delete sends no object, so it carries no annotation.
- The values stay on the live object. Removing them would take a mutating webhook on every write,
  which GitOps Reverser does not run.

## Try it

The annotations work with the change policy installed, which the Helm chart does when attribution is
on. The [configuration guide](../configuration.md#naming-a-change-on-the-write) has the rules for
which change a message saves, the policy itself, and how to name a change with a key.
