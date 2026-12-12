// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"
	"testing"

	"github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// bindingTestRepo is the repository applierClaimLoop's worker writes.
const bindingTestRepo = "https://github.com/acme/platform"

// observedFluxClaim is a FluxClaim holding Kustomization name, whose status says it applies path
// of url on branch main, with the other objects applying the same GitRepository.
func observedFluxClaim(name, url, path string, alsoAppliedBy ...string) *configv1alpha3.FluxClaim {
	return claimOfKustomization(name, name, url, path, alsoAppliedBy...)
}

// claimOfKustomization is observedFluxClaim for a claim named claim holding Kustomization name.
func claimOfKustomization(claim, name, url, path string, alsoAppliedBy ...string) *configv1alpha3.FluxClaim {
	return fluxClaim(claim, func(c *configv1alpha3.FluxClaim) {
		c.Spec.KustomizationRef.Name = name
		c.Status.Source = &configv1alpha3.FluxClaimSource{
			GitRepository: meta.NamespacedObjectReference{Namespace: "team-a", Name: "platform"},
			URL:           url, Branch: "main", Path: path,
		}
		for _, other := range alsoAppliedBy {
			c.Status.Source.AlsoAppliedBy = append(c.Status.Source.AlsoAppliedBy,
				meta.NamespacedObjectKindReference{Kind: "Kustomization", Namespace: "team-a", Name: other})
		}
	})
}

// bindingTree declares, in namespace team-a, Kustomizations applying apps/web (web), apps
// (all-apps) and infrastructure (infra), each from this repository.
func bindingTree() []manifestedit.FileContent {
	kustomization := func(name, path string) string {
		return "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: " + name +
			"\n  namespace: team-a\nspec:\n  path: " + path + "\n  sourceRef:\n    kind: GitRepository\n" +
			"    name: platform\n"
	}
	return []manifestedit.FileContent{
		{Path: "clusters/prod/sync.yaml", Content: []byte("apiVersion: source.toolkit.fluxcd.io/v1\n" +
			"kind: GitRepository\nmetadata:\n  name: platform\n  namespace: team-a\nspec:\n  url: " +
			bindingTestRepo + "\n---\n" + kustomization("web", "./apps/web") + "---\n" +
			kustomization("all-apps", "./apps") + "---\n" + kustomization("infra", "./infrastructure"))},
		{Path: "apps/web/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web\n")},
		{Path: "infrastructure/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n")},
	}
}

func TestObservedAppliers_AreWhatTheBranchsClaimsObserve(t *testing.T) {
	onBranch := applierTestTarget("web", true)
	elsewhere := applierTestTarget("api", true)
	otherBranch := applierTestTarget("docs", true, func(g *configv1alpha3.GitTarget) {
		g.Spec.GitBranchRef.Name = testGitBranchName("test-provider", "release")
	})
	l, _ := applierClaimLoop(t, onBranch, elsewhere, otherBranch,
		observedFluxClaim("web", bindingTestRepo+".git", "./apps/web", "all-apps"),
		observedFluxClaim("api", "https://github.com/acme/other", "./apps/api"),
		observedFluxClaim("docs", bindingTestRepo, "./docs"))

	assert.Equal(t, []depgraph.Applier{
		{Kind: "Kustomization", Namespace: "team-a", Name: "all-apps"},
		{Kind: "Kustomization", Namespace: "team-a", Name: "web", Path: "./apps/web", Held: true},
	}, l.w.observedAppliers(), "a claim observing another repository or branch binds nothing")
}

func TestObservedAppliers_AFailedListingKeepsTheLast(t *testing.T) {
	l, _ := applierClaimLoop(t, applierTestTarget("web", true),
		observedFluxClaim("web", bindingTestRepo, "./apps/web"))
	first := l.w.observedAppliers()
	require.Len(t, first, 1)
	l.w.Client = interceptor.NewClient(l.w.Client.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("the API server is away")
		},
	})
	assert.Equal(t, first, l.w.observedAppliers())
}

func TestBindingOf_SaysWhetherTheClaimedApplierAppliesTheFolder(t *testing.T) {
	cases := []struct {
		name, kustomization, path string
		want                      depgraph.FolderVerdict
		message                   string
	}{
		{"the claim holds the folder's applier", "web", "./apps/web", depgraph.FolderApplied,
			"applies apps/web"},
		{"the claim holds an applier of other folders", "infra", "./infrastructure", depgraph.FolderNotApplied,
			"the tree applies apps/web through Kustomization team-a/all-apps (declared at clusters/prod/sync.yaml), " +
				"Kustomization team-a/web (declared at clusters/prod/sync.yaml)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := applierTestTarget("web", true)
			l, _ := applierClaimLoop(t, target, claimOfKustomization("web", tc.kustomization, bindingTestRepo, tc.path))
			g := depgraph.New(bindingTree(), depgraph.Options{
				SelfURLs: []string{bindingTestRepo}, Appliers: l.w.observedAppliers(),
			})
			report := l.w.bindingOf(t.Context(), target, g, "apps/web")
			assert.Equal(t, "FluxClaim/web", report.Claim)
			assert.Equal(t, tc.want, report.Verdict, report.Message)
			assert.Contains(t, report.Message, tc.message)
		})
	}
}

// A claim created again under its old name, for another applier or in another cluster, does not inherit
// what the one before read.
func TestObservedAppliers_AReadingIsOfTheApplierTheClaimNamesNow(t *testing.T) {
	var none *ObservedAppliers
	claim := observedFluxClaim("web", bindingTestRepo, "")
	none.Observe(claim, "{}", "", ApplierWriters{})
	none.Forget(claim.ClaimKind(), client.ObjectKeyFromObject(claim))
	_, _, ok := none.Of(claim)
	assert.False(t, ok, "a nil one observes nothing")

	observed := &ObservedAppliers{}
	observed.Observe(claim, "{}", "", ApplierWriters{})
	_, path, ok := observed.Of(claim)
	require.True(t, ok)
	assert.Equal(t, ".", path, "a Kustomization that names no path applies the whole repository")

	other := claim.DeepCopy()
	other.Spec.KustomizationRef.Name = "api"
	_, _, ok = observed.Of(other)
	assert.False(t, ok, "another Kustomization")
	elsewhere := claim.DeepCopy()
	elsewhere.Spec.KubeProviderRef.Name = "another-cluster"
	_, _, ok = observed.Of(elsewhere)
	assert.False(t, ok, "another cluster")

	otherRepository := claim.DeepCopy()
	otherRepository.Status.Source.URL = "https://github.com/acme/other"
	_, _, ok = observed.Of(otherRepository)
	assert.False(t, ok, "a claim whose status is of another repository than the reading")
	otherBranch := claim.DeepCopy()
	otherBranch.Status.Source.Branch = "release"
	_, _, ok = observed.Of(otherBranch)
	assert.False(t, ok, "or of another branch")

	observed.Observe(claim, "", "", ApplierWriters{})
	_, _, ok = observed.Of(claim)
	assert.False(t, ok, "a check that read nothing takes it back")
}

func TestBindingOf_SaysNothingOfAClaimObservingAnotherRepository(t *testing.T) {
	target := applierTestTarget("web", true)
	l, _ := applierClaimLoop(t, target, observedFluxClaim("web", "https://github.com/acme/other", "./apps/web"))
	g := depgraph.New(bindingTree(), depgraph.Options{SelfURLs: []string{bindingTestRepo}})
	assert.Equal(t, BindingReport{}, l.w.bindingOf(t.Context(), target, g, "apps/web"),
		"ApplierClaimReady reports a source mismatch on its own")
}

// observedAppliers are the appliers graphInputs hands the graph.
func (w *BranchWorker) observedAppliers() []depgraph.Applier {
	_, appliers := w.graphInputs()
	return appliers
}

// After an applier's object changed, what it left applied is the object before's until the applier
// reports that it applied another revision than that object may have. An apply running when the change was
// seen may be the object before's.
func TestObservedAppliers_AChangeHoldsUntilAnotherRevisionIsApplied(t *testing.T) {
	observed := &ObservedAppliers{}
	claim := observedFluxClaim("web", bindingTestRepo, "./apps/web")
	read := func(declaration, applied, attempted string) bool {
		claim.Status.Source.AppliedRevision, claim.Status.Source.AttemptedRevision = applied, attempted
		observed.Observe(claim, declaration, "./apps/web", ApplierWriters{})
		return observed.ChangedSinceApplied(claim)
	}
	assert.False(t, read("{1}", "main@sha1:aaa", ""), "the first reading")
	assert.False(t, read("{1}", "main@sha1:bbb", ""), "another revision of the same object")
	assert.True(t, read("{2}", "main@sha1:bbb", ""), "the object changed")
	assert.True(t, read("{2}", "main@sha1:bbb", "main@sha1:ccc"), "an apply is running")
	assert.False(t, read("{2}", "main@sha1:ccc", ""), "it applied with the new object")

	assert.True(t, read("{3}", "main@sha1:ccc", "main@sha1:ddd"), "it changed while an apply runs")
	assert.True(t, read("{3}", "main@sha1:ddd", ""), "that apply may have read the object before")
	assert.False(t, read("{3}", "main@sha1:eee", ""))

	assert.False(t, read("", "main@sha1:eee", ""), "its GitRepository filters files now, so nothing is known at all")
	assert.True(t, read("{3}", "main@sha1:eee", ""), "the same object, after a time nobody could tell what it was")
	assert.False(t, read("{3}", "main@sha1:fff", ""))

	observed = &ObservedAppliers{}
	assert.False(t, read("", "main@sha1:fff", ""))
	assert.True(t, read("{4}", "main@sha1:fff", ""), "what it applied before it could be told is not known")
	assert.False(t, read("{4}", "main@sha1:abc", ""))
	var none *ObservedAppliers
	assert.False(t, none.ChangedSinceApplied(claim))
}
