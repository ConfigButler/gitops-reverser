# Dependency graph exports

These files are the output of the dependency graph in `internal/depgraph`, written by its tests. The
design and the evidence are in [Spike 2.0](../../../docs/future/spike-2-0-dependency-graph.md).

| File | What it is |
| --- | --- |
| [corpus.md](corpus.md) | Index of the drawings, one per layout fixture |
| `<tier>/<fixture>.md` | The graph of one fixture, drawn |
| [corpus-coverage.md](corpus-coverage.md) | Every fixture changed in every way the generator knows, the output model's answer compared with the graph's |
| [scenarios/](scenarios/README.md) | Described scenarios: a tree, commits, and a hand-written expectation |
| [faults.md](faults.md) | Deliberate mistakes in the graph, and the checks that catch each |

The tests compare every file with what the graph builds now, so a change to the graph shows up as
a diff here. Read that diff before committing it. To rewrite the files:

```bash
go test ./internal/depgraph -update
```

## How to read a drawing

A change flows along the arrows, from left to right. To see what a change to a node can affect,
follow its outgoing arrows; everything you reach is what the graph's `Dependents` query returns.
To see what an output depends on, follow arrows backwards: that is `Sources`.

```mermaid
flowchart LR
  classDef file fill:#f1f5f9,stroke:#64748b,color:#0f172a
  classDef doc fill:#ffffff,stroke:#64748b,color:#0f172a
  classDef build fill:#dbeafe,stroke:#2563eb,color:#0f172a
  classDef generator fill:#cffafe,stroke:#0891b2,color:#0f172a
  classDef transformer fill:#fef3c7,stroke:#d97706,color:#0f172a
  classDef deployer fill:#ede9fe,stroke:#7c3aed,color:#0f172a
  classDef rendered fill:#dcfce7,stroke:#16a34a,color:#0f172a
  classDef expanded fill:#fef9c3,stroke:#ca8a04,color:#0f172a
  classDef cluster fill:#fee2e2,stroke:#dc2626,color:#0f172a
  subgraph outside["Outside the tree"]
    c["cluster or external input"]:::cluster
  end
  subgraph git["Git tree"]
    k["kustomization.yaml"]:::file
    i["nginx.conf"]:::file
    subgraph f["file with documents"]
      d["Kind name"]:::doc
    end
  end
  subgraph builds["Builds, generators, transformers and charts"]
    b["kustomize build<br/>dir"]:::build
    g["configMapGenerator name<br/>dir"]:::generator
    t["ImageTagTransformer image<br/>dir"]:::transformer
  end
  subgraph deployers["Deployers"]
    dep["Kustomization, HelmRelease,<br/>Application, ..."]:::deployer
  end
  subgraph output["Output"]
    subgraph o["rendered by dir"]
      r["Kind namespace/name"]:::rendered
    end
    x["expanded: chart release,<br/>generated Applications"]:::expanded
  end
  k -.->|"defines"| b
  f -->|"reads: resources"| b
  d -->|"produces"| r
  b -->|"produces<br/>transforms: ..."| o
  k -->|"contains: images[0]"| t
  t ==>|"supplies: images[0] tag"| r
  k -->|"contains: configMapGenerator[0]"| g
  i -->|"reads: files: nginx.conf"| g
  g -->|"generates"| r
  b -.->|"controls-discovery: spec.path"| dep
  c -->|"reads"| dep
  dep -->|"produces"| x
```

**Columns.** Each column is one layer of
[the graph](../../../docs/future/spike-2-0-dependency-graph.md#what-the-graph-is): inputs no commit
controls, the Git tree, builds, deployers, and the output that gets applied.

**Colours.** Grey is a file, white a document, blue a build or a chart, cyan a generator entry
(a `configMapGenerator` or `secretGenerator` entry, which the files it reads fill), amber a
transformer (an `images:` entry), purple a deployer, indigo a
GitTarget, green a rendered object, yellow output a controller expands with no file (a chart
release, generated Applications), red an input outside the tree.

**Boxes.** A file that holds documents is a box around them. An arrow that leaves the box is a
whole-file dependency: a build reads the file. An arrow that leaves a document inside the box is a
precise dependency: that document is the origin of that output. A document with no arrow of its
own is one the graph believes affects nothing. The objects one build renders are a box too, and one
arrow from the build to that box stands for its `produces` edges and the kustomize transformers
that touched them.

**Arrows from a document to a build.** Provenance alone is not the whole dependency. A dotted
arrow from a document to a build says the build uses the document for more than its own output:
the file is read as a patch (`patches[0] (read for its content)`), or a build on the way to the
root has a feature that may copy one object's values into another (`resources, through <dir>
(replacements)`). A change to such a document reaches every output of that build. An origin
labeled `origin (traced)` was settled by rendering again with each candidate document dyed; one
labeled `origin (ambiguous: every candidate)` could not be settled, so every candidate is linked.

**Directories.** A node whose name ends in `/` is a directory: what a file appearing or going away
under it reaches. A GitTarget, a Flux path without a kustomization, an Argo CD directory source and
an ApplicationSet generator each read one. A node ending in `/**` is everything under a directory,
content included: an Argo CD plugin or Jsonnet reads `./**`, the whole repository.

**Arrows.** A solid arrow is `produces`, `reads` or `applies`. A thick arrow is `supplies`: the
analyzer proved that this source sets that particular value (an `images:` tag, a `replicas:`
count, a substitution variable). A dotted arrow is `may-influence` or `controls-discovery`: the
source decides what is built or read, not a value. Parallel edges are one arrow with every label.

**Generators.** A generator entry produces the objects the render proves it made: the object's
origin names the kustomization (an entry that creates the object, or one that replaces a base's),
and its name allows no other entry of it. An object no entry is proven for, such as two entries one
`namePrefix` renders into each other's names, has the build's arrow alone.

**Transformers.** An `images:` entry is drawn as the `ImageTagTransformer` kustomize runs for it,
in amber, held by its kustomization (`contains: images[0]`). A `configurations:` file the
kustomization names is read by it: such a file can give it paths beyond kustomize's own,
`metadata/name` among them, so in a build that declares one a generated object's name proves no
generator entry. It supplies the image values the dye proves it set. kustomize records which
objects a transformer touched per kustomization, not per entry, so that stays the build's arrow.

**Build captions.** `unmodelled:` on a build lists kustomize features the writer does not model.

**Incomplete evidence.** The list under each drawing is the graph's gaps: places it knows it
cannot answer, such as a build that fails or a file no build, deployer or GitTarget reads. A change
that reaches a gap falls back to a full check.

The drawing merges edges, so it is for reading. `WriteReport` gives the exact graph as text, with
the evidence of every edge.
