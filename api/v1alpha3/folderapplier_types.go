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

// Prunes reports whether an apply deletes the objects that left the folder: spec.prune, true when
// it is omitted.
func (a *FolderApplier) Prunes() bool {
	return a.Spec.Prune == nil || *a.Spec.Prune
}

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
	// its root, read as Flux reads a Kustomization's spec.path: kustomize
	// builds it, and for a folder without a kustomization.yaml one is
	// generated that lists every YAML file below it, and every folder below
	// it that has one. Omitted, the root.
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
	// annotation is left alone, and so is one annotated
	// configbutler.ai/prune: disabled, or one that Flux or Argo CD marks as its
	// own. A Namespace and a CustomResourceDefinition are never deleted, and
	// nothing is when the folder holds no object. Defaults to true.
	// +optional
	// +kubebuilder:default=true
	Prune *bool `json:"prune,omitempty"`

	// Why a person names the owner: a conflict alone does not say whether the
	// object moved or two folders hold it by mistake. GitOps Reverser hands over
	// what its own branch proves; this is for what no branch shows.

	// TakeOverFrom names other FolderAppliers whose objects this one may take,
	// each as "<namespace>/<name>". An apply fails before it changes an object
	// that another FolderApplier applies, unless that one is named here. Use it
	// for an object that comes from another branch or repository, or from a
	// FolderApplier that was renamed, and remove the name once the objects
	// have moved. Omitted, none.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=317
	// +kubebuilder:validation:items:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-.a-z0-9]*[a-z0-9])?$"
	TakeOverFrom []string `json:"takeOverFrom,omitempty"`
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

	// Cause is the code of a run that did not succeed:
	//
	// - "BuildFailed": the folder does not build, or holds an object that is
	//   still encrypted.
	// - "TooLarge": the folder holds more objects than this status can.
	// - "OwnedByAnother": objects name another FolderApplier; ownedByAnother
	//   lists them.
	// - "WriteRefused": the API server refused a write, or a read it needs, or
	//   an object is being deleted.
	// - "NoAnswer": the API server did not answer.
	// - "PruneFailed": every write succeeded, and a delete did not.
	// - "TimedOut": spec.timeout ran out, or a Namespace or a
	//   CustomResourceDefinition was not ready in time.
	// - "StateNotStored": this status could not be written before a write.
	// - "Interrupted": the applier stopped in the run.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	Cause string `json:"cause,omitempty"`

	// Reason says in words why a run did not succeed.
	// +optional
	// +kubebuilder:validation:MaxLength=32768
	Reason string `json:"reason,omitempty"`

	// OwnedByAnother lists the objects a run refused, since another
	// FolderApplier applies them.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10000
	OwnedByAnother []FolderApplierOwnedObject `json:"ownedByAnother,omitempty"`
}

// FolderApplierOwnedObject is an object another FolderApplier applies.
type FolderApplierOwnedObject struct {
	// Object is the object.
	// +required
	Object FolderApplierObjectRef `json:"object"`

	// Owner is the FolderApplier that applies it, as "<namespace>/<name>".
	// +required
	// +kubebuilder:validation:MaxLength=317
	Owner string `json:"owner"`
}

// FolderApplierPlanEntry is what the operation planned for one object,
// stored before the write it announces.
type FolderApplierPlanEntry struct {
	// Object is the object planned.
	// +required
	Object FolderApplierObjectRef `json:"object"`

	// Action is what the apply does to it: "take" while it takes over the
	// fields another manager holds, then "apply", "create", "prune" or "skip".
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

	// TakenUID is the object's uid when the applier made readVersion itself,
	// by taking over the fields another manager held, before the write.
	// +optional
	// +kubebuilder:validation:MaxLength=36
	TakenUID string `json:"takenUID,omitempty"`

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
// before it changes an object that names another FolderApplier, unless
// spec.takeOverFrom names that one.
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
