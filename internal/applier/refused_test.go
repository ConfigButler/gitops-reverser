// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// refusedNames is the refused objects without their reasons, each as kind/namespace/name.
func refusedNames(refused []git.RefusedObject) []string {
	var names []string
	for _, r := range refused {
		names = append(names, r.Kind+"/"+r.Namespace+"/"+r.Name)
	}
	return names
}

func TestRefusedByFlux(t *testing.T) {
	for name, tc := range map[string]struct {
		message string
		want    []string
	}{
		"a dry run the API server found invalid": {
			message: `Deployment/shop/web dry-run failed (Invalid): Deployment.apps "web" is invalid: spec.template.spec.containers[0].image: Required value`,
			want:    []string{"Deployment/shop/web"},
		},
		"a dry run an admission webhook denied": {
			message: `HorizontalPodAutoscaler/shop/web dry-run failed (Forbidden): admission webhook "x" denied the request`,
			want:    []string{"HorizontalPodAutoscaler/shop/web"},
		},
		"a cluster-scoped object":      {message: `ClusterRole/reader dry-run failed (Invalid): bad`, want: []string{"ClusterRole//reader"}},
		"a write":                      {message: `ConfigMap/shop/a apply failed: bad`, want: []string{"ConfigMap/shop/a"}},
		"two objects":                  {message: "ConfigMap/shop/a dry-run failed (Invalid): x\nConfigMap/shop/b dry-run failed (Invalid): y", want: []string{"ConfigMap/shop/a", "ConfigMap/shop/b"}},
		"an API server that timed out": {message: `ConfigMap/shop/a dry-run failed (Timeout): request timed out`},
		"an API server too busy":       {message: `ConfigMap/shop/a dry-run failed (TooManyRequests): later`},
		"a webhook that could not be called": {
			message: `ConfigMap/shop/a dry-run failed (InternalError): Internal error occurred: failed calling webhook "x": EOF`},
		"a webhook whose own words are of a timeout": {
			message: `ConfigMap/shop/a dry-run failed (Forbidden): admission webhook "x" denied the request: timed out: is no value`,
			want:    []string{"ConfigMap/shop/a"},
		},
		"an API server that cannot be reached": {
			message: `ConfigMap/shop/a dry-run failed: dial tcp 10.0.0.1:443: connect: connection refused`},
		"an API server that hangs up":    {message: `ConfigMap/shop/a dry-run failed: unexpected EOF`},
		"a request that ran out of time": {message: `ConfigMap/shop/a dry-run failed: context deadline exceeded`},
		"an etcd that ran out of time":   {message: `ConfigMap/shop/a dry-run failed: etcdserver: request timed out`},
		"a write that ran out of time":   {message: `ConfigMap/shop/a apply failed: Timeout: request did not complete within requested timeout`},
		"a write refused, with no reason": {
			message: `Service/shop/a apply failed: Service "a" is invalid: spec.clusterIP: field is immutable`,
			want:    []string{"Service/shop/a"},
		},
		"a health check: the object was written": {
			message: "health check failed after 30s: timeout waiting for: [Deployment/shop/web status: 'InProgress']"},
		"a build that failed": {message: "kustomize build failed: accumulating resources"},
	} {
		t.Run(name, func(t *testing.T) {
			refused := refusedByFlux(tc.message)
			assert.Equal(t, tc.want, refusedNames(refused))
			for _, object := range refused {
				assert.True(t, object.GroupUnknown, "Flux names no group")
			}
		})
	}
}

func TestRefusedByRunOfFolderApply(t *testing.T) {
	reason := "apps/v1/Deployment/shop/web dry run failed: Deployment.apps \"web\" is invalid: spec.replicas: must be 0 or more\n" +
		"v1/Namespace//shop dry run failed: denied"
	run := protocol.Run{
		Operation: protocol.Operation{Phase: protocol.PhaseFailed, Cause: protocol.CauseWriteRefused, Reason: reason},
	}

	progress := runProgress(run)
	assert.Equal(t, git.ApplyFailed, progress.Outcome)
	assert.Equal(t, []string{"Deployment/shop/web", "Namespace//shop"}, refusedNames(progress.Refused))
	assert.Equal(t, `Deployment.apps "web" is invalid: spec.replicas: must be 0 or more`, progress.Refused[0].Reason)
	assert.Equal(t, "apps", progress.Refused[0].Group)
	assert.Empty(t, progress.Refused[1].Group, "the core group")

	run.Cause = protocol.CauseNoAnswer
	assert.Empty(t, runProgress(run).Refused, "an API server that did not answer refused nothing")
}

func TestRefusedByArgoCD(t *testing.T) {
	app := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"operationState": map[string]any{
		"phase": argoPhaseFailed, "message": "one or more objects failed to apply",
		"operation": map[string]any{"info": []any{map[string]any{"name": argoInfoRequest, "value": "t1"}}},
		"syncResult": map[string]any{"revision": testCommit, "resources": []any{
			map[string]any{"kind": "ConfigMap", "namespace": "shop", "name": "fine", "status": "Synced"},
			map[string]any{"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "web",
				"status": "SyncFailed", "message": "is invalid"},
			map[string]any{
				"kind":      "Job",
				"namespace": "shop",
				"name":      "hook",
				"status":    "SyncFailed",
				"hookType":  "PreSync",
			},
			map[string]any{"kind": "Namespace", "name": "shop", "status": "SyncFailed", "message": "denied"},
			map[string]any{"kind": "ConfigMap", "namespace": "shop", "name": "unanswered", "status": "SyncFailed",
				"message": "Get \"https://10.0.0.1/api\": dial tcp 10.0.0.1:443: connect: connection refused"},
		}},
	}}}}
	progress, found := syncProgress(app, "t1")
	require.True(t, found)
	assert.Equal(t, git.ApplyFailed, progress.Outcome)
	assert.Equal(t, []git.RefusedObject{
		{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web", Reason: "is invalid"},
		{Kind: "Namespace", Name: "shop", Reason: "denied"},
	}, progress.Refused)
}

func TestRefused_KeepsALongReasonShort(t *testing.T) {
	refused := refusedByFlux("ConfigMap/shop/a dry-run failed (Invalid): " + strings.Repeat("é", maxRefusedReasonBytes))
	require.Len(t, refused, 1)
	assert.LessOrEqual(t, len(refused[0].Reason), maxRefusedReasonBytes+len(" ..."))
}
