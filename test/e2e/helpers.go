// SPDX-License-Identifier: Apache-2.0

/*
Package e2e provides helper functions for end-to-end testing of the GitOps Reverser controller.
It includes utilities for template rendering, kubectl operations, and metrics validation.
*/
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"text/template"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/api"
	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/ConfigButler/gitops-reverser/test/utils"
)

// namespace where the project is deployed in.
var namespace = resolveE2ENamespace() //nolint:gochecknoglobals // used across e2e tests
const metricWaitDefaultTimeout = 30 * time.Second
const e2eEncryptionRefName = "sops-age-key"

const controllerServiceName = "gitops-reverser-service"
const auditServiceName = "gitops-reverser-audit"
const controllerPodLabelSelector = "control-plane=gitops-reverser"

// promAPI is the Prometheus API client instance
var promAPI v1.API //nolint:gochecknoglobals // Shared across test functions

// setupPrometheusClient initializes the Prometheus API client
func setupPrometheusClient() {
	By("setting up Prometheus API client")
	client, err := api.NewClient(api.Config{
		Address: getPrometheusURL(),
	})
	Expect(err).NotTo(HaveOccurred(), "Failed to create Prometheus client")
	promAPI = v1.NewAPI(client)
}

// verifyPrometheusAvailable checks if Prometheus is accessible and ready
// It also waits for Prometheus pods to be ready
func verifyPrometheusAvailable() {
	By("verifying Prometheus is available via port-forward")
	Eventually(func(g Gomega) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) //nolint:mnd // reasonable timeout
		defer cancel()
		_, err := promAPI.Config(ctx)
		g.Expect(err).NotTo(HaveOccurred(), "Prometheus should be accessible via port-forward")
	}, 30*time.Second, 2*time.Second).Should(Succeed()) //nolint:mnd // reasonable timeout and polling interval
	By("✅ Prometheus is available and ready")
}

// queryPrometheus executes a PromQL query and returns the first scalar value
// Returns 0 if no results found
func queryPrometheus(query string) (float64, error) {
	// A nil client is a wiring mistake in the caller (it skipped ensurePrometheusClient), not a
	// query failure. Say so instead of nil-dereferencing: a panic here aborts whatever node is
	// running — and from an AfterSuite that fails the entire leg with every spec passing, which
	// is unreadable from the console log.
	if promAPI == nil {
		return 0, fmt.Errorf(
			"prometheus client not initialized: call ensurePrometheusClient() before querying %q", query)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) //nolint:mnd // reasonable query timeout
	defer cancel()

	result, _, _, err := promAPI.Query(ctx, query, time.Now())
	if err != nil {
		return 0, fmt.Errorf("prometheus query failed: %w", err)
	}

	switch v := result.(type) {
	case model.Vector:
		if len(v) == 0 {
			return 0, nil
		}
		return float64(v[0].Value), nil
	case *model.Scalar:
		return float64(v.Value), nil
	default:
		return 0, fmt.Errorf("unexpected result type: %T", result)
	}
}

// waitForMetric waits for a Prometheus metric query to satisfy a condition
func waitForMetric(query string, condition func(float64) bool, description string) {
	waitForMetricWithTimeout(query, condition, description, metricWaitDefaultTimeout)
}

// waitForMetricWithTimeout waits for a Prometheus metric query with a custom timeout.
func waitForMetricWithTimeout(
	query string,
	condition func(float64) bool,
	description string,
	timeout time.Duration,
) {
	By(fmt.Sprintf("waiting for metric: %s", description))
	Eventually(func(g Gomega) {
		value, err := queryPrometheus(query)
		g.Expect(err).NotTo(HaveOccurred(), "Failed to query Prometheus")
		g.Expect(condition(value)).To(BeTrue(),
			fmt.Sprintf("%s (query: %s, value: %.2f)", description, query, value))
	}, timeout, 2*time.Second).Should(Succeed()) //nolint:mnd // reasonable polling interval
}

// getPrometheusURL returns the URL for accessing Prometheus UI
func getPrometheusURL() string {
	return "http://localhost:19090"
}

// ensurePrometheusClient lazily initializes the shared Prometheus client so a spec
// can assert on metrics without its suite having wired setupPrometheusClient() in a
// BeforeAll. The Prometheus port-forward is global to the e2e run, so this is safe
// from any suite.
func ensurePrometheusClient() {
	if promAPI == nil {
		setupPrometheusClient()
	}
}

// waitForCommitInNamespace blocks until gitopsreverser_git_commits_total reports at least
// one commit for a BranchWorker whose GitBranch lives in namespace. Because each e2e
// suite creates its GitBranches in a unique namespace (testNamespaceFor), this
// isolates the calling spec's commits from any other spec committing in parallel — the
// robust replacement for scraping operator logs for "git commit created". The metric
// helper's Eventually poll absorbs the ~5s Prometheus scrape interval, and the per-event
// and backfill-resync commit paths both feed this one counter.
func waitForCommitInNamespace(namespace string) {
	ensurePrometheusClient()
	query := fmt.Sprintf(
		`sum(gitopsreverser_git_commits_total{gitbranch_namespace=%q}) or vector(0)`,
		namespace,
	)
	waitForMetricWithTimeout(
		query,
		func(v float64) bool { return v > 0 },
		fmt.Sprintf("a commit was created for a GitBranch in namespace %q", namespace),
		45*time.Second, //nolint:mnd // matches the prior log-scrape Eventually budget
	)
}

// renderTemplate loads and executes a Go template file with the given data
// Returns the rendered string or an error if loading or execution fails.
func renderTemplate(templatePath string, data interface{}) (string, error) {
	tmpl, err := template.ParseFiles(templatePath)
	if err != nil {
		return "", fmt.Errorf("failed to parse template %s: %w", templatePath, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template %s: %w", templatePath, err)
	}
	return buf.String(), nil
}

// applyFromTemplate renders a template with data and applies it via kubectl using stdin streaming
// Returns an error if rendering or kubectl execution fails.
// extraArgs allows passing additional kubectl arguments (e.g., "--dry-run", "--server-side")
func applyFromTemplate(templatePath string, data interface{}, namespace string, extraArgs ...string) error {
	yamlContent, err := renderTemplate(templatePath, data)
	if err != nil {
		return err
	}

	args := append([]string{"apply", "-f", "-"}, extraArgs...)
	_, err = kubectlRunWithStdin(namespace, yamlContent, args...)
	return err
}

// getBaseFolder returns the baseFolder used by GitDestination in e2e tests.
// Must satisfy the CRD validation (POSIX-like relative path, no traversal).
func getBaseFolder() string {
	return "e2e"
}

// e2eCommitWindow is the commit window every spec gets unless it asks for another: zero, so each
// event becomes its own commit and an assertion never has to wait out a silence timer.
//
// It is set on the GitTarget because that is where the field lives — it moved off GitProvider,
// where the whole suite used to set it once per provider.
const e2eCommitWindow = "0s"

// e2eCommitMaxDuration uses the five-minute ceiling so specs with a long idleTimeout can
// exercise non-timer closes without the one-minute default ending collection first.
const e2eCommitMaxDuration = "5m"

// e2eSchemaDefaultWindow asks for a GitTarget with no spec.commit.window at all, so the schema's
// defaults apply: what a user who tunes nothing gets.
const e2eSchemaDefaultWindow = ""

// gitBranchName is the GitBranch the e2e helpers create for a GitProvider's branch: one per
// provider and branch, in the provider's namespace, so every GitTarget the helpers create on that
// branch shares it.
func gitBranchName(providerName, branch string) string {
	return providerName + "-" + strings.ReplaceAll(strings.ToLower(branch), "/", "-")
}

// gitBranchProviderLabel marks the GitBranches the helpers create with the GitProvider they name, so
// deleting that GitProvider in a spec's cleanup deletes them too (deleteGitProvider). A GitBranch
// left behind keeps holding its repository branch, and the next spec's GitBranch on that branch
// would report BranchConflict.
const gitBranchProviderLabel = "e2e.configbutler.ai/git-provider"

// deleteGitProvider deletes a GitProvider and the GitBranches the helpers created for it, waiting
// for the GitBranches' finalizers so their branch is free when the next spec claims it.
func deleteGitProvider(namespace, name string) {
	_, _ = kubectlRunInNamespace(namespace, "delete", "gitbranch", "-l", gitBranchProviderLabel+"="+name,
		"--ignore-not-found=true", "--wait=true", "--timeout=60s")
	_, _ = kubectlRunInNamespace(namespace, "delete", "gitprovider", name, "--ignore-not-found=true")
}

// gitBranchManifest is the GitBranch gitBranchName(providerName, "main") in namespace, as a YAML
// document followed by a separator, for a spec that applies its GitTarget as an inline manifest.
// GitTargets in its own namespace may write through it, and in sharedWith.
func gitBranchManifest(namespace, providerName string, sharedWith ...string) string {
	const branch = "main"
	return fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: GitBranch
metadata:
  name: %s
  namespace: %s
  labels:
    %s: %s
spec:
  gitProviderRef:
    name: %s
  branch: %s
  allowedGitTargets:%s
---
`, gitBranchName(providerName, branch), namespace, gitBranchProviderLabel, providerName, providerName, branch,
		gitBranchWritersYAML(sharedWith...))
}

// gitBranchWritersYAML is the entries of a GitBranch's allowedGitTargets, each on its own line and
// indented under that key: its own namespace, and the namespaces in sharedWith.
func gitBranchWritersYAML(sharedWith ...string) string {
	writers := "\n    - consumerNamespaces: {from: Same}"
	if len(sharedWith) > 0 {
		writers += fmt.Sprintf("\n    - consumerNamespaces: {from: Names, names: [%s]}", strings.Join(sharedWith, ", "))
	}
	return writers
}

// createGitTarget creates a GitTarget on the GitBranch of a GitProvider's branch, creating that
// GitBranch too (applying it again is a no-op), with a path.
func createGitTarget(name, namespace, providerName, path, branch string) {
	createGitTargetWithCommitWindow(name, namespace, providerName, path, branch, e2eCommitWindow)
}

// createGitTargetWithCommitWindow is createGitTarget with an explicit spec.commit.window.idleTimeout, for the
// specs that need a window long enough that a silence timeout cannot be what produced a commit.
func createGitTargetWithCommitWindow(name, namespace, providerName, path, branch, commitWindow string) {
	createGitTargetWithOptions(name, namespace, providerName, path, branch,
		e2eEncryptionRefName, false, gitTargetCommitOptions{Window: commitWindow})
}

// createGitTargetWithCommitMessage is createGitTarget with custom message templates, which are a
// GitTarget field: a commit's wording describes the folder it writes to.
func createGitTargetWithCommitMessage(
	name, namespace, providerName, path, branch string,
	commit gitTargetCommitOptions,
) {
	if commit.Window == "" {
		commit.Window = e2eCommitWindow
	}
	createGitTargetWithOptions(name, namespace, providerName, path, branch,
		e2eEncryptionRefName, false, commit)
}

func createGitTargetWithEncryptionOptions(
	name,
	namespace,
	providerName,
	path,
	branch,
	encryptionSecretName string,
	generateWhenMissing bool,
) {
	createGitTargetWithOptions(name, namespace, providerName, path, branch,
		encryptionSecretName, generateWhenMissing, gitTargetCommitOptions{Window: e2eCommitWindow})
}

// gitTargetCommitOptions is the GitTarget's spec.commit, as the e2e templates need it. Every field
// here used to be set on the GitProvider.
type gitTargetCommitOptions struct {
	Window            string
	LiveTemplate      string
	ReconcileTemplate string
}

func createGitTargetWithOptions(
	name,
	namespace,
	providerName,
	path,
	branch,
	encryptionSecretName string,
	generateWhenMissing bool,
	commit gitTargetCommitOptions,
) {
	applyGitTarget(name, namespace, providerName, path, branch, "", encryptionSecretName, generateWhenMissing, commit,
		nil)
}

// createGitTargetIgnoring is createGitTarget with spec.ignoredFiles, set from the start: a folder its
// patterns accept is never refused on the way.
func createGitTargetIgnoring(name, namespace, providerName, path, branch string, ignoredFiles []string) {
	applyGitTarget(name, namespace, providerName, path, branch, "", e2eEncryptionRefName, false,
		gitTargetCommitOptions{Window: e2eCommitWindow}, ignoredFiles)
}

// createGitTargetWithParentBranch is createGitTarget whose GitBranch has spec.parentBranch; empty
// omits it.
func createGitTargetWithParentBranch(name, namespace, providerName, path, branch, parentBranch string) {
	applyGitTarget(name, namespace, providerName, path, branch, parentBranch,
		e2eEncryptionRefName, false, gitTargetCommitOptions{Window: e2eCommitWindow}, nil)
}

// e2eKubeProviderName is the KubeProvider every install path renders in the operator's namespace,
// with the operator's own identity: config/kubeprovider-local.yaml, and the chart's kubeProvider.
const e2eKubeProviderName = "local"

// localKubeProviderRef is the spec.kubeProviderRef block, indented for a GitTarget's spec, that
// names the install's KubeProvider. Every GitTarget names its provider; nothing defaults.
func localKubeProviderRef() string {
	return fmt.Sprintf(
		"  kubeProviderRef:\n    name: %s\n    namespace: %s",
		e2eKubeProviderName,
		resolveE2ENamespace(),
	)
}

func applyGitTarget(
	name,
	namespace,
	providerName,
	path,
	branch,
	parentBranch,
	encryptionSecretName string,
	generateWhenMissing bool,
	commit gitTargetCommitOptions,
	ignoredFiles []string,
) {
	By(fmt.Sprintf("creating GitTarget '%s' in ns '%s' on GitBranch '%s' with path '%s'",
		name, namespace, gitBranchName(providerName, branch), path))

	data := struct {
		Name                 string
		Namespace            string
		GitBranchName        string
		ProviderName         string
		Branch               string
		ParentBranch         string
		Path                 string
		EncryptionSecretName string
		GenerateWhenMissing  bool
		CommitWindow         string
		CommitMaxDuration    string
		LiveTemplate         string
		ReconcileTemplate    string
		KubeProviderRef      string
		IgnoredFiles         []string
	}{
		Name:                 name,
		Namespace:            namespace,
		GitBranchName:        gitBranchName(providerName, branch),
		ProviderName:         providerName,
		Branch:               branch,
		ParentBranch:         parentBranch,
		Path:                 path,
		EncryptionSecretName: encryptionSecretName,
		GenerateWhenMissing:  generateWhenMissing,
		CommitWindow:         commit.Window,
		CommitMaxDuration:    e2eCommitMaxDuration,
		LiveTemplate:         commit.LiveTemplate,
		ReconcileTemplate:    commit.ReconcileTemplate,
		KubeProviderRef:      localKubeProviderRef(),
		IgnoredFiles:         ignoredFiles,
	}

	err := applyFromTemplate("test/e2e/templates/gittarget.tmpl", data, namespace)

	Expect(err).NotTo(HaveOccurred(), "Failed to apply GitTarget")
}

// applySOPSAgeKeyToNamespace copies the sops-age-key secret into the given namespace
// so that GitTarget resources created there can reference it for encryption.
// The key data is read directly from E2E_AGE_KEY_FILE to avoid cross-namespace copy issues.
func applySOPSAgeKeyToNamespace(ns string) {
	By(fmt.Sprintf("applying sops-age-key to test namespace '%s'", ns))
	ageKeyFile := strings.TrimSpace(os.Getenv("E2E_AGE_KEY_FILE"))
	Expect(ageKeyFile).NotTo(BeEmpty(), "E2E_AGE_KEY_FILE must be set by BeforeSuite")
	out, err := kubectlRunInNamespace(ns, "create", "secret", "generic", e2eEncryptionRefName,
		"--from-file=identity.agekey="+ageKeyFile,
		"--dry-run=client", "-o", "yaml")
	Expect(err).NotTo(HaveOccurred(), "failed to generate sops-age-key manifest")
	_, err = kubectlRunWithStdin(ns, out, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to apply sops-age-key to test namespace")
}

// cleanupGitTarget deletes a GitTarget resource.
func cleanupGitTarget(name, namespace string) {
	if skipCleanupBecauseResourcesArePreserved(fmt.Sprintf("GitTarget %s/%s", namespace, name), namespace) {
		return
	}
	By(fmt.Sprintf("cleaning up GitTarget '%s' in ns '%s'", name, namespace))
	_, _ = kubectlRunInNamespace(namespace, "delete", "gittarget", name, "--ignore-not-found=true")
}

// cleanupWatchRule deletes a WatchRule resource.
func cleanupWatchRule(name, namespace string) {
	if skipCleanupBecauseResourcesArePreserved(fmt.Sprintf("WatchRule %s/%s", namespace, name), namespace) {
		return
	}
	By(fmt.Sprintf("cleaning up WatchRule '%s' in ns '%s'", name, namespace))
	_, _ = kubectlRunInNamespace(namespace, "delete", "watchrule", name, "--ignore-not-found=true")
}

// cleanupClusterWatchRule deletes a ClusterWatchRule resource.
func cleanupClusterWatchRule(name string) {
	if skipCleanupBecauseResourcesArePreserved(fmt.Sprintf("ClusterWatchRule %s", name), "") {
		return
	}
	By(fmt.Sprintf("cleaning up ClusterWatchRule '%s'", name))
	_, _ = kubectlRun("delete", "clusterwatchrule", name, "--ignore-not-found=true")
}

func cleanupNamespace(name string) {
	if skipCleanupBecauseResourcesArePreserved(fmt.Sprintf("namespace %s", name), name) {
		return
	}
	By(fmt.Sprintf("deleting test namespace '%s'", name))
	// --wait=false: finalizing a namespace takes 5-10s and nothing reads it again, since every
	// test namespace is named for this run's seed. Waiting held the spec's process for it.
	_, _ = kubectlRun("delete", "namespace", name, "--ignore-not-found=true", "--wait=false")
}

func cleanupNamespacedResource(namespace, resource, name string) {
	if skipCleanupBecauseResourcesArePreserved(fmt.Sprintf("%s %s/%s", resource, namespace, name), namespace) {
		return
	}
	if resource == "gitprovider" {
		deleteGitProvider(namespace, name)
		return
	}
	_, _ = kubectlRunInNamespace(namespace, "delete", resource, name, "--ignore-not-found=true")
}

func cleanupClusterResource(resource, name string) {
	if skipCleanupBecauseResourcesArePreserved(fmt.Sprintf("%s %s", resource, name), "") {
		return
	}
	_, _ = kubectlRun("delete", resource, name, "--ignore-not-found=true")
}

func stripKubectlWarnings(output string) string {
	lines := strings.Split(output, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(line, "Warning:") {
			continue
		}
		filtered = append(filtered, line)
	}
	return strings.Join(filtered, "\n")
}

func controllerPodNames() ([]string, error) {
	output, err := kubectlRunInNamespace(
		namespace,
		"get",
		"pods",
		"-l",
		controllerPodLabelSelector,
		"-o",
		"go-template={{ range .items }}{{ if not .metadata.deletionTimestamp }}{{ .metadata.name }}{{ \"\\n\" }}{{ end }}{{ end }}",
	)
	if err != nil {
		return nil, err
	}

	podNames := utils.GetNonEmptyLines(output)
	sort.Strings(podNames)
	return podNames, nil
}

// gitRun runs a git command in the given directory and returns combined output.
func gitRun(dir string, args ...string) (string, error) {
	// #nosec G204 -- Test helper only; command is fixed to git and arguments come from the e2e harness.
	cmd := exec.CommandContext(e2eCommandContext(context.Background()), "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// expectServiceRoutesToPod asserts that the given Service's endpoints resolve
// to exactly the expected controller pod.
func expectServiceRoutesToPod(g Gomega, serviceName, expectedPod string) {
	GinkgoHelper()

	output, err := kubectlRunInNamespace(
		namespace,
		"get",
		"endpoints",
		serviceName,
		"-o",
		// core/v1 Endpoints' OWN targetRef, not one of ours: this names the Pod behind an
		// endpoint address. It is spelled targetRef because Kubernetes spells it that way.
		"jsonpath={.subsets[*].addresses[*].targetRef.name}",
	)
	g.Expect(err).NotTo(HaveOccurred(), "Failed to get %s endpoints", serviceName)

	podSet := map[string]struct{}{}
	for _, line := range utils.GetNonEmptyLines(output) {
		if strings.HasPrefix(line, "Warning:") || strings.Contains(line, "deprecated") {
			continue
		}
		podSet[line] = struct{}{}
	}

	podNames := make([]string, 0, len(podSet))
	for podName := range podSet {
		podNames = append(podNames, podName)
	}

	g.Expect(podNames).To(HaveLen(1), "%s should route to exactly 1 pod", serviceName)
	g.Expect(podNames[0]).To(Equal(expectedPod), "%s should route to the controller pod", serviceName)
}

func dumpFailureDiagnostics() {
	if !CurrentSpecReport().Failed() {
		return
	}

	By("Fetching Kubernetes events")
	eventsOutput, err := kubectlRunInNamespace(
		namespace,
		"get",
		"events",
		"--sort-by=.metadata.creationTimestamp",
	)
	if err == nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "Kubernetes events (newest last):\n%s", eventsOutput)
	} else {
		_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Kubernetes events: %s\n", err)
	}

	By("Fetching CommitRequest diagnostics")
	commitRequestsOutput, err := kubectlRun(
		"get",
		"commitrequests.configbutler.ai",
		"--all-namespaces",
		"-o",
		"yaml",
	)
	if err == nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "CommitRequests:\n%s", commitRequestsOutput)
	} else {
		_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get CommitRequests: %s\n", err)
	}

	By("Fetching CommitWindow diagnostics")
	commitWindowsOutput, err := kubectlRun("get", "commitwindows.configbutler.ai", "--all-namespaces", "-o", "wide")
	if err == nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "CommitWindows:\n%s", commitWindowsOutput)
	} else {
		_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get CommitWindows: %s\n", err)
	}

	podNames, err := controllerPodNames()
	if err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get controller pod names: %s\n", err)
		return
	}
	if len(podNames) == 0 {
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"No controller pods found with selector %q in namespace %q\n",
			controllerPodLabelSelector,
			namespace,
		)
		return
	}

	for _, podName := range podNames {
		By(fmt.Sprintf("Fetching controller manager pod logs for %s", podName))
		controllerLogs, logsErr := kubectlRunInNamespace(
			namespace,
			"logs",
			podName,
			"--since=10m",
		)
		if logsErr == nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs for %s from the last 10m:\n%s", podName, controllerLogs)
		} else {
			_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get controller logs for %s: %s\n", podName, logsErr)
		}

		By(fmt.Sprintf("Fetching controller manager pod description for %s", podName))
		podDescription, describeErr := kubectlRunInNamespace(namespace, "describe", "pod", podName)
		if describeErr == nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "Pod description for %s:\n%s", podName, podDescription)
		} else {
			_, _ = fmt.Fprintf(GinkgoWriter, "Failed to describe controller pod %s: %s\n", podName, describeErr)
		}
	}
}
