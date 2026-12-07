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
		// staged: alice's save right after it holds her file alone, which a bootstrap file left staged
		// would ride. Carol's next window is team-c's first commit, its bootstrap files, its .sops.yaml
		// and her encrypted Secret, all in team-c, while alice's next window stays open beside it.
		It("keeps a cold, encrypted GitTarget's first commit in its own folder, beside another's window", func() {
			seed := GinkgoRandomSeed()
			alice := author{user: "alice", message: "feat: add the catalog"}
			aliceAgain := author{user: "alice", message: "feat: add the catalog search"}
			carol := author{user: "carol", message: "feat: add the payment credentials"}
			catalog, catalogSearch := fmt.Sprintf("catalog-%d", seed), fmt.Sprintf("catalog-search-%d", seed)
			draft, creds := fmt.Sprintf("draft-%d", seed), fmt.Sprintf("payment-creds-%d", seed)
			secretFile := func(name string) string {
				return path.Join(folder("c"), ns, "secrets", name+".sops.yaml")
			}
			base := pulledHead(repo.CheckoutDir)

			By("alice opens a window in team-a, and carol a window in cold team-c that changes nothing")
			alice.createIn(ns, catalog, "a")
			carol.kubectl(ns, teamSecretManifest(ns, draft, "c", "draft"), "create", "-f", "-")
			expectOpenWindows(ns, 2)
			carol.kubectl(ns, "", "delete", "secret", draft)

			By("carol saves the no-op: nothing is committed")
			carol.save(ns, "save-draft", targets["c"])
			Eventually(func(g Gomega) {
				outcome := readCommitRequestOutcome(g, ns, "save-draft")
				g.Expect(outcome.isTerminal()).To(BeTrue(), "%s", outcome)
				g.Expect(outcome.Reason).To(Equal("AlreadyPresent"), "%s", outcome)
			}, 2*time.Minute, 2*time.Second).Should(Succeed())
			Expect(pulledHead(repo.CheckoutDir)).To(Equal(base), "nothing was committed")

			By("alice saves at once: her commit holds her file, and nothing carol's no-op staged")
			alice.save(ns, "save-catalog", targets["a"])
			aliceSHA := awaitSave(pipeline("a"), "save-catalog")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, repo.CheckoutDir)
				alice.expectCommit(g, repo.CheckoutDir, aliceSHA, file("a", catalog))
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("alice opens another window; carol's next window is team-c's first commit, beside it")
			aliceAgain.createIn(ns, catalogSearch, "a")
			carol.kubectl(ns, teamSecretManifest(ns, creds, "c", "s3cr3t-value"), "create", "-f", "-")
			expectOpenWindows(ns, 2)
			carol.save(ns, "save-creds", targets["c"])
			carolSHA := awaitSave(pipeline("c"), "save-creds")
			expectOpenWindows(ns, 1)
			aliceAgain.save(ns, "save-catalog-search", targets["a"])
			aliceAgainSHA := awaitSave(pipeline("a"), "save-catalog-search")

			By("team-c's bootstrap files, .sops.yaml and encrypted Secret are in carol's commit alone")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(repo.CheckoutDir, basePath)
				g.Expect(commitsOldestFirst(g, repo.CheckoutDir, base)).
					To(Equal([]string{aliceSHA, carolSHA, aliceAgainSHA}), "close order\n%s", diagnostics)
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
				aliceAgain.expectCommit(g, repo.CheckoutDir, aliceAgainSHA, file("a", catalogSearch))
			}, time.Minute, 2*time.Second).Should(Succeed())
			expectNotClosedEarly(ns, "save-catalog", "save-creds", "save-catalog-search")
		})

		// A GitTarget spec change ends the collection of that target's windows even when the GitTarget
		// reconcile refuses the change at a gate: here team-b's encryption names a Secret that does not
		// exist, so EncryptionConfigured is False. Bob's window, alone in team-b, closes with
		// TargetChanged; alice's window in team-a stays open, and her save commits once the change is
		// put back. How bob's closed window is committed is the finalization's business, under the
		// configuration it then finds; this spec asks only where the collection ended.
		It("closes a GitTarget's window on a refused spec change, and keeps another target's open", func() {
			seed := GinkgoRandomSeed()
			alice := author{user: "alice", message: "feat: add the payments api"}
			bob := author{user: "bob"}
			payments, ledger := fmt.Sprintf("payments-%d", seed), fmt.Sprintf("ledger-%d", seed)
			patchSecretRef := func(name string) {
				GinkgoHelper()
				_, err := kubectlRunInNamespace(ns, "patch", "gittarget", targets["b"], "--type=merge",
					"-p", fmt.Sprintf(`{"spec":{"encryption":{"secretRef":{"name":%q}}}}`, name))
				Expect(err).NotTo(HaveOccurred())
			}
			secretRef, err := kubectlRunInNamespace(ns, "get", "gittarget", targets["b"],
				"-o", "jsonpath={.spec.encryption.secretRef.name}")
			Expect(err).NotTo(HaveOccurred())
			restored := false
			DeferCleanup(func() {
				if !restored {
					// Best effort: when the spec fails, AfterAll may have deleted the GitTarget already.
					_, _ = kubectlRunInNamespace(ns, "patch", "gittarget", targets["b"], "--type=merge", "-p",
						fmt.Sprintf(`{"spec":{"encryption":{"secretRef":{"name":%q}}}}`, strings.TrimSpace(secretRef)))
				}
			})

			By("alice opens a window in team-a and bob one in team-b")
			alice.createIn(ns, payments, "a")
			bob.createIn(ns, ledger, "b")
			aliceWindow, bobWindow := openWindowRecordFor(ns, payments), openWindowRecordFor(ns, ledger)

			By("team-b's encryption is pointed at a Secret that does not exist, and the change is refused")
			patchSecretRef(fmt.Sprintf("missing-%d", seed))
			verifyResourceCondition("gittarget", targets["b"], ns, "EncryptionConfigured", "False", "MissingSecret", "")

			By("bob's window closes with TargetChanged, and alice's stays open")
			expectWindowClosedWith(ns, bobWindow, "TargetChanged")
			Expect(openWindowRecordFor(ns, payments)).To(Equal(aliceWindow), "alice's window is still open")

			By("the change is put back, and alice's save commits her file alone")
			patchSecretRef(strings.TrimSpace(secretRef))
			restored = true
			verifyResourceCondition("gittarget", targets["b"], ns, "EncryptionConfigured", "True", "", "")
			Expect(openWindowRecordFor(ns, payments)).To(Equal(aliceWindow), "alice's window is still open")
			alice.save(ns, "save-payments", targets["a"])
			aliceSHA := awaitSave(pipeline("a"), "save-payments")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, repo.CheckoutDir)
				alice.expectCommit(g, repo.CheckoutDir, aliceSHA, file("a", payments))
			}, time.Minute, 2*time.Second).Should(Succeed())
			expectNotClosedEarly(ns, "save-payments")
		})
	})

// Concurrent Targets: an overlay and its base. A GitTarget whose folder reads files outside its
// spec.path (an overlay over ../base) depends on the windows that change those files: in the
// dependency graph, the base's edit reaches the object the overlay renders and its write names, so
// that write closes the base's window first, with close reason Reaches. The overlay target also
// declares placement.useKustomize and starts without its bootstrap files, which its plan holds.
//
// Alice edits the base's image, then bob edits the overlay's image twice, ending at the image Git's
// base held before alice. Were the two windows side by side, bob's last edit would be a no-op against
// that base and dropped, and alice's commit, landing after, would show through the overlay. Serial,
// alice's commit lands first and the overlay records bob's image.
//
// The base is namespace-free (spec.serializeNamespace: false), as an overlay's base is: the overlay
// sets the namespace. Two namespaces, one GitBranch shared from the base's namespace.
var _ = Describe("Concurrent Targets: an overlay and its base", Label("concurrent-authors", "commit-request",
	"audit-consumer"), Ordered, func() {
	const (
		root         = "e2e/concurrent-overlay"
		image        = "ghcr.io/example/podinfo"
		commitWindow = "120s"
	)
	var (
		baseNs, overlayNs string
		repo              *RepoArtifacts
		seed              = GinkgoRandomSeed()
		provider          = fmt.Sprintf("overlay-gitprovider-%d", seed)
		branch            = fmt.Sprintf("overlay-main-%d", seed)
		baseTarget        = fmt.Sprintf("base-gittarget-%d", seed)
		overlayTarget     = fmt.Sprintf("overlay-gittarget-%d", seed)
		baseRule          = fmt.Sprintf("base-watchrule-%d", seed)
		overlayRule       = fmt.Sprintf("overlay-watchrule-%d", seed)
	)
	basePath, overlayPath := path.Join(root, "base"), path.Join(root, "overlay")

	BeforeAll(func() {
		baseNs, overlayNs = testNamespaceFor("concurrent-base"), testNamespaceFor("concurrent-overlay")
		for _, ns := range []string{baseNs, overlayNs} {
			_, _ = kubectlRun("create", "namespace", ns)
			applySOPSAgeKeyToNamespace(ns)
		}
		repo = SetupRepo(resolveE2EContext(), baseNs, fmt.Sprintf("e2e-concurrent-overlay-%d", seed))
		_, err := kubectlRunInNamespace(baseNs, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to namespace")
		configureRepoOriginWithCredentials(repo, baseNs)

		By("seeding a namespace-free base and an overlay that reads it, without their bootstrap files")
		pushFileFromOutside(repo, path.Join(basePath, "kustomization.yaml"),
			"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- web.yaml\n",
			"e2e: the base")
		pushFileFromOutside(repo, path.Join(basePath, "web.yaml"), webDeploymentManifest(image+":1.0.0"),
			"e2e: the base's Deployment")
		pushFileFromOutside(repo, path.Join(overlayPath, "kustomization.yaml"), fmt.Sprintf(
			"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: %s\n"+
				"resources:\n- ../base\nimages:\n- name: %s\n  newName: %s\n", overlayNs, image, image),
			"e2e: the overlay")

		By("applying both to the cluster as Git renders them")
		_, err = kubectlRunWithStdin(baseNs, webDeploymentManifest(image+":1.0.0"), "apply", "-n", baseNs, "-f", "-")
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectlRunWithStdin(
			overlayNs,
			renderFolder(Default, repo.CheckoutDir, overlayPath),
			"apply",
			"-f",
			"-",
		)
		Expect(err).NotTo(HaveOccurred())

		By("creating one GitBranch shared with the overlay's namespace, and the base's GitTarget")
		createReadyGitProvider(provider, baseNs, repo.GitSecretHTTP, repo.RepoURLHTTP)
		applySharedGitBranch(branch, baseNs, provider, "main", overlayNs)
		applyWindowedGitTarget(baseTarget, baseNs, branch, baseNs, basePath, commitWindow,
			"  serializeNamespace: false\n")
		applyDeploymentWatchRule(baseNs, baseRule, baseTarget)
		waitForStreamsRunning(baseTarget, baseNs)

		// The base's first resync writes the live Deployment, server defaults included, over the seeded
		// one, and its bootstrap files with it. Until it has, the overlay renders a Deployment that differs
		// from its live one in the base's file, and the overlay's first resync is refused (a write there
		// leaves its spec.path) and retried on a backoff, which can land in the middle of the spec and
		// close alice's window (resync_before_apply). So the overlay starts only after the base's resync.
		By("waiting for the base's first resync to reach Git")
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)
			fileAt(g, repo.CheckoutDir, "HEAD", path.Join(basePath, ".gittargetignore"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("creating the overlay's GitTarget")
		applyWindowedGitTarget(overlayTarget, overlayNs, branch, baseNs, overlayPath, commitWindow,
			"  placement:\n    useKustomize: true\n")
		applyDeploymentWatchRule(overlayNs, overlayRule, overlayTarget)
		waitForStreamsRunning(overlayTarget, overlayNs)
	})

	AfterAll(func() {
		cleanupWatchRule(overlayRule, overlayNs)
		cleanupWatchRule(baseRule, baseNs)
		cleanupGitTarget(overlayTarget, overlayNs)
		cleanupGitTarget(baseTarget, baseNs)
		cleanupNamespacedResource(baseNs, "gitbranch", branch)
		cleanupNamespacedResource(baseNs, "gitprovider", provider)
		cleanupNamespace(overlayNs)
		cleanupNamespace(baseNs)
	})

	It("lands the base's edit before the overlay's that reads it, and renders the overlay's last edit", func() {
		bob := author{user: "bob", message: "fix: pin the production image"}
		base := settledHead(repo.CheckoutDir)

		By("alice edits the base's image")
		author{user: "alice"}.kubectl(baseNs, "", "set", "image", "deployment/web", "web="+image+":2.0.0")
		expectOpenWindows(baseNs, 1)

		By("bob edits the overlay's image twice, ending at the image Git's base held, and saves")
		bob.kubectl(overlayNs, "", "set", "image", "deployment/web", "web="+image+":3.0.0")
		bob.kubectl(overlayNs, "", "set", "image", "deployment/web", "web="+image+":1.0.0")
		bob.save(overlayNs, "save-pin", overlayTarget)
		bobSHA := awaitSave(windowedDeploymentPipeline{ns: overlayNs, repo: repo, basePath: root}, "save-pin")

		By("alice's window closed before bob's write, her commit landed first, and the overlay renders bob's image")
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)
			diagnostics := recentCommitDiagnostics(repo.CheckoutDir, root)
			commits := commitsOldestFirst(g, repo.CheckoutDir, base)
			g.Expect(commits).To(HaveLen(2), "alice's commit, then bob's\n%s", diagnostics)
			g.Expect(commits[1]).To(Equal(bobSHA), "bob's commit is the last\n%s", diagnostics)
			g.Expect(changedFiles(g, repo.CheckoutDir, commits[0])).
				To(ContainElement(path.Join(basePath, "web.yaml")), "the first commit is alice's base edit")
			g.Expect(changedFiles(g, repo.CheckoutDir, bobSHA)).To(HaveEach(HavePrefix(overlayPath+"/")),
				"bob's commit stays in the overlay\n%s", diagnostics)
			g.Expect(fileAt(g, repo.CheckoutDir, "HEAD", path.Join(basePath, "web.yaml"))).
				To(ContainSubstring(image + ":2.0.0"))
			g.Expect(renderFolder(g, repo.CheckoutDir, overlayPath)).To(ContainSubstring("image: "+image+":1.0.0"),
				"the overlay renders bob's last edit, not alice's base\n%s", diagnostics)
		}, time.Minute, 2*time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			reasons, err := kubectlRunInNamespace(baseNs, "get", "commitwindows",
				"-o", "jsonpath={range .items[*]}{.status.closeReason}{\"\\n\"}{end}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(nonEmptyTrimmedLines(reasons)).To(ContainElement("Reaches"),
				"alice's base edit reaches what bob's overlay write names, so bob's write closed her window")
		}, time.Minute, 2*time.Second).Should(Succeed())
	})
})

// webDeploymentManifest is the namespace-free Deployment web, running image.
func webDeploymentManifest(image string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 0
  selector:
    matchLabels:
      app.kubernetes.io/name: web
  template:
    metadata:
      labels:
        app.kubernetes.io/name: web
    spec:
      containers:
      - name: web
        image: %s
`, image)
}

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
	// As Flux builds: a folder may read files outside itself.
	out, err := exec.Command("kubectl", "kustomize", "--load-restrictor", "LoadRestrictionsNone",
		filepath.Join(checkoutDir, folder)).CombinedOutput()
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
