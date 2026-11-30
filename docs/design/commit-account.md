# Design: the commit account

Status: **proposal, not built.** It replaces the trailer part of
[commit-trailers-and-watched-saves.md](commit-trailers-and-watched-saves.md) (step 0), which is on
the branch of #498 and has not shipped, and it answers a design review of that step and the review
findings on #498. Step 1 of that page, the save barrier, stays; this page only corrects how it is
described.

## The contract

> GitOps Reverser records which API requests it observed for the objects a commit writes, how
> confidently it matched each one, and which request produced the version it committed. The account
> never proves that it is complete: the API server's audit log is the complete record. A signed
> commit authenticates the account; it does not make it complete.

Everything below follows from that sentence. The first version of step 0 said more than this: it
treated every matched audit ID as the request that caused a change, and an ID missing from the
trailers as evidence that a write was missing. Neither holds, and the review showed why.

## What the review found

| # | Finding | Holds? |
| --- | --- | --- |
| P1 | A weak attribution match (by name, by collection scope) is written exactly like an exact match | Yes. `ResolveAuthor` returns the matched fact's audit ID for any resolved tier |
| P2 | A save's message can carry invented `Audit-ID` lines that a parser takes for the real ones | Yes. Measured on git 2.39: with invented lines followed by `---`, `git interpret-trailers --parse` returns the invented lines and ignores the generated block. `git log --format='%(trailers)'` reads the generated block. Signing does not help: the signature covers the invented lines too |
| P3 | "Collected" does not mean the write's content survived: set a limit to 10, then 20, and the commit holds 20 | Yes. The first version said an earlier write's content is in the later version, which is false for an overwrite |
| P4 | A missing ID cannot prove a missing write: the cap, custom templates, no-op writes and unresolved attribution all leave writes out | Yes |
| Order | The save barrier improves ordering; it does not guarantee it | Yes, and the product docs on #498 overclaim it in both directions |

## The data: one record per observed request

Every write a commit window collects keeps a record of the request behind it, instead of a bare
audit ID. A template receives the records, counts derived from them, and the rendered trailer block.
The default templates render the block; a template of the `GitTarget`'s own can render anything the
records hold.

### `.Requests`, per resource and flat

`.Resources[].Requests` lists, for each resource, the requests observed for it in the window, in
arrival order. `.Requests` is the same records across the whole commit, each with its `.Resource`.

| Field | What it holds |
| --- | --- |
| `.AuditID` | The request's audit ID. Empty when attribution found no fact for the write |
| `.Match` | How the request was linked to the write: the attribution tier, one of `exact`, `deletecollection_body_uid`, `latest`, `resource_version`, `delete_sticky`, `name`, `deletecollection_scope`, `absent` (attribution found nothing), `not_attempted` (attribution is off) |
| `.Precise` | True for `exact` and `deletecollection_body_uid` only: the fact names this very version, or the collection request's own response named this object |
| `.Final` | True for the request that produced the version the commit writes; false for one a later write in the window replaced |
| `.Verb` | The request's verb (`create`, `update`, `patch`, `delete`, `deletecollection`) |
| `.ResourceVersion` | The version the request produced, from the fact |
| `.StageTimestamp` | When the API server completed the request, from the fact |
| `.Resource` | The resource the request wrote: on `.Requests` only, where the record stands alone |

All of these are on the attribution fact already (`queue.AuthorFact`) or decided by the join
(`queue.AuthorResolution.Result`). Nothing new is read from the API server.

Why `.Precise` is a field of its own: a template, or a reader of the docs, should not need to rank
seven tiers to decide whether an ID identifies the request. The tiers stay available for those who
want them.

### `.Account`, derived from the records

| Field | What it holds |
| --- | --- |
| `.Observed` | How many requests the commit's window observed for the objects it writes |
| `.Precise` | How many of them were matched precisely |
| `.Weak` | How many were matched, but not precisely |
| `.Unattributed` | How many writes no fact named, so they have no audit ID |
| `.Complete` | True when attribution is on and every observed request was matched precisely |

The counts are computed from `.Requests`, never kept beside them, so a template's own rendering and
the default block can never disagree.

`.Complete` means the account of what the reverser observed is complete. It cannot mean the
reverser observed every request: a watch that ends and lists its type again delivers only the latest
version, and the versions in between were never observed. The docs say so wherever `.Complete`
appears.

### `.Trailers`, the default rendering

One policy renders the records into the block the default templates end with:

```text
fix(shop): cart limit

Audit-ID: 0b7c9a2e-5c0f-4c8e-9a51-6d1f3e2b7a10
Audit-ID: 5e21d0c4-8a3b-4f6e-b0d2-1c9e7f4a3b85
Audit-ID-Weak: 1
Audit-Account: partial
Commit-Request: team-a/save-7f3a 3c9e2d1a-6f0b-4e8c-a5d7-2b1f9e8c4a60
```

- **`Audit-ID`**, one line per precisely matched request, in the commit's resource order and arrival
  order within a resource, each ID once. Weak matches are never listed (P1).
- **`Audit-ID-Weak: <n>`** and **`Audit-ID-Unattributed: <n>`**, when non-zero.
- **`Audit-ID-Omitted: <n>`**, when the 100-line cap left precise IDs out.
- **`Audit-Account: complete`** only when `.Account.Complete` holds and nothing was omitted;
  `partial` otherwise (P4).
- **`Commit-Request`**, when a save gave the message.
- **Attribution off**: no `Audit-*` lines at all, since nothing was attempted. Only `Commit-Request`
  remains.
- **A resync commit** has no block: no request is behind it.

## P1: a weak match is counted, not listed

The commit's author header already rests on the same match: a commit credited by a name match names
its author on that evidence. What the trailer adds is a pointer to one specific request, and a
pointer invites more trust than a name. So the default holds the pointer to a stricter standard than
the author: only a match that identifies the version is written as an ID. A weak match still counts,
so the block says it exists without vouching for it.

Labeling each line instead (`Audit-ID: abc (name)`) was the alternative. It makes the value harder
to parse, and every consumer would have to learn the tiers. The records keep the label for those who
want it; the default block stays free of it.

Open: whether `latest` and `resource_version` deserve to count as precise. They are left out until a
case shows they identify the version as reliably as an exact match.

## P2: a save's message cannot carry a trailer of its own

Two measures, because neither is enough alone.

1. **Refuse the generated keys in a save's message.** A `CommitRequest`'s `spec.message` may not
   contain a line that begins with `Audit-ID`, `Audit-Account` or `Commit-Request` (any case, and
   any `Audit-ID-` suffix), followed by optional spaces and a colon. That is exactly what git
   accepts as one of these trailers: it matches keys without regard to case, and allows a space
   before the colon (measured on git 2.39). The rule goes in the CRD's CEL validation of
   `spec.message`, so `kubectl create` refuses it, and in `ValidateLiteralCommitMessage`, which the
   worker already runs on every message it commits. With no such line anywhere in the user's text,
   no parser can be misled, whichever divider rule it follows.
2. **Keep the generated block last, and say how to read it.** The block is always the message's last
   paragraph. `commit-messages.md` names the two ways to read it that ignore a `---` in the body:
   `git log --format='%(trailers:key=Audit-ID,valueonly)'` and
   `git interpret-trailers --parse --no-divider`. Plain `git interpret-trailers --parse` is named as
   unsafe for a commit body.

A `---` line is not refused: it is an ordinary Markdown rule, and with the keys refused, it can no
longer hide anything.

What remains is the template owner's: a custom template that renders trailer-shaped text after the
block, or weak matches as `Audit-ID` lines, brings the problem back. The docs say so. A message
cannot carry a carriage return already (the schema refuses control characters other than newline),
so a CRLF variant needs no rule of its own.

## P3: observed, and final

The records separate the two meanings the first version merged. `.Final` marks the request whose
version the commit writes; every other record of that resource is a request the window observed and
a later one replaced. For the limit set to 10 and then 20, the commit holds 20, the record of the
second request is final, and the first is observed. The default block lists both, because both were
observed for an object the commit writes, and the question a client asks ("did my request end up in
this commit's history?") has the answer yes for both. A template that wants only the final requests
filters on `.Final`.

When nothing survives, nothing records it:

| Case | What happens to the records |
| --- | --- |
| A write undone in the same window, with no save | The object is unchanged, so it is not in the commit, and its records go with it |
| Every write in a window matches Git, with no save | No commit is made, and the records are dropped |
| A save with nothing to commit, `whenNothingToCommit: CommitEmpty` | The empty commit carries the records of the requests its window observed, all non-final, and `Audit-Account` |
| A save with nothing to commit, the default `Resolve` | No commit, no records. The request's status says nothing was committed, as today |

A commit cannot record what it did not commit, and this page does not invent a record elsewhere for
it. A dropped record is logged at debug level with its audit ID and the reason, so a missing request
can still be traced in the controller's logs while they last.

## P4: completeness is stated, never inferred

The first version said an ID's absence is evidence. It is not. A write can be missing from the
`Audit-ID` lines because:

| Cause | Visible in the block as |
| --- | --- |
| The cap | `Audit-ID-Omitted` |
| A weak match | `Audit-ID-Weak` |
| Attribution found no fact | `Audit-ID-Unattributed` |
| Attribution is off | No `Audit-*` lines at all |
| The write canceled out, or matched Git | Nothing: the object is not in the commit (P3) |
| The watch skipped the version (a list after a gap) | Nothing: the reverser never observed it |
| A custom template left the block out | Nothing: the template decided |

`Audit-Account: complete` is the only line that makes a claim, and it is written only when every
observed request was matched precisely and listed. Every other case reads `partial`. A consumer
reads the line; it never infers completeness from silence.

A complete record of every request is the API server's audit log. The reverser does not keep one of
its own: under the current assumption of no restarts nothing it holds is durable, and a second copy
of the audit log would duplicate what Kubernetes keeps. Investigating a request's details means
reading the audit log by the ID the commit names.

## Ordering: the barrier is best effort

The save barrier (step 1) waits, up to 10 seconds, until every watch stream of the save's
`GitTarget` has handled the writes accepted before the save. It improves the order; it does not
guarantee it, in either direction:

- **A save can miss an earlier write**: after the 10-second bound, when the barrier cannot be placed
  (`resourceVersion`s that are not numbers), and for a deletion made just before the save, which no
  list shows.
- **A save can hold a later write**: a write accepted after the save, that reaches the worker before
  the save attaches, joins the save's window.

The product docs on #498 claim more: `UPGRADING.md` says a save "therefore holds them", and
`configuration.md` that it holds "exactly the writes made before it". Both are corrected to "waits,
up to 10 seconds, for the writes made before it", with the two directions above. The account is how
a client sees which way it went: the save's commit lists the requests it holds.

## Other review findings on #498

| Finding | Change |
| --- | --- |
| The barrier's list calls run before its 10-second timer starts, so a slow list is not bounded | The whole barrier, lists and wait, runs under one context with the deadline; the claim after it uses the parent context, so an expired barrier still attaches |
| The audit IDs a merged window event keeps are not charged to the window's retained bytes | Each record is charged when a window keeps it, and released with the event that holds it; the reference model checks the charge after every step, as it does today |
| The `liveTemplate` description promises "a line per API request" | It describes the precise, deduplicated, capped list and the count lines |
| The design page says a control-cluster request for a remote source cluster is refused | It is refused only when the `KubeProvider` serves no `CommitRequest`s; otherwise the control path leaves it to that provider's own path, which serves the requests on its own cluster. Every request that is served still shares its writes' API server |
| One negative test assertion compares a whole message with a save's bare message | It compares the part before the trailers |

## Where it lands in the code

- `git.Event.AuditIDs []string` becomes `git.Event.Requests []ObservedRequest`. `attachAuthor`
  fills one record per event from the resolution: the resolver hands on the matched fact's audit ID,
  verb, resource version and stage timestamp with the tier, or an `absent` record with none.
- `openWindow.add` merges the records as it merges the IDs today, and marks the replaced ones
  non-final.
- `buildLiveCommitMessageData` builds `.Requests`, `.Resources[].Requests` and `.Account`;
  `commitTrailers` renders the policy above.
- `ValidateLiteralCommitMessage` and the CEL rule on `CommitRequest.spec.message` refuse the
  generated keys.
- The retained-byte charge counts the records.
- The validation samples for templates gain a weak match, an unattributed write and a replaced
  write, so a template that reads the new fields is checked when the `GitTarget` is validated.

## How to test it

- **Unit**: each tier's record and its `.Precise`; the block's lines and counts for precise, weak,
  unattributed, omitted and attribution-off commits; `Audit-Account` complete only when it holds;
  `.Final` across an overwrite; records dropped when a write cancels out; the empty `CommitEmpty`
  commit's records; the charge.
- **Adversarial messages**: a save message with `Audit-ID:`, `audit-id :`, `Commit-Request:` and
  `Audit-Account:` lines is refused by the CEL rule and by `ValidateLiteralCommitMessage`; a message
  with a `---` line and no generated keys is accepted, and both readers named above return the
  generated block.
- **Reference model**: each write carries a record with a tier drawn at random; every commit's block
  is checked against the records its window kept, including the counts and `Audit-Account`.
- **e2e**: the existing save specs check `Audit-Account: complete` for attributed writes; a spec
  creates a `CommitRequest` with an `Audit-ID:` line in its message and expects the API server to
  refuse it.

## Rollout

Folded into #498, which has not shipped: the trailer keys and template fields change before any
release carries them. `commit-trailers-and-watched-saves.md` keeps step 1 and points to this page
for step 0. The `UPGRADING.md` entry describes the final keys and fields, as a net change since
0.58.0.

## Open questions

1. Do `latest` and `resource_version` count as precise?
2. Should the `CommitRequest` status of a save that resolved with nothing to commit name the
   requests its window observed, so a `Resolve` save keeps its account too?
3. Should a save whose barrier passed only at its 10-second bound say so on its `Ready` message, as
   a save cut short by another author's write does?
4. Is 100 the right cap for the `Audit-ID` lines, now that weak and unattributed requests are counted
   rather than listed?
