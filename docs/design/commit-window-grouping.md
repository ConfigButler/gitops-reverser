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

A write can name its change in either of these ways:

- Send `Audit-ID: chg-checkout-limits.<unique-request-id>`. The suffix must differ per request.
  A target can customize extraction with `spec.commit.changeKey.fromAuditID`.
- Set or change the `configbutler.ai/change-key` annotation. The installed change policy copies
  it into that write's audit event; leaving an existing annotation unchanged does not carry it
  again. This requires an audit match for that exact object version.

Both routes require resolved audit attribution. A valid key from the header takes precedence.
Keys contain at most 63 lowercase letters, digits, or hyphens, beginning and ending with a letter
or digit. Normal server-generated audit IDs provide no key.

A keyless write to an object already held by an eligible keyed window joins that window. Other
keyless writes use the ordinary keyless window. A keyless `CommitRequest` selects a keyless window;
it does not select a named change. A commit message alone creates no change key.

The default live commit subject includes `in change checkout-limits` only when `.ChangeKey` is
nonempty. Its `.Trailers` block also includes `Change: checkout-limits`. Without a key, both are
absent. A save's literal message gets the trailers by default; reconciliation uses its own
summary. Templates display the selected key and do not assign it or control grouping.

See [saving a named change](../configuration.md#saving-one-change-of-several),
[annotation behavior](../configuration.md#naming-a-change-on-the-write), and
[commit messages](../commit-messages.md) for the current contract.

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

Keep the target, attribution class, and author policy mandatory. An explicit change key takes
precedence over metadata partitions, including the existing rule for subsequent keyless writes
to an object in that change. These partitions are batching preferences; separate `GitTarget`s
provide a mandatory boundary.

Keep one save attached to one window. If a keyless save could select several automatic groups,
report the ambiguity and ask the client to name its change on the writes. A message carried on a
write continues to save the specific window it joins. Existing grants and participant checks apply.

Stop at namespaces and object labels initially. A template is worth reconsidering only for a
concrete missing workflow, such as a label with a namespace fallback. It would supply the automatic
routing value; mandatory boundaries would stay outside it. Arbitrary object fields and relationship
inference remain outside this proposal.

## Commit promptly

| Setting | Current | Proposed |
| --- | --- | --- |
| Idle timeout | Default `5s` | Keep `5s`; recommend `2s` to `5s` |
| Maximum duration | Default `1m`; accepts up to `24h` | Default `15s`; ceiling `60s` |
| Attached save | Default `2s`; replaces target timers | Also obey the original target deadline |

Measure the maximum from the first collected write. New writes reset only the idle timer; saves
must never extend the original maximum. Policy changes close existing windows. Continuous editing
therefore produces another short window instead of postponing the commit indefinitely.

An hour-long UI session can reuse its change key across commits. Keeping its window open for an
hour delays publication and increases exposure to overlapping edits, incoming Git changes, and
lost in-memory work on restart. Short windows reduce that exposure without providing isolation.
Collection deadlines do not guarantee push completion during remote failures.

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
