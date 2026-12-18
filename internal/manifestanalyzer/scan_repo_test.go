// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	ma "github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/repograph"
)

// The scan over the repository's dependency graph, as the CLI and pkg/manifestanalyzer run it. An
// external test package, so it can draw the graph: internal/depgraph imports this package.

// scanRepo scans the repository at root over its graph.
func scanRepo(root string) (ma.RepoReport, error) {
	return repograph.ScanRepo(context.Background(), root, nil, ma.RepoChecks{})
}

// scanMapFS writes fsys to a directory and scans it: the graph reads a checkout on disk.
func scanMapFS(t *testing.T, fsys fstest.MapFS) ma.RepoReport {
	t.Helper()
	dir := t.TempDir()
	for name, f := range fsys {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, f.Data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := scanRepo(dir)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	return rep
}

// updateGolden regenerates the golden reports when UPDATE_GOLDEN=1 is set, the standard
// golden-file workflow: run once to (re)write the expectations, then review the diff.
var updateGolden = os.Getenv("UPDATE_GOLDEN") == "1"

// deployYAMLNS is a minimal namespaced manifest for in-memory (fstest) repo-walk tests.
const deployYAMLNS = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: demo
`

// TestScanRepo_Golden drives the whole discovery corpus under testdata/scan-repo.
// Each fixture is a self-contained repo with a sibling <fixture>.golden.json pinning its
// report, so layout classification, refusal codes, overlap detection, namespace
// inference, and the rendered/editable split are all fixed by real layouts rather than
// prose. The corpus is split supported/ vs unsupported/ mirroring the
// contextual-namespace corpus. See
// docs/design/support-boundary/repo-discovery-and-onboarding-scan.md.
func TestScanRepo_Golden(t *testing.T) {
	for _, group := range []string{"supported", "unsupported"} {
		base := filepath.Join("testdata", "scan-repo", group)
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatalf("read corpus %s: %v", base, err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue // the sibling .golden.json files
			}
			fixture := filepath.Join(base, e.Name())
			t.Run(filepath.Join(group, e.Name()), func(t *testing.T) { checkGoldenFixture(t, fixture) })
		}
	}
}

// checkGoldenFixture walks one fixture repo and compares (or, under UPDATE_GOLDEN,
// rewrites) its sibling golden report. The machine-specific root is blanked so the
// golden is path-independent.
func checkGoldenFixture(t *testing.T, fixture string) {
	t.Helper()
	rep, err := scanRepo(fixture)
	if err != nil {
		t.Fatalf("ScanRepo(%s): %v", fixture, err)
	}
	if rep.Root != fixture {
		t.Errorf("Root = %q, want %q", rep.Root, fixture)
	}
	rep.Root = ""

	// The engine's own report shape, not the published one. pkg/manifestanalyzer owns the
	// machine-readable contract and pins it separately; this corpus pins the classification
	// facts (layout, refusal codes, overlaps, namespace inference, rendered/editable split).
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		t.Fatalf("render json: %v", err)
	}

	golden := fixture + ".golden.json"
	if updateGolden {
		if err := os.WriteFile(golden, buf.Bytes(), 0o600); err != nil {
			t.Fatalf("write golden: %v", err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (run UPDATE_GOLDEN=1 to create): %v", err)
	}
	if !bytes.Equal(want, buf.Bytes()) {
		t.Errorf("report mismatch for %s\n--- want ---\n%s\n--- got ---\n%s", fixture, want, buf.Bytes())
	}
}

// scanFixtureCandidates scans one corpus fixture and returns its candidates, failing the
// test on a scan error or an empty candidate set.
func scanFixtureCandidates(t *testing.T, fixture string) []ma.RepoCandidate {
	t.Helper()
	rep, err := scanRepo(filepath.Join("testdata", "scan-repo", fixture))
	if err != nil {
		t.Fatalf("ScanRepo(%s): %v", fixture, err)
	}
	if len(rep.Candidates) == 0 {
		t.Fatalf("%s: expected at least one candidate", fixture)
	}
	return rep.Candidates
}

// TestScanRepo_ExternalBaseOverlayAdopted pins that render-root scoping's discovery half
// shipped: an external-base overlay is ADOPTED (its render scope passes the same gate the
// live writer runs), no longer refused with the retired overlay-fan-out reason.
func TestScanRepo_ExternalBaseOverlayAdopted(t *testing.T) {
	for _, fixture := range []string{"supported/base-overlays", "supported/overlay-parked-base"} {
		t.Run(fixture, func(t *testing.T) {
			for _, c := range scanFixtureCandidates(t, fixture) {
				if c.Layout != ma.LayoutKustomizeOverlay {
					t.Errorf(
						"%s: candidate %s layout = %q, want %q",
						fixture,
						c.Path,
						c.Layout,
						ma.LayoutKustomizeOverlay,
					)
				}
				if !c.AcceptedByOperator {
					t.Errorf("%s: external-base overlay %s should now be adopted; reasons=%+v",
						fixture, c.Path, c.RefusalReasons)
				}
			}
		})
	}
}

// TestScanRepo_StructuralStaysRefused pins the other half of the load-bearing distinction:
// the permanent refused-structural boundary must never collapse into an adoptable overlay.
func TestScanRepo_StructuralStaysRefused(t *testing.T) {
	for _, fixture := range []string{"unsupported/helm-inflation", "unsupported/unsupported-kustomize"} {
		t.Run(fixture, func(t *testing.T) {
			for _, c := range scanFixtureCandidates(t, fixture) {
				assertRefused(t, fixture, c, ma.LayoutRefusedStructural, ma.ReasonRefusedStructural)
			}
		})
	}
}

// assertRefused checks one candidate is refused with the expected layout and reason code.
func assertRefused(t *testing.T, fixture string, c ma.RepoCandidate, layout ma.Layout, code string) {
	t.Helper()
	if c.AcceptedByOperator {
		t.Errorf("%s: candidate %s should be refused", fixture, c.Path)
	}
	if c.Layout != layout {
		t.Errorf("%s: candidate %s layout = %q, want %q", fixture, c.Path, c.Layout, layout)
	}
	if len(c.RefusalReasons) == 0 || c.RefusalReasons[0].Code != code {
		t.Errorf("%s: candidate %s reasons = %+v, want code %q", fixture, c.Path, c.RefusalReasons, code)
	}
}

// TestScanRepo_RenderedCountDedupesNestedBase guards the double-count: an overlay whose
// out-of-subtree base pulls in a nested base must count each rendered document exactly
// once (rendered=2 here: base/deployment + base/common/configmap), and readScope must be
// the minimal [base] rather than [base, base/common]. A regression would report 3.
func TestScanRepo_RenderedCountDedupesNestedBase(t *testing.T) {
	fixture := filepath.Join("testdata", "scan-repo", "supported", "overlay-nested-base")
	rep, err := scanRepo(fixture)
	if err != nil {
		t.Fatalf("ScanRepo: %v", err)
	}
	if len(rep.Candidates) != 1 {
		t.Fatalf("want 1 candidate, got %d: %+v", len(rep.Candidates), rep.Candidates)
	}
	c := rep.Candidates[0]
	if c.Resources.Rendered != 2 {
		t.Errorf("rendered = %d, want 2 (deduped; a double-count reports 3)", c.Resources.Rendered)
	}
	if len(c.ReadScope) != 1 || c.ReadScope[0] != "base" {
		t.Errorf("readScope = %v, want [base] (minimal; nested base/common folded in)", c.ReadScope)
	}
}

// TestScanRepo_RenderedExcludesParkedYAML guards that rendered counts only what the
// kustomization graph reaches: a base holding a parked.yaml its kustomization does not
// list must not inflate rendered. overlay-parked-base renders 1 (base/deployment), not 2.
func TestScanRepo_RenderedExcludesParkedYAML(t *testing.T) {
	fixture := filepath.Join("testdata", "scan-repo", "supported", "overlay-parked-base")
	rep, err := scanRepo(fixture)
	if err != nil {
		t.Fatalf("ScanRepo: %v", err)
	}
	if len(rep.Candidates) != 1 {
		t.Fatalf("want 1 candidate, got %d: %+v", len(rep.Candidates), rep.Candidates)
	}
	if got := rep.Candidates[0].Resources.Rendered; got != 1 {
		t.Errorf("rendered = %d, want 1 (parked.yaml is not in the resources graph)", got)
	}
}

// TestScanRepo_RefusedPlainSurfacesGateReasons guards that a plain candidate the
// acceptance gate refuses reports WHY (the gate issues) rather than a bare
// acceptedByOperator: false. plain-nonkrm holds a non-KRM values.yaml.
func TestScanRepo_RefusedPlainSurfacesGateReasons(t *testing.T) {
	fixture := filepath.Join("testdata", "scan-repo", "unsupported", "plain-nonkrm")
	rep, err := scanRepo(fixture)
	if err != nil {
		t.Fatalf("ScanRepo: %v", err)
	}
	if len(rep.Candidates) != 1 {
		t.Fatalf("want 1 candidate, got %d", len(rep.Candidates))
	}
	c := rep.Candidates[0]
	if c.AcceptedByOperator {
		t.Fatal("candidate with a non-KRM file should be refused")
	}
	if len(c.RefusalReasons) == 0 {
		t.Fatalf("a gate refusal must surface reasons, got none (acceptedByOperator=false with no why)")
	}
	if c.RefusalReasons[0].Code == "" || c.RefusalReasons[0].Detail == "" {
		t.Errorf("refusal reason should carry a code and detail, got %+v", c.RefusalReasons[0])
	}
}

// TestScanRepo_FluxKustomizationSavedAsKustomizationYAMLIsAPlainFolder: a Flux Kustomization saved
// as kustomization.yaml is a document, not a build file. The folder holding it is a plain candidate,
// refused by the gate for the reason the writer gives, and never drops out of the report.
func TestScanRepo_FluxKustomizationSavedAsKustomizationYAMLIsAPlainFolder(t *testing.T) {
	rep := scanMapFS(t, fstest.MapFS{
		"clusters/kustomization.yaml": {Data: []byte(`apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: apps
  namespace: flux-system
spec:
  path: ./apps
`)},
		"clusters/deploy.yaml": {Data: []byte(deployYAMLNS)},
	})
	if len(rep.Candidates) != 1 {
		t.Fatalf("want the folder as one candidate, got %+v", rep.Candidates)
	}
	c := rep.Candidates[0]
	if c.Path != "clusters" || c.Layout != ma.LayoutPlain || c.RenderRoot {
		t.Fatalf("want clusters as a plain folder, got path %q layout %q renderRoot %v", c.Path, c.Layout, c.RenderRoot)
	}
	if c.AcceptedByOperator || len(c.RefusalReasons) != 1 ||
		c.RefusalReasons[0].Path != "clusters/kustomization.yaml" {
		t.Fatalf("want the one refusal of the Flux object in kustomization.yaml, got %+v", c.RefusalReasons)
	}
	if len(rep.Summary.UnsupportedConstructs) != 0 {
		t.Errorf("a Flux Kustomization is no kustomize feature, got constructs %v", rep.Summary.UnsupportedConstructs)
	}
}

// TestScanRepo_AManifestOnlyAnotherFolderListsIsNotThisFolders: app's kustomization lists live.yaml;
// a kustomization elsewhere lists app's parked.yaml. app's own build renders no object of parked.yaml,
// so app cannot be a full mirror, whatever the other folder lists.
func TestScanRepo_AManifestOnlyAnotherFolderListsIsNotThisFolders(t *testing.T) {
	cm := func(name string) []byte {
		return []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: demo\n")
	}
	rep := scanMapFS(t, fstest.MapFS{
		"app/kustomization.yaml":   {Data: []byte("resources: [live.yaml]\n")},
		"app/live.yaml":            {Data: cm("live")},
		"app/parked.yaml":          {Data: cm("parked")},
		"other/kustomization.yaml": {Data: []byte("resources: [../app/parked.yaml]\n")},
	})
	for _, c := range rep.Candidates {
		if c.Path != "app" {
			continue
		}
		if c.Mirror.Answer != ma.MirrorNo || !strings.Contains(c.Mirror.Detail, "not read by the folder's builds") {
			t.Fatalf("app: want mirror no for its unlisted manifest, got %+v", c.Mirror)
		}
		return
	}
	t.Fatalf("app is not a candidate: %+v", rep.Candidates)
}

// TestScanRepo_ReferencedValuesFileAccepted is the positive counterpart to
// plain-nonkrm: the same shape (a plain folder holding a non-KRM values.yaml) is ADOPTED
// once an Argo CD Application names the values file through helm.valueFiles. The values
// file is read-only context, so it is not counted as non-KRM noise (nonKrm=0) and the
// co-located ClusterIssuer rides along instead of being refused with the folder.
func TestScanRepo_ReferencedValuesFileAccepted(t *testing.T) {
	c := scanFixtureCandidates(t, "supported/argocd-external-helm-values")
	if len(c) != 1 {
		t.Fatalf("want 1 candidate, got %d: %+v", len(c), c)
	}
	got := c[0]
	if !got.AcceptedByOperator {
		t.Fatalf("a folder whose values.yaml is named by a release should be adopted; reasons=%+v",
			got.RefusalReasons)
	}
	if got.Resources.NonKRM != 0 {
		t.Errorf("the referenced values file is context, not noise: nonKrm = %d, want 0", got.Resources.NonKRM)
	}
	if got.Resources.Rendered != 2 || got.Resources.Editable != 2 {
		t.Errorf("Application + ClusterIssuer should both be managed: rendered=%d editable=%d, want 2/2",
			got.Resources.Rendered, got.Resources.Editable)
	}
}

// TestScanRepo_FluxHelmReleaseValuesFileAccepted is the Flux counterpart to
// TestScanRepo_ReferencedValuesFileAccepted: a folder holding a non-KRM values.yaml is adopted
// once a Flux HelmRelease names it through spec.chart.spec.valuesFiles, and the values file is
// not counted as non-KRM noise.
func TestScanRepo_FluxHelmReleaseValuesFileAccepted(t *testing.T) {
	c := scanFixtureCandidates(t, "supported/flux-helmrelease-values")
	if len(c) != 1 {
		t.Fatalf("want 1 candidate, got %d: %+v", len(c), c)
	}
	got := c[0]
	if !got.AcceptedByOperator {
		t.Fatalf("a folder whose values.yaml is named by a HelmRelease should be adopted; reasons=%+v",
			got.RefusalReasons)
	}
	if got.Resources.NonKRM != 0 {
		t.Errorf("the referenced values file is context, not noise: nonKrm = %d, want 0", got.Resources.NonKRM)
	}
}

// TestScanRepo_SopsBootstrapAcceptedLikeWriter guards that scan-repo's acceptance
// matches the live writer's allowlist: a folder holding the operator's .sops.yaml
// bootstrap config is accepted (the writer retains it), not refused as non-KRM, and the
// .sops.yaml is not counted as non-KRM noise.
func TestScanRepo_SopsBootstrapAcceptedLikeWriter(t *testing.T) {
	fsys := fstest.MapFS{
		"app/deployment.yaml": {Data: []byte(deployYAMLNS)},
		"app/.sops.yaml": {Data: []byte(
			"creation_rules:\n  - path_regex: .*\n    age: age1exampleexampleexampleexampleexampleexampleexample\n")},
	}
	rep := scanMapFS(t, fsys)
	if len(rep.Candidates) != 1 {
		t.Fatalf("want 1 candidate, got %d: %+v", len(rep.Candidates), rep.Candidates)
	}
	c := rep.Candidates[0]
	if !c.AcceptedByOperator {
		t.Errorf("a folder with the operator .sops.yaml bootstrap should be accepted like the writer, reasons=%+v",
			c.RefusalReasons)
	}
	if c.Resources.NonKRM != 0 {
		t.Errorf(".sops.yaml is a retained build directive, not non-KRM noise; nonKrm=%d", c.Resources.NonKRM)
	}
}

// TestScanRepo_NotADirectory covers the usage error path: a missing or non-directory
// root is an error, not an empty report.
func TestScanRepo_NotADirectory(t *testing.T) {
	if _, err := scanRepo(filepath.Join("testdata", "does-not-exist")); err == nil {
		t.Fatal("expected an error for a missing root")
	}
}

// TestScanRepo_NamesEachGeneratorInputAndItsReader: an overlay whose base generator reads a Markdown
// file and an env file is adopted, with no spec.ignoredFiles entry for the Markdown file, and the
// report names each input with the kustomization and entry that read it.
func TestScanRepo_NamesEachGeneratorInputAndItsReader(t *testing.T) {
	fsys := fstest.MapFS{
		"apps/base/kustomization.yaml": {Data: []byte("configMapGenerator:\n- name: site\n" +
			"  files: [docs/guide.md]\n  envs: [site.env]\ngeneratorOptions:\n  disableNameSuffixHash: true\n")},
		"apps/base/docs/guide.md":      {Data: []byte("# guide\n")},
		"apps/base/site.env":           {Data: []byte("COLOR=blue\n")},
		"apps/prod/kustomization.yaml": {Data: []byte("namespace: prod\nresources: [../base]\n")},
	}
	rep := scanMapFS(t, fsys)
	if len(rep.Candidates) != 1 {
		t.Fatalf("want the overlay alone, got %+v", rep.Candidates)
	}
	c := rep.Candidates[0]
	if !c.AcceptedByOperator {
		t.Errorf("the overlay is adopted, its Markdown input included; reasons=%+v", c.RefusalReasons)
	}
	want := []ma.GeneratorInputReport{
		{
			File:          "apps/base/docs/guide.md",
			Kustomization: "apps/base/kustomization.yaml",
			Kind:          "ConfigMap",
			Entry:         "site",
			Field:         "files",
			Key:           "guide.md",
		},
		{File: "apps/base/site.env", Kustomization: "apps/base/kustomization.yaml", Kind: "ConfigMap", Entry: "site",
			Field: "envs"},
	}
	if !reflect.DeepEqual(c.GeneratorInputs, want) {
		t.Errorf("generator inputs = %+v, want %+v", c.GeneratorInputs, want)
	}
	var text strings.Builder
	ma.RenderRepoText(&text, rep)
	if line := "input: apps/base/docs/guide.md, read by apps/base/kustomization.yaml configMapGenerator site " +
		"(files: guide.md)"; !strings.Contains(text.String(), line) {
		t.Errorf("the text report names the input and its reader:\n%s", text.String())
	}
}
