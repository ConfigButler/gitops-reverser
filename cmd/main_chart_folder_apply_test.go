// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// folderApplyChartInputs are read in-process so `go test` treats them as cache inputs; helm reads
// the chart in a subprocess the test log cannot see.
var folderApplyChartInputs = []string{
	"../charts/gitops-reverser/values.yaml",
	"../charts/gitops-reverser/values.schema.json",
	"../charts/gitops-reverser/templates/_helpers.tpl",
	"../charts/gitops-reverser/templates/folder-apply.yaml",
	"../charts/gitops-reverser/templates/deployment.yaml",
}

// renderedObject is the part of a rendered document these tests read.
type renderedObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Selector map[string]any `json:"selector"`
		Ports    []struct {
			Name string `json:"name"`
		} `json:"ports"`
		Endpoints []struct {
			Port string `json:"port"`
		} `json:"endpoints"`
		Template struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Containers []struct {
					Name string   `json:"name"`
					Args []string `json:"args"`
				} `json:"containers"`
				Volumes []struct {
					Name string `json:"name"`
				} `json:"volumes"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Rules []struct {
		APIGroups []string `json:"apiGroups"`
		Resources []string `json:"resources"`
		Verbs     []string `json:"verbs"`
	} `json:"rules"`
}

func renderChart(t *testing.T, setValues ...string) []renderedObject {
	t.Helper()
	for _, path := range folderApplyChartInputs {
		_, err := os.ReadFile(path)
		require.NoErrorf(t, err, "%s missing", path)
	}
	args := []string{"template", "gitops-reverser", "../charts/gitops-reverser", "--namespace", "gitops-reverser"}
	for _, sv := range setValues {
		args = append(args, "--set", sv)
	}
	out, err := exec.Command("helm", args...).CombinedOutput()
	require.NoErrorf(t, err, "helm template failed: %s", out)
	var objects []renderedObject
	for _, doc := range strings.Split(string(out), "\n---") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var obj renderedObject
		require.NoError(t, yaml.Unmarshal([]byte(doc), &obj))
		if obj.Kind != "" {
			objects = append(objects, obj)
		}
	}
	return objects
}

// selects reports whether a selector matches every label it names in labels.
func selects(selector, labels map[string]any) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func named(objects []renderedObject, kind, name string) (renderedObject, bool) {
	for _, obj := range objects {
		if obj.Kind == kind && obj.Metadata.Name == name {
			return obj, true
		}
	}
	return renderedObject{}, false
}

// Off by default: an install renders nothing of the applier, and the operator mounts no token for it.
func TestChartFolderApply_RendersNothingUnlessTurnedOn(t *testing.T) {
	objects := renderChart(t)
	for _, obj := range objects {
		require.NotContains(t, obj.Metadata.Name, "applier-", "%s %s renders with the applier off", obj.Kind,
			obj.Metadata.Name)
	}
	operator, ok := named(objects, "Deployment", "gitops-reverser")
	require.True(t, ok)
	for _, v := range operator.Spec.Template.Spec.Volumes {
		require.NotEqual(t, "folder-apply-token", v.Name)
	}
	for _, arg := range operator.Spec.Template.Spec.Containers[0].Args {
		require.NotContains(t, arg, "--folder-apply-url")
	}
}

// Turned on, the applier runs with its own selector, so no Service of the operator's reaches its pods;
// the operator mounts the token and the CA, and the applier serves its certificate; and what it may
// write is a ClusterRole only when asked for, with the rules values give, never escalate, bind or
// impersonate by default.
func TestChartFolderApply_RendersTheApplierBesideTheOperator(t *testing.T) {
	objects := renderChart(t, "folderApply.enabled=true")
	applier, ok := named(objects, "Deployment", "gitops-reverser-folder-apply")
	require.True(t, ok)
	operator, ok := named(objects, "Deployment", "gitops-reverser")
	require.True(t, ok)
	require.NotEqual(t, operator.Spec.Selector, applier.Spec.Selector)
	appLabels := applier.Spec.Selector["matchLabels"].(map[string]any)       //nolint:forcetypeassert // the chart's shape
	operatorLabels := operator.Spec.Selector["matchLabels"].(map[string]any) //nolint:forcetypeassert // the chart's shape
	require.False(t, selects(operatorLabels, appLabels), "the operator's Deployment must not select the applier's pods")
	service, ok := named(objects, "Service", "gitops-reverser")
	require.True(t, ok)
	require.False(t, selects(service.Spec.Selector, appLabels), "the operator's Service must not select them")

	var volumes []string
	for _, v := range operator.Spec.Template.Spec.Volumes {
		volumes = append(volumes, v.Name)
	}
	require.Contains(t, volumes, "folder-apply-token")
	require.Contains(t, volumes, "folder-apply-ca")
	require.Contains(t, operator.Spec.Template.Spec.Containers[0].Args,
		"--folder-apply-url=https://gitops-reverser-folder-apply.gitops-reverser.svc:9443")

	require.Len(t, applier.Spec.Template.Spec.Containers, 1)
	require.Contains(t, applier.Spec.Template.Spec.Containers[0].Args,
		"--cert-dir=/var/run/secrets/gitops-reverser/folder-apply-cert")
	_, ok = named(objects, "Certificate", "gitops-reverser-folder-apply-cert")
	require.True(t, ok)
	_, ok = named(objects, "ClusterRole", "gitops-reverser-folder-apply-caller")
	require.True(t, ok)
	_, ok = named(objects, "ClusterRole", "gitops-reverser-folder-apply-writer")
	require.False(t, ok, "what the applier may write is the install's to turn on")

	objects = renderChart(t, "folderApply.enabled=true", "folderApply.clusterRole.create=true")
	apply, ok := named(objects, "ClusterRole", "gitops-reverser-folder-apply-writer")
	require.True(t, ok)
	for _, rule := range apply.Rules {
		for _, verb := range []string{"escalate", "bind", "impersonate", "*"} {
			require.False(t, slices.Contains(rule.Verbs, verb), "the default rules grant %q", verb)
		}
	}
}

// The key that decrypts a folder is the install's to hand out: by itself the chart lets the applier read no
// Secret, and turning the applier on gives the operator nothing but the two verbs to ask with.
func TestChartFolderApply_HandsOutNoDecryptionKey(t *testing.T) {
	objects := renderChart(t, "folderApply.enabled=true")
	own, ok := named(objects, "ClusterRole", "gitops-reverser-folder-apply")
	require.True(t, ok)
	for _, rule := range own.Rules {
		require.NotContains(t, rule.Resources, "secrets")
		require.NotContains(t, rule.Resources, "*")
	}
	caller, ok := named(objects, "ClusterRole", "gitops-reverser-folder-apply-caller")
	require.True(t, ok)
	require.Len(t, caller.Rules, 1)
	require.Equal(t, []string{"folderappliers"}, caller.Rules[0].Resources)
	require.Equal(t, []string{"describe", "apply"}, caller.Rules[0].Verbs)
	for _, before := range renderChart(t) {
		if before.Kind == "ClusterRole" {
			after, ok := named(objects, "ClusterRole", before.Metadata.Name)
			require.True(t, ok)
			require.Equal(t, before.Rules, after.Rules, "%s is as without the applier", before.Metadata.Name)
		}
	}
}

// What values say of the applies reaches the process as flags it knows, and its memory limit with them.
func TestChartFolderApply_ValuesReachTheProcess(t *testing.T) {
	applier, ok := named(renderChart(
		t,
		"folderApply.enabled=true",
		"folderApply.concurrent=2",
		"folderApply.concurrentSSA=8",
		"folderApply.overrideManagers={team-ui,console}",
		"folderApply.metrics.port=9090",
	),
		"Deployment", "gitops-reverser-folder-apply")
	require.True(t, ok)
	args := applier.Spec.Template.Spec.Containers[0].Args
	for _, arg := range []string{"--concurrent=2", "--concurrent-ssa=8", "--override-manager=team-ui",
		"--override-manager=console", "--metrics-bind-address=:9090"} {
		require.Contains(t, args, arg)
	}
	applier, ok = named(renderChart(t, "folderApply.enabled=true", "folderApply.metrics.enabled=false"),
		"Deployment", "gitops-reverser-folder-apply")
	require.True(t, ok)
	require.NotContains(t, strings.Join(applier.Spec.Template.Spec.Containers[0].Args, " "), "--metrics-bind-address")
}

// Each ServiceMonitor scrapes its own Service: the operator's selects the applier's Service by its labels too,
// and finds none of its ports there.
func TestChartFolderApply_TheOperatorsMonitorDoesNotScrapeTheApplier(t *testing.T) {
	objects := renderChart(t, "folderApply.enabled=true", "monitoring.serviceMonitor.enabled=true")
	service, ok := named(objects, "Service", "gitops-reverser-folder-apply")
	require.True(t, ok)
	ports := map[string]bool{}
	for _, p := range service.Spec.Ports {
		ports[p.Name] = true
	}
	operator, ok := named(objects, "ServiceMonitor", "gitops-reverser-metrics")
	require.True(t, ok)
	require.False(t, ports[operator.Spec.Endpoints[0].Port])
	applier, ok := named(objects, "ServiceMonitor", "gitops-reverser-folder-apply-metrics")
	require.True(t, ok)
	require.True(t, ports[applier.Spec.Endpoints[0].Port])
}

// A long name keeps the applier apart from the operator: its suffix survives the 63 characters a Service
// name and a label value may have, so no object of one is rendered over the other's.
func TestChartFolderApply_LongNamesKeepItApartFromTheOperator(t *testing.T) {
	for _, length := range []int{49, 50, 51, 62, 63} {
		long := strings.Repeat("a", length)
		objects := renderChart(t, "folderApply.enabled=true", "folderApply.clusterRole.create=true",
			"fullnameOverride="+long, "nameOverride="+long)

		seen := map[string]bool{}
		for _, obj := range objects {
			key := obj.Kind + "/" + obj.Metadata.Name
			require.False(t, seen[key], "%d characters: %s renders twice", length, key)
			seen[key] = true
			for label, value := range obj.Spec.Template.Metadata.Labels {
				require.LessOrEqual(t, len(value), 63, "%d characters: label %s of %s", length, label, key)
			}
			if obj.Kind == "Service" {
				require.LessOrEqual(t, len(obj.Metadata.Name), 63, "%d characters: %s", length, key)
			}
		}
		require.True(t, seen["Deployment/"+long], "the operator keeps its name")
		applier := strings.Repeat("a", min(length, 50)) + "-folder-apply"
		for _, kind := range []string{"Deployment", "Service", "ServiceAccount"} {
			require.True(t, seen[kind+"/"+applier], "%d characters: no %s %s", length, kind, applier)
		}
	}
}

// The operator is told the Service the chart renders, whatever the release, its port and its TLS: the URL is
// where it sends its token.
func TestChartFolderApply_TheOperatorIsToldTheServiceTheChartRenders(t *testing.T) {
	long := strings.Repeat("a", 63)
	objects := renderChart(t, "folderApply.enabled=true", "folderApply.port=10443", "folderApply.tls.enabled=false",
		"fullnameOverride="+long)
	operator, ok := named(objects, "Deployment", long)
	require.True(t, ok)
	service := strings.Repeat("a", 50) + "-folder-apply"
	_, ok = named(objects, "Service", service)
	require.True(t, ok)
	require.Contains(t, operator.Spec.Template.Spec.Containers[0].Args,
		"--folder-apply-url=http://"+service+".gitops-reverser.svc:10443")
}

// The FolderApplyClaim sample names the FolderApplier of the sample beside it, and that one applies the
// folder the quickstart GitTarget writes.
func TestFolderApplyClaimExamples_FitTogether(t *testing.T) {
	var applier v1alpha3.FolderApplier
	readYAML(t, "../config/samples/folderapplier.yaml", &applier)
	var claim v1alpha3.FolderApplyClaim
	readYAML(t, "../config/samples/folderapplyclaim.yaml", &claim)
	require.Equal(t, types.NamespacedName{Namespace: applier.Namespace, Name: applier.Name}, claim.Applier())

	var target v1alpha3.GitTarget
	readYAML(t, "../config/samples/quickstart-gittarget.yaml", &target)
	var branch v1alpha3.GitBranch
	readYAML(t, "../config/samples/quickstart-gitbranch.yaml", &branch)
	var provider v1alpha3.GitProvider
	readYAML(t, "../config/samples/quickstart-gitprovider.yaml", &provider)
	require.Equal(t, provider.Spec.URL, applier.Spec.Repository)
	require.Equal(t, branch.Spec.Branch, applier.Spec.Branch)
	require.Equal(t, target.Spec.Path, applier.Spec.Path)
	require.Equal(t, target.Spec.Encryption.SecretRef.Name, applier.Spec.Decryption.SecretRef.Name,
		"what the one encrypts the other opens")
}

func readYAML(t *testing.T, path string, into any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, into), path)
}
