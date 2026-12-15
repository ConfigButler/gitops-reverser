// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A FolderApplier is the applier side of GitOps Reverser's own applier
// (docs/future/folder-apply-plan.md): reconciled by the applier process
// (cmd/folder-apply), never by the operator, which reaches it only over the
// protocol a FolderApplyClaim names. Its status is the applier's store: what
// it applied, the operation it ran last, and the plan of that operation,
// stored before any write the plan announces.

// FolderApplierDefaultTimeout is how long one apply may take when spec.timeout
// is omitted.
const FolderApplierDefaultTimeout = "5m"

// Why spec.path's rule is here and not on the field: a transition rule on an optional field is not
// asked when the field is added or removed, so the folder could move in two updates. Omitted and
// empty are both the root. The rule compares sizes: gofmt rewrites an empty
// pair of single quotes in a comment, which breaks it.

// FolderApplierSpec says what a FolderApplier applies, and as whom.
//
// +kubebuilder:validation:XValidation:rule="!has(self.path) || size(self.path) == 0 ? !has(oldSelf.path) || size(oldSelf.path) == 0 : has(oldSelf.path) && self.path == oldSelf.path",message="spec.path is immutable; delete and recreate the FolderApplier to apply another folder"
type FolderApplierSpec struct {
	// Why immutable: the inventory and the operation in status belong to the
	// folder they were applied from. Another folder would prune by an inventory it
	// never applied.

	// Repository is the URL of the Git repository whose folder this applier
	// applies. A request for another repository is refused. Immutable:
	// delete and recreate the FolderApplier to change it.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.repository is immutable; delete and recreate the FolderApplier to apply another"
	Repository string `json:"repository"`

	// Branch is the branch whose commits this applier applies. A request for
	// another branch is refused. Immutable: delete and recreate the
	// FolderApplier to change it.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.branch is immutable; delete and recreate the FolderApplier to apply another"
	Branch string `json:"branch"`

	// Path is the folder of the repository this applier applies, relative to
	// its root, read as Flux reads a Kustomization's spec.path: a folder with
	// a kustomization.yaml is built by kustomize, any other is every object
	// of its YAML and JSON files, below it included. Omitted, the root.
	// Immutable: delete and recreate the FolderApplier to change it.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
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
	// longer holds, once every write of an apply succeeded. An object that no
	// longer names this FolderApplier in its configbutler.ai/folder-applier
	// annotation is left alone. A Namespace and a CustomResourceDefinition are
	// never deleted. Defaults to false.
	// +optional
	Prune bool `json:"prune,omitempty"`
}

// FolderApplierObjectRef names one object the applier applied, or is about
// to.
type FolderApplierObjectRef struct {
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

// FolderApplierInventoryEntry is one object an apply applied, or is about
// to: what a later prune may delete.
type FolderApplierInventoryEntry struct {
	FolderApplierObjectRef `json:",inline"`

	// UID is the object's uid as the apply answered it. Empty for an object
	// an apply is about to create.
	// +optional
	// +kubebuilder:validation:MaxLength=36
	UID string `json:"uid,omitempty"`
}

// FolderApplierOperation is the request the applier runs, or ran last.
type FolderApplierOperation struct {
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

// FolderApplierPlanEntry is what the operation planned for one object,
// stored before the write it announces.
type FolderApplierPlanEntry struct {
	// Object is the object planned.
	// +required
	Object FolderApplierObjectRef `json:"object"`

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

// FolderApplierStatus is the applier's record: what it applied, and the
// operation it runs or ran last.
type FolderApplierStatus struct {
	// ObservedGeneration is the latest generation observed by the applier.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are the latest observations of this FolderApplier's state.
	// Ready is True once the applier serves this FolderApplier's protocol.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Operation is the request the applier runs, or ran last. Absent until
	// the first.
	// +optional
	Operation *FolderApplierOperation `json:"operation,omitempty"`

	// Inventory is every object the applier applied, or is about to: what a
	// later prune may delete.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10000
	Inventory []FolderApplierInventoryEntry `json:"inventory,omitempty"`

	// Plan is what the operation planned for each object it writes, stored
	// before the write.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10000
	Plan []FolderApplierPlanEntry `json:"plan,omitempty"`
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

// FolderApplier is GitOps Reverser's own applier for one folder of one
// branch: it applies that folder, with server-side apply, at the commit
// GitOps Reverser names in a request, and reports each write it makes. It
// applies only when asked. The applier process reconciles it and serves its
// protocol; a FolderApplyClaim in its namespace names it.
// Who may ask it is RBAC: the verbs "describe", "apply" and "plan" on
// folderappliers.
//
// Every object it writes names it in the annotation
// configbutler.ai/folder-applier, as "<namespace>/<name>". An apply fails
// before it changes an object that names another FolderApplier. Remove the
// annotation to let the next one that applies the object have it.
type FolderApplier struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of FolderApplier.
	// +required
	Spec FolderApplierSpec `json:"spec"`

	// status defines the observed state of FolderApplier.
	// +optional
	Status FolderApplierStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// FolderApplierList contains a list of FolderApplier.
type FolderApplierList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []FolderApplier `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FolderApplier{}, &FolderApplierList{})
}
