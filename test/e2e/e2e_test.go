// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"filippo.io/age"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/test/utils"
)

const defaultE2EAgeKeyPath = "/tmp/e2e-age-key.txt"

func readSOPSAgeKeyFromFile(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read age key file: %w", err)
	}

	for _, line := range strings.Split(string(content), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "AGE-SECRET-KEY-") {
			return trimmed, nil
		}
	}

	return "", fmt.Errorf("no AGE-SECRET-KEY found in %s", path)
}

func getE2EAgeKeyPath() string {
	if value := strings.TrimSpace(os.Getenv("E2E_AGE_KEY_FILE")); value != "" {
		return value
	}
	return defaultE2EAgeKeyPath
}

func deriveAgeRecipient(identityString string) (string, error) {
	identity, err := age.ParseX25519Identity(strings.TrimSpace(identityString))
	if err != nil {
		return "", fmt.Errorf("parse age identity: %w", err)
	}
	return identity.Recipient().String(), nil
}

func decryptWithControllerSOPS(ciphertext []byte, ageKey string) (string, error) {
	podName, err := discoverControllerPodName(namespace)
	if err != nil {
		return "", err
	}

	cmd := kubectlCmdInNamespace(
		context.Background(),
		namespace,
		"exec",
		"-i",
		podName,
		"--",
		"env", fmt.Sprintf("SOPS_AGE_KEY=%s", ageKey),
		"/usr/local/bin/sops", "--decrypt", "--input-type", "yaml", "--output-type", "yaml", "/dev/stdin",
	)
	cmd.Stdin = bytes.NewReader(ciphertext)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("decrypt with controller sops failed: %w: %s", err, strings.TrimSpace(string(output)))
	}

	return string(output), nil
}

// encryptWithControllerSOPS encrypts the data of a Secret manifest for an age recipient, as a person does with the sops
// command.
func encryptWithControllerSOPS(manifest, recipient string) (string, error) {
	podName, err := discoverControllerPodName(namespace)
	if err != nil {
		return "", err
	}
	cmd := kubectlCmdInNamespace(context.Background(), namespace, "exec", "-i", podName, "--",
		"/usr/local/bin/sops", "--encrypt", "--age", recipient, "--encrypted-regex", "^(data|stringData)$",
		"--input-type", "yaml", "--output-type", "yaml", "/dev/stdin")
	cmd.Stdin = strings.NewReader(manifest)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("encrypt with controller sops failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func discoverControllerPodName(ns string) (string, error) {
	deploymentsOutput, err := kubectlRunInNamespace(
		ns,
		"get",
		"deployments",
		"-o",
		"jsonpath={range .items[*]}{.metadata.name}{\"\\n\"}{end}",
	)
	if err != nil {
		return "", fmt.Errorf("get deployments in namespace %s: %w", ns, err)
	}

	// The folder-apply spec runs folder-apply beside the controller, while other specs run.
	deployments := slices.DeleteFunc(utils.GetNonEmptyLines(deploymentsOutput), func(name string) bool {
		return name == folderApplyService
	})
	if len(deployments) != 1 {
		return "", fmt.Errorf("expected exactly 1 Deployment in namespace %s, found %d", ns, len(deployments))
	}
	deploymentName := deployments[0]

	deploymentOutput, err := kubectlRunInNamespace(ns, "get", "deployment", deploymentName, "-o", "json")
	if err != nil {
		return "", fmt.Errorf("get deployment %s/%s: %w", ns, deploymentName, err)
	}

	var deploymentObj unstructured.Unstructured
	if unmarshalErr := json.Unmarshal([]byte(deploymentOutput), &deploymentObj); unmarshalErr != nil {
		return "", fmt.Errorf("unmarshal deployment %s/%s: %w", ns, deploymentName, unmarshalErr)
	}

	matchLabels, found, matchLabelErr := unstructured.NestedStringMap(
		deploymentObj.Object,
		"spec",
		"selector",
		"matchLabels",
	)
	if matchLabelErr != nil {
		return "", fmt.Errorf("read deployment selector labels %s/%s: %w", ns, deploymentName, matchLabelErr)
	}
	if !found || len(matchLabels) == 0 {
		return "", fmt.Errorf("deployment selector labels are empty for %s/%s", ns, deploymentName)
	}

	keys := make([]string, 0, len(matchLabels))
	for key := range matchLabels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	selectorParts := make([]string, 0, len(keys))
	for _, key := range keys {
		selectorParts = append(selectorParts, fmt.Sprintf("%s=%s", key, matchLabels[key]))
	}
	selector := strings.Join(selectorParts, ",")

	podOutput, err := kubectlRunInNamespace(
		ns,
		"get",
		"pods",
		"-l",
		selector,
		"-o",
		"jsonpath={.items[0].metadata.name}",
	)
	if err != nil {
		return "", fmt.Errorf("get controller pod for selector %q in namespace %s: %w", selector, ns, err)
	}
	podName := strings.TrimSpace(podOutput)
	if podName == "" {
		return "", fmt.Errorf("controller pod name is empty for selector %q in namespace %s", selector, ns)
	}

	return podName, nil
}

const (
	// defaultResourceConditionTimeout / resourceConditionPollInterval back the shared
	// condition-wait helpers below. 90s (vs Gomega's 30s default) absorbs slow-CI and
	// parallel load: after a fresh CRD install the controller's discovery cache can lag
	// tens of seconds before it serves the new GVR and a dependent rule can be planned
	// and reach Ready. The happy path still returns as soon as the condition matches.
	defaultResourceConditionTimeout = "90s"
	resourceConditionPollInterval   = "2s"
)

// resourceConditionTimeout returns the caller-supplied override, or the shared default
// when none (or an empty string) is given.
func resourceConditionTimeout(override []string) string {
	if len(override) > 0 && override[0] != "" {
		return override[0]
	}
	return defaultResourceConditionTimeout
}

// verifyResourceStatus verifies a resource's status conditions match expected values.
// For cluster-scoped resources, provide an empty namespace.
func verifyResourceStatus(resourceType, name, ns, expectedStatus, expectedReason, expectedMessageContains string) {
	verifyResourceCondition(
		resourceType,
		name,
		ns,
		"Ready",
		expectedStatus,
		expectedReason,
		expectedMessageContains,
	)
}

// verifyResourceCondition blocks until the named resource publishes conditionType with the
// expected status (and, when non-empty, reason and message substring). It is the single
// canonical "wait for a CRD status condition" primitive — an empty expectedReason skips the
// reason check (status-only gate), mirroring expectedMessageContains. Pass an optional timeout
// string (e.g. "150s") to override the shared default for slower transitions.
func verifyResourceCondition(
	resourceType, name, ns, conditionType, expectedStatus, expectedReason, expectedMessageContains string,
	timeout ...string,
) {
	By(
		fmt.Sprintf(
			"verifying %s '%s' in ns '%s' condition %s is '%s' with reason '%s'",
			resourceType,
			name,
			ns,
			conditionType,
			expectedStatus,
			expectedReason,
		),
	)
	verifyStatus := func(g Gomega) {
		args := []string{"get", resourceType, name, "-o", "json"}
		if ns != "" {
			args = append(args, "-n", ns)
		}

		output, err := kubectlRun(args...)
		g.Expect(err).NotTo(HaveOccurred())

		var obj unstructured.Unstructured
		g.Expect(json.Unmarshal([]byte(output), &obj)).To(Succeed())

		conditions, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		g.Expect(found).To(BeTrue(), "status.conditions not found")

		var conditionStatus, conditionReason, conditionMessage string
		for _, cond := range conditions {
			condMap, ok := cond.(map[string]interface{})
			if !ok {
				continue
			}
			if condMap["type"] == conditionType {
				conditionStatus, _ = condMap["status"].(string)
				conditionReason, _ = condMap["reason"].(string)
				conditionMessage, _ = condMap["message"].(string)
				break
			}
		}

		// Every assertion below carries the condition's REASON and MESSAGE, because without them a
		// timeout reports only `Expected <string>: False to equal <string>: True` -- which names
		// neither what the controller was waiting for nor what it thought was wrong. Two 90s
		// failures on this helper cost a round of controller-log archaeology each to learn that one
		// said "0/1 streams running (configmaps)" and the other something else entirely. The
		// controller already publishes the answer; the assertion just has to print it.
		// Built ONLY when the assertion is about to fail. A rule's Ready is a COPY of its
		// GitTarget's, not a live view of it: reconcileWatchRuleViaTarget reads the target's stored
		// Ready and folds it in as an independent prerequisite. So a rule reporting a
		// GitTarget-derived reason is ambiguous — the target may genuinely be stuck, or the target
		// may have converged and the rule's copy be stale — and those have completely different
		// searches.
		//
		// Laziness is not an optimisation here. This runs inside an Eventually that polls for up to
		// 90s, so building it eagerly issued a `kubectl get gittarget` per poll per rule wait —
		// load the suite does not need, on the timing-sensitive path these failures live on.
		detail := func() string {
			return fmt.Sprintf("%s %q condition %s: status=%q reason=%q message=%q",
				resourceType, name, conditionType, conditionStatus, conditionReason, conditionMessage) +
				gitTargetConditionDetail(obj, ns)
		}

		if conditionStatus != expectedStatus {
			g.Expect(conditionStatus).To(Equal(expectedStatus), "%s", detail())
		}
		// An empty expectedReason is a status-only gate: the caller does not assert a reason.
		if expectedReason != "" && conditionReason != expectedReason {
			g.Expect(conditionReason).To(Equal(expectedReason), "%s", detail())
		}
		if expectedMessageContains != "" && !strings.Contains(conditionMessage, expectedMessageContains) {
			g.Expect(conditionMessage).To(ContainSubstring(expectedMessageContains), "%s", detail())
		}
	}
	Eventually(verifyStatus, resourceConditionTimeout(timeout), resourceConditionPollInterval).Should(Succeed())
}

// gitTargetConditionDetail renders the referenced GitTarget's conditions for a rule assertion's
// failure message, or "" when the object is not a rule (or names no target). It never fails the
// assertion itself: it is diagnostic garnish, and a lookup error is reported inline rather than
// masking the condition the caller actually asserted — which is also why it takes no Gomega.
func gitTargetConditionDetail(obj unstructured.Unstructured, ns string) string {
	kind := strings.ToLower(obj.GetKind())
	if kind != "watchrule" && kind != "clusterwatchrule" {
		return ""
	}
	targetName, found, _ := unstructured.NestedString(obj.Object, "spec", "gitTargetRef", "name")
	if !found || targetName == "" {
		return ""
	}
	targetNS := ns
	if kind == "clusterwatchrule" {
		if v, ok, _ := unstructured.NestedString(obj.Object, "spec", "gitTargetRef", "namespace"); ok {
			targetNS = v
		}
	}
	out, err := kubectlRun("get", "gittarget", targetName, "-n", targetNS, "-o", "json")
	if err != nil {
		return fmt.Sprintf(" | gittarget %q lookup failed: %v", targetName, err)
	}
	var target unstructured.Unstructured
	if err := json.Unmarshal([]byte(out), &target.Object); err != nil {
		return fmt.Sprintf(" | gittarget %q unreadable: %v", targetName, err)
	}
	conditions, _, _ := unstructured.NestedSlice(target.Object, "status", "conditions")
	parts := make([]string, 0, len(conditions))
	for _, cond := range conditions {
		condMap, ok := cond.(map[string]interface{})
		if !ok {
			continue
		}
		switch condMap["type"] {
		case "Ready", "StreamsRunning", "GitPathAccepted":
			parts = append(parts, fmt.Sprintf("%v=%v(%v: %v)",
				condMap["type"], condMap["status"], condMap["reason"], condMap["message"]))
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf(" | gittarget %q has no conditions yet", targetName)
	}
	return fmt.Sprintf(" | gittarget %q: %s", targetName, strings.Join(parts, "; "))
}

// waitForStreamsRunning blocks until the GitTarget reports StreamsRunning=True. Specs that assert
// live per-event behavior, authorship, or ordering must create asserted resources only after this
// point so the relevant watches are past their replay watermark.
func waitForStreamsRunning(name, ns string) {
	GinkgoHelper()
	verifyResourceCondition("gittarget", name, ns, "StreamsRunning", "True", "", "", "120s")
}

// waitForWatchRuleStreamsRunning blocks until ONE WatchRule reports StreamsRunning=True FOR ITS
// CURRENT GENERATION.
//
// Prefer it over waitForStreamsRunning whenever a spec changes a rule on a GitTarget that is
// ALREADY mirroring. Two things make the target's roll-up the wrong gate there. It answers "is
// every stream this target has running", which such a target answers True to before the changed
// rule has been planned at all; and it is published by the GitTarget controller, so it can still
// be describing the plan from before this apply. A rule's own status is written by the reconcile
// that compiled it, so it cannot report the previous rule's answer.
//
// The generation check is what makes that last sentence true in practice. Between an edit landing
// and its reconcile, the rule still carries the PREVIOUS generation's conditions, and those can
// legitimately read StreamsRunning=True. Without the check this helper returns on the old answer,
// which is the same class of stale-read the target roll-up has.
func waitForWatchRuleStreamsRunning(name, ns string) {
	GinkgoHelper()
	By(fmt.Sprintf("verifying watchrule '%s' in ns '%s' has StreamsRunning=True for its current generation",
		name, ns))
	Eventually(func(g Gomega) {
		output, err := kubectlRunInNamespace(ns, "get", "watchrule", name, "-o", "json")
		g.Expect(err).NotTo(HaveOccurred())
		var obj unstructured.Unstructured
		g.Expect(json.Unmarshal([]byte(output), &obj)).To(Succeed())

		running, why := streamsRunningAtCurrentGeneration(obj)
		g.Expect(running).To(BeTrue(), "%s", why)
	}, resourceConditionTimeout([]string{"120s"}), resourceConditionPollInterval).Should(Succeed())
}

// streamsRunningAtCurrentGeneration is the predicate itself, over a fetched rule object. It is
// separate from the fetch so a spec can assert it against a known-stale status without racing a
// controller.
func streamsRunningAtCurrentGeneration(obj unstructured.Unstructured) (bool, string) {
	// Both generations are read as present-or-refuse rather than defaulted. A missing
	// metadata.generation would otherwise read as 0 and compare equal to a missing
	// status.observedGeneration, so an object carrying neither would satisfy the barrier.
	generation, found, err := unstructured.NestedInt64(obj.Object, "metadata", "generation")
	if err != nil || !found {
		return false, "metadata.generation is absent or malformed; this is not a reconcilable rule"
	}
	observed, found, err := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if err != nil || !found {
		return false, "status.observedGeneration is absent; the rule has not been reconciled yet"
	}
	if observed != generation {
		return false, fmt.Sprintf(
			"status is stale: observedGeneration %d, generation %d — StreamsRunning describes the previous spec",
			observed, generation)
	}

	conditions, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !found {
		return false, "status.conditions is absent"
	}
	for _, cond := range conditions {
		condMap, ok := cond.(map[string]interface{})
		if !ok || condMap["type"] != "StreamsRunning" {
			continue
		}
		status, _ := condMap["status"].(string)
		message, _ := condMap["message"].(string)
		if status == "True" {
			return true, ""
		}
		return false, fmt.Sprintf("StreamsRunning is %s at generation %d: %s", status, generation, message)
	}
	return false, "the rule publishes no StreamsRunning condition"
}

// createReadyGitProvider creates a GitProvider (branch "main") and blocks until it validates repo
// connectivity (Ready=True). It folds the create+verify pair most specs repeat. Commit cadence is
// not a GitProvider concern: see createValidatedGitTargetWithCommitWindow.
func createReadyGitProvider(name, ns, secretName, repoURL string) {
	GinkgoHelper()
	createGitProviderWithURLInNamespace(name, ns, secretName, repoURL)
	verifyResourceStatus("gitprovider", name, ns, "True", "Succeeded", "")
}

// createValidatedGitTarget creates a GitTarget on the "main" branch and blocks until it accepts
// its config (Validated=True). A GitTarget only reaches Ready once a WatchRule wires watches and
// their streams finish replay, so Validated is the meaningful "config accepted" gate at creation
// time; callers gate on the live data plane separately via waitForStreamsRunning.
func createValidatedGitTarget(name, ns, providerName, path string) {
	GinkgoHelper()
	createGitTarget(name, ns, providerName, path, "main")
	verifyResourceCondition("gittarget", name, ns, "Validated", "True", "Succeeded", "")
}

// createValidatedGitTargetWithCommitWindow is createValidatedGitTarget with an explicit
// spec.commit.window, for specs that need a window long enough that a silence timeout cannot be
// what produced a commit.
func createValidatedGitTargetWithCommitWindow(name, ns, providerName, path, commitWindow string) {
	GinkgoHelper()
	createGitTargetWithCommitWindow(name, ns, providerName, path, "main", commitWindow)
	verifyResourceCondition("gittarget", name, ns, "Validated", "True", "Succeeded", "")
}

// createValidatedGitTargetWithCommitMessage is createValidatedGitTarget with custom commit-message
// templates.
func createValidatedGitTargetWithCommitMessage(
	name, ns, providerName, path string,
	commit gitTargetCommitOptions,
) {
	GinkgoHelper()
	createGitTargetWithCommitMessage(name, ns, providerName, path, "main", commit)
	verifyResourceCondition("gittarget", name, ns, "Validated", "True", "Succeeded", "")
}

// cleanupPipeline deletes the three namespaced pipeline resources in dependency order (rule, then
// target, then provider) so finalizers settle before the namespace is removed. Callers delete the
// namespace separately (see cleanupNamespace).
func cleanupPipeline(ns, provider, target, watchRule string) {
	GinkgoHelper()
	cleanupWatchRule(watchRule, ns)
	cleanupGitTarget(target, ns)
	cleanupNamespacedResource(ns, "gitprovider", provider)
}

// showControllerLogs displays the current controller logs to help with debugging during test execution.
func showControllerLogs(context string) {
	By(fmt.Sprintf("📋 Controller logs %s:", context))

	// Get the controller pod name dynamically
	podName, err := kubectlRunInNamespace(
		namespace,
		"get",
		"pods",
		"-l",
		"control-plane=gitops-reverser",
		"-o",
		"jsonpath={.items[0].metadata.name}",
	)
	if err != nil {
		fmt.Printf("⚠️  Failed to get controller pod name: %v\n", err)
		return
	}

	if strings.TrimSpace(podName) == "" {
		fmt.Printf("⚠️  Controller pod not found yet\n")
		return
	}

	// Get the logs
	output, err := kubectlRunInNamespace(namespace, "logs", strings.TrimSpace(podName), "--tail=20")
	if err != nil {
		fmt.Printf("❌ Failed to get controller logs: %v\n", err)
		return
	}

	fmt.Printf("🔍 Recent controller logs (%s):\n", context)
	fmt.Printf("----------------------------------------\n")
	fmt.Printf("%s\n", output)
	fmt.Printf("----------------------------------------\n")
}
