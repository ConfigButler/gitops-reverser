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
//
// The keys follow the strengths of RequestStrength: Audit-ID-<Strength> lists a strength's audit IDs
// with the match that linked each, and Audit-<Strength>-Count counts its records; the records no
// request was linked to are counted as unattributed.

const (
	// trailerAuditIDStrong names one request a strong match links to an object the commit writes, with
	// the match: "<audit ID> (<match>)".
	trailerAuditIDStrong = "Audit-ID-Strong"
	// trailerAuditIDWeak names one request a weak match links to an object the commit writes, with
	// the match: "<audit ID> (<match>)".
	trailerAuditIDWeak = "Audit-ID-Weak"
	// trailerAuditStrongCount counts the records linked by a strong match.
	trailerAuditStrongCount = "Audit-Strong-Count"
	// trailerAuditWeakCount counts the records linked by a weak match.
	trailerAuditWeakCount = "Audit-Weak-Count"
	// trailerAuditUnattributedCount counts the records attribution found no request for.
	trailerAuditUnattributedCount = "Audit-Unattributed-Count"
	// trailerCommitRequest names the save attached to the commit's window, with a message or not.
	trailerCommitRequest = "Commit-Request"
	// trailerChange names the change the commit belongs to: the change key its writes carried.
	trailerChange = "Change"
)

// CommitAccount is the count of a commit's records by the strength of their match. It is derived from the records every
// time (LiveCommitMessageData.Account), so a template's own rendering and the default block cannot
// disagree.
type CommitAccount struct {
	// Observed is every record: the request and resource associations the window observed for the
	// objects the commit writes.
	Observed int
	// Strong is the records linked by a strong match.
	Strong int
	// Weak is the records linked by a weak match.
	Weak int
	// Unattributed is the records attribution found no request for.
	Unattributed int
	// AllObservedStrong is true when attribution is on and every record is strong. It says nothing
	// about requests the reverser never observed.
	AllObservedStrong bool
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
			switch {
			case record.Match == MatchNotAttempted:
				continue
			case record.Strength() == StrengthStrong:
				account.Strong++
			case record.Strength() == StrengthWeak:
				account.Weak++
			default:
				account.Unattributed++
			}
			attempted = true
		}
	}
	account.AllObservedStrong = attempted && account.Observed > 0 && account.Strong == account.Observed
	return account
}

// Trailers is the commit's trailer block, in the form git interpret-trailers reads, without a final
// newline, or empty when there is nothing to say:
//
//   - an Audit-ID-Strong line for each distinct audit ID and match of a strong record, in the commit's
//     resource order and arrival order within a resource, then an Audit-ID-Weak line for each of a
//     weak one: "<audit ID> (<match>)". The match is one word of a fixed set, so the ID is everything
//     before the line's last " (", whatever it contains; one ID linked by two matches has two lines;
//   - Audit-Strong-Count, Audit-Weak-Count and Audit-Unattributed-Count, record counts, each left out
//     when it is zero. A block with any Audit-* line has at least one of them, so a missing one is
//     zero, not a count that was not taken;
//   - Change, the commit's change key, when its writes carried one;
//   - Commit-Request, when a save is attached, whether or not it set the message.
//
// With attribution off, or no record at all, there is no Audit-* line: nothing was attempted. No
// line is capped: the window's retained-byte budget bounds how many records it holds.
//
// An audit ID arrives in an HTTP header, which cannot hold a line break, so a client-chosen one
// cannot add a line of its own; one that somehow does is left out rather than written.
func (d LiveCommitMessageData) Trailers() string {
	var lines []string
	account := d.Account()
	lines = append(lines, d.requestLines(StrengthStrong, trailerAuditIDStrong)...)
	lines = append(lines, d.requestLines(StrengthWeak, trailerAuditIDWeak)...)
	for _, count := range []struct {
		key   string
		value int
	}{
		{trailerAuditStrongCount, account.Strong},
		{trailerAuditWeakCount, account.Weak},
		{trailerAuditUnattributedCount, account.Unattributed},
	} {
		if count.value > 0 {
			lines = append(lines, fmt.Sprintf("%s: %d", count.key, count.value))
		}
	}
	// A key is a DNS label (ValidChangeKey), so it cannot add a line of its own either.
	if d.ChangeKey != "" && ValidChangeKey(d.ChangeKey) {
		lines = append(lines, fmt.Sprintf("%s: %s", trailerChange, d.ChangeKey))
	}
	if request := d.CommitRequest; request.UID != "" {
		lines = append(lines, fmt.Sprintf("%s: %s/%s %s", trailerCommitRequest, request.Namespace, request.Name,
			request.UID))
	}
	return strings.Join(lines, "\n")
}

// requestLines is the lines under key of the records of one strength, "<audit ID> (<match>)", each
// named once, in the commit's order. An ID that is empty, or holds a line break, is left out.
func (d LiveCommitMessageData) requestLines(strength RequestStrength, key string) []string {
	var lines []string
	seen := map[string]bool{}
	for _, resource := range d.Resources {
		for _, record := range resource.Requests {
			id := record.AuditID
			if record.Strength() != strength || id == "" || strings.ContainsAny(id, "\r\n") {
				continue
			}
			line := fmt.Sprintf("%s: %s (%s)", key, id, record.Match)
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
