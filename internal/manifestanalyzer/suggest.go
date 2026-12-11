// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"
)

// Suggested spec.ignoredFiles lines: which of a folder's refused files a line clears without taking
// something from a build or from the operator. `manifest-analyzer new-target` writes them into the
// GitTarget it generates, and the repository scan reports them on each candidate.

// minFolderFiles is how many qualifying files a folder holds before it gets one line.
const minFolderFiles = 2

// SuggestedLine is one suggested spec.ignoredFiles line, with why.
type SuggestedLine struct {
	Line   string `json:"line"`
	Reason string `json:"reason"`
	// Folder says the line names a folder: it also matches files added there later.
	Folder bool `json:"folder,omitempty"`
}

// NotSuggested is a refused file that a line could clear and that gets none, with why.
type NotSuggested struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// FolderFile is one file of a folder, relative to it, and whether its ignore lines already leave it out.
type FolderFile struct {
	Path    string
	Ignored bool
}

// suggestibleReason is why a refused file's fix is a spec.ignoredFiles line, "" for a refusal
// whose fix is another.
func suggestibleReason(kind IssueKind) string {
	return map[string]string{
		string(IssueForeignFile):      "A file GitOps Reverser cannot manage",
		string(IssueForeignSymlink):   "A symbolic link, which GitOps Reverser never follows",
		string(IssueForeignSubmodule): "A Git submodule, which GitOps Reverser cannot manage",
		string(IssueNonKRM):           "YAML with no recognized role",
	}[string(kind)]
}

// SuggestIgnoredFiles proposes a line for each refused file whose fix is a line, and that nothing of the
// repository reads: readersOf names what reads a file of the folder, for a person. A folder whose every
// file qualifies gets one line. files are the folder's files. Never a manifest: a manifest's fate is the
// cluster's, and a file too large to read may hold some.
func SuggestIgnoredFiles(
	refusals []AcceptanceIssue, files []FolderFile, readersOf func(p string) []string,
) ([]SuggestedLine, []NotSuggested) {
	reasons, notSuggested := suggestionReasons(refusals, readersOf)
	var lines []SuggestedLine
	covered := map[string]bool{}
	for _, dir := range wholeFolders(files, reasons) {
		lines = append(lines, SuggestedLine{Line: "/" + dir + "/", Folder: true,
			Reason: "A folder of files GitOps Reverser cannot manage; no reader was found in the analyzed repository"})
		for p := range reasons {
			if pathWithin(p, dir) {
				covered[p] = true
			}
		}
	}
	for p, reason := range reasons {
		if reason != "" && !covered[p] {
			lines = append(lines, SuggestedLine{Line: "/" + p, Reason: reason})
		}
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].Line < lines[j].Line })
	return lines, notSuggested
}

// suggestionReasons are the refused files a line could clear, by path: the reason for a line, or ""
// for a file that gets none, which notSuggested then names with why.
func suggestionReasons(
	refusals []AcceptanceIssue, readersOf func(p string) []string,
) (map[string]string, []NotSuggested) {
	reasons := map[string]string{}
	var notSuggested []NotSuggested
	for _, r := range refusals {
		tooLarge := r.Kind == IssueFileTooLarge
		reason := suggestibleReason(r.Kind)
		if (reason == "" && !tooLarge) || r.Path == "" || !strings.Contains(r.Message, IgnoredFilesField) {
			continue
		}
		if _, done := reasons[r.Path]; done {
			continue
		}
		reasons[r.Path] = ""
		leaveOut := func(why string) { notSuggested = append(notSuggested, NotSuggested{Path: r.Path, Reason: why}) }
		readers := readersOf(r.Path)
		switch {
		case len(readers) > 0:
			leaveOut(fmt.Sprintf("read by %s: ignored, it would fail that reader", strings.Join(readers, "; ")))
		case tooLarge:
			leaveOut("too large to read, so it may hold manifests: name it by hand when it holds none")
		case !exactLine(r.Path):
			leaveOut("no anchored line names this path exactly; name it by hand")
		default:
			reasons[r.Path] = reason + "; no reader was found in the analyzed repository"
		}
	}
	return reasons, notSuggested
}

// lineSpecial are the characters an ignore line reads as a pattern, and a trailing space it trims.
const lineSpecial = "*?[]\\!#"

// exactLine reports whether "/"+p is a line that names p alone.
func exactLine(p string) bool {
	return !strings.ContainsAny(p, lineSpecial) && strings.TrimSpace(p) == p && !strings.ContainsAny(p, "\r\n")
}

// wholeFolders are the topmost folders below the folder's root that hold at least two qualifying
// files and nothing else but files already ignored.
func wholeFolders(files []FolderFile, reasons map[string]string) []string {
	candidates := map[string]struct{}{}
	for p, reason := range reasons {
		if reason == "" {
			continue
		}
		for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
			candidates[dir] = struct{}{}
		}
	}
	var top []string
	for _, dir := range sortedKeysOf(candidates) {
		if slices.ContainsFunc(top, func(above string) bool { return pathWithin(dir, above) }) {
			continue
		}
		if folderQualifies(dir, files, reasons) {
			top = append(top, dir)
		}
	}
	return top
}

// folderQualifies reports a folder whose every file is a qualifying refusal or already ignored, with
// at least minFolderFiles of the first.
func folderQualifies(dir string, files []FolderFile, reasons map[string]string) bool {
	if !exactLine(dir) {
		return false
	}
	n := 0
	for _, f := range files {
		if !pathWithin(f.Path, dir) {
			continue
		}
		switch {
		case reasons[f.Path] != "":
			n++
		case f.Ignored:
		default:
			return false
		}
	}
	return n >= minFolderFiles
}

// LeftOut names what leaves a file of a folder, at rel, out of its scan: an ignore line that ignores it
// or a folder above it, or "" for a file the scan reads. A generator input is read by its path, whatever
// a line says. It is the writer's rule (scanLeavesOut in internal/git).
func LeftOut(rel string, ignore *IgnoreMatcher) string {
	if ignore.IsInput(rel) {
		return ""
	}
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		if ClassifyEntry(dir, namedEntry{name: parts[i-1], dir: true}, ignore) == RoleSkipDir {
			if by := ignore.Describe(dir, true); by != "" {
				return by
			}
			return "the folder rule"
		}
	}
	if ClassifyEntry(rel, namedEntry{name: path.Base(rel)}, ignore) == RoleIgnored {
		return ignore.Describe(rel, false)
	}
	return ""
}

// namedEntry is a file or folder as a directory entry, for ClassifyEntry.
type namedEntry struct {
	name string
	dir  bool
}

func (e namedEntry) Name() string { return e.name }
func (e namedEntry) IsDir() bool  { return e.dir }
func (e namedEntry) Type() fs.FileMode {
	if e.dir {
		return fs.ModeDir
	}
	return 0
}
func (e namedEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

// ReadsLeftOut is the error of a build that reads a file its folder's ignore lines leave out.
func ReadsLeftOut(file, by string) error {
	return fmt.Errorf("it reads %s, which %s excludes: an ignored file is never read", file, by)
}

// suggestFor fills a refused candidate's suggested lines, and checks the candidate again with them after
// the lines it was scanned with. gate is the candidate's acceptance gate.
func suggestFor(
	ctx context.Context, fsys fs.FS, c *RepoCandidate, graph RepoGraph, issues []AcceptanceIssue,
	lines []string, gate func(ctx context.Context, lines []string) Acceptance,
) {
	c.SuggestedIgnoredFiles, c.NotSuggested = SuggestIgnoredFiles(issues, folderFiles(fsys, c.Path, lines, graph),
		func(p string) []string { return graph.ReadersOf(repoPath(c.Path, p)) })
	if len(c.SuggestedIgnoredFiles) == 0 {
		return
	}
	with := append([]string(nil), lines...)
	for _, l := range c.SuggestedIgnoredFiles {
		with = append(with, l.Line)
	}
	c.AcceptedWithSuggestions = gate(ctx, with).Accepted
}

// folderFiles lists every file of the folder at dir, each with whether its ignore lines leave it out.
func folderFiles(fsys fs.FS, dir string, lines []string, graph RepoGraph) []FolderFile {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		return nil
	}
	ignore := ignoreOf(lines, dir, graph)
	var out []FolderFile
	_ = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil //nolint:nilerr // a folder that cannot be listed adds no file
		case d.IsDir() && d.Name() == gitDirName:
			return fs.SkipDir
		case !d.IsDir():
			out = append(out, FolderFile{Path: p, Ignored: LeftOut(p, ignore) != ""})
		}
		return nil
	})
	return out
}

// ignoreOf is the matcher of the folder at dir under lines, with the generator inputs of its builds,
// which no line matches. A build whose kustomization the lines leave out is none of the folder's, so its
// inputs stay what the lines make them, as the writer has it (treeView.generatorInputs).
func ignoreOf(lines []string, dir string, graph RepoGraph) *IgnoreMatcher {
	ignore, _ := ParseIgnorePatterns(lines)
	var inputs []string
	for _, build := range graph.FolderBuilds(dir) {
		if rel, ok := relativeWithin(repoPath(build, "kustomization.yaml"), dir); ok && LeftOut(rel, ignore) != "" {
			continue
		}
		for _, in := range graph.GeneratorInputs(build) {
			if rel, ok := relativeWithin(in.File, dir); ok {
				inputs = append(inputs, rel)
			}
		}
	}
	return ignore.WithInputs(inputs)
}

// relativeWithin is a slash path from the repository root as a path from the folder at dir, and false for
// one outside it.
func relativeWithin(p, dir string) (string, bool) {
	if dir == "" || dir == "." {
		return p, true
	}
	return strings.CutPrefix(p, dir+"/")
}
