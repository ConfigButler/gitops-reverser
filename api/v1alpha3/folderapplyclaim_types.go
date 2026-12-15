// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// A FolderApplyClaim is the third applier claim kind
// (docs/future/folder-apply-plan.md): GitOps Reverser asks its own applier,
// the FolderApplier, over HTTP with the protocol of
// internal/folderapply/protocol. It holds nothing: the FolderApplier applies
// only when asked, so there is no suspend to keep and nothing to hand back,
// and the claim carries no finalizer and no InControl condition.

// FolderApplyClaimHMACKey is the key of the Secret spec.auth.hmac.secretRef
// names that holds the signing key, as a Flux generic-hmac Receiver's Secret
// holds it.
const FolderApplyClaimHMACKey = "token"

// FolderApplyClaimSpec says where a FolderApplyClaim reaches its
// FolderApplier, and how it signs its requests.
type FolderApplyClaimSpec struct {
	// Why a KubeProvider for an applier reached over HTTP: the FolderApplier
	// writes the cluster it applies to, and that cluster's KubeProvider decides
	// who may have an applier write it (allowedApplierClaims). No audit route is
	// needed: the FolderApplier reports each write it makes, and that report tells
	// its writes from edits.

	// KubeProviderRef names the KubeProvider of the cluster the FolderApplier
	// applies to. An omitted namespace means this FolderApplyClaim's namespace.
	// The KubeProvider's spec.allowedApplierClaims must admit this namespace. It
	// needs no audit route: the FolderApplier reports each write it makes, and an
	// edit is mirrored without its author when audit is off. Immutable: delete and
	// recreate the FolderApplyClaim to change it.
	// +required
	// +kubebuilder:validation:XValidation:rule="self.name != ''",message="spec.kubeProviderRef.name must not be empty"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.kubeProviderRef is immutable; delete and recreate the FolderApplyClaim to apply elsewhere"
	KubeProviderRef meta.NamespacedObjectReference `json:"kubeProviderRef"`

	// Why immutable: an apply in flight is followed by asking the url where it
	// stands. A url changed mid-apply would ask an endpoint with no record of it,
	// and the apply would never end. The spec is immutable wherever a change could
	// not be followed safely; catchUpAfter alone is a knob.

	// URL is the FolderApplier's endpoint. GitOps Reverser asks it what it
	// applies with GET on the URL, and asks for an apply with POST on the URL
	// followed by "/apply". Use "https" outside the cluster: the signature
	// keeps a request from being forged, not from being read. Immutable:
	// delete and recreate the FolderApplyClaim to change it.
	// +required
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^\s]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.url is immutable; delete and recreate the FolderApplyClaim to ask another FolderApplier"
	URL string `json:"url"`

	// Auth says how GitOps Reverser proves its requests to the FolderApplier:
	// exactly one of hmac and serviceAccountToken. To rotate an hmac key,
	// change the Secret's "token" value. Immutable: delete and recreate the
	// FolderApplyClaim to change it.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.auth is immutable; change the Secret's token to rotate the key"
	// +kubebuilder:validation:XValidation:rule="has(self.hmac) != has(self.serviceAccountToken)",message="spec.auth needs exactly one of hmac and serviceAccountToken"
	Auth FolderApplyClaimAuth `json:"auth"`

	// CatchUpAfter is how long the FolderApplier stays behind the branch after
	// a push of GitOps Reverser's own before an apply of the tip is asked for,
	// as a Go duration ("1m", "90s"). "0s" never asks for this reason.
	// Otherwise at least "10s" and at most "24h". Defaults to "0s".
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$"
	// +kubebuilder:default="0s"
	// +kubebuilder:validation:XValidation:rule="duration(self) == duration('0s') || (duration(self) >= duration('10s') && duration(self) <= duration('24h'))",message="spec.catchUpAfter must be 0s, or a Go duration from 10s to 24h"
	CatchUpAfter *metav1.Duration `json:"catchUpAfter,omitempty"`
}

// FolderApplyClaimAuth says how requests to the FolderApplier are
// authenticated.
type FolderApplyClaimAuth struct {
	// HMAC signs every request with a key the FolderApplier shares: the
	// header X-Signature carries "sha256=" and the hex HMAC-SHA256 of the
	// body, keyed by the Secret's "token" value, as a Flux generic-hmac
	// Receiver checks it. A describe request is signed over its empty body.
	// For a FolderApplier in another cluster.
	// +optional
	HMAC *FolderApplyClaimHMAC `json:"hmac,omitempty"`

	// Why a token: nothing is shared or rotated by hand. The kubelet renews it,
	// and RBAC on the FolderApplier decides who may ask; the applier checks both
	// with the API server.

	// ServiceAccountToken sends GitOps Reverser's own ServiceAccount token,
	// issued for the audience "folder-apply", as a bearer token on
	// every request. The FolderApplier checks it with the API server, and
	// answers only an identity a Role grants the verb "describe", "apply" or
	// "plan" on its folderappliers object. The FolderApplier must run in the
	// cluster GitOps Reverser runs in. Set it to {}.
	// +optional
	ServiceAccountToken *FolderApplyClaimServiceAccountToken `json:"serviceAccountToken,omitempty"`
}

// FolderApplyClaimServiceAccountToken has no settings: the token is the one
// the chart mounts for the audience "folder-apply".
type FolderApplyClaimServiceAccountToken struct{}

// FolderApplyTokenAudience is the audience of the ServiceAccount token GitOps
// Reverser presents to a FolderApplier: the applier refuses a token issued for
// any other.
const FolderApplyTokenAudience = "folder-apply"

// FolderApplyClaimHMAC names the Secret that holds the signing key.
type FolderApplyClaimHMAC struct {
	// SecretRef names a Secret in this namespace whose "token" key holds the
	// signing key.
	// +required
	SecretRef meta.LocalObjectReference `json:"secretRef"`
}

// FolderApplyClaimStatus is what the FolderApplyClaim knows of its
// FolderApplier, and the apply it asked for.
type FolderApplyClaimStatus struct {
	// ObservedGeneration is the latest generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are the latest observations of this FolderApplyClaim's state.
	// Ready, Reconciling and Stalled follow kstatus.
	//
	// Configured is True when an eligible GitTarget names this FolderApplyClaim,
	// its KubeProvider admits it, the signing Secret holds a key, and the
	// FolderApplier answers what it applies: the repository and branch an
	// eligible GitTarget writes, and a folder. An eligible GitTarget is in
	// this namespace, is admitted by its KubeProviders, and writes that
	// branch.
	//
	// A FolderApplyClaim no GitTarget names asks nothing and is Ready=True, reason
	// NotReferenced.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Source is what the FolderApplier answered it applies, as last asked. It
	// is published while an eligible GitTarget names this FolderApplyClaim.
	// +optional
	Source *FolderApplyClaimSource `json:"source,omitempty"`

	// Operation is the apply GitOps Reverser asked the FolderApplier for: the
	// one in flight, or the last one. Absent until the first.
	// +optional
	Operation *ApplyOperation `json:"operation,omitempty"`

	// RepairPending is true while a Repair apply is pending: an apply ran a
	// commit older than an edit made through the API and reverted it on the
	// cluster. Git holds the edit, and the cluster runs the older value until
	// the next apply.
	// +optional
	RepairPending bool `json:"repairPending,omitempty"`
}

// FolderApplyClaimSource is what the FolderApplier answers it applies.
type FolderApplyClaimSource struct {
	// Repository is the repository the FolderApplier applies.
	// +optional
	Repository string `json:"repository,omitempty"`

	// Branch is the branch the FolderApplier applies.
	// +optional
	Branch string `json:"branch,omitempty"`

	// Path is the folder of the repository the FolderApplier applies, read as
	// Flux reads a Kustomization's spec.path.
	// +optional
	Path string `json:"path,omitempty"`

	// AppliedRevision is the commit of the FolderApplier's last apply that
	// succeeded, as it answered.
	// +optional
	AppliedRevision string `json:"appliedRevision,omitempty"`

	// AttemptedRevision is the commit of the FolderApplier's last apply while
	// it has not succeeded: running, failed or interrupted. Such an apply may
	// have applied part of it. Empty once one succeeds.
	// +optional
	AttemptedRevision string `json:"attemptedRevision,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.spec.url`
// +kubebuilder:printcolumn:name="Operation",type=string,JSONPath=`.status.operation.phase`
// +kubebuilder:printcolumn:name="Commit",type=string,JSONPath=`.status.operation.commit`,priority=1
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.kubeProviderRef.name`,priority=1
// +kubebuilder:printcolumn:name="RepairPending",type=boolean,JSONPath=`.status.repairPending`,priority=1
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].message`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// FolderApplyClaim lets GitOps Reverser ask its own applier, the
// FolderApplier, over HTTP to apply a commit of a GitTarget's folder. GitOps
// Reverser asks, always after the edits pending on the branch are published:
//
//   - after a commit that GitOps Reverser did not push;
//   - after a refused edit, on a GitTarget with spec.onRefusal "Reapply";
//   - after an apply reverted an edit made through the API;
//   - after objects were created through the API in its folders;
//   - once at startup, and when a GitTarget first names this FolderApplyClaim;
//   - once spec.catchUpAfter passed since a push of GitOps Reverser's own.
//
// GitTargets name it with spec.applierClaimRef.
type FolderApplyClaim struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of FolderApplyClaim.
	// +required
	Spec FolderApplyClaimSpec `json:"spec"`

	// status defines the observed state of FolderApplyClaim.
	// +optional
	Status FolderApplyClaimStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// FolderApplyClaimList contains a list of FolderApplyClaim.
type FolderApplyClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []FolderApplyClaim `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FolderApplyClaim{}, &FolderApplyClaimList{})
}

var _ ApplierClaim = (*FolderApplyClaim)(nil)

// ClaimKind is FolderApplyClaim.
func (t *FolderApplyClaim) ClaimKind() string { return ApplierClaimKindFolderApply }

// KubeProviderKey is spec.kubeProviderRef, its namespace defaulted to the
// FolderApplyClaim's own.
func (t *FolderApplyClaim) KubeProviderKey() types.NamespacedName {
	return kubeProviderKey(t.Spec.KubeProviderRef, t.Namespace)
}

// ApplierKind is FolderApplier.
func (t *FolderApplyClaim) ApplierKind() string { return ApplierKindFolderApplier }

// Applier is the FolderApplyClaim itself: the FolderApplier has no object
// GitOps Reverser reads, and is reached through this object's spec.
func (t *FolderApplyClaim) Applier() types.NamespacedName {
	return types.NamespacedName{Namespace: t.Namespace, Name: t.Name}
}

// SourceBinding is status.source's repository and branch.
func (t *FolderApplyClaim) SourceBinding() (string, string, bool) {
	if t.Status.Source == nil {
		return "", "", false
	}
	return t.Status.Source.Repository, t.Status.Source.Branch, true
}

// SharedSource is none: every request names its own commit.
func (t *FolderApplyClaim) SharedSource() (types.NamespacedName, bool) {
	return types.NamespacedName{}, false
}

// CatchUpAfter is spec.catchUpAfter, or DefaultCatchUpAfter when it is
// omitted.
func (t *FolderApplyClaim) CatchUpAfter() time.Duration {
	return durationOr(t.Spec.CatchUpAfter, DefaultCatchUpAfter)
}

// Operation is status.operation.
func (t *FolderApplyClaim) Operation() *ApplyOperation { return t.Status.Operation }

// RepairPending is status.repairPending.
func (t *FolderApplyClaim) RepairPending() bool { return t.Status.RepairPending }

// SetOperation replaces status.operation and status.repairPending.
func (t *FolderApplyClaim) SetOperation(operation *ApplyOperation, repairPending bool) {
	t.Status.Operation, t.Status.RepairPending = operation, repairPending
}

// PreviousSuspendState is empty: a FolderApplyClaim suspends nothing.
func (t *FolderApplyClaim) PreviousSuspendState() SuspendState { return "" }

// SetPreviousSuspendState does nothing: a FolderApplyClaim suspends nothing.
func (t *FolderApplyClaim) SetPreviousSuspendState(SuspendState) {}
