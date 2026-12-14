// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// A WebhookApplier is the third applier claim kind (docs/future/direct-applier-plan.md, step 1): GitOps
// Reverser asks a tool over HTTP to apply a commit, with the protocol of internal/directapply/protocol.
// It holds nothing: the tool applies only when asked, so there is no suspend to keep and nothing to
// hand back, and the claim carries no finalizer and no InControl condition.

// WebhookApplierHMACKey is the key of the Secret spec.auth.hmac.secretRef names that holds the
// signing key, as a Flux generic-hmac Receiver's Secret holds it.
const WebhookApplierHMACKey = "token"

// WebhookApplierSpec says where a WebhookApplier sends its requests, how it
// signs them, and who the tool writes as.
type WebhookApplierSpec struct {
	// Why a KubeProvider for a tool reached over HTTP: the tool writes the cluster it applies to, and
	// that cluster's KubeProvider decides who may have an applier write it (allowedApplierClaims) and
	// whether its audit route can tell the tool's writes from edits.

	// KubeProviderRef names the KubeProvider of the cluster the tool applies
	// to. An omitted namespace means this WebhookApplier's namespace. The
	// KubeProvider's spec.allowedApplierClaims must admit this namespace, and
	// it must have an audit route: the tool's writes are told from edits by
	// their audit events. Immutable: delete and recreate the WebhookApplier to
	// change it.
	// +required
	// +kubebuilder:validation:XValidation:rule="self.name != ''",message="spec.kubeProviderRef.name must not be empty"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.kubeProviderRef is immutable; delete and recreate the WebhookApplier to apply elsewhere"
	KubeProviderRef meta.NamespacedObjectReference `json:"kubeProviderRef"`

	// URL is the tool's endpoint. GitOps Reverser asks it what it applies
	// with GET on the URL, and asks for an apply with POST on the URL followed
	// by "/apply". Use "https" for a tool outside the cluster: the signature
	// keeps a request from being forged, not from being read.
	// +required
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^\s]+$`
	URL string `json:"url"`

	// Auth says how GitOps Reverser proves its requests to the tool.
	// +required
	Auth WebhookApplierAuth `json:"auth"`

	// Why named in the spec, not asked of the tool: the names decide which writes are never mirrored,
	// so they come from whoever configures GitOps Reverser, not from the tool's answer.

	// WritesAs lists the usernames the tool writes to the cluster as, as its
	// audit events name them, such as
	// "system:serviceaccount:deploy:applier". A write by one of them that the
	// audit route attributes is the tool's apply, and is not mirrored. A
	// write by anyone else is an edit.
	// +required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=512
	WritesAs []string `json:"writesAs"`

	// CatchUpAfter is how long the tool stays behind the branch after a push
	// of GitOps Reverser's own before an apply of the tip is asked for, as a
	// Go duration ("1m", "90s"). "0s" never asks for this reason. Otherwise at
	// least "10s" and at most "24h". Defaults to "0s".
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$"
	// +kubebuilder:default="0s"
	// +kubebuilder:validation:XValidation:rule="duration(self) == duration('0s') || (duration(self) >= duration('10s') && duration(self) <= duration('24h'))",message="spec.catchUpAfter must be 0s, or a Go duration from 10s to 24h"
	CatchUpAfter *metav1.Duration `json:"catchUpAfter,omitempty"`
}

// WebhookApplierAuth says how requests to the tool are authenticated.
type WebhookApplierAuth struct {
	// HMAC signs every request with a key the tool shares: the header
	// X-Signature carries "sha256=" and the hex HMAC-SHA256 of the body,
	// keyed by the Secret's "token" value, as a Flux generic-hmac Receiver
	// checks it. A describe request is signed over its empty body.
	// +required
	HMAC WebhookApplierHMAC `json:"hmac"`
}

// WebhookApplierHMAC names the Secret that holds the signing key.
type WebhookApplierHMAC struct {
	// SecretRef names a Secret in this namespace whose "token" key holds the
	// signing key.
	// +required
	SecretRef meta.LocalObjectReference `json:"secretRef"`
}

// WebhookApplierStatus is what the WebhookApplier knows of its tool, and the
// apply it asked for.
type WebhookApplierStatus struct {
	// ObservedGeneration is the latest generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are the latest observations of this WebhookApplier's state.
	// Ready, Reconciling and Stalled follow kstatus.
	//
	// Configured is True when an eligible GitTarget names this WebhookApplier,
	// its KubeProvider admits it, the signing Secret holds a key, and the tool
	// answers what it applies: the repository and branch an eligible GitTarget
	// writes, and a folder. An eligible GitTarget is in this namespace, is
	// admitted by its KubeProviders, and writes that branch.
	//
	// A WebhookApplier no GitTarget names asks nothing and is Ready=True,
	// reason NotReferenced.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Source is what the tool answered it applies, as last asked. It is
	// published while an eligible GitTarget names this WebhookApplier.
	// +optional
	Source *WebhookApplierSource `json:"source,omitempty"`

	// Operation is the apply GitOps Reverser asked the tool for: the one in
	// flight, or the last one. Absent until the first.
	// +optional
	Operation *ApplyOperation `json:"operation,omitempty"`

	// RepairPending is true while a Repair apply is pending: an apply ran a
	// commit older than an edit made through the API and reverted it on the
	// cluster. Git holds the edit, and the cluster runs the older value until
	// the next apply.
	// +optional
	RepairPending bool `json:"repairPending,omitempty"`
}

// WebhookApplierSource is what the tool answers it applies.
type WebhookApplierSource struct {
	// Repository is the repository the tool applies.
	// +optional
	Repository string `json:"repository,omitempty"`

	// Branch is the branch the tool applies.
	// +optional
	Branch string `json:"branch,omitempty"`

	// Path is the folder of the repository the tool applies, read as Flux
	// reads a Kustomization's spec.path.
	// +optional
	Path string `json:"path,omitempty"`

	// Reports says the tool answers an apply with a report of each write.
	// Without one, its writes are told from edits by their audit events.
	// +optional
	Reports bool `json:"reports,omitempty"`

	// TracksOperations says the tool's answer names the apply it ran last,
	// and how it ended. Without that, an apply is taken as done once the tool
	// accepts it.
	// +optional
	TracksOperations bool `json:"tracksOperations,omitempty"`

	// AppliedRevision is the commit of the tool's last apply that succeeded,
	// as it answered. Empty when it tracks no operation.
	// +optional
	AppliedRevision string `json:"appliedRevision,omitempty"`

	// AttemptedRevision is the commit of the tool's last apply while it has
	// not succeeded: running, failed or interrupted. Such an apply may have
	// applied part of it. Empty once one succeeds.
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

// WebhookApplier lets GitOps Reverser ask any tool, over HTTP, to apply a
// commit of a GitTarget's folder. The tool must apply only when asked. GitOps
// Reverser asks, always after the edits pending on the branch are published:
//
//   - after a commit that GitOps Reverser did not push;
//   - after a refused edit, on a GitTarget with spec.onRefusal "Reapply";
//   - after an apply reverted an edit made through the API;
//   - after objects were created through the API in its folders;
//   - once at startup, and when a GitTarget first names this WebhookApplier;
//   - once spec.catchUpAfter passed since a push of GitOps Reverser's own.
//
// GitTargets name it with spec.applierClaimRef.
type WebhookApplier struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of WebhookApplier.
	// +required
	Spec WebhookApplierSpec `json:"spec"`

	// status defines the observed state of WebhookApplier.
	// +optional
	Status WebhookApplierStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// WebhookApplierList contains a list of WebhookApplier.
type WebhookApplierList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []WebhookApplier `json:"items"`
}

func init() {
	SchemeBuilder.Register(&WebhookApplier{}, &WebhookApplierList{})
}

var _ ApplierClaim = (*WebhookApplier)(nil)

// ClaimKind is WebhookApplier.
func (t *WebhookApplier) ClaimKind() string { return ApplierClaimKindWebhook }

// KubeProviderKey is spec.kubeProviderRef, its namespace defaulted to the WebhookApplier's own.
func (t *WebhookApplier) KubeProviderKey() types.NamespacedName {
	return kubeProviderKey(t.Spec.KubeProviderRef, t.Namespace)
}

// ApplierKind is Webhook.
func (t *WebhookApplier) ApplierKind() string { return ApplierKindWebhook }

// Applier is the WebhookApplier itself: the tool has no object GitOps Reverser reads, and is reached
// through this object's spec.
func (t *WebhookApplier) Applier() types.NamespacedName {
	return types.NamespacedName{Namespace: t.Namespace, Name: t.Name}
}

// SourceBinding is status.source's repository and branch.
func (t *WebhookApplier) SourceBinding() (string, string, bool) {
	if t.Status.Source == nil {
		return "", "", false
	}
	return t.Status.Source.Repository, t.Status.Source.Branch, true
}

// SharedSource is none: every request names its own commit.
func (t *WebhookApplier) SharedSource() (types.NamespacedName, bool) {
	return types.NamespacedName{}, false
}

// CatchUpAfter is spec.catchUpAfter, or DefaultCatchUpAfter when it is omitted.
func (t *WebhookApplier) CatchUpAfter() time.Duration {
	return durationOr(t.Spec.CatchUpAfter, DefaultCatchUpAfter)
}

// Operation is status.operation.
func (t *WebhookApplier) Operation() *ApplyOperation { return t.Status.Operation }

// RepairPending is status.repairPending.
func (t *WebhookApplier) RepairPending() bool { return t.Status.RepairPending }

// SetOperation replaces status.operation and status.repairPending.
func (t *WebhookApplier) SetOperation(operation *ApplyOperation, repairPending bool) {
	t.Status.Operation, t.Status.RepairPending = operation, repairPending
}

// PreviousSuspendState is empty: a WebhookApplier suspends nothing.
func (t *WebhookApplier) PreviousSuspendState() SuspendState { return "" }

// SetPreviousSuspendState does nothing: a WebhookApplier suspends nothing.
func (t *WebhookApplier) SetPreviousSuspendState(SuspendState) {}
