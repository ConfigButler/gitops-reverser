# `depgraph-explorer`

`depgraph-explorer` draws the dependency graph of a GitOps repository as an interactive page in
your browser. The graph says what each file of the repository feeds: the kustomize builds that
read it, the Flux and Argo CD objects that apply it, and the objects that end up on a cluster. The
explorer steps through the repository's recent commits and shows, for each one, what it changed,
what that change reaches, and where the walk stops because a re-render came out the same.

It reads the repository and writes nothing to it. It needs no cluster.

## Run it

From a checkout of this repository, with Go installed:

```bash
go run ./cmd/depgraph-explorer ~/src/my-gitops-repo
```

Then open <http://127.0.0.1:8484/>. Stop it with Ctrl+C. `task depgraph-explorer` runs the same,
with the flags and the repository after `--`, flags first:

```bash
task depgraph-explorer -- --commits 5 ~/src/my-gitops-repo
```

`task depgraph-explorer-scenarios` writes the same page over the graph's own test scenarios, commit
by commit, and the layout corpus, to `bin/depgraph-explorer.html`.
`task depgraph-explorer-scenarios-serve` writes it and serves it on `127.0.0.1:8484`
(`PORT=<n>` to change).

To write the page to a file instead, and open it without a server:

```bash
go run ./cmd/depgraph-explorer --out /tmp/graph.html ~/src/my-gitops-repo
```

| Flag | Default | What it does |
| --- | --- | --- |
| `--commits N` | `20` | How many commits to step through, oldest first. The page starts at the tree before them. |
| `--ref REV` | `HEAD` | Whose history: a branch, a tag or a commit hash. |
| `--worktree` | off | Draw the files on disk instead, uncommitted changes included, with no history. A directory in no Git repository is drawn this way anyway. |
| `--self-url URL` | the remotes' URLs | A Git URL that addresses this repository; repeat it for several. A Flux `GitRepository` or an Argo CD `Application` whose source has another URL applies files the graph cannot see, and shows as a gap. |
| `--target NAME=PATH` | none | A `GitTarget` that reads the folder `PATH`; repeat it for several. |
| `--listen ADDR` | `127.0.0.1:8484` | Where to serve the page. |
| `--out FILE` | none | Write the page to `FILE` and exit. |

## Read the page

The graph is laid out in columns, from left to right: the files of the tree, the YAML documents
they hold, the kustomize builds, the deployers and `GitTarget`s, the rendered objects, and the
objects as each deployer applies them. An arrow points from an input to what it can change.

- Pick a revision at the top, or step with the left and right arrow keys. A commit marks the nodes
  it changed in red, what they reach in teal, and where the walk settled with a dashed outline.
  What the commit removed is crossed out, and a node it added starts with `+`.
- Click a node to light up everything it depends on and everything it reaches. The panel lists
  its inputs and dependents, with the evidence for each edge, and a file's content.
- A red dot is a gap: a place the graph has no evidence, such as a build that fails or a source
  outside the repository. A change that reaches a gap is checked in full by GitOps Reverser.
- Hide an edge kind from the panel's list, find a node by any part of its name, drag to pan and
  scroll to zoom.

The words on the page are defined in [the dependency graph](../../docs/definitions.md#the-dependency-graph).
How the graph is built, and what it can and cannot see, is in
[the dependency graph spike](../../docs/future/spike-2-0-dependency-graph.md).
