// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"slices"
	"strings"
)

// A commit's trailers are its account: which API requests it carries, and which save gave it its
// message. They are template data (LiveCommitMessageData.Trailers), so a GitTarget decides through
// its templates whether and where they appear; the default templates end with them. Nothing the
// worker decides reads them back. See docs/design/commit-trailers-and-watched-saves.md.

const (
	// trailerAuditID names one API request whose effect the commit carries.
	trailerAuditID = "Audit-ID"
	// trailerAuditIDOmitted counts the Audit-ID lines left out past the cap.
	trailerAuditIDOmitted = "Audit-ID-Omitted"
	// trailerCommitRequest names the save that gave the commit its message.
	trailerCommitRequest = "Commit-Request"
	// maxAuditIDTrailers caps the Audit-ID lines, so an apply of a thousand objects does not write a
	// thousand-line message. The per-resource template field is never capped.
	maxAuditIDTrailers = 100
)

// commitTrailers is the trailer block for a commit of resources, in the form git interpret-trailers
// reads: an Audit-ID line per request, in the order of the resources and, within one, of its writes,
// each named once; then the Commit-Request line when a save gave the message. It is empty when there
// is nothing to say, and ends without a newline.
//
// An audit ID arrives in an HTTP header, which cannot hold a line break, so a client-chosen one
// cannot add a line of its own; one that somehow does is left out rather than written.
func commitTrailers(resources []ResourceRef, request CommitRequestRef) string {
	var lines []string
	seen := map[string]bool{}
	omitted := 0
	for _, resource := range resources {
		for _, id := range resource.AuditIDs {
			if id == "" || strings.ContainsAny(id, "\r\n") || seen[id] {
				continue
			}
			seen[id] = true
			if len(seen) > maxAuditIDTrailers {
				omitted++
				continue
			}
			lines = append(lines, trailerAuditID+": "+id)
		}
	}
	if omitted > 0 {
		lines = append(lines, fmt.Sprintf("%s: %d", trailerAuditIDOmitted, omitted))
	}
	if request.UID != "" {
		lines = append(lines, fmt.Sprintf("%s: %s/%s %s", trailerCommitRequest, request.Namespace, request.Name,
			request.UID))
	}
	return strings.Join(lines, "\n")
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

// mergeAuditIDs is earlier followed by the IDs of later it does not hold yet, in order.
func mergeAuditIDs(earlier, later []string) []string {
	if len(later) == 0 {
		return earlier
	}
	merged := slices.Clone(earlier)
	for _, id := range later {
		if !slices.Contains(merged, id) {
			merged = append(merged, id)
		}
	}
	return merged
}
