// SPDX-License-Identifier: Apache-2.0

package repograph

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// fluxMonorepo is the layout corpus's Flux monorepo: a cluster folder per environment, whose
// flux-system Kustomization reads https://github.com/example-org/gitops.git and applies the
// Kustomizations that apply apps/<environment> with a targetNamespace.
const fluxMonorepo = "../../test/fixtures/gitops-layouts/1-desired-state/flux-monorepo"

const fluxMonorepoURL = "https://github.com/example-org/gitops.git"

// Without the URL that addresses the repository, the graph draws no Kustomization the cluster root
// applies: the root's source may be another repository. The repository still declares one whose path
// is the folder, so the folder may be applied by it, with the transform it would inject.
func TestAppliedBy_DeclaredApplierTheGraphDoesNotDrawMayApply(t *testing.T) {
	repo, err := Open(fluxMonorepo, nil, nil)
	require.NoError(t, err)

	got := repo.AppliedBy("apps/production")
	assert.False(t, got.Complete)
	require.Len(t, got.Appliers, 1, "%+v", got.Appliers)
	a := got.Appliers[0]
	assert.Equal(t, "Kustomization flux-system/apps (declared at clusters/production/apps.yaml)", a.Name)
	assert.Equal(t, manifestanalyzer.ApplierMayApply, a.Applies)
	assert.Equal(t, []string{"apps/production"}, a.Paths)
	assert.Equal(t, []string{"spec.targetNamespace: production"}, a.Transforms)
	assert.True(t, a.ChangesCoverage)
	assert.Contains(t, a.Reason, "pass --self-url")
}

// With the URL, the graph draws the chain, and the same Kustomization applies the folder.
func TestAppliedBy_SelfURLDrawsTheChain(t *testing.T) {
	repo, err := Open(fluxMonorepo, []string{fluxMonorepoURL}, nil)
	require.NoError(t, err)

	got := repo.AppliedBy("apps/production")
	assert.True(t, got.Complete)
	require.Len(t, got.Appliers, 1, "%+v", got.Appliers)
	assert.Equal(t, "Kustomization flux-system/apps (declared at clusters/production/apps.yaml)", got.Appliers[0].Name)
	assert.Equal(t, manifestanalyzer.ApplierApplies, got.Appliers[0].Applies)
}

// A base the overlays render is applied by the Kustomizations that apply the overlays: they apply
// its files.
func TestAppliedBy_ABaseIsAppliedThroughItsOverlays(t *testing.T) {
	repo, err := Open(fluxMonorepo, []string{fluxMonorepoURL}, nil)
	require.NoError(t, err)

	got := repo.AppliedBy("apps/base/frontend")
	assert.True(t, got.Complete)
	var names []string
	for _, a := range got.Appliers {
		names = append(names, a.Name)
	}
	assert.Equal(t, []string{
		"Kustomization flux-system/apps (declared at clusters/production/apps.yaml)",
		"Kustomization flux-system/apps (declared at clusters/staging/apps.yaml)",
	}, names)
}

// The scan reports a candidate's applier and what the repository does not tell about it, but never
// that nothing reads a file of the candidate: the GitTarget it proposes would.
func TestScanRepo_CandidateUnknownLeavesOutFilesTheTargetWouldRead(t *testing.T) {
	root := t.TempDir()
	write(t, root, "plain/deploy.yaml", "apiVersion: apps/v1\nkind: Deployment\n"+
		"metadata: {name: web, namespace: demo}\n")
	write(t, root, "broken/kustomization.yaml", "resources: [missing.yaml]\n")

	rep, err := ScanRepo(t.Context(), root, nil, manifestanalyzer.RepoChecks{})
	require.NoError(t, err)
	byPath := map[string]manifestanalyzer.RepoCandidate{}
	for _, c := range rep.Candidates {
		byPath[c.Path] = c
	}

	plain := byPath["plain"]
	assert.Empty(t, plain.Unknown)
	assert.Equal(t, manifestanalyzer.MirrorYes, plain.Mirror.Answer)
	assert.True(t, plain.AppliedBy.Complete)
	assert.Empty(t, plain.AppliedBy.Appliers, "nothing in the repository applies it")

	broken := byPath["broken"]
	require.NotEmpty(t, broken.Unknown)
	assert.Contains(t, broken.Unknown[0], "the kustomize build of broken fails")
	assert.Equal(t, manifestanalyzer.MirrorNo, broken.Mirror.Answer, "a build that fails fails the folder checks")
	assert.Zero(t, broken.Resources.Rendered)
}

// A root that is not a directory is an error, not an empty report.
func TestScanRepo_NotADirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	_, err := ScanRepo(t.Context(), file, nil, manifestanalyzer.RepoChecks{})
	require.ErrorContains(t, err, "not a directory")
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
}

// What the repository does not tell about a folder stops at the Flux and Argo CD objects it declares
// or is applied by: the HelmRelease's chart render is unknown for the folder that declares it, not
// for the cluster folder whose Kustomizations reach it.
func TestUnknown_StopsAtTheFolderThatDeclaresTheRelease(t *testing.T) {
	repo, err := Open(fluxMonorepo, []string{fluxMonorepoURL}, nil)
	require.NoError(t, err)
	scan := repo.ForScan()

	assert.Empty(t, scan.Unknown("clusters/production"))
	controllers := scan.Unknown("infrastructure/controllers")
	require.Len(t, controllers, 1)
	assert.Contains(t, controllers[0], "HelmRelease ingress-nginx/ingress-nginx")
	assert.Contains(t, controllers[0], "chart render")
}

// repoWith writes files, by slash path, under a new repository root.
func repoWith(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, content := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	return root
}

const selfURL = "https://example.com/repo.git"

const fluxSource = `apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata:
  name: flux-system
  namespace: flux-system
spec:
  url: https://example.com/repo.git
`

// The usual flux-system layout: the cluster folder's kustomization sets namespace: flux-system, so
// the Kustomization it applies is written without one. It is one applier, applying the folder; not
// also a second, undrawn one that "may apply" it.
func TestAppliedBy_AnApplierWhoseNamespaceItsParentSetsIsListedOnce(t *testing.T) {
	root := repoWith(t, map[string]string{
		"clusters/prod/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"namespace: flux-system\nresources: [source.yaml, apps.yaml]\n",
		"clusters/prod/source.yaml": fluxSource,
		"clusters/prod/apps.yaml": `apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: shop
spec:
  path: ./apps/shop
  sourceRef: {kind: GitRepository, name: flux-system}
`,
		"apps/shop/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings, namespace: shop}\n",
	})
	repo, err := Open(root, []string{selfURL}, nil)
	require.NoError(t, err)

	got := repo.AppliedBy("apps/shop")
	assert.True(t, got.Complete, "%+v", got.Appliers)
	require.Len(t, got.Appliers, 1, "%+v", got.Appliers)
	assert.Equal(t, "Kustomization flux-system/shop (declared at clusters/prod/apps.yaml)", got.Appliers[0].Name)
	assert.Equal(t, manifestanalyzer.ApplierApplies, got.Appliers[0].Applies)
}

// A Flux Kustomization with no spec.path applies its source's root: without --self-url it may apply
// every folder, with its transform, rather than none.
func TestAppliedBy_AFluxKustomizationWithoutAPathMayApplyEveryFolder(t *testing.T) {
	root := repoWith(t, map[string]string{
		"clusters/prod/sync.yaml": fluxSource + `---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: all
  namespace: flux-system
spec:
  targetNamespace: team-x
  sourceRef: {kind: GitRepository, name: flux-system}
`,
		"apps/shop/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings, namespace: shop}\n",
	})
	repo, err := Open(root, nil, nil)
	require.NoError(t, err)

	got := repo.AppliedBy("apps/shop")
	assert.False(t, got.Complete)
	require.Len(t, got.Appliers, 1, "%+v", got.Appliers)
	assert.Equal(t, manifestanalyzer.ApplierMayApply, got.Appliers[0].Applies)
	assert.Equal(t, []string{"."}, got.Appliers[0].Paths)
	assert.True(t, got.Appliers[0].ChangesCoverage)
}

// A field set to nothing transforms nothing: an empty patches list or postBuild block does not make
// the coverage of what the Kustomization applies unknown.
func TestTransformsOf_AnEmptyFieldIsNoTransform(t *testing.T) {
	root := repoWith(t, map[string]string{
		"clusters/prod/sync.yaml": fluxSource + `---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: shop
  namespace: flux-system
spec:
  path: ./apps/shop
  patches: []
  postBuild: {}
  components: []
  sourceRef: {kind: GitRepository, name: flux-system}
`,
		"apps/shop/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings, namespace: shop}\n",
	})
	repo, err := Open(root, []string{selfURL}, nil)
	require.NoError(t, err)

	got := repo.AppliedBy("apps/shop")
	require.Len(t, got.Appliers, 1, "%+v", got.Appliers)
	assert.Empty(t, got.Appliers[0].Transforms)
	assert.False(t, got.Appliers[0].ChangesCoverage)
}

// A Kustomization declared in JSON, or as an item of a List, is declared as surely as one in YAML: run
// without --self-url, it may apply its folder.
func TestAppliedBy_DeclarationsInJSONAndInListsMayApply(t *testing.T) {
	root := repoWith(t, map[string]string{
		"clusters/prod/kustomization.yaml": "resources: [source.yaml, apps.json, list.yaml]\n",
		"clusters/prod/source.yaml":        fluxSource,
		"clusters/prod/apps.json": `{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
 "metadata": {"name": "shop", "namespace": "flux-system"},
 "spec": {"path": "./apps/shop", "sourceRef": {"kind": "GitRepository", "name": "flux-system"}}}
`,
		"clusters/prod/list.yaml": `apiVersion: v1
kind: List
items:
  - apiVersion: kustomize.toolkit.fluxcd.io/v1
    kind: Kustomization
    metadata: {name: web, namespace: flux-system}
    spec:
      path: ./apps/web
      sourceRef: {kind: GitRepository, name: flux-system}
`,
		"apps/shop/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: shop, namespace: shop}\n",
		"apps/web/cm.yaml":  "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: web, namespace: web}\n",
	})
	repo, err := Open(root, nil, nil)
	require.NoError(t, err)
	for folder, name := range map[string]string{
		"apps/shop": "Kustomization flux-system/shop (declared at clusters/prod/apps.json)",
		"apps/web":  "Kustomization flux-system/web (declared at clusters/prod/list.yaml)",
	} {
		got := repo.AppliedBy(folder)
		require.Len(t, got.Appliers, 1, "%s: %+v", folder, got.Appliers)
		assert.Equal(t, name, got.Appliers[0].Name)
		assert.Equal(t, manifestanalyzer.ApplierMayApply, got.Appliers[0].Applies)
	}
}

// A source that filters the files it serves is a gap the applier's answer does not explain: it stays
// in what the repository does not tell.
func TestUnknown_ASourceFilterOfAListedApplierStays(t *testing.T) {
	root := repoWith(t, map[string]string{
		"clusters/prod/sync.yaml": fluxSource + `  ignore: "/scripts"
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: shop, namespace: flux-system}
spec:
  path: ./apps/shop
  sourceRef: {kind: GitRepository, name: flux-system}
`,
		"apps/shop/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: shop, namespace: shop}\n",
	})
	repo, err := Open(root, []string{selfURL}, nil)
	require.NoError(t, err)
	applied := repo.AppliedBy("apps/shop")
	require.Len(t, applied.Appliers, 1)
	unknown := repo.Unknown("apps/shop", nil, nil, applied)
	require.NotEmpty(t, unknown)
	assert.Contains(t, unknown[0], "filters the files it serves")
}

// A manifest too large to read may declare the applier of any folder, so "nothing applies it" is not
// known, and the answer names the file.
func TestAppliedBy_AManifestThatIsNotReadLeavesTheAnswerOpen(t *testing.T) {
	root := t.TempDir()
	for p, content := range map[string]string{
		"apps/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n",
		"controllers/apply.yaml": "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n" +
			"  name: apps\nspec:\n  path: ./apps\n# " + strings.Repeat("x", manifestanalyzer.MaxManifestBytes),
	} {
		full := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	repo, err := Open(root, nil, nil)
	require.NoError(t, err)
	applied := repo.AppliedBy("apps")
	assert.Empty(t, applied.Appliers)
	assert.False(t, applied.Complete)
	unknown := strings.Join(repo.Unknown("apps", nil, nil, applied), "\n")
	assert.Contains(t, unknown, "controllers/apply.yaml is not read")
}
