# Commit window grouping with short collection times

Status: **proposal, unimplemented.** The configuration examples below describe a future API.
The current settings remain documented in [configuration.md](../configuration.md#the-commit-window-speccommitwindow).

Commit windows should collect a short burst of related writes, then commit promptly. The default
groups one person's writes within one `GitTarget`. Teams can opt into sharing and partition ordinary
writes by source namespace or selected object labels. Those choices fit in a small configuration
object; a general template language can wait for a use case those fields cannot express.

A person can work on a named change for an hour while its writes reach Git in several short
windows. Keeping the same change key preserves that relationship. Keeping the window open for the
hour delays publication and increases the opportunity for overlapping edits, incoming Git changes,
and lost in-memory work on restart.

## How this fits the existing direction

The existing documents cover different parts of this proposal:

| Document | What it establishes |
| --- | --- |
| [Commit window use cases](../future/commit-window-use-cases.md#what-else-could-a-window-group-by) | The grouping discussion, including author, application, namespace, and explicit change keys |
| [Time-based windows](../future/commit-window-use-cases.md#time-based-windows-already-serve-most-situations) | Short timed batches already serve most situations |
| [One GitTarget per window](../future/decision-commit-windows-per-gittarget.md) | The target boundary stays mandatory, including for custom grouping |
| [Shared change windows](shared-change-windows.md#as-built) | Opt-in sharing, first-writer authorship, co-authors, and participant saves |
| [Commit timing surface](commit-timing-surface.md) | Idle and maximum timers, and the current ability of a save to replace them |
| [Application editing](../future/idea-application-editing.md#grouping-what-belongs-on-the-same-branch) | Earlier exploration of branch and session grouping, including relationship inference |

The use-case document originally treated namespace grouping as low value and cross-author grouping
as ruled out. Shared windows already revise the latter. This proposal revisits namespaces as an
optional partition for teams whose changes follow that boundary. It keeps relationship inference
and branch/session orchestration outside commit grouping.

## Defaults and timing

Use a few seconds of silence to combine GUI edits, an apply burst, or a command and its explanatory
annotation. New writes reset the idle deadline, but never the window's absolute age limit.

| Setting | Current behavior | Proposed direction |
| --- | --- | --- |
| Target idle timeout | Default `5s` | Keep `5s`; advise `2s` to `5s` for interactive work |
| Target maximum duration | Default `1m`; accepts up to `24h` | Default `15s`; advise `10s` to `15s` |
| Attached save | Default `2s` collection; replaces the target timers | Keep short collection; also obey the target's original age deadline |
| Collection ceiling | Target and save have separate limits | Proposed future ceiling of `60s`, including attached saves |

For example, writes arriving at seconds 0, 2, and 4 close at second 9 with a `5s` idle timeout. A
continuous stream closes at second 15 with the proposed maximum, and its next write opens another
window. A save attached at second 14 cannot extend that window beyond second 15.

The absolute deadline is measured from the first collected write. A policy change closes existing
windows; it cannot renew them. Byte pressure, conflicting writes, and existing flush rules may
close a window earlier. Splitting a large change across commits is an accepted result.

These are collection deadlines. Audit delivery, queueing, Git operations, push retries, and an
unavailable remote can still delay publication. Monitor collection age and publication delay
separately. A short timer reduces exposure to interference; it provides no transaction isolation.

Today, operators can select `idleTimeout: 5s` and `maxDuration: 15s` on a target. They must also keep
`CommitRequest` collection times short because a save currently replaces the target's timers.
The absolute ceiling proposed here requires a behavior change and a migration plan.

## A small configuration surface

Make `grouping` an object with an author policy and optional metadata partitions. The proposed
defaults need no user configuration:

```yaml
# Proposed API, not an installable example.
spec:
  commit:
    grouping:
      authors: PerAuthor
    window:
      idleTimeout: 5s
      maxDuration: 15s
```

For a team that wants separate automatic commits per application and source namespace:

```yaml
# Proposed API. Metadata partitions apply to writes without an explicit change key.
spec:
  commit:
    grouping:
      authors: PerAuthor
      byNamespace: true
      labelKeys:
        - app.kubernetes.io/part-of
    window:
      idleTimeout: 5s
      maxDuration: 15s
```

`authors` accepts `PerAuthor` and `Shared`, with the existing attribution and participant rules.
`byNamespace` defaults to `false` and reads the mirrored object's source namespace.
`labelKeys` defaults to an empty list and names object labels whose values must match. Multiple
labels form one tuple; they do not create several overlapping groups. Limit the list to four
distinct valid Kubernetes label keys and give it set semantics in the CRD.

The `GitTarget` is always part of the identity, even when no field mentions it. Attribution classes
also remain separate: an unresolved write cannot join resolved authors. Author sharing is an
explicit policy choice, and a user-defined key cannot bypass it.

Namespace grouping and label grouping are batching preferences. A team that needs a mandatory
boundary uses separate `GitTarget`s. An explicit change can span metadata partitions within its
target under the precedence rules below.

## Decide the group from each write

Determine a write's group from evidence carried with that write. Keep the decision reproducible
from the queue and independent of later API reads.

Apply these rules in order:

1. A write with an explicit change key joins that key's eligible window. Namespace and label
   partitions do not split an explicitly named change.
2. A keyless write to an object already held by an eligible keyed window joins that window, as it
   does today. Whole-object versions already include the earlier edits.
3. Every other keyless write uses the configured namespace and label tuple, within its target,
   attribution class, and author policy.

This gives a small conceptual identity:

```text
mandatory: GitTarget identity + attribution class + author partition
routing:   explicit change key OR configured metadata tuple
```

Use distinct internal tags for explicit keys and automatic tuples so their text cannot collide.
Within resolved attribution, the author partition is the authenticated username for `PerAuthor`
and a shared partition for `Shared`. Adding metadata partitions preserves these rules.

| Writes in one target | Result |
| --- | --- |
| Alice edits a Deployment and ConfigMap with the same app label | One automatic window when their namespace partition also matches |
| Alice edits two app labels without a change key | Two automatic windows |
| Alice and Bob edit the same app with `PerAuthor` | Separate windows, subject to existing conflict closes |
| Alice and Bob edit the same app with `Shared` | One eligible window with co-authors |
| Alice sends one explicit change key across two namespaces | One keyed window, even with `byNamespace: true` |
| The same change key arrives after its window closed | Another short window of the named change |

Grouping never overrides footprint checks. Different namespace or label values do not prove that
two writes touch different Git files or have independent render dependencies.

## Metadata edge cases

Read object labels from the observed version carried by the write. Do not fetch current labels or
the labels on its `Namespace`: those can change after the write and add cross-object dependencies.

- If a selected label is absent, use a fallback partition scoped to that object's identity. Avoid
  combining every unlabeled object into one accidental application. Record that fallback reason.
- An existing label with an empty value is distinct from an absent label.
- Cluster-scoped objects use a distinct namespace marker that cannot equal a namespaced value.
- When a selected label changes, evaluate the new tuple for the new write. If the object is held
  by another automatic window, close that window before admitting the write under its new tuple.
  A write joining an existing keyed window follows the precedence rule above.
- For a deletion, use the last observed object metadata carried with the removal. If it is
  unavailable, use the object fallback; never delay or discard a deletion to recover a label.

Encode tuples canonically with field names, presence markers, and unambiguous value boundaries.
Sort label keys before encoding. A policy change closes its old windows, and each record keeps
the effective policy and grouping values needed to explain its routing.

## Where a template could help

A grouping template could derive a routing value from each write. It becomes useful if a team
needs a conditional fallback such as an application label when present, otherwise the namespace.
The initial namespace and label fields cover the proposed scope with fewer failure cases and
with schema validation that an operator can inspect.

If a later use case needs templates, add a mutually exclusive `keyTemplate` inside the grouping
object. Its output would supply only the automatic routing component. The mandatory target,
attribution, and author-policy components remain outside the template, so omitting a placeholder
cannot merge targets or silently enable shared authorship.

Limit its inputs to the source namespace and declared object label keys. Require deterministic
evaluation with bounded input, output, and execution cost. Exclude API lookups, clocks, random
values, object bodies, credentials, the current window, and its collected members. Compile and
validate configuration before accepting it; a runtime failure falls back to the object's own
partition and reports the reason, so grouping cannot lose a mirrored write.

Templates would replace the typed metadata partition fields, preserving explicit-key precedence
and save behavior. There is no template field in the initial proposal. Add one only when a
concrete workflow cannot use the bounded fields or an explicit change key.

## What hashing the objects would mean

A hash can encode a grouping value, but it does not decide which writes belong together.

| Hash input | Effect | Recommendation |
| --- | --- | --- |
| One object's stable identity | Repeated edits to that object can batch; related objects split | Useful as the missing-metadata fallback |
| Object contents or `resourceVersion` | The key changes with successive edits | Exclude from automatic grouping |
| Objects collected so far | The key changes when another object joins | Exclude from routing a growing window |
| A known intended object set supplied by a client | Every write can carry the same stable key | Use the existing explicit change-key mechanism |
| Final objects after the window closes | A stable summary of the completed membership | Possible diagnostic fingerprint, outside routing |

For example, a window containing a Deployment has one membership hash. Adding its ConfigMap
produces another hash. The incoming ConfigMap needs a group before it can join, so hashing the
window's members cannot supply that decision without another grouping rule.

A client that knows the intended set in advance can canonicalize and hash it into a valid change
key. That names the intended change; it does not prove that all objects arrived, that their values
were observed, or that one commit contains the entire set. For internal automatic grouping, keep
the canonical tuple for equality even if the implementation uses a hash for indexing.

## Saves and several automatic groups

Keep one `CommitRequest` attached to one window. An explicit change key continues to identify one
eligible window because metadata partitions do not split it. A message carried on a write saves
the specific window that write joins, using the existing bound-window mechanism.

A keyless `CommitRequest` with several eligible automatic windows is ambiguous. Refuse it with an
explanation that the client should name its change on the writes; do not choose the oldest window
or merge their contents. With exactly one eligible automatic window, attach normally. Apply the
same ambiguity check to waiting requests before attachment; future arrivals cannot change a choice
already made. Existing grants and participant checks still apply.

Clients that need deterministic saves should send a change key from the first write. A save cannot
retroactively regroup earlier windows or replace messages on commits that have already published.
Keep the change key on successive short windows so a client can show the change across commits;
existing earlier-window history remains bounded and is not a durable session journal.

General save selectors, automatic saves spanning several windows, and client-created windows are
outside this proposal. These would expand both the API and its guarantees beyond short batching.

## Resource bounds and observability

Short deadlines complement explicit limits on retained bytes and concurrent windows. Many label
values can open many groups within a few seconds. Reuse branch backpressure and deterministic
pressure closes; do not merge unrelated groups when a limit is reached.

Count grouping values, request usernames, co-author identities, and retained history against their
budgets. Bound participant history and trim record lists with explicit truncation indicators.
Selected label values become visible in grouping records; choose operational labels suitable for
that audience. Never use raw usernames, change keys, or label values as metric labels.

Report the policy, routing source, metadata fallback, and close reason on the window record.
Measure collection age, publication delay, and how often the maximum age or pressure closes a
window. Those measurements decide whether the initial `15s` maximum needs adjustment. An
hour-long UI session is not evidence that its commit window should last an hour.

## Delivery and compatibility

Deliver the object shape, namespace/label partitions, save ambiguity behavior, and short-window
rules as explicit API work. This document changes no runtime behavior.

The branch currently exposes `grouping` as a string. Replacing it with an object is a type change;
if the scalar has shipped, use the project's versioning and migration process. Do not accept both
forms indefinitely. Lowering timer defaults or limits and constraining attached saves also changes
behavior. Inventory existing values, give operators replacement settings, and migrate them before
tightening validation. Existing long durations must not be silently clamped.

The initial scope stops at namespace and up to four object labels. Keep templates, relationship
graphs, grouping by arbitrary object fields, and hashes of collected membership deferred.

Before implementation is complete, test missing and changing labels, cluster-scoped objects,
deletions without metadata, explicit-key precedence, shared and unresolved attribution, ambiguous
saves, policy changes, and high-cardinality pressure. Prove that continuous writes and repeated
save attempts cannot extend the original collection deadline. Verify that a change spanning several
windows still converges to the same Git contents and retains its change-key account.
