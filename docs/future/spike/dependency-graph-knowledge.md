# Spike 2.0 knowledge: facts, corrected assumptions and pitfalls

What the dependency-graph spike learned along the way, kept apart from the
[design and plan](../spike-2-0-dependency-graph.md) so that document can describe the current
state. Read this before changing the graph, so a corrected assumption is not made again. Three
outside reviews raised most of it: the first of `a1b05229`, the second of `3390b09b`, the third of
`3858e2b1`. Their findings are scenarios now, under
`internal/depgraph/testdata/scenarios/`, filed by use case like every other scenario; the first
review's raw evidence was removed from the tree once every finding was a scenario, and is in the
history at `3390b09b`, `docs/future/spike/dependency-graph-review/`.

Each entry says what was assumed, what is true, how it was found, and which test now holds the code
to it. `Update`, in the older entries, is what is now `(*Graph).Apply`. The tests named here live in
[internal/depgraph](../../../internal/depgraph/graph.go) and in `internal/git`.

## Assumptions that turned out wrong

### In the graph's design

**"A document's provenance is its dependency."** The graph drew an edge from a document to the
objects kustomize names it the origin of, and a change to the document followed only those edges.
Provenance says where an object came from; a dependency is everything that can change it. A patch is
the origin of nothing, a `replacements` source also changes its target, and a rename changes every
object that refers to the old name. Found by the branch review (findings 1 and 3), and by its
relatives while fixing them. Held by the scenarios `kustomize-overlays/patch-value-changes`,
`kustomize-replacements/source-value-changes`,
`kustomize-replacements/overlay-copies-between-base-documents`,
`kustomize-replacements/replacement-in-a-component`,
`kustomize-overlays/patch-removes-every-annotation` and
`kustomize-overlays/configmap-renamed-under-a-prefix`.

**"An object's origin is the document whose name it contains."** Matching picked one document of the
origin file by kind and by the rendered name containing the document's name. It ignored the
namespace and the API group, and `namePrefix: prod-` made `web` render as `prod-web`, the name of
another document. Two candidates collapsed into one, and the other document reached nothing. Found
by the review (finding 2). Origins are now exact: identities carry the API group, and several
candidates are settled by rendering again with each candidate dyed. Held by
`kustomize-overlays/same-name-in-two-namespaces` and
`kustomize-overlays/prefix-renders-another-documents-name`, which also require the other document's
output to stay unreached.

**"Only a document's content can change."** `ChangedNodes` named added and removed documents by
their new and old identities. A document added to a file, or a renamed one, then had no node in the
old graph, so nothing was reached: the new object and the objects whose references changed were
missed. An identity change is a structure change and now also names the file. Held by
`kustomize-overlays/document-appended-to-a-file` and
`kustomize-overlays/configmap-renamed-under-a-prefix`, and by `TestChangedNodes`.

**"Every output has an origin or a generator."** A patch that removes `metadata.annotations`
removes kustomize's origin with it. The object then came from no known document. Such an output
now makes its build cross-object. Held by `kustomize-overlays/patch-removes-every-annotation`.

**"A file is only consumed through edges the graph draws."** A file no build, deployer or
GitTarget reads looked the same as a file whose changes affect nothing. It is now a gap: the graph
cannot say what applies it. Held by `TestUnconsumedFileIsAGap` and the incoming case "a file no
GitTarget or build reads".

**"A file named `kustomization.yaml` is a build file."** The hostile fixture saves a Flux
`Kustomization` custom resource under that name; the analyzer's parse treated it as a build and
the build failed. The graph reads its `apiVersion` and treats it as a document, and it tells the
renderer seam the same through `TreeRenderOptions.NotABuild`. Held by the `6-hostile` corpus
export.

**"A `sourceRef` resolves by name."** In `flux-monorepo`, `clusters/staging` and
`clusters/production` declare same-named objects, and resolving `sourceRef: flux-system` by name
bound staging's Kustomizations to production's GitRepository. The graph now picks the candidate
nearest in the tree, which is a stopgap; deployment context is still missing (plan, Next).

**"The graph of the tree before a change holds every dependency the change has."** A renamed or
moved Flux `Kustomization` or Argo CD `Application` applies its objects under a deployer the
earlier graph has no node for, and a new kustomization that includes an existing root is drawn
only in the later tree. Found by the corpus coverage generator: every renamed deployer was a miss.
`Reach` now walks both revisions' graphs as one. Held by `TestReachUsesTheGraphAfterTheChange` and
`TestCorpusCoverage`.

**"Whether a build is a render root is fixed."** A build another kustomization includes is not a
root. Deleting the including kustomization makes it one, and its outputs appear. Found by the
generator, in `flux-monorepo`'s `clusters/<name>/flux-system`. The including file's directory now
reaches the build. Held by `TestIncludedBuildBecomesARoot`.

**"A deployer's transforms can hang off the deployer node."** The deployer node is reached by every
object it applies. With its `targetNamespace` and inline-substitution edges leaving the same node,
a change to one applied object reached all the others. Found by the generator's precision count,
not as a miss. The transforms now start at the declaring document and at that document as a build
renders it. Held by `TestDeployerTransformsStartAtTheDefinition`.

**"The writer's `unmodelled:` features are what the graph cannot follow."** A build's caption lists
the features the writer does not author, such as `namePrefix` or `configMapGenerator-name-hash`.
That is not the graph's question. The graph keeps its own list of per-object kustomization fields,
and a build with any other field is cross-object. A `namePrefix` build stays precise; a
`replacements` build does not. Held by `kustomize-overlays/namespace-prefix-labels-and-a-patch` and
`TestCrossObjectFeatures`.

**"Equal content settles a node, at whatever stage."** `Settle` stopped at a rendered object that
both revisions held the same. A parent Flux `Kustomization` then substitutes into that object
before it lands, so what the cluster gets changed while the rendered object did not. A node may
settle only if its fingerprint covers everything downstream reads from it. Found by the review of
`a1b05229` (finding 1). A deployer's transforms now end at applied nodes, fingerprinted from the
transform's inputs. Held by `flux-substitution/parent-substitutes-into-the-child` and the fault
`transforms-on-rendered`.

**"A deployer is its document."** Deployers were read from their source documents. A kustomize patch
can move an `Application` to another path, and a parent's substitution can rewrite a child's spec;
the cluster runs the patched, substituted object. Found by the review (finding 4). Deployers now run
as instances from their entries, keyed by chain. Held by
`argo-app-of-apps/patch-moves-an-application`,
`flux-kustomization/name-prefix-renames-kustomizations`,
`argo-app-of-apps/three-levels-kustomize-in-the-middle` and the fault `source-declarations`.

**"A graph without renders is the safe cheap graph."** The first round measured it as sound over
the corpus, and the production plan built on it. It cannot see a deployer a build changes, so it
was sound only because the corpus had no such deployer. Removed; `Update` is the cheap path.

**"A list of kustomization fields names every input."** It forgot `configurations`, and the legacy
`patchesStrategicMerge` and `patchesJson6902`, which `FixKustomization` leaves where they are. Found
by the review (finding 2) and by the recorded-reads check. The graph now also draws what kustomize
recorded reading, and `TestRecordedReadsAreListed` and `TestKustomizationFieldsClassified` keep the
list itself complete.

**"Components are one level deep."** A component's features run over the build that includes it,
and so do those of every component it includes. Found by the review (finding 3). Held by
`kustomize-replacements/two-components-deep`, `kustomize-replacements/three-components-deep` and
the fault `shallow-components`.

**"Reaching opaque output is an answer."** A `ResourceSet`'s output was a node a change reached,
with nothing to say the answer was incomplete. Opaque output now carries a gap, and so does a chart
no deployer renders. Found by the review (finding 5). Held by `outside-the-model/*` and the fault
`no-opaque-gap`.

**"Existence is content."** A node whose content is the same in both revisions was settled even
when what decides whether it exists changed: a document that becomes an entry, a build that becomes
a render target while rendering the same objects. A node reached through a controls-discovery edge
is never settled. Found by the output model and the generator. Held by
`argo-app-of-apps/root-application-removed`, `kustomize-overlays/overlay-drops-its-base` and the
faults `no-forced-settle` and `no-render-target-status`.

**"Whether a deployer is applied by hand is a fact of its document."** It is decided elsewhere: by
the deployers that apply it, and by the builds that read it. Deleting an app-of-apps root, or a
cluster root's dropping one entry, makes documents nothing changed into entries. Found by the
output model over the corpus. Held by `flux-kustomization/cluster-root-stops-listing-a-kustomization` and the faults
`no-entry-promotion` and `no-entry-reads`.

**"The members of a generated kustomization are separate."** Flux decodes every file under a path
without a kustomization and builds them as one: one it cannot decode fails them all. Found by the
output model. Held by `flux-kustomization/generated-build-gains-a-broken-file` and the fault `no-generated-set`.

**"A file read whole changes as a file."** `ChangedNodes` names a changed document, not its file,
so an edge from a patch or a chart template file to its reader was never walked. Found by the
scenarios. Each document now has its file's edges. Held by the fault `no-whole-file-routing`.

**"A build a change does not reach can be reused."** `Update` reused the render of every build the
change did not reach, and a resource document reaches its rendered objects by provenance, never the
build. Found by the check that `Update` equals `New`. Held by the fault `stale-renders`.

**"A substitution reads the variables a pattern finds."** The graph matched `${name}` and its
defaults with a regular expression. Flux's envsubst evaluates more: `${color/purple/red}` and
`${color:1}` look up `color` too, and a source that changes it changes the output, which neither
traversal reached. The graph now collects a substitution's variables by running Flux's own
evaluator with a mapping that records every lookup. Every argument is evaluated before its variable
is looked up, so the set does not depend on the values. Found by the review of `3390b09b`
(finding 1). Held by `flux-substitution/expressions-beyond-a-plain-variable` and the fault `token-pattern`.

**"An object's substitution inputs are the variables it uses."** kustomize-controller substitutes
only when the variables it loaded are not empty, or with `substituteStrategy: Always`. With an empty
source, `${color:=red}` is applied as written; adding any variable to the source turns it into
`red`, although no variable the object uses changed. Whether the substitution runs is now an input
of every object it can change (one holding a `$`), and when a source can switch it, every source
reaches every such object. A variable name Flux refuses fails every object, so it is a gap. Found by
the review of `3390b09b` (finding 2). Held by `flux-substitution/unused-variable-switches-substitution-on` and the fault
`no-substitution-activation`.

**"A deployer's `spec.components` is a transform parameter."** Treated as one, it kept the applied
objects from settling but gave the component's files no edge to anything: a change to the
component reached neither traversal. kustomize-controller appends the components to the
kustomization it builds; Argo CD does the same for `source.kustomize.components`. The graph now
builds the path with the components appended, as its own build node, and draws every file
kustomize recorded reading onto it. Found by the review of `3390b09b` (finding 3). Held by
`flux-kustomization/spec-components-join-the-build` and the fault `no-component-build`.

**"An Argo CD directory source applies YAML."** The repo server reads `*.yaml`, `*.yml`, `*.json`
and `*.jsonnet`; a JSON file holds one object, and a `.jsonnet` file is evaluated. A change to a
JSON manifest reached only its file node, and the oracle did not see it either. Found by the review
of `3390b09b` (finding 4). Held by `argo-directory/json-manifests-then-jsonnet` and the fault
`yaml-only-directories`.

**"A gap at an opaque renderer covers its inputs."** A plugin's gap sat on the Application, and
only what the graph knew of reached it: a file in the plugin's path that holds no manifest did not.
An unknown renderer depends on every file it could read. A config management plugin runs over a
copy of the whole repository, and Jsonnet imports reach past the source path, so both now depend on
`file:./**`, which every change names. Found by the review of `3390b09b` (finding 5). Held by
`outside-the-model/argo-plugin-reads-any-file` and the fault `plugin-path-only`.

**"What an Argo CD folder holds decides how it is rendered."** Only without an explicit type. The
repo server normalizes the source, then any `kustomize`, `helm`, `directory` or `plugin` options
left make the type explicit, and an explicit directory is rendered as a directory over a folder
that holds a kustomization or a chart. The graph and the output model both built the
kustomization, so an edit the kustomization would have pinned looked like no change to either.
Found by the review of `3858e2b1` (finding 1). Held by
`argo-source-type/explicit-directory-over-a-kustomization` and the fault `detected-type-first`.

**"A directory source applies each file's documents."** The repo server generates an Application's
manifests as one: a JSON file that is not one object with a kind, or a YAML document that does not
decode after an object (or anywhere, in a file holding a manifest header), fails every source of the
Application. A broken file reached only its own documents. The graph now draws the Application's
manifest generation as a node every applied object hangs off, which a file that fails, is skipped,
or holds what the graph cannot read reaches. Found by the review of `3858e2b1` (finding 2). Held by
`argo-directory/json-file-breaks`, `argo-directory/yaml-manifest-breaks`,
`argo-directory/one-broken-document`, `argo-directory/json-file-two-objects`,
`argo-directory/non-manifest-skipped` and the fault `no-generation-failure`.

**"A directory's membership is the files under it."** When the type was detected, the files whose
presence decides it are membership too: renaming `kustomization.yaml` turns a kustomize build into
a directory, and the patch file the build only read becomes an applied object of its own. The
folder's membership node reached the Application, not that object. Generated seed 1951; reduced, it
passed until the overlay's `namePrefix` was put back, because the build's object and the patch's
object otherwise share a key. Held by `argo-source-type/kustomization-renamed-away-and-back` and the fault
`no-type-files`.

**"Include and exclude match like a shell."** Argo CD matches them with `gobwas/glob` compiled with
no separators, over the path relative to the source: `*` crosses `/`, `{a,b}` nests anywhere, and
a pattern without a slash does not match a file in a subfolder by its name. Both the graph and
the model matched a slash-free pattern against the file name, with `path.Match`. Found while
checking the review's conformance list against the source. Held by
`argo-directory/include-crosses-folders`, `TestArgoGlob_MatchesArgoCDGlobLibrary` and the fault
`base-name-glob`.

**"A file's objects are applied while its documents are."** A file holding
`+argocd:skip-file-rendering` anywhere, a comment included, is left out. Held by
`argo-directory/skip-marker` and the fault `no-skip-marker`.

**"A gap at a deployer is reached by what reaches the deployer."** A gap must be reached by an
edit of the file it is about. An explicit directory over a kustomize folder applies
`kustomization.yaml` as an object, which the graph does not read as a document; its gap sat on the
Application, and an edit of the kustomization reached only the build. Generated seed 1243. Held by
`argo-source-type/explicit-directory-applies-the-kustomization`.

**"A member of Flux's generated kustomization reaches it through its documents."** A document that
does not parse is no node: a file that gains one changes no document the graph holds. Every member
file now reaches the set. Generated seed 334, found by the new break-file mutation. Held by
`flux-kustomization/generated-build-file-gains-a-broken-document` and the fault `no-member-files`.

**"Settle may settle what a deployer applies when its content is equal."** Not when whether the
deployer exists is in question. A root Application whose generation fails applies nothing, and the
children it applied run nothing; their objects are the same in both graphs, so `Settle` stopped at
them. A forced applied object now forces everything it reaches. Found once gaps stopped excusing
every miss. Held by `argo-app-of-apps/root-directory-breaks` and the fault `no-forced-children`.

**"A deployer's source is something it reads."** It decides which tree the deployer applies, and so
whether each applied object exists, and whether what the deployer held stops being claimed: a build
or a document beneath it becomes an entry of its own. The source now reaches every applied object as
controls-discovery, and is an origin of the edges that keep a claimed entry from being one. Found
once gaps stopped excusing every miss (flux-helmrelease), and then by the generator (seed 95). Held
by `flux-bootstrap/source-points-at-another-repository`, `flux-bootstrap/parent-loses-its-source`
and the fault `no-source-binding`.

**"targetNamespace sets namespaces."** kustomize-controller applies it with kustomize's namespace
transformer, which also renames every Namespace object to it. The graph's transform kept the
Namespace's name. Held by `flux-bootstrap/target-namespace-renames-the-namespace` and the fault
`namespace-object-kept`.

**"A render target's deployers are what decides their chains."** A bootstrap decides it too: with
one, the other deployers run as its children; without it, as roots. Removing the bootstrap's
document changes the chain of every object they apply, with no declaration of theirs changed.
Held by `flux-bootstrap/bootstrap-removed` and the fault `no-bootstrap-edges`.

### In the output model

**"The model reads a directory's YAML through the parsed documents."** The parser silently drops a
document it cannot read, so a broken file looked like a file with one object fewer, and the model
agreed with the graph that only that object went away. The model now decodes as the repo server
does (`splitYAMLOrJSON`, with the Kubernetes YAML-or-JSON decoder), and expands Lists.

**"A failed deployer stops claiming."** The model dropped a failed Argo CD Application's claim on
its files, and claimed one level of a failed build's resources, so a child Application, a nested
build's member or a build a child Kustomization applied became an entry applied by hand. In the
cluster, what a failed deployer applied stays, child deployers included, and keeps deploying. The
model now claims everything beneath a failed deployer (`claimBeneath`), as the graph did.

**"A root's bootstrap reads the first object of its name."** The model looked a source up in what
the tree had deployed, then in every render target in directory order, so staging's bootstrap read
production's `GitRepository flux-system`. It now looks in its entry's own build first. Held by
`flux-bootstrap/two-clusters-same-source-name`.

### In the checks

**"A reached gap covers every missed output."** The scenario and corpus checks excused every miss of
a change that reached any gap, so a gap in one application excused a miss in another. The caller's
fallback is scoped to a `GitTarget` or a window, so the checks are too: a gap excuses an output only
when its node reaches the output's, the output's reaches it, or it sits at the output's producer or
a deployer above it in its chain (`gapAttribution`). Scoping it exposed nine misses, five in the
graph and four in the model, all listed above. Raised by the review of `3858e2b1`.

**"Never skipping a pair the reference calls dependent proves the graph complete."** The 36 pairs
edit no patch, no replacement source and no colliding name, so the result could not see the misses
above, and the reference shared one of them. The precision scenarios, once change coverage
cases, are a second, independent check that needs no windows.

**"A read set says when the reference must replan."** `incoming` skipped the replan when a commit
touched none of the files the window's plan read. A file that did not exist was never read, so a
new `.gittargetignore` hiding the window's file looked harmless to both the reference and the
graph, while replanning refuses the write. Found by the review. The reference now replans every
incoming commit. Held by `TestIncomingCommit_IgnoreFileHidingTheWindowsFileRefusesIt` (the read set says "not
read", the replan fails) and the selection case "a .gittargetignore hiding the window's file".

**"A YAML file no render root reads is deployed on its own."** `RenderedView` deployed such a file
even inside a kustomize directory that does not list it, and so it also deployed every patch
file. Flux and Argo CD build such a directory and apply only what it lists. The view now leaves out
a file with a kustomization above it. Held by
`TestRenderedView_UnlistedFileUnderKustomizationIsNotDeployed` and
`TestIncomingCommit_KustomizationLeavingOutTheFileChangesTheWindow`.

**"A loop to `manifestedit.DocumentCount` visits every document."** `DocumentCount` skips empty
documents, and `DocumentBody` indexes them. A file holding `---` twice lost its last document,
both in the graph's parse and in `RenderedView`. The writer does not pair the two. Found while
writing the generator's document splitter. Held by `TestParseDocumentsKeepsDocumentsAfterAnEmptyOne`
and `TestRenderedView_EmptyDocumentKeepsTheLast`.

**"A window's writes can be planned as they arrived."** The reference planned a window's events
as one batch, in arrival order. Handed a delete and a recreate of one object, `planBatch` deletes
the file and drops the recreate. The branch worker never does this: `openWindow.add` keeps one
write per object, the last, so a window commits the recreate. The harness now plans a window the
same way (`lastWritePerObject`), while the arrival-order reference still commits each write. Found
by the model test. Held by `TestLastWritePerObject`.

**"A plain document is deployed from its file."** The reference's view keyed a plain document by
the file holding it. A delete and a recreate move an object from `teams/b/settings.yaml` to
`teams/b/team-b/configmaps/settings.yaml`, and the view called the same object a different
deployment. A folder's deployer applies every file of the folder, so the harness keys a plain
document by its identity. Found by the model test. Held by `TestDeployedKey`.

**"A render costs one kustomize build."** Each render through the analyzer's seam parsed every
kustomization of the tree and wrote the whole tree into a new in-memory filesystem, so the cost of
building a graph grew with roots times files: 8.8 s for 1,808 files. Found by the measurements and
a CPU profile. `TreeRenderer` now parses once and keeps one prepared filesystem per variant: 1.2 s.
Held by `TestTreeRenderer_ReusedTreeRendersAsFresh` and every corpus export, which did not change.

**"76 ms against 1.17 s is the graph's speedup."** The graph's timer starts after both candidates
are planned, as if plans were cached; the reference's time includes planning. The ratio is not an
end-to-end speedup. Found by the review.

**"A plain-folder window writes to the file it names in a refusal."** The refusal for the
ignore-file case names `team-a/configmaps/settings.yaml`. A probe shows the plan edits
`teams/a/settings.yaml`, the existing file. Do not read the path in that message as the edited
file.

**"An oracle written from the controllers' documentation is independent of the graph."** It read
deployers from their source documents, as the graph did, so the graph's blind spot was its own.
Found by the review of `a1b05229`. The output model now runs Flux's own generator and substitution,
and every deployer as the cluster holds it.

**"A mutation that changes nothing the oracle sees changed nothing."** The oracle returned no output
for a chart or a `ResourceSet`, and a change to one counted as `none`. An output the model does not
compute is now `unobserved`, and only a fallback covers a change to it.

**"More seeds explore more."** The random model drew from a fixed layout, so more seeds explored
combinations of the same structure. The structure generator composes the layout itself; its first
1,000 sequences found five misses the corpus and the scenarios had not.

**"An oracle that runs the controllers' code is independent of the graph."** The output model ran
Flux's own build and substitution, but it still found files and variables with the graph's helpers:
`isYAMLPath` for an Argo CD directory, `tokenNames` for the variables a stand-in source sets. Where it
shared a helper, it shared the blind spot: JSON manifests and Flux expressions were invisible to
both. And an unobserved output's fingerprint held only what the graph also knew of. Found by the
review of `3390b09b` (findings 4 and 5). The model now selects directory files with the repo
server's own pattern, collects variables with Flux's evaluator, and fingerprints an unobserved
output with what its renderer could read: the whole repository for a plugin or Jsonnet, a chart's
directory, its `file://` dependencies and value files, and the recorded reads of a build with the
components an Application adds.

**"A generator with the right building blocks finds the mistakes they make."** It had Flux roots,
substitution and components, and found none of the second review's misses: the commit that switches
a substitution on (a variable added to an empty source) was one mutation among about 150, and the
blocks it needed (expressions, an empty source, components on a deployer, JSON, a plugin with a
non-manifest file) were not composed. Half of the generated commits now change a deployer or a
substitution source. `DEPGRAPH_GEN_FAULTS=1` checks that the generator alone catches each of the
five, within 300 sequences.

**"An error message is a value."** The model's Flux errors held the temporary directory, which
differs per run, so an unrelated commit "changed" a failing deployer. Error values are normalized.

### In the cost, measured

**"An update costs what it renders."** The spike document said an update was left with
"building the structure and resolving references". A profile of the 200-app value edit showed
three quarters of it in the deployers: `objectRef` scanned every object for each reference, which
is quadratic in a tree of many deployers, and each applied object was written out as YAML three
times for substitution. The two builds the change reached took 32 of 643 ms. Profile before
reasoning about where an update spends its time.

**"Recording reads needs a build of its own."** `Reads` rendered once more through a recording
filesystem, and `Render` rendered the same build again. The recording filesystem changes nothing
the build sees, so one recorded build gives both (`TreeRenderer.RenderRecorded`).

**"Every build needs the dyed render."** A build that reads none of the kustomizations the dye
rewrites reads the same bytes dyed or not, so its dyed render attributes nothing. The recorded
reads say which builds those are.

### In kustomize and the analyzer, measured

**"A merging generator changes the name others refer to."** A `configMapGenerator` with `behavior:
merge` or `replace` keeps the resource's name, with no hash suffix, also with
`disableNameSuffixHash: false` set. No reference changes, so it is per-object. Held by
`kustomize-generators/generator-merges-into-a-resource`, which requires the Deployment that refers
to the ConfigMap to stay unreached.

**"An origin naming a builtin means a generated object."** When a patch removes an object's
annotations, kustomize writes a new origin naming the kustomization and `PatchTransformer`. Read
naively, the object looked generated. Only a builtin whose name ends in `Generator` counts. Held by
`kustomize-overlays/patch-removes-every-annotation`.

**"The analyzer records the generator of every generated object."** `GeneratedIn` is set only for
`configMapGenerator` output, which is all the writer needs. A `secretGenerator` Secret looked like
an object with no origin, and made the `kustomize-overlays` overlay cross-object. The renderer
seam now reports `GeneratedBy` for every generator. Held by the `kustomize-overlays` export.

**"Every render target can be built."** The analyzer's render targets include a `kind: Component`
directory, which kustomize applies only inside the build that includes it. Building it alone fails.
`TreeRenderer.RenderTargets` leaves components out; the analyzer's own `renderTargets`, which the
writer uses, still lists them. Held by `kustomize-replacements/replacement-in-a-component`.

## Facts verified, so not to re-derive

- An inline `postBuild.substitute` variable overrides every `substituteFrom` source, and a label
  or an annotation `kustomize.toolkit.fluxcd.io/substitute: disabled` skips the object
  (kustomize-controller, `pkg/kustomize/kustomize_varsub.go`). A `substituteFrom` source has two
  influences: its existence (a missing, non-optional source fails the whole apply) and its values
  (only objects carrying a token it can fill).
- Kustomize can build a base that a root also includes. The analyzer's render roots are only the
  kustomizations no other kustomization references, so a deployer that applies an included
  directory needs its own build; the graph's `render` does this.
- Kustomize keeps an annotation a source document carries through the build unless a transformer
  removes it. The traced-origin render relies on this, and falls back to linking every candidate
  when the annotation does not arrive.
- The analyzer reads only the `path` of kustomize's origin annotation, which names a file, not a
  document. Several documents of one kind in one file are therefore ambiguous by origin alone.
- A Flux `Kustomization` saved as `kustomization.yaml` is a document, not a build file.
- Settling by re-rendering is sound over the corpus: no object settled whose output changed, in
  1,753 mutations. What it leaves widened is mostly a deployer's definition, which the graph does
  not render.

- Flux's generator (`fluxcd/pkg/kustomize` v1.46) works only on disk: `GenerateManifest` reads the
  path through a secure on-disk filesystem, and there is no option for another. Its `Build` resets
  kustomize's global OpenAPI schema, which races with builds in other goroutines; the output model
  builds with the analyzer's renderer instead.
- `GenerateManifest` fails when a file under a path without a kustomization holds a document
  without a name, such as a renamed kustomization file: the whole Kustomization fails.
- Flux substitutes with `fluxcd/pkg/envsubst` in non-strict mode by default: a variable no source
  sets becomes empty. Later `substituteFrom` sources override earlier ones.
- kustomize reads every name a kustomization file may have (`kustomization.yaml`,
  `kustomization.yml`, `Kustomization`) by reading it; a read that fails is a probe of the
  directory, not a dependency on a file.
- kustomize stops reading at the first error, so the files a failed build recorded reading are a
  prefix of what it lists.
- `FixKustomization` moves `bases` into `resources`, but not the legacy patch fields:
  `FixKustomizationPreMarshalling` does, and it needs a filesystem.
- kustomize-controller runs `SubstituteVariables` only when `spec.postBuild` is set, and the
  substitution only when the loaded variables are not empty or `substituteStrategy` is `Always`
  (`kustomization_controller.go`, `kustomize_varsub.go`). Every variable name is checked against
  `^[_[:alpha:]][_[:alpha:][:digit:]]*$` before any object is substituted.
- Flux's envsubst does not substitute `$color` without braces: the output model shows no change
  when the source changes.
- Flux's generated kustomization lists only `.yaml` and `.yml` files (`scanManifests`).
  `spec.components` are appended to the kustomization at the path, generated or not; with
  `ignoreMissingComponents`, a component directory that does not exist is skipped.
- Argo CD's directory source matches `^.*\.(yaml|yml|json|jsonnet)$` (`findManifests`), and
  refuses a JSON file with more than one object.
- Argo CD at the pinned checkout (`external-sources/argo-cd`, `3cbae653`): the application
  controller normalizes every source (`NormalizeSource`): `kustomize` and `helm` options that are
  all zero are dropped, and so is a `directory` that sets none of `recurse`, `jsonnet`, `include`
  and `exclude` (its `IsZero` ignores the last two; `NormalizeSource` keeps them). More than one
  explicit type is an error, "multiple application sources defined". Detection without one walks
  the folder (`discovery.Discover`): a name ending in `Chart.yaml` makes Helm, a kustomization
  file (`kustomization.yaml`, `kustomization.yml`, `Kustomization`) Kustomize, the last one the
  walk meets winning, at the top level only. A configured plugin's discovery runs first; the
  spike assumes none.
- The repo server's YAML reader (`getObjsFromYAMLOrJSON`): a document that does not decode fails
  the generation if an object decoded before it; otherwise only if the file holds `apiVersion:`,
  `kind:` and `metadata:` anywhere, and else the whole file is skipped, its later documents too.
  Decoding needs a kind, not an apiVersion. A JSON value that is not an object with a kind is next
  tried as an OCI image manifest, and then appended partly decoded. Lists are expanded item by
  item in `GenerateManifests`.
- kustomize's namespace transformer renames a Namespace object to the namespace it sets; Flux's
  `targetNamespace` runs through it. A config management plugin receives the whole
  repository, unless its configuration opts into the paths of the `manifest-generate-paths`
  annotation (`runConfigManagementPluginSidecars`).

## Open observations

- **Settled: a write to a file a new kustomization stops listing.** The window still edits
  `teams/a/settings.yaml`, which nothing deploys any more, so the commit influences it. The
  reference's view now says so (see the corrected assumption above), and the graph checks it.
- **The writer edits a file no build lists.** In the settled case above, the plan writes a file a
  deployer never applies, and nothing refuses it. Whether the writer should refuse, or warn, is a
  question for the writer, not the graph.
- **Where precision goes.** Over the corpus, 3,603 of 6,554 re-checked outputs did not change.
  Value changes widen for four reasons: a deployer's definition is one node, a patch is read
  whole, a base field an overlay shadows, and a cluster input whose existence gates an apply.
  Every one of those outputs is one a re-render of the reached builds, compared object by object,
  would settle.
- **Settled: a kustomize folder that becomes a directory** (seed 1951), above.
- **The cost of the existence rules.** Over the corpus, `Settle` re-checks 699 unchanged outputs of
  5,161, where it re-checked 326 of 4,099 before this round. Part is the 184 new mutations; part is
  that an edit of a file an Argo CD directory skips, or of a deployer's source, now re-checks
  every object the deployer applies. Not measured apart.
- **A self-applied copy's source is not bound.** A bootstrap with a `targetNamespace` applies a
  copy of itself, and of its `GitRepository`, into that namespace. The graph binds sources from
  documents, finds no `GitRepository` in the new namespace, and records a gap; the model runs the
  copy. The gap covers it, but bindings through claims (the plan's step 4) should replace both.
- **The writer renders per root too, and it costs.** The writer's own `renderRoot` parses and
  writes the whole scan for each root, so `VerifyBatchRenders` grows with the square of the
  `GitTarget`'s folder: 8.2 s over the 1,808-file synthetic monorepo, 4 ms over one app's folder.
  The graph's fresh build renders the same roots in under a second over a tree it prepares once
  (`TreeRenderer`); doing the same in the writer would likely remove most of that cost, with or
  without the graph. Not measured yet.
- **What the oracle does not render.** Helm releases, Flux `patches` and `images` on a
  `Kustomization`, and substitution from cluster objects. Nine fixtures show it no changed output.
- **The analyzer's `renderTargets` lists components.** It costs the writer nothing today, because
  a component directory holds no resources it writes. A separate change can decide whether the
  writer should drop them too.
- **A substituted folder can be written back over its token.** The baseline accepts
  `flux-cluster-inputs/apps/frontend` as a kustomize folder although its Deployment carries
  `${region}`. Only the render-versus-live fence keeps the live, substituted value from being
  written over the token, and no test covers that case.

## Pitfalls

- `name: n` in a YAML fixture parses as the boolean `false`, and `name: y` as `true` (YAML 1.1), so
  the object has no name. Use longer names in fixtures and probes.
- The analyzer's `groupOf("v1")` returns `"v1"`, not the empty core group. The graph's copy in
  `internal/depgraph/helpers.go` returns `""`; do not swap one for the other.
- A probe can run inside a package without touching its files: write the test to the scratchpad
  and load it with `go test -overlay`.
- A scenario reduced from a generated failure can lose what made it fail: seed 1951 needed its
  `namePrefix`. Switch the fault on and check the scenario catches it before calling it a
  regression test.
- The Mermaid drawings were not rendered locally: installing the Mermaid CLI from npm was refused
  in this environment. Preview them with the Mermaid extension the workspace recommends, or on
  GitHub, after changing the drawing code.
- The repository has no `nolint` for `gocognit` or `cyclop`: split a function instead.
- A loop over `manifestedit.DocumentBody` splits the file again for every index, which is
  quadratic in the documents of a file. Use `manifestedit.DocumentBodies`.
- `planBatch` assumes one write per object. The live path guarantees it (`openWindow.add`, or one
  event per request); a new caller, like the spike's candidate, must collapse a window's writes
  first, or a delete followed by a recreate loses the recreate.
- A kustomize-rendered object can hold Go `int` values, and `unstructured.DeepCopy` panics on
  them. Copy such an object through JSON.
- A transform setting that changes what a deployer makes of an object must enter
  `transform.key`, or `Update` takes over a stale result for an unchanged object. Only the
  described scenarios catch it (fault `transform-key-without-vars`).
- Objects are never modified once made: reused renders, parsed files and carried transforms share
  them between graphs. Change a copy (`copyObject`, `DeepCopy`), never an object from `b.objects`.
- `golangci-lint`'s `recvcheck` refuses a type with both pointer and value receivers.
- `golangci-lint`'s `exhaustive` checks map literals as well as switches: build an enum-keyed map
  with `make`, and use `if` for a partial match on a node kind.
- `task fmt` does not fix `golines`: wrap long lines by hand before `task lint`.
- `hack/doccheck` reads tracked files: stage a new file before `task lint-docs` links to it.
- Vale's house style wants American spelling in prose, such as "labeled" with one "l".
- `unstructured.NestedMap` deep-copies, and panics on a rendered object, which holds Go `int`s.
  Read a rendered object with `NestedFieldNoCopy` (the graph's `nested`).
- doccheck resolves a path in a Go comment from the repository root: write
  `internal/depgraph/testdata/...`, not `testdata/...`.
