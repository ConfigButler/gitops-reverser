# Shorter commit window defaults

Status: **proposal; no timing changes are implemented here.** This is independent of the
[grouping API shape](commit-window-grouping.md). The existing
[timing contract](commit-timing-surface.md#clock-rules) remains the reference.

Prefer commits within a few seconds for interactive editing. Evaluate a shorter automatic maximum
while preserving explicit longer batching and the save's own collection period.

## Proposed scope

| Setting | Current | Proposed direction |
| --- | --- | --- |
| Target idle timeout | Default `5s` | Keep `5s`; recommend `2s` to `5s` for interactive work |
| Target maximum duration | Default `1m` | Evaluate a `15s` default |
| Target duration ceiling | `24h` | Keep `24h` |
| Attached save | Default maximum `2s`, ceiling `5m`; replaces target timers | Keep existing defaults, limits, and replacement semantics |

A lower default bounds continuous automatic activity sooner. It does not force installations that
batch noisy controllers over minutes to change their explicit settings. A lower ceiling needs
separate evidence and a migration case; this proposal does not introduce a `60s` ceiling.

A save's maximum starts at attachment. With a target maximum of `15s`, a save attaching at second
14 with a `40s` maximum can collect until second 54, subject to its own idle timer and other close
reasons. `attach: Next` similarly gives the next eligible window the save's collection period.
Capping either at the original target deadline would change an intentional save guarantee.

If an absolute age cap is needed later, design it explicitly with save clients. Do not introduce
it through an automatic default. Repeated delivery of the same save already restarts no timers.

## Guidance now

For interactive targets, set `idleTimeout: 5s` and `maxDuration: 15s`, and keep explicit save
collection periods short. An hour-long UI session can reuse its change key across several commits;
it need not hold a window open for the session's lifetime.

Long collection delays publication and increases exposure to overlapping edits, incoming Git
changes, and lost in-memory work on restart. Short windows reduce that exposure without providing
isolation. Collection deadlines also cannot guarantee push completion during remote failures.

## Before changing the default

Measure interactive write bursts and controller traffic, commit volume, collection age, and
publication delay. Compare `15s` with `1m`, including delayed audit attribution and saves that
intentionally collect longer. A smaller default may split a useful burst into more commits.

Check schema and runtime defaulting together, including existing stored values and a configured
idle timeout above `15s` with the maximum omitted. Preserve explicit durations, document how to
retain the old behavior, and test continuous writes, late saves, `Next`, and duplicate delivery.
Choose the new default from that evidence independently of the grouping release.
