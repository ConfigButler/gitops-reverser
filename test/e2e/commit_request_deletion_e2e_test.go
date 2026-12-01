// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"strconv"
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
		applyZeroWindowSave(p.ns, save, p.gitTarget, message)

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
		expectSaveBarrierWaited(p.ns, save)

		By("verifying the timing metrics recorded the saves and every change they pushed")
		expectSaveTimingMetrics(p.ns, p.gitTarget, 4)
	})

	// The barrier lists each collection as it stood at the save's resourceVersion, so an object
	// written before the save and again right after it shows the earlier write, and the save waits
	// for it. A list made now shows only the later write, past the save, and no mark covers the
	// earlier one: when the stream had not handled it yet, the save attached first and, with
	// maxDuration: "0s", its commit lacked the edit. Three rounds, because the old order lost only
	// when the stream lagged the save.
	It("commits the write made just before the save of an object written again right after it", func() {
		seed := GinkgoRandomSeed()
		twice := fmt.Sprintf("twice-%d", seed)
		path := fmt.Sprintf("%s/%s/apps/deployments/%s.yaml", basePath, p.ns, twice)

		By("committing the Deployment with a first save")
		applyScaleTestDeployment(p.ns, twice, 0)
		first := fmt.Sprintf("twice-first-%d", seed)
		applyCommitRequest(p.ns, first, p.gitTarget, "add the deployment written twice")
		Eventually(func(g Gomega) {
			expectCommitRequestCommitted(g, p.ns, first, recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		for round := 1; round <= 3; round++ {
			By(fmt.Sprintf("round %d: editing, saving, and editing the same Deployment again at once", round))
			before := fmt.Sprintf("before-%d", round)
			after := fmt.Sprintf("after-%d", round)
			_, err := kubectlRunInNamespace(p.ns, "annotate", "--overwrite", "deployment", twice,
				"e2e.configbutler.ai/edit="+before)
			Expect(err).NotTo(HaveOccurred())
			save := fmt.Sprintf("twice-save-%d-%d", round, seed)
			applyZeroWindowSave(p.ns, save, p.gitTarget, "save round "+strconv.Itoa(round))
			_, err = kubectlRunInNamespace(p.ns, "annotate", "--overwrite", "deployment", twice,
				"e2e.configbutler.ai/edit="+after)
			Expect(err).NotTo(HaveOccurred())

			var sha string
			Eventually(func(g Gomega) {
				sha = expectCommitRequestCommitted(g, p.ns, save, recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
			}, 2*time.Minute, 2*time.Second).Should(Succeed())

			By(fmt.Sprintf("round %d: verifying the save's commit holds the edit made before it", round))
			Eventually(func(g Gomega) { pullLatestRepoState(g, p.repo.CheckoutDir) },
				30*time.Second, time.Second).Should(Succeed())
			changes, err := gitRun(p.repo.CheckoutDir, "diff-tree", "-r", "--name-status", "--no-commit-id", sha)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Split(strings.TrimSpace(changes), "\n")).To(ConsistOf("M\t"+path),
				"the save's commit must hold the edit made before it\n%s",
				recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
			content, err := gitRun(p.repo.CheckoutDir, "show", sha+":"+path)
			Expect(err).NotTo(HaveOccurred())
			Expect(content).To(Or(
				ContainSubstring("e2e.configbutler.ai/edit: "+before),
				ContainSubstring("e2e.configbutler.ai/edit: "+after),
			), "the committed Deployment must carry this round's edit, the one before the save at least")
			expectSaveBarrierWaited(p.ns, save)
		}
	})
})

// applyZeroWindowSave files a save that ends its window the moment it attaches: whatever reached the
// branch worker after the attach is not in its commit.
func applyZeroWindowSave(namespace, name, gitTarget, message string) {
	_, err := kubectlRunWithStdin(namespace, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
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
`, name, gitTarget, message), "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred())
}

// expectSaveBarrierWaited asserts that the save's barrier waited for every stream: a barrier that
// timed out, or could not be placed, says so on the request's Ready message.
func expectSaveBarrierWaited(namespace, name string) {
	outcome := readCommitRequestOutcome(Default, namespace, name)
	Expect(outcome.Message).NotTo(ContainSubstring("attached before every watch stream"),
		"the save's barrier timed out\n%s", outcome)
	Expect(outcome.Message).NotTo(ContainSubstring("attached without waiting"),
		"the save's barrier could not be placed\n%s", outcome)
}

// expectSaveTimingMetrics asserts what the timing metrics recorded for a GitTarget whose saves pushed
// changes (docs/interpreting-metrics.md, "How long until a change is in Git?"). The edit-to-push
// histogram carries the GitTarget, so its count is this spec's alone: every change, measured from the
// API server's own time when attribution linked it strongly. The save histograms carry no GitTarget
// and are shared with every spec, so for them it asserts only that a committed save was split into
// its stages and that a barrier waited.
func expectSaveTimingMetrics(namespace, gitTarget string, changes int) {
	GinkgoHelper()
	ensurePrometheusClient()
	start := `start=~".+"`
	if !configuredAuthorModeEnabled() {
		start = `start="accepted"`
	}
	waitForMetric(
		fmt.Sprintf(`sum(gitopsreverser_git_write_to_push_duration_seconds_count{gittarget_namespace=%q,`+
			`gittarget_name=%q,%s}) or vector(0)`, namespace, gitTarget, start),
		func(v float64) bool { return v == float64(changes) },
		fmt.Sprintf("%d changes timed from edit to push (%s)", changes, start),
	)
	for _, stage := range []string{"claim", "attach", "window", "publish", "report"} {
		waitForMetric(
			fmt.Sprintf(
				`sum(gitopsreverser_commit_request_stage_duration_seconds_count{stage=%q}) or vector(0)`,
				stage,
			),
			func(v float64) bool { return v >= 1 },
			"a committed save's "+stage+" stage was timed",
		)
	}
	waitForMetric(
		`sum(gitopsreverser_commit_request_duration_seconds_count{outcome="committed"}) or vector(0)`,
		func(v float64) bool { return v >= 1 },
		"a committed save was timed end to end",
	)
	waitForMetric(
		`sum(gitopsreverser_commit_request_barrier_duration_seconds_count{outcome="waited"}) or vector(0)`,
		func(v float64) bool { return v >= 1 },
		"a save barrier that waited was timed",
	)
}
