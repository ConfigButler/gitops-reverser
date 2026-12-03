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

// Shared windows (spec.commit.window.otherAuthors "Join", docs/configuration.md#sharing-windows-speccommitwindowotherauthors):
// two people editing one Deployment with kubectl, as themselves and with no change key, get one commit.
// The first writer authors it, the other is a Co-authored-by line, and the one who saves gives it its
// message. Two people creating unrelated Deployments get a commit each: only related work joins.
//
// Not Serial: the spec owns its namespace and Gitea repository.
var _ = Describe("Shared windows", Label("shared-windows", "commit-request", "audit-consumer"), Ordered, func() {
	const (
		basePath     = "e2e/shared-windows"
		commitWindow = "120s"
	)
	var p windowedDeploymentPipeline
	alice := author{user: "alice", message: "chore: alice's starting point"}
	file := func(name string) string {
		return path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
	}

	BeforeAll(func() {
		p = setupWindowedDeploymentPipeline("shared-windows", basePath, commitWindow)

		By("letting people share the GitTarget's commit windows")
		_, err := kubectlRunInNamespace(p.ns, "patch", "gittarget", p.gitTarget, "--type=merge",
			"-p", `{"spec":{"commit":{"window":{"otherAuthors":"Join"}}}}`)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := kubectlRunInNamespace(p.ns, "get", "gittarget", p.gitTarget, "-o",
				"jsonpath={.metadata.generation} {.status.observedGeneration}")
			g.Expect(err).NotTo(HaveOccurred())
			fields := strings.Fields(out)
			g.Expect(fields).To(HaveLen(2))
			g.Expect(fields[1]).To(Equal(fields[0]), "the controller saw the setting")
		}, time.Minute, time.Second).Should(Succeed())

		By("seeding the branch, so the folder's bootstrap files are committed")
		seed := fmt.Sprintf("seed-%d", GinkgoRandomSeed())
		alice.create(p.ns, seed)
		alice.save(p.ns, "save-"+seed, p.gitTarget)
		awaitSave(p, "save-"+seed)
	})

	AfterAll(func() {
		cleanupPipeline(p.ns, p.gitProvider, p.gitTarget, p.watchRule)
		cleanupNamespace(p.ns)
	})

	It("commits two people's edits of one Deployment once, by the first writer, with the other as co-author", func() {
		name := fmt.Sprintf("checkout-%d", GinkgoRandomSeed())
		bob := author{
			user:    "bob",
			message: fmt.Sprintf("feat(shop): label the checkout (SHOP-%d)", GinkgoRandomSeed()%10000),
		}
		base := pulledHead(p.repo.CheckoutDir)

		By("alice creates the Deployment, and bob labels it while her window is open")
		alice.create(p.ns, name)
		bob.label(p.ns, name, "tier=web")

		By("bob, who wrote in the window, saves it")
		save := "save-" + name
		bob.save(p.ns, save, p.gitTarget)
		sha := awaitSave(p, save)

		Eventually(func(g Gomega) {
			pullLatestRepoState(g, p.repo.CheckoutDir)
			diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
			g.Expect(commitsSince(g, p.repo.CheckoutDir, base)).To(ConsistOf(sha), "one commit\n%s", diagnostics)
			saved := author{user: alice.user, message: bob.message}
			saved.expectCommit(g, p.repo.CheckoutDir, sha, file(name))
			g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, sha, "Co-authored-by")).
				To(Equal([]string{"bob <bob@noreply.cluster.local>"}), "bob is credited\n%s", diagnostics)
			g.Expect(fileAt(g, p.repo.CheckoutDir, sha, file(name))).To(ContainSubstring("tier: web"),
				"the commit holds bob's edit")
		}, time.Minute, 2*time.Second).Should(Succeed())

		By("the window's record names the co-author, and who made each request")
		out, err := kubectlRunInNamespace(p.ns, "get", "commitrequest", save,
			"-o", "jsonpath={.status.commitWindow.name}")
		Expect(err).NotTo(HaveOccurred())
		record := strings.TrimSpace(out)
		Expect(record).NotTo(BeEmpty(), "the save names its window")
		Eventually(func(g Gomega) {
			out, err := kubectlRunInNamespace(
				p.ns,
				"get",
				"commitwindow",
				record,
				"-o",
				`jsonpath={.status.author.username} {.status.coAuthors[*].username}|{.status.objects[*].requests[*].username}`,
			)
			g.Expect(err).NotTo(HaveOccurred())
			people, requests, _ := strings.Cut(out, "|")
			g.Expect(strings.TrimSpace(people)).To(Equal("alice bob"))
			g.Expect(strings.Fields(requests)).To(ContainElements("alice", "bob"))
		}, time.Minute, 2*time.Second).Should(Succeed())
	})

	It("keeps another person's unrelated edit out of the window, and out of its commit", func() {
		seed := GinkgoRandomSeed()
		orders, billing := fmt.Sprintf("orders-%d", seed), fmt.Sprintf("billing-%d", seed)
		aliceAgain := author{
			user: alice.user, message: fmt.Sprintf("feat(shop): add the orders api (SHOP-%d)", seed%10000),
		}
		carol := author{
			user: "carol", message: fmt.Sprintf("feat(billing): add the billing api (BILL-%d)", seed%10000),
		}
		base := pulledHead(p.repo.CheckoutDir)

		By("alice and carol each create an unrelated Deployment while both windows are open")
		aliceAgain.create(p.ns, orders)
		carol.create(p.ns, billing)

		By("each saves their own work")
		aliceAgain.save(p.ns, "save-"+orders, p.gitTarget)
		carol.save(p.ns, "save-"+billing, p.gitTarget)
		alices := awaitSave(p, "save-"+orders)
		carols := awaitSave(p, "save-"+billing)

		Eventually(func(g Gomega) {
			pullLatestRepoState(g, p.repo.CheckoutDir)
			diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
			g.Expect(commitsSince(g, p.repo.CheckoutDir, base)).
				To(ConsistOf(alices, carols), "a commit each\n%s", diagnostics)
			aliceAgain.expectCommit(g, p.repo.CheckoutDir, alices, file(orders))
			carol.expectCommit(g, p.repo.CheckoutDir, carols, file(billing))
			for _, sha := range []string{alices, carols} {
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, sha, "Co-authored-by")).To(BeEmpty(),
					"nobody joined %s\n%s", sha[:8], diagnostics)
			}
		}, time.Minute, 2*time.Second).Should(Succeed())
	})
})
