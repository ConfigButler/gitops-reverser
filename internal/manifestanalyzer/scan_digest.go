// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Digest names everything a store built from the scan reads from it: every field, file contents and
// the ignore patterns (the defaults and spec.ignoredFiles, in order) included. A cache of stores
// keyed by it cannot hand a folder the store of a scan that differed in any way: a changed pattern,
// or a chart found above the folder (RootChart), is a new key. TestFolderScanDigest_CoversEveryField
// fails when a field is added that the digest does not see.
func (s FolderScan) Digest() string {
	var patterns []string
	if s.Ignore != nil {
		patterns = s.Ignore.raw
	}
	h := sha256.New()
	// Every type in a FolderScan encodes; an error here is a programming error the test above would
	// catch first, and an empty digest would only make the scan uncacheable.
	//nolint:musttag // the Go field names are the encoding: it is hashed, never read back
	if err := json.NewEncoder(h).Encode(struct {
		Scan           FolderScan
		IgnorePatterns []string
	}{s, patterns}); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
