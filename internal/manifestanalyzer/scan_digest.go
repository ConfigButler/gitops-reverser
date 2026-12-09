// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
)

// Digest names everything a store built from the scan reads from it: every field, file contents, the
// ignore patterns (the defaults and spec.ignoredFiles, in order) and the generator inputs registered
// with them (IgnoreMatcher.WithInputs) included. A cache of stores keyed by it cannot hand a folder the
// store of a scan that differed in any way: a changed pattern, an input a build stopped or started
// reading, or a chart found above the folder (RootChart), is a new key.
// TestFolderScanDigest_CoversEveryField fails when a field is added that the digest does not see, and
// TestIgnoreMatcherDigest_CoversEveryField when the matcher gains one.
func (s FolderScan) Digest() string {
	var patterns, inputs []string
	if s.Ignore != nil {
		patterns = s.Ignore.raw
		for p := range s.Ignore.inputs {
			inputs = append(inputs, p)
		}
		slices.Sort(inputs)
	}
	h := sha256.New()
	// Every type in a FolderScan encodes; an error here is a programming error the test above would
	// catch first, and an empty digest would only make the scan uncacheable.
	//nolint:musttag // the Go field names are the encoding: it is hashed, never read back
	if err := json.NewEncoder(h).Encode(struct {
		Scan            FolderScan
		IgnorePatterns  []string
		GeneratorInputs []string
	}{s, patterns, inputs}); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
