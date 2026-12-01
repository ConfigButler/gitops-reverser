// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"path"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Concurrent Targets is G3 of docs/future/commit-window-use-cases.md: two GitTargets on one GitBranch,
// in sibling folders, and a person working in each at the same time. A write of another GitTarget is
// no reason by itself to close a window: the folders share no file, so each author keeps a window
// open, and each save is one commit within its own folder.
//
// Before G3, bob's first write in team-b closed alice's window in team-a (other_target), so alice's
// work was committed under a generated message before she saved. The quiet wait and the commit
// contents below both catch that.
//
// Both folders are seeded first: a folder's first commit adds its bootstrap files, and until they are
// in Git its writes cannot be proven. They still open beside the other folder's window, but seeding
// keeps the spec about the steady state.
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
			teams           = []string{"a", "b"}
			targets         = map[string]string{}
			watchRules      = map[string]string{}
		)
		folder := func(team string) string { return path.Join(basePath, "team-"+team) }
		pipeline := func(team string) windowedDeploymentPipeline {
			return windowedDeploymentPipeline{ns: ns, repo: repo, gitProvider: gitProvider,
				gitTarget: targets[team], watchRule: watchRules[team], basePath: basePath}
		}

		BeforeAll(func() {
			By("creating the namespace, its repository, and two GitTargets on one branch")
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
				applyTeamDeploymentWatchRule(ns, watchRules[team], targets[team], team)
				verifyResourceStatus("watchrule", watchRules[team], ns, "True", "Succeeded", "")
			}
			for _, team := range teams {
				waitForStreamsRunning(targets[team], ns)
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
			file := func(team, name string) string {
				return path.Join(folder(team), ns, "apps/deployments", name+".yaml")
			}

			By("seeding both folders, so their bootstrap files are committed")
			for _, team := range teams {
				save := "save-seed-" + team
				author{user: "seeder", message: "chore: seed team-" + team}.kubectl(ns,
					commitRequestManifest(ns, save, targets[team], "chore: seed team-"+team, "8s")+"---\n"+
						teamDeploymentManifest(ns, fmt.Sprintf("seed-%s-%d", team, seed), team),
					"create", "-f", "-")
				awaitSave(pipeline(team), save)
			}
			seedSHA := pulledHead(repo.CheckoutDir)

			By("alice works in team-a and bob in team-b, interleaved")
			alice.createIn(ns, aliceAPI, "a")
			bob.createIn(ns, bobQueue, "b")
			alice.createIn(ns, aliceWeb, "a")
			bob.createIn(ns, bobCron, "b")

			By("the branch worker holds a window per GitTarget, and commits nothing")
			expectOpenWindows(ns, 2)
			Consistently(func(g Gomega) {
				pullLatestRepoState(g, repo.CheckoutDir)
				g.Expect(headOf(g, repo.CheckoutDir)).To(Equal(seedSHA),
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
				g.Expect(commitsSince(g, repo.CheckoutDir, seedSHA)).To(ConsistOf(aliceSHA, bobSHA),
					"exactly the two saves were committed after the seeds\n%s", diagnostics)
				alice.expectCommit(g, repo.CheckoutDir, aliceSHA, file("a", aliceAPI), file("a", aliceWeb))
				bob.expectCommit(g, repo.CheckoutDir, bobSHA, file("b", bobQueue), file("b", bobCron))
				for _, sha := range []string{aliceSHA, bobSHA} {
					expectEveryRecordStrong(g, repo.CheckoutDir, sha)
				}
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("neither window was closed early")
			for _, save := range []string{"save-storefront", "save-order-queue"} {
				message, err := kubectlRunInNamespace(ns, "get", "commitrequest", save,
					"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].message}`)
				Expect(err).NotTo(HaveOccurred())
				Expect(message).NotTo(ContainSubstring("closed early"), "%s: %s", save, message)
			}
		})
	})

// applyTeamDeploymentWatchRule routes the namespace's Deployments labeled team=<team> to targetName.
func applyTeamDeploymentWatchRule(namespace, name, targetName, team string) {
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
`, name, namespace, targetName, team)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to apply the team-%s Deployment WatchRule", team)
}

// teamDeploymentManifest is deploymentManifest labeled team=<team>, so one WatchRule routes it.
func teamDeploymentManifest(namespace, name, team string) string {
	return strings.Replace(deploymentManifest(namespace, name),
		"  namespace: "+namespace+"\n", "  namespace: "+namespace+"\n  labels:\n    team: "+team+"\n", 1)
}

// createIn creates a Deployment labeled for team, as the person.
func (a author) createIn(namespace, name, team string) {
	GinkgoHelper()
	a.kubectl(namespace, teamDeploymentManifest(namespace, name, team), "create", "-f", "-")
}
