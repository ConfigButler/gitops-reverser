// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// The command line: one Cobra subcommand per step, and the earlier --mode form mapped onto them.

// usageError is a command line the CLI cannot run: it exits exitUsage.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error { return usageError{fmt.Sprintf(format, args...)} }

// subcommands are the subcommands, in the order --help lists them.
func subcommands() []string {
	return []string{"init", "scan-repo", "new-target", "check", "scan-folder", "analyze", "discovery", "version"}
}

// modes are the --mode values: the subcommands of the earlier form.
func modes() []string {
	return []string{"init", "scan-repo", "new-target", "check", "scan-folder", "analyze", "discovery"}
}

// cobraWords are the command lines Cobra itself answers: help and shell completion.
func cobraWords() []string {
	return []string{"help", "completion", "__complete", "__completeNoDesc", "-h", "--help"}
}

// runWithDiscoveryClientFactory runs the command line args, with newClient for every cluster the
// command reads. It returns the exit code.
func runWithDiscoveryClientFactory(
	args []string,
	stdout, stderr io.Writer,
	newClient discoveryClientFactory,
) int {
	return runCommand(args, &commandEnv{
		stdin: os.Stdin, stdout: stdout, stderr: stderr, newClient: newClient, newCluster: newKubeCluster,
		terminal: func() bool { return term.IsTerminal(int(os.Stdin.Fd())) },
	})
}

// runCommand runs the command line args in env, and returns the exit code.
func runCommand(args []string, env *commandEnv) int {
	stderr := env.stderr
	args, err := subcommandArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	code := exitOK
	env.code = &code
	root := newRootCommand(env)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		var usage usageError
		if !errors.As(err, &usage) {
			fmt.Fprintf(stderr, "Run 'manifest-analyzer %s --help' for usage.\n", commandOf(args))
		}
		return exitUsage
	}
	return code
}

// commandOf is the subcommand args run, for a usage hint.
func commandOf(args []string) string {
	if len(args) > 0 && slices.Contains(subcommands(), args[0]) {
		return args[0]
	}
	return ""
}

// subcommandArgs maps the earlier form onto the subcommands: "--mode MODE rest" is "MODE rest",
// "rest" alone is "analyze rest", and "--version" is "version". Its flags were Go flags, which take a
// single dash too: "-mode" is "--mode". A command line that names a subcommand first is the new
// form, and passes as it is.
func subcommandArgs(args []string) ([]string, error) {
	if len(args) > 0 && (slices.Contains(subcommands(), args[0]) || slices.Contains(cobraWords(), args[0])) {
		return args, nil
	}
	p := legacyParser{mode: "analyze"}
	for len(args) > 0 {
		var err error
		if args, err = p.next(args); err != nil {
			return nil, err
		}
		if p.version {
			return []string{"version"}, nil
		}
	}
	return finishLegacy(p.mode, p.rest)
}

// legacyParser reads the earlier form one argument at a time.
type legacyParser struct {
	mode    string
	rest    []string
	version bool
}

// next reads the argument at the head of args, and returns the rest.
func (p *legacyParser) next(args []string) ([]string, error) {
	a := longFlag(args[0])
	args = args[1:]
	name, _, hasValue := strings.Cut(strings.TrimPrefix(a, "--"), "=")
	switch {
	case a == "--":
		p.rest = append(p.rest, append([]string{a}, args...)...)
		return nil, nil
	case a == "--mode":
		if len(args) == 0 {
			return nil, errors.New("flag needs an argument: --mode")
		}
		p.mode = args[0]
		return args[1:], nil
	case strings.HasPrefix(a, "--mode="):
		p.mode = strings.TrimPrefix(a, "--mode=")
	case a == "--version" || a == "--version=true":
		p.version = true
	case strings.HasPrefix(a, "--") && !hasValue && takesValue(name) && len(args) > 0:
		// The flag's value passes as it is, whatever it looks like: "--ignore -x.txt".
		p.rest = append(p.rest, a, args[0])
		return args[1:], nil
	default:
		p.rest = append(p.rest, a)
	}
	return args, nil
}

// finishLegacy checks the mode, and drops the flags the earlier form took for every mode and only
// discovery read: --kubeconfig and --context, which the other subcommands do not take.
func finishLegacy(mode string, rest []string) ([]string, error) {
	if !slices.Contains(modes(), mode) {
		return nil, fmt.Errorf("unknown mode %q (want %s)", mode, strings.Join(modes(), "|"))
	}
	if mode == "scan-repo" || mode == "scan-folder" || mode == "analyze" {
		var kept []string
		for i := 0; i < len(rest); i++ {
			switch {
			case rest[i] == "--":
				kept = append(kept, rest[i:]...)
				i = len(rest)
			case rest[i] == "--kubeconfig" || rest[i] == "--context":
				i++ // and its value
			case strings.HasPrefix(rest[i], "--kubeconfig=") || strings.HasPrefix(rest[i], "--context="):
			default:
				kept = append(kept, rest[i])
			}
		}
		rest = kept
	}
	return append([]string{mode}, rest...), nil
}

// takesValue reports a flag of the earlier form, or of the subcommands, that takes a value.
func takesValue(name string) bool {
	switch name {
	case "format", "policy", "kubeconfig", "context", "gittarget", "ignore", "self-url", "path", "name",
		"namespace", "branch", "provider", "prune", "selector", "out", "api-resources":
		return true
	default:
		return false
	}
}

// longFlag spells a Go flag's single-dash form with two dashes, as Cobra reads a long flag.
func longFlag(a string) string {
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > len("-x") {
		return "-" + a
	}
	return a
}

// commandEnv is what every subcommand writes to and reads a cluster through; code receives the
// exit code a subcommand decides.
type commandEnv struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	newClient      discoveryClientFactory
	newCluster     clusterFactory
	// terminal reports whether stdin is a terminal: init asks only then.
	terminal func() bool
	code     *int
}

// newRootCommand builds the command tree.
func newRootCommand(env *commandEnv) *cobra.Command {
	root := &cobra.Command{
		Use:   "manifest-analyzer",
		Short: "Onboard a GitOps repository onto GitOps Reverser, and analyze its folders",
		Long: "manifest-analyzer finds the folders of a GitOps repository that could become a GitTarget, " +
			"generates the GitTarget and WatchRule for one, and checks them against the repository. It writes " +
			"nothing to the repository.",
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	root.SetOut(env.stdout)
	root.SetErr(env.stderr)
	root.AddCommand(
		initCommand(env), scanRepoCommand(env), newTargetCommand(env), checkCommand(env),
		scanFolderCommand(env), analyzeCommand(env), discoveryCommand(env), versionCommand(env),
	)
	return root
}

// formatFlag registers --format, with the formats the subcommand prints.
func formatFlag(cmd *cobra.Command, formats ...string) *string {
	format := new(string)
	cmd.Flags().StringVar(format, "format", "text", "output format: "+strings.Join(formats, "|"))
	_ = cmd.RegisterFlagCompletionFunc("format", cobra.FixedCompletions(formats, cobra.ShellCompDirectiveNoFileComp))
	return format
}

// checkFormat refuses a format the subcommand does not print.
func checkFormat(format string, formats ...string) error {
	if slices.Contains(formats, format) {
		return nil
	}
	return usagef("unknown format %q (want %s)", format, strings.Join(formats, "|"))
}

// policyFlag registers --policy.
func policyFlag(cmd *cobra.Command, help string) *string {
	policy := new(string)
	cmd.Flags().StringVar(policy, "policy", "report", help)
	return policy
}

// checkPolicy refuses an unknown policy.
func checkPolicy(policy string) error {
	if policy == "report" || policy == "refuse" {
		return nil
	}
	return usagef("unknown policy %q (want report|refuse)", policy)
}

// oneDirectory is the positional argument check of the subcommands that read one folder.
func oneDirectory(what string) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) != 1 {
			return usagef("exactly one argument is required: the %s", what)
		}
		return nil
	}
}

func analyzeCommand(env *commandEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "analyze <dir>",
		Short: "Print the structural report of one folder: its files, documents and kinds",
		Args:  oneDirectory("folder"),
	}
	format := formatFlag(cmd, "text", "json")
	policy := policyFlag(cmd, "report: exit 0; refuse: exit 1 on any acceptance issue")
	cmd.RunE = func(_ *cobra.Command, args []string) error {
		if err := checkFormat(*format, "text", "json"); err != nil {
			return err
		}
		if err := checkPolicy(*policy); err != nil {
			return err
		}
		*env.code = runAnalyze(args[0], *format, *policy, env.stdout, env.stderr)
		return nil
	}
	return cmd
}

func scanFolderCommand(env *commandEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scan-folder <dir>",
		Short: "May this folder become a GitTarget? The adoption dry run, as the operator's writer runs it",
		Args:  oneDirectory("folder"),
	}
	format := formatFlag(cmd, "text", "json", "yaml")
	policy := policyFlag(cmd, "report: exit 0; refuse: exit 1 when the folder would be refused")
	cmd.RunE = func(_ *cobra.Command, args []string) error {
		if err := checkFormat(*format, "text", "json", "yaml"); err != nil {
			return err
		}
		if err := checkPolicy(*policy); err != nil {
			return err
		}
		*env.code = runScanFolder(args[0], *format, *policy, env.stdout, env.stderr)
		return nil
	}
	return cmd
}

// selfURLFlag registers --self-url.
func selfURLFlag(cmd *cobra.Command) *[]string {
	urls := new([]string)
	cmd.Flags().StringArrayVar(urls, "self-url", nil, "a Git URL that addresses this repository (repeatable); "+
		"a Flux or Argo CD object whose source is another URL reads another repository")
	return urls
}

func scanRepoCommand(env *commandEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scan-repo <repo-root>",
		Short: "Find a starting point: every folder that could become a GitTarget, and what it holds",
		Args:  oneDirectory("repository root"),
	}
	format := formatFlag(cmd, "text", "json", "yaml")
	selfURLs := selfURLFlag(cmd)
	policy := policyFlag(cmd, "not applied: scan-repo only reports")
	cmd.RunE = func(_ *cobra.Command, args []string) error {
		if err := checkFormat(*format, "text", "json", "yaml"); err != nil {
			return err
		}
		if err := checkPolicy(*policy); err != nil {
			return err
		}
		*env.code = runScanRepo(args[0], *format, *selfURLs, env.stdout, env.stderr)
		return nil
	}
	return cmd
}

func checkCommand(env *commandEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check --gittarget FILE <repo-root>",
		Short: "Check a GitTarget and its WatchRules against the repository",
		Long: "check reads the file the team will apply, one GitTarget and the WatchRules that name it, and says " +
			"what the operator would do with the folder: each file's answer under the ignore lines, what its " +
			"builds render and who applies it, each object's coverage, the folder checks, whether it can be " +
			"kept in sync, and what remains. Exit 0 passed, 1 a refusal in the folder checks (or a --strict " +
			"finding), 2 a configuration the API server or the operator refuses.",
		Args: oneDirectory("repository root"),
	}
	var a checkArgs
	format := formatFlag(cmd, "text", "json", "yaml")
	cmd.Flags().StringVar(&a.configPath, "gittarget", "", "the file holding the GitTarget and its WatchRules")
	cmd.Flags().StringArrayVar(&a.ignore, "ignore", nil, "a spec.ignoredFiles line to try after the file's own "+
		"(repeatable)")
	cmd.Flags().BoolVar(&a.strict, "strict", false, "fail on an unknown kind, or a manifest outside every rule or "+
		"of unknown coverage")
	selfURLs := selfURLFlag(cmd)
	var cluster clusterArgs
	cluster.flags(cmd)
	cmd.RunE = func(_ *cobra.Command, args []string) error {
		if err := checkFormat(*format, "text", "json", "yaml"); err != nil {
			return err
		}
		if a.configPath == "" {
			return usagef("check needs --gittarget FILE")
		}
		var err error
		if a.cluster, err = cluster.cluster(env.newCluster); err != nil {
			return err
		}
		a.repoRoot, a.format, a.selfURLs = args[0], *format, *selfURLs
		*env.code = runCheck(a, env.stdout, env.stderr)
		return nil
	}
	return cmd
}

func newTargetCommand(env *commandEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "new-target --path DIR --name N --namespace NS --branch REF --provider REF <repo-root>",
		Short: "Create my first target: the GitTarget and WatchRule for a folder, checked",
		Long: "new-target prints the GitTarget and the WatchRule for a folder, with the reasons as comments: " +
			"the suggested spec.ignoredFiles lines, a rule for every type the folder holds, and the next steps. " +
			"It checks the result as check would, and says whether it is complete or a draft that still needs " +
			"inputs. The platform team supplies the GitBranch and the KubeProvider; nothing required is " +
			"invented. Exit 0 complete, 1 an incomplete draft, 2 a configuration the API server or the " +
			"operator refuses.",
		Args: oneDirectory("repository root"),
	}
	var a newTargetArgs
	a.flags(cmd, true)
	format := formatFlag(cmd, "text", "json", "yaml")
	var cluster clusterArgs
	cluster.flags(cmd)
	cmd.RunE = func(_ *cobra.Command, args []string) error {
		if err := checkFormat(*format, "text", "json", "yaml"); err != nil {
			return err
		}
		var err error
		if a.opts.Cluster, err = cluster.cluster(env.newCluster); err != nil {
			return err
		}
		a.opts.ClusterArgs = cluster.args()
		a.opts.RepoRoot, a.format = args[0], *format
		*env.code = runNewTarget(a, env.stdout, env.stderr)
		return nil
	}
	return cmd
}

func discoveryCommand(env *commandEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "discovery",
		Short: "Dump a cluster's API discovery as JSON, for --api-resources",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return usagef("discovery takes no argument")
			}
			return nil
		},
	}
	var kubeconfig, contextName string
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "kubeconfig path (default: the standard loading rules)")
	cmd.Flags().StringVar(&contextName, "context", "", "kubeconfig context")
	format := formatFlag(cmd, "text", "json")
	cmd.RunE = func(_ *cobra.Command, _ []string) error {
		if err := checkFormat(*format, "text", "json"); err != nil {
			return err
		}
		*env.code = runDiscovery(kubeconfig, contextName, env.stdout, env.stderr, env.newClient)
		return nil
	}
	return cmd
}

func versionCommand(env *commandEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the release and the report apiVersion",
		Args:  cobra.NoArgs,
		Run:   func(_ *cobra.Command, _ []string) { printVersion(env.stdout) },
	}
}
