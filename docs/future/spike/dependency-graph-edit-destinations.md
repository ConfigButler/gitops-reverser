# Edit destinations: choosing where a live edit lands

Status: proposal, 2026-12-05. Nothing here is built. It builds on the graph of
[Spike 2.0](../spike-2-0-dependency-graph.md), which exists, and needs field ownership, a
destinations planner and GUI queries, which do not ([what it needs](#what-it-needs)). It may move
to `docs/future/` as a proposal of its own. It keeps the July decision in
[GitTarget granularity and cross-environment edits](../../design/support-boundary/gittarget-granularity-and-cross-environment-edits.md)
as the default and adds to it: the most local destination stays what a live edit gets, and a base
stays writable only through a `GitTarget` of its own (that document's Option C). It builds on
[patch authoring](../../design/support-boundary/patch-authoring.md).

## The idea in short

Today a live edit has one destination, chosen by a fixed rule: the most local place the writer can
express it, or a refusal. That rule stays the default. Nobody who does not ask for something else
sees a change.

The dependency graph already draws the elements that can supply a rendered field (a base
document, an overlay's `images:` entry, a patch, a component, a Flux variable) and computes what an
edit to each one would change, in which environment. What it does not yet know is which element
supplies which field: that is field ownership, the first thing this proposal needs. With it, the
operator can show the other places an edit could land, each with its consequences: what it
changes, what it may change, and where the graph cannot say.

Whether a person may pick one of them is a question of rights, not of mechanism. A `GitTarget` is a
write partition; an edit lands in an element only through a target whose write scope holds the
element's file and which admits the request. For a base, that is a separate `GitTarget` on the base
folder. Who may write through it is set by the grants that already exist. Where it writes is set by
its branch: a branch no applier reads means a base change reaches the environments only through a
merge. That is where base rights are expected to go eventually: handed out only together with a
pull request. The operator does not open pull requests in this design.

What the graph adds in every case is visibility. The consequences of the chosen destination, and of
the ones not chosen, are computed and recorded with the save: which environments change, which do
not and why. A pull request is an important place to show them, because that is where a reviewer
makes the choice; a GUI preview and the save's status are others.

The same facts, served to a GUI, let it draw where a value comes from and what each edit would
touch. That view is also what patch editing needs: a patch is one more element supplying fields,
in the same model.

## Why the operator does not edit a base today

Two rules, easily confused:

- **L1, the write jail.** A `GitTarget` writes only inside its `spec.path`. With one target per
  overlay (the July decision, "Option A"), the base is outside every overlay's folder, so it is
  read-only by where it lives. `status.placement.readOnlyBases` lists those folders.
- **L2, fan-in of one.** Inside the jail, the writer never edits a file that more than one render
  root reads (`fanInPrecondition`). This matters only when a base sits inside a target's folder.

Most edits that would land in shared context have a local destination instead. An image bump in
`test` becomes an `images:` entry in `overlays/test/kustomization.yaml`; `replicas:` works the same
way. The gap users meet is a field no overlay entry expresses (an env var, a resource limit on a
base-owned Deployment). It has nowhere to land, so the write is refused and the target fails.
Patch authoring is the planned answer for that gap.

## What an edit in a base does

Take one app with a base and three overlays:

```text
apps/podinfo/
├── base/deployment.yaml               image: podinfo:6.3.0
├── overlays/test/kustomization.yaml         (follows the base)
├── overlays/acceptance/kustomization.yaml   (follows the base)
└── overlays/production/kustomization.yaml   images: [{name: podinfo, newTag: "6.3.0"}]
```

Someone sets `6.6.1` live in `test`. Written into `base/deployment.yaml`, that edit:

1. **re-renders every overlay that reads the base.** Test and acceptance change; production does
   not, because its `images:` entry shadows the base.
2. **changes acceptance, which nobody touched.** Its applier deploys `6.6.1` on its next sync.
   "Editing test changed acceptance" is exactly what L1 exists to prevent.
3. **keeps production unchanged only by its pin.** When the pin goes, production takes whatever the
   base holds by then.
4. **crosses an authorization boundary.** The person had rights in `test`; a `GitTarget` is a
   write partition per environment, and the base edit reaches partitions nobody authorized.
5. **disturbs other windows.** A window open in acceptance now depends on this edit, and the
   acceptance applier is re-armed.

The July decision kept base writes out of every overlay target for three reasons: L2 was only as
good as the operator's model of the render graph; write partitions keep authorization, audit,
status and review clean per environment; and inferring a base edit from identical edits in every
overlay (its option 3c) is racy. It left one door open: Option C, a base writable through its own
target, with its own "defaults editor" permission. The graph, held to an output model that runs
Flux's own code, answers the first reason. The design below keeps the other two by going through
that door.

## Suppliers: every element that can set a field

A rendered field gets its value from a chain of elements, applied in a fixed order. The graph
already draws most of them as nodes; what it lacks is which element supplies which field (see
[what it needs](#what-it-needs)).

| Element | Example | Editable by the writer today | Reach of an edit to it |
| --- | --- | --- | --- |
| Base document | `base/deployment.yaml` | inside the jail with fan-in one | every build that reads it, minus fields something later shadows |
| Component | `components/monitoring` | no | every build that includes it |
| Overlay `images:` / `replicas:` entry | `overlays/test` `images:` | yes, authored into | the objects the entry matches in that build |
| Overlay patch, by path | `overlays/test/patch-env.yaml` | read only | the objects the patch targets in that build |
| Overlay patch, by selector | `target: {labelSelector: tier=web}` | read only | every object the selector matches, now and after the edit |
| Metadata transformers | `labels:`, `namePrefix:` | no (tolerated or refused) | every object of the build |
| Generator | `configMapGenerator` | literals, with the name hash disabled | the generated object, and with a hash every object referring to its name |
| Flux `postBuild` variable, inline | `substitute: {region: eu}` | the deployer document is an ordinary file | every applied object holding `${region}` |
| Flux `postBuild` variable, `substituteFrom` | a ConfigMap in the cluster | no (cluster input) | a gap: not observed |
| Flux `targetNamespace`, Argo CD `kustomize` options | on the deployer | the deployer document | every object the deployer applies |
| Helm values | `values.yaml` | no | a gap: charts are not rendered |

Precedence decides which element "owns" a field: a later element that sets the field shadows an
earlier one. The graph's walk follows that order through the build, per object. Field-level
ownership is the new fact this proposal needs.

## Destinations

For one edited field, a destinations planner (to be built, on field ownership) lists the elements
that could carry the new value and what an edit to each would change. In the podinfo example, after `6.6.1` in `test`:

| Destination | Writes | Changes | Needs a target that writes |
| --- | --- | --- | --- |
| **Local** (the default) | an `images:` entry in `overlays/test` | test only | `overlays/test`: the observed target, as today |
| **Source** | `base/deployment.yaml` | test, acceptance; production unchanged because of its pin | `base/` |
| **Everywhere** (the effective value) | the base, and production's pin | test, acceptance, production | `base/` and `overlays/production` |
| **Element** (named explicitly) | the file and field the person names | computed | the folder holding that file |

"Local" and "Source" are generic, not podinfo-specific:

- **Local** is the most specific element only the observed environment reads. When none exists yet,
  it is created: an `images:` entry, or a patch once patch authoring ships. This is the July rule,
  unchanged.
- **Source** is the element that supplies the field's current value.
- **Everywhere** is Source plus every element that shadows it in another environment.

Each row would be computed the same way, with calls the spike already has: plan the write over the
current view, build the candidate view, and run `Settle`. `Settle` selects what to re-check, and
it may select more than changes: over the corpus it re-checks an unchanged output in 74 of 1,937
mutations ([coverage](../spike-2-0-dependency-graph.md#change-coverage-over-the-corpus)). So the
"Changes" column sorts the selected rendered and applied objects, grouped by the `GitTarget` and
the deployer they belong to, into three groups:

- **changes:** one view holds the object and the other does not, or both hold it with different
  fingerprints;
- **may change:** selected, but the views cannot show a difference, such as an object under a
  deployer whose existence is in question;
- **not known:** past a gap reached on the way: "consequences past this point are not known".

Computing a destination needs no rights. Writing one does. The graph can show Source to anyone who
can read the `GitTarget`; whether a save may pick it is decided by the targets in the last column.

## Rights: who may write where

**A save gets Local unless it asks for more. An edit lands in an element only through a `GitTarget`
whose write scope holds the element's file and which admits the request.** L1 and L2 stay as they
are, per target.

### A separate GitTarget for the base

July's Option C, used as a destination instead of an editing surface. A `GitTarget` on
`apps/podinfo/base` owns the base folder; every overlay target still treats it as read-only by L1.

**This conflicts with L2 under the production plan, and the conflict is not decided.** The
[plan's step 1](../dependency-graph-in-production.md#step-1-the-worker-owns-the-graph-and-the-writer-reads-through-it)
counts fan-in across every `GitTarget`. The overlays still read `base/deployment.yaml`, so its
fan-in stays three with a base target beside them, and L2 refuses the base target's write. A
separate target does not make fan-in one; it only moves which target asks. Two ways out:

1. **L2 governs a Local write, and an explicit shared edit has a policy of its own.** L2 exists so
   that an edit observed in one environment never lands, unasked, in a file other environments
   read. Source and Everywhere are asked for: their reach is computed, shown, and admitted by the
   base target's grants. The fan-in count still decides whether a write is shared, and so which
   policy applies, but it no longer refuses a write whose sharing is the point.
2. **Fan-in is counted per target,** over the render roots inside the writing target's folder.
   Simpler, but it is today's blind spot under another name: a base one target owns and another
   target's overlay reads would count as one again.

The first keeps the global count's protection for every edit nobody asked to share. Until one is
chosen, a base target can be configured but its Source write is refused by L2, and the save gets
Local. The edit is observed
where it happened, in `test`; the graph names `base/deployment.yaml` as the Source destination, and
the base target writes it. Option C's synthetic `podinfo-base` namespace is not needed for this,
because nobody edits the base through a namespace of its own. It remains an option for editing a
default directly (see the open questions).

Without a base target, Source and Everywhere are shown but cannot be picked: the save gets Local,
and its status says which target the other destinations would need.

### Who may write through it

The grants that already exist answer it:

- the base target's `spec.allowedCommitRequests` names the namespaces whose save requests it
  admits. A grant to `podinfo-test` is "test's editors may change the podinfo defaults";
- the base branch's `spec.allowedGitTargets` names the targets that may write it.

That is the "defaults editor" permission July asked for, with no new API. Everywhere also needs
production's target to admit the request, because it writes production's pin.

### Where it writes

The base target's branch decides how far a base change reaches by itself:

- **the branch the appliers read.** The change moves acceptance at its next sync. Whoever granted the
  base target accepted that.
- **a branch no applier reads,** with `spec.parentBranch` set to the applied branch. The change
  reaches the environments only through a merge. The branch is the proposal; review happens on the
  pull request someone opens from it, with `CODEOWNERS` on `base/`.

The second is the setup to recommend, and where base rights are expected to end up: handed out only
together with a pull request. Opening that pull request is outside this design for now; a person,
or a tool above the operator, does it.

### The local write still happens

Source and Everywhere are on top of Local, not instead of it. The observed target writes the Local
destination as it does today, so test's Git matches test's live state and its applier does not
revert the edit. The base target writes Source in the same save.

**When no Local destination exists,** as for a base-owned env var before patch authoring, the save
cannot pin locally, and what it may do depends on where Source lands:

- Source on the branch the observed environment's applier reads: the base write is what keeps
  test's Git equal to its live state. The save is admitted with Source alone, and its status says
  there is no pin.
- Source on a branch no applier reads: nothing in test's applied branch matches the live edit, so
  test's applier reverts it at its next sync, long before a proposal merges. The save is refused
  with that reason, as an edit without a Local destination is refused today.

Once the base change reaches test's branch, test renders the same with or without its pin. `Settle`
over the build without the pin proves today's render is unchanged, and test's target retracts the
pin: a write inside its own partition. Until then the pin stays, and production keeps its own pin
unless Everywhere was chosen.

The render proves today's output only. A pin equal to the base still owns the field: with it, a
later base change does not reach test; without it, it does. The retraction is justified by the
person's request that the base value govern, so a pin nobody asked to retract stays.

What this keeps from the July decision:

- Every write stays inside the partition of the target that makes it.
- A base is written only through its own target, with its own grant.
- The person states the intent. Nothing is inferred from matching edits in several environments, so
  option 3c stays rejected.

It also gives the refused env-var edit a route before patch authoring exists: with a base target,
and once the L2 question above is decided, the Source destination of a base-owned env var is a
write to the base, admitted only on the branch test's applier reads (see the case without a Local
destination above).

## Making the choice visible

The consequences come from the graph, not from a template. For the destination a save took, and for
the ones it did not:

- the environments that change, with the objects and fields that change in each;
- the environments that do not change, and why: "production pins `newTag: 6.3.0` in
  `overlays/production/kustomization.yaml`";
- the chain from the edited element to each changed object (`Explain`);
- any gap reached, by name;
- the local pins the change makes redundant, and when they can be retracted.

They belong wherever someone makes or checks the choice: a GUI preview before the save, the save
request's status after it, the commit message on the base branch, and the description of a pull
request opened from that branch. The pull request matters most for important choices, because it is
where a reviewer decides. It is one carrier of this content, not what the design depends on.

## Expressing the intent

| Surface | Fit |
| --- | --- |
| **A field on the save request**, such as `scope: Local \| Source \| Everywhere` | Best fit. A save is already the person's explicit intent, recorded and scoped to one action, and already checked against the target's grants. |
| An annotation on the live object, set in the same apply | Convenient from `kubectl`. But it stays on the live object, so every later edit carries it, and it must be kept out of Git. Usable only with consume-once semantics. |
| A default on the `GitTarget`, such as `spec.edits.prefer` | Coarse: "this team proposes shared changes". Not the only control. |
| A GUI | Where the choice is natural: pick a field, see its chain with each element's reach, choose, preview. |

`kubectl` users keep Local by default and opt in per save. A GUI shows the choice every time.

## Three verbs

Kept apart, as the July decision asked, now computed by the graph:

- **Pin:** a local override in the observed environment. Today's behavior and the default. The graph
  knows when an override is created, which is the divergence notification the July document
  proposed and never built.
- **Promote:** copy a pin to the next environment (test, then acceptance, then production). The
  progressive path many teams prefer to a base edit that reaches every environment at once. It
  writes each environment through its own target, so it needs each target's grant.
- **Factor into the base:** Source through the base target, then retracting the pins that become
  redundant.

## Patches in the same model

A patch is a supplier like any other: it sets fields on the objects it targets, after the base and
before later transformers. Seen that way, the open patch-authoring work splits into destinations:

| Destination | When | Reach |
| --- | --- | --- |
| **Edit an existing patch** | a patch already owns the field | the objects the patch targets in its build |
| **Extend an existing patch** | a patch targets the object but not the field | the same objects |
| **Author a new patch** (Local) | nothing in the overlay owns the field | the one object, in the observed environment |
| **Edit the patch's source** | the field is owned by a component's patch | every build that includes the component; needs a target on the component's folder |

The graph adds three things patch editing needs:

- **Reach of a selector patch.** A patch with a `labelSelector` target reaches every object the
  selector matches. An edit that changes a label can also change which objects a selector patch
  matches; the graph draws that as discovery, which `Settle` never settles early.
- **Over-reach a render check cannot see.** A replace-semantics list (`args`, `tolerations`, any
  list in a CRD without a schema) pins the whole list against future base changes.
  [Patch authoring](../../design/support-boundary/patch-authoring.md#what-a-patch-can-and-cannot-express)
  calls this silent over-reach. The graph can name it as a consequence of the destination: "this
  patch freezes `args` for test against later base changes".
- **Retraction.** A patch whose fields all equal what the build renders without it is redundant.
  `Settle` over the build without the patch proves it, so update and retract (the lifecycle patch
  authoring found missing) use the same check as authoring.

## Graph queries for a GUI

A GUI needs four questions answered, all scoped to one `GitTarget`:

| Query | Input | Answer |
| --- | --- | --- |
| **Suppliers** | object, field path | the chain of elements for the field, in precedence order: file, field, element kind, whether it owns the current value, and its reach |
| **Destinations** | object, field path, new value | for each destination: the planned diff, the changed objects grouped by environment, the environments not reached and why, gaps, the targets that would write it, and whether the requester's save would be admitted by each |
| **Neighborhood** | node, direction, depth, edge kinds | nodes and edges with their kinds and evidence, for drawing |
| **Explain** | two nodes | the shortest chain between them |

The answers are JSON: nodes with their kind, key, file and label; edges with their kind and
evidence, which the graph already records. The Mermaid drawing and text export the spike uses are
renderings of the same data for tests; a GUI renders its own.

Where the queries are served:

- **From the operator,** for live state. The branch worker owns the graph. Neighborhood and
  Explain read an immutable view, so the worker can publish its current view for readers on other
  goroutines. Suppliers renders (field ownership is a counterfactual render) and Destinations plans
  and renders, and `TreeRenderer` is not safe for concurrent use, so both go through the worker's
  queue like any other request. A read-only
  HTTP endpoint authorized by a `SubjectAccessReview` against the `GitTarget` keeps it to people
  who may read that target.
- **From the manifest-analyzer CLI,** for a checkout. The same queries over a fresh build, with no
  cluster. Useful for onboarding, and for a GUI that works on a repository before any operator
  runs.

A Destinations answer is a preview, tied to the view it was computed on. A save that picks one
names that view's tree; if the tree moved in between, the worker plans again and the answer can
change.

## What it needs

1. **Field ownership.** For a rendered field, the element that sets it last. Kustomize's origin
   annotations name a file per object, not per field. Two methods, both on the renderer that exists:
   - a counterfactual render (`TreeRenderer.RenderWith`) with one candidate element's value
     replaced by a sentinel: the field shows the sentinel exactly when that element supplies it.
     One render per candidate, on demand for one field, never during a graph build. Removing the
     element instead is not enough: an overlay pin equal to its base changes nothing when removed,
     yet it owns the field against every later base change;
   - the dye the attribution already uses for `images:` and `replicas:`, extended to patches.

   Start with the counterfactual render: it needs no new attribution rules, and its answer is
   kustomize's own. A scenario with a pin equal to its base holds the method to it.
2. **A destinations planner** over the current view: Local, Source and Everywhere for one field,
   each planned in memory, each with its candidate view and `Settle` result, and each naming the
   targets that would write it.
3. **Scenarios,** each with a hand-written expectation of every destination's reach:
   - the podinfo example, with and without production's pin;
   - the same with a base target, on the applied branch and on a branch no applier reads;
   - a component included by two of three overlays;
   - a selector patch, and an edit that changes a label it selects on;
   - a Flux inline variable edited on the deployer document;
   - a base-owned env var with no Local destination yet, with Source on the applied branch
     (admitted) and on a branch no applier reads (refused);
   - an overlay pin equal to its base, which owns the field although removing it changes nothing.
4. **The output model as the check.** For every destination of every scenario, an environment
   reported as changed changes in the model, which runs Flux's code, and an environment that changes
   in the model is reported as changed, may change, or not known. A destination that reports less
   than the model fails the test, and so does one that reports a change the model does not make.
5. **A JSON export** of a view and of query answers, with a golden file per corpus fixture, so a
   GUI prototype has data before any endpoint exists.

## Open questions

- **Does L2 govern an explicit shared edit?** The base target conflicts with the global fan-in
  count; see [a separate GitTarget for the base](#a-separate-gittarget-for-the-base). The
  recommendation is a policy of its own for an edit someone asked to share.

- **Is a namespace grant fine-grained enough?** `allowedCommitRequests` admits by namespace, so every
  editor in `podinfo-test` who may create a save request may ask for Source. Is that the right
  "defaults editor", or does Source need a role of its own?
- **Should a base target on the applied branch be allowed at all?** It makes a test edit move
  acceptance without review. Refusing it would make "base rights only with a pull request" a rule
  rather than a recommendation.
- **When does the operator open pull requests itself?** Not in this design. If it ever does, the
  [change proposals](../idea-change-proposals.md) idea, with its own branch and one action at the
  end, looks like the natural carrier.
- **Does Everywhere exist, or only Promote?** Overriding a production pin is a strong act. Promote,
  one environment at a time, may be the honest version.
- **What happens to later local edits of a field with an unmerged base change?** Update the base
  branch, warn, or leave both?
- **Does Option C's synthetic namespace still earn its place?** Editing the base through a
  `podinfo-base` namespace edits the default directly; this design reaches the same file from an
  observed environment. One may be enough.
- **What does a GUI need first?** Neighborhood and Explain need only the graph; Suppliers needs
  field ownership; Destinations needs field ownership and the planner. A read-only explorer could
  come long before editing.
