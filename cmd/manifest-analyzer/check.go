// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/onboarding"
)

// columnPadding is the space between the columns of a table in the text report.
const columnPadding = 2

// checkArgs are the inputs of --mode check.
type checkArgs struct {
	repoRoot   string
	configPath string
	ignore     []string
	strict     bool
	selfURLs   []string
	format     string
	cluster    *onboarding.Cluster
}

// runCheck runs the offline check and prints its report. The exit code is the report's: the
// operation decides it, so the text, JSON and YAML views cannot disagree about it. A file or a
// repository root that cannot be read is a usage error.
func runCheck(args checkArgs, stdout, stderr io.Writer) int {
	content, err := os.ReadFile(args.configPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: read --gittarget: %v\n", err)
		return exitUsage
	}
	report, err := onboarding.Check(context.Background(), onboarding.CheckOptions{
		RepoRoot: args.repoRoot, ConfigPath: args.configPath, Config: content,
		ExtraIgnore: args.ignore, Strict: args.strict, SelfURLs: args.selfURLs, Cluster: args.cluster,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	switch args.format {
	case "json":
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(report)
	case "yaml":
		var out []byte
		if out, err = yaml.Marshal(report); err == nil {
			_, err = stdout.Write(out)
		}
	default:
		renderCheckText(stdout, report)
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	return report.ExitCode
}

// renderCheckText prints the report for a person, in the design's order: the configuration, each
// file's answer, what the repository says about the folder, coverage, the folder checks, keeping in
// sync, and what remains.
func renderCheckText(w io.Writer, r *onboarding.CheckReport) {
	fmt.Fprintf(w, "Check of %s against %s\n", r.ConfigFile, r.RepoRoot)
	renderConfiguration(w, r)
	if r.GitTarget != nil && r.GitTarget.FolderExists {
		renderFiles(w, r)
		renderRepository(w, r)
		renderCoverage(w, r)
	}
	if r.GitTarget != nil {
		renderFolderChecks(w, r)
		renderKeepingInSync(w, r)
	}
	section := 6
	if r.Estimate != nil {
		renderEstimate(w, r.Estimate)
		section++
	}
	renderRemaining(w, r, section)
	renderResult(w, r)
}

// renderEstimate prints the first sync the cluster's live objects give, under each mode: removals
// and changes by file, additions by object.
func renderEstimate(w io.Writer, e *onboarding.EstimateReport) {
	fmt.Fprintln(w, "\n6. A first sync, estimated from the cluster")
	fmt.Fprintf(w, "  It holds %s.\n", e.Note)
	for _, inc := range e.Incomplete {
		fmt.Fprintf(w, "  incomplete: %s\n", inc)
	}
	for _, n := range e.NotWatched {
		fmt.Fprintf(w, "  not watched: %s\n", n)
	}
	for _, est := range e.Estimates {
		fmt.Fprintf(w, "  Under %q (%s):\n", est.Mode, est.Status)
		renderFiles := func(verb string, files []onboarding.FileEstimate) {
			for _, f := range files {
				fmt.Fprintf(w, "    %-8s %s: %s\n", verb, f.Path, strings.Join(f.Documents, ", "))
			}
		}
		renderFiles("removes", est.Removals)
		renderFiles("changes", est.Changes)
		renderFiles("skips", est.Skipped)
		for _, a := range est.Additions {
			fmt.Fprintf(w, "    %-8s %s\n", "adds", a)
		}
		if len(est.Removals)+len(est.Changes)+len(est.Additions)+len(est.Skipped) == 0 {
			fmt.Fprintln(w, "    nothing changes")
		}
		if est.Retained > 0 {
			fmt.Fprintf(w, "    keeps %s that \"Always\" would remove\n", plural(est.Retained, "document"))
		}
	}
	for _, u := range e.Undecided {
		fmt.Fprintf(w, "  undecided: %s\n", u)
	}
	for _, l := range e.LiveLabels {
		fmt.Fprintf(w, "  live labels: %s\n", l)
	}
}

func renderConfiguration(w io.Writer, r *onboarding.CheckReport) {
	if t := r.GitTarget; t != nil {
		mode := fmt.Sprintf("%q", t.PruneMode)
		if !t.PruneModeSet {
			mode += " (the default)"
		}
		fmt.Fprintf(w, "\nGitTarget %s: folder %s, prune mode %s\n", qualified(t.Namespace, t.Name), t.Folder, mode)
	}
	for _, rule := range r.WatchRules {
		refused := ""
		if rule.Refused {
			refused = " (refused by the operator: it watches nothing)"
		}
		fmt.Fprintf(w, "WatchRule %s%s\n", qualified(rule.Namespace, rule.Name), refused)
		for _, item := range rule.Items {
			fmt.Fprintf(w, "  rules[%d]: %s\n", item.Index, describeScope(item))
			if len(item.UnknownResources) > 0 {
				fmt.Fprintf(w, "    names a resource no known type has: %s (a typo, or a type only the cluster "+
					"can name)\n", strings.Join(item.UnknownResources, ", "))
			}
		}
	}
	for _, doc := range r.NotChecked {
		fmt.Fprintf(w, "Not checked: %s\n", doc)
	}
	renderCluster(w, r)
	if len(r.ConfigErrors) > 0 {
		fmt.Fprintf(
			w,
			"\nConfiguration errors (%d): the API server or the operator refuses these\n",
			len(r.ConfigErrors),
		)
		for _, e := range r.ConfigErrors {
			if e.Object != "" {
				fmt.Fprintf(w, "  %s: %s\n", e.Object, e.Message)
			} else {
				fmt.Fprintf(w, "  %s\n", e.Message)
			}
		}
	}
}

// renderCluster names the cluster the check read, and the reads of it that failed.
func renderCluster(w io.Writer, r *onboarding.CheckReport) {
	if r.Cluster != nil {
		fmt.Fprintf(w, "Cluster: %s, %s\n", r.Cluster.Name, r.Cluster.Note)
	}
	for _, e := range r.ClusterErrors {
		fmt.Fprintf(w, "Cluster error: %s\n", e)
	}
}

// describeScope says what one rule item watches.
func describeScope(item onboarding.RuleScope) string {
	what := strings.Join(item.Resources, ", ")
	if len(item.APIGroups) > 0 {
		what += fmt.Sprintf(" (apiGroups %s)", strings.Join(quoteAll(item.APIGroups), ", "))
	}
	where := "the namespace it is applied into"
	switch item.SourceNamespace {
	case "":
	case "*":
		where = "every namespace"
	default:
		where = fmt.Sprintf("%q", item.SourceNamespace)
	}
	which := "every object"
	if item.Selector != "" {
		which = "objects matching " + item.Selector
	}
	return fmt.Sprintf("%s in %s, %s", what, where, which)
}

func renderFiles(w io.Writer, r *onboarding.CheckReport) {
	fmt.Fprintln(w, "\n1. Files")
	tw := tabwriter.NewWriter(w, 0, 0, columnPadding, ' ', 0)
	grouped := map[string]int{}
	for _, f := range r.Files {
		if f.ViaFolder != "" {
			grouped[f.ViaFolder]++
		}
	}
	shown := map[string]bool{}
	for _, f := range r.Files {
		switch {
		case f.ViaFolder != "":
			if shown[f.ViaFolder] {
				continue
			}
			shown[f.ViaFolder] = true
			fmt.Fprintf(
				tw,
				"  ignored\t%s/ (%s)\tby %s\n",
				f.ViaFolder,
				plural(grouped[f.ViaFolder], "file"),
				lineName(f.Line),
			)
		case f.Answer == onboarding.FileIgnored:
			fmt.Fprintf(tw, "  ignored\t%s\tby %s\n", f.Path, lineName(f.Line))
		default:
			fmt.Fprintf(tw, "  %s\t%s\t%s\n", f.Answer, f.Path, f.Detail)
		}
	}
	_ = tw.Flush()
	if len(r.Files) == 0 {
		fmt.Fprintln(w, "  the folder holds no file")
	}
	fmt.Fprintln(w, "  Ignore lines:")
	for _, l := range r.IgnoreLines {
		if l.Source == "default" && len(l.Matches) == 0 {
			continue // the defaults that match nothing are noise here; the JSON lists them
		}
		fmt.Fprintf(w, "    %s: %s\n", lineName(&l.LineRef), describeLine(l))
		for _, f := range l.ReadBy {
			fmt.Fprintf(w, "      %s is read by %s\n", f.Path, strings.Join(f.Readers, "; "))
		}
	}
}

// renderRepository prints what the repository says about the folder: its builds, what they read
// outside it, and who applies it.
func renderRepository(w io.Writer, r *onboarding.CheckReport) {
	fmt.Fprintln(w, "\n2. What the repository says about the folder")
	for _, b := range r.Builds {
		if b.Error != "" {
			fmt.Fprintf(w, "  The kustomize build of %s fails: %s\n", b.Dir, b.Error)
			continue
		}
		fmt.Fprintf(w, "  The kustomize build of %s renders %s\n", b.Dir, plural(b.Objects, "object"))
	}
	if reads := r.BuildReads; reads != nil && len(reads.Outside) > 0 {
		fmt.Fprintf(w, "  It reads outside the folder: %s\n", strings.Join(reads.Outside, ", "))
	}
	if r.AppliedBy == nil {
		return
	}
	if len(r.AppliedBy.Appliers) == 0 {
		fmt.Fprintln(w, "  Applied by: no Flux or Argo CD object in the analyzed repository applies the folder")
		return
	}
	fmt.Fprintln(w, "  Applied by:")
	for _, a := range r.AppliedBy.Appliers {
		parts := []string{string(a.Applies)}
		if len(a.Paths) > 0 {
			parts = append(parts, "path "+strings.Join(a.Paths, ", "))
		}
		if len(a.Transforms) > 0 {
			parts = append(parts, "sets "+strings.Join(a.Transforms, ", "))
		}
		if a.Reason != "" {
			parts = append(parts, a.Reason)
		}
		fmt.Fprintf(w, "    %s: %s\n", a.Name, strings.Join(parts, "; "))
	}
}

// describeLine says what a line does.
func describeLine(l onboarding.LineAnswer) string {
	if l.Note == "" {
		verb := "ignores"
		if l.Negation {
			verb = "takes back"
		}
		return fmt.Sprintf("%s %s", verb, plural(len(l.Decides), "file"))
	}
	if len(l.NotDecided) == 0 {
		return l.Note
	}
	reasons := map[string][]string{}
	var order []string
	for _, e := range l.NotDecided {
		if _, seen := reasons[e.Reason]; !seen {
			order = append(order, e.Reason)
		}
		reasons[e.Reason] = append(reasons[e.Reason], e.Path)
	}
	parts := make([]string, 0, len(order))
	for _, reason := range order {
		parts = append(parts, fmt.Sprintf("%s (%s)", reason, strings.Join(reasons[reason], ", ")))
	}
	return l.Note + ": " + strings.Join(parts, "; ")
}

func renderCoverage(w io.Writer, r *onboarding.CheckReport) {
	fmt.Fprintf(w, "\n3. Coverage, by the labels in Git (prune mode %q)\n", r.GitTarget.PruneMode)
	failed := false
	for _, b := range r.Builds {
		if b.Error != "" {
			failed = true
			fmt.Fprintf(w, "  the kustomize build of %s fails: what it renders, and its coverage, is unknown\n", b.Dir)
		}
	}
	if len(r.Coverage) == 0 && !failed {
		fmt.Fprintln(w, "  the folder holds no manifest")
	}
	tw := tabwriter.NewWriter(w, 0, 0, columnPadding, ' ', 0)
	marked := false
	for _, c := range r.Coverage {
		mark := " "
		if c.PruneSensitive {
			mark, marked = "*", true
		}
		detail := coverageDetailText(c, len(r.Builds) > 1)
		fmt.Fprintf(tw, " %s %s\t%s\t%s %s\t%s\n", mark, coverageLabel(c.Answer), c.Path, c.Kind,
			qualified(c.Namespace, c.Name), detail)
	}
	_ = tw.Flush()
	if marked {
		fmt.Fprintln(
			w,
			"  * changes meaning under \"Always\": the live object's labels, not the labels in Git, decide; "+
				"only an estimate from the cluster gives the action",
		)
	}
	if len(r.Types) > 0 {
		fmt.Fprintln(w, "  Resource names:")
		for _, t := range r.Types {
			fmt.Fprintf(w, "    %s %s: %s\n", t.APIVersion, t.Kind, describeType(t))
		}
	}
}

// coverageDetailText is a coverage row's effect and reason, the generator that renders it, and, when
// the folder has several builds, the build.
func coverageDetailText(c onboarding.ManifestCoverage, nameBuild bool) string {
	var parts []string
	for _, p := range []string{c.Effect, c.Reason} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if c.Generator != "" {
		parts = append(parts, "generated by "+c.Generator)
	}
	if c.Build != "" && nameBuild {
		parts = append(parts, "rendered by the build of "+c.Build)
	}
	return strings.Join(parts, "; ")
}

// coverageLabel names a coverage answer for a person.
func coverageLabel(a onboarding.CoverageAnswer) string {
	switch a {
	case onboarding.CoverageSelected:
		return "selected"
	case onboarding.CoverageNotSelected:
		return "not selected"
	case onboarding.CoverageOutside:
		return "outside every rule"
	case onboarding.CoverageUnknown:
		return "unknown"
	default:
		return string(a)
	}
}

// describeType says where a resource name came from.
func describeType(t onboarding.TypeAnswer) string {
	if !t.Known {
		return "unknown: " + t.Reason + describeServed(t)
	}
	scope := "namespaced"
	if !t.Namespaced {
		scope = "cluster-scoped"
	}
	var text string
	switch t.Source {
	case onboarding.SourceRepositoryCRD:
		text = fmt.Sprintf("%s, %s, from the CRD in %s", t.Resource, scope, t.SourcePath)
	case onboarding.SourceBuiltinTable:
		text = fmt.Sprintf("%s, %s, from the built-in table", t.Resource, scope)
	case onboarding.SourceDiscovery:
		text = fmt.Sprintf("%s, %s, from the cluster's discovery", t.Resource, scope)
	default:
		text = fmt.Sprintf("%s, %s", t.Resource, scope)
	}
	return text + describeServed(t)
}

// describeServed says what the cluster says of a type, "" when the check read no cluster.
func describeServed(t onboarding.TypeAnswer) string {
	if t.Served == "" {
		return ""
	}
	text := "; " + string(t.Served)
	if t.ServedDetail != "" {
		text += ": " + t.ServedDetail
	}
	return text
}

func renderFolderChecks(w io.Writer, r *onboarding.CheckReport) {
	fmt.Fprintln(w, "\n4. Folder checks")
	if r.FolderChecks.Status == onboarding.CheckPassed {
		fmt.Fprintln(w, "  Folder checks pass with these patterns for this checkout.")
		return
	}
	for _, ref := range r.FolderChecks.Refusals {
		if ref.Path != "" {
			fmt.Fprintf(w, "  %s: %s\n", ref.Path, ref.Message)
		} else {
			fmt.Fprintf(w, "  %s\n", ref.Message)
		}
	}
}

func renderKeepingInSync(w io.Writer, r *onboarding.CheckReport) {
	fmt.Fprintln(w, "\n5. Keeping the folder in sync (spec.prune.mode \"Always\")")
	for _, c := range r.KeepingInSync.Circumstances {
		fmt.Fprintf(w, "  %s %s: %s", checkbox(c.Status), c.Name, c.Status)
		if c.Detail != "" {
			fmt.Fprintf(w, "; %s", c.Detail)
		}
		fmt.Fprintln(w)
	}
	if r.KeepingInSync.Warning != "" {
		fmt.Fprintf(w, "  Warning: %s\n", r.KeepingInSync.Warning)
	}
	fmt.Fprintf(w, "  %s\n", capitalize(r.KeepingInSync.Advice))
}

// checkbox draws a circumstance's status: checked, missing, or a question.
func checkbox(status onboarding.CircumstanceStatus) string {
	switch status {
	case onboarding.CircumstanceMet:
		return "[x]"
	case onboarding.CircumstanceMissing:
		return "[ ]"
	case onboarding.CircumstanceUnknown, onboarding.CircumstanceConfirm:
		return "[?]"
	default:
		return "[?]"
	}
}

func renderRemaining(w io.Writer, r *onboarding.CheckReport, section int) {
	if len(r.Remaining) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%d. What remains\n", section)
	for _, item := range r.Remaining {
		fmt.Fprintf(w, "  - %s\n", item)
	}
}

func renderResult(w io.Writer, r *onboarding.CheckReport) {
	var failed []string
	for _, c := range r.Checks {
		if c.Status == onboarding.CheckFailed {
			failed = append(failed, c.Name)
		}
	}
	sort.Strings(failed)
	switch r.ExitCode {
	case onboarding.ExitPassed:
		fmt.Fprintln(w, "\nResult: passed (exit 0)")
	default:
		fmt.Fprintf(w, "\nResult: failed (exit %d): %s\n", r.ExitCode, describeFailure(r, failed))
	}
}

// describeFailure says which findings decide the exit code.
func describeFailure(r *onboarding.CheckReport, failed []string) string {
	if r.ExitCode == onboarding.ExitInvalid && len(r.ConfigErrors) == 0 {
		return "a read of the cluster failed, so a check you asked for did not run"
	}
	if r.ExitCode == onboarding.ExitInvalid {
		return "the configuration has errors"
	}
	if len(failed) == 0 && r.Strict {
		return "--strict, and a kind or a manifest's coverage is unknown"
	}
	return strings.Join(failed, ", ")
}

// lineName names a line for a person: its pattern and where it came from.
func lineName(l *onboarding.LineRef) string {
	if l == nil {
		return "an ignored folder"
	}
	return fmt.Sprintf("%q (%s)", l.Pattern, l.Source)
}

// qualified is namespace/name, or name.
func qualified(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "/" + name
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func quoteAll(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = fmt.Sprintf("%q", v)
	}
	return out
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
