# Commit window grouping

Status: **API shape proposal; current behavior is built on the branch in
[PR #514](https://github.com/ConfigButler/gitops-reverser/pull/514).**

Recommend an object-shaped `grouping` before its first release, containing only the author policy.
Keep today's saves and grouping behavior. Namespace and label grouping need a client use case and
a save contract first; [shorter timing defaults](commit-window-timing-defaults.md) are a separate
proposal. This narrows the existing [grouping discussion](../future/commit-window-use-cases.md#what-else-could-a-window-group-by)
and builds on [shared windows](shared-change-windows.md#as-built).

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
            or Automatic / constant "all"
```

The controller supplies the target UID and attribution boundary. `PerAuthor` includes the actor;
`Shared` replaces that component with an explicit shared marker, only for resolved authors.
The source distinguishes a supplied key from an automatic value with identical text. Store these
as structured fields; a readable prefix such as `custom/<target-uid>/...` is only a display format.
Clients cannot remove the mandatory components.

Successive windows reuse their group; each window keeps its own unique identity. The branch
already limits a shared window to eight people. A ninth writer closes it with `AuthorLimit` and
opens another window of the same group; an earlier participant can then join as a co-author.
Timers, conflicts, and pressure can also split a group across windows.

[`changeOf`](../../internal/git/change_key.go) already captures much of this identity, using target
name and namespace. Windows carry the target UID, but adopting it needs consistent resolution for
writes, requests, and history, with target recreation tests. Centralize matching while retaining
conflict checks and participant authorization. Automatic groups do not become named changes in
history or commit messages.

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
structured evidence for its group. Existing `Ref` and `Selector` fields mean object references
and filters, respectively.

Alternatives: `changeName` reads well but requires a public rename; `changeID` suggests uniqueness
that a reusable name lacks. `partition` is precise but less familiar. `batchKey` blurs the group
with one window, and `session` suggests the long-lived collection this proposal avoids. These are
proposals; this document changes no API fields.

## Near-term API shape

Recommend this shape in #514, before the scalar reaches a release:

```yaml
# Proposed API; the branch currently accepts grouping: Shared.
spec:
  commit:
    grouping:
      authors: Shared          # Omitted: PerAuthor.
```

Keep `PerAuthor` and `Shared` to match the branch's terminology. `Separate` reads naturally under
`authors`, but renaming the value adds little clarity. Omitted `grouping` and an empty object must
both preserve `PerAuthor` behavior. This step adds no namespace, label, template, or timing fields.

The object leaves room for future options without another scalar-to-object break. Check release
history before relying on that advantage; existing branch installations using the scalar still
need an upgrade procedure. Validate omission, empty objects, both modes, and stored scalar migration
when implementing the change. This document recommends the change; the CRD remains scalar today.

## Metadata grouping needs a save contract

Defer namespace and object-label dimensions until a client needs them. Splitting automatic groups
must preserve a useful "save my work" operation: requiring previously keyless users to name every
write is a regression. An ambiguity refusal alone does not provide that save operation.

A keyless save that covers all eligible automatic windows is a promising direction, but requires
an explicit multi-window contract. Decide which windows it selects and when selection ends, what
`attach: Next` means, and how shared participants qualify. Specify message placement, partial
failures, retries, and status for several commits; today's `status.commit` and attachment are
singular. This is a prerequisite for metadata grouping, not a feature of the object-shaped API.

If label grouping proceeds, prefer a common missing-label value within the remaining target,
attribution, author, namespace, and label partitions. Do not make every unlabeled object its own
group. Distinguish missing from empty values, and define metadata changes and deletions before
shipping. Retain the existing byte, window, participant, and history bounds as group counts grow.

Keep supplied changes ahead of automatic grouping and retain the mandatory target boundary.
There is no grouping template in this proposal. Revisit expression languages only with evidence
that bounded namespace and label options cannot serve a concrete workflow.
