# Idea: a save that finishes when it is healthy

Status: **idea, not proposed.** It came out of
[Direction: every change has an author](direction-every-change-has-an-author.md) and was moved out
of it, because it adds API surface that direction does not need. Nothing here is scheduled.

A customer's portal may want to say more than "saved": that the change runs, and that what it
touches is healthy. Today a `CommitRequest` finishes when its commit is in Git, and nothing waits
for an applier. An option on the request could ask for more:

```yaml
kind: CommitRequest
spec:
  message: "Raise the connection limit"
  finishWhen: Healthy   # Pushed (default) | Healthy
```

With `Healthy`, the request does not finish when its commit is pushed. It finishes when every
applier that applies one of its objects has ended an apply of a commit that holds the save, and
reported it healthy. The applier judges health, as it does for any apply: a `Kustomization`'s
`wait: true` or `healthChecks`, an Argo CD sync's health and hooks. GitOps Reverser only asks for
the apply and reads the report, so it still never works out what the cluster should be.

The save never keeps an edit out of Git. The edit runs on the cluster, and Git follows the
cluster, so the commit is pushed whatever the health. `Healthy` changes only when the request
finishes and what it reports.

## What it would cost

This is why it is not part of the direction. One field brings four more things with it:

- **An apply reason of its own.** Applying a commit that only holds edits the cluster already runs
  writes nothing, so the apply is cheap. It is an apply the branch would not have asked for
  otherwise, though, and it needs a reason beside `CatchUp`.
- **A bound.** A rollout can take longer than a portal wants to wait. The request needs a time
  after which it ends `Failed`, either as one more field or as a fixed constant.
- **A refusal.** A folder without an applier claim has nothing that applies it, so nothing can
  report health. The request has to be refused at once with a reason, rather than silently
  finishing at `Pushed`.
- **A `Failed` request whose commit is pushed.** The commit stays where it is, and fixing it is a
  new edit or a new commit. A reader of the status has to learn that `Failed` does not mean "not
  saved".

Build it only when a platform asks for it, and then look for a shape that needs fewer of these.
