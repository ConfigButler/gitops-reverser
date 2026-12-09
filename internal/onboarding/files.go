// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"fmt"
	"io/fs"
	"path"
	"sort"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// FileAnswerKind is what the operator does with one file of the folder.
type FileAnswerKind string

const (
	// FileIgnored is a file an ignore line leaves alone: never read, never refused.
	FileIgnored FileAnswerKind = "ignored"
	// FileManifest is a file of managed manifests.
	FileManifest FileAnswerKind = "manifest"
	// FileBuildDirective is a kustomization file: read as build context, never written as a resource.
	FileBuildDirective FileAnswerKind = "build-directive"
	// FileOperatorFile is a file of the operator's own: README.md, .sops.yaml.
	FileOperatorFile FileAnswerKind = "operator-file"
	// FileGeneratorInput is a file a configMapGenerator reads. No ignore line matches one.
	FileGeneratorInput FileAnswerKind = "generator-input"
	// FileValuesFile is a values file a Helm release in the folder names: read-only context.
	FileValuesFile FileAnswerKind = "values-file"
	// FileChartFile is a file of a Helm chart: scanned, never managed, written or refused.
	FileChartFile FileAnswerKind = "chart-file"
	// FileObsolete is a leftover .gittargetignore: never read, and reported.
	FileObsolete FileAnswerKind = "obsolete-file"
	// FileRefused is a file the folder checks refuse: see FolderChecks for the fix.
	FileRefused FileAnswerKind = "refused"
)

// LineRef names one ignore line.
type LineRef struct {
	// Index is the line's position among every line the matcher reads, defaults first.
	Index   int    `json:"index"`
	Pattern string `json:"pattern"`
	// Source is "default", "spec.ignoredFiles[i]" or "--ignore".
	Source string `json:"source"`
}

// FileAnswer is one file's effective answer: ignored by which line, or read as what.
type FileAnswer struct {
	Path   string         `json:"path"`
	Answer FileAnswerKind `json:"answer"`
	// Line is the line that ignores the file, for FileIgnored. ViaFolder names the folder the line
	// matched, when the line ignores a folder above the file rather than the file.
	Line      *LineRef `json:"line,omitempty"`
	ViaFolder string   `json:"viaFolder,omitempty"`
	// Detail says more: how many documents a manifest file holds, or why a file is refused.
	Detail string `json:"detail,omitempty"`
}

// LineException is one file a line matches and does not decide, and why.
type LineException struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// LineAnswer is what one ignore line does in the folder today. What a line matches and what it
// ignores differ: a later line, a generator input or a file that is never ignorable can win.
type LineAnswer struct {
	LineRef

	// Negation says the line starts with "!": it takes files back rather than ignoring them.
	Negation bool `json:"negation,omitempty"`
	// Matches are the files the line matches.
	Matches []string `json:"matches"`
	// Decides are the files the line decides: those it ignores, or for a "!" line those it keeps.
	Decides []string `json:"decides"`
	// NotDecided are the files it matches and does not decide, each with the reason.
	NotDecided []LineException `json:"notDecided,omitempty"`
	// Note says, in words, when the line matches nothing or decides nothing it matches.
	Note string `json:"note,omitempty"`
	// ReadBy are the files the line ignores that a build or an applier in the repository reads. The
	// line still decides; the reader is worth knowing before the file goes.
	ReadBy []FileReaders `json:"readBy,omitempty"`
}

// folderFiles is the folder's files with their answers, and the lines with theirs.
type folderFiles struct {
	files []FileAnswer
	lines []LineAnswer
}

// explainFiles answers every file of the folder fsys, and every ignore line. scan is the writer's
// walk of the folder (CollectFolder) and store the store built from it; sources names each active
// line after the defaults, in order. The walk here visits every file, ignored folders included, so
// a file an ignored folder holds is listed with the line that ignores it.
func explainFiles(
	fsys fs.FS,
	scan manifestanalyzer.FolderScan,
	store *manifestanalyzer.ManifestStore,
	issues map[string]string,
	sources []string,
) folderFiles {
	m := scan.Ignore
	lines := make([]LineAnswer, 0, len(m.Lines()))
	for i, l := range m.Lines() {
		source := "default"
		if !l.Default && i-countDefaults(m) < len(sources) {
			source = sources[i-countDefaults(m)]
		}
		lines = append(lines, LineAnswer{
			LineRef:  LineRef{Index: i, Pattern: l.Pattern, Source: source},
			Negation: len(l.Pattern) > 0 && l.Pattern[0] == '!',
			Matches:  []string{},
			Decides:  []string{},
		})
	}
	e := &explainer{
		fsys: fsys, scan: scan, store: store, issues: issues, matcher: m,
		charts: manifestanalyzer.FindChartsFS(fsys), lines: lines, ignoredDirs: map[string]int{},
	}
	_ = fs.WalkDir(fsys, ".", e.visit)
	for i := range e.lines {
		e.lines[i].Note = lineNote(e.lines[i])
	}
	sort.Slice(e.files, func(i, j int) bool { return e.files[i].Path < e.files[j].Path })
	return folderFiles{files: e.files, lines: e.lines}
}

// countDefaults is how many of the matcher's lines are default patterns.
func countDefaults(m *manifestanalyzer.IgnoreMatcher) int {
	n := 0
	for _, l := range m.Lines() {
		if l.Default {
			n++
		}
	}
	return n
}

// explainer carries the walk of explainFiles.
type explainer struct {
	fsys    fs.FS
	scan    manifestanalyzer.FolderScan
	store   *manifestanalyzer.ManifestStore
	issues  map[string]string
	matcher *manifestanalyzer.IgnoreMatcher
	charts  *manifestanalyzer.ChartSet
	lines   []LineAnswer
	files   []FileAnswer
	// ignoredDirs maps a folder an ignore line keeps the walk out of, or one inside it, to that
	// line, and folderOf maps it to the folder the line matched.
	ignoredDirs map[string]int
	folderOf    map[string]string
}

// visit is the WalkDir callback.
func (e *explainer) visit(rel string, d fs.DirEntry, err error) error {
	if err != nil || rel == "." {
		return nil //nolint:nilerr // the writer's walk reports unreadable entries; this one lists files
	}
	if d.IsDir() {
		return e.visitDir(rel, d)
	}
	e.visitFile(rel, d)
	return nil
}

// visitDir records a folder an ignore line keeps the walk out of. The walk goes on below it, to list
// the files the line leaves alone; Git metadata is skipped.
func (e *explainer) visitDir(rel string, d fs.DirEntry) error {
	if d.Name() == ".git" {
		return fs.SkipDir
	}
	if e.folderOf == nil {
		e.folderOf = map[string]string{}
	}
	if line, ok := e.ignoredDirs[path.Dir(rel)]; ok {
		e.ignoredDirs[rel], e.folderOf[rel] = line, e.folderOf[path.Dir(rel)]
		return nil
	}
	if manifestanalyzer.ClassifyEntryIn(rel, d, e.matcher, e.charts) == manifestanalyzer.RoleSkipDir {
		if line, ignores := e.matcher.PatternVerdict(rel, true); line >= 0 && ignores {
			e.ignoredDirs[rel], e.folderOf[rel] = line, rel
		}
	}
	return nil
}

// fileFacts are what the lines decide for one file, as visitFile found them.
type fileFacts struct {
	// decider is the line that decides the file: the one that ignores it, or the "!" line that keeps
	// it; -1 for none.
	decider int
	// verdictLine is the last line that matches the file itself, and verdictIgnores whether it
	// ignores it (PatternVerdict).
	verdictLine    int
	verdictIgnores bool
	// folderLine is the line that ignores a folder above the file, when inFolder.
	folderLine int
	inFolder   bool
	// exemption says why no line ignores the file, when one never is.
	exemption string
}

// visitFile answers one file and credits the lines that match it.
func (e *explainer) visitFile(rel string, d fs.DirEntry) {
	f := fileFacts{decider: -1}
	f.verdictLine, f.verdictIgnores = e.matcher.PatternVerdict(rel, false)
	f.folderLine, f.inFolder = e.ignoredDirs[path.Dir(rel)]
	answer := FileAnswer{Path: rel}

	switch {
	case e.matcher.IsInput(rel):
		answer.Answer = FileGeneratorInput
		f.exemption = "a generator input is never ignored: the build reads it"
	case f.inFolder:
		answer.Answer, f.decider = FileIgnored, f.folderLine
		answer.ViaFolder = e.folderOf[path.Dir(rel)]
	default:
		role := manifestanalyzer.ClassifyEntryIn(rel, d, e.matcher, e.charts)
		if role == manifestanalyzer.RoleIgnored {
			answer.Answer, f.decider = FileIgnored, f.verdictLine
			break
		}
		answer.Answer, answer.Detail, f.exemption = e.readAs(rel, role)
		if f.verdictLine >= 0 && !f.verdictIgnores {
			f.decider = f.verdictLine // a "!" line keeps it
		}
	}
	if answer.Answer == FileIgnored && f.decider >= 0 {
		ref := e.lines[f.decider].LineRef
		answer.Line = &ref
	}
	e.files = append(e.files, answer)
	e.credit(rel, f)
}

// credit records, on every line that matches the file, whether it decides it and if not, why.
func (e *explainer) credit(rel string, f fileFacts) {
	for i := range e.lines {
		matches := e.matcher.LineMatches(i, rel, false) || (f.inFolder && i == f.folderLine)
		if !matches {
			continue
		}
		line := &e.lines[i]
		line.Matches = append(line.Matches, rel)
		if i == f.decider {
			line.Decides = append(line.Decides, rel)
			continue
		}
		line.NotDecided = append(line.NotDecided, LineException{Path: rel, Reason: e.whyNotDecided(i, f)})
	}
}

// whyNotDecided says why line i matches a file and does not decide it.
func (e *explainer) whyNotDecided(i int, f fileFacts) string {
	negation := e.lines[i].Negation
	if f.exemption != "" && !negation {
		return f.exemption // no line ignores the file, this one or a later one
	}
	if f.inFolder && i != f.folderLine {
		folder := e.lines[f.folderLine].Pattern
		if negation {
			return fmt.Sprintf("a folder above it is ignored by %q, and a \"!\" line cannot take back a file "+
				"in an ignored folder", folder)
		}
		return fmt.Sprintf("a folder above it is ignored by %q", folder)
	}
	switch {
	case f.decider >= 0 && f.verdictLine == f.decider && !f.verdictIgnores:
		return fmt.Sprintf("a later line, %q, takes it back", e.lines[f.decider].Pattern)
	case f.verdictLine >= 0 && f.verdictLine != i:
		return fmt.Sprintf("a later line, %q, decides it", e.lines[f.verdictLine].Pattern)
	case f.exemption != "":
		return f.exemption
	default:
		return "nothing ignores it for this line to take back"
	}
}

// readAs answers a file the walk reads or refuses, and why no ignore line could change that when
// one is never ignorable.
func (e *explainer) readAs(rel string, role manifestanalyzer.EntryRole) (FileAnswerKind, string, string) {
	switch role {
	case manifestanalyzer.RoleChartFile:
		return FileChartFile, "", "a file of a Helm chart is decided before the ignore lines"
	case manifestanalyzer.RoleObsoleteFile:
		return FileObsolete, manifestanalyzer.ObsoleteFileWarning, "a leftover .gittargetignore is always reported"
	case manifestanalyzer.RoleOperatorArtifact:
		return FileOperatorFile, "", "the operator's own file is never ignored"
	case manifestanalyzer.RoleForeignFile, manifestanalyzer.RoleForeignSymlink:
		return FileRefused, e.issues[rel], ""
	case manifestanalyzer.RoleManagedYAML:
		return e.readYAML(rel)
	case manifestanalyzer.RoleIgnored, manifestanalyzer.RoleSkipDir, manifestanalyzer.RoleDescend:
		return FileRefused, e.issues[rel], "" // decided before readAs; unreachable
	default:
		return FileRefused, e.issues[rel], ""
	}
}

// readYAML answers a YAML file the walk read.
func (e *explainer) readYAML(rel string) (FileAnswerKind, string, string) {
	never := ""
	if manifestanalyzer.NeverIgnored(rel) {
		never = "the operator's own files and the kustomize build directives are never ignored"
	}
	if fm, ok := e.store.FilesByPath[rel]; ok {
		if msg, refused := e.issues[rel]; refused {
			return FileRefused, msg, never
		}
		return FileManifest, documentCount(len(fm.Documents)), never
	}
	for _, r := range e.store.Retained {
		if r.Location.Path == rel {
			if path.Base(rel) == ".sops.yaml" {
				return FileOperatorFile, "the SOPS configuration the operator writes", never
			}
			return FileBuildDirective, "", never
		}
	}
	if _, named := e.store.ValueFileRefs[rel]; named {
		return FileValuesFile, "a Helm release in the folder names it", never
	}
	if msg, refused := e.issues[rel]; refused {
		return FileRefused, msg, never
	}
	return FileRefused, "YAML with no recognized role", never
}

// documentCount says how many documents a file holds.
func documentCount(n int) string {
	if n == 1 {
		return "1 document"
	}
	return fmt.Sprintf("%d documents", n)
}

// lineNote says in words what a line does when it is not plain: it matches nothing, or decides none
// of what it matches.
func lineNote(l LineAnswer) string {
	switch {
	case len(l.Matches) == 0:
		return "matches no file in the folder today"
	case len(l.Decides) == 0 && l.Negation:
		return fmt.Sprintf("matches %s and takes back none of them", fileCount(len(l.Matches)))
	case len(l.Decides) == 0:
		return fmt.Sprintf("matches %s and ignores none of them", fileCount(len(l.Matches)))
	default:
		return ""
	}
}

// fileCount says "1 file" or "N files".
func fileCount(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}
