# Reproduce the review

Run these experiments from the repository root at the reviewed revision
`ddee38b8a2c461fef0d1d507f79958e999ace570`, or record the revision you use when comparing a later
implementation. Use an existing checkout of that revision; do not switch a shared checkout while
another session is using it. See [the findings](README.md) and [recorded results](results.md).

The snippets below preserve the original diagnostic probes with Go formatting applied. They log
observed behavior. A passing probe does not assert that the graph is correct. The benchmark
constructs its inputs outside the timed loop and builds a fresh graph for each measured operation.

## Load the probes without editing package files

The commands require Go, Git, and Python 3. Python extracts the two Go blocks from this document
and creates an overlay mapping temporary sources into their intended packages. The package-local
helpers are available because the overlay files use those packages' names.

```bash
review_dir=$(mktemp -d "${TMPDIR:-/tmp}/gitops-graph-review.XXXXXX")
python3 - "$PWD" "$review_dir" <<'PYTHON'
import json
from pathlib import Path
import re
import sys

repo = Path(sys.argv[1]).resolve()
scratch = Path(sys.argv[2]).resolve()
text = (repo / "docs/future/spike/dependency-graph-review/reproduce.md").read_text()
blocks = re.findall(r"^```go\n(.*?)^```$", text, flags=re.MULTILINE | re.DOTALL)
if len(blocks) != 2:
    raise SystemExit("expected exactly two Go source blocks")
replacements = {}
for package, source in zip(("manifestanalyzer", "git"), blocks):
    virtual = repo / "internal" / package / "review_probe_test.go"
    if virtual.exists():
        raise SystemExit(f"refusing to overlay an existing file: {virtual}")
    physical = scratch / f"{package}_review_test.go"
    physical.write_text(source)
    replacements[str(virtual)] = str(physical)
(scratch / "overlay.json").write_text(json.dumps({"Replace": replacements}))
PYTHON

git rev-parse HEAD
go version
go env GOOS GOARCH
go test -overlay "$review_dir/overlay.json" \
  ./internal/manifestanalyzer ./internal/git -run '^TestReview' -v -count=1 \
  > "$review_dir/probes.log" 2>&1
cat "$review_dir/probes.log"
```

Check the test command's exit status as well as the log. The original review ran the namespace
probe separately after the other four probes; the command above runs all five together.

## Measure graph construction

Run these commands in the same shell so `review_dir` still names the overlay directory:

```bash
go test -overlay "$review_dir/overlay.json" ./internal/manifestanalyzer \
  -run '^$' -bench '^BenchmarkReviewGraph$' -benchtime=1x -benchmem \
  > "$review_dir/benchmark-1x.log" 2>&1
cat "$review_dir/benchmark-1x.log"
go test -overlay "$review_dir/overlay.json" ./internal/manifestanalyzer \
  -run '^$' -bench '^BenchmarkReviewGraph$' -benchtime=3x -benchmem \
  > "$review_dir/benchmark-3x.log" 2>&1
cat "$review_dir/benchmark-3x.log"
```

The second command produced the numbers in the review. Run on an idle machine for follow-up
measurements and record concurrent workloads. For a more stable comparison, increase the run time
and repeat the process; preserve the original short-run numbers as historical observations.
Temporary sources and logs remain in `review_dir` for inspection. None of these commands installs
files in the repository or changes its branch.

## Analyzer probes and benchmark

```go
package manifestanalyzer

import (
 "fmt"
 "github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
 "strings"
 "testing"
)

func reviewFiles(m map[string]string) []manifestedit.FileContent {
 var fs []manifestedit.FileContent
 for p, s := range m {
  fs = append(fs, manifestedit.FileContent{Path: p, Content: []byte(s)})
 }
 return fs
}
func TestReviewPatchReachability(t *testing.T) {
 m := map[string]string{
  "app/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [cm.yaml]\npatches:\n- path: patch.yaml\n",
  "app/cm.yaml":            "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\ndata:\n  color: blue\n",
  "app/patch.yaml":         "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\ndata:\n  color: red\n",
 }
 before := reviewFiles(m)
 g := BuildDepGraph(before, DepGraphOptions{})
 old, err := renderRoot(before, "app")
 if err != nil {
  t.Fatal(err)
 }
 m["app/patch.yaml"] = strings.ReplaceAll(m["app/patch.yaml"], "red", "green")
 after := reviewFiles(m)
 now, err := renderRoot(after, "app")
 if err != nil {
  t.Fatal(err)
 }
 t.Logf("old=%v new=%v incomplete=%v", old[0].Object.Object["data"], now[0].Object.Object["data"], g.Incomplete)
 for _, n := range ChangedNodes(before, after) {
  t.Logf("changed=%s reaches=%v", n, g.Dependents(n))
 }
}
func TestReviewOriginCollision(t *testing.T) {
 cm := func(name string) string {
  return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  color: blue\n"
 }
 fs := reviewFiles(map[string]string{
  "app/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamePrefix: prod-\nresources: [all.yaml]\n",
  "app/all.yaml":           cm("web") + "---\n" + cm("prod-web"),
 })
 g := BuildDepGraph(fs, DepGraphOptions{})
 t.Logf("incomplete=%v web reaches=%v prod-web reaches=%v", g.Incomplete, g.Dependents("doc:app/all.yaml#ConfigMap/web"), g.Dependents("doc:app/all.yaml#ConfigMap/prod-web"))
}
func TestReviewReplacementReachability(t *testing.T) {
 m := map[string]string{
  "app/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [source.yaml,target.yaml]\nreplacements:\n- source:\n    kind: ConfigMap\n    name: source\n    fieldPath: data.color\n  targets:\n  - select:\n      kind: ConfigMap\n      name: target\n    fieldPaths: [data.color]\n",
  "app/source.yaml":        "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: source\ndata:\n  color: blue\n",
  "app/target.yaml":        "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: target\ndata:\n  color: red\n",
 }
 before := reviewFiles(m)
 g := BuildDepGraph(before, DepGraphOptions{})
 m["app/source.yaml"] = strings.ReplaceAll(m["app/source.yaml"], "blue", "green")
 now, err := renderRoot(reviewFiles(m), "app")
 if err != nil {
  t.Fatal(err)
 }
 t.Logf("incomplete=%v source reaches=%v", g.Incomplete, g.Dependents("doc:app/source.yaml#ConfigMap/source"))
 for _, o := range now {
  t.Logf("%s data=%v", o.Object.GetName(), o.Object.Object["data"])
 }
}
func TestReviewOriginNamespaceCollision(t *testing.T) {
 cm := func(ns string) string {
  return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: " + ns + "\ndata:\n  color: blue\n"
 }
 fs := reviewFiles(map[string]string{
  "app/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [all.yaml]\n",
  "app/all.yaml":           cm("alpha") + "---\n" + cm("beta"),
 })
 g := BuildDepGraph(fs, DepGraphOptions{})
 t.Logf("incomplete=%v alpha reaches=%v beta reaches=%v", g.Incomplete, g.Dependents("doc:app/all.yaml#ConfigMap/alpha/settings"), g.Dependents("doc:app/all.yaml#ConfigMap/beta/settings"))
}

func BenchmarkReviewGraph(b *testing.B) {
 for _, roots := range []int{1, 10, 100} {
  m := map[string]string{}
  for r := 0; r < roots; r++ {
   dir := fmt.Sprintf("app-%03d", r)
   var resources strings.Builder
   for i := 0; i < 1000/roots; i++ {
    name := fmt.Sprintf("cm-%03d-%04d", r, i)
    fmt.Fprintf(&resources, "- %s.yaml\n", name)
    m[dir+"/"+name+".yaml"] = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  color: blue\n"
   }
   m[dir+"/kustomization.yaml"] = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n" + resources.String()
  }
  fs := reviewFiles(m)
  b.Run(fmt.Sprintf("1000_objects_%d_roots", roots), func(b *testing.B) {
   for b.Loop() {
    BuildDepGraph(fs, DepGraphOptions{})
   }
  })
 }
}
```

## Incoming-commit probe

```go
package git

import "testing"

func TestReviewIncomingIgnore(t *testing.T) {
 h := newSpikeHarness(t, spikeTeamA)
 before := twoTeamsTree()
 after := withFile(before, "teams/a/.gittargetignore", "settings.yaml\n")
 w := spikeWindow{"alice", spikeTeamA, []Event{spikeConfigMap("team-a", "settings", map[string]string{"color": "green"})}}
 ref := h.incoming(before, after, w)
 need, why := h.graphIncoming(before, after, w)
 _, err := h.plan(after, w.target, w.events)
 t.Logf("reference=%v graphNeed=%v why=%v actualPlanError=%v", ref, need, why, err)
 if err == nil {
  t.Fatal("expected actual replan to refuse")
 }
}
```
