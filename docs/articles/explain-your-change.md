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

GitOps Reverser exists so that people can change a cluster without learning Git: through `kubectl`,
a GUI, a CI job, or an agent. That removes the one moment in a GitOps workflow where people
traditionally explain themselves, which is writing the commit message.

The reason does not go away. It is in the head of the person making the change, at the moment they
make it. An hour later it is a guess, and in the incident review it is an archaeology project. The
only good time to ask is during the write, and the only channel every Kubernetes client already has
is the object's own metadata.

So the annotation travels with the write, and a write that carries a message is a save: the change
it belongs to commits under that message, right away.

## A recorded command is not a reason

Kubernetes has an older answer to this question. `kubernetes.io/change-cause` is the annotation that
`kubectl rollout history` shows in its `CHANGE-CAUSE` column, and the Deployment guide still tells
you to set it:

```bash
kubectl annotate deployment/checkout kubernetes.io/change-cause="scale for the peak (INC-4211)"
```

For years, though, the usual way to fill it was kubectl's `--record` flag, which writes the command
line that made the change. That records what happened. The diff already says what happened. "Scale
for the peak (INC-4211)" says why, and it points at the incident, which the command never could.

## One annotation, whoever writes it

GitOps Reverser reads two annotations:

| Annotation | Role |
| --- | --- |
| `configbutler.ai/commit-message` | The message, when a write sets or changes it |
| `kubernetes.io/change-cause` | The fallback, when the write sets no `configbutler.ai/commit-message` |

`configbutler.ai/commit-message` is the one to use. It says what it does, it is checked against the
commit message rules at admission, so a bad one is refused at the terminal with a reason, and it is
kept out of Git, because it describes the write and not the object.

`kubernetes.io/change-cause` is there because people already use it. It sits in manifests, in
runbooks, and in muscle memory, and supporting it costs one line of precedence. It stays in Git,
since `rollout history` reads it.

`--record` was deprecated in kubectl 1.22 and kubectl 1.37 still accepts it, with a warning. It
writes `kubernetes.io/change-cause`, so it works, and nothing in GitOps Reverser knows the flag
exists:

```console
$ kubectl set image deployment/checkout app=shop:1.4.2 --record
Flag --record has been deprecated, --record will be removed in the future
$ git log -1 --format='%s'
kubectl set image deployment/checkout app=shop:1.4.2 --record=true
```

The subject is the command line, as kubectl wrote it. That is a fair outcome for a flag on its way
out: the commit is correct and searchable, and the better subject is one annotation away.

## Why there is no special case for `--record`

The first version of this feature did recognize a recorded command. A command line is housekeeping,
so it committed as `chore: kubectl set image ...`, and a commit template could tell the three
sources apart.

It worked, and it was removed before release. The only way to recognize a recorded command is the
shape of the text a deprecated flag writes: a `--record=` flag among the arguments. Supporting that
meant a third message source, a template field for it, and framing code, all to dress up the output
of a flag kubectl is removing. Every one of those pieces would outlive the flag.

Reading the annotation as text keeps the interface to one rule: whatever fills the annotation, its
value is the message. `--record` keeps working because it writes that annotation. When kubectl drops
the flag, nothing here changes.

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
  the author are right. Telling an undo apart would mean recognizing one kubectl command, which is
  what this design avoids. A later annotation cannot fix the subject either: the reason has to come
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
