// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// The table keeps what a plain API server serves and a WatchRule can name: no add-on group, no
// subresource, no type without list and watch. A kind served in two versions is one row.
func TestRun_RecordsTheTypesAPlainAPIServerServes(t *testing.T) {
	dump := `{"resources": [
	  {"groupVersion": "v1", "resources": [
	    {"name": "configmaps", "kind": "ConfigMap", "namespaced": true, "verbs": ["get", "list", "watch"]},
	    {"name": "pods/log", "kind": "Pod", "namespaced": true, "verbs": ["get"]},
	    {"name": "bindings", "kind": "Binding", "namespaced": true, "verbs": ["create"]}]},
	  {"groupVersion": "autoscaling/v1", "resources": [
	    {"name": "horizontalpodautoscalers", "kind": "HorizontalPodAutoscaler", "namespaced": true,
	     "verbs": ["list", "watch"]}]},
	  {"groupVersion": "autoscaling/v2", "resources": [
	    {"name": "horizontalpodautoscalers", "kind": "HorizontalPodAutoscaler", "namespaced": true,
	     "verbs": ["list", "watch"]}]},
	  {"groupVersion": "helm.cattle.io/v1", "resources": [
	    {"name": "helmcharts", "kind": "HelmChart", "namespaced": true, "verbs": ["list", "watch"]}]},
	  {"groupVersion": "metrics.k8s.io/v1beta1", "resources": [
	    {"name": "pods", "kind": "PodMetrics", "namespaced": true, "verbs": ["list", "watch"]}]}
	]}`
	var out bytes.Buffer
	if err := run(strings.NewReader(dump), &out); err != nil {
		t.Fatal(err)
	}
	var table []entry
	if err := json.Unmarshal(out.Bytes(), &table); err != nil {
		t.Fatal(err)
	}
	if len(table) != 2 || table[0].Kind != "ConfigMap" || table[1].Kind != "HorizontalPodAutoscaler" {
		t.Fatalf("table = %+v, want ConfigMap and HorizontalPodAutoscaler only", table)
	}
	if got := strings.Join(table[1].Versions, ","); got != "v1,v2" {
		t.Errorf("versions = %q, want v1,v2", got)
	}

	if err := run(strings.NewReader(`{"failedGroupVersions": {"x/v1": "boom"}}`), &out); err == nil {
		t.Error("a partial discovery should not be recorded")
	}
}
