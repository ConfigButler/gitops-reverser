// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// StreamsStatus is a bounded roll-up of the stream-readiness state for the
// types a GitTarget tracks, or a WatchRule or ClusterWatchRule resolves.
type StreamsStatus struct {
	// It restates Ready and Total, which the API conventions would normally rule out. It exists
	// solely to feed the Streams printer column: a column can read one JSONPath, not format two.

	// Summary is ready/total for display, such as "3/4". Read ready and total
	// instead of parsing it.
	// +optional
	Summary string `json:"summary,omitempty"`

	// Total is how many types are watched.
	Total int32 `json:"total"`

	// Ready is how many of them are streaming events.
	Ready int32 `json:"ready"`

	// Replaying is how many of them are still receiving their initial list.
	Replaying int32 `json:"replaying"`

	// Blocked is how many of them cannot be watched right now.
	Blocked int32 `json:"blocked"`

	// PendingSample names up to five types that are not ready yet.
	// +optional
	// +kubebuilder:validation:MaxItems=5
	PendingSample []string `json:"pendingSample,omitempty"`
}

// AuthorAttribution is how an author was established.
// +kubebuilder:validation:Enum=Resolved;Unresolved;NotAttempted
type AuthorAttribution string

const (
	// AuthorAttributionResolved means an audit event named the author.
	AuthorAttributionResolved AuthorAttribution = "Resolved"
	// AuthorAttributionUnresolved means no audit event named an author.
	AuthorAttributionUnresolved AuthorAttribution = "Unresolved"
	// AuthorAttributionNotAttempted means author attribution is off.
	AuthorAttributionNotAttempted AuthorAttribution = "NotAttempted"
)

// AttributedAuthor is who did something, and how that was established. It
// informs a reader: GitOps Reverser decides nothing from it.
type AttributedAuthor struct {
	// Username is the Kubernetes username of the author. Omitted when no audit
	// event named one.
	// +optional
	Username string `json:"username,omitempty"`

	// Attribution is how the author was established:
	//
	// - "Resolved": an audit event named the author.
	// - "Unresolved": no audit event named one.
	// - "NotAttempted": author attribution is off.
	// +required
	Attribution AuthorAttribution `json:"attribution"`
}

// LastCommit describes one Git commit, as Git holds it.
type LastCommit struct {
	// Hash is the commit hash.
	// +required
	Hash string `json:"hash"`

	// It is an object with one field so a body or trailers can be added beside the subject later.

	// Message is the commit message.
	// +required
	Message LastCommitMessage `json:"message"`

	// Author is who Git names as the author.
	// +required
	Author LastCommitAuthor `json:"author"`

	// CommittedAt is when the commit was made.
	// +required
	CommittedAt metav1.Time `json:"committedAt"`
}

// LastCommitMessage is what a LastCommit says of the commit's message.
type LastCommitMessage struct {
	// Subject is the first line of the message, cut at 256 characters.
	// +required
	// +kubebuilder:validation:MaxLength=256
	Subject string `json:"subject"`
}

// LastCommitAuthor is the Git author of a commit.
type LastCommitAuthor struct {
	// Name is the author's name.
	// +required
	Name string `json:"name"`

	// Email is the author's email address.
	// +required
	Email string `json:"email"`
}

// DeleteAfterAnnotation carries the RFC 3339 time after which a finished CommitRequest or
// CommitWindow is deleted. GitOps Reverser writes it once, when the object finishes; from then on the
// annotation alone decides: remove it to keep the object, or edit it to move the deletion.
const DeleteAfterAnnotation = "configbutler.ai/delete-after"
