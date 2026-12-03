// SPDX-License-Identifier: Apache-2.0

package git

import "slices"

// A commit's account (docs/design/commit-account.md): every write a commit window collects keeps a
// record of the API request attribution linked to it, or of finding none. A record is evidence of
// association, never proof that the request produced the version: a no-op write that returned an
// existing version links to it as precisely as the write that made it. Templates read the records,
// counts derived from them, and the trailer block rendered from them; nothing the worker decides
// reads them back.

// RequestMatch is the attribution tier that linked a request to an observed resource: the values of
// queue.AttributionResult, and MatchNotAttempted when attribution is off.
type RequestMatch string

const (
	// MatchUIDVersion is a fact naming the resource's UID at the observed version.
	MatchUIDVersion RequestMatch = "uid_version"
	// MatchDeleteUID is the request that deleted the resource's UID.
	MatchDeleteUID RequestMatch = "delete_uid"
	// MatchCollectionUID is a collection delete whose response named the resource's UID.
	MatchCollectionUID RequestMatch = "collection_uid"
	// MatchDeleteUIDFallback is the resource's last fact by UID, accepted only for a removal and only when it is a
	// delete: the deletion of this UID, found when the sticky pointer was evicted.
	MatchDeleteUIDFallback RequestMatch = "delete_uid_fallback"
	// MatchVersionOnly is a fact at the observed version whose UID the lookup does not verify.
	MatchVersionOnly RequestMatch = "version_only"
	// MatchNameOnly is a fact naming the resource by namespace and name only.
	MatchNameOnly RequestMatch = "name_only"
	// MatchCollectionScope is a collection delete whose scope covers the resource.
	MatchCollectionScope RequestMatch = "collection_scope"
	// MatchAbsent is attribution that ran and found no fact.
	MatchAbsent RequestMatch = "absent"
	// MatchNotAttempted is attribution that is off: no fact was looked for.
	MatchNotAttempted RequestMatch = "not_attempted"
)

// RequestStrength is how strongly a match links a request to an observed version: the strength the
// commit's trailers group the request under. It describes the association, never who caused the
// change.
type RequestStrength string

const (
	// StrengthStrong is a request whose fact named this resource's UID at this exact version, or that
	// deleted this UID: the uid_version, delete_uid, collection_uid and delete_uid_fallback matches.
	// delete_uid_fallback answers only a removal, and only with a delete fact keyed by this UID: the
	// deletion found when the sticky pointer was evicted.
	StrengthStrong RequestStrength = "strong"
	// StrengthWeak is a request linked by evidence short of that: the version_only, name_only and
	// collection_scope matches.
	StrengthWeak RequestStrength = "weak"
	// StrengthNone is no request linked: attribution found none (absent), or was off (not_attempted).
	// Match tells the two apart.
	StrengthNone RequestStrength = "none"
)

// ObservedRequest is one association between an API request and a resource version the window
// observed: the watch delivered the version, and attribution linked a request to it, or found none.
// Its identity is the UID, the version and the audit ID (sameAssociation).
type ObservedRequest struct {
	// AuditID is the linked request's audit ID: empty when no fact matched. A client may send its
	// own, so it is not unique.
	AuditID string
	// Match is the attribution tier that linked the request.
	Match RequestMatch
	// Retained is true for the record of the version the commit writes, and false for one a later
	// observation of the same resource replaced, or whose resource the commit leaves unchanged.
	Retained bool
	// Verb is the linked request's verb, from its fact.
	Verb string
	// ResourceVersion is the observed version the record is about.
	ResourceVersion string
	// StageTimestamp is when the API server completed the linked request, from its fact.
	StageTimestamp string
	// UID is the resource's UID.
	UID string
	// Source is the KubeProvider (namespace/name) the write was watched through.
	Source string
	// Username is who made the request, as attribution named them; empty when it named nobody. In a
	// window several people share, it says who changed which object (window_sharing.go).
	Username string
}

// Strength is the strength of the record's match. A match this build does not know is weak, so it is
// never written as a strong link.
func (r ObservedRequest) Strength() RequestStrength {
	switch r.Match {
	case MatchUIDVersion, MatchDeleteUID, MatchCollectionUID, MatchDeleteUIDFallback:
		return StrengthStrong
	case MatchAbsent, MatchNotAttempted:
		return StrengthNone
	case MatchVersionOnly, MatchNameOnly, MatchCollectionScope:
		return StrengthWeak
	default:
		return StrengthWeak
	}
}

// sameAssociation reports whether r and other are one observation of one request on one version.
func (r ObservedRequest) sameAssociation(other ObservedRequest) bool {
	return r.UID == other.UID && r.ResourceVersion == other.ResourceVersion && r.AuditID == other.AuditID
}

// mergeObservedRequests is the records of an event that replaced an earlier one of the same
// resource in a window: the earlier records, no longer retained, then the later ones in order. A
// later record that is the same association as one already held is not repeated: the held one takes
// its Retained instead.
func mergeObservedRequests(earlier, later []ObservedRequest) []ObservedRequest {
	if len(earlier) == 0 {
		return later
	}
	merged := make([]ObservedRequest, len(earlier), len(earlier)+len(later))
	for i, record := range earlier {
		record.Retained = false
		merged[i] = record
	}
	for _, record := range later {
		if i := slices.IndexFunc(merged, record.sameAssociation); i >= 0 {
			merged[i].Retained = record.Retained
			continue
		}
		merged = append(merged, record)
	}
	return merged
}

// notRetained is records with none retained, as a copy: for a resource the commit leaves unchanged.
func notRetained(records []ObservedRequest) []ObservedRequest {
	if len(records) == 0 {
		return records
	}
	out := slices.Clone(records)
	for i := range out {
		out[i].Retained = false
	}
	return out
}

// observedRequestOverheadBytes is what keeping one record costs beyond its strings: the struct and
// the slice slot that hold it.
const observedRequestOverheadBytes = 128

// observedRequestsCharge is what keeping records costs against the retained-byte budget: each
// record's overhead and its strings at their full length, so a long client-supplied audit ID is
// paid for as sent.
func observedRequestsCharge(records []ObservedRequest) int64 {
	var charge int64
	for _, r := range records {
		charge += observedRequestOverheadBytes + int64(len(r.AuditID)+len(r.Verb)+len(r.ResourceVersion)+
			len(r.StageTimestamp)+len(r.UID)+len(r.Source)+len(r.Username))
	}
	return charge
}
