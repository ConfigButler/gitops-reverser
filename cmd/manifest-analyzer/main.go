// SPDX-License-Identifier: Apache-2.0

// manifest-analyzer is a read-only CLI that helps a team onboard a GitOps repository onto GitOps
// Reverser: it finds the folders that could become a GitTarget, generates the GitTarget and
// WatchRule for one, checks them against the repository, and analyzes a folder as the operator's
// writer would. It writes nothing to the repository; the one file it writes is the one --out names.
//
// Usage:
//
//	manifest-analyzer scan-repo [--self-url URL]... <repo-root>
//	manifest-analyzer new-target --path DIR --name N --namespace NS --branch REF --provider REF <repo-root>
//	manifest-analyzer check --gittarget FILE [--ignore LINE]... [--strict] <repo-root>
//	manifest-analyzer scan-folder <dir>
//	manifest-analyzer analyze <dir>
//	manifest-analyzer discovery [--kubeconfig FILE] [--context NAME]
//	manifest-analyzer version
//
// Each subcommand's --help lists its flags; docs/design/onboarding-cli-improvements.md is the
// design and cmd/manifest-analyzer/README.md walks the steps.
//
// The earlier form, "manifest-analyzer --mode MODE [flags] <dir>", still works: a tool outside this
// repository runs "--mode scan-repo --format json". --mode names the subcommand (analyze when
// omitted), and --version is the version subcommand.
//
// Exit codes: 0 success; 2 a usage error, a file or folder that cannot be read, or (check,
// new-target) a configuration the API server or the operator refuses; 1 analyze or scan-folder
// under --policy refuse refusing the folder, check finding a refusal in the folder checks (or a
// --strict finding), new-target printing an incomplete draft.
package main

import (
	"context"
	"encoding/json"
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

	rep, err := repograph.ScanRepo(context.Background(), root, selfURLs, manifestanalyzer.RepoChecks{})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return exitUsage
	}
	manifestanalyzer.RenderRepoText(stdout, rep)
	return exitOK
}
