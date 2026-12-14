// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/applier"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// GitTargetConditionApplierClaimReady reports whether spec.applierClaimRef names an applier claim that is
// Ready and whose applier applies this target's repository and branch. Present only while
// spec.applierClaimRef is set.
const GitTargetConditionApplierClaimReady = "ApplierClaimReady"

// ReasonApplierClaimNotFound is ApplierClaimReady=False for a GitTarget naming an applier claim that does
// not exist in its namespace.
const ReasonApplierClaimNotFound = "ApplierClaimNotFound"

// ReasonAuditRequired is ApplierClaimReady=False for a GitTarget whose source cluster sends no audit
// facts: applying back requires them, so its applier claim asks for no apply (git.AuditForApplying).
const ReasonAuditRequired = "AuditRequired"

// ReasonApplierIdentityUnknown is ApplierClaimReady=False for a GitTarget whose claim's applier writes
// as a user its configuration does not say: its writes cannot be told from edits, so its applier claim
// asks for no apply (git.ApplierWriters).
const ReasonApplierIdentityUnknown = "ApplierIdentityUnknown"

// ReasonPathNotApplied is ApplierClaimReady=False for a GitTarget whose claim holds an applier that its
// declaration on the branch, or its object when the branch declares none, shows applying other folders,
// none under spec.path: asking it to apply would not
// publish what the GitTarget writes.
const ReasonPathNotApplied = "PathNotApplied"

// applierClaimVerdict is the ApplierClaimReady value, and whether waiting will not clear it.
type applierClaimVerdict struct {
	value   conditionValue
	stalled bool
}

// observeApplierClaim publishes the ApplierClaimReady condition and returns it for the readiness
// trio. present is false when the target names no applier claim, in which case the condition is removed.
//
// It reads the applier claim from the cache; the applier claim's own reconciler checks its applier. What is
// left to check here is what only the GitTarget knows: the repository and branch it writes, and whether
// its source cluster, sourceProvider (nil when it was not found), sends the audit facts applying back
// requires.
func (r *GitTargetReconciler) observeApplierClaim(
	ctx context.Context,
	st *reconcileStatus,
	target *configbutleraiv1alpha3.GitTarget,
	dest gitDestination,
	sourceProvider *configbutleraiv1alpha3.KubeProvider,
) (applierClaimVerdict, bool) {
	ref := target.Spec.ApplierClaimRef
	if ref == nil {
		st.remove(GitTargetConditionApplierClaimReady)
		return applierClaimVerdict{}, false
	}
	verdict := r.applierClaimVerdict(ctx, target, dest, sourceProvider)
	st.setValue(GitTargetConditionApplierClaimReady, verdict.value)
	return verdict, true
}

func (r *GitTargetReconciler) applierClaimVerdict(
	ctx context.Context,
	target *configbutleraiv1alpha3.GitTarget,
	dest gitDestination,
	sourceProvider *configbutleraiv1alpha3.KubeProvider,
) applierClaimVerdict {
	ref := target.Spec.ApplierClaimRef
	name := fmt.Sprintf("%s %s/%s", ref.Kind, target.Namespace, ref.Name)
	applierClaim, err := git.ResolveApplierClaim(ctx, r.Client, target)
	switch {
	case err != nil:
		return applierClaimVerdict{value: keptCondition(target.Status.Conditions, GitTargetConditionApplierClaimReady,
			fmt.Sprintf("Cannot read %s: %v", name, err))}
	case applierClaim == nil:
		return applierClaimVerdict{value: conditionValue{
			Status:  metav1.ConditionFalse,
			Reason:  ReasonApplierClaimNotFound,
			Message: name + " not found",
		}}
	}

	ready := findCondition(*applierClaim.StatusConditions(), ConditionTypeReady)
	switch {
	case ready == nil || ready.ObservedGeneration != applierClaim.GetGeneration() || ready.Status == metav1.ConditionUnknown:
		reason, message := conditionReasonMessage(ready, ReasonProgressing, "has not been checked yet")
		return applierClaimVerdict{value: conditionValue{
			Status: metav1.ConditionUnknown, Reason: reason, Message: name + ": " + message,
		}}
	case ready.Reason == applier.ReasonNotReferenced:
		// The applier claim's reconcile has not seen this reference yet: naming an applier claim does not change its
		// generation, so the generation check above cannot tell.
		return applierClaimVerdict{value: conditionValue{
			Status: metav1.ConditionUnknown, Reason: applier.ReasonNotReferenced,
			Message: name + " has not observed that this GitTarget names it yet",
		}}
	case ready.Status == metav1.ConditionFalse:
		return applierClaimVerdict{
			value: conditionValue{
				Status:  metav1.ConditionFalse,
				Reason:  ready.Reason,
				Message: name + ": " + ready.Message,
			},
			stalled: conditionIsTrue(*applierClaim.StatusConditions(), ConditionTypeStalled),
		}
	}

	if dest.provider != nil && dest.branch != nil {
		want := applier.Binding{RepositoryURL: dest.provider.Spec.URL, Branch: dest.branch.Spec.Branch}
		if mismatch := applier.BindingMismatch(applierClaim, want); mismatch != "" {
			return applierClaimVerdict{
				value: conditionValue{
					Status:  metav1.ConditionFalse,
					Reason:  applier.ReasonSourceMismatch,
					Message: mismatch,
				},
				stalled: true,
			}
		}
	}
	return r.boundClaimVerdict(target, applierClaim, name, sourceProvider)
}

// boundClaimVerdict is ApplierClaimReady for a Ready applier claim whose applier applies the GitTarget's
// repository and branch: what the branch's tree says of its folder, and whether its source cluster
// sends the audit facts applying back requires.
func (r *GitTargetReconciler) boundClaimVerdict(
	target *configbutleraiv1alpha3.GitTarget,
	applierClaim configbutleraiv1alpha3.ApplierClaim,
	name string,
	sourceProvider *configbutleraiv1alpha3.KubeProvider,
) applierClaimVerdict {
	message := fmt.Sprintf("%s holds %s %s, which applies this repository and branch",
		name, applierClaim.ApplierKind(), applierClaim.Applier())
	if binding, ok := r.applierBinding(target); ok {
		if binding.Verdict == depgraph.FolderNotApplied {
			return applierClaimVerdict{
				value: conditionValue{
					Status:  metav1.ConditionFalse,
					Reason:  ReasonPathNotApplied,
					Message: name + ": " + binding.Message,
				},
				stalled: true,
			}
		}
		message += "; " + binding.Message
	}
	if git.ReportsWrites(applierClaim.ApplierKind()) {
		// Its report tells its writes from edits: no audit route, and nobody it writes as, needed.
		// Audit, where there is one, still names the author of an edit.
		return applierClaimVerdict{
			value: conditionValue{Status: metav1.ConditionTrue, Reason: ReasonSucceeded, Message: message},
		}
	}
	if r.Observed != nil {
		if verdict, decided := writersVerdict(r.Observed, applierClaim, name); decided {
			return verdict
		}
	}
	if audit := git.AuditForApplyingOf(sourceProvider); !audit.Arrives {
		// Waiting clears it once the first fact arrives, unless attribution is off.
		return applierClaimVerdict{
			value: conditionValue{
				Status:  metav1.ConditionFalse,
				Reason:  ReasonAuditRequired,
				Message: name + ": " + audit.Message,
			},
			stalled: audit.Off,
		}
	}
	return applierClaimVerdict{
		value: conditionValue{Status: metav1.ConditionTrue, Reason: ReasonSucceeded, Message: message},
	}
}

// writersVerdict is ApplierClaimReady while who the claim's applier writes as is not known: Unknown
// until the claim read its applier, which a branch worker waits for as well, and False, needing a human,
// once it read one whose configuration does not say it.
func writersVerdict(
	observed *git.ObservedAppliers, applierClaim configbutleraiv1alpha3.ApplierClaim, name string,
) (applierClaimVerdict, bool) {
	writers, read := observed.WritersOf(applierClaim)
	switch {
	case !read:
		return applierClaimVerdict{value: conditionValue{
			Status: metav1.ConditionUnknown, Reason: ReasonProgressing,
			Message: name + ": has not read who its applier writes as yet",
		}}, true
	case !writers.Known():
		return applierClaimVerdict{
			value: conditionValue{
				Status: metav1.ConditionFalse, Reason: ReasonApplierIdentityUnknown,
				Message: fmt.Sprintf("%s: %s %s: %s", name, applierClaim.ApplierKind(), applierClaim.Applier(),
					writers.Unknown),
			},
			stalled: true,
		}, true
	}
	return applierClaimVerdict{}, false
}

// applierBinding is what the branch's tree last said about the applier the GitTarget's claim holds
// and its folder, when it said something about the claim the GitTarget names now.
func (r *GitTargetReconciler) applierBinding(target *configbutleraiv1alpha3.GitTarget) (git.BindingReport, bool) {
	if r.EventRouter == nil || r.EventRouter.WatchManager == nil {
		return git.BindingReport{}, false
	}
	report, ok := r.EventRouter.WatchManager.ApplierBindingForGitTarget(
		types.NewResourceReference(target.Name, target.Namespace))
	if !ok || report.Claim == "" || report.Claim != git.ClaimName(target.Spec.ApplierClaimRef) {
		return git.BindingReport{}, false
	}
	return report, true
}

// applierClaimReadiness contributes ApplierClaimReady to the trio. An applier claim that applies another
// repository, or one stalled itself, needs a human; one that is missing may be on its way, and one
// that is not Ready yet is still settling.
func applierClaimReadiness(rd *readiness, verdict applierClaimVerdict, present bool) {
	if !present {
		return
	}
	value := verdict.value
	rd.stalledIf(value.Status == metav1.ConditionFalse && verdict.stalled, value.Reason, value.Message)
	rd.progressingIf(value.Status == metav1.ConditionFalse, metav1.ConditionFalse, value.Reason, value.Message)
	rd.progressingIf(value.Status == metav1.ConditionUnknown, metav1.ConditionUnknown, value.Reason, value.Message)
}
