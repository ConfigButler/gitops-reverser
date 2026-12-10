// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/pkg/manifestanalyzer"
)

const settingsYAML = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: web\n"

// scanTree writes a repository and scans it, returning its candidates by path.
func scanTree(
	t *testing.T, files map[string]string, opts ...manifestanalyzer.RepoOption,
) map[string]manifestanalyzer.Candidate {
	t.Helper()
	root := t.TempDir()
	for p, content := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	report, err := manifestanalyzer.ScanRepo(t.Context(), root, opts...)
	require.NoError(t, err)
	out := map[string]manifestanalyzer.Candidate{}
	for _, c := range report.Status.Candidates {
		out[c.Path] = c
	}
	return out
}

func linesOf(c manifestanalyzer.Candidate) []string {
	var out []string
	for _, l := range c.SuggestedIgnoredFiles {
		out = append(out, l.Line)
	}
	return out
}

// A folder a team wants to adopt holds a script, a folder of images, and a file its build needs. The
// script and the images get a line each, the build's file gets none, and the report says the lines are
// enough. Scanned with them, the folder is accepted.
func TestScanRepo_SuggestsTheLinesThatLetAFolderBeAdopted(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"apps/web/settings.yaml":     settingsYAML,
		"apps/web/deploy.sh":         "#!/bin/sh\n",
		"apps/web/images/logo.png":   "png",
		"apps/web/images/banner.png": "png",
		"apps/api/settings.yaml":     strings.ReplaceAll(settingsYAML, "web", "api"),
	}
	web := scanTree(t, files)["apps/web"]
	assert.False(t, web.AcceptedByOperator)
	assert.Equal(t, []string{"/deploy.sh", "/images/"}, linesOf(web), "relative to the candidate, one per whole folder")
	assert.True(t, web.SuggestedIgnoredFiles[1].Folder)
	assert.Empty(t, web.NotSuggested)
	assert.True(t, web.AcceptedWithSuggestions)

	again := scanTree(t, files, manifestanalyzer.WithIgnoredFiles(linesOf(web)...))
	assert.True(t, again["apps/web"].AcceptedByOperator, "%v", again["apps/web"].RefusalReasons)
	assert.Empty(t, again["apps/web"].SuggestedIgnoredFiles, "nothing is left to suggest")
	assert.False(t, again["apps/web"].AcceptedWithSuggestions, "and no suggestion to accept it with")
	assert.True(t, again["apps/api"].AcceptedByOperator, "lines that match nothing change nothing")
}

// Suggestions come after the lines the team has: what those leave is what is suggested.
func TestScanRepo_SuggestionsComeAfterTheGivenLines(t *testing.T) {
	t.Parallel()
	web := scanTree(t, map[string]string{
		"apps/web/settings.yaml": settingsYAML, "apps/web/deploy.sh": "#!/bin/sh\n", "apps/web/notes.txt": "x",
	}, manifestanalyzer.WithIgnoredFiles("*.sh"))["apps/web"]
	assert.False(t, web.AcceptedByOperator)
	require.Len(t, web.RefusalReasons, 1)
	assert.Equal(t, "apps/web/notes.txt", web.RefusalReasons[0].Path)
	assert.Equal(t, []string{"/notes.txt"}, linesOf(web))
	assert.True(t, web.AcceptedWithSuggestions)
}

// An overlay holds a stray file beside a patch its build reads, and its base holds a stray file too. The
// base's is no business of a GitTarget on the overlay. A line that ignores the patch fails the build, as
// it fails the operator's.
func TestScanRepo_AnOverlayIsCheckedWithItsOwnLines(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"base/kustomization.yaml":          "resources: [settings.yaml]\n",
		"base/settings.yaml":               settingsYAML,
		"base/notes.txt":                   "x",
		"overlays/prod/kustomization.yaml": "resources: [../../base]\npatches:\n- path: size.yaml\n",
		"overlays/prod/size.yaml":          settingsYAML + "data:\n  size: large\n",
		"overlays/prod/notes.txt":          "x",
	}
	prod := scanTree(t, files)["overlays/prod"]
	assert.Equal(t, manifestanalyzer.LayoutKustomizeOverlay, prod.Layout)
	assert.Equal(t, []string{"/notes.txt"}, linesOf(prod))
	assert.True(t, prod.AcceptedWithSuggestions)

	prod = scanTree(t, files, manifestanalyzer.WithIgnoredFiles("/notes.txt"))["overlays/prod"]
	assert.True(t, prod.AcceptedByOperator, "%v", prod.RefusalReasons)

	prod = scanTree(t, files, manifestanalyzer.WithIgnoredFiles("/notes.txt", "/size.yaml"))["overlays/prod"]
	require.False(t, prod.AcceptedByOperator, "the build reads size.yaml")
	assert.Equal(t, manifestanalyzer.IssueUnsupportedKustomize, prod.RefusalReasons[0].Code)
	assert.Contains(t, prod.RefusalReasons[0].Detail, "render-failed")
	assert.False(t, prod.AcceptedWithSuggestions)
}

// A refused file that something reads, or that may hold manifests, gets no line, and the report says why.
func TestScanRepo_SaysWhyAFileGetsNoLine(t *testing.T) {
	t.Parallel()
	web := scanTree(t, map[string]string{
		"apps/web/settings.yaml": settingsYAML,
		"apps/web/what?.txt":     "x",
		"apps/web/bundle.yaml":   "# " + strings.Repeat("x", 10<<20) + "\n" + settingsYAML,
	})["apps/web"]
	codes := map[string]manifestanalyzer.IssueKind{}
	for _, r := range web.RefusalReasons {
		codes[r.Path] = r.Code
	}
	assert.Equal(t, map[string]manifestanalyzer.IssueKind{
		"apps/web/bundle.yaml": manifestanalyzer.IssueFileTooLarge,
		"apps/web/what?.txt":   manifestanalyzer.IssueForeignFile,
	}, codes, "a file too large to read is told apart from a stray one")
	assert.Empty(t, web.SuggestedIgnoredFiles)
	assert.False(t, web.AcceptedWithSuggestions)
	reasons := map[string]string{}
	for _, n := range web.NotSuggested {
		reasons[n.Path] = n.Reason
	}
	assert.Contains(t, reasons["bundle.yaml"], "may hold manifests")
	assert.Contains(t, reasons["what?.txt"], "names this path exactly")
}

// A line the GitTarget schema refuses refuses every candidate, and the refusal names the field and not a
// file of the repository.
func TestScanRepo_ALineThatHidesEveryManifestRefusesTheFolder(t *testing.T) {
	t.Parallel()
	web := scanTree(t, map[string]string{"apps/web/settings.yaml": settingsYAML},
		manifestanalyzer.WithIgnoredFiles("*"))["apps/web"]
	require.NotEmpty(t, web.RefusalReasons)
	assert.Equal(t, manifestanalyzer.IssueIgnoreShadowsManaged, web.RefusalReasons[0].Code)
	assert.Equal(t, "spec.ignoredFiles", web.RefusalReasons[0].Path)
	assert.Equal(t, manifestanalyzer.ActorPlatformOperator, web.RefusalReasons[0].Actor)
}
