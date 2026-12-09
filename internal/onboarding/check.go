// SPDX-License-Identifier: Apache-2.0

// Package onboarding holds the operations of the onboarding CLI (manifest-analyzer): each takes
// what a team supplies, reads the repository through the operator's own scanner, and returns a
// structured result holding every decision. The text a person reads and the JSON and YAML a tool
// reads are views of that result, rendered by the command; nothing here prints or asks.
//
// It is a package of its own, beside internal/manifestanalyzer rather than in it, because it reads
// the GitTarget and WatchRule API and the CRD schemas, which the scanner the operator runs on its
// write path has no use for; and internal, because no tool outside this repository reads its
// results yet. See docs/design/onboarding-cli-improvements.md.
package onboarding

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// Exit codes of a check, as the design's "When check fails" table gives them. When several findings
// apply, the highest wins.
const (
	// ExitPassed is a check with no failure.
	ExitPassed = 0
	// ExitFailed is a refusal in the folder checks, or under strict an unknown kind or a manifest
	// outside every rule or of unknown coverage.
	ExitFailed = 1
	// ExitInvalid is a configuration the API server or the operator refuses, or a file that does
	// not parse.
	ExitInvalid = 2
)

// CheckStatus is the status of one check of the report.
type CheckStatus string

const (
	// CheckPassed is a check that ran and found nothing wrong.
	CheckPassed CheckStatus = "passed"
	// CheckFailed is a check that ran and found something wrong.
	CheckFailed CheckStatus = "failed"
	// CheckNotPerformed is a check this run did not make: a check only the cluster can make.
	CheckNotPerformed CheckStatus = "not performed"
	// CheckUnknown is a check that ran without the evidence to answer.
	CheckUnknown CheckStatus = "unknown"
)

// CheckOptions is what a check reads.
type CheckOptions struct {
	// RepoRoot is the repository's root folder on disk.
	RepoRoot string
	// ConfigPath names the configuration file, for the report.
	ConfigPath string
	// Config is the file's content: the GitTarget, and the WatchRules that name it.
	Config []byte
	// ExtraIgnore are lines tried after the file's spec.ignoredFiles, without editing the file.
	ExtraIgnore []string
	// Strict fails the check on an unknown kind, or a manifest outside every rule or of unknown
	// coverage.
	Strict bool
}

// CheckReport is the answer to "does my configuration still work?", for the repository as checked
// out and the file as written.
type CheckReport struct {
	ConfigFile string `json:"configFile"`
	RepoRoot   string `json:"repoRoot"`
	Strict     bool   `json:"strict"`
	// GitTarget is the file's GitTarget, when it has exactly one.
	GitTarget *TargetSummary `json:"gitTarget,omitempty"`
	// WatchRules are the file's WatchRules that name the GitTarget.
	WatchRules []RuleSummary `json:"watchRules,omitempty"`
	// NotChecked names the file's other documents, which this check does not read.
	NotChecked []string `json:"notChecked,omitempty"`
	// ConfigErrors are the settings the API server or the operator refuses.
	ConfigErrors []ConfigError `json:"configErrors"`
	// Files are the folder's files, each with its effective answer; IgnoreLines are the lines, each
	// with what it matches and decides.
	Files       []FileAnswer `json:"files"`
	IgnoreLines []LineAnswer `json:"ignoreLines"`
	// Types are the kinds the folder holds, each with its resource name and where it came from.
	Types []TypeAnswer `json:"types"`
	// Coverage is the coverage of each manifest.
	Coverage []ManifestCoverage `json:"coverage"`
	// FolderChecks are the refusals the folder rule makes, with the folder's lines.
	FolderChecks FolderChecks `json:"folderChecks"`
	// KeepingInSync is the four circumstances under which prune mode "Always" is the best way.
	KeepingInSync KeepingInSync `json:"keepingInSync"`
	// Remaining is what the check could not tell, and the checks it did not make.
	Remaining []string `json:"remaining"`
	// Checks are the checks, each with its status.
	Checks []CheckResult `json:"checks"`
	// ExitCode is the check's outcome: ExitPassed, ExitFailed or ExitInvalid.
	ExitCode int `json:"exitCode"`
}

// TargetSummary is the GitTarget as the check read it.
type TargetSummary struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	// Path is spec.path; Folder is it as a slash path relative to the repository root.
	Path   string `json:"path"`
	Folder string `json:"folder"`
	// FolderExists says the folder is in the checkout. The operator creates a folder that is not.
	FolderExists bool `json:"folderExists"`
	// PruneMode is the effective spec.prune.mode; PruneModeSet says the file sets it.
	PruneMode    configv1alpha3.PruneMode `json:"pruneMode"`
	PruneModeSet bool                     `json:"pruneModeSet"`
}

// RuleSummary is one WatchRule, with what each of its items watches.
type RuleSummary struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	// Refused says the operator refuses the whole rule, so it watches nothing.
	Refused bool        `json:"refused,omitempty"`
	Items   []RuleScope `json:"items"`
}

// FolderChecks is the outcome of the folder rule with the folder's lines, for this checkout.
type FolderChecks struct {
	Status   CheckStatus `json:"status"`
	Refusals []Refusal   `json:"refusals"`
}

// Refusal is one refusal of the folder checks, with its fix in the message.
type Refusal struct {
	Kind    string `json:"kind"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

// CheckResult is one check with its status.
type CheckResult struct {
	Name   string      `json:"name"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail,omitempty"`
}

// Check checks the configuration the team will apply against the repository, offline. The error is
// only for I/O: a repository root that cannot be read. Every finding about the configuration or the
// folder is in the report.
func Check(ctx context.Context, opts CheckOptions) (*CheckReport, error) {
	info, err := os.Stat(opts.RepoRoot)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("not a directory: %s", opts.RepoRoot)
	}
	report := &CheckReport{
		ConfigFile: opts.ConfigPath, RepoRoot: opts.RepoRoot, Strict: opts.Strict,
		ConfigErrors: []ConfigError{}, Files: []FileAnswer{}, IgnoreLines: []LineAnswer{},
		Types: []TypeAnswer{}, Coverage: []ManifestCoverage{}, Remaining: []string{},
		FolderChecks: FolderChecks{Status: CheckNotPerformed, Refusals: []Refusal{}},
	}
	cfg := readConfiguration(ctx, opts.Config)
	report.ConfigErrors = append(report.ConfigErrors, cfg.errors...)
	report.NotChecked = cfg.notChecked
	if cfg.target != nil && validTargetPath(cfg.target.Spec.Path) {
		if err := checkFolder(ctx, report, cfg, opts); err != nil {
			return nil, err
		}
	}
	finish(report)
	return report, nil
}

// checkFolder fills in everything the folder answers: the files and lines, the types, the coverage,
// the folder checks and the keeping-in-sync checklist.
func checkFolder(ctx context.Context, report *CheckReport, cfg configuration, opts CheckOptions) error {
	target := cfg.target
	repo := os.DirFS(opts.RepoRoot)
	resolver, err := newTypeResolver(repo)
	if err != nil {
		return err
	}
	folder := targetFolder(target.Spec.Path)
	summary := &TargetSummary{
		Name: target.Name, Namespace: target.Namespace, Path: target.Spec.Path, Folder: folder,
		PruneMode: target.EffectivePruneMode(),
	}
	summary.PruneModeSet = target.Spec.Prune != nil && target.Spec.Prune.Mode != ""
	report.GitTarget = summary
	for _, wr := range cfg.rules {
		report.WatchRules = append(report.WatchRules, RuleSummary{
			Name: wr.rule.Name, Namespace: wr.rule.Namespace, Refused: wr.refused,
			Items: scopes(wr, target, resolver),
		})
	}

	lines, sources := ignoreEntries(target.Spec.IgnoredFiles, opts.ExtraIgnore)
	report.ConfigErrors = append(report.ConfigErrors, cliLineErrors(opts.ExtraIgnore)...)

	dir := filepath.Join(opts.RepoRoot, filepath.FromSlash(folder))
	info, statErr := os.Stat(dir)
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		report.FolderChecks.Status = CheckPassed
		report.Remaining = append(report.Remaining, fmt.Sprintf(
			"%s is not in this checkout: the operator creates it, so there is nothing to check yet", folder))
		report.KeepingInSync = keepingInSync(target, nil, true, true, nil)
		return nil
	case statErr != nil:
		return statErr
	case !info.IsDir():
		report.ConfigErrors = append(report.ConfigErrors, ConfigError{
			Object:  objectName("GitTarget", target.Namespace, target.Name),
			Message: fmt.Sprintf("spec.path %q is a file in this checkout, not a folder", target.Spec.Path),
		})
		return nil
	}
	summary.FolderExists = true

	fsys := os.DirFS(dir)
	scan := manifestanalyzer.CollectFolder(fsys, lines)
	store := manifestanalyzer.BuildStoreFromScan(ctx, scan, nil, manifestanalyzer.WriterAllowlist())
	acceptance := manifestanalyzer.Accept(store, manifestanalyzer.AcceptancePolicy{
		Allowlist: manifestanalyzer.WriterAllowlist(),
	})
	report.FolderChecks = folderChecks(acceptance)
	issues := map[string]string{}
	for _, r := range report.FolderChecks.Refusals {
		if _, seen := issues[r.Path]; !seen && r.Path != "" {
			issues[r.Path] = r.Message
		}
	}
	explained := explainFiles(fsys, scan, store, issues, sources)
	report.Files, report.IgnoreLines = explained.files, explained.lines

	files := make(map[string][]byte, len(scan.YAMLFiles))
	for _, f := range scan.YAMLFiles {
		files[f.Path] = f.Content
	}
	report.Coverage = coverage(coverageInput{
		store: store, files: files, target: target, rules: cfg.rules, resolver: resolver,
		pruneMode: summary.PruneMode,
	})
	report.Types = typeAnswers(store, resolver)
	plain := len(store.Kustomizations) == 0 && len(store.Charts) == 0 && !store.RootChart
	report.KeepingInSync = keepingInSync(target, report.Coverage, plain,
		report.FolderChecks.Status == CheckPassed, report.Types)
	report.Remaining = append(report.Remaining, repositoryRemaining(report.Coverage, store)...)
	return nil
}

// ignoreEntries are the lines the folder is scanned with, the file's spec.ignoredFiles then the
// --ignore lines, and the source of each active one, in the matcher's order.
func ignoreEntries(spec, extra []string) ([]string, []string) {
	lines := make([]string, 0, len(spec)+len(extra))
	var sources []string
	for i, entry := range spec {
		lines = append(lines, entry)
		if _, active := manifestanalyzer.ActiveIgnoreEntry(entry); active {
			sources = append(sources, fmt.Sprintf("spec.ignoredFiles[%d]", i))
		}
	}
	for _, entry := range extra {
		lines = append(lines, entry)
		if _, active := manifestanalyzer.ActiveIgnoreEntry(entry); active {
			sources = append(sources, "--ignore")
		}
	}
	return lines, sources
}

// cliLineErrors are the --ignore lines the denylist refuses. The file's own lines are refused by the
// GitTarget schema, which holds the same list.
func cliLineErrors(extra []string) []ConfigError {
	var out []ConfigError
	for _, entry := range extra {
		line, active := manifestanalyzer.ActiveIgnoreEntry(entry)
		if active && manifestanalyzer.IsCatastrophicIgnorePattern(line) {
			out = append(out, ConfigError{Object: "--ignore", Message: fmt.Sprintf(
				"%q matches every file or every manifest, which spec.ignoredFiles refuses", line)})
		}
	}
	return out
}

// folderChecks projects the acceptance gate. The denylist's refusal of a line is a configuration
// error, reported as one, so it is left out here.
func folderChecks(acc manifestanalyzer.Acceptance) FolderChecks {
	out := FolderChecks{Status: CheckPassed, Refusals: []Refusal{}}
	for _, issue := range acc.Issues {
		if issue.Kind == manifestanalyzer.IssueIgnoreShadowsManaged &&
			issue.Path == manifestanalyzer.IgnoredFilesField {
			continue
		}
		out.Refusals = append(out.Refusals, Refusal{Kind: string(issue.Kind), Path: issue.Path, Message: issue.Message})
	}
	if len(out.Refusals) > 0 {
		out.Status = CheckFailed
	}
	return out
}

// typeAnswers resolves every kind the folder holds, once per apiVersion and kind.
func typeAnswers(store *manifestanalyzer.ManifestStore, resolver *typeResolver) []TypeAnswer {
	counts := map[[2]string]int{}
	for _, fm := range store.FilesByPath {
		for _, dm := range fm.Documents {
			counts[[2]string{dm.ManifestIdentity.APIVersion, dm.ManifestIdentity.Kind}]++
		}
	}
	out := make([]TypeAnswer, 0, len(counts))
	for key, n := range counts {
		answer := resolver.resolve(key[0], key[1])
		answer.Documents = n
		out = append(out, answer)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].APIVersion < out[j].APIVersion
	})
	return out
}

// repositoryRemaining is what the repository could not tell this check.
func repositoryRemaining(cov []ManifestCoverage, store *manifestanalyzer.ManifestStore) []string {
	var out []string
	rendered := 0
	for _, c := range cov {
		if c.Answer == CoverageUnknown && !c.NotRendered && len(c.Rules) == 0 &&
			store.ListedByKustomization(c.Path) {
			rendered++
		}
	}
	if rendered > 0 {
		out = append(
			out,
			countDetail(rendered, "manifest a kustomize build renders", "manifests a kustomize build renders")+
				": this check does not read the build's output, so its coverage is unknown",
		)
	}
	if len(store.Kustomizations) > 0 {
		out = append(out, "the objects a kustomize generator renders are not listed: this check does not "+
			"read the build's output")
	}
	out = append(out, "who applies the folder, and any transform the applier injects (targetNamespace, "+
		"postBuild), was not looked up")
	return out
}

// clusterChecks are the checks only the cluster can make, listed as not performed.
func clusterChecks() []CheckResult {
	return []CheckResult{
		{Name: "types served by the cluster", Status: CheckNotPerformed,
			Detail: "a resource name from the built-in table or a repository CRD says nothing about the cluster"},
		{Name: "the KubeProvider and GitBranch admit this GitTarget, and grant each source namespace",
			Status: CheckNotPerformed},
		{Name: "the live objects' labels, which the selectors match", Status: CheckNotPerformed,
			Detail: "coverage here reads the labels in Git"},
		{Name: "objects another applier owns, which the sweep leaves alone", Status: CheckNotPerformed},
		{Name: "the objects each rule watches beyond the folder", Status: CheckNotPerformed},
		{Name: "an estimate of the first sync", Status: CheckNotPerformed},
	}
}

// finish computes the checks and the exit code from the findings.
func finish(r *CheckReport) {
	configStatus := CheckPassed
	if len(r.ConfigErrors) > 0 {
		configStatus = CheckFailed
	}
	r.Checks = append(r.Checks, CheckResult{Name: "configuration", Status: configStatus})
	if r.GitTarget == nil {
		r.ExitCode = ExitInvalid
		return
	}
	n := countFindings(r)
	r.Checks = append(r.Checks,
		CheckResult{Name: "folder checks", Status: r.FolderChecks.Status},
		CheckResult{Name: "resource names", Status: statusOf(0, n.unknownKinds),
			Detail: countDetail(n.unknownKinds, "kind is unknown", "kinds are unknown")},
		CheckResult{Name: "coverage", Status: statusOf(n.outside, n.unknownCoverage),
			Detail: coverageDetail(n.outside, n.unknownCoverage)},
	)
	r.Checks = append(r.Checks, clusterChecks()...)
	for _, c := range clusterChecks() {
		r.Remaining = append(r.Remaining, "not performed: "+c.Name)
	}
	r.ExitCode = exitCode(r, n)
}

// findings counts what --strict fails on.
type findings struct {
	unknownKinds, outside, unknownCoverage int
}

// countFindings counts the unknown kinds, and the manifests outside every rule or of unknown coverage.
func countFindings(r *CheckReport) findings {
	var n findings
	for _, t := range r.Types {
		if !t.Known {
			n.unknownKinds++
		}
	}
	for _, c := range r.Coverage {
		switch c.Answer {
		case CoverageOutside:
			n.outside++
		case CoverageUnknown:
			n.unknownCoverage++
		case CoverageSelected, CoverageNotSelected:
		}
	}
	return n
}

// exitCode is the highest code a finding earns: a configuration error over a folder refusal or a
// --strict finding, over nothing.
func exitCode(r *CheckReport, n findings) int {
	switch {
	case len(r.ConfigErrors) > 0:
		return ExitInvalid
	case r.FolderChecks.Status == CheckFailed:
		return ExitFailed
	case r.Strict && (n.unknownKinds > 0 || n.outside > 0 || n.unknownCoverage > 0):
		return ExitFailed
	default:
		return ExitPassed
	}
}

// statusOf is failed when something failed, else unknown when something lacked evidence.
func statusOf(failed, unknown int) CheckStatus {
	switch {
	case failed > 0:
		return CheckFailed
	case unknown > 0:
		return CheckUnknown
	default:
		return CheckPassed
	}
}

// countDetail says how many, or nothing for none.
func countDetail(n int, one, many string) string {
	switch n {
	case 0:
		return ""
	case 1:
		return "1 " + one
	default:
		return fmt.Sprintf("%d %s", n, many)
	}
}

// coverageDetail says how many manifests are outside every rule or of unknown coverage.
func coverageDetail(outside, unknown int) string {
	parts := []string{}
	if s := countDetail(outside, "manifest is outside every rule", "manifests are outside every rule"); s != "" {
		parts = append(parts, s)
	}
	if s := countDetail(unknown, "manifest is of unknown coverage", "manifests are of unknown coverage"); s != "" {
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}
