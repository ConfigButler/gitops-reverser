// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// fakeDiscovery serves the resource lists it holds; err is the discovery's error.
type fakeDiscovery struct {
	resources []*metav1.APIResourceList
	err       error
}

func (f fakeDiscovery) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	var groups []*metav1.APIGroup
	for _, rl := range f.resources {
		gv, _ := schema.ParseGroupVersion(rl.GroupVersion)
		v := metav1.GroupVersionForDiscovery{GroupVersion: rl.GroupVersion, Version: gv.Version}
		groups = append(groups, &metav1.APIGroup{Name: gv.Group, Versions: []metav1.GroupVersionForDiscovery{v},
			PreferredVersion: v})
	}
	return groups, f.resources, f.err
}

var watchVerbs = metav1.Verbs{"get", "list", "watch", "create", "update", "patch", "delete"}

// standardDiscovery serves ConfigMaps, Namespaces, Deployments, and GitOps Reverser's own kinds.
func standardDiscovery(extra ...*metav1.APIResourceList) fakeDiscovery {
	return fakeDiscovery{resources: append([]*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: watchVerbs},
			{Name: "namespaces", Kind: "Namespace", Verbs: watchVerbs},
		}},
		{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{
			{Name: "deployments", Kind: "Deployment", Namespaced: true, Verbs: watchVerbs},
		}},
		{GroupVersion: "configbutler.ai/v1alpha3", APIResources: []metav1.APIResource{
			{Name: "kubeproviders", Kind: "KubeProvider", Namespaced: true, Verbs: watchVerbs},
			{Name: "gitbranches", Kind: "GitBranch", Namespaced: true, Verbs: watchVerbs},
		}},
	}, extra...)}
}

func object(
	apiVersion, kind, namespace, name string,
	labels map[string]any,
	data map[string]any,
) *unstructured.Unstructured {
	meta := map[string]any{"name": name}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	if labels != nil {
		meta["labels"] = labels
	}
	obj := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
	if data != nil {
		obj["data"] = data
	}
	return &unstructured.Unstructured{Object: obj}
}

// liveCluster is a cluster of the given objects, with the team-a namespace, and the KubeProvider
// "local" and GitBranch "main" in team-a, whose default grants admit team-a. control holds the
// GitOps Reverser objects the operator's admission reads, the namespace included.
func liveCluster(
	t *testing.T,
	disco fakeDiscovery,
	objects ...runtime.Object,
) (*Cluster, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	return liveClusterWith(t, disco, []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}},
		inClusterProvider(),
		&configv1alpha3.GitBranch{ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "team-a"}},
	}, objects...)
}

// inClusterProvider is the KubeProvider "local" in team-a, which mirrors the cluster it is in.
func inClusterProvider() *configv1alpha3.KubeProvider {
	return &configv1alpha3.KubeProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: "team-a"},
		Spec:       configv1alpha3.KubeProviderSpec{InCluster: &configv1alpha3.KubeProviderInCluster{}},
	}
}

// liveClusterWith is a cluster of the given objects, whose control objects are control.
func liveClusterWith(t *testing.T, disco fakeDiscovery, control []client.Object, objects ...runtime.Object) (
	*Cluster, *dynamicfake.FakeDynamicClient,
) {
	t.Helper()
	listKinds := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}:                                    "ConfigMapList",
		{Group: "apps", Version: "v1", Resource: "deployments"}:                    "DeploymentList",
		{Group: "batch", Version: "v1", Resource: "cronjobs"}:                      "CronJobList",
		{Group: "example.com", Version: "v1", Resource: "widgets"}:                 "WidgetList",
		{Group: "configbutler.ai", Version: "v1alpha3", Resource: "gitbranches"}:   "GitBranchList",
		{Group: "configbutler.ai", Version: "v1alpha3", Resource: "kubeproviders"}: "KubeProviderList",
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, configv1alpha3.AddToScheme(scheme))
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(control...).Build()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...)
	return &Cluster{Name: "the test cluster", Discovery: disco, Dynamic: dyn, Reader: reader}, dyn
}

// localTarget is a GitTarget for apps/shop in team-a, through the KubeProvider and GitBranch in team-a.
func localTarget() string {
	return `apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: shop
  namespace: team-a
spec:
  gitBranchRef: {name: main}
  kubeProviderRef: {name: local}
  path: apps/shop
`
}

func onCluster(c *Cluster) func(*CheckOptions) { return func(o *CheckOptions) { o.Cluster = c } }

const configMapRule = "    - resources: [configmaps]\n"

func cm(name, value string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: team-a\ndata:\n  k: " +
		value + "\n"
}

// The estimate is the resync's plan over the live objects: a document whose object is gone is
// removed under "Always" and kept under the default, one whose object differs changes, and a live
// object the folder does not hold is added. The admission and served checks are performed.
func TestCheck_AClusterGivesTheEstimateOfTheFirstSync(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/changed.yaml": cm("changed", "old"),
		"apps/shop/same.yaml":    cm("same", "v"),
		"apps/shop/gone.yaml":    cm("gone", "v"),
	})
	cluster, _ := liveCluster(t, standardDiscovery(),
		object("v1", "ConfigMap", "team-a", "changed", nil, map[string]any{"k": "new"}),
		object("v1", "ConfigMap", "team-a", "same", nil, map[string]any{"k": "v"}),
		object("v1", "ConfigMap", "team-a", "added", nil, map[string]any{"k": "v"}),
		object("v1", "ConfigMap", "team-a", "kube-root-ca.crt", nil, map[string]any{"ca.crt": "x"}),
		object("v1", "ConfigMap", "team-b", "elsewhere", nil, map[string]any{"k": "v"}),
	)
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(cluster))

	assert.Equal(t, ExitPassed, r.ExitCode, "cluster errors %v", r.ClusterErrors)
	require.NotNil(t, r.Estimate)
	require.Len(t, r.Estimate.Estimates, 2, "under Always, and under the file's mode")
	always, onEvent := r.Estimate.Estimates[0], r.Estimate.Estimates[1]
	assert.Equal(t, EstimateComplete, always.Status)
	assert.Equal(t, []FileEstimate{{Path: "gone.yaml", Documents: []string{"ConfigMap team-a/gone"}}}, always.Removals)
	assert.Equal(t, []FileEstimate{{Path: "changed.yaml", Documents: []string{"ConfigMap team-a/changed"}}},
		always.Changes)
	assert.Equal(t, []string{"ConfigMap team-a/added"}, always.Additions,
		"team-b is not watched, and the cluster's own kube-root-ca.crt is no part of the folder")
	assert.Empty(t, onEvent.Removals, "the default removes nothing by inference")
	assert.Equal(t, 1, onEvent.Retained)
	assert.Equal(t, []string{"ConfigMap: 1"}, r.Estimate.BeyondFolder)

	statuses := map[string]CheckStatus{}
	for _, c := range r.Checks {
		statuses[c.Name] = c.Status
	}
	assert.Equal(t, CheckPassed, statuses["types served by the cluster"])
	assert.Equal(t, CheckPassed, statuses["the KubeProvider and GitBranch admit this GitTarget, and grant each source "+
		"namespace"])
	assert.Equal(t, CheckPassed, statuses["an estimate of the first sync"])
	removals := r.KeepingInSync.Circumstances[2]
	assert.Equal(t, CircumstanceConfirm, removals.Status, "only the team reviews the removals")
	assert.Contains(t, removals.Detail, "1 document removed in 1 file")
	for _, t2 := range r.Types {
		assert.Equal(t, ServedLive, t2.Served)
	}
}

// A kind the cluster does not serve fails the served check; a rule for it fails until its CRD is
// installed. A kind no offline source names, and the cluster serves, gets its name from discovery.
func TestCheck_TheClusterSaysWhichKindsItServes(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/widget.yaml": "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: w, namespace: team-a}\n",
		"apps/shop/gadget.yaml": "apiVersion: other.io/v1\nkind: Gadget\nmetadata: {name: g, namespace: team-a}\n",
	})
	widgets := &metav1.APIResourceList{GroupVersion: "example.com/v1", APIResources: []metav1.APIResource{
		{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: watchVerbs},
	}}
	cluster, _ := liveCluster(t, standardDiscovery(widgets))
	r := check(t, root, localTarget()+watchRuleYAML("    - apiGroups: [example.com]\n      resources: [widgets]\n"),
		onCluster(cluster))

	byKind := map[string]TypeAnswer{}
	for _, t2 := range r.Types {
		byKind[t2.Kind] = t2
	}
	assert.True(t, byKind["Widget"].Known)
	assert.Equal(t, "widgets", byKind["Widget"].Resource)
	assert.Equal(t, SourceDiscovery, byKind["Widget"].Source)
	assert.Equal(t, ServedNo, byKind["Gadget"].Served)
	assert.False(t, byKind["Gadget"].Known)
	assert.Equal(t, CoverageSelected, coverageOf(t, r, "Widget", "w").Answer)
	for _, c := range r.Checks {
		if c.Name == "types served by the cluster" {
			assert.Equal(t, CheckFailed, c.Status)
			assert.Contains(t, c.Detail, "Gadget")
		}
	}
}

// A list that fails makes the estimate incomplete, never an empty desired set that reads as
// removals: a check the person asked for did not run, so it fails with 2.
func TestCheck_AFailedListMakesTheEstimateIncomplete(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/gone.yaml": cm("gone", "v")})
	cluster, client := liveCluster(t, standardDiscovery())
	client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(cluster))

	assert.Equal(t, ExitInvalid, r.ExitCode)
	require.NotNil(t, r.Estimate)
	assert.Len(t, r.Estimate.Incomplete, 1)
	assert.Empty(t, r.Estimate.Estimates[0].Removals, "an unlisted collection is out of the sweep's scope")
	assert.Equal(t, EstimateIncomplete, r.Estimate.Estimates[0].Status)
	assert.Equal(t, CircumstanceUnknown, r.KeepingInSync.Circumstances[2].Status)
}

// The selector filters the live objects listed, the desired set, by their live labels; where those
// answer otherwise than the labels in Git, the check says so.
func TestCheck_LiveLabelsThatAnswerTheSelectorOtherwiseAreNamed(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/settings.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: team-a\n" +
			"  labels: {team: shop}\ndata:\n  k: v\n",
	})
	cluster, _ := liveCluster(t, standardDiscovery(),
		object("v1", "ConfigMap", "team-a", "settings", map[string]any{"team": "other"}, map[string]any{"k": "v"}))
	r := check(t, root, localTarget()+watchRuleYAML(
		"    - resources: [configmaps]\n      objectSelector:\n        matchLabels: {team: shop}\n",
	), onCluster(cluster))

	require.NotNil(t, r.Estimate)
	require.Len(t, r.Estimate.LiveLabels, 1)
	assert.Contains(t, r.Estimate.LiveLabels[0], "does not select its live labels")
	assert.Equal(t, []FileEstimate{{Path: "settings.yaml", Documents: []string{"ConfigMap team-a/settings"}}},
		r.Estimate.Estimates[0].Removals, "the live object is not selected, so under Always its document goes")
}

// checkNamed is the named check; the test fails when the report has no such check.
func checkNamed(t *testing.T, r *CheckReport, name string) CheckResult {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check %q in %+v", name, r.Checks)
	return CheckResult{}
}

// Admission is the operator's own: a KubeProvider that does not exist, one whose grants do not
// admit the GitTarget's namespace, and one that grants no source namespace a rule reads each fail
// it, name the reason, and fail the check with 1. The estimate then lists nothing of a collection
// the operator refuses.
func TestCheck_TheOperatorsAdmissionDecides(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": cm("cm", "v")})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}
	branch := &configv1alpha3.GitBranch{ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "team-a"}}
	otherNamespaceOnly := &configv1alpha3.KubeProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: "team-a"},
		Spec: configv1alpha3.KubeProviderSpec{InCluster: &configv1alpha3.KubeProviderInCluster{},
			AllowedGitTargets: []configv1alpha3.KubeProviderGitTargetGrant{{
				ConsumerNamespaces: configv1alpha3.ConsumerNamespaces{From: configv1alpha3.GrantFromNames,
					Names: []configv1alpha3.GrantNamespace{"team-b"}},
			}}},
	}
	cases := map[string]struct {
		control []client.Object
		rules   string
		want    string
	}{
		"no KubeProvider": {[]client.Object{ns, branch}, configMapRule, "KubeProviderNotFound"},
		"a grant for another namespace": {[]client.Object{ns, branch, otherNamespaceOnly}, configMapRule,
			"NamespaceNotAuthorized"},
		"a source namespace not granted": {
			[]client.Object{ns, branch, inClusterProvider()},
			"    - resources: [configmaps]\n      sourceNamespace: team-b\n", `grants no source namespace "team-b"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cluster, _ := liveClusterWith(t, standardDiscovery(), c.control,
				object("v1", "ConfigMap", "team-b", "elsewhere", nil, map[string]any{"k": "v"}))
			r := check(t, root, localTarget()+watchRuleYAML(c.rules), onCluster(cluster))
			adm := checkNamed(t, r, admissionCheckName)
			assert.Equal(t, CheckFailed, adm.Status)
			assert.Contains(t, adm.Detail, c.want)
			assert.Equal(t, ExitFailed, r.ExitCode)
			assert.Contains(t, strings.Join(r.Remaining, "\n"), "failed: "+admissionCheckName)
			require.NotNil(t, r.Estimate)
			assert.Empty(t, r.Estimate.Estimates[0].Additions, "a refused collection is not estimated")
		})
	}
}

// A discovery dump tells what its cluster served when it was taken, and holds no object: no estimate,
// and no admission check.
func TestCheck_ADiscoveryDumpAnswersTypesOnly(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": cm("cm", "v")})
	dump := &Cluster{Name: "the dump", Discovery: standardDiscovery(), Captured: true}
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(dump))

	assert.Nil(t, r.Estimate)
	assert.True(t, r.Cluster.Captured)
	assert.Equal(t, ServedCaptured, r.Types[0].Served)
	assert.Equal(t, ExitPassed, r.ExitCode)
}

// A discovery that fails for a group leaves its kinds unknown, and one that gives nothing is a check
// that did not run.
func TestCheck_DiscoveryThatFails(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/widget.yaml": "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: w, namespace: team-a}\n",
	})
	partial := standardDiscovery()
	partial.err = &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
		{Group: "example.com", Version: "v1"}: errors.New("unavailable"),
	}}
	cluster, _ := liveCluster(t, partial)
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(cluster))
	assert.Equal(t, ServedUnknown, r.Types[0].Served)

	broken := &Cluster{Name: "nowhere", Discovery: fakeDiscovery{err: errors.New("connection refused")}}
	r = check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(broken))
	assert.Equal(t, ExitInvalid, r.ExitCode)
	require.Len(t, r.ClusterErrors, 1)
	assert.Contains(t, r.ClusterErrors[0], "connection refused")
}

// With a cluster, new-target names a kind no offline source does, and says what the rules watch
// beyond the folder.
func TestNewTarget_AClusterNamesKindsAndWhatTheRulesAdd(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/widget.yaml": "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: w, namespace: team-a}\n",
		"apps/shop/cm.yaml":     cm("cm", "v"),
	})
	widgets := &metav1.APIResourceList{GroupVersion: "example.com/v1", APIResources: []metav1.APIResource{
		{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: watchVerbs},
	}}
	cluster, _ := liveCluster(t, standardDiscovery(widgets),
		object("v1", "ConfigMap", "team-a", "cm", nil, map[string]any{"k": "v"}),
		object("v1", "ConfigMap", "team-a", "kube-root-ca.crt", nil, map[string]any{"k": "v"}),
		object("v1", "ConfigMap", "team-a", "settings", nil, map[string]any{"k": "v"}),
		object("example.com/v1", "Widget", "team-a", "w", nil, nil),
	)
	report, err := NewTarget(context.Background(), NewTargetOptions{
		RepoRoot: root, Path: "apps/shop", Name: "shop", Namespace: "team-a", Branch: "main", Provider: "local",
		Cluster: cluster,
	})
	require.NoError(t, err)
	assert.Contains(t, report.Manifests, "- apiGroups: [\"example.com\"]\n      resources: [widgets]")
	assert.Equal(t, OutcomeComplete, report.Outcome, "missing: %v", report.Missing)
	assert.Contains(t, strings.Join(report.NextSteps, "\n"), "ConfigMap: 1")
}

// A WatchRule whose items select overlapping collections, every namespace and one of them, is
// refused by the operator: the estimate watches neither, and says why.
func TestCheck_ARuleOfOverlappingCollectionsIsNotEstimated(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": cm("cm", "v")})
	everywhere := &configv1alpha3.KubeProvider{ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: "team-a"},
		Spec: configv1alpha3.KubeProviderSpec{InCluster: &configv1alpha3.KubeProviderInCluster{},
			AllowedGitTargets: []configv1alpha3.KubeProviderGitTargetGrant{{
				ConsumerNamespaces: configv1alpha3.ConsumerNamespaces{From: configv1alpha3.GrantFromSame},
				SourceNamespaces:   []configv1alpha3.ScopeNamespace{"*"},
			}}}}
	cluster, _ := liveClusterWith(t, standardDiscovery(), []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}, everywhere,
		&configv1alpha3.GitBranch{ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "team-a"}},
	}, object("v1", "ConfigMap", "team-a", "added", nil, map[string]any{"k": "v"}))
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule+
		"    - resources: [configmaps]\n      sourceNamespace: \"*\"\n"), onCluster(cluster))
	require.NotNil(t, r.Estimate)
	require.Len(t, r.Estimate.NotWatched, 1, "%v", r.Estimate.NotWatched)
	assert.Contains(t, r.Estimate.NotWatched[0], "overlapping collections")
	assert.Empty(t, r.Estimate.Estimates[0].Additions)
	assert.Empty(t, r.Estimate.Estimates[0].Removals)
}

// The cluster serves a kind in one version: a manifest of another version of it is not served, as
// the operator's registry indexes the full version.
func TestCheck_AnotherVersionOfAServedKindIsNotServed(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deploy.yaml": "apiVersion: apps/v1beta1\nkind: Deployment\nmetadata: {name: web, namespace: team-a}\n",
	})
	cluster, _ := liveCluster(t, standardDiscovery())
	r := check(t, root, localTarget()+watchRuleYAML("    - apiGroups: [apps]\n      resources: [deployments]\n"),
		onCluster(cluster))
	require.Len(t, r.Types, 1)
	assert.Equal(t, ServedNo, r.Types[0].Served)
	assert.Contains(t, r.Types[0].ServedDetail, "as apps/v1, not apps/v1beta1")
	assert.Equal(t, ExitFailed, r.ExitCode)
}

// A generated ConfigMap whose live data differs from what its generator renders is a change, in the
// file the writer would write it back into; one the writer refuses to write back, a binaryData key
// it has no input file for, is a skip with the reason; one that matches is nothing.
func TestCheck_AGeneratedConfigMapThatDiffersIsAChange(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/kustomization.yaml": "generatorOptions:\n  disableNameSuffixHash: true\nconfigMapGenerator:\n" +
			"  - name: settings\n    namespace: team-a\n    literals: [k=old]\n  - name: same\n    namespace: team-a\n" +
			"    literals: [k=v]\n  - name: binary\n    namespace: team-a\n    literals: [k=v]\n",
	})
	binary := object("v1", "ConfigMap", "team-a", "binary", nil, map[string]any{"k": "v"})
	binary.Object["binaryData"] = map[string]any{"logo": "AAE="}
	cluster, _ := liveCluster(t, standardDiscovery(),
		object("v1", "ConfigMap", "team-a", "settings", nil, map[string]any{"k": "new"}),
		object("v1", "ConfigMap", "team-a", "same", nil, map[string]any{"k": "v"}), binary)
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(cluster))
	require.NotNil(t, r.Estimate)
	always := r.Estimate.Estimates[0]
	assert.Equal(t, []FileEstimate{{Path: "kustomization.yaml",
		Documents: []string{"ConfigMap team-a/settings (its generator's inputs)"}}}, always.Changes)
	require.Len(t, always.Skipped, 1, "the writer refuses a binaryData change: %+v", always.Skipped)
	assert.Contains(t, always.Skipped[0].Documents[0], "binaryData changed")
}

// The cluster may refuse a GitTarget whose folder is not in the checkout yet: the admission runs
// whatever the folder holds.
func TestCheck_AdmissionRunsWhenTheFolderIsAbsent(t *testing.T) {
	root := repoWith(t, map[string]string{"README.md": "x\n"})
	cluster, _ := liveClusterWith(t, standardDiscovery(), []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}})
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(cluster))
	assert.Equal(t, CheckFailed, checkNamed(t, r, admissionCheckName).Status)
	assert.Equal(t, ExitFailed, r.ExitCode)
}

// Two rules whose collections overlap: the operator keeps the older rule's, by creation time and then
// name. The file has no creation times, so the estimate keeps the lower name, whatever the file's
// order, and says the cluster's creation order decides.
func TestCheck_OverlappingRulesKeepTheOlderByName(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": cm("cm", "v")})
	cluster, _ := liveCluster(t, standardDiscovery())
	rule := func(name, selector string) string {
		return "---\napiVersion: configbutler.ai/v1alpha3\nkind: WatchRule\nmetadata:\n  name: " + name +
			"\n  namespace: team-a\nspec:\n  gitTargetRef: {name: shop}\n  rules:\n    - resources: [configmaps]\n" +
			"      objectSelector:\n        matchLabels: {tier: " + selector + "}\n"
	}
	r := check(t, root, localTarget()+rule("zeta", "a")+rule("alpha", "b"), onCluster(cluster))
	require.NotNil(t, r.Estimate)
	require.Len(t, r.Estimate.NotWatched, 1, "%v", r.Estimate.NotWatched)
	refused := r.Estimate.NotWatched[0]
	assert.True(t, strings.HasPrefix(refused, "WatchRule team-a/zeta:"), refused)
	assert.Contains(t, refused, "the one created first wins")
}

// remoteCluster is a cluster whose KubeProvider mirrors another one, through a kubeconfig Secret.
func remoteCluster(t *testing.T, disco fakeDiscovery, objects ...runtime.Object) (
	*Cluster, *dynamicfake.FakeDynamicClient,
) {
	t.Helper()
	remote := inClusterProvider()
	remote.Spec = configv1alpha3.KubeProviderSpec{SecretRef: &fluxmeta.SecretKeyReference{Name: "kubeconfig"}}
	return liveClusterWith(t, disco, []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}, remote,
		&configv1alpha3.GitBranch{ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "team-a"}},
	}, objects...)
}

// A KubeProvider of another cluster: the connected one answers the admission, and nothing about the
// types or objects the rules watch. No object is listed, and no estimate is given.
func TestCheck_AKubeProviderOfAnotherClusterGivesNoEstimate(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": cm("settings", "v")})
	cluster, dyn := remoteCluster(t, standardDiscovery(),
		object("v1", "ConfigMap", "team-a", "of-the-management-cluster", nil, map[string]any{"k": "v"}))
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(cluster))

	assert.Nil(t, r.Estimate)
	assert.Contains(t, r.EstimateWithheld, "spec.secretRef")
	assert.Empty(t, dyn.Actions(), "the connected cluster's objects are not the ones the rules watch")
	assert.Equal(t, CheckPassed, checkNamed(t, r, admissionCheckName).Status)
	assert.Equal(t, CheckNotPerformed, checkNamed(t, r, "types served by the cluster").Status)
	assert.Equal(t, CheckNotPerformed, checkNamed(t, r, "an estimate of the first sync").Status)
	assert.Empty(t, r.Types[0].Served)
	assert.Contains(t, r.Cluster.Note, "KubeProvider and the GitBranch only")
	assert.Contains(t, strings.Join(r.Remaining, "\n"), "no estimate of the first sync: ")
	assert.Contains(t, r.KeepingInSync.Circumstances[2].Detail, "no estimate: ")
	assert.Equal(t, ExitPassed, r.ExitCode)
}

// new-target takes no resource name from a cluster the KubeProvider does not mirror.
func TestNewTarget_AKubeProviderOfAnotherClusterNamesNoKind(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/widget.yaml": "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: w, namespace: team-a}\n",
	})
	widgets := &metav1.APIResourceList{GroupVersion: "example.com/v1", APIResources: []metav1.APIResource{
		{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: watchVerbs},
	}}
	cluster, _ := remoteCluster(t, standardDiscovery(widgets))
	report, err := NewTarget(context.Background(), NewTargetOptions{
		RepoRoot: root, Path: "apps/shop", Name: "shop", Namespace: "team-a", Branch: "main", Provider: "local",
		Cluster: cluster,
	})
	require.NoError(t, err)
	assert.NotContains(t, report.Manifests, "resources: [widgets]")
	assert.Equal(t, OutcomeIncomplete, report.Outcome)
}

// In a folder declared namespace-free, a document with no namespace is the object of the one source
// namespace: gone from the cluster it is removed under "Always", and one that is as it lives is no
// change, though the live object has a namespace and the file none.
func TestCheck_ANamespaceFreeFolderIsEstimatedInItsSourceNamespace(t *testing.T) {
	bare := func(name, value string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  k: " + value + "\n"
	}
	root := repoWith(t, map[string]string{
		"apps/shop/gone.yaml": bare("gone", "v"), "apps/shop/same.yaml": bare("same", "v"),
		"apps/shop/changed.yaml": bare("changed", "old"),
	})
	cluster, _ := liveCluster(t, standardDiscovery(),
		object("v1", "ConfigMap", "team-a", "same", nil, map[string]any{"k": "v"}),
		object("v1", "ConfigMap", "team-a", "changed", nil, map[string]any{"k": "new"}))
	r := check(t, root, localTarget()+"  serializeNamespace: false\n"+watchRuleYAML(configMapRule), onCluster(cluster))

	require.NotNil(t, r.Estimate)
	always := r.Estimate.Estimates[0]
	assert.Equal(t, []FileEstimate{{Path: "gone.yaml", Documents: []string{"ConfigMap team-a/gone"}}}, always.Removals)
	assert.Equal(t, []FileEstimate{{Path: "changed.yaml", Documents: []string{"ConfigMap team-a/changed"}}},
		always.Changes)
	assert.Empty(t, always.Additions)
	assert.Equal(t, 1, r.Estimate.Estimates[1].Retained)
}

// A document whose kustomization sets its namespace is as it lives without one in its file.
func TestCheck_ANamespaceAKustomizationSetsIsNoChange(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/kustomization.yaml": "namespace: team-a\nresources: [cm.yaml]\n",
		"apps/shop/cm.yaml":            "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: same\ndata:\n  k: v\n",
	})
	cluster, _ := liveCluster(t, standardDiscovery(),
		object("v1", "ConfigMap", "team-a", "same", nil, map[string]any{"k": "v"}))
	r := check(t, root, localTarget()+watchRuleYAML(configMapRule), onCluster(cluster))
	require.NotNil(t, r.Estimate)
	assert.Empty(t, r.Estimate.Estimates[0].Changes)
	assert.Empty(t, r.Estimate.Estimates[0].Removals)
}

// A discovery that fails for a group a rule watches hides its collections: the estimate is incomplete
// and the check fails with 2, so the removals it does not name are never read as none. A failed group
// no rule watches leaves the estimate whole.
func TestCheck_AFailedDiscoveryMakesTheEstimateIncomplete(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deploy.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web, namespace: team-a}\n",
	})
	failing := func(group string, drop bool) fakeDiscovery {
		d := standardDiscovery()
		if drop {
			d.resources = slices.DeleteFunc(d.resources, func(l *metav1.APIResourceList) bool {
				return l.GroupVersion == group+"/v1"
			})
		}
		d.err = &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
			{Group: group, Version: "v1"}: errors.New("unavailable"),
		}}
		return d
	}
	named := "    - apiGroups: [apps]\n      resources: [deployments]\n"
	ungrouped := "    - resources: [deployments]\n"
	everything := "    - apiGroups: [\"*\"]\n      resources: [\"*\"]\n"
	cases := map[string]struct {
		disco      fakeDiscovery
		rules      string
		incomplete bool
	}{
		"the group the rule names":    {failing("apps", true), named, true},
		"a rule without apiGroups":    {failing("apps", true), ungrouped, true},
		"every type of every group":   {failing("apps", true), everything, true},
		"a group no rule names":       {failing("metrics.k8s.io", false), named, false},
		"a name another group serves": {failing("metrics.k8s.io", false), ungrouped, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cluster, _ := liveCluster(t, c.disco)
			r := check(t, root, localTarget()+watchRuleYAML(c.rules), onCluster(cluster))
			require.NotNil(t, r.Estimate)
			if !c.incomplete {
				assert.Equal(t, EstimateComplete, r.Estimate.Estimates[0].Status, "%v", r.Estimate.Incomplete)
				assert.Len(t, r.Estimate.Estimates[0].Removals, 1)
				assert.Equal(t, ExitPassed, r.ExitCode)
				return
			}
			require.Len(t, r.Estimate.Incomplete, 1)
			assert.Contains(t, r.Estimate.Incomplete[0], "apps/v1: discovery failed")
			assert.Equal(t, EstimateIncomplete, r.Estimate.Estimates[0].Status)
			assert.Equal(t, CheckFailed, checkNamed(t, r, "an estimate of the first sync").Status)
			assert.Equal(t, CircumstanceUnknown, r.KeepingInSync.Circumstances[2].Status, "Always is not recommended")
			assert.Equal(t, ExitInvalid, r.ExitCode)
		})
	}
}

// A type the cluster does not serve is not watched, and the estimate says it leaves it out: no
// removal of it is no evidence for "Always".
func TestCheck_ATypeTheClusterDoesNotServeIsNamedAsNotWatched(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": cm("cm", "v")})
	cluster, _ := liveCluster(t, standardDiscovery())
	r := check(t, root, localTarget()+watchRuleYAML("    - apiGroups: [example.com]\n      resources: [widgets]\n"),
		onCluster(cluster))
	require.NotNil(t, r.Estimate)
	require.Len(t, r.Estimate.NotWatched, 1)
	assert.Contains(t, r.Estimate.NotWatched[0], "widgets: the cluster does not serve it")
	assert.Equal(t, CircumstanceUnknown, r.KeepingInSync.Circumstances[2].Status)
}

// The writer writes nothing into a namespace-free folder two source namespaces reach: the
// configuration is refused, and no first sync is estimated.
func TestCheck_ARefusedNamespaceFreeFolderGivesNoEstimate(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": cm("cm", "v")})
	cluster, _ := liveCluster(t, standardDiscovery())
	r := check(t, root, localTarget()+"  serializeNamespace: false\n"+watchRuleYAML(
		configMapRule+"    - resources: [configmaps]\n      sourceNamespace: team-b\n"), onCluster(cluster))
	assert.Nil(t, r.Estimate)
	assert.Contains(t, r.EstimateWithheld, "admits exactly one source namespace")
	assert.Equal(t, ExitInvalid, r.ExitCode)
}
