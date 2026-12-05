# Edit destinations: choosing where a live edit lands

Status: spike idea, 2026-12-05. Nothing here is built. It belongs to
[Spike 2.0](../spike-2-0-dependency-graph.md) and may move to `docs/future/` once the spike
decides. If adopted, it revises the July decision in
[GitTarget granularity and cross-environment edits](../../design/support-boundary/gittarget-granularity-and-cross-environment-edits.md),
which keeps every base write out of the operator. It builds on
[patch authoring](../../design/support-boundary/patch-authoring.md) and
[change proposals](../idea-change-proposals.md).

## The idea in short

Today a live edit has one destination, chosen by a fixed rule: the most local place the writer can
express it, or a refusal. The dependency graph knows every element that supplies a rendered field
(a base document, an overlay's `images:` entry, a patch, a component, a Flux variable) and what an
edit to each one would change, in which environment. So the operator can offer the possible
destinations of an edit, each with its exact consequences, and let the person choose.

One rule keeps that safe: **an edit lands directly only where it was observed; any destination
that reaches further becomes a pull request.** The graph turns "reaches further" from a guess into
a computed list, and writes the pull request's description.

The same facts, served to a GUI, let it draw where a value comes from and what each edit would
touch. That view is also what patch editing needs: a patch is one more element supplying fields,
in the same model.

## Why the operator does not edit a base today

Two rules, easily confused:

- **L1, the write jail.** A `GitTarget` writes only inside its `spec.path`. With one target per
  overlay (the July decision, "Option A"), the base is outside every overlay's folder, so it is
  read-only by where it lives.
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

The July decision rejected base writes for three reasons: L2 was only as good as the operator's
model of the render graph; write partitions keep authorization, audit, status and review clean per
environment; and inferring a base edit from identical edits in every overlay (its option 3c) is
racy. The graph, held to an output model that runs Flux's own code, answers the first. The other
two stand, and the design below keeps them.

## Suppliers: every element that can set a field

A rendered field gets its value from a chain of elements, applied in a fixed order. The graph
already draws most of them as nodes; what it lacks is which element supplies which field (see
[what the spike has to build](#what-the-spike-has-to-build)).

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
earlier one. The graph's existing walk already follows that order through the build. Field-level
ownership is the new fact.

## Destinations

For one edited field, the graph lists the elements that could carry the new value and what an edit
to each would change. In the podinfo example, after `6.6.1` in `test`:

| Destination | Writes | Changes | Lands as |
| --- | --- | --- | --- |
| **Local** | an `images:` entry in `overlays/test` | test only | a direct commit (today's behavior) |
| **Source** (the shared default) | `base/deployment.yaml` | test, acceptance; production unchanged because of its pin | a pull request |
| **Everywhere** (the effective value) | the base, and production's pin | test, acceptance, production | a pull request |
| **Element** (named explicitly) | the file and field the person names | computed | direct if it reaches only the observed environment, otherwise a pull request |

"Local" and "Source" are generic, not podinfo-specific:

- **Local** is the most specific element only the observed environment reads. When none exists yet,
  it is created: an `images:` entry, or a patch once patch authoring ships.
- **Source** is the element that supplies the field's current value.
- **Everywhere** is Source plus every element that shadows it in another environment.

Each row is computed the same way: plan the write over the current view, build the candidate view,
and run `Settle`. The changed rendered and applied objects, grouped by the `GitTarget` and the
deployer they belong to, are the "Changes" column. A gap reached on the way becomes a line of its
own: "consequences past this point are not known".

## The rule, and the two-phase flow

**An edit lands directly only where it was observed. Any destination that reaches further becomes a
pull request.**

For a Source edit that means two phases:

1. **Now, on the branch the applier reads:** write the Local destination, as today. Test's Git
   matches test's live state, so its applier does not revert the edit.
2. **As a pull request:** edit the base, and remove the test pin that phase 1 created. Once the
   base holds `6.6.1`, test renders the same with or without the pin; `Settle` over the candidate
   proves it, so the removal is safe. Merging moves acceptance. Production stays pinned unless
   Everywhere was chosen.

What this keeps from the July decision:

- The operator's direct writes never leave the write partition.
- Crossing a partition goes through review: the pull request, and `CODEOWNERS` on `base/`.
- The person states the intent. Nothing is inferred from matching edits in several environments, so
  option 3c stays rejected.

It also gives the refused env-var edit a route before patch authoring exists: the Source
destination of a base-owned env var is a pull request against the base.

### What the pull request says

The description comes from the graph, not from a template:

- the environments that change, with the objects and fields that change in each;
- the environments that do not change, and why: "production pins `newTag: 6.3.0` in
  `overlays/production/kustomization.yaml`";
- the chain from the edited element to each changed object (`Explain`);
- any gap reached, by name;
- the local pins the merge makes redundant, and whether this pull request removes them.

## Expressing the intent

| Surface | Fit |
| --- | --- |
| **A field on the save request**, such as `scope: Local \| Source \| Everywhere` | Best fit. A save is already the person's explicit intent, recorded and scoped to one action. |
| An annotation on the live object, set in the same apply | Convenient from `kubectl`. But it stays on the live object, so every later edit carries it, and it must be kept out of Git. Usable only with consume-once semantics. |
| A default on the `GitTarget`, such as `spec.edits.prefer` | Coarse: "this team proposes shared changes". Not the only control. |
| A GUI | Where the choice is natural: pick a field, see its chain with each element's reach, choose, preview. |

`kubectl` users keep Local by default and opt in per save. A GUI shows the choice every time.

## Three verbs

Kept apart, as the July decision asked, now computed by the graph:

- **Pin:** a local override in the observed environment. Today's behavior. The graph knows when an
  override is created, which is the divergence notification the July document proposed and never
  built.
- **Promote:** copy a pin to the next environment (test, then acceptance, then production). The
  progressive path many teams prefer to a base edit that reaches every environment at once.
- **Factor into the base:** the two-phase Source flow, removing pins that become redundant.

## Patches in the same model

A patch is a supplier like any other: it sets fields on the objects it targets, after the base and
before later transformers. Seen that way, the open patch-authoring work splits into destinations:

| Destination | When | Reach |
| --- | --- | --- |
| **Edit an existing patch** | a patch already owns the field | the objects the patch targets in its build |
| **Extend an existing patch** | a patch targets the object but not the field | the same objects |
| **Author a new patch** (Local) | nothing in the overlay owns the field | the one object, in the observed environment |
| **Edit the patch's source** | the field is owned by a component's patch | every build that includes the component |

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
| **Destinations** | object, field path, new value | for each destination: the planned diff, the changed objects grouped by environment, the environments not reached and why, gaps, and whether it lands directly or as a pull request |
| **Neighborhood** | node, direction, depth, edge kinds | nodes and edges with their kinds and evidence, for drawing |
| **Explain** | two nodes | the shortest chain between them |

The answers are JSON: nodes with their kind, key, file and label; edges with their kind and
evidence, which the graph already records. The Mermaid drawing and text export the spike uses are
renderings of the same data for tests; a GUI renders its own.

Where the queries are served:

- **From the operator,** for live state. The branch worker owns the graph. Suppliers, Neighborhood
  and Explain read an immutable view, so the worker can publish its current view for readers on
  other goroutines. Destinations plans and renders, and `TreeRenderer` is not safe for concurrent
  use, so a Destinations query goes through the worker's queue like any other request. A read-only
  HTTP endpoint authorized by a `SubjectAccessReview` against the `GitTarget` keeps it to people
  who may read that target.
- **From the manifest-analyzer CLI,** for a checkout. The same queries over a fresh build, with no
  cluster. Useful for onboarding, and for a GUI that works on a repository before any operator
  runs.

A Destinations answer is a preview, tied to the view it was computed on. A save that picks one
names that view's tree; if the tree moved in between, the worker plans again and the answer can
change.

## What the spike has to build

1. **Field ownership.** For a rendered field, the element that sets it last. Kustomize's origin
   annotations name a file per object, not per field. Two methods, both on the renderer that exists:
   - a counterfactual render (`TreeRenderer.RenderWith`) with one candidate element removed: the
     field changes exactly when that element supplied it. One render per candidate, on demand for
     one field, never during a graph build;
   - the dye the attribution already uses for `images:` and `replicas:`, extended to patches.

   Start with the counterfactual render: it needs no new attribution rules, and its answer is
   kustomize's own.
2. **A destinations planner** over the current view: Local, Source and Everywhere for one field,
   each planned in memory, each with its candidate view and `Settle` result.
3. **Scenarios,** each with a hand-written expectation of every destination's reach:
   - the podinfo example, with and without production's pin;
   - a component included by two of three overlays;
   - a selector patch, and an edit that changes a label it selects on;
   - a Flux inline variable edited on the deployer document;
   - a base-owned env var with no Local destination yet.
4. **The output model as the check.** For every destination of every scenario, the environments
   reported as changed are exactly those whose deployed output changes in the model, which runs
   Flux's code. A destination that reports less than the model fails the test.
5. **A JSON export** of a view and of query answers, with a golden file per corpus fixture, so a
   GUI prototype has data before any endpoint exists.

## Open questions

- **This revises the July decision,** which kept promotion in a layer above the operator and never
  let the operator write a base. Here the operator writes the base, but only as a pull request.
- **Who may ask for Source or Everywhere?** Anyone with edit rights in the observed environment,
  since review is the gate, or a separate shared-defaults role, as the July document's option C
  proposed?
- **Does Everywhere exist, or only Promote?** Overriding a production pin is a strong act. Promote,
  one environment at a time, may be the honest version.
- **What happens to later local edits of a field with an open pull request?** Update the pull
  request, warn, or leave both?
- **Is a proposal the [change proposals](../idea-change-proposals.md) concept,** with its own branch
  and one action at the end? It looks like the natural carrier.
- **What does a GUI need first?** Suppliers and Neighborhood need only the graph; Destinations needs
  the planner and field ownership. A read-only explorer could come long before editing.
