// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kustomize/kyaml/filesys"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// A kustomization.yaml is untrusted input: it comes out of a user's repository, and the
// renderer we now hand it to is a library we do not own. These are the tests for what it
// does with content nobody would write on purpose — and for the one shape that makes a
// folder INVISIBLE to the refusal path rather than merely broken.

// An images: entry's name: is a regular expression. Kustomize up to api v0.21.1 (what
// Flux builds with) panics on `- name: "ngin["`; newer ones silently match nothing. Either
// way the folder does not do what it says, so we refuse before krusty ever sees it.
func TestRenderRoot_InvalidImageNameIsRefusedBeforeTheBuild(t *testing.T) {
	files := imageFixture("nginx:v1", "  - name: \"ngin[\"\n    newTag: \"2.0\"\n")

	rendered, err := renderRoot(files, ".") // must not panic

	require.Nil(t, rendered)
	require.ErrorIs(t, err, errInvalidImageName)
	require.Contains(t, err.Error(), "images[0].name")
}

// A name that IS a valid regex still builds — kustomize's matching is regex matching, and
// refusing more than kustomize refuses would refuse folders that deploy in production.
func TestRenderRoot_ValidRegexImageNameStillBuilds(t *testing.T) {
	files := imageFixture("nginx:v1", "  - name: \"ngin.\"\n    newTag: \"2.0\"\n")

	rendered, err := renderRoot(files, ".")

	require.NoError(t, err)
	require.Len(t, rendered, 1)
	slots := collectImageSlots(rendered[0].Object.Object)
	require.Len(t, slots, 1)
	// Measured against kustomize: `ngin.` matches `nginx`. Our own matcher used to compare
	// names for equality and did NOT (B1) — which is why attribution now reads kustomize's
	// dyes instead of re-deciding what matched.
	require.Equal(t, "nginx:2.0", slots[0].image)
}

// The counterfactual render must go through the same renderer as the baseline, and must not
// be able to corrupt the scan it is probing. Both halves matter: attribution and verification
// are only worth anything if the question is asked of the renderer that gives the answer.
func TestRenderRootWith_RendersTheReplacementAndLeavesTheScanAlone(t *testing.T) {
	files := imageFixture("nginx:v1", "  - name: nginx\n    newTag: v2\n")
	replacement := []byte("resources:\n  - deployment.yaml\nimages:\n  - name: nginx\n    newTag: v3\n")

	rendered, err := renderRootWith(files, ".", map[string][]byte{"kustomization.yaml": replacement})

	require.NoError(t, err)
	require.Len(t, rendered, 1)
	slots := collectImageSlots(rendered[0].Object.Object)
	require.Len(t, slots, 1)
	require.Equal(t, "nginx:v3", slots[0].image, "the build must see the counterfactual")
	require.Contains(t, string(files[1].Content), "newTag: v2", "the scan must survive the probe unchanged")
}

// A replacement for a path the scan does not hold is ignored, never appended: a probe may
// perturb the tree kustomize builds, not invent a file the repository does not contain.
func TestRenderRootWith_IgnoresAReplacementForAnAbsentPath(t *testing.T) {
	files := imageFixture("nginx:v1", "  - name: nginx\n    newTag: v2\n")

	rendered, err := renderRootWith(files, ".", map[string][]byte{
		"not/in/the/scan.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ghost\n"),
	})

	require.NoError(t, err)
	require.Len(t, rendered, 1, "the phantom file must not have been rendered")
}

// kustomization.yml is a build directive everywhere else in the analyzer, so it has to be
// one here too. Matching the root against the literal "kustomization.yaml" left a .yml root
// building with no buildMetadata at all: the objects came back with no origin and no
// transformations, which reads downstream as "this file is governed by nothing".
func TestRenderRoot_KustomizationYMLCarriesProvenance(t *testing.T) {
	files := imageFixture("nginx:v1", "  - name: nginx\n    newTag: v2\n")
	files[1].Path = "kustomization.yml"

	rendered, err := renderRoot(files, ".")

	require.NoError(t, err)
	require.Len(t, rendered, 1)
	require.Equal(t, "deployment.yaml", rendered[0].OriginPath, "the source file must be attributable")
	require.NotEmpty(t, rendered[0].TransformedBy, "the override chain must be readable")
}

// panickingFS panics on every ReadFile, standing in for a panic anywhere inside krusty.
type panickingFS struct{ filesys.FileSystem }

func (panickingFS) ReadFile(string) ([]byte, error) { panic("read exploded") }

// The net under krusty: whatever panics in there, the caller gets an error and the process
// keeps its footing. Driven straight at build() with a filesystem that panics, because the
// one panic we found in kustomize itself was fixed upstream (api v0.21.2) and could not
// reach build() past the refusal above anyway.
func TestBuild_PanicBecomesAnError(t *testing.T) {
	fSys := filesys.MakeFsInMemory()
	require.NoError(t, fSys.WriteFile("/scan/kustomization.yaml", []byte("resources:\n  - deployment.yaml\n")))

	resMap, err := build(panickingFS{fSys}, "/scan") // must not panic

	require.Nil(t, resMap)
	require.ErrorIs(t, err, errBuildPanicked)
}

// A cycle has no render root — every directory in it is referenced by another — so a walk
// over renderRoots alone builds nothing there, records no failure, and the folder passes
// silently. That is the dangerous direction: no build means no chain, no chain means no
// ambiguity, and no ambiguity means the write-fan-in guard never fires on a folder
// kustomize cannot build at all.
func TestRenderChains_CycleIsBuiltAndRefused(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "a/kustomization.yaml", Content: []byte("resources:\n  - ../b\n  - cm.yaml\n")},
		{Path: "a/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n")},
		{Path: "b/kustomization.yaml", Content: []byte("resources:\n  - ../a\n")},
	}
	kusts := parseKustomizations(files)
	require.Empty(t, renderRoots(kusts), "a cycle has no render root; that is the whole problem")

	chains, _, failed, _ := renderChains(NewTreeRenderer(files, TreeRenderOptions{}), kusts)

	require.Empty(t, chains)
	require.Len(t, failed, 1, "the cycle must produce exactly one refusal, not one per member")
	require.Contains(t, failed["a/kustomization.yaml"], "cycle detected",
		"kustomize is the one that gets to call it a cycle; we only make sure it is asked")
}

// The representative built for a cycle is deterministic (sorted first), so the refusal
// names the same file on every reconcile instead of flapping between them.
func TestRenderTargets_CycleRepresentativeIsDeterministic(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "z/kustomization.yaml", Content: []byte("resources:\n  - ../m\n")},
		{Path: "m/kustomization.yaml", Content: []byte("resources:\n  - ../z\n")},
		{Path: "standalone/kustomization.yaml", Content: []byte("resources:\n  - cm.yaml\n")},
		{Path: "standalone/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n")},
	}
	kusts := parseKustomizations(files)

	for range 5 {
		require.Equal(t, []string{"standalone", "m"}, renderTargets(kusts),
			"real roots first, then one representative per rootless component")
	}
}

// kustomize builds ONE ImageTagTransformer PER images: ENTRY and stamps them all with the
// same origin, so a kustomization with three entries leaves three byte-identical
// transformation records on every object in the build. Each record would otherwise
// contribute that file's whole entry list again, tripling the chain.
func TestChainOf_DuplicateTransformationRecordsDoNotDuplicateEntries(t *testing.T) {
	files := imageFixture("app:v1",
		"  - name: app\n    newTag: v2\n  - name: other\n    newTag: v3\n  - name: third\n    newTag: v4\n")
	rendered, err := renderRoot(files, ".")
	require.NoError(t, err)
	require.Len(t, rendered, 1)
	require.Len(t, rendered[0].TransformedBy, 3,
		"kustomize records one transformation per images: entry — if this changes, the dedupe below is why")

	chain := chainOf(evidenceOf(rendered)[0].TransformedBy, parseKustomizations(files))

	require.NotNil(t, chain)
	require.Len(t, chain.Images, 3, "three entries, not three records × three entries")
}
