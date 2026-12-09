// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boundarySecret is what a file outside the folder holds: no scan may read it.
const boundarySecret = "SECRET-OUTSIDE-THE-FOLDER"

// BoundaryCase is a folder whose configMapGenerator reads one input the walk does not read, because
// a pattern hides it or a link stands in its way.
type boundaryCase struct {
	// input is the entry's files: item.
	input string
	// ignored is the GitTarget's spec.ignoredFiles.
	ignored []string
	// seed lays the input out in the folder at root; outside is a folder beside it.
	seed func(t *testing.T, root, outside string)
	// foreign is what the scan refuses; empty for a folder it accepts.
	foreign []ForeignEntry
}

// boundaryCases are the inputs the scan reads only inside the folder: a regular file under an
// ignored folder is read; a link at the input or at a folder above it, which could lead out of the
// folder, is refused as the link it is, and so is an input that is no regular file.
func boundaryCases() map[string]boundaryCase {
	return map[string]boundaryCase{
		"a regular input under an ignored folder is read": {
			input: "docs/guide.md", ignored: []string{"docs/"},
			seed: func(t *testing.T, root, _ string) {
				writeBoundaryFile(t, filepath.Join(root, "docs", "guide.md"), "# Guide\n")
			},
		},
		"a linked input is refused, though *.md hides it": {
			input: "guide.md",
			seed: func(t *testing.T, root, outside string) {
				require.NoError(t, os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(root, "guide.md")))
			},
			foreign: []ForeignEntry{{Path: "guide.md", Kind: ForeignSymlink}},
		},
		"an input under a linked folder an entry ignores is refused as the folder": {
			input: "docs/guide.md", ignored: []string{"docs"},
			seed: func(t *testing.T, root, outside string) {
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "docs")))
			},
			foreign: []ForeignEntry{{Path: "docs", Kind: ForeignSymlink}},
		},
		"an input under a linked folder is refused once": {
			input: "docs/guide.md",
			seed: func(t *testing.T, root, outside string) {
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "docs")))
			},
			foreign: []ForeignEntry{{Path: "docs", Kind: ForeignSymlink}},
		},
	}
}

// seedBoundaryCase writes the folder of a case: its kustomization, and the input as the case lays it
// out, with a secret beside it outside the folder. It returns the folder.
func seedBoundaryCase(t *testing.T, tc boundaryCase) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "app")
	outside := t.TempDir()
	writeBoundaryFile(t, filepath.Join(outside, "secret.md"), boundarySecret+"\n")
	writeBoundaryFile(t, filepath.Join(outside, "guide.md"), boundarySecret+"\n")
	writeBoundaryFile(t, filepath.Join(root, "kustomization.yaml"), "configMapGenerator:\n- name: site\n"+
		"  files: ["+tc.input+"]\ngeneratorOptions:\n  disableNameSuffixHash: true\n")
	tc.seed(t, root, outside)
	return root
}

func writeBoundaryFile(t *testing.T, p, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
}

// assertBoundary holds a scan of a case's folder to the case: what it refuses, whether the folder is
// accepted, and that nothing outside the folder was read.
func assertBoundary(t *testing.T, tc boundaryCase, scan FolderScan) {
	t.Helper()
	assert.Equal(t, tc.foreign, scan.Foreign)
	for _, f := range scan.RenderFiles() {
		assert.NotContains(t, string(f.Content), boundarySecret, "%s was read through a link", f.Path)
	}
	store := BuildStoreFromScan(context.Background(), scan, nil, WriterAllowlist())
	assert.Equal(t, len(tc.foreign) == 0, AcceptStructureOnly(store).Accepted)
}

func TestCollectFiles_AGeneratorInputIsReadOnlyInsideTheFolder(t *testing.T) {
	for name, tc := range boundaryCases() {
		t.Run(name, func(t *testing.T) {
			root := seedBoundaryCase(t, tc)
			assertBoundary(t, tc, collectFilesIgnoring(os.DirFS(root), tc.ignored))
		})
	}
}

// An input that is no regular file is refused before it is opened: reading a named pipe would wait
// for a writer that never comes.
func TestCollectFiles_AGeneratorInputThatIsAPipeIsNeverOpened(t *testing.T) {
	tc := boundaryCase{
		input: "pipe.md",
		seed: func(t *testing.T, root, _ string) {
			if err := syscall.Mkfifo(filepath.Join(root, "pipe.md"), 0o600); err != nil {
				t.Skipf("no named pipes here: %v", err)
			}
		},
		foreign: []ForeignEntry{{Path: "pipe.md", Kind: ForeignFile}},
	}
	root := seedBoundaryCase(t, tc)
	assertBoundary(t, tc, collectFilesIgnoring(os.DirFS(root), tc.ignored))
}

// A folder on the way that the scan may enter but not list hides whether the input is a link out of
// the folder, so the input is refused as that folder and never opened.
func TestCollectFiles_AGeneratorInputUnderAFolderThatCannotBeListedIsNeverOpened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists every folder")
	}
	tc := boundaryCase{
		input: "docs/guide.md", ignored: []string{"docs/"},
		seed: func(t *testing.T, root, outside string) {
			docs := filepath.Join(root, "docs")
			require.NoError(t, os.Mkdir(docs, 0o750))
			require.NoError(t, os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(docs, "guide.md")))
			require.NoError(t, os.Chmod(docs, 0o100)) // enter, but not list
			t.Cleanup(func() { _ = os.Chmod(docs, 0o750) })
		},
		foreign: []ForeignEntry{{Path: "docs", Kind: ForeignUnlisted}},
	}
	root := seedBoundaryCase(t, tc)
	scan := collectFilesIgnoring(os.DirFS(root), tc.ignored)
	assertBoundary(t, tc, scan)
	assert.Empty(t, scan.InputFiles, "the input is not read")
}
