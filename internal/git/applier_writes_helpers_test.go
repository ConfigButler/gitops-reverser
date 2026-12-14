// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

const (
	// fluxUser is who kustomize-controller writes as, installed in flux-system.
	fluxUser = "system:serviceaccount:flux-system:kustomize-controller"
	// argoUser is who Argo CD's application controller writes as, installed in argocd.
	argoUser = "system:serviceaccount:argocd:argocd-application-controller"
	// alice is a person who edits through the API.
	alice = "alice@example.com"
)

// writtenBy is event, its audit fact joined on the object's uid and the version the write made,
// naming author: the evidence that makes a write the applier's when author is who it writes as.
func writtenBy(event Event, author string) Event {
	return joinedBy(event, author, MatchUIDVersion)
}

// joinedBy is event, its audit fact found by match, naming author.
func joinedBy(event Event, author string, match RequestMatch) Event {
	event.Attribution = AttributionResolved
	event.UserInfo = UserInfo{Username: author}
	event.Requests = []ObservedRequest{{Match: match, Retained: true, Username: author}}
	return event
}

// deploymentWrite is a live UPDATE of Deployment shop/api to replicas, by author, in GitTarget
// team-a/target.
func deploymentWrite(target, replicas, author string) Event {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "api", "namespace": "shop"},
		"spec":     map[string]any{"replicas": replicas},
	}}
	return writtenBy(Event{
		Object:             obj,
		Identifier:         itypes.NewResourceIdentifier("apps", "v1", "deployments", "shop", "api"),
		Operation:          string(itypes.OperationUpdate),
		GitTargetName:      target,
		GitTargetNamespace: "team-a",
		Path:               "apps/" + target,
	}, author)
}

// sentAttempt is a loop with alpha's applier sent an attempt that is still out.
func sentAttempt(t *testing.T) (*branchWorkerEventLoop, ApplyRequest) {
	t.Helper()
	loop, requester := manualLoop(t, applierTestTarget("alpha", true), applierTestTarget("bravo", false))
	observeForeignCommit(loop.w)
	loop.serviceAppliers()
	out := requester.taken()
	require.Len(t, out, 1)
	return loop, out[0]
}

// publishAny closes the open windows, if any, and pushes what is pending.
func (f *echoFixture) publishAny() {
	f.t.Helper()
	f.loop.lastPushAt = time.Time{}
	f.loop.finalizeOpenWindow()
	f.loop.pushPending()
}
