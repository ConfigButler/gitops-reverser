// SPDX-License-Identifier: Apache-2.0

package repograph

import (
	"os"
	"path/filepath"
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

	rep, err := ScanRepo(t.Context(), root, nil)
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
	_, err := ScanRepo(t.Context(), file, nil)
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
