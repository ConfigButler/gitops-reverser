// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The first push after GitOps Reverser restarts, applied by folder-apply. Each request to folder-apply says what a push
// changed: the files as they were at the commit that was applied last. A new process does not know that commit until
// it sees that the applier already applied the tip (noteConverged in internal/git/applier_push.go). A request that
// knows no commit says every file is new, and a push merged that way can only add fields: a field it takes out would
// stay in the cluster while Git no longer has it. Here a push takes a field out right after the restart, as soon as
// the restarted process mirrors an edit, and the field leaves the cluster while the edit stays.
//
// A push made while GitOps Reverser is down is another case: its initial snapshot decides it, and the cluster wins
// (bi_directional_restart_e2e_test.go).
//
// Serial: scales the controller deployment, a singleton every concurrent spec depends on, and runs folder-apply under
// the one name --folder-apply-url names. No "manager" label, so it runs on the full-core leg beside the other restart
// specs. See docs/spec/e2e-serial-registry.md.
var _ = Describe("folder-apply across a restart of GitOps Reverser", Label("folder-apply", "folder-apply-restart"),
	Serial, Ordered, func() {
		const (
			providerName = "folder-apply-restart-git"
			destName     = "folder-apply-restart-dest"
			ruleName     = "folder-apply-restart-rule"
			claimName    = "folder-apply-restart-claim"
			applierName  = "web"
			gitPath      = "apps/folder-apply-restart"
			pushedName   = "folder-apply-restart-pushed"
			pushedFile   = gitPath + "/pushed.yaml"
			receiverName = "folder-apply-restart-receiver"
		)
		var (
			testNs, deployment string
			repo               *RepoArtifacts
		)
		alice := author{user: "alice"}

		manifest := func(data string) string {
			return fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\ndata:\n%s",
				pushedName, testNs, data)
		}
		liveData := func(g Gomega) map[string]string {
			out, err := kubectlRunInNamespace(testNs, "get", "configmap", pushedName,
				"-o", `go-template={{range $k, $v := .data}}{{$k}}={{$v}}{{"\n"}}{{end}}`)
			g.Expect(err).NotTo(HaveOccurred(), out)
			data := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				if k, v, found := strings.Cut(line, "="); found {
					data[k] = v
				}
			}
			return data
		}
		inGit := func(g Gomega) string {
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			out, err := gitRun(repo.CheckoutDir, "show", "origin/main:"+pushedFile)
			g.Expect(err).NotTo(HaveOccurred(), out)
			return out
		}
		// applied waits until a commit that holds pushed is applied.
		applied := func(pushed string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
				g.Expect(op.Phase).To(Equal("Succeeded"))
				g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
				g.Expect(isAncestor(repo.CheckoutDir, pushed, op.Commit)).To(BeTrue())
			}, 3*time.Minute, time.Second).Should(Succeed())
		}

		BeforeAll(func() {
			if configuredAuthorModeEnabled() {
				Skip("watch-first configured-author mode has no audit facts, which applying back requires")
			}
			testNs = testNamespaceFor("folder-apply-restart")
			_, _ = kubectlRun("create", "namespace", testNs)

			By("setting up the Gitea repo, its credentials and the GitProvider")
			repo = SetupRepo(
				resolveE2EContext(),
				testNs,
				fmt.Sprintf("e2e-folder-apply-restart-%d", GinkgoRandomSeed()),
			)
			_, err := kubectlRunInNamespace(testNs, "apply", "-f", repo.SecretsYAML)
			Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to test namespace")
			createGitProviderWithURLInNamespace(providerName, testNs, repo.GitSecretHTTP, repo.RepoURLHTTP)
			verifyResourceStatus("gitprovider", providerName, testNs, "True", "Succeeded", "")
			configureRepoOriginWithCredentials(repo, testNs)
			verifyResourceCondition("kubeprovider", e2eKubeProviderName, resolveE2ENamespace(),
				"AuditFactsReceived", "True", "", "")

			// Read before folder-apply runs beside it: that is a second Deployment in the namespace.
			deployment, err = controllerDeploymentName()
			Expect(err).NotTo(HaveOccurred())

			By("running folder-apply, a GitTarget that mirrors ConfigMaps, and its FolderApplyClaim")
			deployFolderApply(testNs)
			applyFolderApplier(testNs, applierName, repo.RepoURLHTTP, gitPath)
			verifyResourceCondition("folderapplier", applierName, testNs, "Ready", "True", "Serving", "")
			Expect(applyGitTargetForKubeProvider(testNs, destName, providerName, gitPath, resolveE2ENamespace(),
				e2eKubeProviderName)).Error().NotTo(HaveOccurred(), "failed to apply the GitTarget")
			Expect(applyFromTemplate("test/e2e/templates/manager/watchrule-resources.tmpl", struct {
				Name, Namespace, DestinationName, Resources string
			}{Name: ruleName, Namespace: testNs, DestinationName: destName, Resources: `"configmaps"`},
				testNs)).To(Succeed(), "failed to apply the WatchRule")
			createFolderApplyClaim(testNs, claimName, applierName, resolveE2ENamespace(), e2eKubeProviderName)
			nameApplierClaim(testNs, destName, "FolderApplyClaim", claimName, "")
			verifyResourceCondition("gittarget", destName, testNs, "ApplierClaimReady", "True", "", "")

			// Gitea tells GitOps Reverser of each push at once, so nothing else surfaces one: the refresh of the remote is
			// minutes away.
			By("registering a GitReceiver as the repository's webhook")
			hookID := registerOperatorReceiver(testNs, receiverName, repo.RepoName)
			DeferCleanup(func() { deleteRepoHook(repo.RepoName, hookID) })
		})

		AfterAll(func() {
			if configuredAuthorModeEnabled() {
				return
			}
			cleanupWatchRule(ruleName, testNs)
			cleanupGitTarget(destName, testNs)
			cleanupNamespacedResource(testNs, folderApplyClaimResource, claimName)
			cleanupNamespacedResource(testNs, "folderapplier", applierName)
			cleanupNamespacedResource(testNs, "gitreceiver", receiverName)
			deleteGitProvider(testNs, providerName)
			removeFolderApply(testNs)
			cleanupNamespace(testNs)
		})

		It("takes a field out of the cluster that the first push after the restart takes out", func() {
			By("pushing a ConfigMap with a color and a size, which is applied")
			pushed := pushFileFromOutside(repo, pushedFile, manifest("  color: green\n  size: large\n"),
				"e2e: another writer adds a ConfigMap with a size")
			applied(pushed)
			Eventually(func(g Gomega) {
				g.Expect(liveData(g)).To(Equal(map[string]string{"color": "green", "size": "large"}))
			}, time.Minute, time.Second).Should(Succeed())

			By("restarting GitOps Reverser")
			scaleController(deployment, 0)
			DeferCleanup(func() { scaleController(deployment, 1) })
			scaleController(deployment, 1)

			By("an edit through the API reaches Git: the restarted process mirrors again")
			alice.kubectl(testNs, "", "patch", "configmap", pushedName, "--type=merge", "-p",
				`{"data":{"color":"blue"}}`)
			Eventually(func(g Gomega) {
				g.Expect(inGit(g)).To(ContainSubstring("color: blue"))
			}, 3*time.Minute, time.Second).Should(Succeed())

			By("pushing a commit that takes the size out, at once")
			removed := pushFileFromOutside(repo, pushedFile, manifest("  color: blue\n"),
				"e2e: another writer takes the size out")
			applied(removed)

			By("the size leaves the cluster, the edit stays, and Git keeps the size out")
			Eventually(func(g Gomega) {
				g.Expect(liveData(g)).To(Equal(map[string]string{"color": "blue"}))
			}, time.Minute, time.Second).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(liveData(g)).To(Equal(map[string]string{"color": "blue"}))
				g.Expect(inGit(g)).NotTo(ContainSubstring("size:"))
			}, 20*time.Second, 2*time.Second).Should(Succeed())
		})
	})
