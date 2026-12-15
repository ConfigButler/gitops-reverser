// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A DirectApplier is the applier side of GitOps Reverser's own applier (docs/future/direct-applier-plan.md):
// reconciled by the applier process (cmd/applier), never by the operator, which reaches it only over the
// protocol a DirectClaim names. Its status is the applier's store: what it applied, the operation it ran
// last, and the plan of that operation, stored before any write the plan announces.

// DirectApplierDefaultTimeout is how long one apply may take when spec.timeout is omitted.
const DirectApplierDefaultTimeout = "5m"

// DirectApplierSpec says what a DirectApplier applies, and as whom.
type DirectApplierSpec struct {
	// Why immutable: the inventory and the operation in status belong to the folder they were
	// applied from. Another folder would prune by an inventory it never applied.

	// Repository is the URL of the Git repository whose folder this applier
	// applies. A request for another repository is refused. Immutable:
	// delete and recreate the DirectApplier to change it.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.repository is immutable; delete and recreate the DirectApplier to apply another"
	Repository string `json:"repository"`

	// Branch is the branch whose commits this applier applies. A request for
	// another branch is refused. Immutable: delete and recreate the
	// DirectApplier to change it.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.branch is immutable; delete and recreate the DirectApplier to apply another"
	Branch string `json:"branch"`

	// Path is the folder of the repository this applier applies, relative to
	// its root, read as Flux reads a Kustomization's spec.path: a folder with
	// a kustomization.yaml is built by kustomize, any other is every object
	// of its YAML and JSON files, below it included. Omitted, the root.
	// Immutable: delete and recreate the DirectApplier to change it.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.path is immutable; delete and recreate the DirectApplier to apply another folder"
	Path string `json:"path,omitempty"`

	// ServiceAccountName names a ServiceAccount in this namespace the applier
	// impersonates for every read and write of an apply. Omitted, it applies
	// as its own ServiceAccount. Impersonating needs the "impersonate" verb on
	// that ServiceAccount, granted to the applier's own.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// Timeout is how long one apply may take before it fails, as a Go
	// duration ("5m", "90s"). At least "10s" and at most "1h". Defaults to
	// "5m".
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$"
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('10s') && duration(self) <= duration('1h')",message="spec.timeout must be a Go duration from 10s to 1h"
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// Prune deletes the objects an earlier apply applied that the folder no
	// longer holds, once every write of an apply succeeded. A Namespace and a
	// CustomResourceDefinition are never deleted. Defaults to false.
	// +optional
	Prune bool `json:"prune,omitempty"`
}

// DirectApplierObjectRef names one object the applier applied, or is about
// to.
type DirectApplierObjectRef struct {
	// APIVersion is the object's apiVersion.
	// +required
	// +kubebuilder:validation:MaxLength=317
	APIVersion string `json:"apiVersion"`

	// Kind is the object's kind.
	// +required
	// +kubebuilder:validation:MaxLength=63
	Kind string `json:"kind"`

	// Namespace is the object's namespace; empty for a cluster-scoped object.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`

	// Name is the object's name.
	// +required
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// DirectApplierInventoryEntry is one object an apply applied, or is about
// to: what a later prune may delete.
type DirectApplierInventoryEntry struct {
	DirectApplierObjectRef `json:",inline"`

	// UID is the object's uid as the apply answered it. Empty for an object
	// an apply is about to create.
	// +optional
	// +kubebuilder:validation:MaxLength=36
	UID string `json:"uid,omitempty"`
}

// DirectApplierOperation is the request the applier runs, or ran last.
type DirectApplierOperation struct {
	// ID is the request's id, as GitOps Reverser sent it.
	// +required
	// +kubebuilder:validation:MaxLength=128
	ID string `json:"id"`

	// Commit is the commit the request applies.
	// +required
	// +kubebuilder:validation:MaxLength=64
	Commit string `json:"commit"`

	// Mode is what the request asked: "apply" or "recover".
	// +optional
	// +kubebuilder:validation:MaxLength=16
	Mode string `json:"mode,omitempty"`

	// Phase is "Running" while it runs, then "Succeeded" or "Failed".
	// "Interrupted" is a run the applier found unfinished when it started.
	// +required
	// +kubebuilder:validation:MaxLength=16
	Phase string `json:"phase"`

	// Reason says why a run failed.
	// +optional
	// +kubebuilder:validation:MaxLength=32768
	Reason string `json:"reason,omitempty"`
}

// DirectApplierPlanEntry is what the operation planned for one object,
// stored before the write it announces.
type DirectApplierPlanEntry struct {
	// Object is the object planned.
	// +required
	Object DirectApplierObjectRef `json:"object"`

	// Action is what the apply does to it: "apply", "create", "update",
	// "unchanged", "prune" or "skip".
	// +required
	// +kubebuilder:validation:MaxLength=16
	Action string `json:"action"`

	// Reason says why an object is skipped.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Reason string `json:"reason,omitempty"`

	// ReadVersion is the resourceVersion the write is sent at; empty for a
	// create.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	ReadVersion string `json:"readVersion,omitempty"`

	// Expect maps each field the apply sets to the value it leaves there, a
	// long value or a Secret's as a keyed hash. Empty when the apply sent no
	// dry run first.
	// +optional
	Expect map[string]string `json:"expect,omitempty"`
}

// DirectApplierStatus is the applier's record: what it applied, and the
// operation it runs or ran last.
type DirectApplierStatus struct {
	// ObservedGeneration is the latest generation observed by the applier.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are the latest observations of this DirectApplier's state.
	// Ready is True once the applier serves this DirectApplier's protocol.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Operation is the request the applier runs, or ran last. Absent until
	// the first.
	// +optional
	Operation *DirectApplierOperation `json:"operation,omitempty"`

	// Inventory is every object the applier applied, or is about to: what a
	// later prune may delete.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10000
	Inventory []DirectApplierInventoryEntry `json:"inventory,omitempty"`

	// Plan is what the operation planned for each object it writes, stored
	// before the write.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10000
	Plan []DirectApplierPlanEntry `json:"plan,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Path",type=string,JSONPath=`.spec.path`
// +kubebuilder:printcolumn:name="Operation",type=string,JSONPath=`.status.operation.phase`
// +kubebuilder:printcolumn:name="Commit",type=string,JSONPath=`.status.operation.commit`
// +kubebuilder:printcolumn:name="Branch",type=string,JSONPath=`.spec.branch`,priority=1
// +kubebuilder:printcolumn:name="Repository",type=string,JSONPath=`.spec.repository`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// DirectApplier is GitOps Reverser's own applier for one folder of one
// branch: it applies that folder, with server-side apply, at the commit
// GitOps Reverser names in a request, and reports each write it makes. It
// applies only when asked. The applier process reconciles it and serves its
// protocol at /appliers/<namespace>/<name>; a DirectClaim names that URL.
// Who may ask it is RBAC: the verbs "describe", "apply" and "plan" on
// directappliers.
type DirectApplier struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of DirectApplier.
	// +required
	Spec DirectApplierSpec `json:"spec"`

	// status defines the observed state of DirectApplier.
	// +optional
	Status DirectApplierStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// DirectApplierList contains a list of DirectApplier.
type DirectApplierList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []DirectApplier `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DirectApplier{}, &DirectApplierList{})
}
