// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// corpus is a scenario of the layout corpus: its repository, and its configuration files joined
// into the one file check reads.
func corpus(t *testing.T, scenario string, configFiles ...string) (string, string) {
	t.Helper()
	dir := filepath.Join("..", "..", "test", "fixtures", "layout-corpus", scenario)
	parts := make([]string, 0, len(configFiles))
	for _, f := range configFiles {
		content, err := os.ReadFile(filepath.Join(dir, "config", f))
		require.NoError(t, err)
		parts = append(parts, string(content))
	}
	return filepath.Join(dir, "repository"), strings.Join(parts, "\n---\n")
}

func selfURL(urls ...string) func(*CheckOptions) {
	return func(o *CheckOptions) { o.SelfURLs = append(o.SelfURLs, urls...) }
}

func remainingMentions(r *CheckReport, text string) bool {
	return slices.ContainsFunc(r.Remaining, func(s string) bool { return strings.Contains(s, text) })
}

const fluxSource = `apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata: {name: flux-system, namespace: flux-system}
spec:
  url: https://example.org/team-repo.git
`

// fluxKustomization applies path from the flux-system source, with extra spec lines.
func fluxKustomization(path, extraSpec string) string {
	return `---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: shop, namespace: flux-system}
spec:
  path: ` + path + `
  sourceRef: {kind: GitRepository, name: flux-system}
` + extraSpec
}

// shopOverlay is a kustomize overlay at apps/shop over a base beside it, in the folder: the base's
// ConfigMap carries no namespace and no team label in Git, and the overlay gives it both.
func shopOverlay(extra map[string]string) map[string]string {
	files := map[string]string{
		"apps/shop/base/kustomization.yaml": "resources: [cm.yaml]\n",
		"apps/shop/base/cm.yaml":            "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings}\n",
		"apps/shop/kustomization.yaml": `namespace: team-a
labels:
  - pairs: {team: shop}
resources: [base, deploy.yaml]
`,
		"apps/shop/deploy.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\n",
	}
	for p, c := range extra {
		files[p] = c
	}
	return files
}

const shopSelector = `    - apiGroups: ["", apps]
      resources: [configmaps, deployments]
      objectSelector: {matchLabels: {team: shop}}
`

// What a kustomize overlay renders is what coverage answers: the namespace its namespace:
// transformer sets and the labels it adds decide selection, not the documents as written.
func TestCheck_KustomizeOverlayIsCoveredAsItRenders(t *testing.T) {
	r := check(t, repoWith(t, shopOverlay(nil)), gitTarget("")+watchRuleYAML(shopSelector))

	cm := coverageOf(t, r, "ConfigMap", "settings")
	assert.Equal(t, CoverageSelected, cm.Answer, "%+v", cm)
	assert.Equal(t, "team-a", cm.Namespace, "the namespace: transformer sets it")
	assert.Equal(t, map[string]string{"team": "shop"}, cm.Labels, "the overlay's labels, not the base's")
	assert.Equal(t, "apps/shop", cm.Build)
	assert.Equal(t, "base/cm.yaml", cm.Path, "the file it is rendered from")
	assert.Equal(t, CoverageSelected, coverageOf(t, r, "Deployment", "web").Answer)
	assert.Len(t, r.Coverage, 2, "each document is answered once, as rendered")

	require.Len(t, r.Builds, 1)
	assert.Equal(t, BuildAnswer{Dir: "apps/shop", Objects: 2}, r.Builds[0])
	assert.Equal(t, CircumstanceMet, r.KeepingInSync.Circumstances[0].Status,
		"renders every manifest it holds, with no base outside it and no applier: %+v", r.KeepingInSync)
	assert.Equal(t, CircumstanceMet, r.KeepingInSync.Circumstances[1].Status)
}

// A document the build does not render is left alone by the sweep, and says so; a file no
// kustomization lists is applied as written, and keeps the folder from being a full mirror.
func TestCheck_DocumentsTheBuildDoesNotRenderAreLeftAlone(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/kustomization.yaml": `resources: [cm.yaml, gone.yaml]
patches:
  - path: delete-gone.yaml
`,
		"apps/shop/cm.yaml":          shopConfigMap,
		"apps/shop/gone.yaml":        "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: gone, namespace: team-a}\n",
		"apps/shop/delete-gone.yaml": "$patch: delete\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: gone, namespace: team-a}\n",
		"apps/shop/loose.yaml":       "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: loose, namespace: team-a}\n",
	})
	r := check(t, root, gitTarget("")+watchRuleYAML("    - resources: [configmaps]\n"))

	cm := coverageOf(t, r, "ConfigMap", "settings")
	assert.Equal(t, CoverageSelected, cm.Answer)
	assert.Equal(t, "apps/shop", cm.Build)
	gone := coverageOf(t, r, "ConfigMap", "gone")
	assert.True(t, gone.NotRendered, "%+v", gone)
	assert.Contains(t, gone.Reason, "leaves it alone")
	loose := coverageOf(t, r, "ConfigMap", "loose")
	assert.Equal(t, CoverageSelected, loose.Answer, "a file no kustomization lists is applied as written")
	assert.Empty(t, loose.Build)

	mirror := r.KeepingInSync.Circumstances[0]
	assert.Equal(t, CircumstanceMissing, mirror.Status)
	assert.Contains(t, mirror.Detail, "2 manifests the folder holds are not rendered by its build")
}

// A configMapGenerator's ConfigMaps are covered like any other object, and say which generator
// renders them. The layout corpus's generator folder.
func TestCheck_GeneratedConfigMapIsCoveredByARule(t *testing.T) {
	root, _ := corpus(t, "shapes/9-kustomize-config-map-generator")
	config := `apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata: {name: coffee, namespace: coffee}
spec:
  gitBranchRef: {name: main}
  kubeProviderRef: {name: local, namespace: gitops-reverser}
  path: apps/coffee
---
apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata: {name: coffee, namespace: coffee}
spec:
  gitTargetRef: {name: coffee}
  rules:
    - apiGroups: [""]
      resources: [configmaps]
      objectSelector: {matchLabels: {team: baristas}}
`
	r := check(t, root, config)

	branding := coverageOf(t, r, "ConfigMap", "coffee-branding")
	assert.Equal(t, CoverageSelected, branding.Answer, "its generator's options give it the label: %+v", branding)
	assert.Equal(t, "the ConfigMapGenerator in kustomization.yaml", branding.Generator)
	assert.Equal(t, "kustomization.yaml", branding.Path)
	menu := coverageOf(t, r, "ConfigMap", "coffee-menu")
	assert.Equal(t, CoverageNotSelected, menu.Answer, "a generated object without the label: %+v", menu)
	assert.NotEmpty(t, menu.Generator)
	assert.Equal(t, CoverageOutside, coverageOf(t, r, "Deployment", "coffee").Answer)
	assert.Equal(t, ExitPassed, r.ExitCode)
}

// A build that fails renders nothing anyone can read: what it would render stays unknown, with the
// build's error, and --strict fails on it.
func TestCheck_BuildThatFailsStaysUnknown(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/kustomization.yaml": "resources: [cm.yaml, missing.yaml]\n",
		"apps/shop/cm.yaml":            shopConfigMap,
	})
	config := gitTarget("") + watchRuleYAML("    - resources: [configmaps]\n")
	r := check(t, root, config)

	require.Len(t, r.Builds, 1)
	assert.Contains(t, r.Builds[0].Error, "missing.yaml")
	cm := coverageOf(t, r, "ConfigMap", "settings")
	assert.Equal(t, CoverageUnknown, cm.Answer)
	assert.Contains(t, cm.Reason, "the build of apps/shop fails")
	assert.Equal(t, CheckFailed, r.FolderChecks.Status, "the writer refuses a folder whose build fails")
	assert.Equal(t, CircumstanceMissing, r.KeepingInSync.Circumstances[0].Status)
	covered := r.KeepingInSync.Circumstances[1]
	assert.Equal(t, CircumstanceUnknown, covered.Status, "an empty coverage is not a covered one")
	assert.Contains(t, covered.Detail, "fails")
	assert.True(t, remainingMentions(r, "the kustomize build of apps/shop fails"), "%q", r.Remaining)
	assert.Equal(t, ExitFailed, check(t, root, config, strict).ExitCode)
}

// A Flux Kustomization whose path is the folder applies it, and the check names it. With no
// transform, the coverage of the labels in Git stands.
func TestCheck_FolderAFluxKustomizationApplies(t *testing.T) {
	root := repoWith(t, shopOverlay(map[string]string{
		"clusters/prod/sync.yaml": fluxSource + fluxKustomization("./apps/shop", ""),
	}))
	r := check(t, root, gitTarget("")+watchRuleYAML(shopSelector), selfURL("https://example.org/team-repo.git"))

	require.NotNil(t, r.AppliedBy)
	assert.True(t, r.AppliedBy.Complete)
	require.Len(t, r.AppliedBy.Appliers, 1)
	a := r.AppliedBy.Appliers[0]
	assert.Equal(t, ApplierApplies, a.Applies)
	assert.Equal(t, "Kustomization flux-system/shop (declared at clusters/prod/sync.yaml)", a.Name)
	assert.Equal(t, []string{"apps/shop"}, a.Paths)
	assert.Empty(t, a.Transforms)
	assert.Equal(t, CoverageSelected, coverageOf(t, r, "ConfigMap", "settings").Answer)
	assert.Equal(t, CircumstanceMet, r.KeepingInSync.Circumstances[0].Status)
	assert.Contains(t, r.Checks, CheckResult{Name: "who applies the folder", Status: CheckPassed, Detail: a.Name})
}

// A targetNamespace or a postBuild changes what the cluster holds: under it, which rule covers an
// object is unknown, and the folder cannot be a full mirror.
func TestCheck_FluxTargetNamespaceMakesCoverageUnknown(t *testing.T) {
	root := repoWith(t, shopOverlay(map[string]string{
		"clusters/prod/sync.yaml": fluxSource + fluxKustomization("./apps/shop", `  targetNamespace: team-b
  postBuild:
    substitute: {color: blue}
`),
	}))
	r := check(t, root, gitTarget("")+watchRuleYAML(shopSelector), selfURL("https://example.org/team-repo.git"))

	require.Len(t, r.AppliedBy.Appliers, 1)
	a := r.AppliedBy.Appliers[0]
	assert.Equal(t, []string{"spec.targetNamespace: team-b", "spec.postBuild"}, a.Transforms)
	assert.True(t, a.ChangesCoverage)
	cm := coverageOf(t, r, "ConfigMap", "settings")
	assert.Equal(t, CoverageUnknown, cm.Answer)
	assert.Contains(t, cm.Reason, "sets spec.targetNamespace: team-b, spec.postBuild")
	mirror := r.KeepingInSync.Circumstances[0]
	assert.Equal(t, CircumstanceMissing, mirror.Status)
	assert.Contains(t, mirror.Detail, "the cluster holds what that makes")
}

// A deployer whose source is a URL the check does not know as this repository's may apply the
// folder: a gap, never a "no". --self-url ties the URL to the repository, and the answer is proven.
func TestCheck_DeployerInAnotherRepositoryIsAGapUntilSelfURL(t *testing.T) {
	root := repoWith(t, shopOverlay(map[string]string{
		"clusters/prod/sync.yaml": fluxSource + fluxKustomization("./apps/shop", "  targetNamespace: team-b\n"),
		"clusters/prod/app.yaml": `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: shop, namespace: argocd}
spec:
  destination: {server: https://kubernetes.default.svc}
  source: {repoURL: https://example.org/other.git, path: apps/shop}
`,
	}))
	config := gitTarget("") + watchRuleYAML(shopSelector)

	r := check(t, root, config)
	assert.False(t, r.AppliedBy.Complete)
	require.Len(t, r.AppliedBy.Appliers, 2, "%+v", r.AppliedBy)
	for _, a := range r.AppliedBy.Appliers {
		assert.Equal(t, ApplierMayApply, a.Applies, a.Name)
		assert.Contains(t, a.Reason, "--self-url", a.Name)
	}
	assert.True(t, remainingMentions(r, "Application argocd/shop"), "%q", r.Remaining)
	assert.True(t, remainingMentions(r, "https://example.org/other.git"), "%q", r.Remaining)
	assert.Equal(t, CoverageUnknown, coverageOf(t, r, "ConfigMap", "settings").Answer,
		"a deployer that may apply the folder with a targetNamespace leaves coverage unknown")
	assert.Equal(t, CircumstanceUnknown, r.KeepingInSync.Circumstances[0].Status)
	assert.Contains(t, r.Checks, CheckResult{Name: "who applies the folder", Status: CheckUnknown,
		Detail: "an object whose source is not known to be this repository may apply it; see what remains"})

	resolved := check(t, root, config, selfURL("https://example.org/team-repo.git"))
	var verdicts []string
	for _, a := range resolved.AppliedBy.Appliers {
		verdicts = append(verdicts, a.Name+": "+string(a.Applies))
	}
	assert.Equal(t, []string{
		"Kustomization flux-system/shop (declared at clusters/prod/sync.yaml): applies",
		"Application argocd/shop (declared at clusters/prod/app.yaml): may apply",
	}, verdicts, "the Application still reads another URL")
	assert.Equal(t, CircumstanceMissing, resolved.KeepingInSync.Circumstances[0].Status)
}

// The first circumstance for keeping a folder in sync: a self-contained kustomize folder of the
// corpus can be a full mirror; the corpus's overlay over a base outside it cannot; whether a folder
// an applier may transform can is unknown.
func TestCheck_MirrorFitness(t *testing.T) {
	root, config := corpus(t, "shapes/5-kustomize-single-folder", "gittarget.yaml", "watchrule.yaml")
	r := check(t, root, config)
	assert.Equal(t, CircumstanceMet, r.KeepingInSync.Circumstances[0].Status, "%+v", r.KeepingInSync)

	root, config = corpus(t, "shapes/6-kustomize-base-and-overlays", "gittarget-prod.yaml", "watchrule-prod.yaml")
	r = check(t, root, config)
	assert.Equal(t, CheckPassed, r.FolderChecks.Status,
		"the folder checks render the overlay as the writer does, its base outside the folder included: %+v",
		r.FolderChecks)
	assert.Equal(t, []string{"apps/checkout/base/deployment.yaml", "apps/checkout/base/kustomization.yaml"},
		r.BuildReads.Outside)
	mirror := r.KeepingInSync.Circumstances[0]
	assert.Equal(t, CircumstanceMissing, mirror.Status)
	assert.Contains(t, mirror.Detail, "a base the sync cannot mirror")
	deployment := coverageOf(t, r, "Deployment", "checkout")
	assert.Equal(t, "../../base/deployment.yaml", deployment.Path)
	assert.Equal(t, "shop-prod", deployment.Namespace)

	unsure := check(t, repoWith(t, shopOverlay(map[string]string{
		"clusters/prod/sync.yaml": fluxSource + fluxKustomization("./apps", "  targetNamespace: team-b\n"),
	})), gitTarget("")+watchRuleYAML(shopSelector))
	mirror = unsure.KeepingInSync.Circumstances[0]
	assert.Equal(t, CircumstanceUnknown, mirror.Status, "%+v", unsure.AppliedBy)
	assert.Contains(t, mirror.Detail, "if it applies the folder")
}

// An ignore line over a file a build reads still decides, and says what reads the file. The writer
// never reads an ignored file, so the build that needs it fails, as it does in the operator.
func TestCheck_IgnoreLineOverAFileABuildReads(t *testing.T) {
	root := repoWith(t, shopOverlay(nil))
	r := check(t, root, gitTarget("  ignoredFiles: [/deploy.yaml]\n")+watchRuleYAML(shopSelector))

	line := lineOf(t, r, "/deploy.yaml")
	assert.Equal(t, []string{"deploy.yaml"}, line.Decides)
	require.Len(t, line.ReadBy, 1)
	assert.Equal(t, FileReaders{
		Path: "deploy.yaml", Readers: []string{"the kustomize build of apps/shop (resources)"},
	}, line.ReadBy[0])
	require.Len(t, r.Builds, 1)
	assert.Contains(t, r.Builds[0].Error, "an ignored file is never read")
	assert.Equal(t, CheckFailed, r.FolderChecks.Status, "the writer refuses a folder whose build fails")
}
