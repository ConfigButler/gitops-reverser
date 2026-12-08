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

// Incoming commits (docs/future/dependency-graph-plan-and-backlog.md, step 5): a push a Git host reports
// while the branch is busy is fetched without a reset and inspected. It is applied by the appliers
// whose deployers it reaches, and an apply overwrites everything its applier applies, so the windows
// whose edits one of them would overwrite close and publish first; the others stay open.
//
// Two GitTargets, team-a and team-b, each name a FluxClaim holding the Kustomization that applies its
// folder, and the repository declares both Kustomizations, so the dependency graph binds each claim
// to its folder. The GitTargets encrypt nothing: a .sops.yaml in a folder Flux generates a
// kustomization for is a document Flux cannot decode, which the graph reads as a gap. Gitea reports
// every push to the operator's receiver.
var _ = Describe("Incoming commits", Label("manager", "incoming-commits", "flux-applier"), Ordered, func() {
	const (
		basePath     = "e2e/incoming"
		commitWindow = "120s"
	)
	var (
		ns, gitProvider, receiver string
		repo                      *RepoArtifacts
		hookID                    int64
		teams                     = []string{"a", "b"}
		targets                   = map[string]string{}
		watchRules                = map[string]string{}
		kustomizations            = map[string]string{}
		claims                    = map[string]string{}
		seeds                     = map[string]string{}
	)
	folder := func(team string) string { return path.Join(basePath, "team-"+team) }
	file := func(team, name string) string {
		return path.Join(folder(team), ns, "apps/deployments", name+".yaml")
	}
	pipeline := func(team string) windowedDeploymentPipeline {
		return windowedDeploymentPipeline{ns: ns, repo: repo, gitProvider: gitProvider,
			gitTarget: targets[team], watchRule: watchRules[team], basePath: basePath}
	}

	BeforeAll(func() {
		grantAppliersInAnyNamespace()
		seed := GinkgoRandomSeed()
		ns = testNamespaceFor("incoming-commits")
		_, _ = kubectlRun("create", "namespace", ns)
		repo = SetupRepo(resolveE2EContext(), ns, fmt.Sprintf("e2e-incoming-commits-%d", seed))
		_, err := kubectlRunInNamespace(ns, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to namespace")
		gitProvider = fmt.Sprintf("incoming-gitprovider-%d", seed)
		createReadyGitProvider(gitProvider, ns, repo.GitSecretHTTP, repo.RepoURLHTTP)
		configureRepoOriginWithCredentials(repo, ns)

		By("creating a GitTarget per team, on one branch, encrypting nothing")
		for _, team := range teams {
			targets[team] = fmt.Sprintf("team-%s-gittarget-%d", team, seed)
			watchRules[team] = fmt.Sprintf("team-%s-watchrule-%d", team, seed)
			kustomizations[team] = fmt.Sprintf("incoming-%s-%d", team, seed)
			claims[team] = fmt.Sprintf("team-%s-claim", team)
			seeds[team] = fmt.Sprintf("seed-%s-%d", team, seed)
			applyUnencryptedGitTarget(targets[team], ns, gitProvider, folder(team), commitWindow)
			verifyResourceCondition("gittarget", targets[team], ns, "Validated", "True", "Succeeded", "")
			applyTeamWatchRule(ns, watchRules[team], targets[team], team)
			verifyResourceStatus("watchrule", watchRules[team], ns, "True", "Succeeded", "")
		}
		for _, team := range teams {
			waitForStreamsRunning(targets[team], ns)
		}

		By("seeding each team's folder with a Deployment")
		for _, team := range teams {
			save := "save-seed-" + team
			author{user: "seeder"}.kubectl(ns,
				commitRequestManifest(ns, save, targets[team], "chore: seed team-"+team, "8s")+"---\n"+
					teamDeploymentManifest(ns, seeds[team], team),
				"create", "-f", "-")
			awaitSave(pipeline(team), save)
		}

		By("declaring in the repository the Kustomizations that apply each folder, and running them")
		var sync strings.Builder
		for _, team := range teams {
			fmt.Fprintf(&sync, `---
apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata:
  name: %[1]s
  namespace: flux-system
spec:
  url: %[2]s
  ref:
    branch: main
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: %[1]s
  namespace: flux-system
spec:
  path: ./%[3]s
  sourceRef:
    kind: GitRepository
    name: %[1]s
`, kustomizations[team], repo.RepoURLHTTP, folder(team))
		}
		pushFileFromOutside(repo, path.Join(basePath, "flux/sync.yaml"), sync.String(),
			"e2e: declare the Kustomizations that apply the teams' folders")
		for _, team := range teams {
			applyFluxApplier(ns, repo, kustomizations[team], kustomizations[team]+"-git", "main", "./"+folder(team))
		}

		By("naming each team's FluxClaim from its GitTarget")
		for _, team := range teams {
			createFluxClaim(ns, claims[team], kustomizations[team])
			nameApplierClaim(ns, targets[team], "FluxClaim", claims[team], "")
		}
		for _, team := range teams {
			verifyResourceCondition("gittarget", targets[team], ns, "ApplierClaimReady", "True", "Succeeded", "")
			verifyResourceCondition(fluxClaimResource, claims[team], ns, "InControl", "True", "Suspended", "")
		}

		By("registering the operator's receiver as the repository's webhook")
		receiver = fmt.Sprintf("incoming-receiver-%d", seed)
		hookID = registerOperatorReceiver(ns, receiver, repo.RepoName)
	})

	AfterAll(func() {
		deleteRepoHook(repo.RepoName, hookID)
		for _, team := range teams {
			cleanupWatchRule(watchRules[team], ns)
			cleanupGitTarget(targets[team], ns)
			cleanupNamespacedResource(ns, fluxClaimResource, claims[team])
			cleanupNamespacedResource("flux-system", "kustomization", kustomizations[team])
			cleanupNamespacedResource("flux-system", "gitrepository", kustomizations[team])
			cleanupNamespacedResource("flux-system", "secret", kustomizations[team]+"-git")
		}
		cleanupNamespacedResource(ns, "gitreceiver", receiver)
		cleanupNamespacedResource(ns, "secret", receiver)
		deleteGitProvider(ns, gitProvider)
		cleanupNamespace(ns)
	})

	// Alice edits team-a's Deployment and bob team-b's, each in a window of their own. Another writer
	// pushes a Deployment into team-a's folder. Team-a's Kustomization applies the push, and would
	// overwrite alice's edit: her window closes with ForeignCommit, her edit is published, and that
	// Kustomization alone is asked to apply. Team-b's Kustomization applies nothing the push changed,
	// and nothing of bob's is in team-a's folder: his window stays open, and his save is one commit.
	It("leaves another team's window open when a push lands in one team's folder", func() {
		seed := GinkgoRandomSeed()
		alice := author{user: "alice"}
		bob := author{user: "bob", message: "feat: pin team-b's pause image"}
		outside := fmt.Sprintf("outside-%d", seed)
		foreign := func(g Gomega, team string) int {
			return strings.Count(gitTargetEventMessages(g, ns, targets[team], "ApplyRequested"), "(ForeignCommit)")
		}

		By("the windows Flux's first applies opened have closed")
		ensurePrometheusClient()
		waitForMetricWithTimeout(
			fmt.Sprintf(`max(gitopsreverser_git_commit_windows_open{gitbranch_namespace=%q}) or vector(0)`, ns),
			func(v float64) bool { return v == 0 }, "no commit window open", 4*time.Minute)

		By("both Kustomizations applied the tip: no apply from the setup is still to come")
		// A claim that took control after the setup's move leaves that move's apply to a retry, and a
		// commit of the worker's own leaves a catch-up: either would come due during the spec and close
		// bob's window for its own apply.
		Eventually(func(g Gomega) {
			head := remoteBranchHead(g, repo.CheckoutDir)
			for _, team := range teams {
				op := readClaimOperation(g, ns, fluxClaimResource, claims[team])
				g.Expect(op.Phase).To(Equal("Succeeded"), "team-%s's last apply", team)
				g.Expect(op.Commit).To(Equal(head), "team-%s's Kustomization applied the tip", team)
			}
		}, 4*time.Minute, 3*time.Second).Should(Succeed())
		foreignBefore := map[string]int{"a": foreign(Default, "a"), "b": foreign(Default, "b")}

		By("alice edits team-a's Deployment, and bob team-b's")
		alice.kubectl(ns, "", "set", "image", "deployment/"+seeds["a"], "pause=registry.k8s.io/pause:3.9")
		bob.kubectl(ns, "", "set", "image", "deployment/"+seeds["b"], "pause=registry.k8s.io/pause:3.8")
		aliceWindow, bobWindow := openWindowRecordFor(ns, seeds["a"]), openWindowRecordFor(ns, seeds["b"])

		By("another writer pushes a Deployment into team-a's folder, and Gitea reports it")
		pushFileFromOutside(repo, file("a", outside), teamDeploymentManifest(ns, outside, "a"),
			"e2e: another writer adds a Deployment to team-a")

		By("alice's window closes for the push, and bob's stays open")
		expectWindowClosedWith(ns, aliceWindow, "ForeignCommit")
		Consistently(func(g Gomega) {
			g.Expect(openWindowRecordFor(ns, seeds["b"])).To(Equal(bobWindow), "bob's window is still open")
		}, 15*time.Second, 3*time.Second).Should(Succeed())

		By("team-a's Kustomization alone is asked to apply, and applies the push")
		Eventually(func(g Gomega) {
			g.Expect(foreign(g, "a")).To(BeNumerically(">", foreignBefore["a"]))
			_, err := kubectlRunInNamespace(ns, "get", "deployment", outside)
			g.Expect(err).NotTo(HaveOccurred(), "Flux applied the pushed Deployment")
			pullLatestRepoState(g, repo.CheckoutDir)
			g.Expect(fileAt(g, repo.CheckoutDir, "HEAD", file("a", seeds["a"]))).To(ContainSubstring("pause:3.9"),
				"alice's edit is published")
		}, 3*time.Minute, 3*time.Second).Should(Succeed())
		Expect(foreign(Default, "b")).To(Equal(foreignBefore["b"]), "team-b's Kustomization is not asked")
		Expect(openWindowRecordFor(ns, seeds["b"])).To(Equal(bobWindow), "bob's window is still open")

		By("bob saves: his edit is one commit, in team-b's folder")
		bob.save(ns, "save-bob-pin", targets["b"])
		bobSHA := awaitSave(pipeline("b"), "save-bob-pin")
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, repo.CheckoutDir)
			bob.expectCommit(g, repo.CheckoutDir, bobSHA, file("b", seeds["b"]))
			g.Expect(fileAt(g, repo.CheckoutDir, bobSHA, file("b", seeds["b"]))).To(ContainSubstring("pause:3.8"))
		}, time.Minute, 2*time.Second).Should(Succeed())
		expectNotClosedEarly(ns, "save-bob-pin")
	})
})

// applyUnencryptedGitTarget applies a GitTarget on the GitProvider's main branch with an idle timeout
// of window and no encryption, so its folder holds no .sops.yaml.
func applyUnencryptedGitTarget(name, namespace, providerName, targetPath, window string) {
	GinkgoHelper()
	branch := gitBranchName(providerName, "main")
	_, err := kubectlRunWithStdin(namespace, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: GitBranch
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    %[3]s: %[4]s
spec:
  gitProviderRef:
    name: %[4]s
  branch: main
  allowedGitTargets:
    - consumerNamespaces: {from: Same}
---
apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: %[5]s
  namespace: %[2]s
spec:
  gitBranchRef:
    name: %[1]s
%[6]s
  path: %[7]s
  commit:
    window:
      idleTimeout: %[8]q
      maxDuration: %[9]q
`, branch, namespace, gitBranchProviderLabel, providerName, name, localKubeProviderRef(), targetPath, window,
		e2eCommitMaxDuration), "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to apply GitTarget %s/%s", namespace, name)
}
