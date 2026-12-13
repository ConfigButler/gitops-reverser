# Design: the commit account

Status: **built** (#498). It replaces the trailer part of
[commit-trailers-and-watched-saves.md](commit-trailers-and-watched-saves.md) (step 0), whose first
version never shipped. It answers two rounds of design review of that step, and the
review findings on #498. Step 1 of that page, the save barrier, stays; this page corrects how it is
described and adds what a save reports about it.

## The contract

> GitOps Reverser records which API requests it observed for the objects a commit writes, and how
> precisely it linked each one to an object or a version. A link is evidence of association, not
> proof that the request produced the version. The account never proves it is complete. A signed
> commit authenticates the account; it does not make it complete. Investigating a request's details
> requires the source cluster's retained audit records, whose coverage and retention depend on its
> audit configuration.

Everything below follows from that. The first version of step 0 said more: it treated every matched
audit ID as the request that caused a change, and an ID missing from the trailers as evidence that a
write was missing. Neither holds.

## What the reviews found

| # | Finding | Holds? |
| --- | --- | --- |
| 1 | A weak attribution match (by name, by collection scope) is written exactly like an exact match | Yes. `ResolveAuthor` returns the matched fact's audit ID for any resolved tier |
| 2 | A save's message can carry invented `Audit-ID` lines that a parser takes for the real ones | Yes. Measured on git 2.39: with invented lines followed by `---`, `git interpret-trailers --parse` returns the invented lines and ignores the generated block. Signing does not help: the signature covers the invented lines too |
| 3 | "Collected" does not mean the write's content survived: set a limit to 10, then 20, and the commit holds 20 | Yes. The first version said an earlier write's content is in the later version, which is false for an overwrite |
| 4 | A missing ID cannot prove a missing write: no-op writes, unresolved attribution and custom templates all leave writes out | Yes |
| 5 | Even an exact match does not prove which request produced a version: a no-op `PATCH` returns the existing UID and version, and its fact replaces the original write's in the index | Yes, reproduced by the reviewer: Alice creates version `101`, a bot reapplies it unchanged, and the lookup returns `uid_version` with the bot's audit ID |
| 6 | Record identity and counting are undefined: one collection delete of ten objects is ten associations and one audit ID | Yes |
| 7 | The upstream audit log is not complete either: policy can exclude requests, backends drop events, retention removes them | Yes ([Kubernetes auditing](https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/)) |
| Order | The save barrier improves ordering; it does not guarantee it | Yes, and the product docs on #498 overclaim it in both directions |

## The data: one record per observed association

Every write a commit window collects keeps a record of the request linked to it, instead of a bare
audit ID. A template receives the records, counts derived from them, and the rendered trailer block.
The default templates render the block; a template of the `GitTarget`'s own can render anything the
records hold.

### What one record is

A record is one **association between a request and a resource the window observed**: the watch
delivered a version of the resource, and attribution linked a request to it, or found none. Its
identity is the resource's UID, the observed `resourceVersion`, and the audit ID. The rules that
follow from that:

| Case | Records |
| --- | --- |
| One request changes one object | One record |
| One `deletecollection` removes ten objects | Ten records, one per object, all with the same audit ID |
| The watch delivers the same version twice (a list after a gap repeats it) | One record: same UID, version and audit ID |
| Three writes no fact names | Three records, each with an empty audit ID |
| A client reuses one audit ID for two requests | One record per association, each with that ID: they are different resources or versions |
| A no-op write that reaches the window (it changed nothing Git holds) | One record, like any other; whether its object is in the commit decides whether the record is (see [observed and retained](#observed-and-retained)) |

Counts count records, that is associations. The trailer block names each audit ID once.

### `.Requests`, per resource and flat

`.Resources[].Requests` lists, for each resource, its records in arrival order. `.Requests` is the
same records across the whole commit, each with its `.Resource`.

| Field | What it holds |
| --- | --- |
| `.AuditID` | The linked request's audit ID. Empty when attribution found no fact. Client-supplied when the client sent an `Audit-ID` header, so not unique |
| `.Match` | The match that linked it: `uid_version`, `delete_uid`, `collection_uid`, `delete_uid_fallback`, `version_only`, `name_only`, `collection_scope`, `absent` (no fact), or `not_attempted` (attribution is off) |
| `.Strength` | The match's strength: `strong`, `weak`, or `none` when no request was linked (see [strength](#match-strength)) |
| `.Retained` | True for the record of the version the commit writes; false for one a later observation of the same resource replaced |
| `.Verb` | The linked request's verb, from its fact |
| `.ResourceVersion` | The observed version the record is about |
| `.StageTimestamp` | When the API server completed the linked request, from its fact |
| `.UID` | The resource's UID |
| `.Source` | The cluster the request was made on: the `KubeProvider` the window's writes were watched through |
| `.Resource` | The resource, on `.Requests` only, where the record stands alone |

All of it is on the watch event, the attribution fact (`queue.AuthorFact`) or the join's result
(`queue.AuthorResolution.Result`). Nothing new is read from the API server.

### Match strength

Every match has one strength, and the trailers and `.Account` group by it. Strength describes the
association; the match says what evidence it rests on.

| Match | Strength | What it found |
| --- | --- | --- |
| `uid_version` | Strong | A fact naming this object's UID at this exact version |
| `delete_uid` | Strong | The request that deleted this object's UID |
| `collection_uid` | Strong | A collection delete whose response listed this UID |
| `delete_uid_fallback` | Strong | The delete of this object's UID, through the object's last fact |
| `version_only` | Weak | A fact at this version whose UID the lookup does not verify |
| `name_only` | Weak | A fact naming the object by namespace and name alone; a name can be reused |
| `collection_scope` | Weak | A collection delete whose scope covered the object |
| `absent` | None | No fact: the record is unattributed |
| `not_attempted` | None | Attribution is off |

**What strong claims, and what it does not.** A strong match links a request to this object's exact
version, or to the deletion of its UID. The index keeps the first fact of a version, so a no-op
request that returned an existing version usually does not replace the write that made it (finding 5).
Not always: the API server emits a request's audit event when it finishes, and a no-op can finish
while the maker is still sending its response. Proving causation would need evidence the audit log does
not carry, so the account does not claim it, and no word for it (verified, certain, proven) appears in
the account.

**`delete_uid_fallback` is strong.** The join answers with it only for a removal, and only when the
object's last fact, keyed by this UID, is a delete (`FactIndex.lookupRemoval`, `isRemovalVerb`).
That is the deletion of this UID, the evidence `delete_uid` rests on, found when the sticky pointer
was evicted. It was first classed weak from its old name, `latest`; reading the guard moved it
(2026-11-30). `version_only` stays weak because the lookup does not verify the UID.

`absent` and `not_attempted` are outcomes, not strengths: both have strength none, and `.Match`
tells them apart. Only `absent` is counted, as unattributed: with attribution off nothing was
attempted.

The strengths were first called linkages (`version`, `deletion`, `weak`, `none`) with a `.Precise`
flag, then levels; they were renamed before #498 shipped (2026-11-30), so the trailer keys, the
counts and the template fields use one word per strength.

**One name per match, everywhere.** The matches were named for the index structure that answered
them (`exact`, `delete_sticky`, `deletecollection_body_uid`, `latest`, `resource_version`, `name`,
`deletecollection_scope`). Before #498 shipped (2026-11-30) they were renamed for the evidence they
rest on, in Go, in the `tier` label of `attribution_resolutions_total` and in the trailers at once:
a second vocabulary for the trailers alone was considered and rejected, because it would have put
two names on every match.

### `.Account`, derived from the records

| Field | What it holds |
| --- | --- |
| `.Observed` | The records: request and resource associations the window observed for the objects the commit writes |
| `.Strong` | Records with a strong match |
| `.Weak` | Records with a weak match |
| `.Unattributed` | Records whose match is `absent` |
| `.AllObservedStrong` | True when attribution is on and every record is strong |

The counts are computed from `.Requests`, never kept beside them, so a template's own rendering and
the default block cannot disagree. `.AllObservedStrong` is named for exactly what it states: it
says nothing about requests the reverser never observed, such as the versions a watch skips when it
lists its type again after a gap.

### `.Trailers`, the default rendering

One policy renders the records into the block the default templates end with:

```text
fix(shop): cart limit

Audit-ID-Strong: 0b7c9a2e-5c0f-4c8e-9a51-6d1f3e2b7a10 (uid_version)
Audit-ID-Strong: 5e21d0c4-8a3b-4f6e-b0d2-1c9e7f4a3b85 (delete_uid)
Audit-ID-Weak: 9d4f2b17-3e6a-4c1d-8f0b-7a2e5c9d1b34 (name_only)
Audit-Strong-Count: 2
Audit-Weak-Count: 1
Commit-Request: team-a/save-7f3a 3c9e2d1a-6f0b-4e8c-a5d7-2b1f9e8c4a60
```

The keys follow the strengths: `Audit-ID-<Strength>` lists a strength's audit IDs, and
`Audit-<Strength>-Count` counts its records.

- **`Audit-ID-Strong: <id> (<match>)`**, once for each distinct audit ID and match of a strong
  record, in the commit's resource order and arrival order within a resource. A weak match is never
  on this key (finding 1).
- **`Audit-ID-Weak: <id> (<match>)`**, the same for a weak record. See
  [a weak match is listed apart](#a-weak-match-is-listed-apart).
- **`Audit-Strong-Count`**, **`Audit-Weak-Count`** and **`Audit-Unattributed-Count`**, record counts,
  each left out when it is zero. A block with any `Audit-*` line has at least one count, so a missing
  one is zero and not a count that was not taken. They add up to every record. An ID line names a
  request once; a count counts its associations, so a collection delete of ten objects is one ID line
  and a count of ten. A block whose only count is `Audit-Strong-Count` says every observed write was
  linked strongly (finding 4).
- **`Commit-Request`**, when a save is attached, whether or not it set the message.
- **Attribution off**: no `Audit-*` lines at all, since nothing was attempted. Only `Commit-Request`
  remains.
- **A resync commit** has no block: no request is linked to it.

There is no cap on the lines. Git takes a message of 100,000 trailer lines (4.7 MB) and reads it
back in 26 ms (measured on git 2.39), so the size of the message needs no limit of its own: the
window's retained-byte budget (8 MiB by default) bounds how many records a window holds, and so how
many lines its commit can have, once the records are charged to it (see
[other findings](#other-review-findings-on-498)). A 5,000-object apply makes a long message, which
is an honest account of a large change. A limit can be added when someone asks for one.

## A weak match is listed apart

The commit's author header already rests on the same match: a commit credited by a name match names
its author on that evidence. What the trailer adds is a pointer to one specific request, and a
pointer invites more trust than a name. So a weak pointer never shares the strong key: a reader of
`Audit-ID-Strong` gets the strong links alone, and `Audit-Weak-Count` still says the account is not
all strong.

The first decision was to count a weak match and not list it. It was revised (2026-11-30): a
client that knows its own audit IDs wants to find every request the reverser linked to a commit,
and a count cannot be looked up. So each weak match is listed under its strength's key, with the match
that linked it: `Audit-ID-Weak: <id> (<match>)`.

- **The reason is readable without quoting the ID.** The match is the line's last parenthesized
  word, from a fixed set without spaces, so the ID is everything before the space and parenthesis
  that open it, whatever a client put in it: `tenant (a) save:3 (name_only)` reads back as the ID
  `tenant (a) save:3`. An ID that holds a line break is left out, as on `Audit-ID-Strong`.
- **Each reason is kept.** Lines are distinct by ID and match: one ID linked to two objects by
  `name_only` and by `collection_scope` has two lines. An ID that is strong for one object and weak
  for another is on both keys.
- **`Audit-Weak-Count` counts the records**, which also covers a weak match whose fact carried no
  audit ID.

**Strong lines carry their match too** (revised 2026-11-30). A bare strong ID dropped the difference
between a version link (`uid_version`) and a deletion link (`delete_uid`, `collection_uid`,
`delete_uid_fallback`), and two formats meant two parsing rules. One format throughout: a consumer
reads the final parenthesized word off every ID line, and both keys are distinct by ID and match.
The words are the match names themselves, the same as `.Match` and the
`attribution_resolutions_total{tier}` label.

## A save's message cannot carry a trailer of its own

Two measures, because each covers what the other cannot.

1. **Refuse the generated keys in a save's message.** A `CommitRequest`'s `spec.message` may not
   contain a line that begins with a key starting with `Audit-`, a prefix the account reserves, or
   with `Commit-Request` (any case), followed by optional spaces and a colon. That is exactly what git accepts
   as one of these trailers: it matches keys without regard to case, and allows a space before the
   colon (measured on git 2.39). The rule goes in the CRD's CEL validation of `spec.message`, so
   `kubectl create` refuses it, and in `ValidateLiteralCommitMessage`, which the worker already runs
   on every message it commits. This prevents forged results: no reader can return an invented line.
2. **Keep the generated block last, and say how to read it.** The block is always the message's last
   paragraph. `commit-messages.md` names the two readers that ignore a `---` in the body:
   `git log --format='%(trailers:key=Audit-ID-Strong,valueonly)'` and
   `git interpret-trailers --parse --no-divider`. This prevents hidden results: plain
   `git interpret-trailers --parse` stops at a `---` line and returns nothing of the generated
   block, so the docs name it as unsuitable for a commit body.

A `---` line is not refused: it is an ordinary Markdown rule. A custom template that renders
trailer-shaped text after the block, or weak matches on the strong key, brings the problem back;
that is the template owner's choice, and the docs say so. A message cannot carry a carriage return
already (the schema refuses control characters other than newline), so a CRLF variant needs no rule
of its own.

## Observed and retained

`.Retained` marks the record of the version the commit writes; every other record of that resource
is an observation a later one replaced. For the limit set to 10 and then 20, the commit holds 20,
the second record is retained, and the first is observed. The default block lists both IDs, because
both were linked to an object the commit writes, and the question a client asks ("did my request
end up in this commit's history?") has the answer yes for both. A template that wants only the
retained records filters on `.Retained`.

When nothing survives, nothing records it:

| Case | What happens to the records |
| --- | --- |
| A write undone in the same window, with no save | The object is unchanged, so it is not in the commit, and its records go with it |
| Every write in a window matches Git, with no save | No commit is made, and the records are dropped |
| A save with nothing to commit, `whenNothingToCommit: CommitEmpty` | The empty commit carries the records of its window, none retained, and the counts |
| A save with nothing to commit, the default `Resolve` | No commit, no records. The request's status says nothing was committed, as today |

A commit cannot record what it did not commit. A dropped record is logged at debug level with its
audit ID and the reason, so a request can still be traced in the controller's logs while they last.
A save that resolves with nothing to commit could keep its records in its status as a diagnostic;
that needs its own bound (a `CommitRequest` is an object in etcd) and follows separately.

## Completeness is stated, never inferred

An ID's absence proves nothing. A write can be missing from the `Audit-ID-Strong` lines because:

| Cause | Visible in the block as |
| --- | --- |
| A weak match | `Audit-ID-Weak` and `Audit-Weak-Count` |
| Attribution found no fact | `Audit-Unattributed-Count` |
| Attribution is off | No `Audit-*` lines at all |
| The write canceled out, or matched Git | Nothing: the object is not in the commit |
| The watch skipped the version (a list after a gap) | Nothing: the reverser never observed it |
| A custom template left the block out | Nothing: the template decided |

The counts are the only lines that make a claim, and the claim is narrow: weak and unattributed
counts of zero say every association the reverser observed for the commit's objects was linked
strongly. A consumer reads the counts, where a missing one is zero beside another `Audit-*` line; it
never infers completeness from a commit with no `Audit-*` line at all.

A summary line, `Audit-Matched: all` or `partial`, was dropped before #498 shipped (2026-11-30):
`partial` read the same for a write with no request and for a weak match, which is missing
attribution and weaker evidence, two different things. The counts already say which.

The reverser keeps no complete record of its own: under the current assumption of no restarts
nothing it holds is durable, and the source cluster's audit records are where a request's details
live, as far as that cluster's audit policy and retention keep them.

## Ordering: the barrier is best effort

The save barrier (step 1) waits, up to 10 seconds, until every watch stream of the save's
`GitTarget` has handled the writes accepted before the save. It improves the order; it does not
guarantee it, in either direction:

- **A save can miss an earlier write**: after the 10-second bound, and when the barrier cannot be
  established (`resourceVersion`s that are not numbers, a list that fails). A deletion made just
  before the save of an object the stream holds is no longer one of them: no list shows it, but the
  stream still holds the object, and the barrier waits for that removal
  ([deletions](commit-trailers-and-watched-saves.md#the-barrier)). An editor that stages deletes
  of objects Git holds, and saves right after them, gets the deletes in the save's commit. An object
  created and deleted before the save, both before the stream handled either, was never held, so
  nothing waits for it; Git never held it, and the two events leave Git as it was.
  An object written before the save and again after it is waited for at its earlier write: the
  barrier lists each collection as it stood at the save's `resourceVersion`. A collection that
  refuses that list is listed as it is now, and there the earlier write can arrive after the attach
  ([assumptions](save-barrier.md#assumptions)).
- **A save can hold a later write**: a write accepted after the save, that reaches the worker before
  the save attaches, joins the save's window. The barrier does not wait for a later write, a deletion
  included: the list at the save still shows an object deleted after it. A collection that refuses
  that list is the exception: there, a deletion after the save but before the list is waited for.

**The save says when it did not wait.** When the barrier timed out, or could not be established,
the request's `Ready` message says so, and keeps saying it through its final status: "attached before
every watch stream had caught up (timed out after 10s)", or "attached without waiting for earlier
writes: the barrier could not be established", followed by the reason. A request that then commits stays
`Ready=True`; the message is the account of how it attached, never a failure.

The product docs on #498 claim more: `UPGRADING.md` says a save "therefore holds them", and
`configuration.md` that it holds "exactly the writes made before it". Both are corrected to "waits,
up to 10 seconds, for the writes made before it", with the two directions above.

## Other review findings on #498

| Finding | Change |
| --- | --- |
| The barrier's list calls run before its 10-second timer starts, so a slow list is not bounded | The whole barrier, lists and wait, runs under one context with the deadline; the claim after it uses the parent context, so an expired barrier still attaches |
| The audit IDs a merged window event keeps are not charged to the window's retained bytes | Each record is charged when a window keeps it, and released with the event that holds it; a client-supplied audit ID is charged at its full length. The reference model checks the charge after every step, as it does today |
| The `liveTemplate` description promises "a line per API request" | It describes the strong and weak ID lists, each ID once, and the count lines |
| The design page says a control-cluster request for a remote source cluster is refused | It is refused only when the `KubeProvider` serves no `CommitRequest`s; otherwise the control path leaves it to that provider's own path, which serves the requests on its own cluster. Every request that is served still shares its writes' API server |
| One negative test assertion compares a whole message with a save's bare message | It compares the part before the trailers |

## Where it lands in the code

- `git.Event.AuditIDs []string` becomes `git.Event.Requests []ObservedRequest`. `attachAuthor`
  fills one record per event from the resolution: the resolver hands on the matched fact's audit ID,
  verb and stage timestamp with the tier; the event adds the UID, the version and the source.
- `openWindow.add` appends the new event's record to the records of the event it replaces, skips a
  record with the same UID, version and audit ID, and marks the replaced ones not retained.
- `buildLiveCommitMessageData` builds `.Requests`, `.Resources[].Requests` and `.Account`;
  `commitTrailers` renders the policy above, without a cap.
- `ValidateLiteralCommitMessage` and the CEL rule on `CommitRequest.spec.message` refuse the
  generated keys.
- The retained-byte charge counts the records.
- `commitRequestCore.awaitEarlierWrites` runs under one deadline and returns how it ended (waited,
  timed out, could not be established), which the request's status carries.
- The validation samples for templates gain a weak match, a deletion, an unattributed write and a
  replaced write, so a template that reads the new fields is checked when the `GitTarget` is
  validated.

### As built

The code follows the list above, with these shapes:

- `.Requests`, `.Account` and `.Trailers` are methods of the template data, and `.Strength` a
  method of a record, so nothing derived is ever stored beside the records. A template
  reads them as fields.
- A window's records of a repeated observation are one: the held record takes the later one's
  `.Retained`, so the version the commit writes stays retained.
- A commit with no records at all (a save whose window no watched write reached) has no `Audit-*`
  lines, as with attribution off: nothing was observed.
- A save keeps an object its window left unchanged (it decides every object it captured), and the
  records of that object are kept with `.Retained` false: the commit writes no version of it. The
  `CommitEmpty` commit is the case where that holds for every object.
- The barrier's note is kept in the controller's memory, by request, until the request finishes:
  under the no-restarts assumption a restarted controller has lost the attach too.

## How to test it

- **Unit**: each match's record and `.Strength`; record identity for a collection delete of
  several objects, a repeated observation, several unattributed writes and a reused audit ID; the
  block's lines and counts for strong, weak, unattributed and attribution-off commits;
  `.AllObservedStrong` only when it holds; `.Retained` across an overwrite; a no-op `PATCH` after a
  create, whose record links strongly without claiming to have made the version; records dropped
  when a write cancels out; the empty `CommitEmpty` commit's records; the charge, with a long
  client-supplied ID.
- **Adversarial messages**: a save message with `Audit-ID:`, `audit-id :`, `Audit-Strong-Count:`,
  `Commit-Request:` and `Audit-Matched:` lines is refused by the CEL rule and by `ValidateLiteralCommitMessage`; a message
  with a `---` line and no generated keys is accepted, and both documented readers return the
  generated block.
- **Barrier**: a timeout and a barrier that cannot be established each leave their message on
  `Ready`, through to a `Committed` request; a slow list is bounded by the same deadline.
- **Reference model**: each write carries a record with a match drawn at random; every commit's block
  is checked against the records its window kept, including the counts.
- **e2e**: the existing save specs check that every attributed write is strong (weak and
  unattributed counts of zero); a spec creates a
  `CommitRequest` with an `Audit-ID:` line in its message and expects the API server to refuse it.

## Rollout

Folded into #498, which has not shipped: the trailer keys and template fields change before any
release carries them. `commit-trailers-and-watched-saves.md` keeps step 1 and points to this page
for step 0. The `UPGRADING.md` entry describes the final keys and fields, as a net change since
0.58.0.

## Decided

- **No cap on the trailer lines** (2026-11-30): the window's retained-byte budget is the bound. A
  limit is added when someone asks for one.
- **One word per strength** (2026-11-30): strengths Strong and Weak; `Audit-ID-<Strength>` lists
  a strength's IDs as `<id> (<match>)`, and `Audit-<Strength>-Count` counts its records, with
  `Audit-Unattributed-Count` beside them, a count of zero left out (revised 2026-12-10). `.Strength` and
  `.Account.Strong` use the same words. A save's message may not carry any `Audit-` key.
- **Every ID line names its match** (revised 2026-11-30, from weak lines only), in the match names
  `.Match` and the metrics use. Both keys are distinct by ID and match.
- **No `Audit-Matched` line** (2026-11-30): the counts say it without folding a weak match into the
  same `partial` as a missing one. `.AllObservedStrong` keeps the summary for templates.
- **Matches are named for their evidence, one name everywhere** (2026-11-30): `uid_version`,
  `delete_uid`, `collection_uid`, `delete_uid_fallback`, `version_only`, `name_only`,
  `collection_scope`, in Go, the `tier` metric label, `.Match` and the trailers.
- **`delete_uid_fallback` is strong, `version_only` weak** (2026-11-30): `delete_uid_fallback`
  answers only a removal, with a delete fact keyed by this UID.
- **A barrier that timed out or could not be established is reported on `Ready`**, through to the
  final status, without making a committed save fail.

## Open questions

1. Should a save that resolves with nothing to commit keep its records in its status, as a bounded
   diagnostic that expires with the request? It needs its own design for the bound, and can follow
   #498.
