// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"strings"
)

// A commit's trailers are the default rendering of its account (docs/design/commit-account.md). They
// are template data (LiveCommitMessageData.Trailers), so a GitTarget decides through its templates
// whether and where they appear; the default templates end with them. A save's message may not carry
// these keys itself (ValidateLiteralCommitMessage), so no reader can take an invented line for one.

const (
	// trailerAuditID names one request a precise record links to an object the commit writes.
	trailerAuditID = "Audit-ID"
	// trailerAuditIDWeakMatch names one request a weak match links to an object the commit writes,
	// with the match: "<audit ID> (<tier>)".
	trailerAuditIDWeakMatch = "Audit-ID-Weak-Match"
	// trailerAuditIDWeak counts the records linked by a weak match.
	trailerAuditIDWeak = "Audit-ID-Weak"
	// trailerAuditIDUnattributed counts the records attribution found no request for.
	trailerAuditIDUnattributed = "Audit-ID-Unattributed"
	// trailerAuditMatched says whether every record is precise: "all" or "partial".
	trailerAuditMatched = "Audit-Matched"
	// trailerCommitRequest names the save that gave the commit its message.
	trailerCommitRequest = "Commit-Request"
)

// CommitAccount is the count of a commit's records by what their match identifies. It is derived from
// the records every time (LiveCommitMessageData.Account), so a template's own rendering and the
// default block cannot disagree.
type CommitAccount struct {
	// Observed is every record: the request and resource associations the window observed for the
	// objects the commit writes.
	Observed int
	// Precise is the records linked to a version or a deletion.
	Precise int
	// Weak is the records linked by a weak match.
	Weak int
	// Unattributed is the records attribution found no request for.
	Unattributed int
	// AllObservedMatched is true when attribution is on and every record is precise. It says nothing
	// about requests the reverser never observed.
	AllObservedMatched bool
}

// Requests is every record of the commit, each with its resource, in the order of the resources and,
// within one, of arrival.
func (d LiveCommitMessageData) Requests() []RequestRef {
	var out []RequestRef
	for _, resource := range d.Resources {
		for _, record := range resource.Requests {
			out = append(out, RequestRef{ObservedRequest: record, Resource: resource})
		}
	}
	return out
}

// Account counts the commit's records.
func (d LiveCommitMessageData) Account() CommitAccount {
	var account CommitAccount
	attempted := false
	for _, resource := range d.Resources {
		for _, record := range resource.Requests {
			account.Observed++
			switch record.Linkage() {
			case LinkageVersion, LinkageDeletion:
				account.Precise++
			case LinkageWeak:
				account.Weak++
			case LinkageNone:
				account.Unattributed++
			case LinkageNotAttempted:
				continue
			}
			attempted = true
		}
	}
	account.AllObservedMatched = attempted && account.Observed > 0 && account.Precise == account.Observed
	return account
}

// Trailers is the commit's trailer block, in the form git interpret-trailers reads, without a final
// newline, or empty when there is nothing to say:
//
//   - an Audit-ID line for each distinct audit ID of a precise record, in the commit's resource order
//     and arrival order within a resource;
//   - an Audit-ID-Weak-Match line for each distinct audit ID and tier of a weak record, in the same
//     order: "<audit ID> (<tier>)". The tier is one word of a fixed set, so the ID is everything
//     before the line's last " (", whatever it contains; one ID linked by two tiers has two lines;
//   - Audit-ID-Weak and Audit-ID-Unattributed, record counts, when not zero;
//   - Audit-Matched: "all" when every record is precise, "partial" otherwise;
//   - Commit-Request, when a save gave the message.
//
// With attribution off, or no record at all, there is no Audit-* line: nothing was attempted. No
// line is capped: the window's retained-byte budget bounds how many records it holds.
//
// An audit ID arrives in an HTTP header, which cannot hold a line break, so a client-chosen one
// cannot add a line of its own; one that somehow does is left out rather than written.
func (d LiveCommitMessageData) Trailers() string {
	var lines []string
	account := d.Account()
	if attempted := account.Precise + account.Weak + account.Unattributed; attempted > 0 {
		lines = append(lines, d.requestLines(true)...)
		lines = append(lines, d.requestLines(false)...)
		if account.Weak > 0 {
			lines = append(lines, fmt.Sprintf("%s: %d", trailerAuditIDWeak, account.Weak))
		}
		if account.Unattributed > 0 {
			lines = append(lines, fmt.Sprintf("%s: %d", trailerAuditIDUnattributed, account.Unattributed))
		}
		matched := "partial"
		if account.AllObservedMatched {
			matched = "all"
		}
		lines = append(lines, trailerAuditMatched+": "+matched)
	}
	if request := d.CommitRequest; request.UID != "" {
		lines = append(lines, fmt.Sprintf("%s: %s/%s %s", trailerCommitRequest, request.Namespace, request.Name,
			request.UID))
	}
	return strings.Join(lines, "\n")
}

// requestLines is the Audit-ID lines of the precise records, or the Audit-ID-Weak-Match lines of the
// weak ones, each named once, in the commit's order. An ID that is empty, or holds a line break, is
// left out.
func (d LiveCommitMessageData) requestLines(precise bool) []string {
	var lines []string
	seen := map[string]bool{}
	for _, resource := range d.Resources {
		for _, record := range resource.Requests {
			id := record.AuditID
			if id == "" || strings.ContainsAny(id, "\r\n") {
				continue
			}
			var line string
			switch {
			case precise && record.Precise():
				line = trailerAuditID + ": " + id
			case !precise && record.Linkage() == LinkageWeak:
				line = fmt.Sprintf("%s: %s (%s)", trailerAuditIDWeakMatch, id, record.Match)
			default:
				continue
			}
			if !seen[line] {
				seen[line] = true
				lines = append(lines, line)
			}
		}
	}
	return lines
}

// withTrailers is message followed by the trailer block after a blank line, or message alone when
// there is no block. The message is kept byte for byte as the commit's first part.
func withTrailers(message, trailers string) string {
	switch {
	case trailers == "":
		return message
	case strings.HasSuffix(message, "\n"):
		return message + "\n" + trailers
	default:
		return message + "\n\n" + trailers
	}
}
