# Shorter commit window defaults

Status: **five-minute ceiling implemented; the target's `maxDuration` default stays `1m` (decided
2026-12-03).** Independent of the
[grouping API shape](commit-window-grouping.md). The
[timing contract](commit-timing-surface.md#clock-rules) remains the reference.

Interactive editing prefers commits within a few seconds. A shorter automatic maximum was
considered, and the default stays `1m` for now; an interactive target sets a shorter one itself
([guidance](#guidance-now)).

## Proposed scope

| Setting | Current | Proposed direction |
| --- | --- | --- |
| Target idle timeout | Default `5s` | Keep `5s`; recommend `2s` to `5s` for interactive work |
| Target maximum duration | Default `1m` | Stays `1m` for now (decided 2026-12-03) |
| Every target and request timer ceiling | `5m` | Keep `5m` |
| Attached save | Default maximum `2s`, ceiling `5m`; replaces target timers | Keep existing defaults, limits, and replacement semantics |

Every target and request timer is capped at five minutes. Commit windows collect short bursts;
all-day collection is outside their purpose. This tightens the target's former `24h` ceiling;
[upgrade guidance](../UPGRADING.md#commit-window-timers-are-capped-at-five-minutes) covers existing
settings. The idle and maximum defaults remain unchanged pending the separate evaluation below.

A lower automatic default would bound continuous activity sooner. Explicit settings can still
collect longer bursts within the five-minute ceiling.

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

The default stays `1m` for now. If a later release revisits it:

Measure interactive write bursts and controller traffic, commit volume, collection age, and
publication delay. Compare `15s` with `1m`, including delayed audit attribution and saves that
intentionally collect longer. A smaller default may split a useful burst into more commits.

Check schema and runtime defaulting together, including existing stored values and a configured
idle timeout above `15s` with the maximum omitted. Preserve explicit durations, document how to
retain the old behavior, and test continuous writes, late saves, `Next`, and duplicate delivery.
Choose the new default from that evidence independently of the grouping release.
