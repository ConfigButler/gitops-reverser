// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"encoding/json"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// maxStatusBytes is what a CommitWindow's status may take when serialized: 512 KiB, a third of the
// API server's default request limit, less room for the object's metadata and spec.
const maxStatusBytes = 512*1024 - 16*1024

// fitStatus cuts status's lists until it serializes within maxStatusBytes: the requests of each
// object first, from the last object back, then the co-authors, from the last to join, then the
// objects themselves, from the last. The co-authors go before the objects: the commit's
// Co-authored-by lines keep them, and nothing else keeps the objects. The counts are left exact, and
// status.truncated says which lists were cut.
func fitStatus(status *v1alpha3.CommitWindowStatus) {
	size := statusSize(status)
	if size <= maxStatusBytes {
		return
	}
	truncated := v1alpha3.CommitWindowTruncation{}
	for i := len(status.Objects) - 1; i >= 0 && size > maxStatusBytes; i-- {
		if len(status.Objects[i].Requests) == 0 {
			continue
		}
		size -= jsonSize(status.Objects[i].Requests)
		status.Objects[i].Requests = nil
		truncated.Requests = true
	}
	for len(status.CoAuthors) > 0 && size > maxStatusBytes {
		last := len(status.CoAuthors) - 1
		size -= jsonSize(status.CoAuthors[last])
		status.CoAuthors = status.CoAuthors[:last]
		truncated.CoAuthors = true
	}
	for len(status.Objects) > 0 && size > maxStatusBytes {
		last := len(status.Objects) - 1
		size -= jsonSize(status.Objects[last])
		status.Objects = status.Objects[:last]
		truncated.Objects = true
	}
	status.Truncated = &truncated
	// The running size is an estimate: what each cut saves, give or take a separator. Cut further
	// should the result still not fit.
	for statusSize(status) > maxStatusBytes && (len(status.CoAuthors) > 0 || len(status.Objects) > 0) {
		if len(status.CoAuthors) > 0 {
			status.CoAuthors = status.CoAuthors[:len(status.CoAuthors)/2]
			truncated.CoAuthors = true
		} else {
			status.Objects = status.Objects[:len(status.Objects)/2]
			truncated.Objects = true
		}
		status.Truncated = &truncated
	}
}

// statusSize is status serialized, in bytes.
func statusSize(status *v1alpha3.CommitWindowStatus) int {
	return jsonSize(status)
}

// jsonSize is v serialized, in bytes; zero when it cannot be.
func jsonSize(v any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(raw)
}
