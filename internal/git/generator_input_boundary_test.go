// SPDX-License-Identifier: Apache-2.0

package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// boundarySecret is what a file outside the folder holds: no scan may read it.
const boundarySecret = "SECRET-OUTSIDE-THE-FOLDER"

// The writer's scan and the onboarding scan (manifestanalyzer.TestCollectFiles_AGeneratorInputIsRead
// OnlyInsideTheFolder) give one verdict on a generator input behind a link: a regular input under an
// ignored folder is read, and a link at the input or at a folder above it refuses the folder, naming
// the link. The writer's tree holds a link as a link, so it never reads through one.
func TestScanRenderScope_AGeneratorInputIsReadOnlyInsideTheFolder(t *testing.T) {
	cases := map[string]struct {
		input   string
		ignored []string
		seed    func(t *testing.T, root, outside string)
		foreign []manifestanalyzer.ForeignEntry
	}{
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
			foreign: []manifestanalyzer.ForeignEntry{{Path: "guide.md", Kind: manifestanalyzer.ForeignSymlink}},
		},
		"an input under a linked folder an entry ignores is refused as the folder": {
			input: "docs/guide.md", ignored: []string{"docs"},
			seed: func(t *testing.T, root, outside string) {
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "docs")))
			},
			foreign: []manifestanalyzer.ForeignEntry{{Path: "docs", Kind: manifestanalyzer.ForeignSymlink}},
		},
		"an input under a linked folder is refused once": {
			input: "docs/guide.md",
			seed: func(t *testing.T, root, outside string) {
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "docs")))
			},
			foreign: []manifestanalyzer.ForeignEntry{{Path: "docs", Kind: manifestanalyzer.ForeignSymlink}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tree := t.TempDir()
			outside := t.TempDir()
			writeBoundaryFile(t, filepath.Join(outside, "secret.md"), boundarySecret+"\n")
			writeBoundaryFile(t, filepath.Join(outside, "guide.md"), boundarySecret+"\n")
			root := filepath.Join(tree, "app")
			writeBoundaryFile(t, filepath.Join(root, "kustomization.yaml"), "configMapGenerator:\n- name: site\n"+
				"  files: ["+tc.input+"]\ngeneratorOptions:\n  disableNameSuffixHash: true\n")
			tc.seed(t, root, outside)

			scoped, err := scanRenderScope(viewOfDir(t, tree), "app", tc.ignored)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.foreign, scoped.scan.Foreign)
			for _, f := range scoped.scan.RenderFiles() {
				assert.NotContains(t, string(f.Content), boundarySecret, "%s was read through a link", f.Path)
			}
			batch := newWriteBatch(t.Context(), newContentWriter(types.SensitiveResourcePolicy{}), nil, scoped,
				batchTarget{})
			if len(tc.foreign) == 0 {
				assert.NoError(t, batch.refusal())
			} else {
				assert.Error(t, batch.refusal())
			}
		})
	}
}

func writeBoundaryFile(t *testing.T, p, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
}
