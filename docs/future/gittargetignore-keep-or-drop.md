# Keep or drop `.gittargetignore`

Status: **open question, 2026-12-08.** Nothing on this page is built. It collects what a user of the
operator gets from the in-repo ignore file, where that goes wrong, and what to change before the first
release, while there are no users to break.

## The short answer

**Keep the file, give it a narrower contract, and close the duplicate-object hole before the release.**

- **Keep it for what it is good at:** letting a team adopt a folder that also holds content no applier
  deploys (scripts, notes, a Helm chart, a scratch folder) without moving that content out of
  `spec.path`. Nothing else does that job, and dropping the file strands those folders (see
  [Why not drop it](#why-not-drop-it)).
- **Change the contract from "never read" to "never managed".** An ignored file is never planned,
  edited or written. The operator may still inspect it to keep its own writes safe.
- **Refuse a write that would create a second copy of an object an ignored file declares.** This is
  the minimum for the release. Today such a write succeeds and the applier then stops on the
  duplicate (see [the probe](#the-duplicate-object-hazard)).
- **Stop staging an empty `.gittargetignore` in every new folder.** Every refusal that can be solved
  with the file already names it.

## Who meets this file, and what they think it means

A platform team points a `GitTarget` at a folder that already exists. The folder holds manifests, and
also a chart, a script or two, and an old manifest someone kept. The operator refuses the folder with
a message like this one, taken from the layout corpus:

```text
foreign-file [solvable]: chart/templates/_helpers.tpl: foreign file chart/templates/_helpers.tpl
is not a managed manifest; remove it or name it in .gittargetignore
```

The team adds `chart/` to `.gittargetignore` and the folder is accepted. At that moment, the line can
mean three things to them:

1. **"GitOps Reverser, leave these files alone."** This is what the file does.
2. **"These files are not deployed."** False. Flux and Argo CD do not read the file, so an ignored
   manifest in a folder they apply is still applied. Flux's `.sourceignore` and `spec.ignore` *do*
   change what Flux applies, which makes this reading likely.
3. **"GitOps Reverser, leave this object alone."** False. The file hides a file, and the object it
   declares is still watched. When that object changes in the cluster, the operator writes it again,
   at its own path, next to the hidden copy.

Readings 2 and 3 are where the damage comes from. The table lists what teams put behind the file and
what happens to each today.

| What the team keeps in the folder | Does an applier deploy it? | What happens today |
| --- | --- | --- |
| Scripts, notes, a scratch folder | No | Works. This is the job the file is for. |
| A Helm chart (`Chart.yaml`, `values.yaml`, `templates/`) | Not as plain manifests | Works. |
| An old manifest kept "for reference" | Yes, in a folder Flux applies as a plain directory | Breaks: the operator writes a second copy, and the applier stops on the duplicate. |
| A manifest the team wants to hand-maintain | Yes | Breaks the same way, the next time the object changes in the cluster. |
| `deployment.json` in a folder Argo CD applies as a directory | Yes, Argo CD applies `*.json` | Breaks the same way. |

The right tool for the last three rows exists elsewhere. "Leave this object alone" is an object the
operator should not watch, which the `WatchRule`'s `objectSelector` expresses. "This file is not
deployed" belongs to the applier (`.sourceignore`, `spec.ignore`, a kustomization that does not list
the file). `.gittargetignore` is the right tool only for the first two rows.

## The duplicate-object hazard

A unit probe on `depgraph-in-production` (ecf4f2d1), run once and not committed:

| Step | State |
| --- | --- |
| The repository holds `legacy-old.yaml` with Pod `default/pod-x`, and `.gittargetignore` holds `legacy-*.yaml`. | Accepted. |
| A watch event for Pod `default/pod-x` arrives. | The operator does not see the existing file. |
| The worker commits. | No error. The tree now holds `legacy-old.yaml` **and** `default/pods/pod-x.yaml`, both declaring the same Pod. |

What the user sees next depends on the folder:

- **A plain folder Flux applies:** kustomize-controller generates a kustomization listing every
  manifest under the path, kustomize refuses a build that declares one object twice, and Flux stops
  applying the whole folder. One stale file has blocked every change in it.
- **A kustomize folder whose kustomization lists the ignored file:** the operator refuses the folder
  (a build that reads an ignored file fails). Safe, but the team is stuck until they remove the line
  or the file.

Deleting the object does not help either. The operator has no file to remove, the applier recreates
the object from the ignored file, and the recreation is a watch event that leads to the duplicate
above. This follows from the same mechanism and was not probed.

Three facts about today's guards matter here:

- **The write check compares paths.** `ignoreShadowPrecondition` in
  [plan_flush.go](../../internal/git/plan_flush.go) refuses a write whose *path* a pattern matches. An
  ignored file that declares the same *object* at another path passes.
- **Resync is no safer.** The resync flush runs through the same preconditions, so it is blind to the
  same case.
- **The dependency graph seeing both files is not a guard.** The graph holds the content of every
  file, ignored ones included, so it can count every build that reads a file. Nothing on the write
  path asks it whether a planned object is already declared in an ignored file.

The probe had no applier bound, so it does not show whether the graph's applier checks refuse the
duplicate once one is. The spec already names a related gap: a file moved off its canonical path and
ignored afterwards
([gitpath-foreign-content-stringency.md](../spec/gitpath-foreign-content-stringency.md) §4.3,
"Residual edge"). The spec defers its fix because it needs the operator to read ignored files, which
is exactly what the new contract allows.

## Recommendation in detail

### 1. Rewrite the contract

Replace "never read" with: **the operator never manages an ignored file, but may inspect it to
validate its own writes and the builds and appliers that read the folder.** The spec's §4 already
half-says this ("'Never read' governs what the operator makes of the file, not which bytes it
holds"). The new wording makes the inspection a stated permission, so the next change to the write
path does not have to rediscover which of two meanings applies.

The comment block in the bootstrap template says "files the operator must NEVER read". It changes
with the contract, or goes away with step 4.

### 2. Refuse a second copy of an ignored object (release minimum)

A write that would create an object some ignored file declares is refused, and the refusal names both
files. It applies to live writes and to resync, with or without an applier bound. The refusal offers
the team the two fixes that match what they meant:

- remove the pattern, so the operator owns the existing file (reading 1 was the intent, and the file
  holds a live object), or
- exclude the object from the `WatchRule` with an `objectSelector` (reading 3 was the intent).

Matching on the raw identity in the file is the first version, but the identity an applier applies
can differ from the one written down. Flux's `spec.targetNamespace` and Argo CD's destination
namespace both set the namespace of a document that has none. A document without a namespace
therefore matches any namespace for the same group, kind and name. That refuses more than strictly
needed and never less.

### 3. Refuse ignored Kubernetes objects in a folder an applier deploys (later, needs evidence)

Stronger: ignoring a file that declares Kubernetes objects is allowed only where the operator can see
that no applier deploys it. This turns readings 2 and 3 into a refusal at the moment the pattern is
added, instead of a broken applier later.

It needs more than the graph gives today. "No applier deploys this" is hard to prove when no applier
is bound (the usual state at first adoption), when Flux's `.sourceignore` and `spec.ignore` are not
modeled yet, or when rendering is opaque. An absent binding is not proof of safety, so the rule must
refuse when the answer is `Unknown`. That means a team cannot ignore a manifest until an applier is
bound, which is the right cost for the dangerous case, but it is a cost, and the tests below should
show it is worth it before it ships.

### 4. Stop staging the commented file

The bootstrap commit stages a `.gittargetignore` that ignores nothing, in every `GitTarget` folder of
every repository. A team that never needs it reviews it in the first pull request and carries it
forever. A team that does need it is sent to it by the refusal message. Only the bootstrap template
and the tests that expect the file change.

### Rejected: limit patterns by shape

Allowing only directory patterns and non-YAML file patterns is simple to check when the file is read,
but a directory pattern such as `legacy/` hides deployed manifests as well as `legacy-*.yaml`
does. Pattern shape and file extension cannot stand in for checking what the ignored content
declares.

## Why not drop it

| Variant | A folder with a script or a chart | Risk |
| --- | --- | --- |
| **Drop it, stay strict.** | Refused until the content moves out of `spec.path`. | Teams that do not control the folder's layout cannot adopt it in place. |
| **Drop it, tolerate every non-YAML file.** Foreign non-YAML rides along, like `LICENSE` today. | Scripts are accepted. A chart is still refused: `Chart.yaml`, `values.yaml` and `templates/*.yaml` are YAML that is not a Kubernetes manifest. | Argo CD still applies `*.json`. |
| **Drop it, add a `GitTarget` field** listing paths to leave alone. | Accepted as listed. | The same hazard, moved into the API. |

Tolerating non-YAML looks like the variant that removes complexity without stranding anyone, but it
strands the same repositories that justify keeping the file. The corpus folder
`3-expanded/argocd-applicationset-files`
([support-today.md](../../test/fixtures/gitops-layouts/support-today.md)) is refused for
`chart/Chart.yaml`, `chart/templates/deployment.yaml`, `chart/values.yaml` and per-environment values
files, all YAML. Tolerance would admit only its `_helpers.tpl`.

### The strictness does not rest on the ratchet

Spec §1 argues that accepting content is irreversible: a future feature that owns that content (for
example, wrapping loose files into a ConfigMap) could not ship without changing the meaning of files
users already have. That overstates it. Such a feature would be opt-in, and an opt-in that claims
named files changes nothing for teams that do not turn it on. What tolerance does rule out is changing
the ownership of those files by default.

The strict default stands on present reasons instead. A file the operator cannot classify may be
deployed by an applier or read by a build, and the operator cannot keep any promise about a folder
whose content it cannot model. `.gittargetignore` is how a team tells it which content is outside
that promise. Correcting §1 is a separate edit to the spec.

## What keeping it costs

- **Every window of a `GitTarget` depends on its `.gittargetignore`.** The file decides what the
  folder holds, so the graph draws it as an input of the `GitTarget`
  ([routing.go](../../internal/depgraph/routing.go)), and an edit to it, written or arriving in an
  incoming commit, closes every open window of that `GitTarget`. A team editing the file sees pending
  changes committed early. The edge is correct (the edit can change what every window's plan means),
  and edits to the file are rare. Removing the edge is not a reason to remove the feature.
- **A build that reads an ignored file fails,** and the folder is refused. The scan leaves the file
  out while kustomize would read it, and the two must agree.
- **Code.** [gittargetignore.go](../../internal/manifestanalyzer/gittargetignore.go) (375 lines), the
  scan in [tree_view.go](../../internal/git/tree_view.go), the write check, the graph edge, the
  bootstrap template, about 480 lines of unit tests and one e2e spec
  ([foreign_content_e2e_test.go](../../test/e2e/foreign_content_e2e_test.go)). The parser is go-git's
  own `.gitignore` parser, so there is no glob code of our own.

## Tests to write before choosing the final policy

Each is a use case, and together they decide between step 2 alone and steps 2 and 3:

- an ignored manifest and a watch event for its object, with a Flux applier bound to the folder as a
  plain directory
- the same, with Argo CD bound as a directory source, for a `.yaml` and a `.json` file
- the same object reaching the folder through resync
- a file moved off its canonical path and ignored afterwards
- an ignored document without a namespace, applied by a Flux `Kustomization` with `targetNamespace`
  and by an Argo CD `Application` with a destination namespace
- the object deleted in the cluster while an ignored file declares it

## Open questions

- When an applier is bound, do the graph's applier checks already refuse the probe's duplicate? The
  first two tests settle it.
- Should Argo CD's `*.json` be managed content in a folder Argo CD applies, independent of this
  decision?
- How should the operator treat a file in the folder for an object the `WatchRule` excludes? Step 2
  sends teams to the `objectSelector`, so the answer has to be clear before the refusal recommends it.

## Reference: what the file does today

The authoritative description is
[gitpath-foreign-content-stringency.md](../spec/gitpath-foreign-content-stringency.md) §4.

- A `GitTarget`'s folder belongs to the operator. A file that is not managed YAML, a build directive
  (`kustomization.yaml`), an operator file (`README.md`, `.sops.yaml`) or a harmless repository file
  (`*.md`, `LICENSE`, `.gitignore` and similar) is **foreign** and refuses the whole folder.
- `<spec.path>/.gittargetignore` lists, in `.gitignore` syntax, files the operator does not scan, plan
  or write, YAML included. Only the file at the folder's root counts; a nested copy is itself refused.
- Patterns that match everything (`*`, `*.yaml`, `**/*` and the like) refuse the folder when the file
  is read. Every planned write is checked against the patterns, and the flush is refused if a pattern
  matches a path the operator writes.
- The bootstrap commit of a new folder stages a fully commented `.gittargetignore` that ignores
  nothing.
