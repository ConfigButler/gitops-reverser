// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Concurrent Authors is the flagship of docs/design/concurrent-author-windows.md: two people work on
// one GitTarget at the same time, each on objects of their own, and each saves when done. Every
// write goes through the real path (kubectl as that person → kube-apiserver → audit webhook and
// watch → attribution → branch worker), and each save must come out as one commit of its own:
// its author, its message, and exactly that person's files.
//
// The GitTarget's window is long, so no timer closes a window during the spec: only the saves do.
// Before concurrent windows, bob's first write closed alice's window (another author), so alice's
// first Deployment was committed alone under a generated message, and her save carried only what
// she wrote after bob. Both the quiet wait and the commit contents below would catch that.
//
// The branch is seeded in BeforeAll, so each spec runs on its own: a second window opens beside the
// first only once the folder's bootstrap files are committed, so on an empty repository the first
// save would be serial anyway.
//
// Not Serial: the spec owns its namespace and Gitea repository.
var _ = Describe("Concurrent Authors", Label("concurrent-authors", "commit-request", "audit-consumer"), Ordered,
	func() {
		const (
			basePath     = "e2e/concurrent-authors"
			commitWindow = "120s"
		)
		var p windowedDeploymentPipeline

		BeforeAll(func() {
			p = setupWindowedDeploymentPipeline("concurrent-authors", basePath, commitWindow)

			By("seeding the branch, so the folder's bootstrap files are committed")
			var bundle strings.Builder
			bundle.WriteString(commitRequestManifest(p.ns, "save-seed", p.gitTarget, "chore: seed", "8s"))
			bundle.WriteString("---\n")
			bundle.WriteString(deploymentManifest(p.ns, fmt.Sprintf("seed-%d", GinkgoRandomSeed())))
			_, err := kubectlRunWithStdin(p.ns, bundle.String(), "apply", "-f", "-")
			Expect(err).NotTo(HaveOccurred())
			awaitSave(p, "save-seed")
		})

		AfterAll(func() {
			cleanupPipeline(p.ns, p.gitProvider, p.gitTarget, p.watchRule)
			cleanupNamespace(p.ns)
		})

		It("gives two people working at the same time one commit each", func() {
			seed := GinkgoRandomSeed()
			alice := author{user: "alice", message: "feat: add the storefront"}
			bob := author{user: "bob", message: "feat: add the order queue"}
			aliceAPI := fmt.Sprintf("storefront-api-%d", seed)
			aliceWeb := fmt.Sprintf("storefront-web-%d", seed)
			bobQueue := fmt.Sprintf("order-queue-%d", seed)
			bobCron := fmt.Sprintf("order-cleanup-%d", seed)
			file := func(name string) string {
				return path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
			}

			seedSHA := pulledHead(p.repo.CheckoutDir)

			By("alice and bob each start work, interleaved")
			alice.create(p.ns, aliceAPI)
			bob.create(p.ns, bobQueue)
			alice.create(p.ns, aliceWeb)
			bob.create(p.ns, bobCron)
			alice.label(p.ns, aliceAPI, "tier=frontend")

			By("nothing is committed while both are still working")
			Consistently(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				g.Expect(headOf(g, p.repo.CheckoutDir)).To(Equal(seedSHA),
					"a window closed before its author saved\n%s",
					recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
			}, 10*time.Second, 2*time.Second).Should(Succeed())

			By("alice saves, then bob saves")
			alice.save(p.ns, "save-storefront", p.gitTarget)
			bob.save(p.ns, "save-order-queue", p.gitTarget)

			var aliceSHA, bobSHA string
			Eventually(func(g Gomega) {
				diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
				aliceSHA = expectCommitRequestCommitted(g, p.ns, "save-storefront", diagnostics)
				bobSHA = expectCommitRequestCommitted(g, p.ns, "save-order-queue", diagnostics)
			}, 2*time.Minute, 2*time.Second).Should(Succeed())

			By("each save is one commit: its author, its message, its files and nothing else")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
				g.Expect(commitsSince(g, p.repo.CheckoutDir, seedSHA)).To(ConsistOf(aliceSHA, bobSHA),
					"exactly the two saves were committed after the seed\n%s", diagnostics)

				alice.expectCommit(g, p.repo.CheckoutDir, aliceSHA, file(aliceAPI), file(aliceWeb))
				bob.expectCommit(g, p.repo.CheckoutDir, bobSHA, file(bobQueue), file(bobCron))

				g.Expect(fileAt(g, p.repo.CheckoutDir, aliceSHA, file(aliceAPI))).To(ContainSubstring("tier: frontend"),
					"alice's update after bob's writes is in her commit")

				// The account: every write a save holds is named, the label alice coalesced into her
				// first create included, every one linked precisely, and each save names itself.
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, aliceSHA, "Audit-ID-Strong")).To(HaveLen(3),
					"alice's two creates and her label")
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, bobSHA, "Audit-ID-Strong")).To(HaveLen(2),
					"bob's two creates")
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, aliceSHA, "Commit-Request")).
					To(ConsistOf(HavePrefix(p.ns + "/save-storefront ")))
				for _, sha := range []string{aliceSHA, bobSHA} {
					expectEveryRecordStrong(g, p.repo.CheckoutDir, sha)
				}
			}, time.Minute, 2*time.Second).Should(Succeed())
		})

		// Three windows at once, saved in the reverse of the order they opened: commit order is close
		// order. Each save is awaited before the next, so the order is the spec's, not a race between
		// timers. Carol's commit lands while alice's and bob's windows stay open, and alice writes again
		// after it, so her window is proven again against the tree carol's commit made.
		It("keeps three windows open side by side, and commits each when its author saves", func() {
			seed := GinkgoRandomSeed()
			alice := author{user: "alice", message: "feat: add the checkout"}
			bob := author{user: "bob", message: "feat: add the payment worker"}
			carol := author{user: "carol", message: "feat: add the mailer"}
			aliceAPI := fmt.Sprintf("checkout-api-%d", seed)
			aliceWeb := fmt.Sprintf("checkout-web-%d", seed)
			bobWorker := fmt.Sprintf("payment-worker-%d", seed)
			carolMailer := fmt.Sprintf("mailer-%d", seed)
			file := func(name string) string {
				return path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
			}
			base := pulledHead(p.repo.CheckoutDir)

			By("alice, bob and carol each start work, interleaved")
			alice.create(p.ns, aliceAPI)
			bob.create(p.ns, bobWorker)
			carol.create(p.ns, carolMailer)
			alice.create(p.ns, aliceWeb)

			By("the branch worker holds three windows open, and commits nothing")
			expectOpenWindows(p.ns, 3)
			Consistently(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				g.Expect(headOf(g, p.repo.CheckoutDir)).To(Equal(base),
					"a window closed before its author saved\n%s",
					recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
			}, 6*time.Second, 2*time.Second).Should(Succeed())

			By("carol, who started last, saves first; alice's and bob's windows stay open")
			carol.save(p.ns, "save-mailer", p.gitTarget)
			carolSHA := awaitSave(p, "save-mailer")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				g.Expect(commitsSince(g, p.repo.CheckoutDir, base)).To(ConsistOf(carolSHA),
					"only carol's save is committed\n%s", recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
			}, 30*time.Second, 2*time.Second).Should(Succeed())
			expectOpenWindows(p.ns, 2)

			By("alice writes again after carol's commit, and her write joins her open window")
			alice.label(p.ns, aliceAPI, "tier=frontend")

			By("bob saves, then alice")
			bob.save(p.ns, "save-payment-worker", p.gitTarget)
			bobSHA := awaitSave(p, "save-payment-worker")
			alice.save(p.ns, "save-checkout", p.gitTarget)
			aliceSHA := awaitSave(p, "save-checkout")

			By("Git holds three commits in the order the windows closed, each one person's save")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				g.Expect(commitsOldestFirst(g, p.repo.CheckoutDir, base)).
					To(Equal([]string{carolSHA, bobSHA, aliceSHA}), "commit order is close order\n%s",
						recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
				carol.expectCommit(g, p.repo.CheckoutDir, carolSHA, file(carolMailer))
				bob.expectCommit(g, p.repo.CheckoutDir, bobSHA, file(bobWorker))
				alice.expectCommit(g, p.repo.CheckoutDir, aliceSHA, file(aliceAPI), file(aliceWeb))
				g.Expect(fileAt(g, p.repo.CheckoutDir, aliceSHA, file(aliceAPI))).To(ContainSubstring("tier: frontend"),
					"alice's write after carol's commit is in alice's commit")
			}, time.Minute, 2*time.Second).Should(Succeed())
		})

		// One object, two windows: bob edits a Deployment alice created in her still-open window. If both
		// windows stayed open and bob's closed first, alice's commit would put her older copy over
		// bob's. So bob's write closes alice's window first (path_conflict): her commit lands first,
		// under a generated message, and bob's save carries the newer copy, which Git ends with.
		It("closes the other author's window first when one edits a file in it", func() {
			seed := GinkgoRandomSeed()
			alice := author{user: "alice"}
			bob := author{user: "bob", message: "fix: label the shared cache"}
			aliceCache := fmt.Sprintf("shared-cache-%d", seed)
			bobIndexer := fmt.Sprintf("indexer-%d", seed)
			file := func(name string) string {
				return path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
			}
			base := pulledHead(p.repo.CheckoutDir)

			By("alice and bob each open a window on a file of their own")
			alice.create(p.ns, aliceCache)
			bob.create(p.ns, bobIndexer)
			expectOpenWindows(p.ns, 2)

			By("bob edits alice's Deployment, which closes her window first, and saves")
			bob.label(p.ns, aliceCache, "owner=bob")
			bob.save(p.ns, "save-indexer", p.gitTarget)
			bobSHA := awaitSave(p, "save-indexer")

			By("alice's commit lands first, with her copy; bob's lands after it, with his")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
				commits := commitsOldestFirst(g, p.repo.CheckoutDir, base)
				g.Expect(commits).To(HaveLen(2), "alice's window and bob's save\n%s", diagnostics)
				g.Expect(commits[1]).To(Equal(bobSHA), "bob's save lands after alice's commit\n%s", diagnostics)
				aliceSHA := commits[0]

				authorOf, err := gitRun(p.repo.CheckoutDir, "show", "-s", "--format=%an", aliceSHA)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(authorOf)).To(Equal(alice.user), "the first commit is alice's window")
				g.Expect(changedFiles(g, p.repo.CheckoutDir, aliceSHA)).To(Equal([]string{file(aliceCache)}))
				aliceCopy := fileAt(g, p.repo.CheckoutDir, aliceSHA, file(aliceCache))
				g.Expect(aliceCopy).NotTo(ContainSubstring("owner: bob"),
					"alice's commit holds her copy, from before bob's edit")

				bob.expectCommit(g, p.repo.CheckoutDir, bobSHA, file(aliceCache), file(bobIndexer))
				g.Expect(fileAt(g, p.repo.CheckoutDir, "HEAD", file(aliceCache))).To(ContainSubstring("owner: bob"),
					"Git ends with bob's newer copy")
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("the forced close is counted as a path_conflict under this GitTarget")
			ensurePrometheusClient()
			waitForMetric(
				fmt.Sprintf(`sum(gitopsreverser_git_commit_windows_total{close_reason="path_conflict",`+
					`gittarget_namespace=%q,gittarget_name=%q}) or vector(0)`, p.ns, p.gitTarget),
				func(v float64) bool { return v >= 1 },
				"alice's window closed with path_conflict",
			)
		})

		// A GitTarget spec change is an event on the branch worker's queue: it closes the target's
		// windows opened under the old spec, alone or not. Before, it was checked only when a write was
		// admitted beside another window, so a window alone kept collecting across the change.
		It("closes a window alone when its GitTarget's spec changes", func() {
			alice := author{user: "alice"}
			name := fmt.Sprintf("spec-change-%d", GinkgoRandomSeed())
			file := path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
			base := pulledHead(p.repo.CheckoutDir)

			By("alice opens a window, alone")
			alice.create(p.ns, name)
			// Her window's own record, not the open-windows gauge: a scrape can still show the window
			// of the spec before, and a spec patched before her window opens is the spec it opens under.
			window := openWindowRecordFor(p.ns, name)

			By("the GitTarget's spec changes")
			maxDuration, err := kubectlRunInNamespace(p.ns, "get", "gittarget", p.gitTarget,
				"-o", "jsonpath={.spec.commit.window.maxDuration}")
			Expect(err).NotTo(HaveOccurred())
			restore := `{"spec":{"commit":{"window":{"maxDuration":null}}}}`
			if previous := strings.TrimSpace(maxDuration); previous != "" {
				restore = fmt.Sprintf(`{"spec":{"commit":{"window":{"maxDuration":%q}}}}`, previous)
			}
			DeferCleanup(func() {
				// Best effort: when the spec fails, AfterAll may have deleted the GitTarget already.
				_, _ = kubectlRunInNamespace(p.ns, "patch", "gittarget", p.gitTarget, "--type=merge", "-p", restore)
			})
			_, err = kubectlRunInNamespace(p.ns, "patch", "gittarget", p.gitTarget, "--type=merge",
				"-p", `{"spec":{"commit":{"window":{"maxDuration":"121s"}}}}`)
			Expect(err).NotTo(HaveOccurred())

			By("alice's window closes at once, with her write, and is recorded as TargetChanged")
			expectWindowClosedWith(p.ns, window, "TargetChanged")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
				commits := commitsOldestFirst(g, p.repo.CheckoutDir, base)
				g.Expect(commits).To(HaveLen(1), "alice's window, closed by the spec change\n%s", diagnostics)
				g.Expect(changedFiles(g, p.repo.CheckoutDir, commits[0])).To(Equal([]string{file}))
			}, time.Minute, 2*time.Second).Should(Succeed())
		})

		// Delete and recreate across two authors: alice edits a Deployment, bob deletes it, and alice
		// creates it again under the same name. The object's UID changes, its file does not, so the
		// three writes stay serial: bob's delete closes alice's window first, and alice's create closes
		// bob's. Git holds alice's edit, then bob's removal, then alice's new object, each credited to
		// whoever made it, and ends with alice's object.
		It("keeps a delete and a recreate of one name serial across two authors", func() {
			seed := GinkgoRandomSeed()
			alice := author{user: "alice", message: "feat: bring the gateway back"}
			bob := author{user: "bob"}
			seeder := author{user: "seeder", message: "chore: add the gateway"}
			name := fmt.Sprintf("gateway-%d", seed)
			file := path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
			uidOf := func() string {
				GinkgoHelper()
				out, err := kubectlRunInNamespace(p.ns, "get", "deployment", name, "-o", "jsonpath={.metadata.uid}")
				Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}

			By("the Deployment is in Git")
			seeder.create(p.ns, name)
			seeder.save(p.ns, "save-gateway-seed", p.gitTarget)
			awaitSave(p, "save-gateway-seed")
			base := pulledHead(p.repo.CheckoutDir)
			firstUID := uidOf()

			By("alice edits it, bob deletes it, and alice creates it again")
			alice.label(p.ns, name, "edited-by=alice")
			expectOpenWindows(p.ns, 1)
			bob.kubectl(p.ns, "", "delete", "deployment", name, "--wait=true")
			Eventually(func() bool {
				_, err := kubectlRunInNamespace(p.ns, "get", "deployment", name)
				return err != nil
			}, 30*time.Second, time.Second).Should(BeTrue(), "the Deployment is gone before it is created again")
			alice.kubectl(p.ns, teamDeploymentManifest(p.ns, name, "recreated"), "create", "-f", "-")
			secondUID := uidOf()
			Expect(secondUID).NotTo(Equal(firstUID), "the recreated Deployment is another object")
			alice.save(p.ns, "save-gateway", p.gitTarget)
			aliceSHA := awaitSave(p, "save-gateway")

			By("three commits, in order: alice's edit, bob's removal, alice's new object")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
				commits := commitsOldestFirst(g, p.repo.CheckoutDir, base)
				g.Expect(commits).To(HaveLen(3), "alice's edit, bob's delete, alice's recreate\n%s", diagnostics)
				g.Expect(commits[2]).To(Equal(aliceSHA), "alice's save is the last\n%s", diagnostics)
				var authors []string
				for _, sha := range commits {
					out, err := gitRun(p.repo.CheckoutDir, "show", "-s", "--format=%an", sha)
					g.Expect(err).NotTo(HaveOccurred())
					authors = append(authors, strings.TrimSpace(out))
					g.Expect(changedFiles(g, p.repo.CheckoutDir, sha)).To(Equal([]string{file}),
						"each commit changes the Deployment's file alone\n%s", diagnostics)
				}
				g.Expect(authors).To(Equal([]string{"alice", "bob", "alice"}), "%s", diagnostics)

				g.Expect(fileAt(g, p.repo.CheckoutDir, commits[0], file)).To(ContainSubstring("edited-by: alice"))
				_, err := gitRun(p.repo.CheckoutDir, "cat-file", "-e", commits[1]+":"+file)
				g.Expect(err).To(HaveOccurred(), "bob's commit removes the file")
				final := fileAt(g, p.repo.CheckoutDir, "HEAD", file)
				g.Expect(final).To(ContainSubstring("team: recreated"), "Git ends with alice's new object")
				g.Expect(final).NotTo(ContainSubstring("edited-by: alice"), "not the object bob deleted")
			}, time.Minute, 2*time.Second).Should(Succeed())
		})

		// One window per person (docs/design/commit-window-grouping.md): a change key names the window it
		// lands in. Alice's keyless create opens her window, her first keyed write names it, and a write
		// of another key closes it first (ChangeKeyChanged) and opens her next window. The first change
		// commits under the generated message, with its Change trailer and both its writes; her save of
		// the second commits that under its message. Each CommitWindow carries its key in its status and
		// its label, the first one's set after its record was created.
		It("names a person's window with its first key, and starts the next window at another key", func() {
			seed := GinkgoRandomSeed()
			keyA, keyB := fmt.Sprintf("tab-a-%d", seed), fmt.Sprintf("tab-b-%d", seed)
			alice := author{user: "alice"}
			tabA, tabB := newKeyedWriter(alice.user, keyA), newKeyedWriter(alice.user, keyB)
			catalog := fmt.Sprintf("catalog-%d", seed)
			search := fmt.Sprintf("search-%d", seed)
			reviews := fmt.Sprintf("reviews-%d", seed)
			file := func(name string) string {
				return path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
			}
			keyOf := func(g Gomega, record string) string {
				out, err := kubectlRunInNamespace(p.ns, "get", "commitwindow", record, "-o",
					`jsonpath={.status.changeKey} {.metadata.labels.configbutler\.ai/change-key}`)
				g.Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}
			base := pulledHead(p.repo.CheckoutDir)

			By("alice creates the catalog with no key, then the search in tab a: one window, named by tab a")
			alice.create(p.ns, catalog)
			recordA := openWindowRecordFor(p.ns, catalog)
			tabA.create(p.ns, search)
			Eventually(func(g Gomega) {
				g.Expect(keyOf(g, recordA)).To(Equal(keyA+" "+keyA), "the record takes the key, status and label")
			}, time.Minute, time.Second).Should(Succeed())
			expectOpenWindows(p.ns, 1)

			By("tab b creates the reviews: another key closes alice's window first")
			tabB.create(p.ns, reviews)
			expectWindowClosedWith(p.ns, recordA, "ChangeKeyChanged")

			By("alice saves tab b's change under its key")
			const messageB = "feat: add reviews"
			alice.kubectl(p.ns, keyedCommitRequestManifest(p.ns, "save-tab-b", p.gitTarget, messageB, keyB, "8s"),
				"create", "-f", "-")
			shaB := awaitSave(p, "save-tab-b")

			By("tab a's change committed under the generated message, tab b's under alice's")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
				commits := commitsOldestFirst(g, p.repo.CheckoutDir, base)
				g.Expect(commits).To(HaveLen(2), "tab a's window and tab b's save\n%s", diagnostics)
				g.Expect(commits[1]).To(Equal(shaB), "tab a's window closed first\n%s", diagnostics)
				shaA := commits[0]
				g.Expect(changedFiles(g, p.repo.CheckoutDir, shaA)).To(ConsistOf(file(catalog), file(search)),
					"the keyless create is part of the change its window was named for")
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, shaA, "Change")).To(Equal([]string{keyA}))
				g.Expect(commitSubject(g, p.repo.CheckoutDir, shaA)).NotTo(Equal(messageB))
				author{user: alice.user, message: messageB}.expectCommit(g, p.repo.CheckoutDir, shaB, file(reviews))
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, shaB, "Change")).To(Equal([]string{keyB}))
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, shaB, "Audit-ID-Strong")).
					To(HaveEach(HavePrefix("chg-"+keyB+".")), "every write of the change is named by its own ID")
				for _, sha := range []string{shaA, shaB} {
					expectEveryRecordStrong(g, p.repo.CheckoutDir, sha)
				}
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("each change has one CommitWindow, selected by its key")
			Eventually(func(g Gomega) {
				windows, err := kubectlRunInNamespace(p.ns, "get", "commitwindows",
					"-l", "configbutler.ai/change-key="+keyA, "-o",
					"jsonpath={range .items[*]}{.metadata.name} {.status.closeReason} {.status.outcome}{\"\\n\"}{end}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(nonEmptyTrimmedLines(windows)).To(Equal([]string{recordA + " ChangeKeyChanged Committed"}),
					"tab a's one window, labeled after it was created")
			}, time.Minute, 2*time.Second).Should(Succeed())
			Eventually(func(g Gomega) {
				windows, err := kubectlRunInNamespace(p.ns, "get", "commitwindows",
					"-l", "configbutler.ai/change-key="+keyB, "-o",
					"jsonpath={range .items[*]}{.metadata.name} {.status.outcome}{\"\\n\"}{end}")
				g.Expect(err).NotTo(HaveOccurred())
				named, err := kubectlRunInNamespace(p.ns, "get", "commitrequest", "save-tab-b",
					"-o", "jsonpath={.status.commitWindow.name}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(nonEmptyTrimmedLines(windows)).To(Equal([]string{named + " Committed"}),
					"tab b's one window, committed, is the one its save names")
			}, time.Minute, 2*time.Second).Should(Succeed())
		})

		// A keyed change through its whole life: another author's edit splits it (path_conflict), the
		// save of the rest lists the split-off window as an earlier window of the change, and is made
		// while Git refuses pushes, so it waits and publishes once Git is back. Then the key is used
		// again for a new change, whose save lists no earlier window.
		It("splits a keyed change, saves the rest through an outage, and starts the key afresh", func() {
			seed := GinkgoRandomSeed()
			key := fmt.Sprintf("release-%d", seed)
			alice, bob := author{user: "alice"}, author{user: "bob", message: "fix: own the catalog"}
			tab := newKeyedWriter(alice.user, key)
			catalog, search, reviews := fmt.Sprintf("kcatalog-%d", seed), fmt.Sprintf("ksearch-%d", seed),
				fmt.Sprintf("kreviews-%d", seed)
			file := func(name string) string {
				return path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
			}
			base := pulledHead(p.repo.CheckoutDir)

			By("alice starts the change; bob edits its Deployment, which splits it off and commits it")
			tab.create(p.ns, catalog)
			expectOpenWindows(p.ns, 1)
			bob.label(p.ns, catalog, "owner=bob")
			var splitSHA string
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				commits := commitsSince(g, p.repo.CheckoutDir, base)
				g.Expect(commits).To(HaveLen(1), "the split-off window is committed and pushed\n%s",
					recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
				splitSHA = commits[0]
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("alice goes on with the change, and Git starts refusing every push")
			tab.create(p.ns, search)
			expectOpenWindows(p.ns, 2)
			ensurePrometheusClient()
			failedPushes := fmt.Sprintf(
				`sum(gitopsreverser_git_pushes_total{gitbranch_namespace=%q,gitbranch_name=%q,outcome="failed"})`+
					` or vector(0)`, p.ns, gitBranchName(p.gitProvider, "main"))
			failedBefore, err := queryPrometheus(failedPushes)
			Expect(err).NotTo(HaveOccurred())
			_, err = kubectlRunInNamespace(p.ns, "patch", "secret", p.repo.GitSecretHTTP, "--type=merge",
				"-p", `{"stringData":{"password":"refused-during-the-outage"}}`)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _, _ = kubectlRunInNamespace(p.ns, "apply", "-f", p.repo.SecretsYAML) })

			By("alice saves the change; it waits for Git rather than giving up")
			const message = "feat: release the search"
			alice.kubectl(p.ns, keyedCommitRequestManifest(p.ns, "save-release", p.gitTarget, message, key, "8s"),
				"create", "-f", "-")
			Consistently(func(g Gomega) {
				outcome := readCommitRequestOutcome(g, p.ns, "save-release")
				g.Expect(outcome.isTerminal()).To(BeFalse(), "the save ended during the outage: %s", outcome)
			}, 25*time.Second, 3*time.Second).Should(Succeed())
			// The outage is real only once a push has failed: without one, the save may simply not
			// have been pushed yet, and the restore below would prove nothing.
			waitForMetric(failedPushes, func(v float64) bool { return v > failedBefore },
				"a push failed during the outage")

			By("Git takes pushes again, and the save is published")
			_, err = kubectlRunInNamespace(p.ns, "apply", "-f", p.repo.SecretsYAML)
			Expect(err).NotTo(HaveOccurred())
			releaseSHA := awaitSave(p, "save-release")

			By("the save is the rest of the change, and names the split-off window as an earlier one")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				author{user: alice.user, message: message}.expectCommit(g, p.repo.CheckoutDir, releaseSHA, file(search))
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, releaseSHA, "Change")).To(Equal([]string{key}))
				g.Expect(changedFiles(g, p.repo.CheckoutDir, splitSHA)).To(Equal([]string{file(catalog)}))
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, splitSHA, "Change")).To(Equal([]string{key}),
					"the split-off window is the change's too")
				expectEveryRecordStrong(g, p.repo.CheckoutDir, releaseSHA)
			}, time.Minute, 2*time.Second).Should(Succeed())
			Eventually(func(g Gomega) {
				earlier, err := kubectlRunInNamespace(p.ns, "get", "commitrequest", "save-release",
					"-o", "jsonpath={range .status.earlierCommitWindows[*]}{.name}{\"\\n\"}{end}")
				g.Expect(err).NotTo(HaveOccurred())
				names := nonEmptyTrimmedLines(earlier)
				g.Expect(names).To(HaveLen(1), "one earlier window of the change")
				reason, err := kubectlRunInNamespace(p.ns, "get", "commitwindow", names[0],
					"-o", "jsonpath={.status.closeReason} {.status.changeKey}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(reason)).To(Equal("PathConflict " + key))
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("the key is used again: a new change, whose save lists no earlier window")
			tab.create(p.ns, reviews)
			const again = "feat: release the reviews"
			alice.kubectl(p.ns, keyedCommitRequestManifest(p.ns, "save-release-again", p.gitTarget, again, key, "5s"),
				"create", "-f", "-")
			againSHA := awaitSave(p, "save-release-again")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				author{user: alice.user, message: again}.expectCommit(g, p.repo.CheckoutDir, againSHA, file(reviews))
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, againSHA, "Change")).To(Equal([]string{key}))
				earlier, err := kubectlRunInNamespace(p.ns, "get", "commitrequest", "save-release-again",
					"-o", "jsonpath={.status.earlierCommitWindows}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(earlier)).To(BeEmpty())
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("bob saves his edit")
			bob.save(p.ns, "save-own-catalog", p.gitTarget)
			bobSHA := awaitSave(p, "save-own-catalog")
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				bob.expectCommit(g, p.repo.CheckoutDir, bobSHA, file(catalog))
				g.Expect(commitsOldestFirst(g, p.repo.CheckoutDir, base)).To(
					Equal([]string{splitSHA, releaseSHA, againSHA, bobSHA}), "close order\n%s",
					recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
			}, time.Minute, 2*time.Second).Should(Succeed())
		})
	})

// awaitSave waits for the named CommitRequest to be committed and pushed, and returns its commit.
func awaitSave(p windowedDeploymentPipeline, name string) string {
	GinkgoHelper()
	var sha string
	Eventually(func(g Gomega) {
		sha = expectCommitRequestCommitted(g, p.ns, name, recentCommitDiagnostics(p.repo.CheckoutDir, p.basePath))
	}, 2*time.Minute, 2*time.Second).Should(Succeed())
	return sha
}

// expectOpenWindows waits for the branch worker of namespace's GitBranch to report n commit windows
// open at once (git_commit_windows_open, read on a 5s scrape).
func expectOpenWindows(namespace string, n int) {
	GinkgoHelper()
	ensurePrometheusClient()
	waitForMetric(
		fmt.Sprintf(`max(gitopsreverser_git_commit_windows_open{gitbranch_namespace=%q}) or vector(0)`, namespace),
		func(v float64) bool { return v == float64(n) },
		fmt.Sprintf("%d commit windows open side by side", n),
	)
}

// openWindowRecordFor waits for the open CommitWindow that a write of the object name opened, and
// returns the record's name. Unlike the open-windows gauge, it names one window: a scrape can still
// show a window that has closed.
func openWindowRecordFor(namespace, name string) string {
	GinkgoHelper()
	var record string
	Eventually(func(g Gomega) {
		out, err := kubectlRunInNamespace(namespace, "get", "commitwindows", "-o", fmt.Sprintf(
			`jsonpath={range .items[?(@.status.openedBy.name=="%s")]}{.metadata.name} {.status.closeReason}{"\n"}{end}`,
			name))
		g.Expect(err).NotTo(HaveOccurred())
		var open []string
		for _, line := range nonEmptyTrimmedLines(out) {
			if fields := strings.Fields(line); len(fields) == 1 {
				open = append(open, fields[0])
			}
		}
		g.Expect(open).To(HaveLen(1), "one open window opened by %s", name)
		record = open[0]
	}, time.Minute, time.Second).Should(Succeed())
	return record
}

// expectWindowClosedWith waits for the CommitWindow record to report reason as why it closed.
func expectWindowClosedWith(namespace, record, reason string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		out, err := kubectlRunInNamespace(namespace, "get", "commitwindow", record,
			"-o", "jsonpath={.status.closeReason}")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(out)).To(Equal(reason), "why CommitWindow %s closed", record)
	}, time.Minute, time.Second).Should(Succeed())
}

// pulledHead pulls the checkout and returns its HEAD.
func pulledHead(checkoutDir string) string {
	GinkgoHelper()
	var head string
	Eventually(func(g Gomega) {
		pullLatestRepoState(g, checkoutDir)
		head = headOf(g, checkoutDir)
	}, 30*time.Second, 2*time.Second).Should(Succeed())
	return head
}

// author is a person working through kubectl as themselves: every write is impersonated, so the
// audit event names them, and system:masters spares each spec its own RBAC.
type author struct {
	user    string
	message string
}

func (a author) kubectl(namespace, stdin string, args ...string) {
	GinkgoHelper()
	args = append(args, "--as="+a.user, "--as-group=system:masters")
	out, err := kubectlRunWithStdin(namespace, stdin, args...)
	Expect(err).NotTo(HaveOccurred(), "kubectl %v as %s: %s", args, a.user, out)
}

func (a author) create(namespace, name string) {
	GinkgoHelper()
	a.kubectl(namespace, deploymentManifest(namespace, name), "create", "-f", "-")
}

func (a author) label(namespace, name, label string) {
	GinkgoHelper()
	a.kubectl(namespace, "", "label", "deployment", name, label)
}

// save creates the person's CommitRequest. Its window attaches to the window their writes opened
// (attach: CurrentOrNext) and closes it 8s later.
func (a author) save(namespace, name, gitTarget string) {
	GinkgoHelper()
	a.kubectl(namespace, commitRequestManifest(namespace, name, gitTarget, a.message, "8s"), "create", "-f", "-")
}

// expectCommit asserts sha is this person's save: their name and address as the audit event gave
// them, their message verbatim, and exactly the files they wrote.
func (a author) expectCommit(g Gomega, checkoutDir, sha string, files ...string) {
	out, err := gitRun(checkoutDir, "show", "-s", "--format=%an <%ae>%n%B", sha)
	g.Expect(err).NotTo(HaveOccurred())
	authorLine, message, _ := strings.Cut(out, "\n")
	g.Expect(authorLine).To(Equal(fmt.Sprintf("%s <%s@noreply.cluster.local>", a.user, a.user)),
		"commit %s is %s's", sha[:8], a.user)
	g.Expect(messageBeforeTrailers(message)).To(Equal(a.message), "commit %s carries %s's message", sha[:8], a.user)

	want := slices.Sorted(slices.Values(files))
	g.Expect(changedFiles(g, checkoutDir, sha)).To(Equal(want), "commit %s changes only %s's files", sha[:8], a.user)
}

// changedFiles lists the files commit sha changes, sorted.
func changedFiles(g Gomega, checkoutDir, sha string) []string {
	out, err := gitRun(checkoutDir, "show", "--name-only", "--format=", sha)
	g.Expect(err).NotTo(HaveOccurred())
	return slices.Sorted(slices.Values(strings.Fields(out)))
}

// fileAt is the content of file at revision rev.
func fileAt(g Gomega, checkoutDir, rev, file string) string {
	out, err := gitRun(checkoutDir, "show", rev+":"+file)
	g.Expect(err).NotTo(HaveOccurred(), "%s at %s", file, rev)
	return out
}

// headOf is the checkout's HEAD.
func headOf(g Gomega, checkoutDir string) string {
	out, err := gitRun(checkoutDir, "rev-parse", "HEAD")
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// commitsSince lists the commits on HEAD after base.
func commitsSince(g Gomega, checkoutDir, base string) []string {
	out, err := gitRun(checkoutDir, "rev-list", base+"..HEAD")
	g.Expect(err).NotTo(HaveOccurred())
	return strings.Fields(out)
}

// commitsOldestFirst lists the commits on HEAD after base, in the order they landed.
func commitsOldestFirst(g Gomega, checkoutDir, base string) []string {
	out, err := gitRun(checkoutDir, "rev-list", "--reverse", base+"..HEAD")
	g.Expect(err).NotTo(HaveOccurred())
	return strings.Fields(out)
}
