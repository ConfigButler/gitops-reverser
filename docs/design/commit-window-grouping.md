# Commit window grouping with short collection times

Status: **proposal, unimplemented.** The current behavior is described separately below.

Keep the default simple: collect one person's writes to one `GitTarget` for a few seconds, then
commit. Allow explicit shared authorship and optional grouping by source namespace or object
labels. A long editing session should produce several short commits with a common change key.

This narrows the existing [grouping discussion](../future/commit-window-use-cases.md#what-else-could-a-window-group-by)
and builds on [shared windows](shared-change-windows.md#as-built). Namespace and label grouping
remain future work.

## What `changeKey` does today

A change key is an optional client-chosen name such as `checkout-limits`. It lets a client keep
separate changes apart and save one of them with `CommitRequest.spec.changeKey`. The same key
can continue across several closed windows; it does not keep a window open or guarantee one commit.

Ordinary writes have an empty key. They still batch by target and author under the default
`PerAuthor` policy. With `Shared`, resolved authors can batch together. Attribution classes remain
separate, and using the same key never merges targets.

Clients supply the key through `Audit-ID: chg-checkout-limits.<unique-request-id>` or by setting
or changing `configbutler.ai/change-key`. Both require resolved audit attribution; the annotation
also requires the installed change policy and an exact version match. An unchanged annotation
carries no new key. A valid header key takes precedence; normal server-generated IDs have no key.

A keyless write to an object already held by an eligible keyed window joins that window. Other
keyless writes use the ordinary keyless window. A keyless `CommitRequest` selects a keyless window;
it does not select a named change. A commit message alone creates no change key.

The default live template prints `in change checkout-limits` and a `Change:` trailer only for a
named change. Message templates display the key; they do not assign it or control grouping.

See [saving a named change](../configuration.md#saving-one-change-of-several),
[annotation behavior](../configuration.md#naming-a-change-on-the-write), and
[commit messages](../commit-messages.md) for the current contract.

## One resolved group for every window

Give every window a **commit group**, computed once from the write and the target's policy:

```text
commit group = (target UID, attribution class, author policy and identity, source, value)
source/value = Supplied / client changeKey
            or Automatic / configured metadata tuple (constant "all" by default)
```

The controller supplies the target UID and attribution boundary. `PerAuthor` includes the actor;
`Shared` replaces that component with an explicit shared marker, only for resolved authors.
The source distinguishes a supplied key from an automatic value with identical text. Store these
as structured fields; a readable prefix such as `custom/<target-uid>/...` is only a display format.
A template cannot remove the mandatory components.

Successive short windows reuse their group; each window keeps its own unique identity. Centralizing
this resolution simplifies matching, while conflict checks, participant authorization, and deadlines
remain separate. Automatic groups do not become named changes in history or commit messages.

## Names that fit the API

Keep `changeKey` for compatibility; avoid a second public `groupingKey` field:

| Concept | Recommended name | Meaning |
| --- | --- | --- |
| Client-supplied name | `changeKey` | Optional name used by writes, saves, and commit messages |
| Grouping policy | `spec.commit.grouping` | How the target groups writes |
| Resolved identity | Commit group; internal `CommitGroup` | Complete identity for matching, present on every window |
| Individual collection | Existing window ID | One short-lived instance of a group |

This follows the [GitTarget API](../../api/v1alpha3/gittarget_types.go): `placement` names both a
policy and its resolved status. If exposed, `CommitWindow.status.grouping` could similarly show
structured evidence for its group. The [message API](../../api/v1alpha3/gitprovider_types.go)
uses purpose-specific template names; `grouping.defaultTemplate` fits an automatic fallback.
Existing `Ref` and `Selector` fields mean object references and filters, respectively.

Alternatives: `changeName` reads well but requires a public rename; `changeID` suggests uniqueness
that a reusable name lacks. `partition` is precise but less familiar. `batchKey` blurs the group
with one window, and `session` suggests the long-lived collection this proposal avoids. These are
proposals; this document changes no API fields.

## Proposed configuration

Make `grouping` an object with a small set of typed options:

```yaml
# Proposed API, not an installable example.
spec:
  commit:
    grouping:
      authors: PerAuthor       # Default; Shared opts into shared authorship.
      byNamespace: true        # Default: false.
      labelKeys:               # Default: []; at most four distinct object label keys.
        - app.kubernetes.io/part-of
    window:
      idleTimeout: 5s
      maxDuration: 15s
```

Namespace and selected label values form one tuple for automatic grouping. Read them from the
observed object version; use an object's own partition when a selected label is missing. For
cluster-scoped objects, use a distinct namespace marker. Deletions use carried metadata or the
same object fallback. Changing a grouping value closes any conflicting automatic window.

A supplied change key takes precedence over automatic grouping, including the existing rule for
subsequent keyless writes to an object in that change. Namespace and label partitions are batching
preferences; separate `GitTarget`s provide a mandatory boundary.

Keep one save attached to one window. If a keyless save could select several automatic groups,
report the ambiguity and ask the client to name its change on the writes. A message carried on a
write continues to save the specific window it joins. Existing grants and participant checks apply.

Keep automatic inputs limited to source namespace and declared object labels. The typed options
cover the initial scope. A later `grouping.defaultTemplate` could replace those options, mutually
exclusively, for a workflow such as a label with a namespace fallback. Its conceptual default is
`all`; a supplied change key bypasses it. Bound evaluation and output, prohibit external lookups,
and fall back to the object's own partition on evaluation failure, reporting the reason. Saves
cannot evaluate object metadata themselves, so the ambiguity rule still applies.

## Commit promptly

| Setting | Current | Proposed |
| --- | --- | --- |
| Idle timeout | Default `5s` | Keep `5s`; recommend `2s` to `5s` |
| Maximum duration | Default `1m`; accepts up to `24h` | Default `15s`; ceiling `60s` |
| Attached save | Default `2s`; replaces target timers | Also obey the original target deadline |

Measure the maximum from the first collected write. New writes reset only the idle timer; saves
must never extend the original maximum. Policy changes close existing windows. Continuous editing
therefore produces another short window instead of postponing the commit indefinitely.

An hour-long UI session can reuse its change key across commits. Short windows reduce exposure
to overlapping edits, incoming Git changes, and lost in-memory work on restart. They provide no
isolation or guarantee of push completion during remote failures.

Today, operators can configure `5s` idle and `15s` maximum, but must also keep save collection
short because saves replace those timers. The proposed deadline rule needs an implementation change.

## API and implementation limits

The branch's scalar `grouping` is sufficient for sharing alone. An object leaves room for these
bounded options; if the scalar has shipped, changing its type requires migration. Lower timer
limits and the save deadline rule also require migration, without silently clamping existing values.

Retain limits on concurrent windows, bytes, participants, and history: many label values can still
open many groups quickly. Record grouping values, fallback reasons, and close reasons; measure
collection age separately from publication delay. Test metadata changes, ambiguous saves, and
continuous writes with repeated saves before adopting the new API.
