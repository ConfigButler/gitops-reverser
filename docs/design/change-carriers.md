# Design: naming a change on the write, and saving it with an annotation

Status: **built** (#513), with the departures in [as built](#as-built). Raised on 2026-12-02, after
keyed saves (#504) and the request-count fix that stopped trusting audit IDs to be unique (#512). It
changes nothing for a client that sends no key and sets no annotation; the default live subject now
names a change key when there is one. The user guide is
[naming a change on the write](../configuration.md#naming-a-change-on-the-write).

A write names its change in one way today: its `Audit-ID` header, in the fixed shape
`chg-<key>.<n>` ([saving one change of several](../configuration.md#saving-one-change-of-several)).
That leaves out two kinds of clients:

- **A client that already structures its audit IDs** has to switch to our shape to get a key.
- **A client that cannot set headers**, `kubectl` and Helm among them, has no way to name a change
  or say why it made one. `kubectl` has had its own answer since 2016, the
  `kubernetes.io/change-cause` annotation, and GitOps Reverser ignores it.

This page proposes four parts, each its own pull request:

1. **A pattern for the change key in `Audit-ID`**, set per `GitTarget`: a regular expression whose
   one capture group is the key. Omitted, it is today's `chg-<key>.<n>`.
2. **Two object annotations**, `configbutler.ai/change-key` and `configbutler.ai/commit-message`,
   that a `ValidatingAdmissionPolicy` copies into the write's audit event, only when that write set
   or changed them. The same policy reads kubectl's `kubernetes.io/change-cause` as the message when
   the write sets no `configbutler.ai/commit-message`.
3. **A message on the write is a save.** A write that carries a message is the write plus the
   `CommitRequest` its author would have filed right after it. GitOps Reverser creates that
   `CommitRequest`, so the save has the same status, outcome and trailers as one a person filed.
4. **The default message names the change key** in its subject.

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

A folder applied with the same message on every manifest is one change and one commit, when the
apply ends within the created request's `maxDuration` of its attach. A key
annotation alone groups writes without a message, as a header key does today.

The same engineer, with what kubectl already offers, says why right after the change:

```text
$ kubectl scale deploy/checkout --replicas=6
$ kubectl annotate deploy/checkout kubernetes.io/change-cause="scale for the peak (INC-4211)"
$ git log -1 --format='%s'
scale for the peak (INC-4211)
```

The pair is one commit when the annotation comes while the scale's window is still open
([part 3](#the-rule)), and two otherwise. kubectl's deprecated `--record` writes the same annotation,
with the command line as its value, and so commits under the command line as written.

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

### kubectl's own: `kubernetes.io/change-cause`

`kubectl rollout history` shows this annotation in its `CHANGE-CAUSE` column, and kubectl fills it
in two ways. GitOps Reverser reads the annotation, not the way it was filled: its value is the
message, as written.

| Way | In kubectl | The value | The write that carries it |
| --- | --- | --- | --- |
| **Documented**: `kubectl annotate ... kubernetes.io/change-cause="..."`, or the annotation in a manifest | Current; the Deployment guide describes it for rollout history | A sentence a person typed | The change's own write, from a manifest; a write of its own, from `kubectl annotate` |
| **Deprecated**: `--record` | Deprecated since v1.22, still there in v1.37.2, with a warning on every use | The command line: the program's file name, the arguments, then each flag given as `--name=value`, `--record` itself included | The change's own write for `apply`, `create -f`, `edit`, `patch`, `replace`, `label`, `annotate`, `expose`, `run`, `autoscale` and `set image`, `resources`, `selector` and `serviceaccount`. `scale` writes the `scale` subresource first, then a second merge patch that sets the annotation |

The command list and the two writes of `scale` are read from kubectl v0.36.4 (`pkg/cmd/scale/scale.go`
and every command that takes `RecordFlags`), the value's shape from cli-runtime v0.36.4
(`parseCommandArguments` in `genericclioptions/record_flags.go`).

How GitOps Reverser treats it:

- **It is text.** A sentence a person typed and a command line `--record` wrote are read the same
  way. Nothing recognizes the flag ([rejected](#rejected)).
- **`configbutler.ai/commit-message` wins** when one write sets both.
- **It stays in Git.** It is Kubernetes' own annotation, `rollout history` reads it, and people
  keep it in manifests on purpose. So a `kubectl annotate` that comes
  after the change's window closed still changes the file, and commits that line under its own
  sentence. Our two annotations are kept out of Git.
- **Not from a Secret.** `--record` keeps flag values as typed (kubectl masks only the flags it
  marks classified), so on a Secret it can hold the value a `kubectl patch` set. It stays in that
  Secret's file like any other annotation, but it is not copied into a commit message.
- **Not from a ReplicaSet.** The Deployment controller copies the annotation onto each ReplicaSet
  it makes. That write is the controller's, not a person's, so it would file a save for the
  controller.
- **It never denies a write.** It is kubectl's annotation, so a value that breaks the message rules
  (over 1024 characters, a line starting with a trailer key) is not copied, and the write goes
  through as it does today.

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
         'configbutler.ai/commit-message' in object.metadata.annotations ||
         'kubernetes.io/change-cause' in object.metadata.annotations)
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
    - name: causeSet               # kubectl's; never from a Secret or a ReplicaSet
      expression: >-
        !(request.resource.group == '' && request.resource.resource == 'secrets') &&
        !(request.resource.group == 'apps' && request.resource.resource == 'replicasets') &&
        'kubernetes.io/change-cause' in variables.new &&
        (!('kubernetes.io/change-cause' in variables.old) ||
         variables.old['kubernetes.io/change-cause'] != variables.new['kubernetes.io/change-cause'])
    - name: causeUsable            # the message rules, checked instead of enforced
      expression: >-
        variables.causeSet &&
        size(variables.new['kubernetes.io/change-cause']) <= 1024 &&
        variables.new['kubernetes.io/change-cause'].matches('\\S') &&
        !variables.new['kubernetes.io/change-cause'].matches('(?im)^(audit-[a-z0-9-]+|commit-request|change) *:') &&
        !variables.new['kubernetes.io/change-cause'].contains('------------------------ >8 ------------------------')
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
    - key: change-cause
      valueExpression: "string(variables.causeUsable ? variables.new['kubernetes.io/change-cause'] : '')"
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
- **A bad value of our annotations denies the write**, with a message that says why. The person who typed it can fix
  it, and the alternative is a message that silently never reaches Git. Policy errors still let the
  write through (`failurePolicy: Ignore`).
- The message check is the CRD's `spec.message` rule, so a message the policy lets through is one
  the `CommitRequest` of part 3 accepts.
- Only the key's syntax is checked here. A `GitTarget`'s pattern (part 1) applies to `Audit-ID`
  only: an annotation names its key directly.
- Our annotations are read from Secrets too: their value is what a person typed as a message, and
  the Secret's data never reaches the audit event. `kubernetes.io/change-cause` is not, because
  `--record` puts command lines in it.

### Where the policy comes from

- **The operator's own cluster:** the Helm chart installs it, behind a value, on by default. It
  does nothing to a write that carries none of the three annotations.
- **Every other source cluster:** the platform team applies the same two objects. The operator never
  writes to a source cluster outside its applier, the same rule that keeps it from installing the
  `CommitRequest` CRD there. The manifest ships as a file, and the attribution setup guide links it.
- **kcp:** whether a workspace serves `ValidatingAdmissionPolicy` is not verified. Until it is, the
  header is the only carrier there.

### On the fact

The audit receiver reads three keys from the event's `annotations`,
`change.configbutler.ai/key`, `change.configbutler.ai/message` and
`change.configbutler.ai/change-cause`, onto three new fields of the attribution fact (`changeKey`,
`commitMessage`, `changeCause`, all `omitempty`, so a fact without them costs nothing). The two
messages stay apart so the save can say where its message came from. It refuses a value that breaks
the rules above, and counts the refusal, because a policy edited by hand can let one through.

### Precedence

The message is `configbutler.ai/commit-message` when the write set it, and otherwise
`kubernetes.io/change-cause` when the write set it. The key:

| The write carries | Its change key |
| --- | --- |
| A key in `Audit-ID` (the pattern of part 1) | That key, whatever the annotations say |
| A key annotation | That key |
| A message only | See [part 3](#the-rule): none of its own; it saves the window it joins, its author's one open window (the target's, with `otherAuthors: Join`), whatever that window's key |
| Nothing | None: today's rules |

The header wins because it belongs to one request, and a program set it; an annotation can come
from a template that was copied. A message without a key names no key of its own: it saves the
window it joins (part 3). A key and a message reach the queue only for a write whose author was
found, as the header key does today.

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
- **A command that sets no annotation**, such as `kubectl scale` without `--record`, carries no
  message. A `kubectl annotate` right after it saves the change ([part 3](#the-rule)); a filed
  `CommitRequest` still works, as today.
- **A sentence after the window closed** is history for our annotations: they are kept out of Git,
  so the write changes nothing and its save ends `AlreadyPresent`. For
  `kubernetes.io/change-cause` it is a commit of its own, holding the annotation line.
- **The values stay on the live object.** Removing them would need a mutating webhook, which this
  project dropped in 0.55.0.
- **`kubectl rollout undo` restores an earlier reason.** The Deployment controller copies a
  Deployment's annotations, ours and kubectl's, onto each ReplicaSet, and the undo patches the old
  ReplicaSet's annotations back (kubectl skips only revision bookkeeping and last-applied). The
  annotation changed, so the policy copies it, and the rollback commits under the reason of the
  revision it restores. This is accepted: the content and author are right, and telling an undo
  apart would mean recognizing one kubectl command. A unit test runs the policy on it
  (`TestChangePolicy_RolloutUndoCarriesTheReasonOfTheRevisionItRestores`).

## Part 3: a message on the write is a save

### The rule

A write that carries a message is the write followed at once by a `CommitRequest` of its author,
naming its key and its message, with the default window: `attach: CurrentOrNext`, `maxDuration`
2s. The save enters the branch queue right after the write that carried it, so it is in exact queue
order, with no barrier and no attach wait. (As built, the request is created through the API and
the window is held for it instead: see [As built](#as-built).)

Which window it saves, for a message without a key from `Audit-ID` or a key annotation: **the window
the write joins or opens**, its author's one open window (with `otherAuthors: Join`, the target's),
whatever that window's key, with whatever was written in it, as `git commit` takes what was staged.
This is what makes the two writes of `kubectl scale --record` one commit, and `kubectl annotate`
right after a change save that change. Since the
[grouping build](commit-window-grouping.md#build-plan) a person has one open window, so there is no
other window to choose; the first builds chose between an author's windows by the object the write
held, and before that keyed a window by the message (`msg-` and 16 hex digits of its SHA-256). Both
are gone, see [as built](#as-built).

Within one window there is at most one message:

| Situation | Result |
| --- | --- |
| A later write of the change carries the same message | It joins the window; no second save |
| A write of the change carries a different message, keyed or not | The window closes first (close reason `MessageChanged`), and the write opens the next window, of its key or keyless, with its own save |
| A person files a `CommitRequest` for a key whose window holds an annotation save | Refused `SaveInProgress`, as a second save is today, whether or not the filed request has attached yet |
| A person's `CommitRequest` was waiting for a window when an annotated write opened one, or named one with its key | Refused `SaveInProgress` at once, if it would have taken that window; the annotated write's window is its own save's |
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
  annotations:
    configbutler.ai/filed-for-write: 0b7c4e1a-...   # the audit ID of the write that carried it
    configbutler.ai/message-from: commit-message    # or change-cause
  ownerReferences:
    - kind: GitTarget                      # as a CommitWindow is owned
spec:
  gitTargetRef: {name: shop-main}
  message: scale checkout to 6 for the peak (INC-4211)
  # changeKey: checkout-limits             # only when the write named a key, or joined a keyed window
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

## Part 4: the default message

### The change key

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
stays. A save with a message replaces the subject anyway.

The vocabulary is fixed by [definitions.md](../definitions.md): the key is the **change key**, and it
names the window of its commit group it lands in. The template field stays `.ChangeKey`.

## Build order

| PR | Contents | Proof |
| --- | --- | --- |
| 1 | `spec.commit.changeKey.fromAuditID`, the default template subject, the CRD doc fix | The `ChangeKeyFromAuditID` cases run through the default pattern; a refused pattern; two `GitTarget`s with different patterns over one write; the keyed e2e specs pass unchanged, plus one with a custom pattern |
| 2 | The policy in the chart and as a file, the fact fields, precedence, sanitize | Unit tests for the receiver and precedence; e2e: `kubectl apply` with a key annotation is one window, a second apply that leaves it alone is keyless, a bad key is denied, a `change-cause` on a Secret reaches no event |
| 3 | A message on the write is a save, and its `CommitRequest` | Unit tests run the policy's CEL; e2e: a folder applied with one message is one commit with that message and one `CommitRequest` `Committed`; `kubectl annotate` of `change-cause` right after a scale is one commit; both annotations on one write save under `configbutler.ai/commit-message`; a message left on the object is not saved again; `kubectl scale --record` is one commit under its command line; a forged `filed-for-write` annotation is served as an ordinary request |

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
- **Telling a recorded command apart, and framing it as `chore: <command>`.** Built first, then
  dropped on 2026-12-02. A command line says what happened, not why, so a `chore:` prefix looked
  right. But the only signal is the shape of a value a deprecated flag writes (a `--record=` flag
  among the arguments), and recognizing it meant a third message source, a template field
  (`.RequestMessageFrom`) and framing code, all to promote a flag kubectl is removing. The
  annotation is the interface: whatever fills it, GitOps Reverser reads its text. `--record` keeps
  working because it writes that annotation, not because anything knows it.
- **A wider key syntax**, so a pattern can capture any text. The key is a label value and typed into
  `CommitRequest.spec.changeKey`; a pattern can capture a narrower part.

## As built

The four parts landed in one pull request, with these departures from the text above, and the
[grouping build](commit-window-grouping.md#build-plan) (#515) changed two of them since:

- **A message saves its author's one open window** (#515). A person has one window per
  `GitTarget`, so a message without a key saves that window, whatever its key, and a keyed write
  into a window a message filed a save for names it, and keeps it with that save. The rule that
  chose the author's window holding the object, and re-chose after each close, is gone.
- **A waiting save the annotated write overtakes is refused** (#515). A person's request that was
  waiting when the write's message reserved the window it would have taken ends `SaveInProgress` at
  once, instead of waiting out its `attachTimeout` and, with `CommitEmpty`, recording its message in
  an empty commit beside the real edits.

- **No key is made up for a message** (changed with [shared change windows](shared-change-windows.md)).
  A message-only write saves the keyless window it joins (its author's, or with `otherAuthors: Join`
  the target's one) when no window it may join holds its object, instead of a window keyed
  `msg-<hash>`. Keyed again after its adopted window closed, it is checked against the window it
  lands in too, which closes first when it saves another message. A derived key was a name nobody chose, and under shared
  windows two people who typed the same sentence would have joined one change. A person keeps a
  change apart with `configbutler.ai/change-key`.
- **The `CommitRequest` is created through the API, and the window is reserved for it.** The
  worker hands the save to a filer, which creates the object off the worker's queue; the
  `CommitRequest` reconciler serves it from its watch, so the queue order is no longer exact. What
  keeps the save with its write is the window, reserved for the filed request. No other
  request attaches to it, and a person's request of the same author and key is refused
  `SaveInProgress`, as if the filed one had attached already; one that asks for `attach: Next`
  closes it, as it would close any window of its change. A filed window that closes before its
  request arrives finishes its change there: its request lists the windows that closed before it,
  never ones that closed later. A request that never arrives leaves the window to close there,
  under the message the write carried, with no `Commit-Request` line.
- **Its timing is a `CommitRequest`'s** (2026-12-03). The window runs on its `GitTarget`'s timers
  until the request attaches, and the request's own timers (the defaults: `maxDuration: 2s` from the
  attach, no idle close) replace them from then on, exactly as for a request a person filed. The
  first build held the window open for 5s, with no idle close, until the request attached; that
  hold is gone. A window that closes before the request attaches, on a short `GitTarget` timer say,
  still commits under the write's message, and the request takes that window's outcome.
- **The trust is in the controller, not the worker.** `FiledSaves` remembers each request the
  operator filed, by name while the create is in flight and then by UID. Only a request found there
  with the same UID is served as the write's save: author from the write, no creator lookup, no
  barrier, no grant asked. While a create of a name is in flight, a request of that name waits.
- **`MessageChanged` closes before the write is admitted**, for any window that saves another
  message: a filed save's, or a person's request's, with or without a message of its own. The adopt
  rule would otherwise put a second message's content under the first's. The write is keyed again
  after the close.
- **The message rides the window from the write that carried it**, and the filed request is bound
  to that window by name (`AttachCommitRequest.Window`). A window that closes before its request
  arrives commits the message, usually without the `Commit-Request` line. The request takes that
  window's outcome instead of waiting for, or taking, a later window of the same change: it rides
  the window's write while that is pending, takes how it ended once it has (`Committed`,
  `AlreadyPresent`, or a failure), and ends `NoWindow` only when the worker no longer remembers the
  window, as after a restart. Its `Ready` message says the window closed first.
- **A write's message wins over a waiting request.** The save is filed when the write opens or
  joins its window, before a waiting request is attached to it, so a window never commits one
  message's content under another message.
- **The no-op filter hashes our two annotations**, from the raw object, beside the content Git
  holds: an update that only sets one of them is not dropped before attribution reads it.
- **A message the policy let through but the rules refuse** is dropped where the watch reads the
  fact, not counted at the receiver.
- **The policy** is `config/policy/change-policy.yaml`. The chart installs it with attribution on
  (`attribution.changePolicy.enabled`), and the release ships it as `dist/change-policy.yaml` for
  other source clusters. Its message check also refuses control characters, as `spec.message` does.
- **Part 0 shrank to a note**: `kubernetes.io/change-cause` is not read from a Secret, and stays in
  its file like any other annotation.

## Questions, answered

1. **The annotation names:** `configbutler.ai/commit-message`, as built. It says what the
   annotation does.
2. **An annotation save's timing: a `CommitRequest`'s.** The save created from an annotation is a
   real `CommitRequest` in everything, timing included: the window keeps its `GitTarget`'s timers
   until the request attaches, and the request's defaults replace them from then on, as they do for
   a request a person filed. One behavior to learn, rather than two. Filing restarts no deadline
   and holds nothing: a window opened at 0s that takes an annotated write at 59.9s still closes at
   the target's `1m` if the request has not attached by then, under the write's message, and the
   request takes that commit. On a target with `idleTimeout: 0s`, each annotated write is a commit
   and a request of its own. The [grouping sequences](commit-window-grouping.md#sequences) S10 to S12
   are these cases. The cost: an apply slower than
   the request's `maxDuration` after its attach can split into two commits with the same message.
   An annotation that keeps the window's own timing can come later if someone needs it. Decided and
   built on 2026-12-03, which also removed the first build's 5s hold.
3. **The policy is on by default in the chart** (`attribution.changePolicy.enabled: true`), as built.
4. **No `Commit-Window` trailer for now.** The record is deleted after 48 hours, so the trailer
   would outlive what it names, and nothing reads it yet.
