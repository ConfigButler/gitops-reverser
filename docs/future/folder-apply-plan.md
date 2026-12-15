# Plan: folder-apply, an applier in a process of its own

Status: **plan; steps 0 to 4 built.** The nine decisions were taken as recommended on 2026-12-14. The spike
(step 2) is built in [`internal/folderapply`](../../internal/folderapply/applier.go) and passed its
gate; [what the spike measured](#what-the-spike-measured) holds its results, and the design below
is updated to them. The operator asks the applier and reads its report, and the chart installs it when
asked to. It is not for production yet: [what is left](#what-is-left-before-a-release) lists why.
Written against `main` after #554
and #556: audit decides who wrote a version, pushes are held while an apply runs, and the
render-fidelity gate is gone.

A third kind of applier beside Flux and Argo CD: GitOps Reverser's own. It applies a plain or
kustomize folder to a cluster with server-side apply, at the commit the branch worker names. It runs
as its own Deployment, not inside the operator, and is called
[folder-apply](decision-applier-name.md). Each folder it applies is a `FolderApplier`. The operator asks
it through a third applier claim kind, the `FolderApplyClaim`, over HTTP, and the applier reports what it
will do and what it did.
[How the operator and its applier talk](folder-apply-protocol.md) walks through the protocol with
diagrams.

## Conclusion

- **Its own process, in its own Deployment.** The operator holds the Git write credentials; the
  applier holds the identity that writes the cluster and, where used, the SOPS keys. Neither holds
  both. A subprocess in the operator's pod would share its ServiceAccount and filesystem, so it
  would separate crashes but not credentials ([where it runs](#where-it-runs)).
- **Asked through a `FolderApplyClaim`, and answered with a report.** The operator asks over HTTP; the
  applier answers with a report: each object's plan, then each write's `uid` and `resourceVersion`
  as the API server answers it ([the protocol](#the-folderapplyclaim-with-a-report)). The kind is for
  this applier only; a kind for other tools can come back if a second implementation of the
  protocol ever exists.
- **The report is the gain.** With each write's version in hand, the branch worker tells the
  applier's writes from edits without an audit fact. Applying back then works on a cluster that
  sends no audit events, which [what-we-do-not-do.md](../what-we-do-not-do.md) declines today.
  Applying the exact commit through our own render also removes artifact freshness, suspend and
  resume ownership, and render differences.
- **It says what it will do and what it did, and it is not a Flux clone.** Before an apply, a
  server-side dry run of every object and every prune; after it, every write and delete. It applies
  one folder at one commit when asked, and nothing else: no sources, no interval, no Helm, no
  `dependsOn`, no notifications ([what it will do, and what it
  did](#what-it-will-do-and-what-it-did)).
- **Built from our code, not a binary we call.** The same repository and Go module as the operator,
  as its own binary and image: the graph's kustomize render, Flux's `fluxcd/pkg/ssa` for the apply,
  and Flux's decryptor, ported, for SOPS. [Why not `kubectl`](#why-not-run-kubectl-or-kustomize) is
  about `kubectl`, not about a separate process.
- **That gain holds only if no write of the applier's can become an edit.** A write can land while
  its answer is lost, a report can break off, an event can arrive late, and either process can die
  mid-apply. The plan treats each as a protocol question ([unknown
  outcomes](#a-write-whose-answer-is-lost), [recovery](#recovery-after-a-crash)), and the spike
  injects each before the applier is built.
- **Encrypted folders are read the Flux way, in the applier's pod only.** A folder Flux can
  decrypt, the applier decrypts, with the same Secret. The operator never reads a private key
  ([encrypted files](#encrypted-files)).
- **Speed comes from sending fewer requests, not from Flux's apply.** Applied the way
  kustomize-controller applies (a read, a dry run and a write per object), 75 changed `ConfigMap`s
  take the same 225 requests as Flux, so wherever requests are limited, by the API server or by the
  client itself, nothing is gained. The applier reads the metadata of each kind once and sends the writes side
  by side with no dry run: 76 requests, and every injected failure is still classified exactly
  ([what the spike measured](#what-the-spike-measured)).
- **The price is that GitOps Reverser's product deploys.** A ground rule narrows, prune is our code,
  and there is a second Deployment and a protocol to keep, and a third applier to maintain. Write
  access and keys leave the operator, which is what the separate process is for.
- **Next: make a failed apply visible, and answer the one kind a retry can fix.** The claim, the
  report and the applier are built (steps 0 to 4). What follows is a metric that says why an apply
  failed, one retry that takes an object over ([step 5](#steps)), and then prune, recovery and
  decryption.

## What the spike measured

Built in [`internal/folderapply`](../../internal/folderapply/applier.go): the applier, the
operator's side of the report ([`judge`](../../internal/folderapply/judge/judge.go)) and the protocol
both import ([`protocol`](../../internal/folderapply/protocol/protocol.go)), held to the cases
below against a real API server (envtest), each case under both ways of sending a folder.

### Facts the design rests on

Each is pinned by a test in
[`apiserver_facts_test.go`](../../internal/folderapply/apiserver_facts_test.go):

- **Server-side apply honors `metadata.resourceVersion` as a precondition.** An apply at a version
  the object has moved past is refused with a conflict. So a write of the applier's that lands is
  the first version after the one it read, and the `(uid, resourceVersion)` set is exact.
- **A dry run answers with the version it read, and stores nothing.**
- **An apply that changes nothing makes no version**, and the watch delivers nothing for it. Its
  answer carries the version it was sent at, which is how the applier leaves it out of the set.

### Speed, and why the request count decides it

75 `ConfigMap`s, every one changed each round, on the e2e k3d cluster, with kustomize-controller's
client defaults for both (50 requests a second, a burst of 300, 4 dry runs at once), the median of
five rounds, each ending when every changed object was seen in a watch. Requests are the API
server's own count (`apiserver_request_total`).
[`speed_test.go`](../../internal/folderapply/speed_test.go) runs it against any cluster with Flux.

| | Time | Requests |
| --- | --- | --- |
| Flux, source already fetched | 424 ms | 225: 75 reads, 75 dry runs, 75 writes |
| folder-apply, staged (as kustomize-controller applies) | 215 ms | 225, the same |
| folder-apply, lean (one list per kind and namespace, no dry run) | 175 ms | 76: 1 list, 75 writes |

The lean row was measured with the writes sent one at a time and a whole list; both have changed
since, as the two tables below measure.

- **Flux's time leaves out what GitOps Reverser adds around it today**: the source fetch, the
  artifact, resume and suspend. The real gap is wider than the table.
- **Where requests are limited, the request count is the time.** 225 requests at 5 a second is the 45
  seconds an adopter sees for 75 `ConfigMap`s on kcp. That limit is the client's, not kcp's: Flux sets no
  rate on a client it makes from a kubeconfig, so the client gets client-go's default of 5 a second. The
  adopter measured the same requests without it at 0.12 seconds instead of 28. kcp with folder-apply was
  not measured.
- **A client's burst drains.** Rounds sent back to back took 4.5 seconds each, staged: 225 requests
  at 50 a second once the burst of 300 is spent. The applier needs its own rate settings, sized to
  the cluster it applies to.
- **The applier sends lean.** A dry run before each write buys only its plan event, and a write
  that changes nothing is harmless. The dry runs stay where they are the point: plan mode.

**The read is metadata only.** A whole list carries every object of the kind in the namespace,
and of a cluster-scoped kind every object in the cluster. A write needs only an object's version,
`uid` and deletion, so the lean read lists metadata (`PartialObjectMetadataList`), and reads a kind
and namespace the stage holds one object of with a get of that object: one request either way.
Measured against envtest in [`read_test.go`](../../internal/folderapply/read_test.go):

| Stage | Whole list | Metadata list | The lean read |
| --- | --- | --- | --- |
| One CRD, in a cluster that holds 41 | 477 KB | 30 KB | 788 bytes (a get) |
| 75 `ConfigMap`s, beside 20 of 32 KB the folder does not hold | 706 KB | 25 KB | 25 KB (the metadata list) |

A metadata list still carries each object's `managedFields` and annotations. The price of reading
metadata: a lean `write` event names no changed paths, since the applier never saw the whole object
before it. Plan mode, which dry-runs, still names them.

**The writes of a stage go side by side.** The API server is rarely on the applier's machine, and
each request pays the round trip. 75 changed `ConfigMap`s with kustomize-controller's client rate,
a delay added to every request, from the request to the run's end
([`latency_test.go`](../../internal/folderapply/latency_test.go)):

| Added per request | Staged, 4 dry runs at once | Lean, 1 write at a time | Lean, 4 at once | Lean, 16 at once |
| --- | --- | --- | --- | --- |
| none | 141 ms | 115 ms | 36 ms | 24 ms |
| 5 ms | 756 ms | 515 ms | 149 ms | 54 ms |
| 20 ms | 2.7 s | 1.8 s | 464 ms | 147 ms |
| 50 ms | 5.9 s | 4.0 s | 1.1 s | 327 ms |

The applier sends four at once by default, kustomize-controller's `--concurrent-ssa`. After the
first failure it starts no further write, and it cancels none in flight: a canceled write is a
write whose answer is lost. On a throttled API server the request count still decides, whatever
the concurrency.

### How each failure is decided

Every case runs under both strategies, in
[`scenarios_test.go`](../../internal/folderapply/scenarios_test.go):

| Case | Decided by |
| --- | --- |
| An edit lands between the read and the write | The precondition: a conflict, a read, the write again. The edit is an edit |
| A write lands and its answer is lost | A read finds the object moved: `unknown`. The content rule: the first version after the one read that carries every expected value |
| An edit right after a lost write, to a field the folder sets or not | The content rule takes the first match; the later version is an edit |
| An edit that sets the commit's values, read by the applier, then its write lost | Only a version after the one read can be the write: the edit is an edit |
| Someone else's write lands in place of a lost one | It lacks the expected values: an edit |
| A write fails before it leaves | A read finds the object where it was: sent again, nothing unknown |
| One write refused mid-folder | The run fails, the writes before it are reported, nothing is pruned, the inventory keeps the superset |
| The report breaks off, the applier carries on | Describe, then `runs/{id}`: every write is decided from the record |
| The applier dies after a write lands, before its answer | The plan stored before the write, then the content rule for what it planned |
| The watch lags the report | The set keeps each answer until its event arrives |
| Both die, and an edit is made while they are down, a container's image included | Recovery without force drops every field another manager owns with another value, and applies the rest |
| A crash after the superset is stored, or between two deletes | The next apply prunes what is left |
| A prune's deletion reaches the watch before its plan line | A deletion during an attempt is held until the report says, whatever object it is of |
| A delete of a prune refused | The run fails; the inventory keeps the refused object and those not tried, each once |
| A pruned object held by a finalizer, then brought back | The delete is accepted and the prune done; bringing it back is refused until it is gone |
| A Secret | Expected values are HMACs keyed by the request; no value, unkeyed hash or key reaches the report or the stored plan |
| An attempt ends with an object undecided, and the next one begins | The object stays held with what it held; the next attempt plans the earlier commit for its expected values and decides it |
| Two attempts in a row lose the answer to a write of one object | Each lost write is the first version after the one it was sent at that carries its own values |
| Both die, someone edits while they are down, and the recovery's write is lost or the applier dies once it lands | The recovery's dry runs drop the conflicting fields as its writes do; the write is judged by the fields it sent |
| The applier dies while a stage's writes are in flight together | Each one that landed is decided from the stored plan, by content |
| An edit lands between the read and the write, then the applier dies once its write sent again lands | The write sent again is planned again, and that plan stored before it is sent: the edit, there before it, stays an edit |
| An edit after a recovery's plan takes a field, then the recovery's write is lost | The write drops the field and is planned again as sent: it is judged by the fields it sent |
| An object is deleted, held by a finalizer, between the read and the write | The read after the conflict finds it terminating: the write is refused |
| The report breaks off and the run is still going, or the applier does not answer, when the wait ends | Its objects stay held, and no next request is sent until the run's end is confirmed |
| The applier cannot read its stored state when a run starts | No run starts and nothing is stored: the inventory and plan stay as they were, and the worker asks again |
| The applier cannot store a run's end | Describe answers the end the report said, and stores it as soon as the store takes it. Should the applier die first, the run is `Interrupted` and asked again |

The one limit accepted, and pinned by its own test: a write that never lands while someone else's
lands in its place carrying exactly the commit's values is taken for the applier's write. Only that
edit's changes to fields the folder does not set are missed, until the object's next mirror.

### Rules the spike added

Each was a case that failed first:

- **Hold from the start of the attempt, not from the plan line.** The report and the watch are
  separate connections, and a write's event can overtake the line that announced it. The operator
  passes the objects of the commit's build, which its graph already knows, when it asks.
- **Only a version after the one read can be the lost write.** An edit the applier read can carry
  every expected value (someone applied the commit's file by hand); it was there before the write.
- **Hold a deletion during an attempt, whatever object it is of.** A prune deletes objects the
  build no longer holds, so holding the build's objects does not cover it.
- **Store the plan before any write it announces.** Otherwise a crash loses the expected values of
  writes that landed. One status write per stage.
- **Compare the fields the applier owns, list items by key.** Expected values are the leaf fields
  the applier's field manager owns in a dry run's `managedFields`, with their values, named as
  server-side apply names them (`k:{"name":"web"}`). Comparing whole lists judged the applier's
  write an edit when a sidecar was added right after it. A `Secret`'s `stringData` is expected
  under `data`.
- **Expected values for a write sent with no dry run come later.** After a lost answer the applier
  dry-runs the write again; after a crash the operator asks for a plan of the same commit. Until
  then the object stays held, never mirrored by default.
- **Recovery drops conflicts by owned fields**, read from the live object's `managedFields`, so an
  edit inside a list item is kept, not a refused recovery.
- **Never write an object that is terminating.** The API server takes the write, and it is lost
  with the object when its finalizers are done.
- **Settle a gone object only once its deletion is delivered.**
- **Store a long expected value as its hash.** 75 `ConfigMap`s of 4 KB stored a 340 KB plan.
- **Key every hash with the request.** A SHA-256 of a short value (a PIN, a word) is found by
  trying them all. Each request carries a random key (`expectKey`, 32 bytes) the operator makes and
  keeps; the applier hashes with it (HMAC-SHA256, over the field and the value) and never stores it.
  The report and the stored plan then let no one check a guess.
- **An attempt does not wipe what an earlier one left undecided.** An object still unknown when the
  attempt ends (its read failed, its plan did not come, or the watch had not delivered the version
  read) stays held into the next attempt with every version it held. Each unknown write keeps its
  own request, key and version read, and the content rule takes each as the first match after the
  version it was sent at.
- **A recovery expects only the fields it sends.** A forced dry run sets the folder's value on a
  field the recovery then drops, so the version the recovery made, which keeps the edit, looked like
  an edit. The recovery's dry runs are sent without force and drop conflicts as its writes do; a
  lost write is dry-run again exactly as it was sent; a plan the operator asks for after a crash
  says which mode it plans (`planOf`).
- **Never cancel a write in flight.** The writes of a stage go side by side; a failure stops new
  ones and waits for those in flight.
- **Plan a write again before sending it changed.** A write sent again at a version read after a
  conflict, or without fields dropped on one, gets a plan event of its own, stored before it is sent:
  the version it is sent at and, for a run with dry runs, a dry run of it as sent. A plan that still
  named the first version read made the edit in between the applier's, and its write an edit.
- **Settle only once the run's end is confirmed.** While describe says the run is going, or the
  applier does not answer, any of its objects can still be written. Reading one and deciding it
  then judged a later write an edit. The dispatcher keeps them held, and follows that run to its
  end before it sends another request.
- **Check for termination after every read**, not only before the first send: a conflict's read
  can find the object deleted since.
- **Store nothing when the stored state could not be read.** Saving the empty state in its place
  erased the inventory, and with it what the next apply prunes.

### Sizes

The `FolderApplier`'s status holds the inventory and the stored plan, within the API server's limit
on one object, about 1.5 MB ([`size_test.go`](../../internal/folderapply/size_test.go)):

| | Per object |
| --- | --- |
| Inventory | about 137 bytes |
| Stored plan, lean | about 135 bytes |
| Stored plan, staged, values over 64 bytes hashed | about 460 bytes; 520 with 4 KB values |

That is about 5,000 objects per `FolderApplier`, lean. Decryption is the binary's cost: the `sops`
packages kustomize-controller's decryptor imports, every key provider included, add about 39 MB to
a Go binary, against 77 MB for the operator's today. It belongs in the applier's image only.

### Not settled

- **kcp was not measured**, only derived from the request counts.
- **The decryptor is not ported.** kustomize-controller does not check the SOPS message
  authentication code by default ("arbitrary data gets injected into most resources, causing the
  integrity check to fail"), so a transformer over an encrypted document decrypts there; the port
  does the same.
- **A create whose answer is lost, deleted again before the operator reads it**, is decided at
  once: the operator cannot tell it existed.
- **The applier still needs `list` on each kind it applies** with more than one object in a
  namespace, and `get` on the rest. A metadata list is no narrower a grant than a whole one.
- **An operator restart loses the request keys.** Settled on the operator's side: the attempt it
  resumes drops every expected value held as a hash, and a plan of the same commit, made with a new
  key, gives them, as it does for a lean run.

## Decisions to make first

Each changes what gets built. The recommendation is first; all nine were taken as recommended on
2026-12-14.

1. **The ground rule.** [architecture.md](../architecture.md) says "GitOps Reverser writes Git;
   Flux or Argo CD deploys", and fixing the cluster has been Flux's and Argo CD's job alone. The
   proposal narrows the rule instead of dropping it: *the operator never deploys and never works
   out what an object should be; an applier applies a commit when asked, and GitOps Reverser ships
   one, a separate component asked like any other.* If the rule must stay as written, stop here.
2. **Where it runs.** Recommended: its own Deployment and ServiceAccount, from an image of its own,
   installed by the same chart and off by default ([where it runs](#where-it-runs)).
3. **How the applier gets the commit.** Recommended: the request carries the files the build reads,
   taken from the commit the worker published. The applier then holds no Git credential, and builds
   exactly what the graph built. The alternative, fetching the commit by hash with a read-only
   credential, lets the applier finish an apply after its own restart, as Flux does. It costs a
   second credential per repository and breaks a rule apply-trigger.md settled: a retry is a
   decision, so only the worker makes one.
4. **Whose credentials an apply uses.** Recommended: the applier's own ServiceAccount, granted per
   installation through an opt-in `ClusterRole`. A `FolderApplier` may instead name a
   `ServiceAccount` to impersonate, or a kubeconfig `Secret` (for kcp, or another cluster). The
   operator needs no write access to any cluster it applies to.
5. **Encrypted files.** Recommended: decrypt SOPS as kustomize-controller does, with the same
   `spec.decryption` field, the same Secret layout and the same document shapes, starting with
   age, in the applier's pod only. The installation consents by granting the applier's
   ServiceAccount read access to a key Secret; the operator's ServiceAccount never gets it. See
   [encrypted files](#encrypted-files). The alternative, refusing every encrypted folder, keeps
   most folders written for Flux out of reach.
6. **A crash in the middle of an apply.** Recommended: the applier runs a request to its end even
   when the operator dies, and records the outcome; the operator follows that record when it
   starts, as it follows a Flux operation. When the applier dies, its report breaks off and the
   worker decides again. Only when both die is the folder left half applied; then the operator asks
   again, without force, before its snapshots ([recovery](#recovery-after-a-crash)).
7. **What prune may delete.** Recommended for the first version: everything that left the folder,
   except `Namespace`s and `CustomResourceDefinition`s, which are reported as left behind; and
   nothing at all when the build holds no object while the inventory does. Deleting a `Namespace`
   deletes every object in it, and deleting a CRD deletes every custom resource of that type in the
   cluster, so either reaches objects the folder never held. Flux and `kubectl` both delete them.
8. **The names.** Decided: the product is [folder-apply](decision-applier-name.md). `FolderApplyClaim`
   is on the operator's side (which `FolderApplier` to ask), and `FolderApplier` on the
   applier's (the folder, the identity, prune, decryption), as a `FluxClaim` holds a `Kustomization`
   and an `ArgoCDClaim` an `Application`. A `GitTarget` names a `FolderApplyClaim` in
   `spec.applierClaimRef`, which keeps its name, with the kind added to its enum. The operator then
   knows only the protocol, and the applier only folders.
9. **Where the code lives.** Recommended: in this repository, as its own binary and image, released
   with the operator, behind import rules that keep it separable. It moves to a repository of its
   own when it has users without the operator, or a stable protocol with a second implementation
   ([where the code lives](#where-the-code-lives)).

## Where it runs

Its own Deployment, because that is the only option that separates credentials. A subprocess in
the operator's pod runs with the pod's ServiceAccount and sees its filesystem, Git credentials
included, so it isolates crashes and nothing more. apply-trigger.md already refused an in-process
plugin for the same reason: it "would run with every credential the operator holds".

| | Inside the operator | A subprocess in its pod | Its own Deployment |
| --- | --- | --- | --- |
| Git write credentials and cluster write access | One process | One pod, one ServiceAccount | Separate pods and ServiceAccounts |
| SOPS keys | In the process that pushes | Readable by the operator's ServiceAccount | Readable only by the applier's |
| A crash or running out of memory | Takes the operator down | Takes the child down | Takes the applier down |
| The operator restarts mid-apply | The apply dies with it | The apply dies with the pod | The apply finishes |
| The render | The graph's | The graph's, same binary | The graph's, same Go module |
| What it adds | Nothing to run | A child to supervise | A Deployment, a Service and a protocol |

Operator and applier come from one release and one chart, so they upgrade together. The protocol
still carries a version, since a rollout runs an old operator beside a new applier for a while.

## Where the code lives

In this repository, as its own binary and image, for as long as the protocol is still changing.

| | This repository | A repository of its own |
| --- | --- | --- |
| One render | Free: one Go module, one kustomize version | A promise kept by hand; the render sits under `internal/` and would first have to become a public package |
| A protocol change | One pull request changes both sides, and one e2e run proves them together | Two pull requests in step, and a compatibility matrix |
| The e2e that proves the design (lost answers, restarts, applying back) | One suite, as today | Needs both repositories' builds in one cluster |
| Releases | One version, one chart, no skew to support | Independent releases, and every pairing of versions to support |
| CI and release work | One more image job, as `publish-analyzer` already publishes manifest-analyzer | A second copy of the CI, the e2e cluster, release-please, signing and chart publishing |
| Identity | A component of GitOps Reverser | A product of its own, like krm-foyer or settings-image |

The right-hand column wins only on identity, and that is worth something only once the applier is
used without the operator. Until then it is a component, and its first version does not aim at
standalone use ([what it will do, and what it did](#what-it-will-do-and-what-it-did)).

**Its own binary and image, not a second command in the operator's.** The Go linker keeps what a
binary imports, so `cmd/folder-apply` carries the apply, prune and decryption code and the
`getsops/sops/v3` library with its AWS, GCP, Azure and Vault clients, and the operator's binary
carries none of it. The operator's image keeps its size and its scan surface, and the decryptor is
absent from it rather than unused. The price is one more image to build, scan, sign and publish.

**Separable from the first commit.** So that moving it later is a copy, not a refactor:

- The protocol's types (the request, the describe answer, the report events) live in one package
  that both sides import and that nothing else in the operator does.
- The applier's code imports only that package, the kustomize render, and the API types. A
  `depguard` rule in `.golangci.yml` forbids it from importing `internal/git`, `internal/watch` or
  the controllers, and forbids the operator's code from importing the applier's.
- `FolderApplier` is in the same API group, `configbutler.ai`, and stays in it when the code moves
  ([the name](decision-applier-name.md#where-the-code-lives)).

**When to move it.** When the applier has users that run it without the operator, when the
protocol is stable and a second implementation exists, or when its releases need a cadence of
their own. Any one of these is a reason; none is in sight before the spike.

## The `FolderApplyClaim`, with a report

The operator POSTs the request (the commit, the reason, the files the build reads), with its
ServiceAccount token, and the applier answers with a report.

- **Describe.** A `GET` answers what the applier applies (repository, branch, path), whether it
  reports, the public recipients of its keys, and its last operation. The operator's binding check
  (every `GitTarget` naming it writes that branch, inside that path) needs it, as a claim reads a
  `Kustomization`'s `spec.path`; so do the write path's recipients, a broken report and a restart.
  A `FolderApplyClaim` whose applier does not answer it is not `Configured`.
- **The report.** A reporting applier answers `200` with a stream, one JSON line per event:

  | Event | Carries |
  | --- | --- |
  | `plan` | Per object: the action (`create`, `update`, `unchanged`, `prune`, or `skip` with a reason), the `resourceVersion` it read, and the field paths the dry run changes. No values for an encrypted object |
  | `write` | Per object: `uid`, the `resourceVersion` read, and the one the API server answered |
  | `unknown` | An object whose write got no answer, with the version read ([a write whose answer is lost](#a-write-whose-answer-is-lost)) |
  | `delete` | Per pruned object: `uid`, and whether the delete was accepted or the object is gone |
  | `end` | `Succeeded` or `Failed`, with the reason |

  The stream is the fast path, not the record. The applier also records each run, kept in memory
  for its last runs and in its status within the size limit, and serves it at
  `GET {url}/runs/{id}`, so a stream that breaks off is resolved from that record
  ([a report that does not arrive](#a-report-that-does-not-arrive)).
- **Plan only.** The same request with `"mode": "plan"` runs the dry run, sends the `plan` events,
  and writes nothing.
- **The files.** A request to our applier carries the files its build reads
  ([decision 3](#decisions-to-make-first)), with a size cap.

**Who may call, and who answers, is Kubernetes' business.** The operator presents a projected
ServiceAccount token whose audience is the applier; the applier checks it with a `TokenReview` and
asks a `SubjectAccessReview` whether that identity may `apply`, `plan` or `describe` this
`FolderApplier`, custom verbs on `folderappliers` that a `Role` grants. That is what
controller-runtime's `filters.WithAuthenticationAndAuthorization` already does for the operator's
metrics endpoint. No secret is shared. The applier answers over TLS with a certificate the chart's
cert-manager Issuer mints, as it does for metrics and the audit receiver, so a forged report, which
would make an edit look like the applier's write, means breaking TLS. A `TokenReview` checks tokens
from its own cluster only, so the operator and the applier run in the same cluster. There is no second
way to authenticate (decided 2026-12-15): the first version also signed requests with a shared key, and
that key was one more `Secret` to create and rotate. Details and diagrams:
[who may call](folder-apply-protocol.md#who-may-call-and-who-answers).

## What it will do, and what it did

The report is what the worker needs. It is also what a person wants from an applier and rarely gets:
Flux reports an applied revision and a count, what changed per object is in its logs at best, and
what an apply would change takes `flux diff` against a checkout.

- **Before.** The `plan` events, kept as the `FolderApplier`'s last plan: per object, the action and
  the changed field paths. In apply mode they come from the dry runs `ApplyAllStaged` makes anyway,
  stage by stage, so planning costs no extra requests. In plan mode every object is dry-run up
  front; a custom resource whose CRD the same folder adds cannot be, as with `flux diff`.
- **After.** The last run in `status`: per object the action and the versions before and after, per
  prune what happened, the counts and the time taken, and one Event per run. A large run keeps the
  counts and the objects that changed, within the status size limit.
- **Later, a plan for a commit not yet applied.** A `CommitRequest` or a pull request could show
  what its commit would change in the cluster ("`spec.replicas` of `Deployment/web`"), from a
  plan-mode request. That is a use of the protocol, not part of the first version.
- **Not a Flux clone.** It copies the core of kustomize-controller's apply (staged server-side
  apply, prune by inventory, SOPS) and nothing around it: no source fetching, no interval of its
  own, no drift correction, no Helm, no `dependsOn`, no health checks, no notifications. A team that
  needs those keeps Flux, behind a `FluxClaim`.
- **Usable without the operator, as a side effect.** Anything with a ServiceAccount that RBAC lets
  ask, a CI job for example, can request a plan or an apply. The first version does not aim at that.

## What gets faster

The time an apply takes is also the time the branch holds its pushes, so every row here shortens
the hold too.

| Step | Flux today | folder-apply |
| --- | --- | --- |
| Get the commit | The `GitRepository` fetches it; the dispatcher waits for an artifact that holds it | The request carries the files the build reads, from blobs the worker has ([`blob_source.go`](../../internal/git/blob_source.go)) |
| Start | Record, resume the `Kustomization` with a token, wait for kustomize-controller to pick it up | Record, then apply |
| Apply | A read, a dry run and a write per changed object: 225 requests for 75 `ConfigMap`s, 424 ms on k3d; 45 seconds on kcp, through a client limited to 5 a second | One metadata list per kind and namespace, and a write per object, four at once: 76 requests, 175 ms on k3d sent one at a time ([measured](#speed-and-why-the-request-count-decides-it)); later, only the objects the commit changed |
| End | Poll for the handled token, suspend again, wait for that suspend to be handled | The last write is answered |

## What gets simpler

None of these mechanisms exists for our applier. The Flux and Argo CD kinds keep them.

| Today | folder-apply |
| --- | --- |
| Holding a `Kustomization` suspended: `spec.suspend` ownership, `SuspendOwnedElsewhere`, an external resume suspended again, `Held` and `InControl`, hand-back on delete | Nothing to hold: it applies only when the worker asks |
| A fetched artifact that is not the asked commit (`errStale`), shared sources taking turns, the residual race between the artifact recheck and the reconcile | The commit is applied by its hash |
| An Argo CD sync somebody else started, sync windows, hooks on every sync, `ServerSideApply=true` refused | None |
| Restart recovery of an apply another controller is still running | The same following of a recorded operation, of an applier that never applies on its own ([recovery](#recovery-after-a-crash)) |
| `CatchUp` adopt as a full apply, so Flux records an object it can later prune | An update to the inventory, and the owner annotation on the object alone ([prune](#prune-and-the-inventory)) |
| `${...}` tokens: Flux may substitute them from the `Kustomization`'s `postBuild`, so a write over a rendered token is refused (`GitPathAccepted`) | Nothing substitutes: the build the graph checks is the build that is applied, tokens included |

Assumptions 4, 6 and 10 in [architecture.md](../architecture.md) (an applier sends no unchanged
object, a held applier applies only when asked, our render is the applier's) hold by construction
for this kind instead of being taken as given.

## What does not go away

- **Two writers on one object.** An edit made while an apply runs is reverted by that apply, and a
  `Repair` puts it back. A faster apply shrinks that time; it does not remove it. The limit stays:
  a second edit to the same object before the `Repair` lands carries the reverted value of the
  first.
- **The flush, the hold and the four reasons.** The branch worker decides when to apply, exactly as
  for Flux and Argo CD. Only the dispatcher's client is new.
- **The folder rule.** The applier applies what GitOps Reverser can build. Remote bases stay
  refused, and generators, patches and overlays are applied as kustomize renders them, which the
  write path already handles.
- **The watch and status machinery.** The applier is judged by the same streams, snapshots
  and settle rules as the claims, so it removes none of their failure modes. Work on watch and
  status convergence goes on beside the spike, and is not paused for it.

## What it costs

- **A bug now changes the cluster.** Today the worst outcome of a bad decision is a commit. With
  this applier, a wrong inventory deletes a workload. Prune is the riskiest code in the plan, and
  the only part with no counterpart in GitOps Reverser today.
- **Write access moves; it does not go away.** The applier's ServiceAccount carries it, through an
  opt-in `ClusterRole`, as the Flux and Argo CD applier roles are opt-in. Its reach is the reach of
  a bug or a compromise of the applier. The operator needs none.
- **A second Deployment, a Service and a protocol.** To install, secure (TLS, and RBAC for who may
  ask) and version, and a second image to build, scan, sign and publish. One release and one chart
  keep the two in step, but not during a rollout.
- **Private keys in the applier, where decryption is turned on.** Never in the process that holds
  the Git write credentials, as with kustomize-controller, which holds keys and only read access to
  Git. Installs that do not decrypt keep the guarantee of
  [write-only encrypted secrets](../design/support-boundary/write-only-encrypted-secrets.md).
- **Building and applying tenant content.** The graph already builds every folder in the operator,
  so the build is no new exposure. Applying the result would be, if a build could fetch; since
  #557 the render both processes share refuses a kustomization that names a URL in any field it
  loads, so no fetched content can reach a cluster.
- **No health, no `dependsOn`, no hooks.** An apply ends when its writes are answered. Waiting for
  health, ordering between appliers and hooks are not offered. Appliers asked in one round run side
  by side.
- **Little tooling.** No `flux get`, no Argo CD UI. The applier's status, its last plan and its last
  run are the view.
- **One replica of each.** A restart of either in the middle of an apply is a case of
  [recovery](#recovery-after-a-crash).
- **A third applier to maintain.** It is simpler for its users than a claim, but the claims stay, so
  the total code to keep correct grows.
- **Something to keep current.** `fluxcd/pkg/ssa`, its `fluxcd/cli-utils` fork and, with
  decryption, `getsops/sops/v3` become direct dependencies.

## Why not run kubectl or kustomize

The obvious alternative is `kustomize build <path> | kubectl apply --server-side --prune -f -`,
run as a child process. It is the command a person would type, and its prune is not our code. It
loses on all three things this applier exists for: one render, knowing which writes are ours, and a
prune we can bound. Everything below was read in the source of `kubectl` v0.36.4 and
`fluxcd/pkg/ssa` v0.77.0, the versions in this repository's module cache then; the spike links
`fluxcd/pkg/ssa` v0.86.0, which applies and answers the same way.

### The build: a second kustomize is a second render

- **Two renderers can disagree.** The graph builds every folder with `sigs.k8s.io/kustomize/api`
  v0.21.2, linked into the operator. A `kustomize` binary, or `kubectl apply -k` (which embeds
  kustomize v0.21.1 in `kubectl` v0.36.4), is a second renderer at its own version. #556 removed
  the render-fidelity gate because the only renders left that differ from ours are `${...}`
  substitutions. A second renderer brings back a gap the graph cannot see: the write path would
  judge edits against one render and apply another.
- **A binary reads a directory.** It needs the commit checked out on disk. Our build
  reads blobs by hash from the commit the worker published, so it never opens the worker's
  checkout while the worker writes to it.
- **The remote-fetch guard does not reach a binary.** #557 put it at our loader boundary. A
  `kustomize` binary has no such boundary: its own loader fetches what a kustomization names.

### The apply: kubectl's answers come too late, or not at all

- **No answer when any write fails.** `kubectl apply -o json` prints the server's answers as one
  `List` after the last object, and only when every write succeeded: a failed write returns before
  the print. The applier must know its writes after a partial failure most of all, because those
  are the writes the worker has to tell from edits. Without `-o`, `kubectl` prints a line per
  object (`configmap/a serverside-applied`) with no `uid` or `resourceVersion`.
- **No answer while it runs.** The worker holds its judgement of an event until the applier
  reports that object's write. With `kubectl`, that report comes when the process exits, so the
  hold lasts the whole apply instead of one round trip.
- **No precondition.** The answer is only exact if each write carries the `resourceVersion` it was
  computed from ([telling the writes apart](#telling-the-appliers-writes-from-edits)). `kubectl`
  reads nothing first and sends no version, unless we write one into each manifest, which means
  reading every object first: the work `fluxcd/pkg/ssa` already does.
- **No waiting for CRDs.** `kubectl` applies in file order and does not wait for a CRD to be
  established. A folder that holds a CRD and its custom resources fails on its first apply.
  `ApplyAllStaged` applies CRDs, `Namespace`s and `ClusterRole`s first and waits for them.
- **One more thing to ship.** A `kubectl` binary in the image, pinned and scanned, a kubeconfig
  written to disk for each identity, and the built YAML on disk as well.

### Would kubectl make prune safer?

No. It moves the prune into code we cannot change, with fewer guards than this plan needs. The
risk of a prune sits in four places, and `kubectl` takes over only the last:

1. **What the folder holds now.** That is the build, ours in every design.
2. **What the applier owned before.** That is the inventory: which objects are candidates at all.
3. **The check before a delete.** Whether the live object is still the one the applier applied.
4. **The delete call itself.**

`kubectl` has two prune modes, and neither fits:

- **`--prune -l <selector>`** refuses server-side apply in v0.36.4 ("`--prune` is in alpha and
  doesn't currently work on objects created by server-side apply"). It prunes only objects that
  carry the client-side `last-applied-configuration` annotation. Its inventory is a label
  selector: any object of an allowlisted type that matches, in a namespace this apply wrote to, is
  deleted, whoever made it. An object in a namespace this apply no longer writes to is never
  pruned.
- **`--applyset`** is behind the `KUBECTL_APPLYSET` environment variable, off by default. Its
  inventory is a label, `applyset.kubernetes.io/part-of`, on every member, plus a parent object
  that lists the group-kinds and namespaces. Membership is whatever carries the label, so a copied
  manifest, or a person adding a label, puts an object in the set to be pruned.

Neither mode checks the live object before deleting, and both delete by name with no `uid`
precondition: an object deleted and recreated under the same name between the list and the delete
is deleted. Flux's `DeleteAll` is closer: it reads the object first and skips it unless it carries
the owner labels Flux put on it, or when it is annotated `kustomize.toolkit.fluxcd.io/prune:
disabled`. It also deletes by name with no precondition.

| | `kubectl --prune -l` | `kubectl --applyset` | Flux `DeleteAll` | This plan |
| --- | --- | --- | --- | --- |
| Status | Refuses server-side apply | Off by default | Used by every Flux install | New code |
| Inventory | A label selector, at prune time | A label on each object | The `Kustomization`'s status | The applier's status, with `uid`s |
| Check before delete | Last-applied annotation | None | Owner labels, opt-out annotation | `uid`, other appliers, opt-out annotation |
| Precondition on delete | None | None | None | `uid` and `resourceVersion` |
| After a failed write | No prune | No prune | No prune | No prune |
| Crash between apply and prune | Found by label next run | Superset kept | Old inventory kept | Superset kept |
| `Namespace` or CRD | Deleted | Deleted | Deleted | Reported, not deleted |

`kubectl` and Flux each get rules right that this plan copies: prune only after every write
succeeded, and keep the old inventory until the prune finishes, so a crash leaves the candidates
known instead of forgetting them. Flux fixed a leak in exactly that step (kustomize-controller
issue #1664: a failed delete dropped the object from the inventory). Those are rules to copy, not
code worth a subprocess.

### What a process of our own keeps

The two things a `kubectl` subprocess would give, crash isolation and a command a person can rerun,
the applier's own Deployment gives as well: a crash or running out of memory takes down the
applier, not the operator, and a plan-mode request answers what a commit would change without a
checkout. It also keeps what the binaries lose: one render, a report per write as it is answered,
and prune guards that are ours to add to.

## Design

### The two objects

On the operator's side, `FolderApplyClaim`, namespaced, named from `GitTarget.spec.applierClaimRef`
with `kind: FolderApplyClaim`.

| Field | Meaning |
| --- | --- |
| `spec.folderApplierRef` | The `FolderApplier` to ask, by name, in the claim's own namespace. Where folder-apply is served is the installation's to say (`--folder-apply-url`): the operator's token goes there and nowhere else |
| `status.operation` | The `ApplyOperation` the claims record, so the worker's recovery reads one shape |

The spec is immutable but for `spec.catchUpAfter`: an apply in flight is followed by asking its
`FolderApplier`, and another has no record of it. Delete and recreate the claim to change one.

On the applier's side, `FolderApplier`, namespaced, reconciled by the applier, never by the
operator.

| Field | Meaning |
| --- | --- |
| `spec.repository`, `spec.branch`, `spec.path` | What it applies; a request for anything else is refused |
| `spec.serviceAccountName` or `spec.kubeConfig.secretRef` | Who it applies as, at most one; omitted, the applier's own ServiceAccount in its own cluster ([decision 4](#decisions-to-make-first)) |
| `spec.prune` | Delete objects that left the folder. Defaults to `false` until step 6 |
| `spec.timeout` | How long one apply may take before it fails. Defaults to `5m` |
| `spec.decryption` | `provider: sops` and a `secretRef` in its namespace, as on a `Kustomization` ([encrypted files](#encrypted-files)) |
| `status.operation` | The request it is running or ran last, and its outcome |
| `status.inventory` | What it applied, by group, kind, namespace, name and `uid` |
| `status.lastPlan`, `status.lastRun` | [What it will do, and what it did](#what-it-will-do-and-what-it-did) |
| `status.decryption.recipients` | The public recipients of its keys, also served by describe, where the write path takes them |

Neither side reads the other's object: only the calls of
[the protocol](#the-folderapplyclaim-with-a-report) cross between them. Its reconciler answers
`Configured`: the identity can write (a `SelfSubjectAccessReview`, or one for
`impersonate`), and every encrypted document in the folder at its last commit can be decrypted
([the checks](#checks-made-without-decrypting)).

### How an apply runs

1. The worker decides and flushes as for any applier. The dispatcher sends the request: the
   commit, the reason, and the files the build reads, from that commit's tree, read on the worker's
   goroutine.
2. The applier checks the caller's token and its RBAC grant, and that the repository, branch and
   path are its `FolderApplier`'s. It records the operation (`Running`) and builds the folder from
   the files, in memory.
3. It writes the superset of the old inventory and the new build to `status.inventory`. An object
   the build adds and the cluster does not hold yet has no `uid` there.
4. It applies in `fluxcd/pkg/ssa`'s order and stages (`Namespace`s, CRDs and `ClusterRole`s first,
   waited for), under the field manager `folder-apply`, with force, through a recording
   client ([next section](#telling-the-appliers-writes-from-edits)), with its own rate limiter.
   Per stage it reads the metadata of each kind of each namespace once (a get, when the stage holds
   one object of it), sends a `plan` event per object with the version read, stores those plan
   events, then sends the writes at those versions, four at a time, and a `write` event per answer.
   Plan mode dry-runs instead, with `fluxcd/pkg/ssa`, and writes nothing.
5. If every write succeeded, it prunes ([prune](#prune-and-the-inventory)), sending a `delete` event
   for each object.
6. It writes the new inventory, every entry with its `uid`, records the outcome, and sends `end`.

A graceful stop of the applier waits for a running apply, up to its timeout, before it exits.

### Telling the applier's writes from edits

Each version of an object is one of three: the applier's, an edit, or unknown for now. The
applier reports the `(uid, resourceVersion)` of every write it sends that is not a dry run, and the
worker keeps them as a set. A watch event is the applier's when its `(uid, resourceVersion)` is in
that set. A version the set cannot
decide yet is held, never judged an edit by default. Everything else is an edit, exactly as today,
and an edit's author still comes from audit when audit is set up.

`fluxcd/pkg/ssa` does not hand back the server's answers: it applies a deep copy of each object
and returns only an action per object (`Created`, `Configured`, `Unchanged`). So the answers are
taken one layer down, for plan mode and for an apply sent the staged way alike.
`ssa.NewResourceManager` takes a controller-runtime `client.Client`; the
applier passes a recording client that wraps the client it applies with. Its `Patch` calls the inner
client, which fills the object with the server's answer, and reports the answer when the patch is
not a dry run.

Four details make the set exact:

- **A write that changed nothing is not recorded.** A patch whose answer carries the
  `resourceVersion` the recording client sent it at changed nothing, made no version, and is left
  out.
- **A person's write between the read and the apply.** If our apply then changes nothing, its
  answer carries the person's version, and the set would claim it. The recording client keeps the
  `resourceVersion` of its last read of each object and sends it with the apply, so the API server
  answers with a conflict instead. On a conflict it reads again and applies once more at the new
  version. So a write of the applier's that lands is always the first version after the one it
  read. Server-side apply honors the version as a precondition
  ([measured](#facts-the-design-rests-on)).
- **An event can arrive before the answer, and before its plan line.** The worker holds its
  judgement of every object of the commit's build from the moment it asks, until the attempt
  reports that object's write or ends. That is milliseconds, against the 3-second audit grace an
  edit waits today.
- **An answer can arrive before the event.** A recorded version stays in the set until the worker
  sees it, not until the attempt ends. A relist of the collection clears the object's entries,
  since a relist is a snapshot and is judged as one.

#### A write whose answer is lost

A write can be stored by the API server while its answer never reaches the client: the connection
breaks, or the request times out after the store. The client then knows nothing about the version
the write made, and a rule of "not in the set, so an edit" would mirror the applier's overwrite
and cancel the `Repair` of the edit it reverted. That is the loss this applier exists to prevent.

So a patch that ends in anything but an answer from the API server (a transport error, a timeout,
a `5xx` that does not say whether it was stored) makes the object *unknown* for the attempt. The
recording client knows the version it read before the write. The worker holds every later version
of that object, and the client resolves the write:

1. It reads the object again. If the version is still the one it read, the write did not land,
   and it applies again as usual. Nothing was ambiguous.
2. Otherwise something landed. With an audit route, the audit fact of each held version decides,
   as it does today.
3. Without one, the content decides. A write of the applier's that landed carries the values a
   dry run returns for every field the applier owns, and because of the precondition it is the
   first version after the one read. (A create has no version to send, so a person's create of
   the same name can come first; it differs, and is judged an edit.) The first held version that
   carries those values is the applier's; one that differs on any such field is an edit, certain.
   Versions after the applier's are judged as usual.

The content rule fails toward the safe side. It can mistake an edit for the applier's write only
when a person set every field of the commit's change, to the commit's values, in the same
milliseconds. Then the fields the folder sets are as the commit has them, and only that person's
changes to other fields (a label added by hand) are missed. They stay in the cluster, and Git gets
them with the object's next mirror. A `Repair` that was pending for the object is kept either way.
The dry run's values, not the build's, are compared, so the API server's defaulting and
normalizing cannot make the applier's own write look like an edit. Only the leaf fields the
applier's field manager owns in the dry run's `managedFields` are compared, list items by key, so
an item someone else adds to a list the folder sets (a sidecar) changes nothing compared. Values
over 64 bytes, and a `Secret`'s data, are compared as HMACs keyed by a random key the request
carries; the operator keeps the key, and the applier never stores it.

A read that cannot be made before the attempt's timeout fails the attempt, and the rule judges the
versions the watch delivered until then.

#### A report that does not arrive

The stream can break while the applier carries on (the connection drops), or because the applier
died. Either way it is the lost answer again, one hop later: every object of the attempt with a
`plan` event and no `write` yet is unknown, with the version its `plan` event read. The worker holds
those objects' versions and resolves them:

1. From the applier's record, when it is still running: describe says how the attempt ended, and
   `GET {url}/runs/{id}` gives the objects' versions.
2. Otherwise by audit, when there is an audit route, or by the content rule above, as for a lost
   answer.

An object with no `plan` event yet was not reached, so it has nothing to hold.

#### Deletions

A deletion is the applier's when its `uid` is one the prune deleted. Getting it wrong costs
nothing in Git: the commit being applied has already removed the file, so a deletion judged an
edit writes nothing. A deletion whose answer is lost is resolved by reading the object, as above.

With all of this in place, applying back needs no audit for this kind, and
`ApplierIdentityUnknown` cannot happen.

### Recovery after a crash

Today the initial snapshots gate applying: no applier is asked before a `GitTarget`'s initial
snapshots are in Git ([`apply_state.go`](../../internal/watch/apply_state.go)). With two processes
there are three cases, and only the last needs a new startup path.

**The applier dies mid-apply.** The report breaks off, the worker resolves what was not reported
([above](#a-report-that-does-not-arrive)) and decides again, as after any failed apply. The folder
stays half applied until the next attempt, which comes when the applier is back. The operator
watched throughout, so every edit in between was judged as usual, and one the next apply reverts
gets a `Repair`.

**The operator dies mid-apply.** The applier holds the files, finishes the apply and records it.
The new operator asks describe before its first snapshot and follows the operation to its end, as it
follows a Flux operation today ([restart recovery](../design/apply-trigger.md#restart-recovery)).
The outcome is Flux's: an edit made while the operator was down is kept if it came after the apply
reached its object, and overwritten unseen if it came before.

**Both die**, a node lost with both pods on it. Nothing finishes the operation; the applier marks it
`Interrupted` when it starts again.
If the snapshots ran first, they would mirror the half that was not reached and revert part of the
commit in Git. So the operator, on start:

1. Asks each applier it serves to describe itself. An operation described as `Interrupted` is
   recovered; any other leaves the startup as it is today.
2. Starts no collection for the `GitTarget`s that name that applier until the recovery ends. The
   recovery is bounded by `spec.timeout`, so their snapshots wait no longer than that.
3. Asks the applier again at the recorded commit, in a recovery mode that applies *without* force.
4. Starts the snapshots when the recovery's `end` arrives, `Succeeded` or `Failed`.

Why without force: a forced apply makes the applier the owner of every field it sets, so after a
successful apply every such field is the applier's. A field someone else owns at recovery time was
changed after that, by an edit. Without force, the API server answers such a field with a conflict
instead of overwriting it. The recovery then reads the object and drops from its apply every field
another manager owns with a value other than the commit's, by the live object's `managedFields`,
list items by key (a container's image set by hand is dropped, and nothing else of the container).
It applies the rest, and the snapshots then mirror the edited fields as edits. Fields the applier still owns and
that differ from the commit are the half not reached, and they get the commit's values. This keeps
every edit made while both were down; a forced replay of the whole folder would overwrite downtime
edits on objects the first attempt had already finished.

Two limits:

- **The recorded commit is gone.** The worker's clone was lost with the pod, and the remote no
  longer has the commit (a force-push). The operation is marked `Failed` with a reason, and the
  snapshots start: the half not reached is reverted in Git, in a commit that says so. That is what
  a crash costs today for every applier ([architecture.md](../architecture.md), assumption 8).
- **The commit cannot apply.** An object the API server refuses stays as it is, and the recovery
  ends `Failed` at the timeout at the latest. The snapshots then mirror those objects as they are
  live.

An object adopted into the inventory and not yet applied has fields the applier never owned, so a
recovery leaves its part of the commit unapplied, as a conflict. The spike measures whether that
case needs its own rule.

### Prune and the inventory

The inventory lives in the applier's status: group, kind, namespace, name and `uid` of each
object. Flux keeps its inventory the same way, so the status size limit is the one Flux lives with.

**When prune runs.** Only after every write of the attempt succeeded; a failed write fails the
attempt and deletes nothing. Never when the build holds no object while the inventory does
([decision 5](#decisions-to-make-first)): an emptied folder is more often a mistake than a wish
to delete everything, and refusing it loses nothing. The objects stay, and the applier reports
why.

**What is a candidate.** The old inventory minus the new build, by group, kind, namespace and name.
Because step 3 of an apply wrote the superset first, a crash before the prune leaves the
candidates in the inventory, and the next apply prunes them.

**An entry without a `uid`.** Step 3 writes entries for objects the apply is about to create,
before their `uid`s exist; step 6 fills them in. A crash in between leaves them without one. The
recovery applies the recorded commit, whose build holds every such entry, so its answers fill
them in. An entry still without a `uid` when it becomes a candidate (only possible when the
recovery could not run) is never deleted: it is dropped from the inventory and reported.

**The check before each delete.** The applier reads the live object and deletes it only if all of
these hold. Otherwise the object is dropped from the inventory and reported, never deleted.

- Its `uid` is the one in the inventory, so it was not deleted and recreated by someone else.
- It still names this `FolderApplier` in `configbutler.ai/folder-applier`, the annotation every write
  leaves. One that another `FolderApplier` took over is not deleted
  ([one applier per object](#one-applier-per-object)).
- It carries no other applier's marks: Flux's owner labels or Argo CD's tracking annotation, as
  [the write path checks](../design/apply-trigger.md#another-appliers-objects) for mirroring.
  A label decides no prune, so this holds after a move from Flux too: an object Flux applied
  still carries `kustomize.toolkit.fluxcd.io/name`, and a file deleted from Git leaves it behind,
  reported as skipped. Decided on 2026-12-14: to move a folder from Flux, apply it to a new
  cluster, which is cheap to create, rather than take Flux's objects over in place.
- It is not a `Namespace` or a CRD, and has no `configbutler.ai/prune: disabled` annotation.

Field ownership is deliberately not checked. Two managers that apply the same value share the
field, so ownership does not show a takeover reliably. And an adopted object (below) has fields
the applier never wrote, so the check would refuse to prune exactly the objects an adopt exists to
make prunable.

**The delete.** It carries `uid` and `resourceVersion` preconditions from that read, so a change
made between the check and the delete makes the API server refuse it; the applier then reads and
checks again. Deletes run in the reverse of the apply order, with background propagation, as
Flux's do.

**When a prune is done.** When the API server accepted the delete, not when the object is gone. A
finalizer can keep an object present for as long as its controller needs. The answer to the
delete is either the object, now carrying a `deletionTimestamp`, or a status that says it is gone.
Accepted is enough for Git: the worker already treats the first version with a
`deletionTimestamp` as the deletion, and snapshots leave terminating objects out
([`scope_resolve.go`](../../internal/watch/scope_resolve.go)), so a lingering object never returns
to Git, across a restart included. The `uid` stays in the pruned set until its `DELETED` event
arrives or a relist no longer lists it, so every later version of it, a controller removing its
finalizer included, is the applier's. The applier's status lists objects whose deletion was
accepted and that are still present, so a stuck finalizer is visible. A commit that adds back an
object still terminating fails that object's apply until it is gone, and the attempt is retried.

**An adopt is an inventory update.** The `CatchUp` adopt exists because an applier prunes only
what it applied. Here the worker's adopt adds the object, with its `uid`, to the inventory, and writes
its [owner annotation](#one-applier-per-object) and nothing else of it. The annotation is needed: a prune
leaves an object that does not name its `FolderApplier` alone, so an adopt that wrote nothing would leave
behind the very objects it exists to make prunable.

**Deleting the applier deletes nothing in the cluster.** It stops applying, the way a claim hands
its applier back.

#### One applier per object

Every object a `FolderApplier` writes names it in an annotation, and an object that names another fails
the apply before anything of its stage is written. So the situation a prune would have to be careful in,
two folders holding one object, does not come about: they would overwrite each other at every apply, and a
delete by one would not be put back, since an applier here has no interval. Nothing but the object itself
is read to decide it. An object that names nobody is taken: that is one the API created, and Git adopted.

A request with `takeOver: true` takes such an object. That is how one moves between folders without being
deleted and created: the new folder takes it over, and the old one then finds it is no longer its own. Today
nothing in GitOps Reverser sends it, and removing the annotation does the same.

**One retry takes it over** (decided 2026-12-15, not built). When an apply fails because objects name
another `FolderApplier`, the branch worker asks once more with `takeOver`. No setting turns it on, and
nobody has to ask for it:

- **Only for that failure.** The applier says why a run failed with a code beside the text
  ([a failed apply says why](#a-failed-apply-says-why)). Any other failure is retried as today, without
  `takeOver`.
- **Once for each commit asked for.** If the retry fails too, the worker goes back to its ordinary
  backoff, and to asking without `takeOver`.
- **Like any attempt.** It waits for the backoff and the flush, and names the tip as it is then. The
  first request never carries `takeOver`, so every object that changes hands was refused first, and
  counted.
- **Visible.** The run reports each object it took and from whom. That is counted, and an Event on the
  `GitTarget` names them.

What it costs: two folders that both keep one object no longer stop each other. Each takes the object at
its own next apply, and the last one wins. No timer drives that, so it does not loop by itself, but two
things follow, and a test must settle the first before this is built:

- **The loser's file in Git may change.** The winner's write is in no report of the loser's, so where the
  loser's `GitTarget` watches the same object, its worker takes the write for an edit and mirrors the
  winner's values into the loser's folder. The same holds for a delete, with prune on. This was read in
  the code, not reproduced.
- **A count that keeps rising for one claim is the sign** of two folders holding one object, where a single
  one is a move. The alert is on the first.

The annotation is bookkeeping, so GitOps Reverser keeps it out of Git, and the expected values of a write
leave it out: the judge sees an object as it is mirrored, without it.

**Flux's and Argo CD's objects are left out of this for now** (decided 2026-12-15). An apply does not look
at their marks; a prune still leaves an object that carries one alone.

### A failed apply says why

Today a failed run carries a sentence and nothing a program can act on. The operator counts it as
`outcome="failed"` of `apply_duration_seconds`, without the reason. The alert in
[interpreting metrics](../interpreting-metrics.md) misses it: that one reads `outcome="failed"` of
`apply_requests_total`, which is a request that could not be made, not an apply that ran and failed.
folder-apply itself serves no metrics at all. None of what follows is built.

**A code beside the text**, from a closed list, in the `end` event, in the operation describe names and in
the `FolderApplier`'s status:

| Code | The run failed because | What the worker does |
| --- | --- | --- |
| `OwnedByAnother` | An object names another `FolderApplier`; the end lists each one and its owner | Asks once more with `takeOver` |
| `BuildFailed` | The folder does not build | Ordinary backoff |
| `WriteRefused` | The API server refused a write | Ordinary backoff |
| `PruneFailed` | Every write succeeded, and a delete did not | Ordinary backoff |
| `TimedOut` | `spec.timeout` ran out | Ordinary backoff |
| `StateNotStored` | The plan or the inventory could not be stored before a write | Ordinary backoff |
| `Interrupted` | The applier died in the run | Ordinary backoff, or [recovery](#recovery-after-a-crash) |

**The metrics**, with those codes as the only new label, so no object or message becomes a series:

| Metric | Side | Counts |
| --- | --- | --- |
| `apply_failures_total` | Operator, every applier kind | Each apply that ran and did not succeed, by claim, reason asked and `cause`; Flux and Argo CD report `Other` |
| `apply_takeovers_total` | Operator | Objects a retry took over, by claim |
| `folder_apply_runs_total`, `folder_apply_run_duration_seconds` | folder-apply | Runs by `FolderApplier`, mode, phase and cause, whoever asked for them |

folder-apply then needs a metrics port, off the protocol's. The alert on failing applies moves to
`apply_failures_total`, and one on `apply_takeovers_total` rising for one claim over an hour is added. A
refused request stays in `apply_requests_total`.

### Encrypted files

A folder that Flux's kustomize-controller can decrypt, the applier decrypts, with the same Secret
and the same result, in its own pod. GitOps Reverser already speaks half of Flux's format: the
Secret named by `GitProvider.spec.encryption.secretRef` holds `*.agekey` entries, the key a
`GitTarget` creates when asked is written there, and the bi-directional e2e hands that same Secret
to Flux as its decryption key. The applier reads it from the other side. The write path stays as it
is: it encrypts to public recipients and never holds a private key ([write-only encrypted
secrets](../design/support-boundary/write-only-encrypted-secrets.md)).

#### What is taken from Flux

| Part | Flux's | The applier's |
| --- | --- | --- |
| The field | `Kustomization.spec.decryption`: `provider: sops`, `secretRef`, `serviceAccountName` | The same field, same names, on `FolderApplier` |
| The Secret | `*.agekey`, `*.asc`, `sops.aws-kms`, `sops.azure-kv`, `sops.gcp-kms`, `sops.vault-token` | The same layout, so a Secret written for Flux works unchanged |
| A whole encrypted document | Any kind with a `sops` block, decrypted after the build | The same |
| A `Secret` whose `data` entries are SOPS files | Each entry decrypted after the build | The same |
| `secretGenerator` sources (`envs`, `files`) | Decrypted before the build | The same, with a limit ([one render](#one-render-with-decryption)) |
| Opting a document out | `kustomize.toolkit.fluxcd.io/decrypt: disabled` | The same annotation, so a folder written for Flux means the same thing |

The code is taken too. kustomize-controller's decryptor lives under `internal/`, so it cannot be
imported. It is ported, with its license notice (Apache-2.0, as this repository), onto
`getsops/sops/v3`, the library Flux uses.

#### One render, with decryption

Decryption changes values only. With the usual `encrypted_regex: ^(data|stringData)$`, kind,
name, namespace and key names stay plaintext, so the objects the graph checks are still the objects
that are applied, and only their values differ. Two cases would break that, and are refused:

- **A hashed generator over an encrypted source.** Flux decrypts the source first, so the
  generated name's suffix is a hash of the plaintext. The graph never decrypts, so it would hash
  the ciphertext and name a different object. Allowed only with the hash disabled, which
  [the folder rule](../spec/gittarget-folder-rule.md) already asks of every generator.
- **An `encrypted_regex` that encrypts identity.** A rule that encrypts `metadata` hides which
  object a document is, from the graph and from prune.

A kustomize transformer that changes an encrypted document's cleartext fields (a common label, a
namespace) changes what SOPS's message authentication code (MAC) covers. kustomize-controller does
not check the MAC by default, for that reason, so such a document decrypts there; the port does the
same.

#### Where the key and the plaintext may be

- **Only in the applier's pod.** The applier's ServiceAccount reads the key Secret; the
  operator's needs no access to it. Granting the applier read access to a key Secret is the
  installation's consent. A `FolderApplier` with no `spec.decryption` refuses an encrypted folder
  (`Configured=False`).
- **The recipients, published by the key holder.** The write path needs only public recipients.
  With `recipients.extractFromSecret` it reads them from the key Secret today, so the operator reads
  private keys to find them. Instead, the applier derives the recipients from its keys and
  publishes them in its status and its describe answer, and the write path takes them from there, as
  [publish age recipients as metadata](publish-age-recipients-as-metadata.md) proposes for an
  annotation. An answer only the applier can give keeps that idea's rule: the recipient comes from
  the key material, never from a user. `recipients.publicKeys` keeps working, and a key a
  `GitTarget` would generate can be generated by the applier, for the same reason.
- **The key, per apply.** The Secret is read when an apply starts, held in memory for that apply,
  and dropped. It is never written to disk and never cached between applies.
- **The plaintext, between the decrypt and the apply.** Never in the checkout, the graph, status,
  events, logs or metrics. An API server error about an encrypted object is reported with its
  field path and without its message, which can quote the value. For the
  [lost-answer content rule](#a-write-whose-answer-is-lost), an encrypted object's dry-run values
  are kept as hashes.
- **The operator's binary does not contain the decryptor.** It is linked into the applier's binary
  only, and the `depguard` rule of [where the code lives](#where-the-code-lives) keeps it that way.
  RBAC keeps the keys from the operator; the separate binary keeps the code from it too.

#### Checks made without decrypting

SOPS keeps each document's recipients in cleartext in its `sops` block, so the reconciler checks
these before any apply, and names the file when one fails:

- **Every encrypted document can be decrypted.** At least one of its recipients has a key in the
  decryption Secret. An age key gives its recipient directly (`filippo.io/age` is already a
  dependency). For a cloud KMS or Vault, only the key identifiers can be compared.
- **What the write path writes, the applier can read.** The recipients the write path encrypts to
  for the folder (`.sops.yaml`, `GitProvider.spec.encryption`) all have a key in the decryption
  Secret. Otherwise a `Secret` mirrored from the cluster would be committed in a form that this
  applier cannot apply. With the recipients the applier publishes, this holds by construction.

#### Library or binary

The operator's image already runs the `sops` binary to encrypt. Decryption is a pure function of
bytes and a key, so the arguments against `kubectl` (late answers, a second render, prune) do not
apply here. The choice is about the key:

| | `sops` binary | `getsops/sops/v3` library |
| --- | --- | --- |
| The private key | In the child's environment (`SOPS_AGE_KEY`, readable from `/proc` by the same user) or in a file | In process memory only |
| Flux's decryptor | Rewritten around a subprocess | Ported nearly as is |
| Cloud KMS by workload identity | Credentials handed to the child | As Flux does it |
| Dependencies | None new | The AWS, GCP, Azure and Vault client libraries: a larger applier image and more for its scan |

Recommended: the library, in the applier's image only. The operator keeps encrypting with the
`sops` binary, so the library and its cloud clients stay out of the operator's image.

#### Providers, in order

age comes first: it is the key a `GitTarget` creates, and the only kind `GitProvider` encryption
resolves. Then, each on a measured need: PGP (`*.asc`; Flux imports these into a temporary GnuPG
home), cloud KMS and Vault credentials held in the Secret, and workload identity through
`spec.decryption.serviceAccountName`.

#### What does not change

The write path encrypts, stamps each encrypted file with the version it was written from, and never
decrypts ([how unchanged Secrets are
kept](../sops-age-guide.md#unchanged-secrets-are-not-rewritten)). When the applier applies a
`Secret` that changed in Git, the live version moves past the stamp, so the file is encrypted again
after the next restart, exactly as it is with Flux today. The applier could avoid that by comparing
plaintext, but only if the write path asked a key holder. That is declined, to keep the write path
without a key.

## Steps

Each step is one pull request. Steps 0 and 1 go ahead whatever the spike shows.

0. **Done in #557: the kustomize remote-fetch gap is closed**, at the loader boundary rather than
   field by field: a build is refused as soon as kustomize reads a kustomization that names a URL
   in any field it loads.
1. **Done: the `FolderApplyClaim`**, the operator's side of the protocol without the report: the kind,
   the request, and the describe call, which is required and says when an apply is done. The
   ServiceAccount token came with the applier (step 4).
2. **Done: the spike**, in [`internal/folderapply`](../../internal/folderapply/applier.go). It met
   its gate: every injected case is classified exactly or fails toward not mirroring, and every
   recovery ends in a defined state. Results, and what it did not settle, are in
   [what the spike measured](#what-the-spike-measured).
3. **Built: the report**, on the operator's side. The `FolderApplyClaim`'s client reads the stream on a
   goroutine of its own for as long as the run lasts, into a judge the branch worker keeps per
   applier ([`applier_reports.go`](../../internal/git/applier_reports.go)). A live event of a folder
   the applier applies goes to that judge instead of the audit check, and waits there while the
   judge cannot decide it. A report that breaks off is followed by describe and `runs/{id}`; an
   unknown object is read from the applied cluster, and a plan of the same commit gives the values
   a lean run did not report. Two choices differ from the design above:
   - **An apply holds every object of its folders, not only the build's.** The worker does not
     know the build's objects when it asks. An edit held meanwhile loses nothing: nothing is
     pushed while an apply runs.

   Its gaps are closed in the change after it:
   - **An operator restart follows the run it left.** On start the worker resumes the judge's
     attempt for the operation the `FolderApplyClaim` records, before the first live event, so every
     object of its folders is held; the run is then followed by describe and `runs/{id}` (step 7's
     following, brought forward). The lost key is replaced by a new one, and the expected values the
     record holds as hashes come from a plan of the same commit made with it.
   - **While a broken report's run may still write, an object first seen then is held too**, not
     only those held when it broke: with every object of its folders held, an object the run writes
     after the break would otherwise have been judged an edit.
   - **A resync's snapshot clears the judge's entries** for what it lists, and, for one of a single
     type, for what that type no longer holds.
   - **An object no event named the resource of is read** by the kind its cluster's discovery
     serves.
   - **Audit is not required to name a `FolderApplyClaim`**, and `spec.writesAs` is gone: the report
     tells its writes from edits. Without audit an edit is mirrored without its author. A
     `FolderApplyClaim` is also listed before its reconciler read its applier, so a start follows its
     recorded run at once.
4. **Built: the applier**, without decryption: `cmd/folder-apply` and its image (`publish-folder-apply`, one
   cross-compiling build of both architectures, signed and attested), with `depguard` keeping it
   and the operator apart. It reconciles every `FolderApplier` in its cluster and serves each one at
   `/appliers/<namespace>/<name>`; the `FolderApplier`'s status is the store (operation, inventory,
   plan, read uncached). The request carries the files of the commit it names, read on the worker:
   every file of the folder the `FolderApplyClaim` publishes, and the files outside it the folder's
   kustomize build reads, as the worker's graph recorded it. Every call carries
   the operator's projected token (audience `folder-apply`), checked with a
   `TokenReview` and a `SubjectAccessReview` on `folderappliers`; every refusal is a `404`. The
   chart's `folderApply` (off by default) adds the Deployment, ServiceAccount, Service, the
   cert-manager certificate (the operator reloads its CA when it rotates), the caller grant, and the
   opt-in `ClusterRole`, whose rules come from values and default to writing every resource without
   `escalate`, `bind` or `impersonate` (decided 2026-12-15). A stop waits for a running apply. Where
   it differs from the design above:
   - **`spec.prune` defaults to `false`**, not `true`: the spike's prune comes along behind it, and
     step 6 finishes it.
   - **Only `spec.serviceAccountName`** chooses who it applies as. `spec.kubeConfig` waited for a
     need, and now has one (step 9).
   - **A token is the only way in.** The signed requests of step 1 are gone, with their `Secret` and
     the stub applier that checked them.
   - **One applier per cluster**: it serves every `FolderApplier` it can read.
   - **A plain folder's build leaves out a document that is not a Kubernetes object** (a
     `.sops.yaml`), as Flux and the graph do, instead of failing.
   Two reviews of it are answered in the same pull requests (#564):
   - **The token goes to one place.** A claim names a `FolderApplier` in its own namespace, never a URL.
     The operator is told where folder-apply is served (`--folder-apply-url`), follows no redirect and uses
     no proxy.
   - **A run's end is never lost.** One that could not be stored is kept, answered by describe, and stored
     later. A run whose state cannot be read does not start.
   - **A `FolderApplier` created again under its name** takes over no inventory of the one before it.
   - **[One applier per object](#one-applier-per-object)**: the annotation, the refusal, and `takeOver` in
     the protocol, which the operator does not send yet.
5. **Failures: a code, the metrics, and one retry that takes over**
   ([a failed apply says why](#a-failed-apply-says-why), [the retry](#one-applier-per-object)). In this
   order: the test of what a take-over does to the other folder's Git, the code in the protocol, the
   metrics, and the retry last, so it is counted from its first day.
6. **Inventory and prune**, with the adopt writing the owner annotation, a `uid` taken only from the answer
   to a write, and a deleted `FolderApplier` whose run ends before another takes its name.
7. **Recovery**: following the applier's record at start, and the recovery without force when
   both died.
8. **Decryption, age only**: `spec.decryption`, the ported decryptor, the recipients published in
   status and the checks, with an e2e spec that applies a folder holding a SOPS
   `Secret` written by the mirror.
9. **What the first adopter needs** to replace Flux for folders applied to kcp, each with Flux's meaning
   where Flux has it:
   - **`spec.kubeConfig`**: the applier runs in one cluster and writes another. The Secret is read for each
     run, with a `key`, and each target gets its own REST mapper. The client must take `--kube-api-qps` and
     `--kube-api-burst`, with a test that fails without them: made the obvious way it gets 5 requests a
     second, the limit that makes Flux slow there. Two things to settle with it. `applierNamespaces` is
     described as namespaces of the `KubeProvider`'s cluster, and the `FolderApplier` is then in another.
     And the owner annotation must also name the cluster the `FolderApplier` is in, once appliers of two
     clusters can write one.
   - **`spec.targetNamespace`**: every namespaced object goes to one namespace, and two objects that end
     up with one name are refused.
   - **Leaving things alone**: ignore lines on the `FolderApplier`, the `GitTarget`'s ignored files not
     sent, and an annotation on a live object that stops an apply of it, as one stops its prune today.
10. **Docs**: a `bi-directional-folder-apply.md` guide, [configuration.md](../configuration.md),
    [rbac.md](../rbac.md), the ground rule in [architecture.md](../architecture.md), and
    [definitions.md](../definitions.md).

Steps 3 to 8 and 10 are released together. Step 9 can follow, unless the adopter takes that release.

### What is left before a release

What the reviews of #559 to #564 and the first adopter's reading found, and no step above covers. The
adopter read the code and ran nothing. Each was checked against the code here, except where the table says
so.

| Finding | What to do |
| --- | --- |
| **An edit can stay held, and nothing says so.** The dispatcher returns the objects it could not decide, and both callers drop the list: no log, metric or condition. The next apply mostly settles them, which without `catchUpAfter` can be days | A gauge of held objects, a condition that names them, and a retry on a timer |
| **A field `kubectl` wrote cannot be removed from Git.** Flux takes over the fields of `kubectl`'s managers; folder-apply does not, so a field deleted in Git stays live, and a snapshot can write it back | Remove a field the previous commit set and this one does not, whoever owns it. To design |
| **The end is noticed up to 2 seconds late**, and the branch pushes nothing until then: the report has said `end`, and the operator polls describe | Use the report's `end` |
| **No limit on runs at once.** One process serves every `FolderApplier`, a request may be 64 MiB, and the chart gives it 512 MiB of memory | A limit on runs at once, and on the bytes they hold |
| **A plain folder has a second reader.** The graph expands a `List`; the applier sends the list itself. Two documents for one object are written side by side, and either can win | One reader for both, and two documents for one object refused |
| **A save of several objects during an apply can be split**: its barrier counts an edit the report still holds as delivered. Reported by the adopter, not checked | Check it; then hold the barrier until those edits are decided |
| **The graph is told the applier prunes**, whatever `spec.prune` says | Have describe answer it |
| **The pruned object folder-apply only read.** A `uid` enters the inventory from a read as well as from a write. The owner annotation stops such a prune today; no test covers the case | A test now; step 6 takes the `uid` from a write only |

Two ideas from the adopter would change what is promised, and are not decided:

- **Write at the version the commit was made from.** A write carries the version read when the apply
  starts, and after a conflict it reads again and writes over the edit. If the request named, per object,
  the version last mirrored to Git, an edit the commit does not hold would make the API server refuse the
  write, and the worker would decide again with the edit in it. No edit would be overwritten, which
  [what does not go away](#what-does-not-go-away) accepts today. Someone who never stops editing must not
  block the folder for ever. It adds a field to the request, which is cheapest before the first release.
- **An adopt that needs no flush.** If adopting one object does not apply the folder, a created object need
  not close the open commit windows of everybody else in it.

Later, each on a measured need: apply only the objects a commit changed (a converge still applies
all), the other SOPS providers ([providers](#providers-in-order)), plan-mode previews for a
`CommitRequest` or a pull request, and waiting for health, which a `CommitRequest` that finishes
when healthy would use.

## What proves it

| Claim | Test |
| --- | --- |
| The token reaches the installation's endpoint and nowhere else, redirects included; an apply is done when the operation describe names for it has ended | dispatcher and client unit tests, then e2e with the real applier |
| An object that names another `FolderApplier` fails the apply before its stage is written; `takeOver` moves it without a delete; the old owner's prune leaves it; a lost answer of a marked write is still the applier's | envtest, both ways of sending a folder |
| A failure for that reason is retried once with `takeOver`, any other without; both are counted with their cause | worker and dispatcher unit tests, then e2e |
| What a take-over, and a prune, do to the folder of a second `GitTarget` that watches the same object | a worker test before step 5 is built, then e2e |
| The applier answers only a token of its audience whose identity a `Role` grants the verb on that `FolderApplier`; every refusal looks like an unknown path; the operator refuses an applier whose certificate the chart did not mint | applier unit tests, then envtest and e2e |
| A reporting applier streams `plan`, `write`, `unknown`, `delete` and `end`; plan mode writes nothing; a request for another repository, branch or path is refused | applier unit tests, then envtest |
| Staged apply, the `resourceVersion` precondition, the unchanged skip, impersonation refused without the grant | envtest, against a real API server |
| The recording client reports every answer of a non-dry-run patch, a conflict reads again, and a write with no answer makes its object unknown | client unit tests, then envtest |
| A lost answer is resolved by the read, by audit, or by the content rule, and the content rule never judges the applier's write an edit | spike, then client and worker unit tests |
| A report cut while the applier carries on is resolved from its record; one cut by its death, by audit or the content rule | spike, then worker unit tests |
| Prune skips a recreated object, an object that names another `FolderApplier`, a Flux or Argo CD object, a `Namespace`, a CRD, an annotated object and an entry without a `uid`; a change between check and delete is refused | envtest, one case each |
| No prune after a failed write or for an empty build; a crash before the prune leaves the superset, and the next apply prunes it | client unit tests |
| A prune is done when the delete is accepted; later versions of a terminating object are the applier's; a stuck finalizer shows in status | envtest and worker unit tests |
| A write is the applier's exactly when its version is in the set; an event held until the attempt reports it; an answer kept until its event arrives; an edit during the apply asks for a `Repair` | worker unit tests beside the existing applier-writes tests |
| An adopt writes the owner annotation alone, and the object is pruned after a Git-side delete | worker and client unit tests |
| Two API edits end at the later value with no extra commit; a Git-side push is applied; a Git-side delete is pruned; a refused edit is reapplied | e2e, a bi-directional spec for this kind |
| The same on a cluster with no audit route | e2e, a `KubeProvider` without attribution |
| An operator restarted mid-apply follows the applier's record before its snapshots; an applier restarted mid-apply is asked again by the worker | e2e, as the Flux restart-recovery spec does |
| Both restarted mid-apply: the recovery applies without force before the snapshots, keeps an edit made while down, and fails cleanly when the commit is gone | e2e |
| Each of Flux's three document shapes decrypts with the Secret a `GitTarget` creates, and a document opted out stays as it is | ported decryptor tests, then envtest |
| An applier without `spec.decryption` refuses an encrypted folder; a document no key can open, or a write-path recipient the Secret lacks, names its file; the recipients in status come from the keys | reconciler unit tests |
| The operator's ServiceAccount cannot read a key Secret or any applier object, and the write path takes recipients from describe | chart RBAC test, then e2e |
| No plaintext reaches status, events, logs, metrics or the report, and the write path cannot import the decryptor | a marker value searched for after an e2e run; `task lint` |
| A `Secret` edited in the cluster is mirrored encrypted, and a Git-side change to it is applied decrypted | e2e, the bi-directional spec with a SOPS `Secret` |
| 75 `ConfigMap`s on kcp in under 2 seconds, through a kubeconfig; kcp honors `resourceVersion` on a server-side apply, which the whole report rests on | a run on kcp, before step 9 is built further |
