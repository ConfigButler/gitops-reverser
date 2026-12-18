// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/repograph"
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

// A document the build does not render is left alone by the sweep, and says so; a file in the
// kustomization's folder that no kustomization lists is a manifest no build renders. Each keeps the
// folder from being a full mirror, and the detail tells them apart.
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
	assert.Contains(t, mirror.Detail, "1 manifest the folder's builds read is not rendered by them: the sweep "+
		"leaves it alone")
	assert.Contains(t, mirror.Detail, "1 manifest in a kustomization's folder is not read by the folder's builds")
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

// targetAt is gitTarget with its folder at folder.
func targetAt(folder string) string {
	return strings.Replace(gitTarget(""), "path: apps/shop", "path: "+folder, 1)
}

const fluxSync = `apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata:
  name: flux-system
  namespace: flux-system
spec:
  url: https://example.com/repo.git
`

// Two Kustomizations apply two subfolders of the folder, and one sets targetNamespace: the
// coverage of what the other applies stays known.
func TestCheck_ATransformCoversOnlyWhatItsApplierApplies(t *testing.T) {
	root := repoWith(t, map[string]string{
		"clusters/prod/sync.yaml": fluxSync + `---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: shop, namespace: flux-system}
spec:
  path: ./apps/shop
  targetNamespace: other
  sourceRef: {kind: GitRepository, name: flux-system}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: web, namespace: flux-system}
spec:
  path: ./apps/web
  sourceRef: {kind: GitRepository, name: flux-system}
`,
		"apps/shop/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings, namespace: team-a}\n",
		"apps/web/cm.yaml":  "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: web, namespace: team-a}\n",
	})
	r := check(t, root, targetAt("apps")+watchRuleYAML("    - resources: [configmaps]\n"),
		func(o *CheckOptions) { o.SelfURLs = []string{"https://example.com/repo.git"} })

	shop := coverageOf(t, r, "ConfigMap", "settings")
	assert.Equal(t, CoverageUnknown, shop.Answer)
	assert.Contains(t, shop.Reason, "targetNamespace")
	web := coverageOf(t, r, "ConfigMap", "web")
	assert.Equal(t, CoverageSelected, web.Answer, "%+v", web)
}

// check and scan-repo answer whether one folder can be a full mirror alike: both read every build a
// writer of the folder makes, a nested one that reads a base outside it included.
func TestCheck_AndScanRepoAgreeOnAFullMirror(t *testing.T) {
	root := repoWith(t, map[string]string{
		"base/kustomization.yaml":       "resources: [s.yaml]\n",
		"base/s.yaml":                   "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: other, namespace: team-a}\n",
		"envs/a.yaml":                   "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings, namespace: team-a}\n",
		"envs/prod/kustomization.yaml":  "resources: [../../base]\n",
		"apps/kustomization.yaml":       "resources: [cm.yaml]\n",
		"apps/cm.yaml":                  "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: cm, namespace: team-a}\n",
		"apps/extra/kustomization.yaml": "resources: [../../base]\n",
	})
	scan, err := repograph.ScanRepo(context.Background(), root, nil, manifestanalyzer.RepoChecks{})
	require.NoError(t, err)
	for _, folder := range []string{"envs", "apps"} {
		r := check(t, root, targetAt(folder)+watchRuleYAML("    - resources: [configmaps]\n"))
		var scanned *manifestanalyzer.RepoCandidate
		for i := range scan.Candidates {
			if scan.Candidates[i].Path == folder {
				scanned = &scan.Candidates[i]
			}
		}
		require.NotNil(t, scanned, "scan-repo lists %s", folder)
		mirror := r.KeepingInSync.Circumstances[0]
		assert.Equal(t, CircumstanceMissing, mirror.Status, "check of %s: %s", folder, mirror.Detail)
		assert.Equal(t, manifestanalyzer.MirrorNo, scanned.Mirror.Answer, "scan-repo of %s: %s", folder,
			scanned.Mirror.Detail)
		assert.Contains(t, scanned.Mirror.Detail, "outside the folder")
	}
}

// Two overlays of the folder render one base: its object is one object of the cluster, and the
// counts say one, not two. The text names the build of each row.
func TestCheck_ABaseTwoBuildsRenderIsCountedOnce(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/base/kustomization.yaml":    "resources: [cm.yaml]\n",
		"apps/base/cm.yaml":               "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings, namespace: team-a}\n",
		"apps/prod/kustomization.yaml":    "resources: [../base]\n",
		"apps/staging/kustomization.yaml": "resources: [../base]\n",
	})
	r := check(t, root, targetAt("apps")+watchRuleYAML("    - resources: [secrets]\n"))
	require.Len(t, r.Coverage, 2, "one row per build")
	for _, c := range r.Checks {
		if c.Name == "coverage" {
			assert.Equal(t, "1 manifest is outside every rule", c.Detail)
		}
	}
	assert.Contains(t, r.KeepingInSync.Circumstances[1].Detail, "1 manifest is outside")
}

// A Flux Kustomization saved as kustomization.yaml makes no build: the folder is not a kustomize
// folder, and no manifest of it is said to go unrendered.
func TestCheck_AFluxKustomizationInKustomizationYAMLMakesNoBuild(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/kustomization.yaml": `apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: shop, namespace: flux-system}
spec:
  path: ./apps/other
  sourceRef: {kind: GitRepository, name: flux-system}
`,
		"apps/shop/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings, namespace: team-a}\n",
	})
	r := check(t, root, gitTarget("")+watchRuleYAML("    - resources: [configmaps]\n"))
	assert.Empty(t, r.Builds)
	assert.NotContains(t, r.KeepingInSync.Circumstances[0].Detail, "not rendered")
	assert.NotContains(t, r.KeepingInSync.Circumstances[0].Detail, "not read by the folder's builds")
}

// In a namespace-free folder, the applier gives a namespace-less object a build renders its
// namespace: the folder's declared namespace is for the documents no kustomization governs, so
// the object's coverage is unknown, not selected in that namespace.
func TestCheck_ANamespaceLessRenderedObjectIsTheAppliersToPlace(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/kustomization.yaml": "resources: [cm.yaml]\n",
		"apps/shop/cm.yaml":            "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings}\n",
	})
	r := check(t, root, gitTarget("  serializeNamespace: false\n")+watchRuleYAML(configMapRule))
	c := coverageOf(t, r, "ConfigMap", "settings")
	assert.Equal(t, CoverageUnknown, c.Answer, "%+v", c)
	assert.Contains(t, c.Reason, "the applier decides it")
}

// A file holding a List and a document a patch deletes: the List's items render, and the deleted
// document keeps a row of its own, as not rendered.
func TestCheck_ADeletedDocumentBesideAListKeepsItsRow(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/kustomization.yaml": "resources: [resources.yaml]\npatches:\n  - path: delete-gone.yaml\n",
		"apps/shop/resources.yaml": `apiVersion: v1
kind: ConfigMapList
items:
  - apiVersion: v1
    kind: ConfigMap
    metadata: {name: kept, namespace: team-a}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: gone, namespace: team-a}
`,
		"apps/shop/delete-gone.yaml": "$patch: delete\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: gone, namespace: team-a}\n",
	})
	r := check(t, root, gitTarget("")+watchRuleYAML(configMapRule))
	gone := coverageOf(t, r, "ConfigMap", "gone")
	assert.True(t, gone.NotRendered, "%+v", gone)
	kept := coverageOf(t, r, "ConfigMap", "kept")
	assert.Equal(t, "apps/shop", kept.Build)
}
