// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/onboarding"
	"github.com/ConfigButler/gitops-reverser/internal/repograph"
)

// The guided setup (design: "The front door: a guided setup"): the conversation a project generator
// holds, one question at a time, each with a default, asking the operations for every answer. It
// decides nothing the operations do not: scan-repo lists the folders, new-target generates and
// checks the configuration. Questions go to stderr, and stdout carries nothing; the one file it
// writes is written after the last question.

// initArgs are the inputs of init: new-target's, each pre-answering its question.
type initArgs struct {
	nt         newTargetArgs
	cluster    clusterArgs
	yes        bool
	accessible bool
	format     string
}

func initCommand(env *commandEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init <repo-root>",
		Short: "The guided setup: choose a folder, and write its GitTarget and WatchRule after a few questions",
		Long: "init asks, one question at a time, what new-target needs: the folder, the names, the GitBranch and " +
			"KubeProvider the platform team gave you, the files to leave alone, what the rules watch, and whether " +
			"to keep the folder fully in sync. Each answer has a flag; a flag given is a question not asked. It " +
			"scans again with your answers, writes one file, and prints the new-target command that gives the " +
			"same answers. Without a terminal it asks nothing and behaves as new-target.",
		Args: oneDirectory("repository root"),
	}
	var a initArgs
	a.nt.flags(cmd, false)
	a.cluster.flags(cmd)
	cmd.Flags().BoolVar(&a.yes, "yes", false, "accept every default without asking; never chooses prune mode "+
		"Always, which only --prune sets")
	cmd.Flags().BoolVar(&a.accessible, "accessible", os.Getenv("ACCESSIBLE") != "", "ask plain line prompts, for "+
		"screen readers (also with the ACCESSIBLE environment variable)")
	format := formatFlag(cmd, "text", "json", "yaml")
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if err := checkFormat(*format, "text", "json", "yaml"); err != nil {
			return err
		}
		var err error
		if a.nt.opts.Cluster, err = a.cluster.cluster(env.newCluster); err != nil {
			return err
		}
		a.nt.opts.ClusterArgs = a.cluster.args()
		a.nt.opts.RepoRoot, a.format = args[0], *format
		set := map[string]bool{}
		c.Flags().Visit(func(f *pflag.Flag) { set[f.Name] = true })
		*env.code = runInit(a, set, env)
		return nil
	}
	return cmd
}

// runInit holds the conversation, or, without a terminal, runs new-target.
func runInit(a initArgs, set map[string]bool, env *commandEnv) int {
	if !a.yes && !env.terminal() {
		if missing := missingFlags(a.nt.opts); len(missing) > 0 {
			fmt.Fprintf(env.stderr, "error: init asks only on a terminal; without one, give %s\n",
				strings.Join(missing, ", "))
			return exitUsage
		}
		a.nt.format = a.format
		return runNewTarget(a.nt, env.stdout, env.stderr)
	}
	var ask asker = defaultsAsker{}
	if !a.yes {
		ask = &huhAsker{in: env.stdin, out: env.stderr, accessible: a.accessible}
	}
	s := &setup{args: a, set: set, ask: ask, env: env}
	code, err := s.run(context.Background())
	if errors.Is(err, huh.ErrUserAborted) {
		fmt.Fprintln(env.stderr, "Canceled: nothing was written.")
		return exitUsage
	}
	if err != nil {
		fmt.Fprintf(env.stderr, "error: %v\n", err)
		return exitUsage
	}
	return code
}

// missingFlags names the required inputs no flag gave.
func missingFlags(o onboarding.NewTargetOptions) []string {
	var out []string
	for _, r := range []struct{ flag, value string }{
		{"--path", o.Path}, {"--name", o.Name}, {"--namespace", o.Namespace}, {"--branch", o.Branch},
		{"--provider", o.Provider},
	} {
		if strings.TrimSpace(r.value) == "" {
			out = append(out, r.flag)
		}
	}
	return out
}

// choice is one option of a question.
type choice struct {
	key, value string
	selected   bool
}

// asker asks the questions. Every value holds the default when asked, and the answer after.
type asker interface {
	selectOne(title, description string, options []choice, value *string) error
	input(title, description string, value *string, validate func(string) error) error
	multi(title, description string, options []choice, values *[]string) error
	confirm(title, description string, value *bool) error
	note(title, body string) error
}

// huhAsker asks with Huh, in its normal or its accessible mode.
type huhAsker struct {
	in         io.Reader
	out        io.Writer
	accessible bool
	// ended records that the input ended: accessible mode then keeps a question's default, and the
	// setup must stop instead.
	ended *endReader
}

// endReader records that its reader ended.
type endReader struct {
	r     io.Reader
	ended bool
}

func (e *endReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		e.ended = true
	}
	return n, err
}

// run asks one question. In accessible mode the description is printed first, which Huh's plain
// prompts leave out, and an input that ends cancels the setup rather than taking the default.
func (h *huhAsker) run(field huh.Field, description string) error {
	if h.ended == nil {
		h.ended = &endReader{r: h.in}
	}
	if h.accessible && description != "" {
		fmt.Fprintln(h.out, description)
	}
	err := huh.NewForm(huh.NewGroup(field)).WithAccessible(h.accessible).WithInput(h.ended).WithOutput(h.out).
		WithShowHelp(!h.accessible).Run()
	if err == nil && h.accessible && h.ended.ended {
		return huh.ErrUserAborted
	}
	return err
}

func (h *huhAsker) selectOne(title, description string, options []choice, value *string) error {
	opts := make([]huh.Option[string], 0, len(options))
	for _, c := range options {
		opts = append(opts, huh.NewOption(c.key, c.value))
	}
	return h.run(huh.NewSelect[string]().Title(title).Description(description).Options(opts...).
		Filtering(true).Value(value), description)
}

func (h *huhAsker) input(title, description string, value *string, validate func(string) error) error {
	field := huh.NewInput().Title(title).Description(description).Value(value)
	if validate != nil {
		// An empty answer takes the default: accessible mode validates the line before it falls back.
		def := *value
		field = field.Validate(func(v string) error {
			if strings.TrimSpace(v) == "" && def != "" {
				return nil
			}
			return validate(v)
		})
	}
	if err := h.run(field, description); err != nil {
		return err
	}
	if validate != nil {
		return validate(*value) // accessible mode at the end of input keeps a value it did not validate
	}
	return nil
}

func (h *huhAsker) multi(title, description string, options []choice, values *[]string) error {
	opts := make([]huh.Option[string], 0, len(options))
	for _, c := range options {
		opts = append(opts, huh.NewOption(c.key, c.value).Selected(c.selected))
	}
	return h.run(huh.NewMultiSelect[string]().Title(title).Description(description).Options(opts...).Value(values),
		description)
}

func (h *huhAsker) confirm(title, description string, value *bool) error {
	return h.run(huh.NewConfirm().Title(title).Description(description).Value(value), description)
}

func (h *huhAsker) note(title, body string) error {
	return h.run(huh.NewNote().Title(title).Description(body), "") // a note prints its own body
}

// defaultsAsker answers every question with its default, as --yes does: a required value with no
// default is an error naming its flag.
type defaultsAsker struct{}

func (defaultsAsker) selectOne(_, _ string, _ []choice, value *string) error {
	if *value == "" {
		return errors.New("--yes: --path is required, since the folder has no default")
	}
	return nil
}

func (defaultsAsker) input(_, _ string, value *string, validate func(string) error) error {
	if validate != nil {
		return validate(*value)
	}
	return nil
}

func (defaultsAsker) multi(_, _ string, options []choice, values *[]string) error {
	if *values == nil {
		for _, c := range options {
			if c.selected {
				*values = append(*values, c.value)
			}
		}
	}
	return nil
}

func (defaultsAsker) confirm(_, _ string, _ *bool) error { return nil }
func (defaultsAsker) note(_, _ string) error             { return nil }

// setup is one conversation.
type setup struct {
	args initArgs
	set  map[string]bool
	ask  asker
	env  *commandEnv
	// overwrite says the person chose to write over the existing destination.
	overwrite bool
}

// run asks every question a flag does not answer, scans again with the answers, and writes the file.
func (s *setup) run(ctx context.Context) (int, error) {
	o := &s.args.nt.opts
	o.NoSuggestions = !s.args.nt.suggest
	fmt.Fprintln(s.env.stderr, "GitOps Reverser saves the changes made through the Kubernetes API into this "+
		"repository.\nThe API is where you edit; Git follows it.")
	candidate, err := s.askFolder(ctx)
	if err != nil {
		return 0, err
	}
	if err := s.askNames(candidate); err != nil {
		return 0, err
	}
	first, err := onboarding.NewTarget(ctx, *o)
	if err != nil {
		return 0, err
	}
	if err := s.askExclusions(first); err != nil {
		return 0, err
	}
	if err := s.askScope(first); err != nil {
		return 0, err
	}
	if err := s.askPrune(ctx); err != nil {
		return 0, err
	}
	return s.write(ctx)
}

// askFolder asks which folder to write, from what scan-repo finds.
func (s *setup) askFolder(ctx context.Context) (*manifestanalyzer.RepoCandidate, error) {
	o := &s.args.nt.opts
	scan, err := repograph.ScanRepo(ctx, o.RepoRoot, o.SelfURLs, manifestanalyzer.RepoChecks{})
	if err != nil {
		return nil, err
	}
	find := func(p string) *manifestanalyzer.RepoCandidate {
		for i := range scan.Candidates {
			if scan.Candidates[i].Path == strings.Trim(path.Clean(p), "/") {
				return &scan.Candidates[i]
			}
		}
		return nil
	}
	if s.set["path"] {
		return find(o.Path), nil
	}
	if len(scan.Candidates) == 0 {
		return nil, errors.New("the repository holds no folder that could become a GitTarget; name one with --path")
	}
	options := make([]choice, 0, len(scan.Candidates))
	for _, c := range scan.Candidates {
		options = append(options, choice{key: fmt.Sprintf("%-32s %s", c.Path, describeCandidate(c)), value: c.Path})
	}
	o.Path = scan.Candidates[0].Path
	if err := s.ask.selectOne("Which folder should it write?", "type / to filter", options, &o.Path); err != nil {
		return nil, err
	}
	return find(o.Path), nil
}

// describeCandidate says, in a line, what a folder is and who applies it.
func describeCandidate(c manifestanalyzer.RepoCandidate) string {
	text := string(c.Layout)
	if !c.AcceptedByOperator {
		text += "; " + plural(len(c.RefusalReasons), "blocker")
	}
	switch {
	case len(c.AppliedBy.Appliers) > 0:
		text += "; " + string(c.AppliedBy.Appliers[0].Applies) + " by " + c.AppliedBy.Appliers[0].Name
	default:
		text += "; no applier found in this repository"
	}
	return text
}

// dnsLabel is what a default name may hold.
var dnsLabel = regexp.MustCompile(`[^a-z0-9-]+`)

// defaultName is a name made from the folder's last element.
func defaultName(folder string) string {
	name := strings.Trim(dnsLabel.ReplaceAllString(strings.ToLower(path.Base(folder)), "-"), "-")
	if name == "" || name == "." {
		return "root"
	}
	return name
}

// askNames asks the GitTarget's name and namespace, the GitBranch and the KubeProvider: the name
// defaults to the folder's, the namespace to the one the folder's manifests name; the GitBranch and
// the KubeProvider the platform team gives have none.
func (s *setup) askNames(c *manifestanalyzer.RepoCandidate) error {
	o := &s.args.nt.opts
	namespace := func() string {
		if c != nil && c.InferredNamespace != "" {
			return c.InferredNamespace
		}
		return o.Name
	}
	questions := []struct {
		flag, title string
		value       *string
		def         func() string
		ref         bool
	}{
		{"name", "Name of the GitTarget", &o.Name, func() string { return defaultName(o.Path) }, false},
		{"namespace", "Namespace it lives in", &o.Namespace, namespace, false},
		{"branch", "GitBranch the platform team gave you (namespace/name)", &o.Branch, nil, true},
		{"provider", "KubeProvider the platform team gave you (namespace/name)", &o.Provider, nil, true},
	}
	for _, q := range questions {
		if s.set[q.flag] {
			continue
		}
		if q.def != nil {
			*q.value = q.def()
		}
		if err := s.ask.input(q.title, "", q.value, answerCheck(q.flag, q.ref)); err != nil {
			return err
		}
	}
	return nil
}

// answerCheck refuses an empty answer, naming the flag that gives it, and for a reference one that is
// not "namespace/name" or "name".
func answerCheck(flag string, ref bool) func(string) error {
	return func(v string) error {
		switch {
		case strings.TrimSpace(v) == "":
			return fmt.Errorf("required: give it, or --%s", flag)
		case ref && (strings.Count(v, "/") > 1 || strings.HasPrefix(v, "/") || strings.HasSuffix(v, "/")):
			return errors.New("namespace/name, or name")
		default:
			return nil
		}
	}
}

// askExclusions asks which suggested lines to keep.
func (s *setup) askExclusions(first *onboarding.NewTargetReport) error {
	o := &s.args.nt.opts
	if o.NoSuggestions || len(first.SuggestedIgnoredFiles) == 0 {
		return nil
	}
	options := make([]choice, 0, len(first.SuggestedIgnoredFiles))
	for _, l := range first.SuggestedIgnoredFiles {
		what := plural(len(l.Matches), "file")
		if l.Folder {
			what += ", and files added later"
		}
		options = append(options, choice{key: fmt.Sprintf("%-24s %s: %s", l.Line, l.Reason, what), value: l.Line,
			selected: true})
	}
	var kept []string
	if err := s.ask.multi("Files to leave alone", "no reader was found in this repository", options,
		&kept); err != nil {
		return err
	}
	for _, l := range first.SuggestedIgnoredFiles {
		if !contains(kept, l.Line) {
			o.Declined = append(o.Declined, l.Line)
		}
	}
	return nil
}

// askScope asks what the rules watch: every object of the folder's types in their namespaces, or only
// the objects with a label the team names.
func (s *setup) askScope(first *onboarding.NewTargetReport) error {
	o := &s.args.nt.opts
	if s.set["selector"] {
		return nil
	}
	every, labelled := "every", "labelled"
	answer := every
	description := "A rule watches every object of its types in the namespace, not only the folder's."
	if e := first.Check.Estimate; e != nil && len(e.BeyondFolder) > 0 {
		description += " The cluster holds more than the folder: " + strings.Join(e.BeyondFolder, ", ") + "."
	} else if e == nil {
		description += " This run cannot see the cluster, so how many objects that adds is unknown."
	}
	if err := s.ask.selectOne("What should it watch?", description, []choice{
		{key: "every object of the folder's types in their namespaces", value: every},
		{key: "only objects with a label you name", value: labelled},
	}, &answer); err != nil {
		return err
	}
	if answer != labelled {
		return nil
	}
	return s.ask.input("The label selector (key=value)", "never inferred from the labels the folder holds",
		&o.Selector, func(v string) error {
			if strings.TrimSpace(v) == "" {
				return errors.New("required: a selector such as team=shop")
			}
			if _, err := metav1.ParseToLabelSelector(v); err != nil {
				return fmt.Errorf("%w; a selector such as team=shop, or tier in (web, api)", err)
			}
			return nil
		})
}

// askPrune explains keeping the folder in sync, and asks. Enter chooses "Always" only when every
// circumstance the CLI checks holds and the person confirms the two it cannot. --prune and --yes ask
// nothing: --yes never chooses "Always".
func (s *setup) askPrune(ctx context.Context) error {
	o := &s.args.nt.opts
	if s.set["prune"] || s.args.yes {
		return nil
	}
	report, err := onboarding.NewTarget(ctx, *o)
	if err != nil {
		return err
	}
	circ := report.Check.KeepingInSync.Circumstances
	var lines []string
	for _, c := range circ {
		lines = append(lines, fmt.Sprintf("%s %s: %s", checkbox(c.Status), c.Name, c.Detail))
	}
	if err := s.ask.note("Keeping the folder in sync with the cluster",
		"The best way to hold a folder, when it fits. The folder then holds exactly what runs: a manifest whose "+
			"object is deleted is removed, and so is one whose object the cluster does not have when GitOps "+
			"Reverser starts. Removed files stay in Git's history.\n\n"+strings.Join(lines, "\n")); err != nil {
		return err
	}
	recommended, err := s.confirmCircumstances(circ)
	if err != nil {
		return err
	}
	always := recommended
	advice := "Until every circumstance holds, keep the default, which removes nothing by inference."
	if recommended {
		advice = "Every circumstance holds."
	}
	if err := s.ask.confirm(fmt.Sprintf("Keep %s fully in sync with the cluster?", o.Path), advice,
		&always); err != nil || !always {
		return err
	}
	o.Prune = "Always"
	return s.recheckAlways(ctx)
}

// recheckAlways scans again with "Always": a circumstance it rested on that is missing is shown, and
// the answer asked again.
func (s *setup) recheckAlways(ctx context.Context) error {
	o := &s.args.nt.opts
	report, err := onboarding.NewTarget(ctx, *o)
	if err != nil {
		return err
	}
	w := report.Check.KeepingInSync.Warning
	if w == "" {
		return nil
	}
	keep := false
	if err := s.ask.confirm("Keep \"Always\" anyway?", w, &keep); err != nil {
		return err
	}
	if !keep {
		o.Prune = ""
	}
	return nil
}

// confirmCircumstances asks the person the two circumstances only they can confirm, when the two the
// CLI checks hold: "Always" is recommended only when the person confirms both.
func (s *setup) confirmCircumstances(circ []onboarding.Circumstance) (bool, error) {
	if len(circ) != 4 || circ[0].Status != onboarding.CircumstanceMet ||
		circ[1].Status != onboarding.CircumstanceMet || circ[2].Status != onboarding.CircumstanceConfirm {
		return false, nil
	}
	var reviewed, byHand bool
	if err := s.ask.confirm("Have you reviewed what a first sync under \"Always\" removes?", circ[2].Detail,
		&reviewed); err != nil {
		return false, err
	}
	if err := s.ask.confirm("Is nothing in the folder kept by hand in Git alone?", "", &byHand); err != nil {
		return false, err
	}
	return reviewed && byHand, nil
}

// write asks where to write, rescans with every answer, writes the one file, and prints the command
// that gives the same answers.
func (s *setup) write(ctx context.Context) (int, error) {
	a := &s.args.nt
	if !s.set["out"] {
		if err := s.askDestination(); err != nil {
			return 0, err
		}
	}
	if err := checkDestination(a.out, a.opts.RepoRoot, a.opts.Path); err != nil &&
		(!s.overwrite || !errors.Is(err, errDestinationExists)) {
		return 0, err
	}
	a.opts.ConfigPath = a.out
	report, err := onboarding.NewTarget(ctx, a.opts)
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(s.env.stderr, "Rescanned with your answers: %s\n", rescanLine(report))
	if err := writeFile(a.out, []byte(report.Manifests), s.overwrite); err != nil {
		return 0, err
	}
	if s.args.format != "text" {
		if err := printNewTarget(s.env.stdout, s.args.format, report); err != nil {
			return 0, err
		}
	}
	fmt.Fprintf(s.env.stderr, "%s The same setup as one command:\n  %s\nNext: %s\n", outcomeLine(report, a.out),
		s.equivalent(report), onboarding.CheckCommand(a.opts))
	return report.ExitCode, nil
}

// askDestination asks where to write the file: never inside spec.path, and over an existing file only
// after a question.
func (s *setup) askDestination() error {
	a := &s.args.nt
	a.out = a.opts.Name + ".yaml"
	for {
		if err := s.ask.input("Write the GitTarget and WatchRule to", "", &a.out, func(v string) error {
			err := checkDestination(v, a.opts.RepoRoot, a.opts.Path)
			if errors.Is(err, errDestinationExists) {
				return nil // asked next
			}
			return err
		}); err != nil {
			return err
		}
		if !fileExists(a.out) {
			return nil
		}
		if _, isDefaults := s.ask.(defaultsAsker); isDefaults {
			return fmt.Errorf("--yes: %s exists; name another with --out", a.out)
		}
		overwrite := false
		if err := s.ask.confirm(fmt.Sprintf("%s exists. Overwrite it?", a.out), "", &overwrite); err != nil {
			return err
		}
		if overwrite {
			s.overwrite = true // written over only once the new file is ready
			return nil
		}
	}
}

// rescanLine says what the scan with every answer found.
func rescanLine(r *onboarding.NewTargetReport) string {
	if r.Check.FolderChecks.Status == onboarding.CheckPassed {
		return "folder checks pass for this checkout."
	}
	return fmt.Sprintf("%s remain; the draft names them.", plural(len(r.Check.FolderChecks.Refusals), "refusal"))
}

// equivalent is the new-target command that gives the same answers.
func (s *setup) equivalent(r *onboarding.NewTargetReport) string {
	a := s.args.nt
	o := a.opts
	args := []string{"manifest-analyzer", "new-target", "--path", o.Path, "--name", o.Name, "--namespace",
		o.Namespace, "--branch", o.Branch, "--provider", o.Provider}
	if o.Prune != "" {
		args = append(args, "--prune", o.Prune)
	}
	lines := append([]string(nil), o.Ignore...)
	if len(o.Declined) > 0 || o.NoSuggestions {
		args = append(args, "--suggest=false")
		for _, l := range r.SuggestedIgnoredFiles {
			lines = append(lines, l.Line)
		}
	}
	for _, l := range lines {
		args = append(args, "--ignore", l)
	}
	if o.Selector != "" {
		args = append(args, "--selector", o.Selector)
	}
	for _, u := range o.SelfURLs {
		args = append(args, "--self-url", u)
	}
	args = append(args, s.args.cluster.args()...)
	args = append(args, "--out", a.out, o.RepoRoot)
	quoted := make([]string, len(args))
	for i, v := range args {
		quoted[i] = shellArg(v)
	}
	return strings.Join(quoted, " ")
}

// shellArg quotes an argument for a POSIX shell, when it needs it.
func shellArg(v string) string {
	if v != "" && !strings.ContainsAny(v, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
		return v
	}
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func contains(values []string, v string) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}

func fileExists(name string) bool {
	_, err := os.Lstat(name)
	return err == nil
}
