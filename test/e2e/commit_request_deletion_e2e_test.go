// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A save made right after its writes, one of them a deletion, holds them all. A deletion is in no
// list, so the save's barrier waits for it through the objects its watch stream still holds
// (docs/design/commit-trailers-and-watched-saves.md). With maxDuration: "0s" the save ends its window
// the moment it attaches, so a deletion that reached the worker after the attach would commit on its
// own, under the generated message.
var _ = Describe("Save Request after a deletion", Label("commit-request", "audit-consumer"), Ordered, func() {
	const basePath = "e2e/commit-request-deletion"

	var p windowedDeploymentPipeline

	BeforeAll(func() {
		// A long window: only a save can produce a commit here.
		p = setupWindowedDeploymentPipeline("commit-request-deletion", basePath, "300s")
	})

	AfterAll(func() {
		cleanupPipeline(p.ns, p.gitProvider, p.gitTarget, p.watchRule)
		cleanupNamespace(p.ns)
	})

	It("commits an edit and a deletion made just before the save in the save's one commit", func() {
		seed := GinkgoRandomSeed()
		kept := fmt.Sprintf("kept-%d", seed)
		deleted := fmt.Sprintf("deleted-%d", seed)
		pathOf := func(name string) string {
			return fmt.Sprintf("%s/%s/apps/deployments/%s.yaml", basePath, p.ns, name)
		}

		By("committing two Deployments with a first save")
		applyScaleTestDeployment(p.ns, kept, 0)
		applyScaleTestDeployment(p.ns, deleted, 0)
		first := fmt.Sprintf("first-save-%d", seed)
		applyCommitRequest(p.ns, first, p.gitTarget, "add two deployments")
		var baseSHA string
		Eventually(func(g Gomega) {
			baseSHA = expectCommitRequestCommitted(g, p.ns, first,
				recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("editing one Deployment, deleting the other, and saving at once")
		_, err := kubectlRunInNamespace(p.ns, "annotate", "deployment", kept, "e2e.configbutler.ai/edit=1")
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectlRunInNamespace(p.ns, "delete", "deployment", deleted, "--wait=false")
		Expect(err).NotTo(HaveOccurred())
		save := fmt.Sprintf("save-with-deletion-%d", seed)
		message := "remove a deployment and edit another"
		_, err = kubectlRunWithStdin(p.ns, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: CommitRequest
metadata:
  name: %s
spec:
  gitTargetRef:
    name: %s
  message: %q
  window:
    attach: CurrentOrNext
    attachTimeout: "10s"
    maxDuration: "0s"
`, save, p.gitTarget, message), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred())

		var reportedSHA string
		Eventually(func(g Gomega) {
			reportedSHA = expectCommitRequestCommitted(g, p.ns, save,
				recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying the save's one commit holds the edit and the deletion, and nothing commits after it")
		Consistently(func(g Gomega) {
			pullLatestRepoState(g, p.repo.CheckoutDir)
			commits, logErr := gitRun(p.repo.CheckoutDir, "rev-list", baseSHA+"..main")
			g.Expect(logErr).NotTo(HaveOccurred())
			g.Expect(strings.Fields(commits)).To(Equal([]string{reportedSHA}),
				"the deletion must not commit on its own after the save\n%s",
				recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
		}, 8*time.Second, 2*time.Second).Should(Succeed())

		changes, err := gitRun(p.repo.CheckoutDir, "diff-tree", "-r", "--name-status", "--no-commit-id", reportedSHA)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Split(strings.TrimSpace(changes), "\n")).To(ConsistOf(
			"M\t"+pathOf(kept),
			"D\t"+pathOf(deleted),
		))
		body, err := gitRun(p.repo.CheckoutDir, "log", "-1", "--pretty=%B", reportedSHA)
		Expect(err).NotTo(HaveOccurred())
		Expect(messageBeforeTrailers(body)).To(Equal(message))
		if !configuredAuthorModeEnabled() {
			expectEveryRecordStrong(Default, p.repo.CheckoutDir, reportedSHA)
		}
	})
})
