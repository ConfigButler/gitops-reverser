// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"fmt"
	"io/fs"
	"strings"

	gitignore "github.com/go-git/go-git/v6/plumbing/format/gitignore"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// IgnoredFilesField names the GitTarget field whose patterns name the files in spec.path the
// operator leaves alone (spec.ignoredFiles), as refusals point at it.
const IgnoredFilesField = "spec.ignoredFiles"

// gitDirName is the version-control metadata directory. It is never managed content and
// is never descended, so its contents are neither modeled nor refused as foreign.
const gitDirName = ".git"

// ForeignKind classifies a non-managed filesystem entry found under a GitTarget path —
// the foreign role of the folder rule in
// docs/spec/gittarget-folder-rule.md. A foreign entry is refused, not
// ignored: the path is an operator-exclusive subtree.
type ForeignKind string

const (
	// ForeignFile is a non-YAML regular file in no recognized role (notes.txt, deploy.sh,
	// blob.bin). YAML that is not managed KRM is already refused
	// as non-KRM, so this names only the non-YAML case.
	ForeignFile ForeignKind = "file"
	// ForeignSymlink is any symlink under the subtree. A writer materialising into a folder
	// with a symlink could follow it out of the subtree, so it is refused rather than skipped.
	ForeignSymlink ForeignKind = "symlink"
	// ForeignSubmodule is a gitlink / git submodule under the subtree — content the operator
	// cannot own or reason about. It is part of the model so a future gitlink-aware scan can
	// surface it; the structural fs.FS walk does not currently detect submodules (a nested
	// .git directory is skipped like any VCS metadata), so this is reserved for that hardening.
	ForeignSubmodule ForeignKind = "submodule"
	// ForeignUnlisted is a folder on the way to a generator input that cannot be listed, such as
	// one with no read permission. What it holds cannot be checked for a link out of the
	// subtree, so the input is not read. It is refused as a foreign file.
	ForeignUnlisted ForeignKind = "unlisted"
	// ForeignTooLarge is a manifest larger than the operator reads (MaxFileBytes). Nothing is known
	// of what it holds.
	ForeignTooLarge ForeignKind = "too-large"
	// ForeignInputTooLarge is a generator input larger than the operator reads. No ignore pattern
	// takes it out of the folder, since the build reads it whatever the patterns say.
	ForeignInputTooLarge ForeignKind = "input-too-large"
)

// ForeignEntry is one filesystem entry under spec.path that matches no recognized role
// (managed KRM, active build directive, operator artifact, or spec.ignoredFiles-ignored) and
// is therefore refused. Path is slash-separated and relative to the scanned root.
type ForeignEntry struct {
	Path string      `json:"path"`
	Kind ForeignKind `json:"kind"`
}

// EntryRole is the role a single walked filesystem entry falls into under the
// foreign-content policy. It is the pure verdict shared by every folder walker (the fs.FS
// analyzer scan and the live writer's worktree scan) so the spec.ignoredFiles filter, the
// operator-artifact recognition, and the foreign-content refusal can never drift between
// the two paths.
type EntryRole int

const (
	// RoleIgnored is an entry that is recognized and deliberately NOT modeled: a file or
	// symlink a default ignore pattern or spec.ignoredFiles matches. The walker does nothing
	// with it: never reads it, never refuses it.
	RoleIgnored EntryRole = iota
	// RoleSkipDir is a directory the walker must not descend: the .git metadata directory,
	// or a whole subtree spec.ignoredFiles matches (the "never read" semantic).
	RoleSkipDir
	// RoleManagedYAML is a YAML file the walker must read into the model (managed KRM, or a
	// retained build directive / operator .sops.yaml the store's allowlist handles).
	RoleManagedYAML
	// RoleOperatorArtifact is an accepted non-YAML operator artifact (README.md). It is
	// listed in the report's non-YAML inventory but is never foreign.
	RoleOperatorArtifact
	// RoleObsoleteFile is a file the operator used to read and no longer does: a .gittargetignore,
	// whose patterns spec.ignoredFiles replaced. It is never read and refuses nothing, but the scan
	// lists it, so the operator can warn that it is there.
	RoleObsoleteFile
	// RoleChartFile is a file of a Helm chart (charts.go): scanned for the report, never managed,
	// written or refused. It is decided before the ignore patterns, so a pattern over a chart changes
	// nothing.
	RoleChartFile
	// RoleForeignFile is a foreign non-YAML regular file: refused.
	RoleForeignFile
	// RoleForeignSymlink is a foreign symlink: refused.
	RoleForeignSymlink
	// RoleDescend is a normal directory the walker descends into.
	RoleDescend
)

// ClassifyEntry decides the role of one walked entry. rel is the entry's slash-separated
// path relative to the scanned root; d is its directory entry; ignore is the folder's matcher
// (ParseIgnorePatterns: the default patterns, then spec.ignoredFiles; nil matches nothing). It is
// a pure function, the single source of truth for the precedence of the folder rule
// (docs/spec/gittarget-folder-rule.md, "The folder rule"):
//
//	operator artifacts + build directives  →  ignore patterns  →  managed KRM  →  foreign
//
// so no pattern can hide the operator's own files (README.md, .sops.yaml) or silence a
// hard-kustomize refusal (kustomization.yaml). A license, docs and Git metadata are accepted by
// the default patterns, which a later spec.ignoredFiles entry can negate; every other non-YAML
// entry is refused unless a pattern names it.
func ClassifyEntry(rel string, d fs.DirEntry, ignore *IgnoreMatcher) EntryRole {
	return ClassifyEntryIn(rel, d, ignore, nil)
}

// ClassifyEntryIn is ClassifyEntry in a folder whose charts are known: a file of a chart is
// RoleChartFile, and a directory of one is always descended, whatever the ignore patterns say. A
// symlink in a chart is still foreign: a writer could follow it out of the subtree.
func ClassifyEntryIn(rel string, d fs.DirEntry, ignore *IgnoreMatcher, charts *ChartSet) EntryRole {
	// Symlinks are foreign wherever they appear and whatever they are named — a writer
	// could follow one out of the subtree. The only way to keep one is to ignore it.
	if d.Type()&fs.ModeSymlink != 0 {
		if ignore.Match(rel, d.IsDir()) {
			return RoleIgnored
		}
		return RoleForeignSymlink
	}
	if role, inChart := chartEntryRole(rel, d, charts); inChart {
		return role
	}
	if d.IsDir() {
		if filepathBase(rel) == gitDirName {
			return RoleSkipDir
		}
		if ignore.Match(rel, true) {
			return RoleSkipDir
		}
		return RoleDescend
	}
	// An obsolete file is reported whatever the patterns say, so a pattern cannot hide that it is
	// there.
	if filepathBase(rel) == ObsoleteIgnoreFile {
		return RoleObsoleteFile
	}
	// Operator artifacts and build directives are matched before the ignore filter.
	if isRecognizedArtifact(rel) {
		if isYAMLFile(rel) {
			return RoleManagedYAML
		}
		return RoleOperatorArtifact
	}
	if ignore.Match(rel, false) {
		return RoleIgnored
	}
	if isYAMLFile(rel) {
		return RoleManagedYAML
	}
	return RoleForeignFile
}

// chartEntryRole is the role of an entry inside a chart, and whether it is inside one: a file is
// chart material, a directory is descended, whatever the ignore patterns say, and .git is skipped.
func chartEntryRole(rel string, d fs.DirEntry, charts *ChartSet) (EntryRole, bool) {
	if _, inChart := charts.ChartOf(rel); !inChart {
		return 0, false
	}
	if !d.IsDir() {
		return RoleChartFile, true
	}
	if filepathBase(rel) == gitDirName {
		return RoleSkipDir, true
	}
	return RoleDescend, true
}

// isRecognizedArtifact reports whether a file is an operator artifact or build directive
// the foreign-content gate always accepts and the ignore filter must never hide: the
// operator's own README.md and .sops.yaml config, and the kustomize build directives.
// Matching is by basename (any depth), as the design's role 3 / role 2 specify. The
// per-resource encrypted "<name>.sops.yaml" payloads are not matched here — only the bare
// ".sops.yaml" config is — so encrypted Secrets remain managed KRM.
func isRecognizedArtifact(path string) bool {
	switch filepathBase(path) {
	case "README.md", sopsConfigBasename, "kustomization.yaml", "kustomization.yml":
		return true
	default:
		return false
	}
}

// sopsConfigBasename is the operator's SOPS creation-rules config basename, recognized as
// an operator artifact (role 3). It mirrors the constant the bootstrap template uses.
const sopsConfigBasename = ".sops.yaml"

// DefaultIgnoredFiles returns the patterns read before every GitTarget's spec.ignoredFiles: inert
// files a careful team keeps in a GitOps folder, documentation, a license and Git metadata, which the
// operator never manages. They are patterns, not a fixed role, so a later spec.ignoredFiles entry
// overrides one: "!*.md" takes Markdown back, for a feature that manages it. The operator's own
// README.md is matched before any pattern, so "*.md" never hides it.
//
// The list stays small and closed: accepting a file type is hard to undo
// (docs/spec/gittarget-folder-rule.md, "Unknown file types stay refused"), so it holds
// no loose application data such as notes.txt, values.json or deploy.sh.
func DefaultIgnoredFiles() []string {
	return []string{
		"*.md", "*.markdown",
		"LICENSE", "LICENSE.txt", "LICENCE", "LICENCE.txt",
		"COPYING", "COPYING.txt", "NOTICE", "NOTICE.txt",
		".gitignore", ".gitattributes", ".gitkeep", ".keep",
	}
}

// ObsoleteIgnoreFile is the file spec.ignoredFiles replaced. The operator's bootstrap wrote it into
// folders, so one left behind is accepted and never read (its patterns are not applied), and the
// operator logs a warning once (ObsoleteFileWarning).
const ObsoleteIgnoreFile = ".gittargetignore"

// ObsoleteFileWarning is the warning the operator logs about a leftover .gittargetignore.
const ObsoleteFileWarning = ".gittargetignore is no longer used. Move any active patterns to " +
	IgnoredFilesField + ", then delete the file."

// IgnoreMatcher is a folder's ignore patterns, DefaultIgnoredFiles then spec.ignoredFiles: a go-git
// gitignore matcher plus the raw patterns it was built from, so it has git's own matching
// semantics. A nil *IgnoreMatcher matches nothing, so callers need no nil guard around Match.
type IgnoreMatcher struct {
	patterns []gitignore.Pattern
	raw      []string
	// defaults is how many of patterns, from the start, are DefaultIgnoredFiles.
	defaults int
	// inputs are the folder's generator inputs (WithInputs), which no pattern matches.
	inputs map[string]struct{}
}

// WithInputs is the matcher with the folder's generator inputs registered: files, slash and
// relative to spec.path as the patterns are, that a configMapGenerator of the folder reads. No
// pattern matches one, as none matches an operator file: the kustomization registers it as used,
// so its role is decided before the patterns (docs/spec/gittarget-folder-rule.md). A directory
// pattern still keeps the walk out of the directory above one; the walk reads the input by path.
// m is left as it is. A nil matcher stays nil: it matches nothing anyway.
func (m *IgnoreMatcher) WithInputs(paths []string) *IgnoreMatcher {
	if m == nil || len(paths) == 0 {
		return m
	}
	out := *m
	out.inputs = make(map[string]struct{}, len(paths))
	for _, p := range paths {
		out.inputs[p] = struct{}{}
	}
	return &out
}

// IsInput reports a file WithInputs registered as a generator input of the folder.
func (m *IgnoreMatcher) IsInput(path string) bool {
	if m == nil {
		return false
	}
	_, ok := m.inputs[path]
	return ok
}

// exempt reports a file no pattern matches: an operator file or a generator input.
func (m *IgnoreMatcher) exempt(path string, isDir bool) bool {
	return !isDir && (isRecognizedArtifact(path) || m.IsInput(path))
}

// Match reports whether the slash-separated path is ignored (isDir distinguishes a
// directory match such as "docs/"). A nil matcher never matches.
func (m *IgnoreMatcher) Match(path string, isDir bool) bool {
	if m == nil || len(m.patterns) == 0 || (!isDir && m.IsInput(path)) {
		return false
	}
	parts := strings.Split(path, "/")
	for i := len(m.patterns) - 1; i >= 0; i-- {
		switch m.patterns[i].Match(parts, isDir) {
		case gitignore.Exclude:
			return true
		case gitignore.Include:
			return false
		case gitignore.NoMatch:
		}
	}
	return false
}

// MatchingPattern returns the raw pattern that causes path to be ignored, or "" when the
// path is not ignored. It mirrors Match's last-wins priority so a shadowing diagnostic can
// name the exact pattern at fault. An operator file or a generator input is never ignored, so it
// returns "" for one, as a nil matcher does.
func (m *IgnoreMatcher) MatchingPattern(path string, isDir bool) string {
	if m == nil || m.exempt(path, isDir) {
		return ""
	}
	parts := strings.Split(path, "/")
	for i := len(m.patterns) - 1; i >= 0; i-- {
		switch m.patterns[i].Match(parts, isDir) {
		case gitignore.Exclude:
			return m.raw[i]
		case gitignore.Include:
			return ""
		case gitignore.NoMatch:
		}
	}
	return ""
}

// Describe names what makes path ignored for a refusal: the spec.ignoredFiles entry, or the default
// pattern, the last one that matches it. It is "" when the path is not ignored.
func (m *IgnoreMatcher) Describe(path string, isDir bool) string {
	if m == nil || m.exempt(path, isDir) {
		return ""
	}
	parts := strings.Split(path, "/")
	for i := len(m.patterns) - 1; i >= 0; i-- {
		switch m.patterns[i].Match(parts, isDir) {
		case gitignore.Exclude:
			if i < m.defaults {
				return fmt.Sprintf("the default ignore pattern %q (a %s entry %q takes it back)",
					m.raw[i], IgnoredFilesField, "!"+path)
			}
			return fmt.Sprintf("%s entry %q", IgnoredFilesField, m.raw[i])
		case gitignore.Include:
			return ""
		case gitignore.NoMatch:
		}
	}
	return ""
}

// IgnoreLine is one line of a folder's matcher, in the order Match reads them: the default patterns
// first, then each active spec.ignoredFiles entry (ActiveIgnoreEntry).
type IgnoreLine struct {
	// Pattern is the line as the matcher holds it, trimmed.
	Pattern string
	// Default says the line is one of DefaultIgnoredFiles.
	Default bool
}

// Lines returns the matcher's lines, in order. A nil matcher has none.
func (m *IgnoreMatcher) Lines() []IgnoreLine {
	if m == nil {
		return nil
	}
	out := make([]IgnoreLine, len(m.raw))
	for i, raw := range m.raw {
		out[i] = IgnoreLine{Pattern: raw, Default: i < m.defaults}
	}
	return out
}

// PatternVerdict is what the lines alone decide for path: the index into Lines of the last line
// that matches it, and whether that line ignores it (true) or takes it back with "!" (false). It is
// -1 when no line matches. It does not apply the exemptions Match does: an operator file or a
// generator input can have a verdict that ignores it, and is still never ignored. That difference
// is what lets a report say a line matched a file and ignored nothing.
func (m *IgnoreMatcher) PatternVerdict(path string, isDir bool) (int, bool) {
	if m == nil {
		return -1, false
	}
	parts := strings.Split(path, "/")
	for i := len(m.patterns) - 1; i >= 0; i-- {
		switch m.patterns[i].Match(parts, isDir) {
		case gitignore.Exclude:
			return i, true
		case gitignore.Include:
			return i, false
		case gitignore.NoMatch:
		}
	}
	return -1, false
}

// LineMatches reports whether line i of Lines matches path, as an ignoring line or as a "!" line.
func (m *IgnoreMatcher) LineMatches(i int, path string, isDir bool) bool {
	if m == nil || i < 0 || i >= len(m.patterns) {
		return false
	}
	return m.patterns[i].Match(strings.Split(path, "/"), isDir) != gitignore.NoMatch
}

// NeverIgnored reports a file no pattern ignores, whatever the lines say: the operator's own files
// and the kustomize build directives, matched by basename.
func NeverIgnored(path string) bool { return isRecognizedArtifact(path) }

// ActiveIgnoreEntry is the line a spec.ignoredFiles entry becomes, trimmed, and false for a blank
// entry or a comment, which ParseIgnorePatterns skips.
func ActiveIgnoreEntry(entry string) (string, bool) {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", false
	}
	return trimmed, true
}

// IsCatastrophicIgnorePattern reports whether an active line is one the denylist refuses: a pattern
// that matches every file or every manifest. The GitTarget schema refuses the same lines.
func IsCatastrophicIgnorePattern(line string) bool { return isCatastrophicIgnorePattern(line) }

// isCatastrophicIgnorePattern reports whether a pattern is in the tiny parse-time denylist
// of whole-space patterns that would shadow essentially every managed write path (§4.3). It
// is deliberately NOT a collision prover — proving the general case is infeasible because
// write paths are dynamic and templated — only a guardrail against the obvious footgun.
func isCatastrophicIgnorePattern(pattern string) bool {
	switch pattern {
	case "*", "**", "/", "*.yaml", "*.yml", "**/*", "**/*.yaml", "**/*.yml":
		return true
	default:
		return false
	}
}

// ParseIgnorePatterns builds the matcher of a GitTarget's folder: DefaultIgnoredFiles, then
// spec.ignoredFiles, each entry one line of a .gitignore relative to spec.path, so a later entry
// overrides a default. It also returns the refusals the entries' catastrophic patterns earn. The
// schema rejects those already; this is the same answer for a GitTarget stored before the rule
// existed. Blank entries and comments are skipped. The matcher is returned even with a catastrophic
// pattern: acceptance refuses on the issues, so it is never consulted for a write then.
func ParseIgnorePatterns(entries []string) (*IgnoreMatcher, []AcceptanceIssue) {
	defaults := DefaultIgnoredFiles()
	m := &IgnoreMatcher{defaults: len(defaults)}
	for _, pattern := range defaults {
		m.patterns = append(m.patterns, gitignore.ParsePattern(pattern, nil))
		m.raw = append(m.raw, pattern)
	}
	var issues []AcceptanceIssue
	for _, entry := range entries {
		trimmed, active := ActiveIgnoreEntry(entry)
		if !active {
			continue
		}
		if isCatastrophicIgnorePattern(trimmed) {
			issues = append(issues, AcceptanceIssue{
				Kind: IssueIgnoreShadowsManaged,
				Path: IgnoredFilesField,
				// Narrowing the pattern is the GitTarget owner's to do.
				Solvable: true,
				Actor:    ActorPlatformOperator,
				Message: fmt.Sprintf(
					"%s pattern %q matches essentially every managed write path and would blind the "+
						"operator to its own files; remove it and name only specific files",
					IgnoredFilesField, trimmed),
			})
		}
		m.patterns = append(m.patterns, gitignore.ParsePattern(trimmed, nil))
		m.raw = append(m.raw, trimmed)
	}
	return m, issues
}

// foreignContentRefusals turns every surviving foreign entry into an acceptance refusal,
// naming the offending path so a human (and GitTarget status) can resolve it — git rm the
// file or name it in spec.ignoredFiles. Symlinks and submodules carry their own
// kinds, and so does a file too large to read; a non-YAML regular file is IssueForeignFile (foreign
// YAML is already IssueNonKRM).
func foreignContentRefusals(store *ManifestStore) []AcceptanceIssue {
	out := make([]AcceptanceIssue, 0, len(store.Foreign))
	for _, f := range store.Foreign {
		out = append(out, AcceptanceIssue{
			Kind:    foreignIssueKind(f.Kind),
			Path:    f.Path,
			Message: foreignMessage(f),
			// Solvable describes the FOLDER, not the rule. We refuse symlinks and
			// submodules and will not relax that, but the folder in front of the reader
			// is one `git rm` (or one spec.ignoredFiles entry) from being adoptable, and
			// that is the sentence this field exists to write.
			Solvable: true,
			Actor:    ActorRepositoryAuthor,
		})
	}
	return out
}

// foreignIssueKind maps a ForeignKind to its acceptance IssueKind.
func foreignIssueKind(k ForeignKind) IssueKind {
	switch k {
	case ForeignSymlink:
		return IssueForeignSymlink
	case ForeignSubmodule:
		return IssueForeignSubmodule
	case ForeignTooLarge, ForeignInputTooLarge:
		return IssueFileTooLarge
	case ForeignFile, ForeignUnlisted:
		return IssueForeignFile
	default:
		return IssueForeignFile
	}
}

// foreignMessage builds the human-facing refusal text for a foreign entry. It always names
// the path and points at the escape hatch.
func foreignMessage(f ForeignEntry) string {
	switch f.Kind {
	case ForeignSymlink:
		return "symlink " + f.Path + " is not managed content; remove it or name it in " + IgnoredFilesField
	case ForeignSubmodule:
		return "git submodule " + f.Path + " cannot be managed by the operator; remove it or name it in " +
			IgnoredFilesField
	case ForeignFile:
		return "foreign file " + f.Path + " is not a managed manifest; remove it or name it in " +
			IgnoredFilesField
	case ForeignUnlisted:
		return "folder " + f.Path + " cannot be listed, so a generator input under it is not read; " +
			"make it readable"
	case ForeignTooLarge:
		return "file " + f.Path + " is larger than the " + mebibytes(MaxFileBytes(f.Path)) +
			" GitOps Reverser reads of such a file, so it is not read; make it smaller, move it out of the folder, " +
			"or name it in " + IgnoredFilesField
	case ForeignInputTooLarge:
		return "generator input " + f.Path + " is larger than the " + mebibytes(MaxFileBytes(f.Path)) +
			" GitOps Reverser reads of such a file, so it is not read; make it smaller, or take it out of the " +
			"generator"
	default:
		return "foreign content " + f.Path + " is not managed; remove it or name it in " + IgnoredFilesField
	}
}

// FolderScan is the structural view of a scanned GitTarget subtree: the YAML files to
// model, the non-YAML inventory for the report, the foreign entries to refuse, and the
// active spec.ignoredFiles matcher with any parse-time refusals. It is the one shape
// every folder walker produces, so the analyzer scan and the live writer feed the store
// and the acceptance gate identically.
type FolderScan struct {
	YAMLFiles []manifestedit.FileContent
	// Charts are the Helm charts of the folder (charts.go), their directories relative to the
	// scanned root: spec.path for the writer's scan, never re-keyed into render coordinates.
	Charts []ChartScan
	// RootChart says the scanned root is a chart, or (for the writer, which sees the folders above
	// spec.path) inside one: refused.
	RootChart bool
	// InputFiles are the files a configMapGenerator reads, YAML or not: render inputs the writer
	// may edit, never modelled as documents. See AttachGeneratorInputs.
	InputFiles []manifestedit.FileContent
	// Obsolete are the files the operator used to read and no longer does (RoleObsoleteFile),
	// relative to spec.path in every coordinate system: they are reported, never written.
	Obsolete     []string
	NonYAML      []string
	Foreign      []ForeignEntry
	Ignore       *IgnoreMatcher
	IgnoreIssues []AcceptanceIssue
	Diagnostics  []manifestedit.Diagnostic
}

// AddManifest reads the manifest at p into a scan. One too large to read is a foreign entry, which
// refuses the folder by name; any other failure is returned, and adds nothing.
func AddManifest(scan *FolderScan, p string, read func() ([]byte, error)) error {
	content, err := read()
	if IsFileTooLarge(err) {
		scan.Foreign = append(scan.Foreign, ForeignEntry{Path: p, Kind: ForeignTooLarge})
		return nil
	}
	if err != nil {
		return err
	}
	scan.YAMLFiles = append(scan.YAMLFiles, manifestedit.FileContent{Path: p, Content: content})
	return nil
}
