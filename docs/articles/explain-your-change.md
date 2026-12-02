# Explain your change where you make it

A useful change history records the reason alongside the diff. When a tool changes an object through
the Kubernetes API, it can send that reason with the change. GitOps Reverser uses the supplied
explanation as the commit message, so someone investigating later can understand what the change was
meant to achieve.

## A reason field in a portal

Picture a self-service portal your platform team runs. An application team uses it to change their
service's settings, and the form has a field next to the save button: *Reason*. GitOps Reverser does
not ship that portal; it is the kind of tool that integrates with it.

When someone saves, the portal writes the setting and the reason in one request:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: checkout-settings
  namespace: shop
  annotations:
    configbutler.ai/commit-message: Raise the checkout cache for the spring sale (CHG-1043)
data:
  cacheSize: 512Mi
```

GitOps Reverser turns the write into a commit. The diff holds the new `cacheSize`, the subject is the
reason, and the author is whoever made the request:

```console
$ git log -1 --format='%an  %s'
alice  Raise the checkout cache for the spring sale (CHG-1043)
```

If the portal writes as the person, with Kubernetes impersonation, the commit is theirs. If it writes
as its own service account, the commit is the portal's, and the reason still says why.

The same annotation works from anywhere that writes to the API: a CI job that names the pipeline run
and the ticket, an agent that states its task, or a person with `kubectl apply`. Without it, the
commit gets a generated subject such as `chore: sync 1 resource`, which tells the next reader nothing
the diff does not.

## Why the reason travels with the write

GitOps Reverser exists so that not every piece of maintenance has to go through Git: people and tools
change the cluster through the Kubernetes API, and the commit follows. That skips the one moment in a
GitOps workflow where a change is explained, which is writing the commit message.

The reason is known where the change is made: in the portal form, in the pipeline's ticket, in the
person's head. An hour later it is a guess. The one channel every Kubernetes client already has for
sending it along is the object's own metadata, so that is where it goes, in the same request as the
change.

## What GitOps Reverser does with it

**It uses what it is given.** The message is the annotation's text, as written. GitOps Reverser does
not infer a reason from a command line, a field name or the shape of a diff. When nothing is supplied,
the commit has a generated subject.

**It reads only the write that sets it.** Annotations stay on the object. If GitOps Reverser read
them from the object, the next unrelated edit would commit under yesterday's reason. So it reads
them at admission: a `ValidatingAdmissionPolicy` that ships with GitOps Reverser sees the object
before and after each write, and passes a message on only when that write set or changed it.
Applying the same manifest again carries no message, and a new change needs a new sentence.

**A bad message is refused at the source.** The same policy checks the message against the commit
message rules, so the tool that sent it gets a refusal with a reason, at the moment it can still fix
it.

**A message is a save.** Supplying a reason also asks for the change to be committed. GitOps Reverser
files the `CommitRequest` for it, so the save has a status, an outcome and a `Commit-Request`
trailer, like one a person filed. The annotation itself stays out of Git: it describes the write, not
the object.

## Grouping depends on timing

GitOps Reverser builds commits from the audit log, after the writes are made. Writes of one author
that carry the same message, close together, become one commit. A slow operation can become several
commits under the same message, and an explanation sent after its change was committed cannot reach
back into that commit.

For a change that takes longer, give each write a change key with `configbutler.ai/change-key`, and
file a `CommitRequest` for that key when you are done. The whole change is then one commit, however
long it took.

## Existing tools benefit too

Kubernetes already has an annotation for this. `kubernetes.io/change-cause` is what
`kubectl rollout history` shows, and the
[Deployment guide](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#checking-rollout-history-of-a-deployment)
tells you to set it. GitOps Reverser reads it as the message when a write sets no
`configbutler.ai/commit-message`.

Because GitOps Reverser reads a shared annotation instead of integrating with particular commands,
whatever already fills it works without changes: a runbook step that annotates, a pipeline that sets
it, and even kubectl's `--record` flag,
[deprecated since kubectl 1.22](https://github.com/kubernetes/kubernetes/pull/102873), which writes
its command line there. `configbutler.ai/commit-message` is the better choice for new tools: it is
checked at admission, and it stays out of Git.

## Limits

- A delete sends no object, so it carries no annotation.
- The text is not checked for truth. A sentence copied from another manifest is still set by that
  write, so it is the message.
- The values stay on the live object, where the tool put them.
- Some kubectl commands write annotations of their own; `kubectl rollout undo`, for one, restores an
  earlier reason. The [configuration guide](../configuration.md#naming-a-change-on-the-write) lists
  these cases.

## Try it

The annotations work once the change policy is installed, which the Helm chart does when attribution
is on. The [configuration guide](../configuration.md#naming-a-change-on-the-write) has the rules for
which change a message saves, the policy itself, and how to name a change with a key.
