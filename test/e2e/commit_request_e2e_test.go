// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The CommitRequest suite exercises the "save" signal: a CommitRequest
// object finalizes the open commit window for a GitTarget immediately, instead
// of waiting for the rolling silence timer. The GitProvider is configured with
// a deliberately long commitWindow so that, without the CommitRequest, the
// edit would not be committed for minutes — observing the commit promptly is
// what proves the commit-request path works.
//
// Not Serial: this spec owns a dedicated Gitea repo (its own GitProvider →
// GitTarget → namespace-scoped WatchRule), so the only writer to its main
// branch is its own GitTarget, fed exclusively by audit events from its own
// namespace. The HEAD/SHA assertions below therefore read back only this spec's
// own commit; concurrent audit traffic for other GitTargets lands in other
// repos and cannot move this repo's HEAD. See docs/spec/e2e-serial-registry.md.
var _ = Describe("Save Request", Label("commit-request", "audit-consumer"), Ordered, func() {
	var (
		testNs        string
		repo          *RepoArtifacts
		gitProvName   string
		gitTargetName string
		watchRuleName string
	)

	// commitWindow is long enough that the silence timer cannot be what produces the commit within
	// the assertion timeout below. It is a GitTarget field (spec.commit.window).
	const commitWindow = "300s"

	BeforeAll(func() {
		p := setupWindowedDeploymentPipeline("commit-request", "e2e/commit-request-test", commitWindow)
		testNs, repo, gitProvName, gitTargetName, watchRuleName = p.ns, p.repo, p.gitProvider, p.gitTarget, p.watchRule
	})

	AfterAll(func() {
		cleanupPipeline(testNs, gitProvName, gitTargetName, watchRuleName)
		cleanupNamespace(testNs)
	})

	It("finalizes the open commit window on demand and reports the resulting SHA", func() {
		basePath := "e2e/commit-request-test"
		seed := GinkgoRandomSeed()
		deployName := fmt.Sprintf("commit-request-deploy-%d", seed)
		commitRequestName := fmt.Sprintf("commit-request-save-%d", seed)
		message := fmt.Sprintf("save: save request from e2e seed %d", seed)

		By("creating a Deployment to open a commit window")
		applyScaleTestDeployment(testNs, deployName, 0)

		By("confirming nothing is committed yet — the branch is not even created")
		// The namespace has no Deployments until now, so a brand-new GitTarget whose only edit is
		// still inside the open window has committed nothing at all: main does not exist. This is the
		// pure "defer committing as long as possible / keep the branch clean" behaviour — the initial
		// reconcile had nothing to materialise, so it created no branch.
		Consistently(func(g Gomega) {
			g.Expect(remoteBranchHead(g, repo.CheckoutDir)).To(BeEmpty(),
				"the open commit window must hold the edit; main must not exist until the window is finalized")
		}, 10*time.Second, 2*time.Second).Should(Succeed())

		By("creating a CommitRequest to finalize the open window now")
		applyCommitRequest(testNs, commitRequestName, gitTargetName, message)

		By("waiting for the CommitRequest to commit and push")
		var reportedSHA string
		Eventually(func(g Gomega) {
			reportedSHA = expectCommitRequestCommitted(g, testNs, commitRequestName,
				recentCommitDiagnostics(repo.CheckoutDir, basePath))

			branch := commitRequestField(g, testNs, commitRequestName, "{.status.branch}")
			g.Expect(branch).To(Equal("main"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("verifying the commit landed in Git with the explicit message and the Deployment manifest")
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)

			expectedFile := filepath.Join(repo.CheckoutDir, basePath,
				fmt.Sprintf("%s/apps/deployments/%s.yaml", testNs, deployName))
			info, statErr := os.Stat(expectedFile)
			g.Expect(statErr).NotTo(HaveOccurred(), fmt.Sprintf("Deployment file should exist at %s", expectedFile))
			g.Expect(info.Size()).To(BeNumerically(">", 0))

			subject, logErr := gitRun(repo.CheckoutDir, "log", "-1", "--pretty=%B")
			g.Expect(logErr).NotTo(HaveOccurred())
			g.Expect(messageBeforeTrailers(subject)).To(Equal(message),
				"the explicit spec.message should be used verbatim as the commit message\n%s",
				recentCommitDiagnostics(repo.CheckoutDir, basePath))

			headSHA, shaErr := gitRun(repo.CheckoutDir, "rev-parse", "HEAD")
			g.Expect(shaErr).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(headSHA)).To(Equal(reportedSHA),
				"status.lastCommit should match the commit on the branch\n%s",
				recentCommitDiagnostics(repo.CheckoutDir, basePath))

			// Exactly one new commit: this is the first commit on a fresh
			// repo, so main holds exactly one commit — the save did not also trigger a
			// stray second commit.
			g.Expect(mustCommitCount(repo.CheckoutDir)).To(Equal(1),
				"the save must produce exactly one commit on main\n%s",
				recentCommitDiagnostics(repo.CheckoutDir, basePath))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("verifying the save and its CommitWindow name each other, with the commit")
		Eventually(func(g Gomega) {
			windowName := commitRequestField(g, testNs, commitRequestName, "{.status.commitWindow.name}")
			g.Expect(windowName).NotTo(BeEmpty(), "a request that attached names its window")
			g.Expect(commitRequestField(g, testNs, commitRequestName, "{.status.commitWindow.namespace}")).
				To(Equal(testNs), "the window lives in its GitTarget's namespace")
			window := commitWindowNamed(g, testNs, windowName)
			g.Expect(window.Status.CommitRequest).NotTo(BeNil(), "the window names the request back")
			g.Expect(window.Status.CommitRequest.Name).To(Equal(commitRequestName))
			g.Expect(window.Status.CommitRequest.UID).To(Equal(
				commitRequestField(g, testNs, commitRequestName, "{.metadata.uid}")))
			g.Expect(window.Status.Outcome).To(Equal("Committed"))
			g.Expect(window.Status.Commit).To(Equal(reportedSHA))
			g.Expect(window.Status.CloseReason).To(Equal("MaxDuration"),
				"the request's own maxDuration closed the window it attached to")
			g.Expect(window.objectNames()).To(ContainElement(deployName))
		}, time.Minute, 2*time.Second).Should(Succeed())

		By("verifying the CommitRequest describes the commit as Git holds it")
		described, err := gitRun(repo.CheckoutDir, "log", "-1", "--pretty=%H%n%s%n%an%n%ae")
		Expect(err).NotTo(HaveOccurred())
		Expect(commitRequestField(Default, testNs, commitRequestName,
			`{.status.lastCommit.hash}{"\n"}{.status.lastCommit.message.subject}{"\n"}`+
				`{.status.lastCommit.author.name}{"\n"}{.status.lastCommit.author.email}`)).
			To(Equal(strings.TrimSpace(described)))

		By("verifying the GitTarget names it as the last commit that reached its folder")
		Eventually(func(g Gomega) {
			g.Expect(gitTargetField(g, gitTargetName, testNs, "{.status.lastCommit.hash}")).To(Equal(reportedSHA))
		}, 30*time.Second, time.Second).Should(Succeed())

		if !configuredAuthorModeEnabled() {
			// The round trip admission used to stand in for: the request's author comes from its own
			// audit event, and it is the author of the edit's window, which it saved.
			By("verifying the CommitRequest's author came from audit and authored the commit")
			Eventually(func(g Gomega) {
				author := commitRequestField(g, testNs, commitRequestName, "{.status.author.username}")
				g.Expect(author).NotTo(BeEmpty(), "the request's author is found from its audit event")
				commitAuthor, logErr := gitRun(repo.CheckoutDir, "log", "-1", "--pretty=%an")
				g.Expect(logErr).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(commitAuthor)).To(Equal(author),
					"the request saved its own author's window")
			}, 30*time.Second, 2*time.Second).Should(Succeed())

			// The account: git itself reads the trailers the default framing ends the save with. The
			// Deployment's write is named by the audit ID its fact carried, and the save by its UID.
			By("verifying the commit's trailers name the write and the save")
			uid := commitRequestField(Default, testNs, commitRequestName, "{.metadata.uid}")
			Expect(commitTrailerValues(Default, repo.CheckoutDir, reportedSHA, "Commit-Request")).
				To(Equal([]string{fmt.Sprintf("%s/%s %s", testNs, commitRequestName, uid)}))
			Expect(commitTrailerValues(Default, repo.CheckoutDir, reportedSHA, "Audit-ID-Strong")).
				NotTo(BeEmpty(), "the attributed write is named by its audit ID")
			expectEveryRecordStrong(Default, repo.CheckoutDir, reportedSHA)
		}

		// The wiring check for the metric instruments, made here because this is where the evidence
		// is: the commit above is verified in Git, so a missing series is a broken exporter rather
		// than a spec that did not run. Both queries are scoped to this suite's own GitTarget, so
		// they need no run bookkeeping to isolate from the other parallel processes.
		By("verifying this save reached the CommitRequest outcome counter")
		ensurePrometheusClient()
		waitForMetric(
			fmt.Sprintf(
				`sum(gitopsreverser_commit_requests_total{outcome="committed",`+
					`gittarget_namespace=%q,gittarget_name=%q}) or vector(0)`,
				testNs, gitTargetName),
			func(v float64) bool { return v > 0 },
			"the committed save is counted under its own GitTarget",
		)

		By("verifying the window this save closed is counted and timed under its GitTarget")
		// The save attached to the Deployment's window and its own maxDuration (the 2s default)
		// closed it, so the window is counted under the request's timers, not the target's.
		waitForMetric(
			fmt.Sprintf(
				`sum(gitopsreverser_git_commit_windows_total{close_reason="max_duration",`+
					`timer_source="commit_request",gittarget_namespace=%q,gittarget_name=%q}) or vector(0)`,
				testNs, gitTargetName),
			func(v float64) bool { return v > 0 },
			"the save's window is counted with the timer that closed it",
		)
		waitForMetric(
			fmt.Sprintf(
				`sum(gitopsreverser_git_commit_window_duration_seconds_count{`+
					`gittarget_namespace=%q,gittarget_name=%q}) or vector(0)`,
				testNs, gitTargetName),
			func(v float64) bool { return v > 0 },
			"the save's window has a collection time",
		)

		By("verifying the branch-target join series names this suite's GitTarget")
		waitForMetric(
			fmt.Sprintf(
				`sum(gitopsreverser_git_branch_targets{gittarget_namespace=%q,gittarget_name=%q,`+
					`gitbranch_namespace=%q,gitbranch_name=%q,source_cluster=%q}) `+
					`or vector(0)`,
				testNs, gitTargetName, testNs, gitBranchName(gitProvName, "main"),
				resolveE2ENamespace()+"/"+e2eKubeProviderName),
			func(v float64) bool { return v == 1 },
			"the join series maps this GitTarget to the GitBranch its commits are labelled by",
		)

		By("cleaning up the test Deployment and CommitRequest")
		_, _ = kubectlRunInNamespace(testNs, "delete", "deployment", deployName, "--ignore-not-found=true")
		_, _ = kubectlRunInNamespace(testNs, "delete", "commitrequest", commitRequestName, "--ignore-not-found=true")
	})

	// A save's message comes before the trailer block GitOps Reverser writes, so the API server refuses
	// one carrying a line git would read as a generated trailer: no reader can take it for the account.
	It("refuses a CommitRequest whose message carries an Audit trailer of its own", func() {
		manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: CommitRequest
metadata:
  name: forged-trailer
  namespace: %s
spec:
  gitTargetRef:
    name: %s
  message: %q
`, testNs, gitTargetName, "fix: port\n\nAudit-ID-Strong: 0b7c9a2e-5c0f-4c8e-9a51-6d1f3e2b7a10")
		out, err := kubectlRunWithStdin(testNs, manifest, "create", "-f", "-")
		Expect(err).To(HaveOccurred(), "the API server must refuse the message: %s", out)
		Expect(err.Error() + out).To(ContainSubstring("GitOps Reverser writes those trailers itself"))
		_, getErr := kubectlRunInNamespace(testNs, "get", "commitrequest", "forged-trailer")
		Expect(getErr).To(HaveOccurred(), "nothing was stored")
	})

	// The companion path: once a branch HAS been established (the previous spec's finalize created
	// main), a fresh edit must STILL be held in the open window — an existing branch must not
	// advance until a CommitRequest finalizes it. Together with the spec above this covers both
	// cases of "defer committing as long as possible": an absent branch and an established one.
	It("holds a new edit in the open window without advancing an already-established branch", func() {
		basePath := "e2e/commit-request-test"
		seed := GinkgoRandomSeed()
		deployName := fmt.Sprintf("commit-request-hold-%d", seed)
		commitRequestName := fmt.Sprintf("commit-request-hold-save-%d", seed)
		message := fmt.Sprintf("save: held edit from e2e seed %d", seed)

		By("capturing the branch HEAD the previous spec established")
		var baseSHA string
		Eventually(func(g Gomega) {
			baseSHA = remoteBranchHead(g, repo.CheckoutDir)
			g.Expect(baseSHA).NotTo(BeEmpty(),
				"main must already exist from the previous spec's finalized commit")
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("creating a Deployment to open a new commit window on the existing branch")
		applyScaleTestDeployment(testNs, deployName, 0)

		By("confirming the branch HEAD does NOT advance while the window is open")
		Consistently(func(g Gomega) {
			g.Expect(remoteBranchHead(g, repo.CheckoutDir)).To(Equal(baseSHA),
				"the open commit window must hold the new edit; main must not advance until finalized")
		}, 10*time.Second, 2*time.Second).Should(Succeed())

		By("creating a CommitRequest and confirming the branch then advances with the held edit")
		applyCommitRequest(testNs, commitRequestName, gitTargetName, message)
		Eventually(func(g Gomega) {
			expectCommitRequestCommitted(g, testNs, commitRequestName,
				recentCommitDiagnostics(repo.CheckoutDir, basePath))
			g.Expect(remoteBranchHead(g, repo.CheckoutDir)).NotTo(Equal(baseSHA),
				"finalizing must advance main past the previously-established HEAD")
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("verifying the previously-held edit is now present in Git")
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)
			expected := filepath.Join(repo.CheckoutDir, basePath,
				fmt.Sprintf("%s/apps/deployments/%s.yaml", testNs, deployName))
			_, statErr := os.Stat(expected)
			g.Expect(statErr).NotTo(HaveOccurred(),
				fmt.Sprintf("the held Deployment should exist after finalize at %s", expected))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("cleaning up the held Deployment and CommitRequest")
		_, _ = kubectlRunInNamespace(testNs, "delete", "deployment", deployName, "--ignore-not-found=true")
		_, _ = kubectlRunInNamespace(testNs, "delete", "commitrequest", commitRequestName, "--ignore-not-found=true")
	})

	// A generateName CommitRequest is attributed from its audit fact, keyed by the uid and
	// resourceVersion the API server assigned, so no name recovery from the response body is needed.
	// This spec proves a generateName CommitRequest still finalizes and becomes Ready.
	It("finalizes a CommitRequest created with metadata.generateName", func() {
		basePath := "e2e/commit-request-test"
		seed := GinkgoRandomSeed()
		deployName := fmt.Sprintf("commit-request-gen-deploy-%d", seed)
		commitRequestPrefix := fmt.Sprintf("commit-request-gen-%d-", seed)
		message := fmt.Sprintf("save: generateName save request from e2e seed %d", seed)

		By("creating a Deployment to open a commit window")
		applyScaleTestDeployment(testNs, deployName, 0)

		By("creating a CommitRequest with metadata.generateName")
		generatedName := applyCommitRequestWithGenerateName(testNs, commitRequestPrefix, gitTargetName, message)

		By("waiting for the generated-name CommitRequest to commit")
		Eventually(func(g Gomega) {
			expectCommitRequestCommitted(g, testNs, generatedName,
				recentCommitDiagnostics(repo.CheckoutDir, basePath))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("verifying the commit landed in Git with the explicit message")
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)

			expectedFile := filepath.Join(repo.CheckoutDir, basePath,
				fmt.Sprintf("%s/apps/deployments/%s.yaml", testNs, deployName))
			info, statErr := os.Stat(expectedFile)
			g.Expect(statErr).NotTo(HaveOccurred(), fmt.Sprintf("Deployment file should exist at %s", expectedFile))
			g.Expect(info.Size()).To(BeNumerically(">", 0))

			subject, logErr := gitRun(repo.CheckoutDir, "log", "-1", "--pretty=%B")
			g.Expect(logErr).NotTo(HaveOccurred())
			g.Expect(messageBeforeTrailers(subject)).To(Equal(message),
				"the explicit spec.message should be used verbatim\n%s",
				recentCommitDiagnostics(repo.CheckoutDir, basePath))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("cleaning up the generateName Deployment and CommitRequest")
		_, _ = kubectlRunInNamespace(testNs, "delete", "deployment", deployName, "--ignore-not-found=true")
		_, _ = kubectlRunInNamespace(testNs, "delete", "commitrequest", generatedName, "--ignore-not-found=true")
	})
})

// The UC2 suite exercises a `kubectl apply` bundle that includes a CommitRequest
// as its FIRST document — the deliberately-hard ordering where the save intent
// arrives before the work it is meant to save (docs/spec/commitrequest-design.md). The request
// waits (spec.window.attachTimeout) for the first Deployment to open a window, attaches, and
// collects (spec.window.maxDuration from the attach) while the rest of the bundle arrives, so the
// whole bundle lands in ONE commit carrying the CommitRequest's message.
//
// Its own dedicated Gitea repo (own GitProvider → GitTarget → namespace-scoped
// Deployment WatchRule) makes the one-commit assertion unambiguous: main does not
// exist until the bundle is finalized, so the bundle commit is the only commit on
// main.
var _ = Describe("Save Request Bundle (UC2)", Label("commit-request", "audit-consumer"), Ordered, func() {
	var (
		testNs        string
		repo          *RepoArtifacts
		gitProvName   string
		gitTargetName string
		watchRuleName string
	)

	// A long spec.commit.window so the silence timer can never be what produces the
	// commit — only the CommitRequest finalize may (A1).
	const commitWindow = "300s"

	BeforeAll(func() {
		p := setupWindowedDeploymentPipeline("commit-request-bundle", "e2e/commit-request-bundle", commitWindow)
		testNs, repo, gitProvName, gitTargetName, watchRuleName = p.ns, p.repo, p.gitProvider, p.gitTarget, p.watchRule
	})

	AfterAll(func() {
		cleanupPipeline(testNs, gitProvName, gitTargetName, watchRuleName)
		cleanupNamespace(testNs)
	})

	It("lands a kubectl-apply bundle (CommitRequest first) in one commit with the request's message", func() {
		basePath := "e2e/commit-request-bundle"
		seed := GinkgoRandomSeed()
		message := fmt.Sprintf("bundle save: apply from e2e seed %d", seed)
		commitRequestName := fmt.Sprintf("commit-request-bundle-save-%d", seed)
		deployNames := []string{
			fmt.Sprintf("bundle-deploy-a-%d", seed),
			fmt.Sprintf("bundle-deploy-b-%d", seed),
			fmt.Sprintf("bundle-deploy-c-%d", seed),
		}

		By("confirming nothing is committed yet — the branch does not exist")
		Consistently(func(g Gomega) {
			g.Expect(remoteBranchHead(g, repo.CheckoutDir)).To(BeEmpty(),
				"main must not exist before the bundle is finalized")
		}, 5*time.Second, 1*time.Second).Should(Succeed())

		By("applying a bundle whose FIRST document is a CommitRequest, then three Deployments")
		// The window is sized to comfortably exceed the bundle's per-type ingestion spread, so the
		// collection after the attach is deterministic.
		var bundle strings.Builder
		bundle.WriteString(commitRequestManifest(testNs, commitRequestName, gitTargetName, message, "8s"))
		for _, name := range deployNames {
			bundle.WriteString("---\n")
			bundle.WriteString(deploymentManifest(testNs, name))
		}
		_, err := kubectlRunWithStdin(testNs, bundle.String(), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred(), "failed to apply the CommitRequest+Deployments bundle")

		By("waiting for the bundle's CommitRequest to commit the collected window")
		var reportedSHA string
		Eventually(func(g Gomega) {
			reportedSHA = expectCommitRequestCommitted(g, testNs, commitRequestName,
				recentCommitDiagnostics(repo.CheckoutDir, basePath))

			branch := commitRequestField(g, testNs, commitRequestName, "{.status.branch}")
			g.Expect(branch).To(Equal("main"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("verifying the whole bundle landed in exactly one commit with the request's message")
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)

			// Exactly one commit on the fresh repo's main: the entire bundle — applied
			// across the CommitRequest's attribution and the per-type Deployment stream —
			// collapsed into a single commit.
			g.Expect(mustCommitCount(repo.CheckoutDir)).To(Equal(1),
				"the whole bundle must land in exactly one commit\n%s",
				recentCommitDiagnostics(repo.CheckoutDir, basePath))

			subject, logErr := gitRun(repo.CheckoutDir, "log", "-1", "--pretty=%B")
			g.Expect(logErr).NotTo(HaveOccurred())
			g.Expect(messageBeforeTrailers(subject)).To(Equal(message),
				"the single commit must carry the CommitRequest's message verbatim\n%s",
				recentCommitDiagnostics(repo.CheckoutDir, basePath))

			headSHA, shaErr := gitRun(repo.CheckoutDir, "rev-parse", "HEAD")
			g.Expect(shaErr).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(headSHA)).To(Equal(reportedSHA),
				"status.lastCommit should match the single bundle commit\n%s",
				recentCommitDiagnostics(repo.CheckoutDir, basePath))

			for _, name := range deployNames {
				expected := filepath.Join(repo.CheckoutDir, basePath,
					fmt.Sprintf("%s/apps/deployments/%s.yaml", testNs, name))
				_, statErr := os.Stat(expected)
				g.Expect(statErr).NotTo(HaveOccurred(),
					fmt.Sprintf("every bundled Deployment must be present in the one commit: %s", expected))
			}
		}, 2*time.Minute, 3*time.Second).Should(Succeed())

		By("cleaning up the bundle Deployments and CommitRequest")
		for _, name := range deployNames {
			_, _ = kubectlRunInNamespace(testNs, "delete", "deployment", name, "--ignore-not-found=true")
		}
		_, _ = kubectlRunInNamespace(testNs, "delete", "commitrequest", commitRequestName, "--ignore-not-found=true")
	})

	// The other order: a folder whose files kubectl applies in name order, two ConfigMaps and then
	// the CommitRequest that saves them, with the request's own window left at its defaults. This
	// Describe's GitTarget window is 300s, so the objects' window is certainly open when the request
	// registers, and the commit can come only from the request's finalize (A1): attach: CurrentOrNext
	// joins the window the objects opened. On the schema's defaults that is not certain; see
	// "Save Request Folder (defaults)" below. The request itself is never mirrored.
	It("saves a folder applied with kubectl apply -f (objects first) in one commit with the request's message",
		func() {
			const (
				fixtureRoot = "test/e2e/fixtures/commit-request-folder"
				requestName = "save-app-config"
				message     = "feat: add the app config from a folder"
				ruleName    = "commit-request-folder-configmaps"
			)
			basePath := "e2e/commit-request-bundle"

			By("watching ConfigMaps too, which the folder holds")
			_, err := kubectlRunWithStdin(testNs, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: %s
spec:
  gitTargetRef:
    name: %s
  rules:
    - resources: ["configmaps"]
`, ruleName, gitTargetName), "apply", "-f", "-")
			Expect(err).NotTo(HaveOccurred(), "failed to apply the ConfigMap WatchRule")
			DeferCleanup(func() { cleanupWatchRule(ruleName, testNs) })
			verifyResourceStatus("watchrule", ruleName, testNs, "True", "Succeeded", "")
			waitForStreamsRunning(gitTargetName, testNs)

			// A running stream is not a finished first resync: the ConfigMaps already in the namespace
			// are committed by that resync, after StreamsRunning, and a base taken before it lands
			// counts its commit as the folder's. RenderMatchesLive is True once every watched type has
			// resynced; the branch head is then read once it has stopped moving.
			verifyResourceCondition("gittarget", gitTargetName, testNs, "RenderMatchesLive", "True", "", "", "150s")
			baseSHA := settledRemoteHead(repo.CheckoutDir)

			folder := renderFixtureFolder(fixtureRoot, map[string]string{"__E2E_GITTARGET__": gitTargetName})
			DeferCleanup(func() { _ = os.RemoveAll(folder) })

			By("applying the folder: the ConfigMaps first, then the CommitRequest")
			_, err = kubectlRunInNamespace(testNs, "apply", "-f", folder)
			Expect(err).NotTo(HaveOccurred(), "failed to apply the folder")

			By("waiting for the request to commit the folder")
			var reportedSHA string
			Eventually(func(g Gomega) {
				reportedSHA = expectCommitRequestCommitted(g, testNs, requestName,
					recentCommitDiagnostics(repo.CheckoutDir, basePath))
			}, 2*time.Minute, 2*time.Second).Should(Succeed())

			By("verifying one commit holds both ConfigMaps, under the request's message and author")
			pullLatestRepoState(Default, repo.CheckoutDir)
			commits, err := gitRun(repo.CheckoutDir, "rev-list", baseSHA+"..main")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Fields(commits)).To(Equal([]string{reportedSHA}),
				"the folder lands in exactly one commit, the one the request reports\n%s",
				recentCommitDiagnostics(repo.CheckoutDir, basePath))
			subject, err := gitRun(repo.CheckoutDir, "log", "-1", "--pretty=%B", reportedSHA)
			Expect(err).NotTo(HaveOccurred())
			Expect(messageBeforeTrailers(subject)).To(Equal(message))
			paths, err := gitRun(repo.CheckoutDir, "diff-tree", "-r", "--name-only", "--no-commit-id", reportedSHA)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Fields(paths)).To(ConsistOf(
				fmt.Sprintf("%s/%s/configmaps/app-config.yaml", basePath, testNs),
				fmt.Sprintf("%s/%s/configmaps/app-flags.yaml", basePath, testNs),
			), "the commit changes the two ConfigMaps and nothing else: the CommitRequest is never mirrored")
			if !configuredAuthorModeEnabled() {
				author := commitRequestField(Default, testNs, requestName, "{.status.author.username}")
				commitAuthor, err := gitRun(repo.CheckoutDir, "log", "-1", "--pretty=%an", reportedSHA)
				Expect(err).NotTo(HaveOccurred())
				Expect(author).NotTo(BeEmpty())
				Expect(strings.TrimSpace(commitAuthor)).To(Equal(author), "the person who applied the folder")
			}

			By("cleaning up the folder's objects")
			for _, name := range []string{"app-config", "app-flags"} {
				_, _ = kubectlRunInNamespace(testNs, "delete", "configmap", name, "--ignore-not-found=true")
			}
			_, _ = kubectlRunInNamespace(testNs, "delete", "commitrequest", requestName, "--ignore-not-found=true")
		})
})

// The folder save as a user who tunes nothing gets it: a GitTarget with no spec.commit.window (the
// schema's 5s idleTimeout and 1m maxDuration) and a request with no spec.window (CurrentOrNext, a
// 5s attachTimeout, a 2s maxDuration from the attach). kubectl applies the two ConfigMaps first,
// then the request.
//
// A folder save is not atomic (docs/configuration.md, "Saving a folder with kubectl apply"): the
// window closes 2s after the attach, a write that reaches the worker later commits on its own under
// the generated message, and a request that registers after the objects' window closed waits for a
// next window that never comes and ends NoWindow. So this spec asserts what the defaults guarantee,
// which is weaker than the Describe above: both ConfigMaps reach Git, every commit that holds them
// is the applier's and changes only them (the request is never mirrored), and the request ends
// Committed with its message on the commit it reports, or NoWindow with its message on no commit.
// Which of the two it was, and how many commits, is logged.
var _ = Describe(
	"Save Request Folder (defaults)",
	Label("commit-request", "folder-defaults", "audit-consumer"),
	Ordered,
	func() {
		var p windowedDeploymentPipeline

		BeforeAll(func() {
			p = setupWindowedDeploymentPipeline("commit-request-folder", "e2e/commit-request-folder",
				e2eSchemaDefaultWindow)
		})

		AfterAll(func() {
			cleanupPipeline(p.ns, p.gitProvider, p.gitTarget, p.watchRule)
			cleanupNamespace(p.ns)
		})

		It(
			"saves a folder applied with kubectl apply -f with no timing tuned, and a second apply saves nothing",
			func() {
				const (
					fixtureRoot = "test/e2e/fixtures/commit-request-folder"
					requestName = "save-app-config"
					message     = "feat: add the app config from a folder"
					ruleName    = "commit-request-folder-defaults-configmaps"
				)
				basePath := "e2e/commit-request-folder"
				configMapPaths := []string{
					fmt.Sprintf("%s/%s/configmaps/app-config.yaml", basePath, p.ns),
					fmt.Sprintf("%s/%s/configmaps/app-flags.yaml", basePath, p.ns),
				}

				By("watching ConfigMaps, which the folder holds")
				_, err := kubectlRunWithStdin(p.ns, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: %s
spec:
  gitTargetRef:
    name: %s
  rules:
    - resources: ["configmaps"]
`, ruleName, p.gitTarget), "apply", "-f", "-")
				Expect(err).NotTo(HaveOccurred(), "failed to apply the ConfigMap WatchRule")
				DeferCleanup(func() { cleanupWatchRule(ruleName, p.ns) })
				verifyResourceStatus("watchrule", ruleName, p.ns, "True", "Succeeded", "")
				waitForStreamsRunning(p.gitTarget, p.ns)

				folder := renderFixtureFolder(fixtureRoot, map[string]string{"__E2E_GITTARGET__": p.gitTarget})
				DeferCleanup(func() { _ = os.RemoveAll(folder) })

				By("applying the folder: the ConfigMaps first, then the CommitRequest")
				_, err = kubectlRunInNamespace(p.ns, "apply", "-f", folder)
				Expect(err).NotTo(HaveOccurred(), "failed to apply the folder")

				By("waiting for the request to end, Committed or NoWindow")
				var outcome commitRequestOutcome
				Eventually(func(g Gomega) {
					outcome = readCommitRequestOutcome(g, p.ns, requestName)
					g.Expect(outcome.isTerminal()).To(BeTrue(), "the request has not ended yet\n%s", outcome)
				}, 2*time.Minute, 2*time.Second).Should(Succeed())
				Expect(outcome.Stalled).NotTo(Equal("True"), "the save failed\n%s", outcome)
				Expect(outcome.Reason).To(BeElementOf(commitRequestReasonCommitted, "NoWindow"), "%s", outcome)

				By("waiting for both ConfigMaps to reach Git")
				var saved []string
				Eventually(func(g Gomega) {
					pullLatestRepoState(g, p.repo.CheckoutDir)
					for _, path := range configMapPaths {
						_, statErr := os.Stat(filepath.Join(p.repo.CheckoutDir, path))
						g.Expect(statErr).NotTo(HaveOccurred(), "%s is not in Git yet", path)
					}
					saved = commitsTouching(g, p.repo.CheckoutDir, configMapPaths)
				}, 2*time.Minute, 2*time.Second).Should(Succeed())
				GinkgoWriter.Printf("folder save on the defaults: request %s, the folder in %d commit(s)\n",
					outcome.Reason, len(saved))

				By("checking every commit that holds the folder")
				author := ""
				if !configuredAuthorModeEnabled() {
					author = commitRequestField(Default, p.ns, requestName, "{.status.author.username}")
				}
				for _, sha := range saved {
					paths, err := gitRun(
						p.repo.CheckoutDir,
						"diff-tree",
						"--root",
						"-r",
						"--name-only",
						"--no-commit-id",
						sha,
					)
					Expect(err).NotTo(HaveOccurred())
					// The folder's first commit also adds the GitTarget's bootstrap files, beside the namespace.
					var objects []string
					for _, path := range strings.Fields(paths) {
						if strings.HasPrefix(path, basePath+"/"+p.ns+"/") {
							objects = append(objects, path)
						}
					}
					Expect(objects).To(HaveEach(BeElementOf(configMapPaths)),
						"a commit of the folder changes its ConfigMaps and no other object: the request is never mirrored")
					subject, err := gitRun(p.repo.CheckoutDir, "log", "-1", "--pretty=%B", sha)
					Expect(err).NotTo(HaveOccurred())
					if outcome.Reason == commitRequestReasonCommitted && sha == outcome.Commit {
						Expect(messageBeforeTrailers(subject)).To(Equal(message), "the commit the request reports")
					} else {
						Expect(
							messageBeforeTrailers(subject),
						).NotTo(Equal(message), "only the request's commit carries it")
					}
					if author != "" {
						commitAuthor, err := gitRun(p.repo.CheckoutDir, "log", "-1", "--pretty=%an", sha)
						Expect(err).NotTo(HaveOccurred())
						Expect(strings.TrimSpace(commitAuthor)).To(Equal(author), "the person who applied the folder")
					}
				}
				if outcome.Reason == commitRequestReasonCommitted {
					Expect(saved).To(ContainElement(outcome.Commit), "the request reports a commit of the folder")
				}

				head := ""
				Eventually(func(g Gomega) { head = remoteBranchHead(g, p.repo.CheckoutDir) }).Should(Succeed())

				By("applying the same folder again: nothing is written, so nothing is saved")
				out, err := kubectlRunInNamespace(p.ns, "apply", "-f", folder)
				Expect(err).NotTo(HaveOccurred(), "an unchanged folder applies cleanly")
				Expect(out).To(ContainSubstring("configmap/app-config unchanged"))
				Expect(out).To(ContainSubstring("commitrequest.configbutler.ai/" + requestName + " unchanged"))

				By("applying it with an edited message: the request's spec is immutable")
				saveFile := filepath.Join(folder, "30-save.yaml")
				content, err := os.ReadFile(saveFile)
				Expect(err).NotTo(HaveOccurred())
				Expect(os.WriteFile(saveFile,
					[]byte(strings.Replace(string(content), message, message+", again", 1)), 0o600)).To(Succeed())
				out, err = kubectlRunInNamespace(p.ns, "apply", "-f", folder)
				Expect(err).To(HaveOccurred(), "an edited request is refused")
				Expect(out).To(ContainSubstring("CommitRequest spec is immutable after creation"))

				Consistently(func(g Gomega) {
					g.Expect(remoteBranchHead(g, p.repo.CheckoutDir)).To(Equal(head), "neither apply adds a commit")
					g.Expect(readCommitRequestOutcome(g, p.ns, requestName)).To(Equal(outcome),
						"the finished request keeps its outcome")
				}, 10*time.Second, 2*time.Second).Should(Succeed())
			},
		)
	},
)

// commitsTouching lists the commits on the checkout's HEAD, oldest first, that change any of paths.
func commitsTouching(g Gomega, checkoutDir string, paths []string) []string {
	args := append([]string{"log", "--reverse", "--format=%H", "--"}, paths...)
	out, err := gitRun(checkoutDir, args...)
	g.Expect(err).NotTo(HaveOccurred())
	return strings.Fields(out)
}

// commitRequestManifest renders a single CommitRequest document with an explicit message and a
// window that waits and then collects for the given Go duration each. It is used to build
// multi-document `kubectl apply` bundles where the CommitRequest is the first document.
func commitRequestManifest(namespace, name, gitTargetName, message, window string) string {
	return fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: CommitRequest
metadata:
  name: %s
  namespace: %s
spec:
  gitTargetRef:
    name: %s
  message: %q
  window:
    attachTimeout: %q
    maxDuration: %q
`, name, namespace, gitTargetName, message, window, window)
}

// deploymentManifest renders a single zero-replica Deployment document for use in
// `kubectl apply` bundles. It mirrors applyScaleTestDeployment but returns the YAML
// instead of applying it.
func deploymentManifest(namespace, name string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: %s
spec:
  replicas: 0
  selector:
    matchLabels:
      app.kubernetes.io/name: %s
  template:
    metadata:
      labels:
        app.kubernetes.io/name: %s
    spec:
      containers:
      - name: pause
        image: registry.k8s.io/pause:3.10
`, name, namespace, name, name)
}

// applyCommitRequestWithGenerateName creates a CommitRequest using
// metadata.generateName and returns the server-allocated name. The spec creates its work and this
// CommitRequest back-to-back: the request's author and its work's arrive through the same audit join,
// so a zero wait would race the work's watch event and could resolve NoWindow before the window
// opens. Waiting to attach is the documented mechanism for a CommitRequest issued
// concurrently with its work (UC2).
//
// The wait is deliberately tight: it covers audit delivery (--audit-webhook-batch-max-wait=1s) and
// the join, within the 4s to 5s the configuration reference recommends for a loaded cluster, and
// stays well under --author-attribution-grace (10s here, config/deployment.yaml). A watch stream
// attributes its events in order, so a work event held behind another event that waits out the whole
// grace fails the spec with NoWindow instead of passing slowly. Do not widen it to make such a
// failure go away: that wait is the bug.
func applyCommitRequestWithGenerateName(namespace, prefix, gitTargetName, message string) string {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: CommitRequest
metadata:
  generateName: %s
  namespace: %s
spec:
  gitTargetRef:
    name: %s
  message: %q
  window:
    attachTimeout: "4s"
    maxDuration: "4s"
`, prefix, namespace, gitTargetName, message)
	out, err := kubectlRunWithStdin(namespace, manifest,
		"create", "-f", "-", "-o", "jsonpath={.metadata.name}")
	Expect(err).NotTo(HaveOccurred(),
		fmt.Sprintf("failed to create CommitRequest with generateName=%s", prefix))
	name := strings.TrimSpace(out)
	Expect(name).NotTo(BeEmpty(), "kubectl create must return the server-allocated name")
	Expect(name).To(HavePrefix(prefix), "the allocated name must start with the requested prefix")
	return name
}

// applyCommitRequest creates a CommitRequest object that targets the given
// GitTarget with an optional commit message.
func applyCommitRequest(namespace, name, gitTargetName, message string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: CommitRequest
metadata:
  name: %s
  namespace: %s
spec:
  gitTargetRef:
    name: %s
  message: %q
`, name, namespace, gitTargetName, message)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("failed to apply CommitRequest %s/%s", namespace, name))
}

// waitForCommitRequestClaimed waits until the request is claimed: Ready=Unknown, written once its own
// audit event named its author and before it is attached. A save made before its edit waits for this
// on a GitTarget whose windows close on the first silence (e2eCommitWindow): the request is
// registered only after its author is found, and its edit, attributed the same way, could otherwise
// reach the worker first and commit alone.
func waitForCommitRequestClaimed(namespace, name string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(commitRequestCondition(g, namespace, name, "Ready")).To(Equal("Unknown"))
	}, time.Minute, 250*time.Millisecond).Should(Succeed(), "CommitRequest %s/%s is claimed", namespace, name)
}

// commitRequestField reads a jsonpath field off a CommitRequest object.
func commitRequestField(g Gomega, namespace, name, jsonPath string) string {
	out, err := kubectlRunInNamespace(namespace, "get", "commitrequest", name,
		"-o", "jsonpath="+jsonPath)
	g.Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("failed to read %s of CommitRequest %s", jsonPath, name))
	return strings.TrimSpace(out)
}

// commitRequestCondition reads the status of one condition off a CommitRequest.
func commitRequestCondition(g Gomega, namespace, name, conditionType string) string {
	return commitRequestField(g, namespace, name,
		fmt.Sprintf(`{.status.conditions[?(@.type=="%s")].status}`, conditionType))
}

// commitRequestReasonCommitted is the one Ready reason that means a commit actually happened.
// It mirrors crReasonCommitted in internal/controller/commitrequest_finalize.go.
const commitRequestReasonCommitted = "Committed"

// commitRequestOutcome is the terminal shape of a CommitRequest: not just whether it finished,
// but WHICH ending it reached.
//
// Ready=True alone cannot answer that, and reading it as "it committed" is how this suite went
// blind. A benign rejection — no window collected in the grace, a foreign author's window, a
// change already present on the remote — is deliberately Ready=True with Pushed=False and an
// empty status.lastCommit, so that kstatus reads Current rather than Failed (see rejectCommitRequest).
// A spec asserting Ready=True therefore PASSES on a request that committed nothing, then fails
// seconds later on the empty sha with "<string>: not to be empty" and no reason attached.
type commitRequestOutcome struct {
	Ready   string
	Reason  string
	Message string
	Stalled string
	Pushed  string
	Commit  string
	Branch  string
}

// String renders the outcome as the diagnostic the bare-sha assertion never produced.
func (o commitRequestOutcome) String() string {
	return fmt.Sprintf(
		"CommitRequest status: Ready=%s (reason=%q) Stalled=%s Pushed=%s commit=%q branch=%q\n  message: %s",
		o.Ready, o.Reason, o.Stalled, o.Pushed, o.Commit, o.Branch, o.Message)
}

// isTerminal reports whether the controller has stopped working on this request: Ready=True
// (committed or benignly rejected) or Stalled=True (failed). It mirrors commitRequestIsTerminal
// in the controller, and it is what makes an early give-up safe.
func (o commitRequestOutcome) isTerminal() bool {
	return o.Ready == "True" || o.Stalled == "True"
}

// readCommitRequestOutcome reads the whole terminal picture in one API call, so every field in a
// failure report is from the same observation rather than five reads a poll apart.
func readCommitRequestOutcome(g Gomega, namespace, name string) commitRequestOutcome {
	const readyPath = `{.status.conditions[?(@.type=="Ready")]`
	return commitRequestOutcome{
		Ready:   commitRequestField(g, namespace, name, readyPath+`.status}`),
		Reason:  commitRequestField(g, namespace, name, readyPath+`.reason}`),
		Message: commitRequestField(g, namespace, name, readyPath+`.message}`),
		Stalled: commitRequestCondition(g, namespace, name, "Stalled"),
		Pushed:  commitRequestCondition(g, namespace, name, "Pushed"),
		Commit:  commitRequestField(g, namespace, name, "{.status.lastCommit.hash}"),
		Branch:  commitRequestField(g, namespace, name, "{.status.branch}"),
	}
}

// expectCommitRequestCommitted asserts the request reached the COMMITTED ending, and returns the
// commit it reported.
//
// It gives up early on any other terminal ending rather than polling to the timeout. A terminal
// outcome is final — the controller will not revisit it — so continuing to re-read it cannot
// change the result; it only delays the report and buries the reason. Failing at the moment the
// ending is known means the message names it: "NoWindow" instead of an empty string.
func expectCommitRequestCommitted(g Gomega, namespace, name, diagnostics string) string {
	outcome := readCommitRequestOutcome(g, namespace, name)
	if outcome.isTerminal() && outcome.Reason != commitRequestReasonCommitted {
		StopTrying(fmt.Sprintf(
			"the CommitRequest reached a terminal outcome that is not a commit, so waiting longer "+
				"cannot help.\n%s\n%s", outcome, diagnostics)).Now()
	}

	g.Expect(outcome.Ready).To(Equal("True"), "CommitRequest is not Ready yet\n%s\n%s", outcome, diagnostics)
	g.Expect(outcome.Reason).To(Equal(commitRequestReasonCommitted),
		"Ready=True must mean a commit, not a benign rejection\n%s\n%s", outcome, diagnostics)
	g.Expect(outcome.Pushed).To(Equal("True"),
		"a committed CommitRequest must report Pushed=True\n%s", outcome)
	g.Expect(outcome.Commit).NotTo(BeEmpty(), "a committed CommitRequest must report status.lastCommit\n%s", outcome)
	return outcome.Commit
}

// windowedDeploymentPipeline is the pipeline a CommitRequest suite saves through: a namespace and
// Gitea repo of its own, a GitProvider, a GitTarget with the given spec.commit.window (none at all for
// e2eSchemaDefaultWindow), and a WatchRule on Deployments.
type windowedDeploymentPipeline struct {
	ns          string
	repo        *RepoArtifacts
	gitProvider string
	gitTarget   string
	watchRule   string
	basePath    string
}

// setupWindowedDeploymentPipeline creates the pipeline, every name derived from name, and returns
// once its streams run: from then on a Deployment is a live, windowed event, and nothing is on main
// until a commit window is finalized.
func setupWindowedDeploymentPipeline(name, basePath, commitWindow string) windowedDeploymentPipeline {
	By("creating " + name + " test namespace and applying git secrets")
	p := windowedDeploymentPipeline{ns: testNamespaceFor(name), basePath: basePath}
	_, _ = kubectlRun("create", "namespace", p.ns)
	p.repo = SetupRepo(resolveE2EContext(), p.ns, fmt.Sprintf("e2e-%s-%d", name, GinkgoRandomSeed()))
	_, err := kubectlRunInNamespace(p.ns, "apply", "-f", p.repo.SecretsYAML)
	Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to namespace")
	applySOPSAgeKeyToNamespace(p.ns)

	seed := GinkgoRandomSeed()
	p.gitProvider = fmt.Sprintf("%s-gitprovider-%d", name, seed)
	p.gitTarget = fmt.Sprintf("%s-gittarget-%d", name, seed)
	p.watchRule = fmt.Sprintf("%s-watchrule-%d", name, seed)

	createReadyGitProvider(p.gitProvider, p.ns, p.repo.GitSecretHTTP, p.repo.RepoURLHTTP)

	By(fmt.Sprintf("creating GitTarget with spec.commit.window=%s", commitWindow))
	createValidatedGitTargetWithCommitWindow(p.gitTarget, p.ns, p.gitProvider, basePath, commitWindow)

	// Watch Deployments: a fresh namespace contains NO Deployments, so the initial reconcile
	// commits nothing and cannot establish main before the spec's own edit, which would hide the
	// pure "branch not even created until something is finalized" behaviour these suites test.
	applyDeploymentWatchRule(p.ns, p.watchRule, p.gitTarget)
	verifyResourceStatus("watchrule", p.watchRule, p.ns, "True", "Succeeded", "")

	// Gate on StreamsRunning=True before any spec creates a Deployment: under watch-first, "Ready" only
	// means the watch set is reconciled, not that each watch has opened and finished its
	// sendInitialEvents replay. A Deployment created before the (empty) initial replay completes
	// is folded into that committer-authored reconcile and committed immediately — establishing
	// main and breaking the "branch not even created until the window is finalized" assertion.
	// StreamsRunning=True is the documented barrier that the object is a genuine live, windowed event.
	waitForStreamsRunning(p.gitTarget, p.ns)
	return p
}
