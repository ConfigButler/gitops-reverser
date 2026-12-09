// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// foreignPaths returns the foreign entries of a store keyed by path → kind, for terse
// assertions.
func foreignPaths(store *ManifestStore) map[string]ForeignKind {
	out := map[string]ForeignKind{}
	for _, f := range store.Foreign {
		out[f.Path] = f.Kind
	}
	return out
}

// accHasIssue reports whether the acceptance carries an issue of the given kind at path.
func accHasIssue(acc Acceptance, kind IssueKind, path string) bool {
	for _, iss := range acc.Issues {
		if iss.Kind == kind && iss.Path == path {
			return true
		}
	}
	return false
}

func TestForeignContent_NonYAMLFileRefused(t *testing.T) {
	fsys := fstest.MapFS{
		"deploy.yaml":     {Data: []byte(deployYAML)},
		"secrets.txt":     {Data: []byte("db-password=hunter2")},
		"deploy.sh":       {Data: []byte("#!/bin/sh\n")},
		"blob.bin":        {Data: []byte{0x00, 0x01}},
		"sub/values.json": {Data: []byte(`{"k":"v"}`)},
	}
	store := BuildStore(context.Background(), fsys, nil)

	got := foreignPaths(store)
	for _, want := range []string{"secrets.txt", "deploy.sh", "blob.bin", "sub/values.json"} {
		if got[want] != ForeignFile {
			t.Errorf("path %q: foreign kind = %q, want %q", want, got[want], ForeignFile)
		}
	}
	if len(got) != 4 {
		t.Errorf("foreign entries = %+v, want exactly the four non-YAML files", store.Foreign)
	}

	acc := AcceptStructureOnly(store)
	if acc.Accepted {
		t.Fatal("expected refusal for a folder holding foreign non-YAML files")
	}
	if !accHasIssue(acc, IssueForeignFile, "secrets.txt") {
		t.Errorf("expected an IssueForeignFile for secrets.txt; got %+v", acc.Issues)
	}
}

// TestCollectFiles_DocsLicenseAndGitFilesIgnoredByDefault: documentation, a license and Git metadata
// are ignored by the default patterns, with no spec.ignoredFiles entry, so adopting an existing folder
// is not refused over a LICENSE or a CONTRIBUTING.md. Ignored means never read: they are not in the
// non-YAML inventory either.
func TestCollectFiles_DocsLicenseAndGitFilesIgnoredByDefault(t *testing.T) {
	fsys := fstest.MapFS{
		"deploy.yaml":         {Data: []byte(deployYAML)},
		"LICENSE":             {Data: []byte("Apache-2.0")},
		"COPYING":             {Data: []byte("legal")},
		"CONTRIBUTING.md":     {Data: []byte("# contributing")},
		"docs/guide.markdown": {Data: []byte("# guide")},
		".gitignore":          {Data: []byte("*.log\n")},
		".gitattributes":      {Data: []byte("*.yaml text\n")},
		"sub/.gitkeep":        {Data: []byte("")},
	}
	store := BuildStore(context.Background(), fsys, nil)

	if len(store.Foreign) != 0 {
		t.Fatalf("files the default patterns match must not be foreign; got %+v", store.Foreign)
	}
	if acc := AcceptStructureOnly(store); !acc.Accepted {
		t.Errorf("expected acceptance for a folder of docs, a license and Git metadata; got %+v", acc.Issues)
	}
	if scan := collectFiles(fsys); len(scan.NonYAML) != 0 {
		t.Errorf("ignored files are never read; non-YAML inventory = %+v", scan.NonYAML)
	}
	if _, ok := store.FilesByPath["deploy.yaml"]; !ok {
		t.Error("the managed manifest must still be modeled beside them")
	}
}

// TestCollectFiles_ANegationTakesMarkdownBack: a spec.ignoredFiles entry is read after the default
// patterns, so "!*.md" takes Markdown back: the folder's own Markdown is then a file of no known
// type, while the operator's README.md stays its own and the license stays ignored.
func TestCollectFiles_ANegationTakesMarkdownBack(t *testing.T) {
	fsys := fstest.MapFS{
		"deploy.yaml":    {Data: []byte(deployYAML)},
		"README.md":      {Data: []byte("# bootstrap")},
		"LICENSE":        {Data: []byte("Apache-2.0")},
		"docs/guide.md":  {Data: []byte("# guide")},
		"docs/notes.md":  {Data: []byte("# notes")},
		"CHANGELOG.md":   {Data: []byte("# changes")},
		"sub/.gitignore": {Data: []byte("*.log\n")},
	}
	all := collectFilesIgnoring(fsys, []string{"!*.md"})
	got := map[string]bool{}
	for _, f := range all.Foreign {
		got[f.Path] = true
	}
	if len(got) != 3 || !got["docs/guide.md"] || !got["docs/notes.md"] || !got["CHANGELOG.md"] {
		t.Errorf("\"!*.md\" takes back every Markdown file but README.md; foreign = %+v", all.Foreign)
	}

	one := collectFilesIgnoring(fsys, []string{"!docs/guide.md"})
	if len(one.Foreign) != 1 || one.Foreign[0].Path != "docs/guide.md" {
		t.Errorf("a negation of one path takes back that file alone; foreign = %+v", one.Foreign)
	}
}

// TestDefaultIgnoredFiles_MatchDocsLicenseAndGitFilesOnly: the default patterns match documentation,
// a license and Git metadata at any depth, and no loose application data.
func TestDefaultIgnoredFiles_MatchDocsLicenseAndGitFilesOnly(t *testing.T) {
	m, issues := ParseIgnorePatterns(nil)
	if len(issues) != 0 {
		t.Fatalf("the default patterns earn no refusal; got %+v", issues)
	}
	for _, p := range []string{
		"LICENSE", "LICENSE.txt", "LICENCE", "COPYING", "NOTICE",
		".gitignore", ".gitattributes", ".gitkeep", ".keep",
		"notes.md", "a/b/guide.markdown", "a/LICENSE",
	} {
		if !m.Match(p, false) {
			t.Errorf("default patterns must ignore %q", p)
		}
	}
	for _, p := range []string{
		"notes.txt", "values.json", "deploy.sh", "Chart.yaml", "blob.bin",
		"license", "readme", "MD", "sub.markdown.tar", "deploy.yaml",
	} {
		if m.Match(p, false) {
			t.Errorf("default patterns must not ignore %q", p)
		}
	}
	if got := m.MatchingPattern("README.md", false); got != "" {
		t.Errorf("the operator's README.md is never ignored; matched by %q", got)
	}
	if got := m.Describe("docs/guide.md", false); !strings.Contains(got, `default ignore pattern "*.md"`) ||
		!strings.Contains(got, `"!docs/guide.md"`) {
		t.Errorf("a default pattern is named as one, with the entry that takes the file back; got %q", got)
	}
	withEntry, _ := ParseIgnorePatterns([]string{"scripts/"})
	if got := withEntry.Describe("scripts/deploy.sh", false); got != `spec.ignoredFiles entry "scripts/"` {
		t.Errorf("an entry is named as one; got %q", got)
	}
}

func TestForeignContent_OperatorArtifactsAccepted(t *testing.T) {
	// README.md is an operator artifact; a deeply nested README.md is still basename-matched as
	// an artifact.
	fsys := fstest.MapFS{
		"deploy.yaml":      {Data: []byte(deployYAML)},
		"README.md":        {Data: []byte("# bootstrap")},
		"nested/README.md": {Data: []byte("# sub readme")},
	}
	store := BuildStore(context.Background(), fsys, nil)
	if len(store.Foreign) != 0 {
		t.Fatalf("operator artifacts must not be foreign; got %+v", store.Foreign)
	}
	if acc := AcceptStructureOnly(store); !acc.Accepted {
		t.Errorf("expected acceptance with only operator artifacts; got %+v", acc.Issues)
	}
}

func TestForeignContent_SymlinkRefused(t *testing.T) {
	fsys := fstest.MapFS{
		"deploy.yaml": {Data: []byte(deployYAML)},
		"link":        {Mode: fs.ModeSymlink | 0o777, Data: []byte("deploy.yaml")},
		"escape":      {Mode: fs.ModeSymlink | 0o777, Data: []byte("/etc/passwd")},
	}
	store := BuildStore(context.Background(), fsys, nil)

	got := foreignPaths(store)
	if got["link"] != ForeignSymlink || got["escape"] != ForeignSymlink {
		t.Fatalf("symlinks must be foreign; got %+v", store.Foreign)
	}
	acc := AcceptStructureOnly(store)
	if !accHasIssue(acc, IssueForeignSymlink, "escape") {
		t.Errorf("expected an IssueForeignSymlink for the escaping symlink; got %+v", acc.Issues)
	}
}

// TestForeignContent_ALeftoverGitTargetIgnoreIsReportedNotRefused: the patterns are the GitTarget's
// spec.ignoredFiles, and the operator no longer reads a .gittargetignore. A copy the old bootstrap
// left in a folder refuses nothing and its patterns are not applied (the manifest it names is still
// modeled), but the scan lists it, at any depth and whatever a pattern over the file says, so the
// GitTarget can ask for it to be removed.
func TestForeignContent_ALeftoverGitTargetIgnoreIsReportedNotRefused(t *testing.T) {
	fsys := fstest.MapFS{
		"deploy.yaml":          {Data: []byte(deployYAML)},
		".gittargetignore":     {Data: []byte("deploy.yaml\n")},
		"sub/.gittargetignore": {Data: []byte("*\n")},
	}
	store := BuildStore(context.Background(), fsys, nil)
	if _, ok := store.FilesByPath["deploy.yaml"]; !ok {
		t.Error("the manifest the file names is still modeled")
	}
	if len(store.Foreign) != 0 {
		t.Fatalf("a leftover .gittargetignore must not be foreign; got %+v", store.Foreign)
	}
	want := []string{".gittargetignore", "sub/.gittargetignore"}
	if got := collectFilesIgnoring(fsys, []string{".gittargetignore"}).Obsolete; !reflect.DeepEqual(got, want) {
		t.Errorf("obsolete files = %v, want %v", got, want)
	}
	if got := ResolveLayout(store, "").ObsoleteFiles; !reflect.DeepEqual(got, want) {
		t.Errorf("the layout resolution carries the obsolete files to the GitTarget; got %v", got)
	}
}

func TestForeignContent_GitDirSkipped(t *testing.T) {
	// The VCS metadata directory is never descended, so none of its contents are foreign.
	fsys := fstest.MapFS{
		"deploy.yaml":     {Data: []byte(deployYAML)},
		".git/config":     {Data: []byte("[core]\n")},
		".git/objects/ab": {Data: []byte("blob")},
		".git/HEAD":       {Data: []byte("ref: refs/heads/main")},
	}
	store := BuildStore(context.Background(), fsys, nil)
	if len(store.Foreign) != 0 {
		t.Fatalf(".git contents must be skipped, not refused; got %+v", store.Foreign)
	}
	if acc := AcceptStructureOnly(store); !acc.Accepted {
		t.Errorf("expected acceptance; .git should be invisible. issues=%+v", acc.Issues)
	}
}

func TestGitTargetIgnore_FileNeverRead(t *testing.T) {
	// An ignored file — even a YAML one — is never read: it does not become managed, is not
	// classified, and cannot trigger a foreign refusal.
	fsys := fstest.MapFS{
		"deploy.yaml":     {Data: []byte(deployYAML)},
		"notes.txt":       {Data: []byte("loose notes")},
		"legacy/old.yaml": {Data: []byte("not: even: valid: krm")},
	}
	store := BuildStoreIgnoring(context.Background(), fsys, nil, []string{"*.txt", "legacy/"})

	if len(store.Foreign) != 0 {
		t.Errorf("ignored entries must not be foreign; got %+v", store.Foreign)
	}
	if _, ok := store.FilesByPath["legacy/old.yaml"]; ok {
		t.Error("an ignored YAML file must never be read into the model")
	}
	if _, ok := store.FilesByPath["deploy.yaml"]; !ok {
		t.Error("a non-ignored managed YAML file must still be modeled")
	}
	if acc := AcceptStructureOnly(store); !acc.Accepted {
		t.Errorf("expected acceptance once foreign files are ignored; got %+v", acc.Issues)
	}
}

func TestGitTargetIgnore_SubtreeNeverRead(t *testing.T) {
	// A directory pattern prunes the whole subtree at the walk, so nothing under it is read.
	fsys := fstest.MapFS{
		"deploy.yaml":    {Data: []byte(deployYAML)},
		"docs/guide.md":  {Data: []byte("# guide")},
		"docs/img/a.bin": {Data: []byte{0x00}},
	}
	store := BuildStoreIgnoring(context.Background(), fsys, nil, []string{"docs/"})
	if len(store.Foreign) != 0 {
		t.Fatalf("a pruned subtree yields no foreign entries; got %+v", store.Foreign)
	}
	if acc := AcceptStructureOnly(store); !acc.Accepted {
		t.Errorf("expected acceptance with the docs subtree ignored; got %+v", acc.Issues)
	}
}

func TestGitTargetIgnore_CatastrophicPatternRefused(t *testing.T) {
	for _, pattern := range []string{"*", "**", "/", "*.yaml", "*.yml", "**/*"} {
		t.Run(pattern, func(t *testing.T) {
			fsys := fstest.MapFS{"deploy.yaml": {Data: []byte(deployYAML)}}
			store := BuildStoreIgnoring(context.Background(), fsys, nil, []string{pattern})
			acc := AcceptStructureOnly(store)
			if acc.Accepted {
				t.Fatalf("catastrophic pattern %q must fail the GitTarget", pattern)
			}
			if !accHasIssue(acc, IssueIgnoreShadowsManaged, IgnoredFilesField) {
				t.Errorf("expected IssueIgnoreShadowsManaged for %q; got %+v", pattern, acc.Issues)
			}
		})
	}
}

func TestGitTargetIgnore_ImmuneFilesNotHidden(t *testing.T) {
	// Operator artifacts and build directives are matched before the ignore filter, so a
	// user cannot use spec.ignoredFiles to hide them. A managed manifest, by contrast, CAN be
	// ignored (it is matched after the filter).
	fsys := fstest.MapFS{
		"deploy.yaml": {Data: []byte(deployYAML)},
		"README.md":   {Data: []byte("# readme")},
	}
	scan := collectFilesIgnoring(fsys, []string{"README.md", "deploy.yaml"})

	if !containsString(scan.NonYAML, "README.md") {
		t.Error("README.md is an operator artifact and must survive an ignore rule")
	}
	if containsFileContent(scan.YAMLFiles, "deploy.yaml") {
		t.Error("a managed manifest named in spec.ignoredFiles must be dropped (never read)")
	}
}

func TestIgnoreMatcher_MatchAndPattern(t *testing.T) {
	matcher, issues := ParseIgnorePatterns([]string{
		"# a comment", "", "*.md", "docs/", "!docs/keep.md", "legacy/old.yaml"})
	if len(issues) != 0 {
		t.Fatalf("no catastrophic patterns here; got %+v", issues)
	}
	cases := []struct {
		path  string
		isDir bool
		want  bool
	}{
		{"notes.md", false, true},
		{"deploy.yaml", false, false},
		{"docs", true, true},
		{"docs/guide.txt", false, true},
		{"docs/keep.md", false, false}, // negation wins as the last matching rule
		{"legacy/old.yaml", false, true},
	}
	for _, c := range cases {
		if got := matcher.Match(c.path, c.isDir); got != c.want {
			t.Errorf("Match(%q, %v) = %v, want %v", c.path, c.isDir, got, c.want)
		}
	}
	if pat := matcher.MatchingPattern("notes.md", false); pat != "*.md" {
		t.Errorf("MatchingPattern(notes.md) = %q, want *.md", pat)
	}
	if pat := matcher.MatchingPattern("deploy.yaml", false); pat != "" {
		t.Errorf("MatchingPattern(deploy.yaml) = %q, want empty (not ignored)", pat)
	}

	// A nil matcher matches nothing and need no nil guard at the call site.
	var nilMatcher *IgnoreMatcher
	if nilMatcher.Match("anything", false) {
		t.Error("a nil matcher must never match")
	}
}

func TestParseIgnorePatterns_EmptyAndCommentOnly(t *testing.T) {
	matcher, issues := ParseIgnorePatterns([]string{"# only comments", "", "   "})
	if !matcher.Match("LICENSE", false) || matcher.Match("deploy.sh", false) {
		t.Error("a comment-only list ignores what the default patterns ignore, and nothing more")
	}
	if len(issues) != 0 {
		t.Errorf("a comment-only list earns no issues; got %+v", issues)
	}
}

func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func containsFileContent(files []manifestedit.FileContent, want string) bool {
	for _, f := range files {
		if f.Path == want {
			return true
		}
	}
	return false
}

// TestCollectFiles_AGeneratorInputIsReadWhateverThePatternsSay: the onboarding scan agrees with the
// writer. A Markdown file and an env file under an ignored folder that a configMapGenerator reads are
// inputs, read and refused by nothing; a script beside the env file and a Markdown file nothing reads
// stay ignored, and the matcher matches neither input.
func TestCollectFiles_AGeneratorInputIsReadWhateverThePatternsSay(t *testing.T) {
	fsys := fstest.MapFS{
		"kustomization.yaml": {Data: []byte("configMapGenerator:\n- name: site\n" +
			"  files: [docs/guide.md]\n  envs: [config/site.env]\n" +
			"generatorOptions:\n  disableNameSuffixHash: true\n")},
		"docs/guide.md":    {Data: []byte("# guide\n")},
		"docs/notes.md":    {Data: []byte("# notes\n")},
		"config/site.env":  {Data: []byte("COLOR=blue\n")},
		"config/rotate.sh": {Data: []byte("#!/bin/sh\n")},
	}
	scan := collectFilesIgnoring(fsys, []string{"config/"})
	var inputs []string
	for _, f := range scan.InputFiles {
		inputs = append(inputs, f.Path)
	}
	if strings.Join(inputs, ",") != "config/site.env,docs/guide.md" {
		t.Errorf("both inputs are read; inputs = %v", inputs)
	}
	if len(scan.Foreign) != 0 {
		t.Errorf("nothing is foreign: the script and the notes stay ignored; foreign = %+v", scan.Foreign)
	}
	for _, p := range []string{"docs/guide.md", "config/site.env"} {
		if by := scan.Ignore.Describe(p, false); by != "" {
			t.Errorf("%s is an input, which no pattern matches; it is matched by %s", p, by)
		}
	}
	if scan.Ignore.Describe("docs/notes.md", false) == "" {
		t.Error("a Markdown file nothing reads stays under the default pattern")
	}
}

// TestIgnoreMatcher_PatternVerdictIgnoresExemptions pins the difference a report relies on: the
// lines alone can decide to ignore an operator file or a generator input, which Match never ignores.
func TestIgnoreMatcher_PatternVerdictIgnoresExemptions(t *testing.T) {
	m, issues := ParseIgnorePatterns([]string{"", "# a comment", "*.yaml", "!keep.yaml", "/config/"})
	if len(issues) != 1 {
		t.Fatalf("issues = %+v, want the one refusal of *.yaml", issues)
	}
	m = m.WithInputs([]string{"config/app.properties"})

	defaults := len(DefaultIgnoredFiles())
	assertDefaultsThenEntries(t, m.Lines(), defaults, "*.yaml", "!keep.yaml", "/config/")

	cases := []struct {
		path        string
		wantLine    int
		wantIgnores bool
		wantMatch   bool
	}{
		{path: "deploy.yaml", wantLine: defaults, wantIgnores: true, wantMatch: true},
		{path: "keep.yaml", wantLine: defaults + 1, wantIgnores: false},
		// Match matches the operator's file too: ClassifyEntry decides it before the patterns.
		{path: ".sops.yaml", wantLine: defaults, wantIgnores: true, wantMatch: true},
		{path: "config/app.properties", wantLine: defaults + 2, wantIgnores: true},
		{path: "notes.txt", wantLine: -1},
	}
	for _, tc := range cases {
		line, ignores := m.PatternVerdict(tc.path, false)
		if line != tc.wantLine || ignores != tc.wantIgnores {
			t.Errorf("PatternVerdict(%q) = %d, %v; want %d, %v", tc.path, line, ignores, tc.wantLine, tc.wantIgnores)
		}
		if got := m.Match(tc.path, false); got != tc.wantMatch {
			t.Errorf("Match(%q) = %v, want %v", tc.path, got, tc.wantMatch)
		}
	}
	if !m.LineMatches(defaults+1, "keep.yaml", false) || m.LineMatches(defaults+1, "deploy.yaml", false) {
		t.Error("LineMatches: the \"!\" line should match keep.yaml only")
	}
	if !NeverIgnored("sub/.sops.yaml") || NeverIgnored("app.sops.yaml") {
		t.Error("NeverIgnored: the bare .sops.yaml config only")
	}
}

// assertDefaultsThenEntries asserts the matcher's lines are the defaults, then entries.
func assertDefaultsThenEntries(t *testing.T, lines []IgnoreLine, defaults int, entries ...string) {
	t.Helper()
	if len(lines) != defaults+len(entries) {
		t.Fatalf("lines = %+v, want %d defaults then %v", lines, defaults, entries)
	}
	for i, l := range lines {
		if l.Default != (i < defaults) {
			t.Errorf("line %d %q: Default = %v", i, l.Pattern, l.Default)
		}
		if i >= defaults && l.Pattern != entries[i-defaults] {
			t.Errorf("line %d = %q, want %q", i, l.Pattern, entries[i-defaults])
		}
	}
}
