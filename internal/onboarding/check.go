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
	"path"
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
	// SelfURLs are the Git URLs that address this repository. A Flux or Argo CD object whose source
	// is another URL reads another repository, so whether it applies the folder is unknown.
	SelfURLs []string
	// Cluster is the cluster to read, nil to check offline: the types it serves, the KubeProvider
	// and GitBranch, and the live objects of every collection the rules watch, for the estimate.
	Cluster *Cluster

	// view is the cluster's discovery, read already: new-target reads it once for its checks.
	view *clusterView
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
	// Coverage is the coverage of each manifest, and of each object the folder's builds render.
	Coverage []ManifestCoverage `json:"coverage"`
	// Builds are the kustomize builds the operator makes of the folder, each with what it renders
	// or why it fails; BuildReads the files they read outside the folder.
	Builds     []BuildAnswer `json:"builds,omitempty"`
	BuildReads *BuildReads   `json:"buildReads,omitempty"`
	// AppliedBy are the Flux and Argo CD objects of the repository that apply the folder, or may.
	AppliedBy *AppliedBy `json:"appliedBy,omitempty"`
	// FolderChecks are the refusals the folder rule makes, with the folder's lines.
	FolderChecks FolderChecks `json:"folderChecks"`
	// KeepingInSync is the four circumstances under which prune mode "Always" is the best way.
	KeepingInSync KeepingInSync `json:"keepingInSync"`
	// Remaining is what the check could not tell, and the checks it did not make.
	Remaining []string `json:"remaining"`
	// Cluster is the cluster the check read, nil offline; ClusterErrors are the reads of it that
	// failed, a check the person asked for that did not run.
	Cluster       *ClusterSummary `json:"cluster,omitempty"`
	ClusterErrors []string        `json:"clusterErrors,omitempty"`
	// Estimate is what a first sync would do to the folder, from the live objects of every collection
	// the rules watch; nil when the check read no object.
	Estimate *EstimateReport `json:"estimate,omitempty"`
	// EstimateWithheld says why a check that read a cluster gives no estimate: the rules watch another
	// cluster, or the operator would write nothing.
	EstimateWithheld string `json:"estimateWithheld,omitempty"`
	// Checks are the checks, each with its status.
	Checks []CheckResult `json:"checks"`

	// admission is the admission check, when the check read the cluster's objects.
	admission *CheckResult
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
	report, _, err := inspect(ctx, opts)
	return report, err
}

// inspect is Check, with the graph of the folder when the check read the folder: what the report
// does not carry, and new-target asks.
func inspect(ctx context.Context, opts CheckOptions) (*CheckReport, *folderGraph, error) {
	info, err := os.Stat(opts.RepoRoot)
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("not a directory: %s", opts.RepoRoot)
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
	if opts.view == nil && opts.Cluster != nil {
		if opts.view, err = newClusterView(opts.Cluster); err != nil {
			report.ClusterErrors = append(
				report.ClusterErrors,
				fmt.Sprintf("discovery of %s: %v", opts.Cluster.Name, err),
			)
		}
	}
	if opts.view != nil {
		opts.view.locateSource(ctx, cfg.target)
		report.Cluster = opts.view.summary()
	}
	var graph *folderGraph
	if cfg.target != nil && validTargetPath(cfg.target.Spec.Path) {
		if graph, err = checkFolder(ctx, report, cfg, opts); err != nil {
			return nil, nil, err
		}
	}
	finish(report, clusterChecks(opts.view, report, cfg))
	return report, graph, nil
}

// checkFolder fills in everything the folder answers: the files and lines, the types, the coverage,
// the folder checks and the keeping-in-sync checklist. The graph is nil when the folder is not in
// the checkout.
func checkFolder(ctx context.Context, report *CheckReport, cfg configuration, opts CheckOptions) (
	*folderGraph, error,
) {
	target := cfg.target
	repo := os.DirFS(opts.RepoRoot)
	resolver, err := newTypeResolver(repo)
	if err != nil {
		return nil, err
	}
	resolver.cluster = opts.view.source()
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
		absentFolder(ctx, report, cfg, opts, folder)
		return nil, nil //nolint:nilnil // the folder is not in the checkout: there is no graph of it
	case statErr != nil:
		return nil, statErr
	case !info.IsDir():
		report.ConfigErrors = append(report.ConfigErrors, ConfigError{
			Object:  objectName("GitTarget", target.Namespace, target.Name),
			Message: fmt.Sprintf("spec.path %q is a file in this checkout, not a folder", target.Spec.Path),
		})
		return nil, nil //nolint:nilnil // a file, not a folder: a configuration error, and no graph
	}
	summary.FolderExists = true

	fsys := os.DirFS(dir)
	scan, graph, store, err := scanFolder(ctx, fsys, folder, lines, opts)
	if err != nil {
		return nil, err
	}
	report.Builds, report.BuildReads, report.AppliedBy = graph.builds, &graph.reads, &graph.applied
	acceptance := manifestanalyzer.Accept(store, manifestanalyzer.AcceptancePolicy{
		Allowlist: manifestanalyzer.WriterAllowlist(),
	})
	acceptance = withDocumentNamespaces(acceptance, store, target, cfg.rules)
	report.FolderChecks = folderChecks(acceptance)
	explained := explainFiles(fsys, scan, store, refusalsByPath(report.FolderChecks), sources)
	report.Files, report.IgnoreLines = explained.files, explained.lines
	for i := range report.IgnoreLines {
		report.IgnoreLines[i].ReadBy = ignoredFilesRead(report.IgnoreLines[i], graph)
	}

	files := make(map[string][]byte, len(scan.YAMLFiles))
	for _, f := range scan.YAMLFiles {
		files[f.Path] = f.Content
	}
	report.Coverage = coverage(coverageInput{
		store: store, files: files, target: target, rules: cfg.rules, resolver: resolver,
		pruneMode: summary.PruneMode, graph: graph,
	})
	report.Types = typeAnswers(store, graph.rendered, resolver)
	if opts.view != nil {
		checkCluster(ctx, report, estimateInput{
			view: opts.view, target: target, rules: cfg.rules, scan: scan, graph: graph, cov: report.Coverage,
			resolver: resolver,
		}, true)
	}
	mirror := mirrorEvidenceOf(store, report.Coverage, report.FolderChecks.Status == CheckPassed, graph)
	report.KeepingInSync = keepingInSync(target, report.Coverage, mirror, report.Types, report)
	report.Remaining = append(report.Remaining, repositoryRemaining(graph)...)
	return graph, nil
}

// absentFolder answers a folder that is not in the checkout: nothing to check in it, but the cluster
// may refuse the GitTarget whatever the folder holds, so an absent folder does not skip the admission.
func absentFolder(ctx context.Context, report *CheckReport, cfg configuration, opts CheckOptions, folder string) {
	if opts.view != nil {
		checkCluster(ctx, report, estimateInput{view: opts.view, target: cfg.target, rules: cfg.rules}, false)
	}
	report.FolderChecks.Status = CheckPassed
	report.Remaining = append(report.Remaining, fmt.Sprintf(
		"%s is not in this checkout: the operator creates it, so there is nothing to check yet", folder))
	report.KeepingInSync = keepingInSync(cfg.target, nil,
		manifestanalyzer.MirrorEvidence{Accepted: true, ReadsComplete: true}, nil, report)
}

// checkCluster asks the operator's admission, and, with withEstimate and when the cluster's objects
// can be listed, estimates the first sync of every collection the admission grants. An admission
// that could not be read gives no estimate: its scope is unknown. Nor does a KubeProvider of another
// cluster, whose objects this one does not hold, or a folder the writer refuses for its namespaces.
func checkCluster(ctx context.Context, report *CheckReport, in estimateInput, withEstimate bool) {
	adm, allows, err := in.view.admit(ctx, in.target, in.rules)
	report.admission = &adm
	if err != nil {
		report.ClusterErrors = append(report.ClusterErrors, err.Error())
		report.admission.Status, report.admission.Detail = CheckUnknown, "the read failed; see the cluster errors"
		return
	}
	if in.view.c.Dynamic == nil {
		return
	}
	report.EstimateWithheld = in.view.elsewhere
	if report.EstimateWithheld == "" {
		report.EstimateWithheld = sourceNamespacesRefusal(in.target, in.rules)
	}
	if report.EstimateWithheld != "" {
		report.Remaining = append(report.Remaining, "no estimate of the first sync: "+report.EstimateWithheld)
		return
	}
	if withEstimate {
		in.allowsNamespace = allows
		report.Estimate = estimate(ctx, in)
	}
}

// refusalsByPath is the first refusal of each file, by its path.
func refusalsByPath(checks FolderChecks) map[string]string {
	issues := map[string]string{}
	for _, r := range checks.Refusals {
		if _, seen := issues[r.Path]; !seen && r.Path != "" {
			issues[r.Path] = r.Message
		}
	}
	return issues
}

// scanFolder scans the folder with its lines, builds the graph of the repository, and builds the
// folder's store over the graph's builds, as the writer does.
func scanFolder(ctx context.Context, fsys fs.FS, folder string, lines []string, opts CheckOptions) (
	manifestanalyzer.FolderScan, *folderGraph, *manifestanalyzer.ManifestStore, error,
) {
	scan := manifestanalyzer.CollectFolder(fsys, lines)
	graph, err := newFolderGraph(opts.RepoRoot, folder, opts.SelfURLs, func(rel string) string {
		return manifestanalyzer.LeftOut(rel, scan.Ignore)
	})
	if err != nil {
		return scan, nil, nil, err
	}
	store := manifestanalyzer.BuildStoreFromScan(ctx, scan, nil, manifestanalyzer.WriterAllowlist(),
		manifestanalyzer.WithBuilds(graph.storeBuilds()))
	return scan, graph, store, nil
}

// ignoredFilesRead are the files a line ignores that something in the repository reads: the line
// still decides, but the team should know a build or an applier reads the file.
func ignoredFilesRead(l LineAnswer, graph *folderGraph) []FileReaders {
	if l.Negation {
		return nil
	}
	var out []FileReaders
	for _, p := range l.Decides {
		if readers := graph.readersOf(path.Join(graph.folder, p)); len(readers) > 0 {
			out = append(out, FileReaders{Path: p, Readers: readers})
		}
	}
	return out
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

// withDocumentNamespaces adds the writer's refusal of a namespace-free folder that holds a document of
// another namespace than its one source namespace. Like the writer, it judges nothing when the
// target is not declared namespace-free, when no single source namespace reaches it (that
// configuration is refused on its own, sourceNamespacesRefusal), or when no rule names the target:
// its own namespace then only stands in for the source namespace.
func withDocumentNamespaces(
	acc manifestanalyzer.Acceptance,
	store *manifestanalyzer.ManifestStore,
	target *configv1alpha3.GitTarget,
	rules []*watchRule,
) manifestanalyzer.Acceptance {
	declared := declaredNamespace(target, rules)
	if declared == "" || reachingNamespaces(target, rules).Assumed {
		return acc
	}
	if issues := manifestanalyzer.DocumentInOtherNamespaceRefusal(store, declared); len(issues) > 0 {
		acc.Accepted = false
		acc.Issues = append(acc.Issues, issues...)
	}
	return acc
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

// typeAnswers resolves every kind the folder holds or its builds render, once per apiVersion and
// kind. Documents counts the folder's documents of the kind: a kind only a generator renders has
// none.
func typeAnswers(
	store *manifestanalyzer.ManifestStore,
	rendered []renderedObject,
	resolver *typeResolver,
) []TypeAnswer {
	counts := map[[2]string]int{}
	for _, fm := range store.FilesByPath {
		for _, dm := range fm.Documents {
			counts[[2]string{dm.ManifestIdentity.APIVersion, dm.ManifestIdentity.Kind}]++
		}
	}
	for _, o := range rendered {
		key := [2]string{o.ev.Object.GetAPIVersion(), o.ev.Object.GetKind()}
		if _, held := counts[key]; !held {
			counts[key] = 0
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

// repositoryRemaining is what the repository could not tell this check: the objects that may apply
// the folder, and where the graph is blind about it.
func repositoryRemaining(graph *folderGraph) []string {
	var out []string
	for _, a := range graph.applied.Appliers {
		if a.Applies == ApplierMayApply {
			out = append(out, fmt.Sprintf("%s may apply the folder: %s", a.Name, a.Reason))
		}
	}
	out = append(out, graph.gaps...)
	return out
}

// appliedByCheck is the check of who applies the folder.
func appliedByCheck(a *AppliedBy) CheckResult {
	c := CheckResult{Name: "who applies the folder", Status: CheckPassed}
	var names []string
	for _, applier := range a.Appliers {
		if applier.Applies == ApplierApplies {
			names = append(names, applier.Name)
		}
	}
	switch {
	case !a.Complete:
		c.Status = CheckUnknown
		c.Detail = "an object whose source is not known to be this repository may apply it; see what remains"
	case len(names) == 0:
		c.Detail = "no Flux or Argo CD object in the analyzed repository applies it"
	default:
		c.Detail = strings.Join(names, "; ")
	}
	return c
}

// finish computes the checks and the exit code from the findings; cluster are the checks only the
// cluster can make.
func finish(r *CheckReport, cluster []CheckResult) {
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
		coverageCheck(n),
	)
	if r.AppliedBy != nil {
		r.Checks = append(r.Checks, appliedByCheck(r.AppliedBy))
	}
	r.Checks = append(r.Checks, cluster...)
	clusterFailed := false
	for _, c := range cluster {
		switch c.Status {
		case CheckNotPerformed:
			r.Remaining = append(r.Remaining, "not performed: "+c.Name)
		case CheckUnknown:
			r.Remaining = append(r.Remaining, fmt.Sprintf("unknown: %s: %s", c.Name, c.Detail))
		case CheckFailed:
			r.Remaining = append(r.Remaining, fmt.Sprintf("failed: %s: %s", c.Name, c.Detail))
			clusterFailed = true
		case CheckPassed:
		}
	}
	r.ExitCode = exitCode(r, n)
	if clusterFailed && r.ExitCode == ExitPassed {
		r.ExitCode = ExitFailed // the cluster refuses what the file asks: a type, or the admission
	}
}

// coverageCheck is the coverage check: failed for a manifest outside every rule, unknown for one of
// unknown coverage or a build that fails, so that what it renders is not known.
func coverageCheck(n findings) CheckResult {
	c := CheckResult{Name: "coverage", Status: statusOf(n.outside, n.unknownCoverage+n.failedBuilds),
		Detail: coverageDetail(n.outside, n.unknownCoverage)}
	if n.failedBuilds > 0 {
		c.Detail = strings.TrimPrefix(c.Detail+"; "+countDetail(n.failedBuilds, "kustomize build fails",
			"kustomize builds fail")+", so what it renders is unknown", "; ")
	}
	return c
}

// findings counts what --strict fails on.
type findings struct {
	unknownKinds, outside, unknownCoverage, failedBuilds int
}

// countFindings counts the unknown kinds, and the manifests outside every rule or of unknown coverage.
func countFindings(r *CheckReport) findings {
	var n findings
	for _, t := range r.Types {
		if !t.Known {
			n.unknownKinds++
		}
	}
	for _, b := range r.Builds {
		if b.Error != "" {
			n.failedBuilds++
		}
	}
	for _, c := range distinctObjects(r.Coverage) {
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

// distinctObjects are the coverage rows of distinct objects: two builds of the folder that render
// one base render one object of the cluster, and it is counted once.
func distinctObjects(cov []ManifestCoverage) []ManifestCoverage {
	seen := map[string]struct{}{}
	out := make([]ManifestCoverage, 0, len(cov))
	for _, c := range cov {
		key := strings.Join([]string{c.APIVersion, c.Kind, c.Namespace, c.Name, string(c.Answer)}, "|")
		if c.Build == "" {
			key = fmt.Sprintf("%s|%s#%d", key, c.Path, c.DocumentIndex)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	return out
}

// exitCode is the highest code a finding earns: a configuration error over a folder refusal or a
// --strict finding, over nothing.
func exitCode(r *CheckReport, n findings) int {
	switch {
	case len(r.ConfigErrors) > 0 || len(r.ClusterErrors) > 0:
		return ExitInvalid
	case r.Estimate != nil && len(r.Estimate.Incomplete) > 0:
		return ExitInvalid
	case r.FolderChecks.Status == CheckFailed:
		return ExitFailed
	case r.Strict && (n.unknownKinds > 0 || n.outside > 0 || n.unknownCoverage > 0 || n.failedBuilds > 0):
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
