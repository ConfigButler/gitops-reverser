// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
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
// "local" and GitBranch "main" in team-a, whose default grants admit team-a.
func liveCluster(
	t *testing.T,
	disco fakeDiscovery,
	objects ...runtime.Object,
) (*Cluster, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	objects = append(objects,
		object("v1", "Namespace", "", "team-a", nil, nil),
		object("configbutler.ai/v1alpha3", "KubeProvider", "team-a", "local", nil, nil),
	)
	listKinds := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}:                                    "ConfigMapList",
		{Version: "v1", Resource: "namespaces"}:                                    "NamespaceList",
		{Group: "apps", Version: "v1", Resource: "deployments"}:                    "DeploymentList",
		{Group: "configbutler.ai", Version: "v1alpha3", Resource: "kubeproviders"}: "KubeProviderList",
		{Group: "configbutler.ai", Version: "v1alpha3", Resource: "gitbranches"}:   "GitBranchList",
		{Group: "example.com", Version: "v1", Resource: "widgets"}:                 "WidgetList",
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...)
	// The fake guesses a kind's plural, and guesses "gitbranchs".
	branches := schema.GroupVersionResource{Group: "configbutler.ai", Version: "v1alpha3", Resource: "gitbranches"}
	require.NoError(t, client.Tracker().Create(branches,
		object("configbutler.ai/v1alpha3", "GitBranch", "team-a", "main", nil, nil), "team-a"))
	return &Cluster{Name: "the test cluster", Discovery: disco, Dynamic: client}, client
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
	assert.Equal(t, []string{"ConfigMap team-a/added"}, always.Additions, "team-b is not watched")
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

// A GitTarget the KubeProvider does not admit fails the admission check, by the grants as the
// cluster holds them.
func TestCheck_AKubeProviderThatDoesNotAdmitTheGitTargetIsNamed(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": cm("cm", "v")})
	cluster, _ := liveCluster(t, standardDiscovery())
	r := check(t, root, gitTarget("")+watchRuleYAML(configMapRule), onCluster(cluster))
	for _, c := range r.Checks {
		if strings.HasPrefix(c.Name, "the KubeProvider and GitBranch") {
			assert.Equal(t, CheckUnknown, c.Status, "gitops-reverser/local is not in the cluster: %s", c.Detail)
			assert.Contains(t, c.Detail, "not in the cluster")
		}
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
