// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/onboarding"
)

// newTargetArgs are the inputs of new-target.
type newTargetArgs struct {
	opts    onboarding.NewTargetOptions
	suggest bool
	out     string
	format  string
}

// flags registers new-target's flags; required marks the inputs new-target cannot run without, which
// init asks for instead.
func (a *newTargetArgs) flags(cmd *cobra.Command, required bool) {
	f := cmd.Flags()
	f.StringVar(&a.opts.Path, "path", "", "spec.path: the folder, relative to the repository root")
	f.StringVar(&a.opts.Name, "name", "", "the GitTarget's name, and its WatchRule's")
	f.StringVar(&a.opts.Namespace, "namespace", "", "the namespace the GitTarget and its WatchRule live in")
	f.StringVar(&a.opts.Branch, "branch", "", "the GitBranch the platform team gave you: name, or namespace/name")
	f.StringVar(&a.opts.Provider, "provider", "", "the KubeProvider the platform team gave you: name, or "+
		"namespace/name")
	f.StringVar(&a.opts.Prune, "prune", "", "spec.prune.mode: Always, OnEvent or Never; omitted, the field is "+
		"left out and the default, OnEvent, applies")
	f.StringArrayVar(&a.opts.Ignore, "ignore", nil, "a spec.ignoredFiles line of your own (repeatable)")
	f.BoolVar(&a.suggest, "suggest", true, "suggest spec.ignoredFiles lines; --suggest=false leaves them out")
	f.StringVar(&a.opts.Selector, "selector", "", "narrow every rule to the objects whose labels match, as "+
		"kubectl selects (team=a)")
	f.StringArrayVar(&a.opts.SelfURLs, "self-url", nil, "a Git URL that addresses this repository (repeatable)")
	f.StringVar(&a.out, "out", "", "write the GitTarget and WatchRule to FILE instead of printing them; never "+
		"inside spec.path, and never over an existing file")
	if required {
		for _, name := range []string{"path", "name", "namespace", "branch", "provider"} {
			_ = cmd.MarkFlagRequired(name)
		}
	}
	_ = cmd.RegisterFlagCompletionFunc("prune", cobra.FixedCompletions(
		[]string{"Always", "OnEvent", "Never"}, cobra.ShellCompDirectiveNoFileComp))
}

// runNewTarget generates and checks the configuration, and prints it: the manifests for a person,
// the whole report for a tool. The manifests go to --out when it is given, and stdout carries
// nothing else.
func runNewTarget(a newTargetArgs, stdout, stderr io.Writer) int {
	a.opts.NoSuggestions = !a.suggest
	if a.out != "" {
		if err := checkDestination(a.out, a.opts.RepoRoot, a.opts.Path); err != nil {
			fmt.Fprintf(stderr, "error: --out: %v\n", err)
			return exitUsage
		}
		a.opts.ConfigPath = a.out
	}
	report, err := onboarding.NewTarget(context.Background(), a.opts)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	if a.out != "" {
		if err := writeNew(a.out, []byte(report.Manifests)); err != nil {
			fmt.Fprintf(stderr, "error: --out: %v\n", err)
			return exitUsage
		}
	}
	switch {
	case a.format == "json" || a.format == "yaml":
		err = printNewTarget(stdout, a.format, report)
	case a.out == "":
		_, err = io.WriteString(stdout, report.Manifests)
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	fmt.Fprintln(stderr, outcomeLine(report, a.out))
	return report.ExitCode
}

// printNewTarget prints the report for a tool.
func printNewTarget(w io.Writer, format string, report *onboarding.NewTargetReport) error {
	if format == "yaml" {
		out, err := yaml.Marshal(report)
		if err != nil {
			return err
		}
		_, err = w.Write(out)
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

// errDestinationExists is a destination that is a file already.
var errDestinationExists = errors.New("the file exists; remove it or name another file")

// outcomeLine says what was produced, on stderr.
func outcomeLine(r *onboarding.NewTargetReport, out string) string {
	what := "a complete configuration"
	if r.Outcome == onboarding.OutcomeIncomplete {
		what = fmt.Sprintf("an incomplete draft: %s still needed", plural(len(r.Missing), "input"))
	}
	if len(r.Check.ConfigErrors) > 0 {
		what = fmt.Sprintf("a configuration the API server or the operator refuses (%s)",
			plural(len(r.Check.ConfigErrors), "error"))
	}
	if out != "" {
		return fmt.Sprintf("Wrote %s: %s.", out, what)
	}
	return capitalize(what) + "."
}

// checkDestination refuses a destination inside the folder, where the GitTarget manifest would be a
// manifest the operator manages, and an existing file. Both paths are compared after their links
// are resolved, so a link into the folder is inside it.
func checkDestination(out, repoRoot, folder string) error {
	if slices.Contains(strings.Split(filepath.ToSlash(out), "/"), "..") {
		// A link followed by ".." leads elsewhere than the path reads: name the file plainly.
		return fmt.Errorf("%s: name the destination without \"..\"", out)
	}
	dest, err := resolvedPath(out)
	if err != nil {
		return err
	}
	root, err := resolvedPath(filepath.Join(repoRoot, filepath.FromSlash(strings.TrimSpace(folder))))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, dest)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s is inside spec.path (%s): the operator would manage it as a manifest of the folder; "+
			"write it elsewhere", out, root)
	}
	if _, err := os.Lstat(out); err == nil {
		return fmt.Errorf("%s: %w", out, errDestinationExists)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// resolvedPath is p made absolute with the links of its longest existing prefix resolved: the
// rest does not exist yet, and holds no link.
func resolvedPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	var rest []string
	for dir := abs; ; dir = filepath.Dir(dir) {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || dir == filepath.Dir(dir) {
			return abs, nil // unresolvable: compare the path as written
		}
		rest = append([]string{filepath.Base(dir)}, rest...)
	}
}

// writeFile writes the destination: a new file, or, when overwrite is set, over the one there, which
// is replaced only once the new file is whole.
func writeFile(name string, content []byte, overwrite bool) error {
	if !overwrite {
		return writeNew(name, content)
	}
	tmp, err := os.CreateTemp(filepath.Dir(name), "."+filepath.Base(name)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), name)
}

// writeNew writes a file that must not exist yet.
func writeNew(name string, content []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
