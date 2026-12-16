// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	meta "github.com/fluxcd/pkg/apis/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A FolderApplier is the applier side of GitOps Reverser's own applier
// (docs/future/folder-apply-plan.md): reconciled by the applier process
// (cmd/folder-apply), never by the operator, which reaches it only over the
// protocol a FolderApplyClaim names. Its status is the applier's store: what
// it applied, and the operation it ran last.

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

// Why kubeConfig has the same kind of rule: the inventory in status names
// objects of one cluster. targetNamespace has none, as in Flux: each entry names
// its namespace, so an apply after a change still finds and prunes the old ones.

// FolderApplierSpec says what a FolderApplier applies, where, and as whom.
//
// +kubebuilder:validation:XValidation:rule="!has(self.path) || size(self.path) == 0 ? !has(oldSelf.path) || size(oldSelf.path) == 0 : has(oldSelf.path) && self.path == oldSelf.path",message="spec.path is immutable; delete and recreate the FolderApplier to apply another folder"
// +kubebuilder:validation:XValidation:rule="has(self.kubeConfig) == has(oldSelf.kubeConfig) && (!has(self.kubeConfig) || self.kubeConfig == oldSelf.kubeConfig)",message="spec.kubeConfig is immutable; delete and recreate the FolderApplier to apply to another cluster"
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

	// Why added to the default exclusions, where a GitRepository's spec.ignore
	// replaces them: a folder GitOps Reverser encrypts holds a .sops.yaml, which is
	// no manifest, and losing that exclusion with the first line written here would
	// fail every apply of it.

	// Ignore names files of the repository to leave out, in the .gitignore
	// format, with paths from the repository's root ("/docs/"). The
	// repository's .sourceignore files are read the same way, before these
	// lines. A file left out is not applied, and a kustomization.yaml that
	// names it fails the build. In a folder without a kustomization.yaml the
	// files Flux leaves out by default are never applied either, such as
	// .sops.yaml and .github/. Omitted, nothing more is left out.
	//
	// For safety these lines add to Flux's default exclusions, where the
	// spec.ignore of a Flux GitRepository replaces them.
	// +optional
	// +kubebuilder:validation:MaxLength=16384
	Ignore string `json:"ignore,omitempty"`

	// TargetNamespace puts every namespaced object of the folder in this
	// namespace, whatever its file says, as a Flux Kustomization's
	// spec.targetNamespace does. The namespace must exist, or be in the
	// folder: a Namespace object of the folder gets this name too. Omitted,
	// each object goes where its file says.
	//
	// A change takes effect with the next apply, which creates the objects in
	// the new namespace and then prunes them from the old one. What they hold
	// is not copied: a PersistentVolumeClaim starts empty.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	TargetNamespace string `json:"targetNamespace,omitempty"`

	// KubeConfig names the cluster to apply to. Omitted, the cluster the
	// applier runs in.
	// Immutable: delete and recreate the FolderApplier to change it.
	// +optional
	KubeConfig *FolderApplierKubeConfig `json:"kubeConfig,omitempty"`

	// ServiceAccountName names a ServiceAccount in this namespace the applier
	// impersonates for every read and write of an apply. Omitted, it applies
	// as its own ServiceAccount, or as the user of spec.kubeConfig, which is
	// the one that kubeconfig impersonates when it names one.
	// Impersonating needs the "impersonate" verb on that ServiceAccount, in
	// the cluster applied to, granted to whoever it applies as otherwise.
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
	// own. An object annotated configbutler.ai/reconcile: disabled is neither
	// deleted nor changed. Defaults to true.
	//
	// For safety it deletes less than Flux does:
	//
	// - A Namespace and a CustomResourceDefinition are never deleted, since
	//   everything in them would go too.
	// - Nothing is deleted when the folder holds no object.
	// - Deleting the FolderApplier deletes none of its objects.
	// +optional
	// +kubebuilder:default=true
	Prune *bool `json:"prune,omitempty"`

	// Decryption opens the files of the folder that SOPS encrypted, as a Flux
	// Kustomization's spec.decryption does: a manifest, an entry of a Secret's
	// data, and the files a secretGenerator or a patch reads. Omitted, an
	// apply of a folder that holds an encrypted object fails with
	// "BuildFailed".
	// +optional
	Decryption *FolderApplierDecryption `json:"decryption,omitempty"`

	// Why a person names the owner: a conflict alone does not say whether the
	// object moved or two folders hold it by mistake.

	// TakeOverFrom names other FolderAppliers whose objects this one may take,
	// each as "<namespace>/<name>". An apply fails before it changes an object
	// that another FolderApplier applies, unless that one is named here. To
	// move an object, add it to this folder with its owner named here, then
	// remove it from the other folder in a later commit, and then remove the
	// name. Omitted, none.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=317
	// +kubebuilder:validation:items:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-.a-z0-9]*[a-z0-9])?$"
	TakeOverFrom []string `json:"takeOverFrom,omitempty"`
}

// Why a type of its own and not Flux's: that one also takes a ConfigMap, for the
// workload identity of cloud providers, which is not supported.

// FolderApplierKubeConfig says how the cluster a FolderApplier applies to is
// reached.
type FolderApplierKubeConfig struct {
	// SecretRef names the Secret, in this namespace, that holds the
	// kubeconfig, and the key it is under. Without a key, "value" is read and
	// then "value.yaml". The applier reads it for each apply, so a renewed
	// one is used at once, with its own ServiceAccount, which needs "get" on
	// it. The kubeconfig must hold its credentials itself: one that runs a
	// command, names a file or skips TLS verification fails the apply with
	// "KubeConfigInvalid".
	// +required
	// +kubebuilder:validation:XValidation:rule="self.name != ''",message="spec.kubeConfig.secretRef.name must not be empty"
	SecretRef meta.SecretKeyReference `json:"secretRef"`
}

// Why no serviceAccountName, which Flux's spec.decryption has: it is for the
// cloud key services, and only age is supported. Without one of those a
// decryption with no secretRef has no key, so it is required.

// FolderApplierDecryption is how the encrypted files of a folder are opened.
type FolderApplierDecryption struct {
	// Provider is how the files are encrypted. Only "sops" is supported, with
	// age keys.
	// +required
	// +kubebuilder:validation:Enum=sops
	Provider string `json:"provider"`

	// SecretRef names the Secret, in this namespace, that holds the private
	// age keys: every entry whose name ends in ".agekey". The applier reads it
	// for each apply that meets an encrypted file, with its own
	// ServiceAccount, which needs "get" on it. A missing or wrong key fails
	// the apply with "BuildFailed" before anything is written.
	// +required
	// +kubebuilder:validation:XValidation:rule="self.name != ''",message="spec.decryption.secretRef.name must not be empty"
	SecretRef meta.LocalObjectReference `json:"secretRef"`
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

	// Phase is "Running" while it runs, then "Succeeded" or "Failed".
	// "Interrupted" is a run the applier found unfinished when it started.
	// +required
	// +kubebuilder:validation:MaxLength=16
	Phase string `json:"phase"`

	// Cause is the code of a run that did not succeed:
	//
	// - "KubeConfigInvalid": the kubeconfig spec.kubeConfig names cannot be
	//   read or used.
	// - "BuildFailed": the folder does not build, or a file of it cannot be
	//   decrypted.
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
// GitOps Reverser names in a request, and answers how that went and what it
// wrote. It applies only when asked. The applier process reconciles it and
// serves its protocol; a FolderApplyClaim in its namespace names it.
// Who may ask it is RBAC: the verbs "describe" and "apply" on
// folderappliers.
//
// Every object it writes names it in the annotation
// configbutler.ai/folder-applier, as "<namespace>/<name>". An apply fails
// before it changes an object that names another FolderApplier, unless
// spec.takeOverFrom names that one. An object annotated
// configbutler.ai/reconcile: disabled, on the cluster or in Git, is left as
// it is.
//
// It applies a folder as a Flux Kustomization does. Where it differs, the
// default was chosen for safety: deleting a FolderApplier leaves its objects
// in the cluster, and spec.prune and spec.ignore say what else does.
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
