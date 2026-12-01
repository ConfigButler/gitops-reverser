// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A save on a GitTarget that mirrors Deployments and flunders. The wardle sample API server keeps
// flunders in an etcd of its own, so their resourceVersions count on their own, and the save's
// barrier cannot list flunders at the save's resourceVersion: the API server refuses it
// (docs/design/save-barrier.md#assumptions, A1 and A2). The barrier must fall back to the list as the
// collection is now, remember the refusal, and still wait, not fail or time out, while it orders the
// Deployment edit made before each save ahead of it.
//
// The saves are of Deployment edits: a flunder write is not credited to the person who files the
// save (an aggregated API's audit event names no object), so a window it opened is not theirs.
var _ = Describe("Save Request beside an aggregated API", Label("aggregated-api", "commit-request"), Ordered, func() {
	const basePath = "e2e/aggregated-save"

	var (
		ns, provider, target, watchRule string
		repo                            *RepoArtifacts
	)

	BeforeAll(func() {
		seed := GinkgoRandomSeed()
		ns = testNamespaceFor("aggregated-save")
		provider = fmt.Sprintf("aggregated-save-provider-%d", seed)
		target = fmt.Sprintf("aggregated-save-target-%d", seed)
		watchRule = fmt.Sprintf("aggregated-save-watchrule-%d", seed)

		_, _ = kubectlRun("create", "namespace", ns)
		repo = SetupRepo(resolveE2EContext(), ns, fmt.Sprintf("e2e-aggregated-save-%d", seed))
		_, err := kubectlRunInNamespace(ns, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred())
		applySOPSAgeKeyToNamespace(ns)

		createReadyGitProvider(provider, ns, repo.GitSecretHTTP, repo.RepoURLHTTP)
		// A long window: only a save can produce a commit here.
		createValidatedGitTargetWithCommitWindow(target, ns, provider, basePath, "300s")
		_, err = kubectlRunWithStdin(ns, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: %s
  namespace: %s
spec:
  gitTargetRef:
    name: %s
  rules:
  - apiGroups: ["apps"]
    apiVersions: ["v1"]
    resources: ["deployments"]
  - apiGroups: ["wardle.example.com"]
    apiVersions: ["v1alpha1"]
    resources: ["flunders"]
`, watchRule, ns, target), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred())
		verifyResourceStatus("watchrule", watchRule, ns, "True", "Succeeded", "")
		waitForStreamsRunning(target, ns)
	})

	AfterAll(func() {
		cleanupPipeline(ns, provider, target, watchRule)
		cleanupNamespace(ns)
	})

	It("orders the edit made just before each save ahead of it, through the flunder list's fallback", func() {
		seed := GinkgoRandomSeed()
		name := fmt.Sprintf("beside-flunders-%d", seed)
		path := fmt.Sprintf("%s/%s/apps/deployments/%s.yaml", basePath, ns, name)
		diagnostics := func() string { return recentCommitDiagnostics(repo.CheckoutDir, basePath) }

		By("committing a Deployment with a first save")
		applyScaleTestDeployment(ns, name, 0)
		first := fmt.Sprintf("aggregated-first-%d", seed)
		applyCommitRequest(ns, first, target, "add a deployment beside the flunders")
		var baseSHA string
		Eventually(func(g Gomega) {
			baseSHA = expectCommitRequestCommitted(g, ns, first, diagnostics())
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		expectSaveBarrierWaited(ns, first)

		// The first save's barrier learned the refusal; these take the remembered fallback at once.
		var lastSHA string
		for round := 1; round <= 2; round++ {
			By(fmt.Sprintf("round %d: editing the Deployment and saving at once", round))
			edit := fmt.Sprintf("edited-%d", round)
			_, err := kubectlRunInNamespace(ns, "annotate", "--overwrite", "deployment", name,
				"e2e.configbutler.ai/edit="+edit)
			Expect(err).NotTo(HaveOccurred())
			save := fmt.Sprintf("aggregated-save-%d-%d", round, seed)
			applyZeroWindowSave(ns, save, target, fmt.Sprintf("edit the deployment, round %d", round))

			var sha string
			Eventually(func(g Gomega) {
				sha = expectCommitRequestCommitted(g, ns, save, diagnostics())
			}, 2*time.Minute, 2*time.Second).Should(Succeed())
			expectSaveBarrierWaited(ns, save)

			By(fmt.Sprintf("round %d: verifying the save's commit holds the edit", round))
			Eventually(func(g Gomega) { pullLatestRepoState(g, repo.CheckoutDir) },
				30*time.Second, time.Second).Should(Succeed())
			changes, err := gitRun(repo.CheckoutDir, "diff-tree", "-r", "--name-status", "--no-commit-id", sha)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Split(strings.TrimSpace(changes), "\n")).To(ConsistOf("M\t"+path), diagnostics())
			content, err := gitRun(repo.CheckoutDir, "show", sha+":"+path)
			Expect(err).NotTo(HaveOccurred())
			Expect(content).To(ContainSubstring("e2e.configbutler.ai/edit: "+edit),
				"the save's commit must hold the edit made before it")
			lastSHA = sha
		}

		By("verifying the refused flunder lists were timed as lists of the collection as it is now")
		ensurePrometheusClient()
		waitForMetric(
			`sum(gitopsreverser_barrier_list_duration_seconds_count{barrier="save",list="now"}) or vector(0)`,
			func(v float64) bool { return v >= 3 },
			"each save's flunder list fell back to the list as the collection is now",
		)

		By("verifying nothing commits after the saves")
		Consistently(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)
			commits, err := gitRun(repo.CheckoutDir, "rev-list", "--count", baseSHA+"..main")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(commits)).To(Equal("2"), diagnostics())
			head, err := gitRun(repo.CheckoutDir, "rev-parse", "main")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(head)).To(Equal(lastSHA))
		}, 8*time.Second, 2*time.Second).Should(Succeed())
	})
})
