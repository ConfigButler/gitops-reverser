// SPDX-License-Identifier: Apache-2.0

// manifest-analyzer is a standalone, read-only CLI that analyzes a folder of
// Kubernetes manifests. It is the proof-of-concept consumer of the
// internal/manifestanalyzer library described in
// docs/spec/current-manifest-support-review.md. It writes nothing; it
// only reports what it finds.
//
// Usage:
//
//	manifest-analyzer [flags] <dir>
//	manifest-analyzer --mode scan-repo [--self-url URL]... [flags] <repo-root>
//	manifest-analyzer --mode discovery [flags]
//	manifest-analyzer --mode check --gittarget FILE [--ignore LINE]... [--self-url URL]... [--strict] <repo-root>
//
//	--mode   analyze|scan-folder|scan-repo|check|discovery  what to produce (default analyze)
//	                                 analyze:     the structural report (files, GVK inventory)
//	                                 scan-folder: may THIS folder become a GitTarget? The
//	                                              adoption dry-run (acceptance + plan), the
//	                                              shared scan pipeline with no flush
//	                                 scan-repo:   which folders under this repo root could
//	                                              become GitTargets? Classifies every
//	                                              candidate, with every refusal by file, who
//	                                              applies it, whether it can be a full mirror
//	                                              and what the repository does not tell.
//	                                              Report-only: --policy is not applied (the
//	                                              repo-level refuse gate is deferred)
//	                                 check:       does the GitTarget and WatchRules in FILE work
//	                                              for this repository? Offline: each file's
//	                                              answer under the ignore lines, what the
//	                                              folder's kustomize builds render and who
//	                                              applies it, each object's coverage, the
//	                                              folder checks, and what only the cluster
//	                                              can tell
//	                                 discovery:   raw Kubernetes API discovery dump
//	--format text|json|yaml
//	                       output format (default text). yaml is the report modes only
//	                       (scan-folder, scan-repo, check): it is the same document as json,
//	                       in the serialization a human can read and commit
//	--gittarget FILE       check: the file the team will apply, one GitTarget and the
//	                       WatchRules that name it
//	--ignore LINE          check: a spec.ignoredFiles line to try after the file's own;
//	                       repeatable
//	--self-url URL         check, scan-repo: a Git URL that addresses this repository,
//	                       repeatable. A Flux or Argo CD object whose source is another URL
//	                       reads another repository; without this flag, every one is
//	--strict               check: also fail (exit 1) on an unknown kind, or a manifest
//	                       outside every rule or of unknown coverage
//	--version              print the release and the report apiVersion, then exit
//	--policy report|refuse
//	                       report: always exit 0 (analysis only)
//	                       refuse: exit 1 when the folder would be refused
//	                               (analyze: any acceptance issue; scan-folder: not accepted)
//	                       check has its own exit codes: 2 for a configuration the API
//	                       server or the operator refuses, 1 for a refusal in the folder
//	                       checks (or a --strict finding), the highest winning
//
// The tool is structure-only and needs no cluster: it reports duplicate
// identities, KRM vs. non-KRM classification, multi-document files, and the
// inventory of every GVK found. scan-folder additionally applies the non-API KRM
// allowlist (kustomization.yaml is retained, not flagged), runs the full adoption
// acceptance gate, and renders the plan — which is empty here because no cluster
// state is available to compare against.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/repograph"
	publicanalyzer "github.com/ConfigButler/gitops-reverser/pkg/manifestanalyzer"
)

// Process exit codes.
const (
	exitOK      = 0 // success
	exitRefused = 1 // acceptance issues found under --policy refuse; check: a folder refusal
	exitUsage   = 2 // usage or I/O error; check: a configuration error
)

type discoveryClient interface {
	ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error)
}

type discoveryDump struct {
	Groups              []*metav1.APIGroup        `json:"groups"`
	Resources           []*metav1.APIResourceList `json:"resources"`
	FailedGroupVersions map[string]string         `json:"failedGroupVersions,omitempty"`
	Error               string                    `json:"error,omitempty"`
}

type discoveryClientFactory func(kubeconfig, contextName string) (discoveryClient, error)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the testable entry point. It returns one of the exit* codes.
func run(args []string, stdout, stderr io.Writer) int {
	return runWithDiscoveryClientFactory(args, stdout, stderr, newKubeDiscoveryClient)
}

func runWithDiscoveryClientFactory(
	args []string,
	stdout, stderr io.Writer,
	newClient discoveryClientFactory,
) int {
	fs := flag.NewFlagSet("manifest-analyzer", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mode := fs.String("mode", "analyze", "what to produce: analyze|scan-folder|scan-repo|check|discovery")
	format := fs.String("format", "text", "output format: text|json|yaml (yaml: scan-folder/scan-repo/check only)")
	policy := fs.String("policy", "report", "adoption policy: report|refuse (scan-repo is report-only)")
	kubeconfig := fs.String(
		"kubeconfig",
		"",
		"kubeconfig path for --mode discovery (default: standard loading rules)",
	)
	contextName := fs.String("context", "", "kubeconfig context for --mode discovery")
	showVersion := fs.Bool("version", false, "print the release and the report apiVersion, then exit")
	gitTarget := fs.String("gittarget", "", "check: the file holding the GitTarget and its WatchRules")
	var ignoreLines []string
	fs.Func("ignore", "check: a spec.ignoredFiles line to try after the file's own (repeatable)",
		func(line string) error {
			ignoreLines = append(ignoreLines, line)
			return nil
		})
	strict := fs.Bool("strict", false, "check: fail on an unknown kind, or a manifest outside every rule")
	var selfURLs []string
	fs.Func("self-url", "check, scan-repo: a Git URL that addresses this repository (repeatable)",
		func(url string) error {
			selfURLs = append(selfURLs, url)
			return nil
		})
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: manifest-analyzer [flags] <dir>")
		fmt.Fprintln(stderr, "       manifest-analyzer --version")
		fmt.Fprintln(stderr, "       manifest-analyzer --mode scan-repo [--self-url URL]... [flags] <repo-root>")
		fmt.Fprintln(
			stderr,
			"       manifest-analyzer --mode check --gittarget FILE [--ignore LINE]... [--self-url URL]... "+
				"[--strict] <repo-root>",
		)
		fmt.Fprintln(stderr, "       manifest-analyzer --mode discovery [flags]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *showVersion {
		printVersion(stdout)
		return exitOK
	}
	if !validChoices(*mode, *format, *policy, stderr) || !validModeFlags(fs, *mode, *gitTarget, stderr) {
		return exitUsage
	}
	if *mode == "discovery" {
		if fs.NArg() != 0 {
			fmt.Fprintln(stderr, "error: discovery mode does not accept a directory argument")
			fs.Usage()
			return exitUsage
		}
		return runDiscovery(*kubeconfig, *contextName, stdout, stderr, newClient)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "error: exactly one directory argument is required")
		fs.Usage()
		return exitUsage
	}
	if *mode == "check" {
		return runCheck(checkArgs{
			repoRoot: fs.Arg(0), configPath: *gitTarget, ignore: ignoreLines, strict: *strict, selfURLs: selfURLs,
			format: *format,
		}, stdout, stderr)
	}
	if *mode == "scan-repo" {
		return runScanRepo(fs.Arg(0), *format, selfURLs, stdout, stderr)
	}
	return runDirMode(*mode, fs.Arg(0), *format, *policy, stdout, stderr)
}

// validModeFlags refuses a flag the mode does not read, and a check without its file, so a flag is
// never silently ignored.
func validModeFlags(fs *flag.FlagSet, mode, gitTarget string, stderr io.Writer) bool {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if mode != "check" {
		for _, name := range []string{"gittarget", "ignore", "strict", "self-url"} {
			if name == "self-url" && mode == "scan-repo" {
				continue
			}
			if set[name] {
				if name == "self-url" {
					fmt.Fprintln(stderr, "error: --self-url is only available for --mode check and scan-repo")
					return false
				}
				fmt.Fprintf(stderr, "error: --%s is only available for --mode check\n", name)
				return false
			}
		}
		return true
	}
	if set["policy"] {
		fmt.Fprintln(stderr, "error: --policy does not apply to --mode check, which has its own exit codes")
		return false
	}
	if gitTarget == "" {
		fmt.Fprintln(stderr, "error: --mode check needs --gittarget FILE")
		return false
	}
	return true
}

// printVersion answers both version questions in one exec: which release this binary is,
// and which contract the documents it prints conform to. A tool that pins us by release
// and reads our JSON needs both, and a second exec to get the second answer would be an
// assumption that it ran the same binary.
//
// The version is resolved by the library, not by a main-package ldflags variable, so it is
// the same string the reports themselves carry — including for a `go install ...@vX.Y.Z`
// build, where no ldflags are applied at all.
func printVersion(stdout io.Writer) {
	fmt.Fprintf(stdout, "%s %s\n", publicanalyzer.GeneratorName, publicanalyzer.Version())
	fmt.Fprintf(stdout, "report apiVersion: %s\n", publicanalyzer.APIVersion)
}

// validChoices validates the mode/format/policy enum flags, reporting the first bad one
// to stderr. Splitting it out of run keeps the top-level dispatch simple.
func validChoices(mode, format, policy string, stderr io.Writer) bool {
	switch {
	case !knownMode(mode):
		fmt.Fprintf(stderr, "error: unknown mode %q (want analyze|scan-folder|scan-repo|check|discovery)\n", mode)
	case format != "text" && format != "json" && format != "yaml":
		fmt.Fprintf(stderr, "error: unknown format %q (want text|json|yaml)\n", format)
	case format == "yaml" && !reportsKRM(mode):
		// yaml serializes a report. The other modes render the engine's own
		// structural report, which is not that document and not a published contract.
		fmt.Fprintf(stderr, "error: --format yaml is only available for --mode scan-folder, scan-repo or check\n")
	case policy != "report" && policy != "refuse":
		fmt.Fprintf(stderr, "error: unknown policy %q (want report|refuse)\n", policy)
	default:
		return true
	}
	return false
}

// knownMode reports whether mode is one the CLI implements.
func knownMode(mode string) bool {
	return mode == "analyze" || mode == "scan-folder" || mode == "scan-repo" || mode == "check" ||
		mode == "discovery"
}

// reportsKRM reports whether mode emits a report document (the two scan modes' published KRM
// document, or check's report) rather than the engine's own structural report.
func reportsKRM(mode string) bool {
	return mode == "scan-folder" || mode == "scan-repo" || mode == "check"
}

// runDirMode dispatches the directory-argument modes (everything but discovery).
func runDirMode(mode, dir, format, policy string, stdout, stderr io.Writer) int {
	switch mode {
	case "scan-folder":
		return runScanFolder(dir, format, policy, stdout, stderr)
	default:
		return runAnalyze(dir, format, policy, stdout, stderr)
	}
}

// runAnalyze renders the structural report and applies the refuse policy over its
// acceptance issues.
func runAnalyze(dir, format, policy string, stdout, stderr io.Writer) int {
	rep, err := manifestanalyzer.AnalyzeDir(dir)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}

	if format == "json" {
		if err := manifestanalyzer.RenderJSON(stdout, rep); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return exitUsage
		}
	} else {
		manifestanalyzer.RenderText(stdout, rep)
	}

	if policy == "refuse" && len(rep.Issues) > 0 {
		return exitRefused
	}
	return exitOK
}

func runDiscovery(
	kubeconfig, contextName string,
	stdout, stderr io.Writer,
	newClient discoveryClientFactory,
) int {
	client, err := newClient(kubeconfig, contextName)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	groups, resources, err := client.ServerGroupsAndResources()
	dump := discoveryDump{
		Groups:    groups,
		Resources: resources,
	}
	if err != nil {
		failed, ok := discovery.GroupDiscoveryFailedErrorGroups(err)
		if !ok {
			fmt.Fprintf(stderr, "error: discover API resources: %v\n", err)
			return exitUsage
		}
		dump.FailedGroupVersions = failedGroupVersions(failed)
		dump.Error = err.Error()
	}
	if err := json.NewEncoder(stdout).Encode(dump); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	return exitOK
}

func newKubeDiscoveryClient(kubeconfig, contextName string) (discoveryClient, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{CurrentContext: contextName}
	restConfig, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	client, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create discovery client: %w", err)
	}
	return client, nil
}

func failedGroupVersions(failed map[schema.GroupVersion]error) map[string]string {
	out := make(map[string]string, len(failed))
	for gv, err := range failed {
		out[gv.String()] = err.Error()
	}
	return out
}

// runScanFolder runs the adoption dry-run (the shared scan pipeline) and applies the
// refuse policy over the acceptance decision. It is structure-only: no cluster
// state, so the plan is empty, but the acceptance gate is the full one — it applies
// the non-API KRM allowlist and the impure-managed-file / mixed-file refusals.
//
// --format json goes through pkg/manifestanalyzer, so the CLI's machine-readable output
// and the published Go contract are the same document and cannot drift. Text output stays
// on the internal renderer, which can show the plan the public report deliberately omits.
func runScanFolder(dir, format, policy string, stdout, stderr io.Writer) int {
	if format == "json" || format == "yaml" {
		report, err := publicanalyzer.ScanFolder(context.Background(), dir)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return exitUsage
		}
		if err := writeReport(stdout, format, report.WriteJSON, report.WriteYAML); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return exitUsage
		}
		return scanExitCode(policy, report.Status.Accepted)
	}

	result, err := manifestanalyzer.ScanDir(context.Background(), dir, nil, nil, manifestanalyzer.FolderScanPolicy())
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	manifestanalyzer.RenderScanText(stdout, result)
	return scanExitCode(policy, result.Acceptance.Accepted)
}

// writeReport renders the report in the requested machine-readable format. The two
// writers are the report's own, so the CLI cannot serialize a document the published Go
// contract would not.
func writeReport(stdout io.Writer, format string, writeJSON, writeYAML func(io.Writer) error) error {
	if format == "yaml" {
		return writeYAML(stdout)
	}
	return writeJSON(stdout)
}

func scanExitCode(policy string, accepted bool) int {
	if policy == "refuse" && !accepted {
		return exitRefused
	}
	return exitOK
}

// runScanRepo runs the whole-repo onboarding scan: walk every folder, enumerate
// candidate GitTarget subtrees, classify each one's layout and acceptance over the
// repository's dependency graph, and emit the report. It is read-only and needs no cluster.
// Exit codes stay simple for this cut (exitOK, or exitUsage on an I/O error); the
// repo-level --policy refuse gate is deferred per the design doc.
func runScanRepo(root, format string, selfURLs []string, stdout, stderr io.Writer) int {
	if format == "json" || format == "yaml" {
		report, err := publicanalyzer.ScanRepo(context.Background(), root, publicanalyzer.WithSelfURLs(selfURLs...))
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return exitUsage
		}
		if err := writeReport(stdout, format, report.WriteJSON, report.WriteYAML); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return exitUsage
		}
		return exitOK
	}

	rep, err := repograph.ScanRepo(context.Background(), root, selfURLs)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	manifestanalyzer.RenderRepoText(stdout, rep)
	return exitOK
}
