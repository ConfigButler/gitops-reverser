// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// A DirectClaim is the third applier claim kind (docs/future/direct-applier-plan.md): GitOps Reverser
// asks its own applier, the DirectApplier, over HTTP with the protocol of
// internal/directapply/protocol. It holds nothing: the DirectApplier applies only when asked, so there
// is no suspend to keep and nothing to hand back, and the claim carries no finalizer and no InControl
// condition.

// DirectClaimHMACKey is the key of the Secret spec.auth.hmac.secretRef names that holds the signing
// key, as a Flux generic-hmac Receiver's Secret holds it.
const DirectClaimHMACKey = "token"

// DirectClaimSpec says where a DirectClaim reaches its DirectApplier, and how
// it signs its requests.
type DirectClaimSpec struct {
	// Why a KubeProvider for an applier reached over HTTP: the DirectApplier writes the cluster it
	// applies to, and that cluster's KubeProvider decides who may have an applier write it
	// (allowedApplierClaims). No audit route is needed: the DirectApplier reports each write it
	// makes, and that report tells its writes from edits.

	// KubeProviderRef names the KubeProvider of the cluster the DirectApplier
	// applies to. An omitted namespace means this DirectClaim's namespace. The
	// KubeProvider's spec.allowedApplierClaims must admit this namespace. It
	// needs no audit route: the DirectApplier reports each write it makes,
	// and an edit is mirrored without its author when audit is off.
	// Immutable: delete and recreate the DirectClaim to change it.
	// +required
	// +kubebuilder:validation:XValidation:rule="self.name != ''",message="spec.kubeProviderRef.name must not be empty"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.kubeProviderRef is immutable; delete and recreate the DirectClaim to apply elsewhere"
	KubeProviderRef meta.NamespacedObjectReference `json:"kubeProviderRef"`

	// Why immutable: an apply in flight is followed by asking the url where it stands. A url changed
	// mid-apply would ask an endpoint with no record of it, and the apply would never end. The spec
	// is immutable wherever a change could not be followed safely; catchUpAfter alone is a knob.

	// URL is the DirectApplier's endpoint. GitOps Reverser asks it what it
	// applies with GET on the URL, and asks for an apply with POST on the URL
	// followed by "/apply". Use "https" outside the cluster: the signature
	// keeps a request from being forged, not from being read. Immutable:
	// delete and recreate the DirectClaim to change it.
	// +required
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^\s]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.url is immutable; delete and recreate the DirectClaim to ask another DirectApplier"
	URL string `json:"url"`

	// Auth says how GitOps Reverser proves its requests to the DirectApplier:
	// exactly one of hmac and serviceAccountToken. To rotate an hmac key,
	// change the Secret's "token" value. Immutable: delete and recreate the
	// DirectClaim to change it.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.auth is immutable; change the Secret's token to rotate the key"
	// +kubebuilder:validation:XValidation:rule="has(self.hmac) != has(self.serviceAccountToken)",message="spec.auth needs exactly one of hmac and serviceAccountToken"
	Auth DirectClaimAuth `json:"auth"`

	// CatchUpAfter is how long the DirectApplier stays behind the branch after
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

// DirectClaimAuth says how requests to the DirectApplier are authenticated.
type DirectClaimAuth struct {
	// HMAC signs every request with a key the DirectApplier shares: the
	// header X-Signature carries "sha256=" and the hex HMAC-SHA256 of the
	// body, keyed by the Secret's "token" value, as a Flux generic-hmac
	// Receiver checks it. A describe request is signed over its empty body.
	// For a DirectApplier in another cluster.
	// +optional
	HMAC *DirectClaimHMAC `json:"hmac,omitempty"`

	// Why a token: nothing is shared or rotated by hand. The kubelet renews it, and RBAC on the
	// DirectApplier decides who may ask; the applier checks both with the API server.

	// ServiceAccountToken sends GitOps Reverser's own ServiceAccount token,
	// issued for the audience "gitops-reverser-applier", as a bearer token on
	// every request. The DirectApplier checks it with the API server, and
	// answers only an identity a Role grants the verb "describe", "apply" or
	// "plan" on its directappliers object. The DirectApplier must run in the
	// cluster GitOps Reverser runs in. Set it to {}.
	// +optional
	ServiceAccountToken *DirectClaimServiceAccountToken `json:"serviceAccountToken,omitempty"`
}

// DirectClaimServiceAccountToken has no settings: the token is the one the
// chart mounts for the audience "gitops-reverser-applier".
type DirectClaimServiceAccountToken struct{}

// ApplierTokenAudience is the audience of the ServiceAccount token GitOps Reverser presents to a
// DirectApplier: the applier refuses a token issued for any other.
const ApplierTokenAudience = "gitops-reverser-applier" //nolint:gosec // an audience, no credential

// DirectClaimHMAC names the Secret that holds the signing key.
type DirectClaimHMAC struct {
	// SecretRef names a Secret in this namespace whose "token" key holds the
	// signing key.
	// +required
	SecretRef meta.LocalObjectReference `json:"secretRef"`
}

// DirectClaimStatus is what the DirectClaim knows of its DirectApplier, and
// the apply it asked for.
type DirectClaimStatus struct {
	// ObservedGeneration is the latest generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are the latest observations of this DirectClaim's state.
	// Ready, Reconciling and Stalled follow kstatus.
	//
	// Configured is True when an eligible GitTarget names this DirectClaim,
	// its KubeProvider admits it, the signing Secret holds a key, and the
	// DirectApplier answers what it applies: the repository and branch an
	// eligible GitTarget writes, and a folder. An eligible GitTarget is in
	// this namespace, is admitted by its KubeProviders, and writes that
	// branch.
	//
	// A DirectClaim no GitTarget names asks nothing and is Ready=True, reason
	// NotReferenced.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Source is what the DirectApplier answered it applies, as last asked. It
	// is published while an eligible GitTarget names this DirectClaim.
	// +optional
	Source *DirectClaimSource `json:"source,omitempty"`

	// Operation is the apply GitOps Reverser asked the DirectApplier for: the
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

// DirectClaimSource is what the DirectApplier answers it applies.
type DirectClaimSource struct {
	// Repository is the repository the DirectApplier applies.
	// +optional
	Repository string `json:"repository,omitempty"`

	// Branch is the branch the DirectApplier applies.
	// +optional
	Branch string `json:"branch,omitempty"`

	// Path is the folder of the repository the DirectApplier applies, read as
	// Flux reads a Kustomization's spec.path.
	// +optional
	Path string `json:"path,omitempty"`

	// AppliedRevision is the commit of the DirectApplier's last apply that
	// succeeded, as it answered.
	// +optional
	AppliedRevision string `json:"appliedRevision,omitempty"`

	// AttemptedRevision is the commit of the DirectApplier's last apply while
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

// DirectClaim lets GitOps Reverser ask its own applier, the DirectApplier,
// over HTTP to apply a commit of a GitTarget's folder. GitOps Reverser asks,
// always after the edits pending on the branch are published:
//
//   - after a commit that GitOps Reverser did not push;
//   - after a refused edit, on a GitTarget with spec.onRefusal "Reapply";
//   - after an apply reverted an edit made through the API;
//   - after objects were created through the API in its folders;
//   - once at startup, and when a GitTarget first names this DirectClaim;
//   - once spec.catchUpAfter passed since a push of GitOps Reverser's own.
//
// GitTargets name it with spec.applierClaimRef.
type DirectClaim struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of DirectClaim.
	// +required
	Spec DirectClaimSpec `json:"spec"`

	// status defines the observed state of DirectClaim.
	// +optional
	Status DirectClaimStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// DirectClaimList contains a list of DirectClaim.
type DirectClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []DirectClaim `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DirectClaim{}, &DirectClaimList{})
}

var _ ApplierClaim = (*DirectClaim)(nil)

// ClaimKind is DirectClaim.
func (t *DirectClaim) ClaimKind() string { return ApplierClaimKindDirect }

// KubeProviderKey is spec.kubeProviderRef, its namespace defaulted to the DirectClaim's own.
func (t *DirectClaim) KubeProviderKey() types.NamespacedName {
	return kubeProviderKey(t.Spec.KubeProviderRef, t.Namespace)
}

// ApplierKind is DirectApplier.
func (t *DirectClaim) ApplierKind() string { return ApplierKindDirect }

// Applier is the DirectClaim itself: the DirectApplier has no object GitOps Reverser reads, and is
// reached through this object's spec.
func (t *DirectClaim) Applier() types.NamespacedName {
	return types.NamespacedName{Namespace: t.Namespace, Name: t.Name}
}

// SourceBinding is status.source's repository and branch.
func (t *DirectClaim) SourceBinding() (string, string, bool) {
	if t.Status.Source == nil {
		return "", "", false
	}
	return t.Status.Source.Repository, t.Status.Source.Branch, true
}

// SharedSource is none: every request names its own commit.
func (t *DirectClaim) SharedSource() (types.NamespacedName, bool) {
	return types.NamespacedName{}, false
}

// CatchUpAfter is spec.catchUpAfter, or DefaultCatchUpAfter when it is omitted.
func (t *DirectClaim) CatchUpAfter() time.Duration {
	return durationOr(t.Spec.CatchUpAfter, DefaultCatchUpAfter)
}

// Operation is status.operation.
func (t *DirectClaim) Operation() *ApplyOperation { return t.Status.Operation }

// RepairPending is status.repairPending.
func (t *DirectClaim) RepairPending() bool { return t.Status.RepairPending }

// SetOperation replaces status.operation and status.repairPending.
func (t *DirectClaim) SetOperation(operation *ApplyOperation, repairPending bool) {
	t.Status.Operation, t.Status.RepairPending = operation, repairPending
}

// PreviousSuspendState is empty: a DirectClaim suspends nothing.
func (t *DirectClaim) PreviousSuspendState() SuspendState { return "" }

// SetPreviousSuspendState does nothing: a DirectClaim suspends nothing.
func (t *DirectClaim) SetPreviousSuspendState(SuspendState) {}
