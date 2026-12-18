// SPDX-License-Identifier: Apache-2.0

// Package protocol holds what the operator and folder-apply say to each other: the apply request, its
// answer, and the describe answer. Both sides import it, and it imports neither, so the two can move apart
// without a refactor. docs/future/folder-apply-protocol.md describes it.
package protocol

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Version is the protocol version a request and a describe answer carry. A rollout can run an old
// operator beside a new applier, so each side refuses a version it does not speak. Since version 2 the applier
// merges a push into the objects when a request says what it changed (Request.Before): one that does not know of
// that would write over edits, and the operator would not know.
const Version = 2

// MaxFileBytes is how much the files of one request hold at most, and MaxRequestBytes the longest request the applier
// reads: with the same files as they were before the push, both in base64, and what is known of the objects. Building a
// folder of many small values takes about fifty times its size in memory, and the applier builds for several requests
// in the memory its chart gives it (TestMemory_AsManyOfTheLargestRequestsAsThereArePlacesFitTheChartsLimit).
const (
	MaxFileBytes    = 5662305 // 7.2 MiB in base64
	MaxRequestBytes = 32 << 20
)

// PathPrefix is where the applier process serves each FolderApplier's calls:
// {PathPrefix}{namespace}/{name}.
const PathPrefix = "/appliers/"

// ApplierURL is where the applier process served at base answers for one FolderApplier. The namespace
// and name are one path segment each, whatever they hold.
func ApplierURL(base, namespace, name string) string {
	return strings.TrimRight(base, "/") + PathPrefix + url.PathEscape(namespace) + "/" + url.PathEscape(name)
}

// OwnerAnnotation names, on every object folder-apply writes, the FolderApplier that applies it, as
// <namespace>/<name>. A FolderApplier changes no object that carries another one's. An object without it is
// anyone's to apply, so removing it is how a FolderApplier lets go of an object. The operator keeps it out of
// Git: it says who applies the object, which is no part of what the object should be.
const OwnerAnnotation = "configbutler.ai/folder-applier"

// Request asks the applier to apply one folder at one commit: Repository, Branch and Path are the ones describe
// answered, and the applier refuses any other.
type Request struct {
	Protocol   int    `json:"protocol"`
	ID         string `json:"id"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Path       string `json:"path"`
	Commit     string `json:"commit"`
	Reason     string `json:"reason"`
	// Files are all the files of the commit's tree that the folder is built from, by slash path from the
	// repository root, without those Describe.Ignore and the repository's .sourceignore files leave out. The
	// applier builds what it is sent, and deletes what that no longer holds. An empty object is a folder that
	// holds nothing to build; a request without it, or with null, is refused.
	Files map[string][]byte `json:"files"`
	// Before are the files the push changed, as the build read them before it, by path like Files: null for one
	// it did not read. With Files it says what the push changed, and the applier puts only that in the objects
	// there are: an edit made through the Kubernetes API stays. An empty object is a push that changed nothing.
	// Null, or left out, has Files written as they are, over any edit.
	Before map[string][]byte `json:"before"`
	// Known is, of each object the push changed, added or deleted and GitOps Reverser follows, the last version in
	// the cluster that Git had too, whole, as the API server answered it. What the cluster has otherwise is an edit.
	// Its status and managedFields may be left out. An object that Git did not have, and one whose content GitOps
	// Reverser does not keep, such as a Secret, is there with its apiVersion, kind, namespace and name, and its uid
	// when it was in the cluster. One that is missing here is not followed, and is written as Files has it.
	Known []json.RawMessage `json:"known,omitempty"`
	// Unfinished are the objects where Known is not the version that went with Before: the last run failed after it wrote
	// them, or an edit of them reached Git beside a push that is not applied.
	Unfinished []Unfinished `json:"unfinished,omitempty"`
	// Reapply are objects to write as Files has them, over any edit and also when the push did not change them: edits
	// that GitOps Reverser refused, in a GitTarget that asks for that (spec.onRefusal: Reapply). Only with Before.
	Reapply []ObjectRef `json:"reapply,omitempty"`
}

// Unfinished is an object that has a part of a push whose run failed. What Files wants of it is what the push changed
// since Before, put in the version that went with that. So reverting the push takes out what the failed run wrote.
type Unfinished struct {
	// Known is the version that went with Before, as Request.Known has them. One that Git did not have is there with its
	// name alone.
	Known json.RawMessage `json:"known"`
	// Wanted is Agreed.Wanted of the run that failed. Left out when that is what Request.Known has.
	Wanted json.RawMessage `json:"wanted,omitempty"`
}

// OwnedObject is an object a run refused, since another FolderApplier applies it.
type OwnedObject struct {
	Object ObjectRef `json:"object"`
	// Owner is that FolderApplier, as <namespace>/<name>.
	Owner string `json:"owner"`
}

// ObjectRef names one object of an apply.
type ObjectRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// String is the form reasons and the logs use: apiVersion/Kind/namespace/name, with an empty
// namespace for a cluster-scoped object.
func (r ObjectRef) String() string {
	return fmt.Sprintf("%s/%s/%s/%s", r.APIVersion, r.Kind, r.Namespace, r.Name)
}

// Phase is how a run ended, or that it is still running.
type Phase string

const (
	PhaseRunning   Phase = "Running"
	PhaseSucceeded Phase = "Succeeded"
	PhaseFailed    Phase = "Failed"
	// PhaseInterrupted marks a run the applier found unfinished when it started: the process that
	// ran it died.
	PhaseInterrupted Phase = "Interrupted"
)

// Cause is the code of a run that did not succeed: what a program acts on, beside the reason in words.
type Cause string

const (
	// CauseKubeConfigInvalid says the kubeconfig of the cluster to apply to cannot be read or used.
	CauseKubeConfigInvalid Cause = "KubeConfigInvalid"
	// CauseBuildFailed says the folder does not build, or a file of it cannot be decrypted.
	CauseBuildFailed Cause = "BuildFailed"
	// CauseBeforeNotBuilt says the folder builds, and the files of Request.Before do not: they no longer decrypt, say.
	// Nothing tells then what the push changed. Nothing was written: ask again without Before, which writes the whole
	// folder, once the edits that wait are in Git.
	CauseBeforeNotBuilt Cause = "BeforeNotBuilt"
	// CauseTooLarge says the run's inventory does not fit the FolderApplier's status.
	CauseTooLarge Cause = "TooLarge"
	// CauseOwnedByAnother says objects name another FolderApplier: the end lists them.
	CauseOwnedByAnother Cause = "OwnedByAnother"
	// CauseWriteRefused says the API server refused a write, in its dry run or after it, or a read a write needs,
	// or does not serve the kind, or that an object is being deleted and cannot be written yet.
	CauseWriteRefused Cause = "WriteRefused"
	// CauseNoAnswer says the API server did not answer a read or a write.
	CauseNoAnswer Cause = "NoAnswer"
	// CausePruneFailed says every write succeeded, and a delete did not.
	CausePruneFailed Cause = "PruneFailed"
	// CauseTimedOut says spec.timeout ran out, or a Namespace or CustomResourceDefinition of the folder
	// was not ready in time for the objects that need it.
	CauseTimedOut Cause = "TimedOut"
	// CauseStateNotStored says the inventory could not be stored before a write.
	CauseStateNotStored Cause = "StateNotStored"
	// CauseInterrupted says the applier stopped in the run.
	CauseInterrupted Cause = "Interrupted"
)

// Operation is one run: what it applies, and how it ended.
type Operation struct {
	ID     string `json:"id"`
	Commit string `json:"commit"`
	Phase  Phase  `json:"phase"`
	// Cause is the code of a run that did not succeed, OwnedByAnother the objects of a
	// CauseOwnedByAnother, and Reason says the same in words.
	Cause          Cause         `json:"cause,omitempty"`
	OwnedByAnother []OwnedObject `json:"ownedByAnother,omitempty"`
	Reason         string        `json:"reason,omitempty"`
}

// Write is one write: the version of an object it made.
type Write struct {
	// Object is the object as it is in the cluster: without a namespace when its kind has none.
	Object ObjectRef `json:"object"`
	UID    string    `json:"uid"`
	// Version is the resourceVersion the API server answered the write with.
	Version string `json:"version"`
}

// Agreed is the version of an object that Git and the cluster agree on after a run: what the cluster has, but for the
// edits that Git does not have. It is what the next request knows of the object (Request.Known).
type Agreed struct {
	Object ObjectRef `json:"object"`
	// UID is empty for an object that Git does not have any more. With a Version, it is still in the cluster, since it was
	// edited.
	UID string `json:"uid,omitempty"`
	// Version is the resourceVersion at which the run left the object in the cluster: earlier ones do not have what the
	// run wrote. Empty when the object UID is not there any more.
	Version string `json:"version,omitempty"`
	// Content is the version, whole. Left out for an object that can hold a decrypted value.
	Content json.RawMessage `json:"content,omitempty"`
	// Wanted is what Git wanted of the object, before the API server filled in its defaults. Left out when that is
	// Content. A request says it again when the run failed (Unfinished).
	Wanted json.RawMessage `json:"wanted,omitempty"`
}

// KeptReason is why an object, or fields of it, are not as the push has them.
type KeptReason string

const (
	// KeptFieldsEdited says the push and an edit changed the same fields, and the edit stayed in those.
	KeptFieldsEdited KeptReason = "FieldsEdited"
	// KeptDeleted says the push changed an object that was deleted in the cluster, and it stays deleted.
	KeptDeleted KeptReason = "Deleted"
	// KeptRecreated says the push changed an object that was deleted in the cluster and made again under its name.
	KeptRecreated KeptReason = "Recreated"
	// KeptNotDeleted says the push deleted an object that was edited, and it is still there.
	KeptNotDeleted KeptReason = "NotDeleted"
	// KeptRefused says the API server refused the push to an edited object. Nothing of the push was written to it, and
	// the run failed. Whoever asked takes the push to it back.
	KeptRefused KeptReason = "Refused"
)

// Kept is an object where an edit in the cluster won from the push.
type Kept struct {
	Object ObjectRef  `json:"object"`
	Reason KeptReason `json:"reason"`
	// Fields are those of a KeptFieldsEdited, and those that the push changed of a KeptRefused, by path, such as
	// spec.template.spec.containers[web].image. No value is named, and neither is an item of a list in an object that
	// can hold a decrypted value.
	Fields []string `json:"fields,omitempty"`
}

// Run is the answer to POST {url}/apply, once the run has ended, and to GET {url}/runs/{id}, also before that.
type Run struct {
	Operation

	// Written are the versions the run made, also one that failed. An object it left unchanged has none.
	Written []Write `json:"written,omitempty"`
	// Deleted are the uids of the objects it deleted: every later version of one, until a finalizer lets it
	// go, is the applier's too.
	Deleted []string `json:"deleted,omitempty"`
	// Kept are the objects where an edit won from the push. Only a run that was told what the push changed
	// (Request.Before) has any. Each run of one push names them again.
	Kept []Kept `json:"kept,omitempty"`
	// Agreed are the objects that the push changed and the run was done with, also one that failed after that. Only a
	// run that was told what the push changed has any.
	Agreed []Agreed `json:"agreed,omitempty"`
}

// Describe is the answer to GET {url}: what the applier applies and where it stands.
type Describe struct {
	Protocol   int    `json:"protocol"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Path       string `json:"path"`
	// Prune says whether an apply deletes the objects that left the folder.
	Prune bool `json:"prune"`
	// TargetNamespace is the namespace every namespaced object of the folder is put in; empty for the one its
	// file says.
	TargetNamespace string `json:"targetNamespace,omitempty"`
	// Ignore names the files to leave out, beside those the repository's .sourceignore files name, in the
	// .gitignore format, with paths from the repository's root.
	Ignore string `json:"ignore,omitempty"`
	// Operation is the last run, or the one that is going.
	Operation *Operation `json:"operation,omitempty"`
}
