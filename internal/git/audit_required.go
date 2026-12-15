// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// Applying back requires audit (docs/architecture.md, "Audit decides who wrote a version"), whichever
// applier it is: an applier claim asks for no apply for a GitTarget whose source cluster sends no audit
// facts. A write by the applier is never an edit, and for Flux and Argo CD only an audit fact joined on
// the object's uid and version says that a write is the applier's. Without the facts, every write they
// make would be mirrored as an edit, the revert of an edit made during an apply included, and Git would
// lose that edit. A FolderApplier lists its writes (applier_reports.go); the facts name who made an edit.
//
// The evidence is the KubeProvider's AuditFactsReceived condition: a latch that turns True once a
// fact arrives on its audit route, and is absent when author attribution is off. Whether the facts
// carry the response body (audit at RequestResponse level), which the join needs for a write's
// version, cannot be read from it; the attribution setup guide says so.

// conditionAuditFactsReceived is the KubeProvider condition the controller latches once an
// attribution fact arrived on its route (controller.KubeProviderConditionAuditFactsReceived).
const conditionAuditFactsReceived = "AuditFactsReceived"

// AuditForApplying is whether the audit facts of a GitTarget's source cluster arrive, so that its
// folder may be applied back.
type AuditForApplying struct {
	// Arrives is true once a fact arrived on the KubeProvider's audit route.
	Arrives bool
	// Off is true when author attribution is off, or the GitTarget's KubeProvider does not exist:
	// waiting does not change it.
	Off bool
	// Message says why the facts do not arrive; empty when they do.
	Message string
}

// AuditForApplyingOf reads whether a KubeProvider's audit facts arrive, from its AuditFactsReceived
// condition. A nil provider is one that does not exist.
func AuditForApplyingOf(provider *configv1alpha3.KubeProvider) AuditForApplying {
	if provider == nil {
		return AuditForApplying{Off: true, Message: "applying back needs the audit facts of the GitTarget's " +
			"KubeProvider, which does not exist"}
	}
	key := provider.Key().String()
	cond := meta.FindStatusCondition(provider.Status.Conditions, conditionAuditFactsReceived)
	switch {
	case cond == nil:
		return AuditForApplying{Off: true, Message: fmt.Sprintf("applying back needs the audit facts of "+
			"KubeProvider %s, and author attribution is off: no fact can name who made a write. Turn author "+
			"attribution on, and send this cluster's audit events at RequestResponse level for the types the "+
			"folder holds", key)}
	case cond.Status == metav1.ConditionTrue && provider.Status.AuditRoute == provider.AuditRoute():
		// Earned on the route in use: one repointed keeps the old proof until it is reconciled.
		return AuditForApplying{Arrives: true}
	}
	return AuditForApplying{Message: fmt.Sprintf("applying back needs the audit facts of KubeProvider %s, and "+
		"none has arrived on its audit route %q (AuditFactsReceived %s, %s). Send this cluster's audit events, "+
		"at RequestResponse level for the types the folder holds; no apply is asked until the first fact arrives",
		key, provider.AuditRoute(), cond.Status, cond.Reason)}
}

// AuditForApplyingTo reads whether the audit facts of target's source cluster arrive.
func AuditForApplyingTo(
	ctx context.Context, reader client.Reader, target *configv1alpha3.GitTarget,
) (AuditForApplying, error) {
	var provider configv1alpha3.KubeProvider
	if err := reader.Get(ctx, target.KubeProviderKey(), &provider); err != nil {
		if apierrors.IsNotFound(err) {
			return AuditForApplyingOf(nil), nil
		}
		return AuditForApplying{}, fmt.Errorf("read KubeProvider %s: %w", target.KubeProviderKey(), err)
	}
	return AuditForApplyingOf(&provider), nil
}

// AuditCheck reports whether the audit facts of a GitTarget's source cluster arrive
// (AuditForApplyingTo).
type AuditCheck func(ctx context.Context, reader client.Reader, target *configv1alpha3.GitTarget) (AuditForApplying, error)
