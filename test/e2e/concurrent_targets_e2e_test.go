// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Concurrent Targets is G3 of docs/future/commit-window-use-cases.md: GitTargets on one GitBranch, in
// sibling folders, and a person working in each at the same time. A write of another GitTarget is no
// reason by itself to close a window: the folders share no file, so each author keeps a window open,
// and each save is one commit within its own folder.
//
// team-a and team-b are seeded in BeforeAll, so each spec runs on its own. team-c is left cold: its
// first commit adds its bootstrap files and .sops.yaml, and they must land in its own commit, never in
// the commit of a window open beside it.
//
// Not Serial: the spec owns its namespace and Gitea repository.
var _ = Describe("Concurrent Targets", Label("concurrent-authors", "commit-request", "audit-consumer"), Ordered,
	func() {
		const (
			basePath     = "e2e/concurrent-targets"
			commitWindow = "120s"
		)
		var (
			ns, gitProvider string
			repo            *RepoArtifacts
			teams           = []string{"a", "b", "c"}
			targets         = map[string]string{}
			watchRules      = map[string]string{}
		)
		folder := func(team string) string { return path.Join(basePath, "team-"+team) }
		pipeline := func(team string) windowedDeploymentPipeline {
			return windowedDeploymentPipeline{ns: ns, repo: repo, gitProvider: gitProvider,
				gitTarget: targets[team], watchRule: watchRules[team], basePath: basePath}
		}
		file := func(team, name string) string {
			return path.Join(folder(team), ns, "apps/deployments", name+".yaml")
		}

		BeforeAll(func() {
			By("creating the namespace, its repository, and three GitTargets on one branch")
			ns = testNamespaceFor("concurrent-targets")
			_, _ = kubectlRun("create", "namespace", ns)
			repo = SetupRepo(resolveE2EContext(), ns, fmt.Sprintf("e2e-concurrent-targets-%d", GinkgoRandomSeed()))
			_, err := kubectlRunInNamespace(ns, "apply", "-f", repo.SecretsYAML)
			Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to namespace")
			applySOPSAgeKeyToNamespace(ns)

			seed := GinkgoRandomSeed()
			gitProvider = fmt.Sprintf("concurrent-targets-gitprovider-%d", seed)
			createReadyGitProvider(gitProvider, ns, repo.GitSecretHTTP, repo.RepoURLHTTP)
			for _, team := range teams {
				targets[team] = fmt.Sprintf("team-%s-gittarget-%d", team, seed)
				watchRules[team] = fmt.Sprintf("team-%s-watchrule-%d", team, seed)
				createValidatedGitTargetWithCommitWindow(targets[team], ns, gitProvider, folder(team), commitWindow)
				applyTeamWatchRule(ns, watchRules[team], targets[team], team)
				verifyResourceStatus("watchrule", watchRules[team], ns, "True", "Succeeded", "")
			}
			for _, team := range teams {
				waitForStreamsRunning(targets[team], ns)
			}

			By("seeding team-a and team-b, so their bootstrap files are committed; team-c stays cold")
			for _, team := range []string{"a", "b"} {
				save := "save-seed-" + team
				author{user: "seeder"}.kubectl(ns,
					commitRequestManifest(ns, save, targets[team], "chore: seed team-"+team, "8s")+"---\n"+
						teamDeploymentManifest(ns, fmt.Sprintf("seed-%s-%d", team, seed), team),
					"create", "-f", "-")
				awaitSave(pipeline(team), save)
			}
		})

		AfterAll(func() {
			for _, team := range teams {
				cleanupWatchRule(watchRules[team], ns)
				cleanupGitTarget(targets[team], ns)
			}
			cleanupNamespacedResource(ns, "gitprovider", gitProvider)
			cleanupNamespace(ns)
		})

		It("gives a person in each GitTarget of one branch a window of their own, and a commit each", func() {
			seed := GinkgoRandomSeed()
			alice := author{user: "alice", message: "feat: add the storefront"}
			bob := author{user: "bob", message: "feat: add the order queue"}
			aliceAPI, aliceWeb := fmt.Sprintf("storefront-api-%d", seed), fmt.Sprintf("storefront-web-%d", seed)
			bobQueue, bobCron := fmt.Sprintf("order-queue-%d", seed), fmt.Sprintf("order-cleanup-%d", seed)
			base := pulledHead(repo.CheckoutDir)

			By("alice works in team-a and bob in team-b, interleaved")
			alice.createIn(ns, aliceAPI, "a")
			bob.createIn(ns, bobQueue, "b")
			alice.createIn(ns, aliceWeb, "a")
			bob.createIn(ns, bobCron, "b")

			By("the branch worker holds a window per GitTarget, and commits nothing")
			expectOpenWindows(ns, 2)
			Consistently(func(g Gomega) {
				pullLatestRepoState(g, repo.CheckoutDir)
				g.Expect(headOf(g, repo.CheckoutDir)).To(Equal(base),
					"a window closed before its author saved\n%s", recentCommitDiagnostics(repo.CheckoutDir, basePath))
			}, 10*time.Second, 2*time.Second).Should(Succeed())

			By("alice saves in team-a, then bob in team-b")
			alice.save(ns, "save-storefront", targets["a"])
			bob.save(ns, "save-order-queue", targets["b"])
			aliceSHA := awaitSave(pipeline("a"), "save-storefront")
			bobSHA := awaitSave(pipeline("b"), "save-order-queue")

			By("each save is one commit, within its own GitTarget's folder")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(repo.CheckoutDir, basePath)
				g.Expect(commitsSince(g, repo.CheckoutDir, base)).To(ConsistOf(aliceSHA, bobSHA),
					"exactly the two saves were committed\n%s", diagnostics)
				alice.expectCommit(g, repo.CheckoutDir, aliceSHA, file("a", aliceAPI), file("a", aliceWeb))
				bob.expectCommit(g, repo.CheckoutDir, bobSHA, file("b", bobQueue), file("b", bobCron))
				for _, sha := range []string{aliceSHA, bobSHA} {
					expectEveryRecordStrong(g, repo.CheckoutDir, sha)
				}
			}, time.Minute, 2*time.Second).Should(Succeed())
			expectNotClosedEarly(ns, "save-storefront", "save-order-queue")
		})

		// team-c is cold and encrypts its Secrets. Carol's first window there changes nothing (she
		// creates a Secret and deletes it again), so it commits nothing and leaves no bootstrap file
		// staged. Her next window is team-c's first commit: its bootstrap files, its .sops.yaml and her
		// encrypted Secret, all in team-c. Alice's window in team-a stays open throughout, and her
		// commit holds her file and nothing of team-c's.
		It("keeps a cold, encrypted GitTarget's first commit in its own folder, beside another's window", func() {
			seed := GinkgoRandomSeed()
			alice := author{user: "alice", message: "feat: add the catalog"}
			carol := author{user: "carol", message: "feat: add the payment credentials"}
			aliceCatalog := fmt.Sprintf("catalog-%d", seed)
			draft, creds := fmt.Sprintf("draft-%d", seed), fmt.Sprintf("payment-creds-%d", seed)
			secretFile := func(name string) string {
				return path.Join(folder("c"), ns, "secrets", name+".sops.yaml")
			}
			base := pulledHead(repo.CheckoutDir)

			By("alice opens a window in team-a")
			alice.createIn(ns, aliceCatalog, "a")
			expectOpenWindows(ns, 1)

			By("carol's first window in cold team-c changes nothing, and saving it commits nothing")
			carol.kubectl(ns, teamSecretManifest(ns, draft, "c", "draft"), "create", "-f", "-")
			expectOpenWindows(ns, 2)
			carol.kubectl(ns, "", "delete", "secret", draft)
			carol.save(ns, "save-draft", targets["c"])
			Eventually(func(g Gomega) {
				outcome := readCommitRequestOutcome(g, ns, "save-draft")
				g.Expect(outcome.isTerminal()).To(BeTrue(), "%s", outcome)
				g.Expect(outcome.Reason).To(Equal("AlreadyPresent"), "%s", outcome)
			}, 2*time.Minute, 2*time.Second).Should(Succeed())
			Expect(pulledHead(repo.CheckoutDir)).To(Equal(base), "nothing was committed")

			By("carol's second window is team-c's first commit, while alice's window stays open")
			carol.kubectl(ns, teamSecretManifest(ns, creds, "c", "s3cr3t-value"), "create", "-f", "-")
			expectOpenWindows(ns, 2)
			carol.save(ns, "save-creds", targets["c"])
			carolSHA := awaitSave(pipeline("c"), "save-creds")
			expectOpenWindows(ns, 1)

			By("alice saves")
			alice.save(ns, "save-catalog", targets["a"])
			aliceSHA := awaitSave(pipeline("a"), "save-catalog")

			By("team-c's bootstrap files, .sops.yaml and encrypted Secret are in carol's commit alone")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(repo.CheckoutDir, basePath)
				g.Expect(commitsOldestFirst(g, repo.CheckoutDir, base)).To(Equal([]string{carolSHA, aliceSHA}),
					"carol's commit, then alice's\n%s", diagnostics)
				carolFiles := changedFiles(g, repo.CheckoutDir, carolSHA)
				g.Expect(carolFiles).To(ContainElements(
					path.Join(folder("c"), ".sops.yaml"),
					path.Join(folder("c"), ".gittargetignore"),
					secretFile(creds)), "team-c's first commit\n%s", diagnostics)
				g.Expect(carolFiles).To(HaveEach(HavePrefix(folder("c")+"/")), "and nothing outside team-c")
				g.Expect(carolFiles).NotTo(ContainElement(secretFile(draft)), "the draft left no trace")
				secret := fileAt(g, repo.CheckoutDir, carolSHA, secretFile(creds))
				g.Expect(secret).To(ContainSubstring("ENC[AES256_GCM"), "the Secret is encrypted")
				g.Expect(secret).NotTo(ContainSubstring("s3cr3t-value"))
				alice.expectCommit(g, repo.CheckoutDir, aliceSHA, file("a", aliceCatalog))
			}, time.Minute, 2*time.Second).Should(Succeed())
			expectNotClosedEarly(ns, "save-creds", "save-catalog")
		})
	})

// Concurrent Targets: a folder that reads outside its spec.path. A GitTarget whose folder reads files
// outside its spec.path (here a shared ConfigMap, through its kustomization) depends on the files of
// other folders: its footprint is unknown everywhere, whatever else makes it unknown, so a write there
// closes every other window on the branch first. The reading target also declares
// placement.useKustomize and starts without its bootstrap files, the two causes that used to be
// decided before the read outside and scoped its footprint to its own folder.
//
// The ordering this protects is pinned on the write path by
// TestWindowTargets_AnOverlayEditLandsAfterTheBaseEditItReads; this spec proves the serialization end
// to end: the other target's window closes first (UnprovenFootprint), its commit lands first, and the
// reading folder renders the write.
//
// Two namespaces, one GitBranch shared from the first namespace.
var _ = Describe("Concurrent Targets: a folder that reads outside spec.path", Label("concurrent-authors",
	"commit-request", "audit-consumer"), Ordered, func() {
	const (
		root         = "e2e/concurrent-reads-outside"
		commitWindow = "120s"
	)
	var (
		appsNs, readerNs string
		repo             *RepoArtifacts
		seed             = GinkgoRandomSeed()
		provider         = fmt.Sprintf("reads-outside-gitprovider-%d", seed)
		branch           = fmt.Sprintf("reads-outside-main-%d", seed)
		appsTarget       = fmt.Sprintf("apps-gittarget-%d", seed)
		readerTarget     = fmt.Sprintf("reader-gittarget-%d", seed)
		appsRule         = fmt.Sprintf("apps-watchrule-%d", seed)
		readerRule       = fmt.Sprintf("reader-watchrule-%d", seed)
	)
	appsPath, readerPath := path.Join(root, "apps"), path.Join(root, "reader")

	BeforeAll(func() {
		appsNs, readerNs = testNamespaceFor("reads-outside-apps"), testNamespaceFor("reads-outside-reader")
		for _, ns := range []string{appsNs, readerNs} {
			_, _ = kubectlRun("create", "namespace", ns)
			applySOPSAgeKeyToNamespace(ns)
		}
		repo = SetupRepo(resolveE2EContext(), appsNs, fmt.Sprintf("e2e-reads-outside-%d", seed))
		_, err := kubectlRunInNamespace(appsNs, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to namespace")
		configureRepoOriginWithCredentials(repo, appsNs)

		By("seeding a shared ConfigMap, and a folder whose kustomization reads it, without bootstrap files")
		pushFileFromOutside(repo, path.Join(root, "shared", "settings.yaml"),
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: shared-settings\ndata:\n  region: eu\n",
			"e2e: the shared settings")
		pushFileFromOutside(repo, path.Join(readerPath, "kustomization.yaml"),
			"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- ../shared/settings.yaml\n",
			"e2e: a folder that reads the shared settings")

		By("creating one GitBranch shared with the reader's namespace, and a GitTarget in each")
		createReadyGitProvider(provider, appsNs, repo.GitSecretHTTP, repo.RepoURLHTTP)
		applySharedGitBranch(branch, appsNs, provider, "main", readerNs)
		applyWindowedGitTarget(appsTarget, appsNs, branch, appsNs, appsPath, commitWindow, "")
		applyWindowedGitTarget(readerTarget, readerNs, branch, appsNs, readerPath, commitWindow,
			"  placement:\n    useKustomize: true\n")
		applyDeploymentWatchRule(appsNs, appsRule, appsTarget)
		applyDeploymentWatchRule(readerNs, readerRule, readerTarget)
		waitForStreamsRunning(appsTarget, appsNs)
		waitForStreamsRunning(readerTarget, readerNs)
	})

	AfterAll(func() {
		cleanupWatchRule(readerRule, readerNs)
		cleanupWatchRule(appsRule, appsNs)
		cleanupGitTarget(readerTarget, readerNs)
		cleanupGitTarget(appsTarget, appsNs)
		cleanupNamespacedResource(appsNs, "gitbranch", branch)
		cleanupNamespacedResource(appsNs, "gitprovider", provider)
		cleanupNamespace(readerNs)
		cleanupNamespace(appsNs)
	})

	It("closes the other GitTarget's window first, and commits in that order", func() {
		alice := author{user: "alice"}
		bob := author{user: "bob", message: "feat: add the reporting job"}
		web, reports := fmt.Sprintf("web-%d", seed), fmt.Sprintf("reports-%d", seed)
		base := settledHead(repo.CheckoutDir)

		By("alice opens a window in the apps folder")
		alice.create(appsNs, web)
		expectOpenWindows(appsNs, 1)

		By("bob writes in the folder that reads outside, which closes alice's window first, and saves")
		bob.create(readerNs, reports)
		bob.save(readerNs, "save-reports", readerTarget)
		bobSHA := awaitSave(windowedDeploymentPipeline{ns: readerNs, repo: repo, basePath: root}, "save-reports")

		By("alice's commit landed first; bob's holds his files, inside his folder, and renders")
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)
			diagnostics := recentCommitDiagnostics(repo.CheckoutDir, root)
			commits := commitsOldestFirst(g, repo.CheckoutDir, base)
			g.Expect(commits).To(HaveLen(2), "alice's commit, then bob's\n%s", diagnostics)
			g.Expect(commits[1]).To(Equal(bobSHA), "bob's commit is the last\n%s", diagnostics)
			g.Expect(changedFiles(g, repo.CheckoutDir, commits[0])).
				To(HaveEach(HavePrefix(appsPath+"/")), "the first commit is alice's, in her folder")
			g.Expect(changedFiles(g, repo.CheckoutDir, bobSHA)).To(HaveEach(HavePrefix(readerPath+"/")),
				"bob's commit stays in his folder\n%s", diagnostics)
			g.Expect(renderFolder(g, repo.CheckoutDir, readerPath)).To(And(
				ContainSubstring("name: "+reports), ContainSubstring("name: shared-settings")),
				"the folder renders bob's Deployment beside what it reads")
		}, time.Minute, 2*time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			reasons, err := kubectlRunInNamespace(appsNs, "get", "commitwindows",
				"-o", "jsonpath={range .items[*]}{.status.closeReason}{\"\\n\"}{end}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(nonEmptyTrimmedLines(reasons)).To(ContainElement("UnprovenFootprint"),
				"bob's write, whose folder reads outside, closed alice's window")
		}, time.Minute, 2*time.Second).Should(Succeed())
	})
})

// applyTeamWatchRule routes the namespace's Deployments and Secrets labeled team=<team> to targetName.
func applyTeamWatchRule(namespace, name, targetName, team string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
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
    objectSelector:
      matchLabels:
        team: %s
  - apiGroups: [""]
    apiVersions: ["v1"]
    resources: ["secrets"]
    objectSelector:
      matchLabels:
        team: %s
`, name, namespace, targetName, team, team)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to apply the team-%s WatchRule", team)
}

// teamDeploymentManifest is deploymentManifest labeled team=<team>, so one WatchRule routes it.
func teamDeploymentManifest(namespace, name, team string) string {
	return strings.Replace(deploymentManifest(namespace, name),
		"  namespace: "+namespace+"\n", "  namespace: "+namespace+"\n  labels:\n    team: "+team+"\n", 1)
}

// teamSecretManifest is an Opaque Secret labeled team=<team> holding value.
func teamSecretManifest(namespace, name, team, value string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %s
  namespace: %s
  labels:
    team: %s
type: Opaque
stringData:
  password: %s
`, name, namespace, team, value)
}

// createIn creates a Deployment labeled for team, as the person.
func (a author) createIn(namespace, name, team string) {
	GinkgoHelper()
	a.kubectl(namespace, teamDeploymentManifest(namespace, name, team), "create", "-f", "-")
}

// expectNotClosedEarly asserts no save's Ready message says its window closed early.
func expectNotClosedEarly(namespace string, saves ...string) {
	GinkgoHelper()
	for _, save := range saves {
		message, err := kubectlRunInNamespace(namespace, "get", "commitrequest", save,
			"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].message}`)
		Expect(err).NotTo(HaveOccurred())
		Expect(message).NotTo(ContainSubstring("closed early"), "%s: %s", save, message)
	}
}

// renderFolder is kustomize's render of the folder at the checkout's HEAD.
func renderFolder(g Gomega, checkoutDir, folder string) string {
	out, err := exec.Command("kubectl", "kustomize", filepath.Join(checkoutDir, folder)).CombinedOutput()
	g.Expect(err).NotTo(HaveOccurred(), "kubectl kustomize %s: %s", folder, out)
	return string(out)
}

// applyWindowedGitTarget applies a GitTarget on the GitBranch branchNS/branchName, with an idle timeout
// of window, encryption as every e2e GitTarget has it, and extra appended to its spec.
func applyWindowedGitTarget(name, namespace, branchName, branchNS, targetPath, window, extra string) {
	GinkgoHelper()
	_, err := kubectlRunWithStdin("", fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: %s
  namespace: %s
spec:
  gitBranchRef:
    name: %s
    namespace: %s
%s
  path: %s
  commit:
    window:
      idleTimeout: "%s"
      maxDuration: "%s"
  encryption:
    provider: sops
    age:
      enabled: true
      recipients:
        extractFromSecret: true
    secretRef:
      name: %s
%s`, name, namespace, branchName, branchNS, localKubeProviderRef(), targetPath, window, e2eCommitMaxDuration,
		e2eEncryptionRefName, extra), "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to apply GitTarget %s/%s", namespace, name)
	verifyResourceCondition("gittarget", name, namespace, "Validated", "True", "Succeeded", "")
}

// settledHead is the checkout's HEAD once it has stopped moving for a few seconds: a new GitTarget's
// first reconcile may still be committing when its streams run.
func settledHead(checkoutDir string) string {
	GinkgoHelper()
	var head string
	Eventually(func(g Gomega) {
		pullLatestRepoState(g, checkoutDir)
		head = headOf(g, checkoutDir)
		g.Consistently(func(g Gomega) {
			pullLatestRepoState(g, checkoutDir)
			g.Expect(headOf(g, checkoutDir)).To(Equal(head))
		}, 8*time.Second, 2*time.Second).Should(Succeed())
	}, 2*time.Minute, time.Second).Should(Succeed())
	return head
}
