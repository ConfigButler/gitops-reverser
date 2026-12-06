# Spike 2.0 knowledge: corrected assumptions, facts and pitfalls

What the dependency-graph spike learned, kept apart from
[Spike 2.0](../spike-2-0-dependency-graph.md) so that document can describe the current state. Read
this before changing the graph, so a corrected assumption is not made again.

Each entry names the assumption that failed, the rule that holds instead, and the tests that hold
the code to it. Scenario names are folders and files under
`internal/depgraph/testdata/scenarios/`; a fault is a name in
[faults.md](../../../internal/depgraph/testdata/faults.md). How each was found is in the Git
history of this file.

## Assumptions that failed

### In the graph

**A document's provenance is its dependency.** Provenance says where an object came from; a
dependency is everything that can change it. A patch is the origin of nothing, a `replacements`
source also changes its target, and a rename changes every object that refers to the old name.
Rules 1 to 3 separate the two. Tests: `kustomize-overlays/patch-value-changes`,
`kustomize-replacements/source-value-changes`,
`kustomize-replacements/overlay-copies-between-base-documents`,
`kustomize-replacements/replacement-in-a-component`,
`kustomize-overlays/patch-removes-every-annotation`,
`kustomize-overlays/configmap-renamed-under-a-prefix`.

**An object's origin is the document whose name it contains.** With `namePrefix: prod-`, `web`
renders as `prod-web`, the name of another document; name matching also ignored namespace and API
group. Origins are exact: identities carry the API group, and several candidates in one file are
settled by rendering again with each one dyed. Tests: `kustomize-overlays/same-name-in-two-namespaces`,
`kustomize-overlays/prefix-renders-another-documents-name` (both also require the other document's
output to stay unreached).

**Only a document's content can change.** An added or renamed document has no node in the old
graph, so naming it by identity reached nothing. A change to a file's set of document identities
also names the file. Tests: `kustomize-overlays/document-appended-to-a-file`,
`kustomize-overlays/configmap-renamed-under-a-prefix`, `TestChangedNodes`.

**Every output has an origin or a generator.** A patch that removes `metadata.annotations` removes
kustomize's origin with it. An output with no known origin makes its build cross-object. Test:
`kustomize-overlays/patch-removes-every-annotation`.

**A file is only consumed through edges the graph draws.** A file no build, deployer or `GitTarget`
reads is a gap: the graph cannot say what applies it. Tests: `TestUnconsumedFileIsAGap`, the
incoming case "a file no GitTarget or build reads".

**A file named `kustomization.yaml` is a build file.** A Flux `Kustomization` custom resource can be
saved under that name. The graph reads its `apiVersion`, treats it as a document, and tells the
renderer the same through `TreeRenderOptions.NotABuild`. Test: the `6-hostile` corpus export.

**A `sourceRef` resolves by name.** Two clusters' folders in one tree declare same-named objects,
and resolving by name bound staging's Kustomizations to production's `GitRepository`. The graph
picks the candidate nearest in the tree. That is a stopgap until bindings go through claims
(production plan, step 4).

**The graph before a change holds every dependency the change has.** A renamed or moved deployer
applies under a deployer node the earlier graph lacks, and a new kustomization that includes an
existing root exists only in the later tree. `Reach` walks both revisions' graphs as one (rule 5).
Tests: `TestReachUsesTheGraphAfterTheChange`, `TestCorpusCoverage`.

**Whether a build is a render root is fixed.** Deleting the kustomization that includes a build
makes it a root, and its outputs appear. The including file's directory reaches the build. Test:
`TestIncludedBuildBecomesARoot`.

**A deployer's transforms can hang off the deployer node.** Every applied object reaches the
deployer node, so transforms leaving it made one applied object reach all the others (a precision
loss, not a miss). Transforms start at the declaring document and at that document as a build
renders it. Test: `TestDeployerTransformsStartAtTheDefinition`.

**The writer's `unmodelled:` features are what the graph cannot follow.** That list is what the
writer does not author. The graph keeps its own list of per-object kustomization fields; a build
with any other field is cross-object. `namePrefix` stays precise, `replacements` does not. Tests:
`kustomize-overlays/namespace-prefix-labels-and-a-patch`, `TestCrossObjectFeatures`.

**Equal content settles a node, at whatever stage.** A parent Flux `Kustomization` substitutes into
an object after kustomize renders it, so the cluster's copy changes while the rendered object does
not. A node settles only if its fingerprint covers everything downstream reads from it; a
deployer's transforms end at applied nodes fingerprinted from the transform's inputs. Tests:
`flux-substitution/parent-substitutes-into-the-child`, fault `transforms-on-rendered`.

**A deployer is its document.** A kustomize patch can move an `Application` to another path, and a
parent's substitution can rewrite a child's spec; the cluster runs the patched, substituted object.
Deployers run as instances from their entries, keyed by chain (rule 6). Tests:
`argo-app-of-apps/patch-moves-an-application`,
`flux-kustomization/name-prefix-renames-kustomizations`,
`argo-app-of-apps/three-levels-kustomize-in-the-middle`, fault `source-declarations`.

**A graph without renders is a safe, cheap graph.** It cannot see a deployer a build changes; it
passed the corpus only because the corpus had none. Removed. `Apply` is the cheap path.

**A list of kustomization fields names every input.** The list missed `configurations` and the
legacy `patchesStrategicMerge` and `patchesJson6902`. The graph draws what kustomize recorded
reading, and keeps the list as a check. Tests: `TestRecordedReadsAreListed`,
`TestKustomizationFieldsClassified`.

**Components are one level deep.** A component's features run over the build that includes it, and
so do those of every component it includes. Tests: `kustomize-replacements/two-components-deep`,
`kustomize-replacements/three-components-deep`, fault `shallow-components`.

**Reaching opaque output is an answer.** A `ResourceSet`'s output, or a chart no deployer renders,
carries a gap. Tests: `outside-the-model/*`, fault `no-opaque-gap`.

**Existence is content.** A node with the same content in both revisions still changes when what
decides whether it exists changes: a document that becomes an entry, a build that becomes a render
target. A node reached through a controls-discovery edge is never settled (rule 7). Tests:
`argo-app-of-apps/root-application-removed`, `kustomize-overlays/overlay-drops-its-base`, faults
`no-forced-settle`, `no-render-target-status`.

**Whether a deployer is applied by hand is a fact of its document.** The deployers that apply it and
the builds that read it decide it. Deleting an app-of-apps root, or a cluster root dropping one
entry, turns unchanged documents into entries. Tests:
`flux-kustomization/cluster-root-stops-listing-a-kustomization`, faults `no-entry-promotion`,
`no-entry-reads`.

**The members of a generated kustomization are separate.** Flux decodes every file under a path
without a kustomization and builds them as one; one it cannot decode fails them all. The generated
set is a node, and every member file reaches it, including one that gains an unparsable document.
Tests: `flux-kustomization/generated-build-gains-a-broken-file`,
`flux-kustomization/generated-build-file-gains-a-broken-document`, faults `no-generated-set`,
`no-member-files`.

**A file read whole changes as a file.** `ChangedNodes` names a changed document, not its file, so
an edge from a patch or chart template file to its reader was never walked. Each document carries
its file's edges. Fault: `no-whole-file-routing`.

**A build a change does not reach can be reused.** A resource document reaches its rendered objects
by provenance, never the build, so "not reached" does not mean "render unchanged". The equality of
`Apply` with `New` catches it. Fault: `stale-renders`.

**A substitution reads the variables a pattern finds.** Flux's envsubst evaluates
`${color/purple/red}` and `${color:1}` too. The graph collects variables by running Flux's evaluator
with a mapping that records every lookup; arguments are evaluated before the lookup, so the set does
not depend on values (rule 8). Tests: `flux-substitution/expressions-beyond-a-plain-variable`, fault
`token-pattern`.

**An object's substitution inputs are the variables it uses.** kustomize-controller substitutes only
when the loaded variables are not empty, or with `substituteStrategy: Always`. With an empty source,
`${color:=red}` stays as written; adding any variable turns it into `red`. Whether the substitution
runs is an input of every object holding a `$`, and when a source can switch it, every source
reaches every such object. An invalid variable name fails every object, so it is a gap. Tests:
`flux-substitution/unused-variable-switches-substitution-on`, fault `no-substitution-activation`.

**A deployer's `spec.components` is a transform parameter.** kustomize-controller appends the
components to the kustomization it builds, and Argo CD does the same for
`source.kustomize.components`. The graph builds the path with the components appended, as its own
build node, and every file that build records reading reaches it (rule 9). Tests:
`flux-kustomization/spec-components-join-the-build`, fault `no-component-build`.

**An Argo CD directory source applies YAML.** The repo server reads `*.yaml`, `*.yml`, `*.json` and
`*.jsonnet`; a JSON file holds one object, and a `.jsonnet` file is evaluated. Tests:
`argo-directory/json-manifests-then-jsonnet`, fault `yaml-only-directories`.

**A gap at an opaque renderer covers its inputs.** Only what the graph knew of reached a plugin's
gap. A config management plugin runs over a copy of the whole repository, and Jsonnet imports reach
past the source path, so both depend on `file:./**`, which every change names (rule 10). Tests:
`outside-the-model/argo-plugin-reads-any-file`, fault `plugin-path-only`.

**What an Argo CD folder holds decides how it is rendered.** Only without an explicit type. The
repo server normalizes the source; any `kustomize`, `helm`, `directory` or `plugin` options left make
the type explicit, and an explicit directory over a kustomize folder is rendered as a directory.
Tests: `argo-source-type/explicit-directory-over-a-kustomization`, fault `detected-type-first`.

**A directory source applies each file's documents.** The repo server generates an Application's
manifests as one: a JSON file that is not one object with a kind, or a YAML document that does not
decode after an object (or anywhere, in a file holding a manifest header), fails every source. The
Application's manifest generation is a node every applied object hangs off, reached by a file that
fails, is skipped, or holds what the graph cannot read (rule 11). Tests:
`argo-directory/json-file-breaks`, `argo-directory/yaml-manifest-breaks`,
`argo-directory/one-broken-document`, `argo-directory/json-file-two-objects`,
`argo-directory/non-manifest-skipped`, fault `no-generation-failure`.

**A directory's membership is the files under it.** When the type was detected, the files that
decide it are membership too: renaming `kustomization.yaml` turns a build into a directory, and a
patch file the build only read becomes an applied object. Those files reach the manifest
generation. Tests: `argo-source-type/kustomization-renamed-away-and-back`, fault `no-type-files`.

**Include and exclude match like a shell.** Argo CD matches them with `gobwas/glob` compiled with no
separators, over the path relative to the source: `*` crosses `/`, `{a,b}` nests anywhere, and a
pattern without a slash does not match a file in a subfolder by its name. Tests:
`argo-directory/include-crosses-folders`, `TestArgoGlob_MatchesArgoCDGlobLibrary`, fault
`base-name-glob`.

**A file's objects are applied while its documents are.** A file holding
`+argocd:skip-file-rendering` anywhere, in a comment included, is left out. Tests:
`argo-directory/skip-marker`, fault `no-skip-marker`.

**A gap at a deployer is reached by what reaches the deployer.** A gap must be reached by an edit of
the file it is about. An explicit directory over a kustomize folder applies `kustomization.yaml` as
an object the graph does not read as a document, so its gap hangs off that file. Test:
`argo-source-type/explicit-directory-applies-the-kustomization`.

**What a deployer applies settles when its content is equal.** Not when whether the deployer exists
is in question: a root Application whose generation fails applies nothing, and its children run
nothing. A forced applied object forces everything it reaches. Tests:
`argo-app-of-apps/root-directory-breaks`, fault `no-forced-children`.

**A deployer's source is something it reads.** It decides which tree the deployer applies, so
whether each applied object exists, and whether what the deployer held stops being claimed (a build
or document beneath it then becomes an entry). The source reaches every applied object as
controls-discovery. Tests: `flux-bootstrap/source-points-at-another-repository`,
`flux-bootstrap/parent-loses-its-source`, fault `no-source-binding`.

**`targetNamespace` sets namespaces.** kustomize-controller applies it with kustomize's namespace
transformer, which also renames every Namespace object to it. Tests:
`flux-bootstrap/target-namespace-renames-the-namespace`, fault `namespace-object-kept`.

**A render target's deployers decide their own chains.** A bootstrap decides them too: with one, the
other deployers run as its children; without it, as roots. Removing the bootstrap's document changes
the chain of every object they apply. Tests: `flux-bootstrap/bootstrap-removed`, fault
`no-bootstrap-edges`.

### In the output model

**The model can read a directory through the parsed documents.** The parser silently drops a
document it cannot read, so a broken file looked like one object fewer, and the model agreed with
the graph. The model decodes as the repo server does (`splitYAMLOrJSON` with the Kubernetes
YAML-or-JSON decoder) and expands Lists.

**A failed deployer stops claiming.** What a failed deployer applied stays in the cluster, child
deployers included, and keeps deploying. The model claims everything beneath a failed deployer
(`claimBeneath`), as the graph does.

**A bootstrap reads the first object of its name.** Staging's bootstrap read production's
`GitRepository flux-system`. The model looks in its entry's own build first. Test:
`flux-bootstrap/two-clusters-same-source-name`.

**An oracle written from the controllers' documentation, or sharing the graph's helpers, is
independent.** Reading deployers from their source documents, or finding files and variables with
the graph's `isYAMLPath` and `tokenNames`, gave the model the graph's blind spots. The model runs
Flux's own generator and substitution, selects files with the repo server's pattern, collects
variables with Flux's evaluator, and fingerprints an unobserved output with everything its renderer
could read.

**A change the oracle does not see changed nothing.** An output the model does not compute (a
chart, a `ResourceSet`) is `unobserved`, and only a gap covers a change to it.

**Error messages are values.** Flux errors held the per-run temporary directory, so an unrelated
commit "changed" a failing deployer. Error values are normalized.

### In the checks

**A reached gap covers every missed output.** The caller's fallback is scoped to a `GitTarget` or a
window, so the checks are too: a gap excuses an output only when its node reaches the output's, the
output's reaches it, or it sits at the output's producer or a deployer above it in its chain
(`gapAttribution`). Excusing every miss hid misses in both the graph and the model.

**Never skipping a dependent window pair proves the graph complete.** The 36 pairs edit no patch, no
replacement source and no colliding name. The described scenarios are the check that needs no
windows.

**A read set says when the reference must replan.** A file that does not exist is never read, so a
new `.gittargetignore` hiding the window's file looked harmless while replanning refuses the write.
The reference replans every incoming commit. Tests:
`TestIncomingCommit_IgnoreFileHidingTheWindowsFileRefusesIt`, the selection case "a .gittargetignore
hiding the window's file".

**A YAML file no render root reads is deployed on its own.** Flux and Argo CD build a kustomize
directory and apply only what it lists, so the view leaves out a file with a kustomization above it.
Tests: `TestRenderedView_UnlistedFileUnderKustomizationIsNotDeployed`,
`TestIncomingCommit_KustomizationLeavingOutTheFileChangesTheWindow`.

**A loop to `manifestedit.DocumentCount` visits every document.** `DocumentCount` skips empty
documents and `DocumentBody` indexes them, so a file holding `---` twice lost its last document.
The writer does not pair the two. Tests: `TestParseDocumentsKeepsDocumentsAfterAnEmptyOne`,
`TestRenderedView_EmptyDocumentKeepsTheLast`.

**A window's writes can be planned as they arrived.** Handed a delete and a recreate of one object,
`planBatch` deletes the file and drops the recreate. The branch worker keeps one write per object,
the last (`openWindow.add`), so the harness plans a window the same way (`lastWritePerObject`).
Test: `TestLastWritePerObject`.

**A plain document is deployed from its file.** A delete and a recreate can move an object to
another file of the same folder; a folder's deployer applies every file of the folder, so the
harness keys a plain document by its identity. Test: `TestDeployedKey`.

**More seeds explore more.** A random model over a fixed layout explores combinations of one
structure. The structure generator composes the layout itself, and half its commits change a
deployer or a substitution source, because the commits that matter (a variable added to an empty
source) were rare among uniform mutations. `DEPGRAPH_GEN_FAULTS=1` keeps it honest.

### In cost

**An update costs what it renders.** Renders were 32 of 643 ms; the rest was reference resolution
and YAML round trips over every deployer. Profile before reasoning about where an update spends its
time ([performance](dependency-graph-performance.md#how-an-update-takes-pieces-over)).

**A render costs one kustomize build.** Each render through the analyzer's seam parsed every
kustomization and wrote the whole tree into a new filesystem, so a graph build grew with roots
times files. `TreeRenderer` parses once and keeps one prepared filesystem per variant. Test:
`TestTreeRenderer_ReusedTreeRendersAsFresh`.

### In kustomize and the analyzer

**A merging generator changes the name others refer to.** A `configMapGenerator` with
`behavior: merge` or `replace` keeps the resource's name with no hash suffix, also with
`disableNameSuffixHash: false`. It is per-object. Test:
`kustomize-generators/generator-merges-into-a-resource` (the Deployment referring to the ConfigMap
stays unreached).

**An origin naming a builtin means a generated object.** When a patch removes an object's
annotations, kustomize writes an origin naming the kustomization and `PatchTransformer`. Only a
builtin whose name ends in `Generator` counts. Test: `kustomize-overlays/patch-removes-every-annotation`.

**The analyzer records the generator of every generated object.** `GeneratedIn` is set only for
`configMapGenerator` output, which is all the writer needs. The renderer seam reports `GeneratedBy`
for every generator. Test: the `kustomize-overlays` export.

**Every render target can be built.** The analyzer's render targets include `kind: Component`
directories, which build only inside an including build. `TreeRenderer.RenderTargets` leaves them
out; the analyzer's own `renderTargets`, which the writer uses, still lists them. Test:
`kustomize-replacements/replacement-in-a-component`.

## Facts verified, so not to re-derive

Flux (kustomize-controller and `fluxcd/pkg`):

- An inline `postBuild.substitute` variable overrides every `substituteFrom` source; later
  `substituteFrom` sources override earlier ones. A label or an annotation
  `kustomize.toolkit.fluxcd.io/substitute: disabled` skips the object (`kustomize_varsub.go`).
- A `substituteFrom` source has two influences: its existence (a missing, non-optional source fails
  the whole apply) and its values (only objects carrying a token it can fill).
- `SubstituteVariables` runs only when `spec.postBuild` is set, and substitutes only when the loaded
  variables are not empty or `substituteStrategy` is `Always`. Every variable name is checked
  against `^[_[:alpha:]][_[:alpha:][:digit:]]*$` before any object is substituted.
- Substitution is non-strict by default: a variable no source sets becomes empty. `$color` without
  braces is not substituted.
- The generated kustomization lists only `.yaml` and `.yml` files (`scanManifests`).
  `GenerateManifest` fails when a file under the path holds a document without a name, such as a
  renamed kustomization file, and the whole Kustomization fails.
- `spec.components` are appended to the kustomization at the path, generated or not; with
  `ignoreMissingComponents`, a component directory that does not exist is skipped.
- `GenerateManifest` works only on disk, through a secure on-disk filesystem. Flux's `Build` resets
  kustomize's global OpenAPI schema, which races with builds in other goroutines; the output model
  builds with the analyzer's renderer instead.
- `targetNamespace` runs through kustomize's namespace transformer, which renames a Namespace
  object to the namespace it sets.

kustomize and the analyzer:

- Kustomize can build a base that a root also includes. The analyzer's render roots are only the
  kustomizations no other kustomization references, so a deployer that applies an included
  directory needs its own build.
- Kustomize keeps an annotation a source document carries unless a transformer removes it. The
  traced-origin render relies on this, and links every candidate when the annotation does not
  arrive.
- The analyzer reads only the `path` of kustomize's origin annotation, which names a file, not a
  document. Several documents of one kind in one file are ambiguous by origin alone.
- Kustomize probes every name a kustomization file may have (`kustomization.yaml`,
  `kustomization.yml`, `Kustomization`) by reading it; a failed read is a probe of the directory,
  not a dependency on a file.
- Kustomize stops reading at the first error, so the files a failed build recorded reading are a
  prefix of what it lists.
- `FixKustomization` moves `bases` into `resources`, but not the legacy patch fields:
  `FixKustomizationPreMarshalling` does, and it needs a filesystem.

Argo CD, at the pinned checkout (`external-sources/argo-cd`, `3cbae653`):

- The directory source matches `^.*\.(yaml|yml|json|jsonnet)$` (`findManifests`) and refuses a JSON
  file with more than one object.
- `NormalizeSource` drops `kustomize` and `helm` options that are all zero, and a `directory` that
  sets none of `recurse`, `jsonnet`, `include` and `exclude` (its `IsZero` ignores the last two;
  `NormalizeSource` keeps them). More than one explicit type is an error, "multiple application
  sources defined".
- Without an explicit type, `discovery.Discover` looks at the top level only: a name ending in
  `Chart.yaml` makes Helm, a kustomization file makes Kustomize, the last one the walk meets
  winning. A configured plugin's discovery runs first; the spike assumes none.
- `getObjsFromYAMLOrJSON`: a document that does not decode fails the generation if an object
  decoded before it; otherwise only if the file holds `apiVersion:`, `kind:` and `metadata:`
  anywhere, and else the whole file is skipped, its later documents too. Decoding needs a kind, not
  an apiVersion. A JSON value that is not an object with a kind is next tried as an OCI image
  manifest, and then appended partly decoded. `GenerateManifests` expands Lists item by item.
- A config management plugin receives the whole repository, unless its configuration opts into the
  paths of the `manifest-generate-paths` annotation (`runConfigManagementPluginSidecars`).

## Open observations

- **The writer edits a file no build lists.** When a new kustomization stops listing a file, a
  window can still plan a write to it, and nothing refuses it. Whether the writer should refuse or
  warn is the writer's question, not the graph's.
- **Where `Settle` still widens.** A deployer's definition is one node, a patch is read whole, an
  overlay can shadow a base field, and a cluster input's existence gates a whole apply. A deployer
  whose existence is in question (an edit of a file its directory skips, or of its source) forces
  everything it applies. A re-render of the reached builds, compared object by object, would settle
  most of these.
- **A self-applied copy's source is not bound.** A bootstrap with a `targetNamespace` applies a copy
  of itself and its `GitRepository` into that namespace. The graph finds no `GitRepository` there
  and records a gap; the model runs the copy. Bindings through claims (production plan, step 4)
  replace both.
- **What the model does not render.** Helm releases, Flux `patches` and `images` on a
  `Kustomization`, and substitution from cluster objects.
- **The analyzer's `renderTargets` lists components.** It costs the writer nothing, because a
  component directory holds no resources it writes. A separate change can decide whether the writer
  drops them too.
- **A substituted folder can be written back over its token.** The baseline accepts
  `flux-cluster-inputs/apps/frontend` as a kustomize folder although its Deployment carries
  `${region}`. Only the render-versus-live fence keeps the live value from being written over the
  token, and no test covers it (production plan, step 6).

## Pitfalls

In the graph's code:

- Objects are never modified once made: pieces an update takes over share them between graphs.
  Change a copy (`copyObject`, `DeepCopy`), never an object from the state.
- A piece reads the state only through the builder's accessors (`content`, `exists`, `lookup`,
  `object`, `pathsUnder`, `fileReadsOf`, ...), which record the input it read. A piece that reads
  `b.s` directly is taken over when that input changes, and `Apply` drifts from `New` (faults
  `unrecorded-lookup`, `unrecorded-listing`, `value-blind`).
- A lookup that finds nothing is an input too: adding the object it names must draw the reader
  again (scenario `flux-kustomization/source-appears-later`).
- A transform setting that changes what a deployer makes of an object must enter `transform.key`
  and `transform.signature`, or `Apply` takes over a stale result (fault
  `transform-key-without-vars`, `TestTransformSignatureCoversEveryField`).
- Draw by key what a file or a build holds many of: one piece per document, rendered object and
  applied object. A piece per file redraws a file of a hundred deployers for an edit of one.
- The graph keeps the bytes it is given. A test that derives a tree from another must copy before
  it appends: `append` on a sub-slice wrote into the tree a graph still held, and the old builder
  hid it by parsing every update again.
- A kustomize-rendered object can hold Go `int` values. `unstructured.DeepCopy` and
  `unstructured.NestedMap` panic on them: copy through JSON, and read with `NestedFieldNoCopy` (the
  graph's `nested`).
- The analyzer's `groupOf("v1")` returns `"v1"`, not the empty core group. The graph's copy in
  `internal/depgraph/helpers.go` returns `""`; do not swap one for the other.
- A loop over `manifestedit.DocumentBody` splits the file again for every index, which is quadratic.
  Use `manifestedit.DocumentBodies`.
- `planBatch` assumes one write per object. A new caller must collapse a window's writes first, or a
  delete followed by a recreate loses the recreate.
- A refusal for a plain-folder window can name a path the plan does not edit: the ignore-file case
  names `team-a/configmaps/settings.yaml` while the plan edits `teams/a/settings.yaml`.

In tests and fixtures:

- `name: n` parses as the boolean `false`, and `name: y` as `true` (YAML 1.1). Use longer names.
- A scenario reduced from a generated failure can lose what made it fail. Switch the fault on and
  check the scenario catches it before calling it a regression test.
- A probe can run inside a package without touching its files: write the test to a scratch
  directory and load it with `go test -overlay`.

In the repository's checks:

- No `nolint` for `gocognit` or `cyclop`: split the function. `recvcheck` refuses a type with both
  pointer and value receivers. `exhaustive` checks map literals too: build an enum-keyed map with
  `make`, and use `if` for a partial match on a node kind. `task fmt` does not fix `golines`.
- `hack/doccheck` reads tracked files, so stage a new document before linking to it, and it resolves
  a path in a Go comment from the repository root (`internal/depgraph/testdata/...`).
