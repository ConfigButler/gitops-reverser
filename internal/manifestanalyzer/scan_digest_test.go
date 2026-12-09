// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"reflect"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// digestSamples are two different values for every field type of a FolderScan, each changing what a
// store built from the scan would see. A field of a type without samples fails
// TestFolderScanDigest_CoversEveryField: adding a field to FolderScan means saying here how it
// differs, and the test then proves the digest sees the difference.
func digestSamples() map[reflect.Type][2]any {
	matcher := func(patterns ...string) *IgnoreMatcher {
		m, _ := ParseIgnorePatterns(patterns)
		return m
	}
	return map[reflect.Type][2]any{
		reflect.TypeFor[[]manifestedit.FileContent](): {
			[]manifestedit.FileContent{{Path: "cm.yaml", Content: []byte("a: 1\n")}},
			[]manifestedit.FileContent{{Path: "cm.yaml", Content: []byte("a: 2\n")}},
		},
		reflect.TypeFor[[]ChartScan](): {
			[]ChartScan{{Dir: "chart", Name: "shop", Version: "0.1.0"}},
			[]ChartScan{{Dir: "chart", Name: "shop", Version: "0.2.0"}},
		},
		reflect.TypeFor[bool]():     {false, true},
		reflect.TypeFor[[]string](): {[]string{"LICENSE"}, []string{"NOTICE"}},
		reflect.TypeFor[[]ForeignEntry](): {
			[]ForeignEntry{{Path: "deploy.sh", Kind: ForeignFile}},
			[]ForeignEntry{{Path: "deploy.sh", Kind: ForeignSymlink}},
		},
		// Two matchers that differ only in their patterns: what is ignored changes the store.
		reflect.TypeFor[*IgnoreMatcher](): {matcher("scripts/"), matcher("scripts/", "notes.yaml")},
		reflect.TypeFor[[]AcceptanceIssue](): {
			[]AcceptanceIssue{{Kind: IssueIgnoreShadowsManaged, Message: "a"}},
			[]AcceptanceIssue{{Kind: IssueIgnoreShadowsManaged, Message: "b"}},
		},
		reflect.TypeFor[[]manifestedit.Diagnostic](): {
			[]manifestedit.Diagnostic{{Path: "a.yaml", Message: "a"}},
			[]manifestedit.Diagnostic{{Path: "a.yaml", Message: "b"}},
		},
	}
}

// TestFolderScanDigest_CoversEveryField: the writer caches a folder's store by the digest of the
// scan it is built from, so a scan that differs in any field must have another digest, or a folder
// is handed the verdict of a scan it no longer has (a changed spec.ignoredFiles kept its refusal; a
// chart found above the folder did not refuse it). Each field is set to two values in turn.
func TestFolderScanDigest_CoversEveryField(t *testing.T) {
	samples := digestSamples()
	typ := reflect.TypeFor[FolderScan]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		pair, ok := samples[field.Type]
		if !ok {
			t.Errorf("FolderScan.%s (%s) has no digest samples: add two values to digestSamples",
				field.Name, field.Type)
			continue
		}
		var a, b FolderScan
		reflect.ValueOf(&a).Elem().Field(i).Set(reflect.ValueOf(pair[0]))
		reflect.ValueOf(&b).Elem().Field(i).Set(reflect.ValueOf(pair[1]))
		if a.Digest() == "" || a.Digest() == b.Digest() {
			t.Errorf("FolderScan.Digest does not see a change of %s", field.Name)
		}
	}
}

// TestIgnoreMatcherDigest_CoversEveryField: the matcher's state changes what a store sees, but its
// fields are unexported and encode to nothing, so Digest reads them one by one. A matcher that
// differs only in its generator inputs is another key: with a build's input taken back, a pattern
// matches the file again, and the folder is refused. A field added to the matcher fails here until
// Digest reads it and the list below names it.
func TestIgnoreMatcherDigest_CoversEveryField(t *testing.T) {
	// patterns and defaults follow from raw: ParseIgnorePatterns builds all three from one list.
	read := []string{"patterns", "raw", "defaults", "inputs"}
	typ := reflect.TypeFor[IgnoreMatcher]()
	for i := range typ.NumField() {
		if name := typ.Field(i).Name; !slices.Contains(read, name) {
			t.Errorf("IgnoreMatcher.%s: make FolderScan.Digest read it, then list it here", name)
		}
	}

	m, _ := ParseIgnorePatterns(nil)
	without := FolderScan{Ignore: m}.Digest()
	with := FolderScan{Ignore: m.WithInputs([]string{"guide.md"})}.Digest()
	other := FolderScan{Ignore: m.WithInputs([]string{"notes.md"})}.Digest()
	if without == with || with == other {
		t.Errorf("FolderScan.Digest does not see the generator inputs: %s, %s, %s", without, with, other)
	}
	both := FolderScan{Ignore: m.WithInputs([]string{"a.md", "b.md"})}.Digest()
	if again := (FolderScan{Ignore: m.WithInputs([]string{"b.md", "a.md"})}.Digest()); both != again {
		t.Errorf("the order the inputs were registered in changed the digest")
	}
}

// TestFolderScanDigest_SameScanSameDigest: the digest is a cache key, so the same scan gives the same
// one every time.
func TestFolderScanDigest_SameScanSameDigest(t *testing.T) {
	fsys := fstest.MapFS{
		"cm.yaml":           {Data: []byte(deployYAML)},
		"scripts/deploy.sh": {Data: []byte("#!/bin/sh\n")},
	}
	first := collectFilesIgnoring(fsys, []string{"scripts/"}).Digest()
	if second := collectFilesIgnoring(fsys, []string{"scripts/"}).Digest(); first != second {
		t.Fatalf("two scans of one folder have two digests: %s, %s", first, second)
	}
}
