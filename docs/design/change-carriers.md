# Design: naming a change on the write, and saving it with an annotation

Status: **proposal, not built.** Raised on 2026-12-02, after keyed saves (#504) and the
request-count fix that stopped trusting audit IDs to be unique (#512). It changes nothing for a
client that sends no key, sets no annotation, and keeps the default templates.

A write names its change in one way today: its `Audit-ID` header, in the fixed shape
`chg-<key>.<n>` ([saving one change of several](../configuration.md#saving-one-change-of-several)).
That leaves out two kinds of clients:

- **A client that already structures its audit IDs** has to switch to our shape to get a key.
- **A client that cannot set headers**, `kubectl` and Helm among them, has no way to name a change
  or say why it made one.

This page proposes four parts, each its own pull request:

1. **A pattern for the change key in `Audit-ID`**, set per `GitTarget`: a regular expression whose
   one capture group is the key. Omitted, it is today's `chg-<key>.<n>`.
2. **Two object annotations**, `configbutler.ai/change-key` and `configbutler.ai/commit-message`,
   that a `ValidatingAdmissionPolicy` copies into the write's audit event, only when that write set
   or changed them.
3. **A message on the write is a save.** A write that carries a message is the write plus the
   `CommitRequest` its author would have filed right after it. GitOps Reverser creates that
   `CommitRequest`, so the save has the same status, outcome and trailers as one a person filed.
4. **The change key in the default commit message.**

## What a user does

A browser app whose audit IDs are already `edit/<key>/<uuid>`:

```yaml
spec:
  commit:
    changeKey:
      fromAuditID: 'edit/([a-z0-9-]+)/.+'
```

An engineer on call, with `kubectl`, puts the message in the manifest, so one write both changes
the object and says why:

```yaml
metadata:
  annotations:
    configbutler.ai/commit-message: scale checkout to 6 for the peak (INC-4211)
spec:
  replicas: 6
```

```text
$ kubectl apply -f checkout.yaml
$ git log -1 --format='%an  %s'
Alice Jansen  scale checkout to 6 for the peak (INC-4211)
$ kubectl get commitrequests -n team-shop
NAME                         READY   REASON      COMMIT
shop-main-20261202-101500-a  True    Committed   9f2e1ab
```

A folder applied with the same message on every manifest is one change and one commit. A key
annotation alone groups writes without a message, as a header key does today.

## Part 1: a pattern for the key in `Audit-ID`

### The field

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
spec:
  commit:
    changeKey:
      # A regular expression in Go's RE2 syntax with exactly one capture group, the key. It
      # must match the whole audit ID. Omitted, the built-in pattern below.
      fromAuditID: 'chg-([^.]+)\..+'
```

The default is today's rule written as a pattern: the prefix, the key up to the first `.`, and a
non-empty rest, with the key's syntax checked after the match (below). A `GitTarget` that leaves the
field out keeps its behavior byte for byte. The tests of `ChangeKeyFromAuditID` run against the default pattern to
prove it.

### Rules

- **Whole match.** The pattern is compiled as `^(?:<pattern>)$`. A pattern that matched anywhere
  in the ID would give keys to IDs nobody meant to carry one, which is the accident the fixed
  `chg-` prefix exists to prevent.
- **Exactly one capture group.** More are refused, not guessed at; other groups use `(?:...)`. A
  named group is allowed and its name is ignored.
- **The captured text must be a change key**: a DNS label of at most 63 characters, the syntax of
  `CommitRequest.spec.changeKey` and of the `configbutler.ai/change-key` label. A capture that is
  not one leaves the write keyless. The key syntax is not widened: the key is a label value and a
  field a person types into a `CommitRequest`, and a pattern can always capture a narrower part.
- **Compiled once per `GitTarget` generation**, held by its target watch, and used on every write
  that has an author. At most 512 characters.

### Why RE2 is enough

.NET's `RegexOptions.Compiled` trades a slower start for faster matching, and .NET regular
expressions backtrack, so a crafted pattern can take exponential time and needs a match timeout. Go's
`regexp` is compiled in every case, and it is RE2: matching is linear in the length of the input,
with no backreferences and no lookaround. A pattern a tenant writes cannot stall the branch worker,
so the field needs no timeout and no trust beyond what a `GitTarget` already has.

### Refusal

A pattern that does not compile, or has no group or several, is refused the way an invalid message
template is: `Validated=False` with reason `InvalidConfig`, and a message that names the field and
the compile error. CEL cannot compile RE2, so the reconciler checks it.

### Why on the `GitTarget`

The key's shape belongs to the clients, and the clients belong to the team that owns the
`GitTarget`. Windows and saves are matched per `GitTarget` already, so two `GitTarget`s that read
one write with different patterns cannot disagree about one window. A `KubeProvider` field would
force one shape on every team that writes to a cluster.

## Part 2: the annotations

### Two keys

| Annotation | Means | Value |
| --- | --- | --- |
| `configbutler.ai/change-key` | The write belongs to this change | A change key |
| `configbutler.ai/commit-message` | Save the change with this message | The rules of `CommitRequest.spec.message`: at most 1024 characters, not only whitespace, no trailer keys, no scissors line |

### The policy

GitOps Reverser sees one watch event per version and cannot tell which request set an annotation.
Admission can: it has `oldObject`. So a `ValidatingAdmissionPolicy` decides, and copies the value
into the write's audit event, where the author already is. A client cannot set an audit annotation,
which is what makes them trustworthy. A policy's audit annotation key is `<policy name>/<key>`, so
the policy's name is what GitOps Reverser reads:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: change.configbutler.ai
spec:
  failurePolicy: Ignore            # a broken policy never blocks a write
  matchConstraints:
    resourceRules:
      - apiGroups: ["*"]
        apiVersions: ["*"]
        resources: ["*"]           # no subresources
        operations: ["CREATE", "UPDATE"]
  matchConditions:                 # every other write skips the policy
    - name: names-a-change
      expression: >-
        has(object.metadata.annotations) &&
        ('configbutler.ai/change-key' in object.metadata.annotations ||
         'configbutler.ai/commit-message' in object.metadata.annotations)
  variables:
    - name: new
      expression: object.metadata.annotations
    - name: old
      expression: >-
        oldObject != null && has(oldObject.metadata.annotations)
          ? oldObject.metadata.annotations : {}
    - name: keySet                 # set or changed by this write
      expression: >-
        'configbutler.ai/change-key' in variables.new &&
        (!('configbutler.ai/change-key' in variables.old) ||
         variables.old['configbutler.ai/change-key'] != variables.new['configbutler.ai/change-key'])
    - name: messageSet
      expression: >-
        'configbutler.ai/commit-message' in variables.new &&
        (!('configbutler.ai/commit-message' in variables.old) ||
         variables.old['configbutler.ai/commit-message'] != variables.new['configbutler.ai/commit-message'])
  validations:
    - expression: >-
        !variables.keySet ||
        variables.new['configbutler.ai/change-key'].matches('^[a-z0-9]$|^[a-z0-9][-a-z0-9]*[a-z0-9]$') &&
        size(variables.new['configbutler.ai/change-key']) <= 63
      message: "configbutler.ai/change-key: a DNS label of at most 63 characters"
    - expression: >-
        !variables.messageSet ||
        size(variables.new['configbutler.ai/commit-message']) <= 1024 &&
        variables.new['configbutler.ai/commit-message'].matches('\\S') &&
        !variables.new['configbutler.ai/commit-message'].matches('(?im)^(audit-[a-z0-9-]+|commit-request|change) *:') &&
        !variables.new['configbutler.ai/commit-message'].contains('------------------------ >8 ------------------------')
      message: "configbutler.ai/commit-message: at most 1024 characters, not blank, no line that starts with a trailer key GitOps Reverser writes, and no scissors line"
  auditAnnotations:                # an empty value is omitted
    - key: key
      valueExpression: "string(variables.keySet ? variables.new['configbutler.ai/change-key'] : '')"
    - key: message
      valueExpression: "string(variables.messageSet ? variables.new['configbutler.ai/commit-message'] : '')"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: change.configbutler.ai
spec:
  policyName: change.configbutler.ai
  validationActions: ["Deny"]
```

What it decides, and why:

- **Only a write that set or changed a value carries it.** The annotations stay on the object, so
  without the comparison a later, unrelated edit would carry the old key and message.
- **A bad value denies the write**, with a message that says why. The person who typed it can fix
  it, and the alternative is a message that silently never reaches Git. Policy errors still let the
  write through (`failurePolicy: Ignore`).
- The message check is the CRD's `spec.message` rule, so a message the policy lets through is one
  the `CommitRequest` of part 3 accepts.
- Only the key's syntax is checked here. A `GitTarget`'s pattern (part 1) applies to `Audit-ID`
  only: an annotation names its key directly.
- Secrets are not excluded: the annotation value is what a person typed as a message, and the
  Secret's data never reaches the audit event.

### Where the policy comes from

- **The operator's own cluster:** the Helm chart installs it, behind a value, on by default. It
  does nothing to a write that carries neither annotation.
- **Every other source cluster:** the platform team applies the same two objects. The operator never
  writes to a source cluster outside its applier, the same rule that keeps it from installing the
  `CommitRequest` CRD there. The manifest ships as a file, and the attribution setup guide links it.
- **kcp:** whether a workspace serves `ValidatingAdmissionPolicy` is not verified. Until it is, the
  header is the only carrier there.

### On the fact

The audit receiver reads two keys from the event's `annotations`,
`change.configbutler.ai/key` and `change.configbutler.ai/message`, onto two new fields of the
attribution fact (`changeKey`, `commitMessage`, both `omitempty`, so a fact without them costs
nothing). It refuses a value that breaks the rules above, and counts the refusal, because a policy
edited by hand can let one through.

### Precedence

| The write carries | Its change key | Its message |
| --- | --- | --- |
| A key in `Audit-ID` (the pattern of part 1) | That key, whatever the annotations say | The message annotation, if set |
| A key annotation | That key | The message annotation, if set |
| A message annotation only | `msg-` and the first 16 hex digits of the message's SHA-256 | That message |
| Nothing | None: today's rules | None |

The header wins because it belongs to one request, and a program set it; an annotation can come
from a template that was copied. A message without a key derives its key from its text, so writes
with the same sentence are one change and a stray write of the same person is not swept in. A key
and a message reach the queue only for a write whose author was found, as the header key does
today.

### Out of Git

`internal/sanitize` keeps both annotations out of the file, matched exactly, as it does for Argo
CD's tracking ID. Without that the message would land in the YAML as well as in the commit, and a
bi-directional setup would apply it back.

### Limits

- **A delete sends no object**, so it carries no annotation. A delete by the change's author of an
  object the change holds joins the change anyway (decided 2026-11-30). Other deletes need the
  header.
- **The same value again is no signal.** Applying the same file twice gives the second apply no key
  and no message, because nothing changed. A new change needs a new message or key.
- **A command that changes no annotation**, such as `kubectl scale` or `kubectl set image`, cannot
  carry one. It needs a `CommitRequest` filed by hand, as today.
- **The values stay on the live object.** Removing them would need a mutating webhook, which this
  project dropped in 0.55.0.

## Part 3: a message on the write is a save

### The rule

A write that carries a message is the write followed at once by a `CommitRequest` of its author,
naming its key and its message, with the default window: `attach: CurrentOrNext`, `maxDuration`
2s. The save enters the branch queue right after the write that carried it, so it is in exact queue
order, with no barrier and no attach wait.

Within one window there is at most one message:

| Situation | Result |
| --- | --- |
| A later write of the change carries the same message | It joins the window; no second save |
| A write of the change carries a different message (only possible with an explicit key) | The window closes first (close reason `MessageChanged`), and the write opens the next window of the key with its own save |
| A person files a `CommitRequest` for a key whose window holds an annotation save | Refused `SaveInProgress`, as a second save is today |
| An annotated write's key has a window that a filed `CommitRequest` already saves | The window closes (`MessageChanged`), and the annotated write opens the next one |

### The `CommitRequest` it creates

When the save enters the queue, GitOps Reverser creates the `CommitRequest` on the control cluster,
in the `GitTarget`'s namespace, where its `CommitWindow` records live:

```yaml
apiVersion: configbutler.ai/v1alpha3
kind: CommitRequest
metadata:
  name: shop-main-20261202-101500-a        # the window's CommitWindow name
  namespace: team-shop
  labels:
    configbutler.ai/change-key: msg-3f2a9c41d07be815
  annotations:
    configbutler.ai/filed-for-write: 0b7c4e1a-...   # the audit ID of the write that carried it
  ownerReferences:
    - kind: GitTarget                      # as a CommitWindow is owned
spec:
  gitTargetRef: {name: shop-main}
  changeKey: msg-3f2a9c41d07be815
  message: scale checkout to 6 for the peak (INC-4211)
```

From then on the ordinary `CommitRequest` machinery serves it: status, `Ready` reasons, the link to
its `CommitWindow` both ways, `earlierCommitWindows`, the `Commit-Request` trailer, the outcome
metric and retention through `configbutler.ai/delete-after`. Two things differ, and both are decided
by the branch worker, not by anything on the object:

- **The author is the write's author**, not whoever created the object (the operator).
- **It is already attached**, so serving it skips the claim's attach and the barrier.

### Trust

A person can create a `CommitRequest` with the same annotation. The worker remembers the UIDs of the
requests it filed (no restarts, assumption A1), and the core asks the worker before it treats a
request as filed for a write. One the worker did not file is an ordinary request: its author comes
from its own creation audit event, and the annotation is ignored. Nobody can borrow another
person's window this way.

For the same reason, a `GitTarget` whose `KubeProvider` is not in-cluster accepts these requests on
the control cluster. A control-cluster request for such a target is refused today because the
writes' path is the source cluster; a request the worker filed is on no path, so the rule does not
apply to it.

### When the object cannot be created

The window waits for the object's UID up to the request's `attachTimeout` (5s), so the commit can
name it in its `Commit-Request` trailer. If creation fails (RBAC, a quota, the API server), the
window still commits with the message, without the `Commit-Request` line, and the failure is logged
and counted. The message is what the person asked for; the object is the receipt.

### RBAC

The operator gains `create` on `commitrequests`. It has `get`, `list`, `watch`, `patch` and `delete`
already.

### Why this shape

- **The save rides the write**, so the queue order is exact. A `CommitRequest` filed through the API
  would arrive on another watch, after a barrier, and its author would be the operator.
- **One status writer.** The record could be written by the `CommitWindow` writer instead, but then
  two writers would project the same `CommitRequest` status and drift apart.
- **The object exists while the save is open**, so a client can watch it, as with a filed save.

## Part 4: the change key in the default message

The default `liveTemplate` names the change in its subject:

```text
chore: sync {{.Count}} resource{{if ne .Count 1}}s{{end}}{{with .ChangeKey}} in change {{.}}{{end}}
```

```text
chore: sync 3 resources in change checkout-limits
```

`.ChangeKey` is template data already (#504) and documented in
[commit-messages.md](../commit-messages.md#template-fields), but `liveTemplate`'s field
description in the CRD does not list it; that gets fixed in the same change. The `Change` trailer
stays. A save with a message replaces the subject anyway, so derived `msg-` keys appear only in the
trailer.

The vocabulary is fixed by [definitions.md](../definitions.md): the key is the **change key**, and a
window is keyed by `GitTarget`, author and change key. The template field stays `.ChangeKey`.

## Build order

| PR | Contents | Proof |
| --- | --- | --- |
| 1 | `spec.commit.changeKey.fromAuditID`, the default template subject, the CRD doc fix | The `ChangeKeyFromAuditID` cases run through the default pattern; a refused pattern; two `GitTarget`s with different patterns over one write; the keyed e2e specs pass unchanged, plus one with a custom pattern |
| 2 | The policy in the chart and as a file, the fact fields, precedence, sanitize | Unit tests for the receiver and precedence; e2e: `kubectl apply` with a key annotation is one window, a second apply that leaves it alone is keyless, a bad key is denied |
| 3 | A message on the write is a save, and its `CommitRequest` | e2e: a folder applied with one message is one commit with that message and one `CommitRequest` `Committed`; a forged `filed-for-write` annotation is served as an ordinary request |

Each changes [configuration.md](../configuration.md#saving-one-change-of-several) and
[commit-messages.md](../commit-messages.md) as it lands.

## Rejected

- **A key for every annotated write without the policy**, read off the watched object. GitOps
  Reverser cannot tell which request set an annotation, so a stale key or message would become the
  next writer's.
- **An admission webhook** that strips the annotations. A binary on every write path with a serving
  certificate, dropped in 0.55.0, for the cosmetic gain of a cleaner live object.
- **The message as a filed `CommitRequest` served like any other.** Its creation audit event names
  the operator, so the author would be wrong, and it would lose queue order.
- **A wider key syntax**, so a pattern can capture any text. The key is a label value and typed into
  `CommitRequest.spec.changeKey`; a pattern can capture a narrower part.

## Open questions

1. **The annotation names.** `configbutler.ai/commit-message` says what it does; a client team's
   brief used `configbutler.ai/reason`, which says what the person means.
2. **`kubernetes.io/change-cause` as a fallback message**, skipping values that start with
   `kubectl` and a space (those are command lines from `--record`). The Deployment controller copies it onto
   ReplicaSets, which are rarely mirrored.
3. **An annotation save's timer.** `maxDuration` 2s from the first annotated write covers one
   `kubectl apply` of a folder. A slower apply splits into two commits with the same message.
   Should an annotation save use the `GitTarget`'s idle timeout instead?
4. **The policy on by default in the chart**, or opt-in.
5. **The `CommitWindow`'s name in the template and a `Commit-Window` trailer**, so a commit points
   at its record. The record is deleted after 48 hours, so the trailer would outlive what it names.
