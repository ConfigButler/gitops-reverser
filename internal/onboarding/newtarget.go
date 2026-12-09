// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// new-target: the GitTarget and WatchRule a team starts from (design: "Generate: create my first
// target"). The operation checks the folder with a GitTarget that has no rule, derives the
// suggested ignore lines and the WatchRule from that check, and checks the generated file again:
// the outcome is that second check's, so what it prints is what check would say of it.

const (
	// commentWidth is the width of a comment's text in the generated file.
	commentWidth = 92
	// minFolderFiles is how many qualifying files a folder holds before it gets one line.
	minFolderFiles = 2
)

// NewTargetOutcome says whether the generated configuration is complete.
type NewTargetOutcome string

const (
	// OutcomeComplete is a GitTarget and a WatchRule with every required field, every manifest of
	// the folder covered, and the folder checks passing for this checkout.
	OutcomeComplete NewTargetOutcome = "complete"
	// OutcomeIncomplete is a draft, with the inputs it still needs.
	OutcomeIncomplete NewTargetOutcome = "incomplete"
)

// NewTargetOptions is what a team supplies. The platform team gives the GitBranch and the
// KubeProvider; the team chooses the name and the folder. Nothing required is invented.
type NewTargetOptions struct {
	// RepoRoot is the repository's root folder on disk.
	RepoRoot string
	// Path is spec.path: the folder, relative to the repository root.
	Path string
	// Name and Namespace are the GitTarget's, and its WatchRule's.
	Name, Namespace string
	// Branch and Provider name the GitBranch and the KubeProvider: "name", in the GitTarget's
	// namespace, or "namespace/name".
	Branch, Provider string
	// Prune is spec.prune.mode, "" to leave it out (the default, "OnEvent").
	Prune string
	// Ignore are the team's own spec.ignoredFiles lines, kept first and in order.
	Ignore []string
	// NoSuggestions leaves the suggested lines out, so a script names exactly the lines it wants.
	NoSuggestions bool
	// Declined are suggested lines the team declined: left out, the others kept with their reasons.
	Declined []string
	// Selector narrows every generated rule to the objects whose labels match, in kubectl's selector
	// syntax ("team=a,tier in (web)"). Never inferred from the labels the folder holds.
	Selector string
	// SelfURLs are the Git URLs that address this repository.
	SelfURLs []string
	// ConfigPath is the file the configuration will be written to, for the next steps; empty when it
	// is printed.
	ConfigPath string
	// Cluster is the cluster to read, nil offline: it names the kinds no offline source does, and the
	// check of the result estimates its first sync.
	Cluster *Cluster
	// ClusterArgs are the command-line flags that named the cluster, repeated in the check command the
	// next steps print, so the check reads the cluster too.
	ClusterArgs []string
}

// InputError is an input new-target needs and did not get, or got in a form it cannot use. Flag
// names the command-line flag that supplies it.
type InputError struct {
	Flag    string
	Message string
}

func (e *InputError) Error() string { return fmt.Sprintf("--%s: %s", e.Flag, e.Message) }

// SuggestedLine is one suggested spec.ignoredFiles line, with why, and what it matches in this
// checkout.
type SuggestedLine struct {
	Line   string `json:"line"`
	Reason string `json:"reason"`
	// Matches are the files the line ignores in this checkout, relative to the folder.
	Matches []string `json:"matches"`
	// Folder says the line names a folder: it also matches files added there later.
	Folder bool `json:"folder,omitempty"`
}

// NotSuggested is a refused file that a line could clear and that gets none, with why.
type NotSuggested struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// NewTargetReport is the generated configuration, and what the check of it found.
type NewTargetReport struct {
	RepoRoot string           `json:"repoRoot"`
	Folder   string           `json:"folder"`
	Outcome  NewTargetOutcome `json:"outcome"`
	// Missing are the inputs an incomplete draft still needs.
	Missing []string `json:"missing"`
	// SuggestedIgnoredFiles are the suggested lines, in the order the GitTarget lists them.
	SuggestedIgnoredFiles []SuggestedLine `json:"suggestedIgnoredFiles"`
	// NotSuggested are the refused files that get no line, each with why.
	NotSuggested []NotSuggested `json:"notSuggested,omitempty"`
	// Manifests is the GitTarget and, when there is a rule to generate, the WatchRule, as YAML with
	// the explanations as comments: the file the team edits and applies.
	Manifests string `json:"manifests"`
	// NextSteps are what the team and the platform team do before the GitTarget works.
	NextSteps []string `json:"nextSteps"`
	// Check is the check of the generated file.
	Check *CheckReport `json:"check"`
	// ExitCode is 0 for a complete configuration, 1 for an incomplete draft, and 2 for one the API
	// server or the operator refuses.
	ExitCode int `json:"exitCode"`
}

// NewTarget generates the GitTarget and WatchRule for a folder, and checks them. The error is an
// *InputError for a missing or malformed input, or an I/O error; every finding about the folder is
// in the report.
func NewTarget(ctx context.Context, opts NewTargetOptions) (*NewTargetReport, error) {
	selector, err := opts.validate()
	if err != nil {
		return nil, err
	}
	resolver, err := newTypeResolver(os.DirFS(opts.RepoRoot))
	if err != nil {
		return nil, err
	}
	draft := newDraft(opts, selector)
	if opts.Cluster != nil {
		if draft.view, err = newClusterView(opts.Cluster); err != nil {
			return nil, fmt.Errorf("discovery of %s: %w", opts.Cluster.Name, err)
		}
	}
	first, graph, err := inspect(ctx, draft.checkOptions(opts, draft.render(nil, nil, nil)))
	if err != nil {
		return nil, err
	}
	resolver.cluster = draft.view.source() // the check read where the KubeProvider's cluster is
	report := &NewTargetReport{
		RepoRoot: opts.RepoRoot, Folder: targetFolder(opts.Path), Missing: []string{},
		SuggestedIgnoredFiles: []SuggestedLine{}, NextSteps: []string{},
	}
	if graph != nil && !opts.NoSuggestions {
		report.SuggestedIgnoredFiles, report.NotSuggested = suggest(first, graph)
		report.SuggestedIgnoredFiles = slices.DeleteFunc(report.SuggestedIgnoredFiles, func(l SuggestedLine) bool {
			return slices.Contains(opts.Declined, l.Line)
		})
	}
	items := draft.rules(first.Coverage, resolver)
	manifests := draft.render(report.SuggestedIgnoredFiles, items.items, items.comments)
	final, _, err := inspect(ctx, draft.checkOptions(opts, manifests))
	if err != nil {
		return nil, err
	}
	report.Check = final
	matchesFromCheck(report.SuggestedIgnoredFiles, final)
	report.Missing = missingInputs(final, items, opts.Selector != "")
	report.Outcome = OutcomeComplete
	report.ExitCode = ExitPassed
	if len(report.Missing) > 0 {
		report.Outcome, report.ExitCode = OutcomeIncomplete, ExitFailed
	}
	if final.ExitCode == ExitInvalid {
		report.ExitCode = ExitInvalid
	}
	report.NextSteps = nextSteps(opts, final, items)
	report.Manifests = string(draft.render(report.SuggestedIgnoredFiles, items.items, items.comments)) +
		trailer(report)
	return report, nil
}

// validate refuses a missing input, and parses the selector.
func (opts NewTargetOptions) validate() (*metav1.LabelSelector, error) {
	required := []struct{ flag, value string }{
		{"path", opts.Path}, {"name", opts.Name}, {"namespace", opts.Namespace},
		{"branch", opts.Branch}, {"provider", opts.Provider},
	}
	for _, r := range required {
		if strings.TrimSpace(r.value) == "" {
			return nil, &InputError{Flag: r.flag, Message: "required: GitOps Reverser invents none of these"}
		}
	}
	for _, ref := range []struct{ flag, value string }{{"branch", opts.Branch}, {"provider", opts.Provider}} {
		if _, _, err := splitRef(ref.value); err != nil {
			return nil, &InputError{Flag: ref.flag, Message: err.Error()}
		}
	}
	switch configv1alpha3.PruneMode(opts.Prune) {
	case "", configv1alpha3.PruneAlways, configv1alpha3.PruneOnEvent, configv1alpha3.PruneNever:
	default:
		return nil, &InputError{Flag: "prune", Message: fmt.Sprintf(
			"%q is not a prune mode: want Always, OnEvent or Never", opts.Prune)}
	}
	if strings.TrimSpace(opts.Selector) == "" {
		return nil, nil //nolint:nilnil // no selector: every object
	}
	selector, err := metav1.ParseToLabelSelector(opts.Selector)
	if err != nil {
		return nil, &InputError{Flag: "selector", Message: err.Error()}
	}
	return selector, nil
}

// splitRef reads "name" or "namespace/name".
func splitRef(ref string) (string, string, error) {
	parts := strings.Split(strings.TrimSpace(ref), "/")
	switch {
	case len(parts) == 1 && parts[0] != "":
		return "", parts[0], nil
	case len(parts) == 2 && parts[0] != "" && parts[1] != "":
		return parts[0], parts[1], nil
	default:
		return "", "", fmt.Errorf("%q is not name or namespace/name", ref)
	}
}

// draft is the configuration being generated.
type draft struct {
	opts     NewTargetOptions
	selector *metav1.LabelSelector
	// view is the cluster's discovery, read once for both checks; nil offline.
	view *clusterView
}

func newDraft(opts NewTargetOptions, selector *metav1.LabelSelector) draft {
	return draft{opts: opts, selector: selector}
}

// checkOptions checks content, the generated file.
func (d draft) checkOptions(opts NewTargetOptions, content []byte) CheckOptions {
	name := opts.ConfigPath
	if name == "" {
		name = "the generated configuration"
	}
	return CheckOptions{
		RepoRoot: opts.RepoRoot, ConfigPath: name, Config: content, SelfURLs: opts.SelfURLs, Cluster: opts.Cluster,
		view: d.view,
	}
}

// ruleItem is one generated rule item: the types of one API group in one namespace.
type ruleItem struct {
	namespace string
	group     string
	resources []string
	// counts are how many objects of each resource the folder holds there.
	counts map[string]int
}

// draftRules are the generated rule items, and what the folder holds that no item can cover.
type draftRules struct {
	items    []ruleItem
	comments []string
	// clusterScoped are the cluster-scoped types the folder holds: a ClusterWatchRule watches them.
	clusterScoped []string
}

// rules derives the rule items from the coverage of the folder under a GitTarget with no rule: every
// object outside every rule, of a known namespaced type, in a known namespace. An object of unknown
// coverage gets no item; the rescan reports it.
func (d draft) rules(cov []ManifestCoverage, resolver *typeResolver) draftRules {
	c := newItemCollector()
	for _, row := range cov {
		c.add(row, resolver)
	}
	out := draftRules{clusterScoped: sortedSet(c.clusterScoped), items: c.sorted(d.opts.Namespace)}
	out.comments = d.itemComments(out.items)
	return out
}

// itemCollector groups the objects of the folder into rule items, once per object.
type itemCollector struct {
	byKey         map[[2]string]*ruleItem
	seen          map[string]struct{}
	clusterScoped map[string]struct{}
}

func newItemCollector() *itemCollector {
	return &itemCollector{
		byKey: map[[2]string]*ruleItem{}, seen: map[string]struct{}{}, clusterScoped: map[string]struct{}{},
	}
}

// add counts one coverage row: outside every rule, rendered, and of a known type.
func (c *itemCollector) add(row ManifestCoverage, resolver *typeResolver) {
	if row.NotRendered || row.Answer != CoverageOutside {
		return
	}
	id := strings.Join([]string{row.APIVersion, row.Kind, row.Namespace, row.Name}, "|")
	if _, dup := c.seen[id]; dup {
		return
	}
	c.seen[id] = struct{}{}
	typ := resolver.resolve(row.APIVersion, row.Kind)
	if excluded, _ := notMirrored(typ); !typ.Known || excluded {
		return // the rescan names it: a kind with no name, or one the operator never mirrors
	}
	group := ""
	if gv, err := schema.ParseGroupVersion(row.APIVersion); err == nil {
		group = gv.Group
	}
	if !typ.Namespaced {
		c.clusterScoped[qualifiedResource(typ.Resource, group)] = struct{}{}
		return
	}
	if row.Namespace == "" {
		return
	}
	k := [2]string{row.Namespace, group}
	item := c.byKey[k]
	if item == nil {
		item = &ruleItem{namespace: row.Namespace, group: group, counts: map[string]int{}}
		c.byKey[k] = item
	}
	if item.counts[typ.Resource] == 0 {
		item.resources = append(item.resources, typ.Resource)
	}
	item.counts[typ.Resource]++
}

// sorted are the items, the GitTarget's own namespace first, then by namespace and group.
func (c *itemCollector) sorted(own string) []ruleItem {
	items := make([]ruleItem, 0, len(c.byKey))
	for _, item := range c.byKey {
		sort.Strings(item.resources)
		items = append(items, *item)
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if (a.namespace == own) != (b.namespace == own) {
			return a.namespace == own
		}
		if a.namespace != b.namespace {
			return a.namespace < b.namespace
		}
		return a.group < b.group
	})
	return items
}

// itemComments explain each item: the first of a namespace states the rule's scope.
func (d draft) itemComments(items []ruleItem) []string {
	which := "every object of its types"
	if d.selector != nil {
		which = "every object of its types whose labels match"
	}
	comments := make([]string, 0, len(items))
	for i, item := range items {
		var comment string
		if i == 0 || item.namespace != items[i-1].namespace {
			comment = fmt.Sprintf("The types the folder holds in %s. A rule watches %s in the namespace, "+
				"not only the folder's. ", item.namespace, which)
		}
		comments = append(comments, comment+"Objects of these types the folder holds: "+countsText(item)+".")
	}
	return comments
}

// qualifiedResource names a resource with its group: "deployments.apps", "namespaces".
func qualifiedResource(resource, group string) string {
	if group == "" {
		return resource
	}
	return resource + "." + group
}

// countsText says how many objects of each resource an item covers: "deployments 2, services 1".
func countsText(item ruleItem) string {
	parts := make([]string, 0, len(item.resources))
	for _, r := range item.resources {
		parts = append(parts, fmt.Sprintf("%s %d", r, item.counts[r]))
	}
	return strings.Join(parts, ", ")
}

// render writes the GitTarget and, when there are items, the WatchRule, with their explanations as
// comments.
func (d draft) render(lines []SuggestedLine, items []ruleItem, comments []string) []byte {
	var b strings.Builder
	d.renderTarget(&b, lines)
	if len(items) > 0 {
		d.renderRule(&b, items, comments)
	}
	return []byte(b.String())
}

// renderTarget writes the GitTarget.
func (d draft) renderTarget(b *strings.Builder, lines []SuggestedLine) {
	o := d.opts
	b.WriteString("apiVersion: configbutler.ai/v1alpha3\nkind: GitTarget\nmetadata:\n")
	fmt.Fprintf(b, "  name: %s\n  namespace: %s\nspec:\n", scalar(o.Name), scalar(o.Namespace))
	fmt.Fprintf(b, "  gitBranchRef: %s\n", refText(o.Branch))
	fmt.Fprintf(b, "  kubeProviderRef: %s\n", refText(o.Provider))
	fmt.Fprintf(b, "  path: %s\n", scalar(o.Path))
	if o.Prune != "" {
		fmt.Fprintf(b, "  prune: {mode: %s}\n", scalar(o.Prune))
	}
	if len(o.Ignore) == 0 && len(lines) == 0 {
		return
	}
	b.WriteString("  ignoredFiles:\n")
	if len(o.Ignore) > 0 {
		b.WriteString("    # Named with --ignore.\n")
	}
	for _, l := range o.Ignore {
		fmt.Fprintf(b, "    - %s\n", scalar(l))
	}
	for _, l := range lines {
		writeComment(b, "    ", suggestionComment(l))
		fmt.Fprintf(b, "    - %s\n", scalar(l.Line))
	}
}

// renderRule writes the WatchRule.
func (d draft) renderRule(b *strings.Builder, items []ruleItem, comments []string) {
	o := d.opts
	b.WriteString("---\napiVersion: configbutler.ai/v1alpha3\nkind: WatchRule\nmetadata:\n")
	fmt.Fprintf(b, "  name: %s\n  namespace: %s\nspec:\n", scalar(o.Name), scalar(o.Namespace))
	fmt.Fprintf(b, "  gitTargetRef: {name: %s}\n  rules:\n", scalar(o.Name))
	var selector []string
	if d.selector != nil {
		raw, _ := yaml.Marshal(d.selector)
		selector = strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	}
	for i, item := range items {
		if i < len(comments) {
			writeComment(b, "    ", comments[i])
		}
		fmt.Fprintf(b, "    - apiGroups: [%s]\n", strconv.Quote(item.group))
		quoted := make([]string, len(item.resources))
		for j, r := range item.resources {
			quoted[j] = scalar(r)
		}
		fmt.Fprintf(b, "      resources: [%s]\n", strings.Join(quoted, ", "))
		if item.namespace != o.Namespace {
			fmt.Fprintf(b, "      sourceNamespace: %s\n", scalar(item.namespace))
		}
		if selector != nil {
			b.WriteString("      objectSelector:\n")
			for _, line := range selector {
				fmt.Fprintf(b, "        %s\n", line)
			}
		}
	}
}

// writeComment writes text as comment lines at indent, wrapped.
func writeComment(b *strings.Builder, indent, text string) {
	for _, line := range wrapComment(text, commentWidth) {
		fmt.Fprintf(b, "%s# %s\n", indent, line)
	}
}

// suggestionComment explains a suggested line.
func suggestionComment(l SuggestedLine) string {
	text := l.Reason + "."
	if len(l.Matches) > 0 {
		text += " Matches today: " + strings.Join(quoteOdd(l.Matches), ", ") + "."
	}
	if l.Folder {
		text += " Also matches files added later."
	}
	return text
}

// refText writes a reference: "{name: main}" or "{name: main, namespace: platform}".
func refText(ref string) string {
	namespace, name, _ := splitRef(ref)
	if namespace == "" {
		return fmt.Sprintf("{name: %s}", scalar(name))
	}
	return fmt.Sprintf("{name: %s, namespace: %s}", scalar(name), scalar(namespace))
}

// plainScalar is a string YAML reads as itself without quotes.
var plainScalar = regexp.MustCompile(`^[A-Za-z/_.][A-Za-z0-9._/-]*$`)

// scalar writes a string as a YAML scalar: plain when YAML reads it back as the same string,
// double-quoted otherwise.
func scalar(s string) string {
	switch strings.ToLower(s) {
	case "y", "n", "yes", "no", "on", "off", "true", "false", "null", "~":
		return strconv.Quote(s)
	}
	if plainScalar.MatchString(s) && !strings.HasPrefix(s, ".") {
		return s
	}
	if s == "." {
		return `"."`
	}
	return strconv.Quote(s)
}

// quoteOdd quotes a path that a comment could misread: one with a space, a "#" or a control
// character.
func quoteOdd(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		if strings.ContainsAny(p, " #\t\r\n") || strconv.Quote(p) != `"`+p+`"` {
			out[i] = strconv.Quote(p)
		} else {
			out[i] = p
		}
	}
	return out
}

// wrapComment wraps text into lines of at most width characters, at spaces.
func wrapComment(text string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && len(line)+1+len(word) > width {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// suggestibleReason is why a refused file's fix is a spec.ignoredFiles line, "" for a refusal
// whose fix is another.
func suggestibleReason(kind string) string {
	return map[string]string{
		string(manifestanalyzer.IssueForeignFile):      "A file GitOps Reverser cannot manage",
		string(manifestanalyzer.IssueForeignSymlink):   "A symbolic link, which GitOps Reverser never follows",
		string(manifestanalyzer.IssueForeignSubmodule): "A Git submodule, which GitOps Reverser cannot manage",
		string(manifestanalyzer.IssueNonKRM):           "YAML with no recognized role",
	}[kind]
}

// suggest proposes a line for each refused file whose fix is a line, and that no build, generator or
// release of the analyzed repository reads. A folder whose every file qualifies gets one line.
// Never a manifest: a manifest's fate is the cluster's.
func suggest(first *CheckReport, graph *folderGraph) ([]SuggestedLine, []NotSuggested) {
	reasons, notSuggested := suggestionReasons(first.FolderChecks.Refusals, graph)
	var lines []SuggestedLine
	covered := map[string]bool{}
	for _, dir := range wholeFolders(first.Files, reasons) {
		lines = append(lines, SuggestedLine{Line: "/" + dir + "/", Folder: true,
			Reason: "A folder of files GitOps Reverser cannot manage; no reader was found in the analyzed repository"})
		for p := range reasons {
			if within(p, dir) {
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
func suggestionReasons(refusals []Refusal, graph *folderGraph) (map[string]string, []NotSuggested) {
	reasons := map[string]string{}
	var notSuggested []NotSuggested
	for _, r := range refusals {
		reason := suggestibleReason(r.Kind)
		if reason == "" || r.Path == "" || !strings.Contains(r.Message, manifestanalyzer.IgnoredFilesField) {
			continue
		}
		if _, done := reasons[r.Path]; done {
			continue
		}
		reasons[r.Path] = ""
		if readers := graph.readersOf(path.Join(graph.folder, r.Path)); len(readers) > 0 {
			notSuggested = append(notSuggested, NotSuggested{Path: r.Path, Reason: fmt.Sprintf(
				"read by %s: ignored, it would fail that reader", strings.Join(readers, "; "))})
			continue
		}
		if !exactLine(r.Path) {
			notSuggested = append(notSuggested, NotSuggested{Path: r.Path,
				Reason: "no anchored line names this path exactly; name it by hand"})
			continue
		}
		reasons[r.Path] = reason + "; no reader was found in the analyzed repository"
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
func wholeFolders(files []FileAnswer, reasons map[string]string) []string {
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
	for _, dir := range sortedSet(candidates) {
		if len(top) > 0 && within(dir, top[len(top)-1]) {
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
func folderQualifies(dir string, files []FileAnswer, reasons map[string]string) bool {
	if !exactLine(dir) {
		return false
	}
	n := 0
	for _, f := range files {
		if !within(f.Path, dir) {
			continue
		}
		switch {
		case reasons[f.Path] != "":
			n++
		case f.Answer == FileIgnored:
		default:
			return false
		}
	}
	return n >= minFolderFiles
}

// matchesFromCheck fills each suggestion's matches from the check of the generated file: what the
// line ignores there, not what it was meant to.
func matchesFromCheck(lines []SuggestedLine, final *CheckReport) {
	for i := range lines {
		lines[i].Matches = []string{}
		for _, l := range final.IgnoreLines {
			if l.Pattern == lines[i].Line && !l.Negation {
				lines[i].Matches = append(lines[i].Matches, l.Decides...)
			}
		}
	}
}

// missingInputs are the inputs an incomplete draft still needs, from the check of the generated file.
func missingInputs(final *CheckReport, rules draftRules, selector bool) []string {
	var out []string
	out = append(out, failedReads(final)...)
	if final.GitTarget == nil {
		return out
	}
	if !final.GitTarget.FolderExists {
		return append(out, fmt.Sprintf("%s is not in this checkout: there is nothing to derive a WatchRule "+
			"from; write it by hand, naming the types the folder will hold", final.GitTarget.Folder))
	}
	for _, r := range final.FolderChecks.Refusals {
		where := r.Path
		if where == "" {
			where = "the folder"
		}
		out = append(out, fmt.Sprintf("a refusal no suggested line clears: %s: %s", where, r.Message))
	}
	for _, t := range final.Types {
		if !t.Known {
			out = append(out, fmt.Sprintf("%s %s (%s) has no known resource name: run with --kubeconfig or "+
				"--api-resources, or add its rule by hand", plural(t.Documents, "document of kind"), t.Kind, t.APIVersion))
		}
	}
	out = append(out, uncoveredInputs(final.Coverage, selector)...)
	if len(rules.clusterScoped) > 0 {
		out = append(out, fmt.Sprintf("cluster-scoped types a WatchRule cannot watch: %s; a ClusterWatchRule "+
			"can, see the next steps", strings.Join(rules.clusterScoped, ", ")))
	}
	if len(rules.items) == 0 && final.GitTarget.FolderExists {
		out = append(out, "no WatchRule: the folder holds no object of a known namespaced type in a known "+
			"namespace, and an empty WatchRule is refused; add its rules by hand")
	}
	return out
}

// failedReads are the configuration errors and the reads of the cluster that failed.
func failedReads(final *CheckReport) []string {
	var out []string
	for _, e := range final.ConfigErrors {
		out = append(out, "a configuration error: "+strings.TrimSpace(e.Object+": "+e.Message))
	}
	for _, e := range final.ClusterErrors {
		out = append(out, "a read of the cluster that failed: "+e)
	}
	if final.Estimate != nil {
		for _, e := range final.Estimate.Incomplete {
			out = append(out, "a collection that could not be read, so the estimate is incomplete: "+e)
		}
	}
	for _, c := range final.Checks {
		if c.Status == CheckFailed && (c.Name == admissionCheckName || strings.HasPrefix(c.Name, "types served")) {
			out = append(out, fmt.Sprintf("what the cluster refuses: %s: %s", c.Name, c.Detail))
		}
	}
	return out
}

// uncoveredInputs groups the objects the generated rules do not cover, by why. A kind with no
// resource name is reported once, as a type, and a cluster-scoped one in the next steps.
func uncoveredInputs(cov []ManifestCoverage, selector bool) []string {
	counts := map[string]int{}
	var order []string
	add := func(reason string) {
		if counts[reason] == 0 {
			order = append(order, reason)
		}
		counts[reason]++
	}
	for _, c := range cov {
		switch {
		case c.NotRendered:
		case c.Answer == CoverageUnknown && strings.HasPrefix(c.Reason, "its kind has no known resource name"):
		case c.Answer == CoverageUnknown:
			add(c.Reason)
		case c.Answer == CoverageNotSelected && selector:
			add("objects whose labels in Git do not match --selector: under \"Always\" their documents may be " +
				"removed")
		case c.Answer == CoverageOutside && strings.HasPrefix(c.Reason, "a cluster-scoped type"):
		case c.Answer == CoverageOutside:
			add(c.Reason)
		}
	}
	out := make([]string, 0, len(order))
	for _, reason := range order {
		out = append(out, fmt.Sprintf("%s (%s)", reason, plural(counts[reason], "object")))
	}
	return out
}

// nextSteps are what the team and the platform team do before the GitTarget works.
func nextSteps(opts NewTargetOptions, final *CheckReport, rules draftRules) []string {
	steps := grantSteps(opts, rules)
	if final.AppliedBy != nil {
		steps = append(steps, applierSteps(opts.Path, final.AppliedBy.Appliers)...)
	}
	if len(rules.clusterScoped) > 0 {
		steps = append(steps, fmt.Sprintf("The folder holds cluster-scoped types (%s): a ClusterWatchRule watches "+
			"them, with the KubeProvider's clusterResources granting each; see docs/configuration.md.",
			strings.Join(rules.clusterScoped, ", ")))
	}
	if len(rules.items) > 0 {
		steps = append(steps, "The WatchRule is a floor: it covers the types the folder holds today. Add the types "+
			"you also mean to mirror.")
	}
	if e := final.Estimate; e != nil && len(e.BeyondFolder) > 0 {
		steps = append(steps, fmt.Sprintf("The rules watch live objects the folder does not hold (%s): the first "+
			"sync adds them. Narrow a rule with --selector, or leave them in.", strings.Join(e.BeyondFolder, ", ")))
	}
	steps = append(steps, keepingInSyncStep(opts, final))
	return append(steps, "After editing, check it again:\n"+CheckCommand(opts))
}

// grantSteps are the grants the KubeProvider and the GitBranch must hold for the GitTarget.
func grantSteps(opts NewTargetOptions, rules draftRules) []string {
	providerNS, provider, _ := splitRef(opts.Provider)
	branchNS, branch, _ := splitRef(opts.Branch)
	if providerNS == "" {
		providerNS = opts.Namespace
	}
	if branchNS == "" {
		branchNS = opts.Namespace
	}
	sources := map[string]struct{}{}
	for _, item := range rules.items {
		if item.namespace != opts.Namespace {
			sources[item.namespace] = struct{}{}
		}
	}
	grant := fmt.Sprintf("The KubeProvider %s/%s's spec.allowedGitTargets must admit GitTargets in %s",
		providerNS, provider, opts.Namespace)
	if len(sources) > 0 {
		grant += fmt.Sprintf(", with sourceNamespaces naming %s besides %s", strings.Join(sortedSet(sources), ", "),
			opts.Namespace)
	}
	if providerNS == opts.Namespace && len(sources) == 0 {
		grant += "; its default grant does, while the list is omitted"
	}
	return []string{grant + ".", fmt.Sprintf("The GitBranch %s/%s's spec.allowedGitTargets must admit "+
		"GitTargets in %s.", branchNS, branch, opts.Namespace)}
}

// CheckCommand is the check command that checks the configuration as new-target did: the same
// file, repository, self URLs and cluster.
func CheckCommand(opts NewTargetOptions) string {
	args := []string{"manifest-analyzer", "check", "--gittarget"}
	if opts.ConfigPath != "" {
		args = append(args, shellQuote(opts.ConfigPath))
	} else {
		args = append(args, "FILE")
	}
	for _, u := range opts.SelfURLs {
		args = append(args, "--self-url", shellQuote(u))
	}
	for _, a := range opts.ClusterArgs {
		args = append(args, shellQuote(a))
	}
	return strings.Join(append(args, shellQuote(opts.RepoRoot)), " ")
}

// applierSteps name the claim that lets GitOps Reverser coordinate with each applier of the folder.
func applierSteps(folder string, appliers []ApplierAnswer) []string {
	var out []string
	for _, a := range appliers {
		claim, guide := "a FluxClaim", "docs/bi-directional-flux.md"
		if a.Kind == "Application" {
			claim, guide = "an ArgoCDClaim", "docs/bi-directional-argocd.md"
		}
		if a.Kind != "Kustomization" && a.Kind != "Application" {
			continue
		}
		verb := "applies " + folder
		if a.Applies == ApplierMayApply {
			verb = "may apply " + folder + " (" + a.Reason + ")"
		}
		out = append(out, fmt.Sprintf("%s %s. To let GitOps Reverser coordinate with it, add %s and "+
			"spec.applierClaimRef: see %s.", a.Name, verb, claim, guide))
	}
	return out
}

// keepingInSyncStep says when "Always" is the best way to hold the folder, from the check.
func keepingInSyncStep(opts NewTargetOptions, final *CheckReport) string {
	var parts []string
	for _, c := range final.KeepingInSync.Circumstances {
		parts = append(parts, fmt.Sprintf("%s (%s)", c.Name, c.Status))
	}
	text := fmt.Sprintf("Keeping %s in sync (spec.prune.mode: Always) is the best way when every circumstance "+
		"holds: %s.", targetFolder(opts.Path), strings.Join(parts, "; "))
	switch {
	case final.KeepingInSync.Warning != "":
		text += " Warning: " + final.KeepingInSync.Warning + "."
	case opts.Prune == "":
		text += " Until they do, keep the default, \"OnEvent\", which removes nothing by inference."
	}
	return text
}

// trailer is the outcome, what is missing and the next steps, as comments after the manifests.
func trailer(r *NewTargetReport) string {
	var b strings.Builder
	if r.Outcome == OutcomeComplete {
		writeComment(&b, "", "A complete configuration: every manifest of the folder is covered, and the folder "+
			"checks pass for this checkout.")
	} else {
		b.WriteString("# An incomplete draft. It still needs:\n")
		for _, m := range r.Missing {
			writeItem(&b, m)
		}
	}
	for _, n := range r.NotSuggested {
		writeItem(&b, fmt.Sprintf("no line suggested for %s: %s", n.Path, n.Reason))
	}
	b.WriteString("# Next steps:\n")
	for _, s := range r.NextSteps {
		writeItem(&b, s)
	}
	return b.String()
}

// writeItem writes one bulleted comment, wrapped. A line after the first newline is a command,
// written as it is.
func writeItem(b *strings.Builder, text string) {
	text, command, hasCommand := strings.Cut(text, "\n")
	defer func() {
		if hasCommand {
			// A path can hold a line break; in a comment it must not end the comment.
			fmt.Fprintf(b, "#     %s\n", strings.NewReplacer("\n", `\n`, "\r", `\r`).Replace(command))
		}
	}()
	for i, line := range wrapComment(text, commentWidth) {
		if i == 0 {
			fmt.Fprintf(b, "# - %s\n", line)
		} else {
			fmt.Fprintf(b, "#   %s\n", line)
		}
	}
}

// shellQuote quotes s for a POSIX shell, when it needs it.
func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// sortedSet is the keys of a set, sorted.
func sortedSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// plural is "1 object" or "3 objects".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// IsInputError reports an error that names a missing or malformed input.
func IsInputError(err error) bool {
	var input *InputError
	return errors.As(err, &input)
}
