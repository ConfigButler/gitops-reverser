// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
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
		Template struct {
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
