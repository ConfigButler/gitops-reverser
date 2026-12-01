// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A save on a GitTarget that mirrors flunders, which the wardle sample API server keeps in an etcd
// of its own. Its resourceVersions count on their own, so the save's barrier cannot list flunders at
// the save's resourceVersion: the API server refuses it (docs/design/save-barrier.md#assumptions,
// A1 and A2). The barrier falls back to the list as the collection is now, remembers the refusal,
// and must still wait, not time out, and still order the edit made before the save ahead of it.
var _ = Describe("Save Request on an aggregated API", Label("aggregated-api", "commit-request"), Ordered, func() {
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
		Expect(applyFromTemplate("test/e2e/templates/aggregated-api/watchrule-flunder.tmpl", struct {
			Name          string
			Namespace     string
			GitTargetName string
		}{Name: watchRule, Namespace: ns, GitTargetName: target}, ns)).To(Succeed())
		verifyResourceStatus("watchrule", watchRule, ns, "True", "Succeeded", "")
		waitForStreamsRunning(target, ns)
	})

	AfterAll(func() {
		_, _ = kubectlRunInNamespace(ns, "delete", "flunders", "--all", "--ignore-not-found=true")
		cleanupPipeline(ns, provider, target, watchRule)
		cleanupNamespace(ns)
	})

	It("orders a flunder edit made just before each save ahead of it, through the barrier's fallback", func() {
		seed := GinkgoRandomSeed()
		name := fmt.Sprintf("saved-flunder-%d", seed)
		path := fmt.Sprintf("%s/%s/wardle.example.com/flunders/%s.yaml", basePath, ns, name)
		applyFlunder := func(reference string) {
			_, err := kubectlRunWithStdin(ns, fmt.Sprintf(`apiVersion: wardle.example.com/v1alpha1
kind: Flunder
metadata:
  name: %s
  namespace: %s
spec:
  reference: %s
`, name, ns, reference), "apply", "-f", "-")
			Expect(err).NotTo(HaveOccurred())
		}
		diagnostics := func() string { return recentCommitDiagnostics(repo.CheckoutDir, basePath) }

		By("committing the flunder with a first save")
		applyFlunder("first")
		first := fmt.Sprintf("aggregated-first-%d", seed)
		applyCommitRequest(ns, first, target, "add a flunder")
		var baseSHA string
		Eventually(func(g Gomega) {
			baseSHA = expectCommitRequestCommitted(g, ns, first, diagnostics())
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		// The first save learns the refusal; the second takes the remembered fallback at once.
		var lastSHA string
		for round := 1; round <= 2; round++ {
			By(fmt.Sprintf("round %d: editing the flunder and saving at once", round))
			reference := fmt.Sprintf("edited-%d", round)
			applyFlunder(reference)
			save := fmt.Sprintf("aggregated-save-%d-%d", round, seed)
			applyZeroWindowSave(ns, save, target, fmt.Sprintf("edit the flunder, round %d", round))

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
			Expect(content).To(ContainSubstring("reference: "+reference),
				"the save's commit must hold the edit made before it")
			lastSHA = sha
		}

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
