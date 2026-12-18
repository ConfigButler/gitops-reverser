// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
)

// savedColor finds the color in a file of the ConfigMap that was pushed.
var savedColor = regexp.MustCompile(`(?m)^  color: (\S+)$`)

// folder-apply (cmd/folder-apply), deployed beside the operator where --folder-apply-url names it, applying
// the folder of a GitTarget that mirrors through the install's KubeProvider, whose audit route the cluster's API
// server posts to. The FolderApplyClaim presents GitOps Reverser's ServiceAccount token, which the applier
// checks with a TokenReview and a SubjectAccessReview. The applier lists every write an apply made, and that
// list tells its writes from edits. Audit names who made an edit:
//
//   - a commit pushed to Git is applied, and the object the applier creates is not taken for an
//     object created through the API (which would ask for one more apply, to adopt it);
//   - an edit made through the API is mirrored to Git, as a commit by the person who made it;
//   - a save keeps its own commit message while a colleague creates an object in the folder, and that object is
//     adopted;
//   - edits made while pushes are applied, also a field taken away, are never written over, not even for a moment, and
//     each reaches Git under the name of the person who made it, with no repair;
//   - a commit the API server refuses fails the apply and says why, writes nothing of it, and the next good commit is
//     applied;
//   - a push and an edit of one container, made at the same time, are both kept;
//   - a push and an edit that the API server refuses together are never together in Git: the push is taken back, and the
//     edit follows;
//   - an object whose file leaves Git leaves the cluster, also one created through the API;
//   - a folder somebody removes from Git is made again from what the cluster runs, and nothing is deleted; one whose
//     objects leave Git has them deleted, and only its README.md stays;
//   - an encrypted Secret fails the apply without a key, and is applied with one; its write does not come back to
//     Git, and an edit of it is committed encrypted; in that namespace-free folder, a new Secret's file is named by
//     its name alone;
//   - a ConfigMap generated from a plain file is applied, and an edit of it lands in that file;
//   - on a cluster whose audit events do not arrive, nothing is applied, and the GitTarget says why.
//
// It is also the demo of folder-apply (docs/future/folder-apply-plan.md, "Seeing it work"): it prints what Git and
// the cluster hold after each step.
var _ = Describe("Manager folder-apply", Label("manager", "folder-apply", "audit-consumer"), Ordered, func() {
	const (
		providerName = "folder-apply-git"
		destName     = "folder-apply-dest"
		ruleName     = "folder-apply-rule"
		claimName    = "folder-apply-claim"
		applierName  = "web"
		gitPath      = "apps/folder-apply"
		pushedName   = "folder-apply-pushed"
	)
	var (
		testNs string
		repo   *RepoArtifacts
	)

	color := func(g Gomega) string {
		out, err := kubectlRunInNamespace(testNs, "get", "configmap", pushedName, "--ignore-not-found",
			"-o", "jsonpath={.data.color}")
		g.Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	inGit := func(g Gomega, path string) string {
		g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
		out, err := gitRun(repo.CheckoutDir, "show", "origin/main:"+path)
		g.Expect(err).NotTo(HaveOccurred(), out)
		return out
	}
	// applied waits until a commit that holds pushed is applied. The edits that waited for it can be in Git since.
	applied := func(pushed string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, pushed, op.Commit)).To(BeTrue())
		}, 3*time.Minute, time.Second).Should(Succeed())
	}
	// show prints what Git and the cluster hold of the ConfigMap that was pushed, and the last commits and apply.
	show := func() {
		GinkgoHelper()
		_ = runGitIn(repo.CheckoutDir, "fetch", "origin", "main")
		gitColor, _ := gitRun(repo.CheckoutDir, "grep", "-h", "color:", "origin/main", "--", gitPath+"/pushed.yaml")
		commits, _ := gitRun(repo.CheckoutDir, "log", "-3", "--format=%h %an: %s", "origin/main")
		op := readClaimOperation(Default, testNs, folderApplyClaimResource, claimName)
		GinkgoWriter.Printf(
			"\n  Git:        %s\n  cluster:    color: %s\n  last apply: %s of %.7s %s\n  commits:\n    %s\n\n",
			strings.TrimSpace(gitColor),
			color(Default),
			op.Reason,
			op.Commit,
			op.Phase,
			strings.ReplaceAll(strings.TrimSpace(commits), "\n", "\n    "),
		)
	}

	liveField := func(g Gomega, resource, name, jsonPath string) string {
		out, err := kubectlRunInNamespace(
			testNs,
			"get",
			resource,
			name,
			"--ignore-not-found",
			"-o",
			"jsonpath="+jsonPath,
		)
		g.Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	// grantees are the people alice gives access to, one after the other, in the data of the ConfigMap that was
	// pushed; colleague(i) is the ConfigMap bob creates in the folder while she saves the i-th.
	grantees := []string{"erin", "frank", "grace"}
	colleague := func(i int) string { return fmt.Sprintf("folder-apply-colleague-%d", i) }

	// Everyone edits as somebody, so the audit facts have a person to name.
	alice, bob := author{user: "alice"}, author{user: "bob"}
	edit := func(color string) {
		GinkgoHelper()
		alice.kubectl(testNs, "", "patch", "configmap", pushedName, "--type=merge", "-p",
			fmt.Sprintf(`{"data":{"color":%q}}`, color))
	}
	// lastAuthor is who wrote the last commit that changed path.
	lastAuthor := func(g Gomega, path string) string {
		out, err := gitRun(repo.CheckoutDir, "log", "-1", "--format=%an", "origin/main", "--", path)
		g.Expect(err).NotTo(HaveOccurred(), out)
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		if configuredAuthorModeEnabled() {
			Skip("watch-first configured-author mode has no audit facts, which applying back requires")
		}
		testNs = testNamespaceFor("manager-folder-apply")
		_, _ = kubectlRun("create", "namespace", testNs)

		By("setting up the Gitea repo, its credentials and the GitProvider")
		repo = SetupRepo(resolveE2EContext(), testNs, fmt.Sprintf("e2e-folder-apply-%d", GinkgoRandomSeed()))
		_, err := kubectlRunInNamespace(testNs, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to test namespace")
		applySOPSAgeKeyToNamespace(testNs)
		createGitProviderWithURLInNamespace(providerName, testNs, repo.GitSecretHTTP, repo.RepoURLHTTP)
		verifyResourceStatus("gitprovider", providerName, testNs, "True", "Succeeded", "")
		configureRepoOriginWithCredentials(repo, testNs)

		By("the cluster's audit facts arrive")
		verifyResourceCondition("kubeprovider", e2eKubeProviderName, resolveE2ENamespace(),
			"AuditFactsReceived", "True", "", "")

		By("running folder-apply, and the FolderApplier object of the GitTarget's folder")
		deployFolderApply(testNs)
		applyFolderApplier(testNs, applierName, repo.RepoURLHTTP, gitPath)
		verifyResourceCondition("folderapplier", applierName, testNs, "Ready", "True", "Serving", "")
	})

	AfterAll(func() {
		if configuredAuthorModeEnabled() {
			return
		}
		cleanupWatchRule(ruleName, testNs)
		cleanupGitTarget(destName, testNs)
		cleanupNamespacedResource(testNs, folderApplyClaimResource, claimName)
		cleanupNamespacedResource(testNs, "folderapplier", applierName)
		deleteGitProvider(testNs, providerName)
		removeFolderApply(testNs)
		cleanupNamespace(testNs)
	})

	It("applies the tip when a GitTarget first names its claim", func() {
		By("mirroring a first API edit")
		Expect(applyGitTargetForKubeProvider(testNs, destName, providerName, gitPath, resolveE2ENamespace(),
			e2eKubeProviderName)).Error().NotTo(HaveOccurred(), "failed to apply the GitTarget")
		Expect(applyFromTemplate("test/e2e/templates/manager/watchrule-resources.tmpl", struct {
			Name, Namespace, DestinationName, Resources string
		}{Name: ruleName, Namespace: testNs, DestinationName: destName, Resources: `"configmaps"`},
			testNs)).To(Succeed(), "failed to apply the WatchRule")
		applyConfigMap(testNs, "folder-apply-first-edit")
		Eventually(func(g Gomega) {
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(gitShowFiles(repo.CheckoutDir)).To(ContainSubstring("folder-apply-first-edit"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("creating a FolderApplyClaim no GitTarget names: it is Ready, and asks nothing")
		createFolderApplyClaim(testNs, claimName, applierName, resolveE2ENamespace(), e2eKubeProviderName)
		verifyResourceCondition(folderApplyClaimResource, claimName, testNs, "Ready", "True", "NotReferenced", "")
		Expect(readFolderApplierOperation(Default, testNs)).To(Equal("||"), "no run was asked for")

		By("naming it from the GitTarget: Configured from what the applier answers")
		nameApplierClaim(testNs, destName, "FolderApplyClaim", claimName, "")
		verifyResourceCondition(folderApplyClaimResource, claimName, testNs, "Configured", "True", "Succeeded",
			"applies folder "+gitPath)
		verifyResourceCondition("gittarget", destName, testNs, "ApplierClaimReady", "True", "", "")

		By("the converge applies the tip, and the FolderApplier records the run it made")
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Reason).To(Equal("CatchUp"))
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(op.Commit).To(Equal(remoteHead(g, repo.CheckoutDir)))
			applied := readFolderApplierOperation(g, testNs)
			g.Expect(applied).To(Equal(fmt.Sprintf("%s|%s|Succeeded", op.Token, op.Commit)))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
	})

	It("applies a commit pushed to Git, and does not take the object it creates for an edit", func() {
		By("pushing a ConfigMap to the folder from outside, then an API edit that finds the push")
		pushed := pushFileFromOutside(repo, gitPath+"/pushed.yaml", fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: %s
data:
  color: green
`, pushedName, testNs), "e2e: another writer adds a ConfigMap to the folder")
		applyConfigMap(testNs, "folder-apply-second-edit")

		// The push is applied first, then the edit goes to Git, and a second run adopts the object that the edit made. The
		// first run is over in a second, so the claim shows the second one.
		var applied claimOperation
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Reason).To(Equal("CatchUp"))
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, pushed, op.Commit)).To(BeTrue(),
				"the request names a commit that holds the push")
			files, err := gitRun(repo.CheckoutDir, "grep", "-l", "folder-apply-second-edit", op.Commit)
			g.Expect(err).NotTo(HaveOccurred(), files)
			g.Expect(files).NotTo(BeEmpty(), "and the object that the edit made")
			color, err := kubectlRunInNamespace(testNs, "get", "configmap", pushedName, "-o", "jsonpath={.data.color}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(color)).To(Equal("green"))
			applied = op
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("the ConfigMap the FolderApplier created is its own write: no other apply to adopt it follows")
		Consistently(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Token).To(Equal(applied.Token), "an object taken for an API create asks for a CatchUp")
		}, 30*time.Second, 3*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			inventory, err := kubectlRunInNamespace(testNs, "get", "folderapplier", applierName, "-o",
				`jsonpath={.status.inventory[?(@.name=="`+pushedName+`")].uid}`)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(inventory)).NotTo(BeEmpty(), "the inventory holds its uid")
		}, time.Minute, 2*time.Second).Should(Succeed())

		By("the object names the FolderApplier that applies it")
		owner, err := kubectlRunInNamespace(testNs, "get", "configmap", pushedName, "-o",
			`jsonpath={.metadata.annotations.configbutler\.ai/folder-applier}`)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(owner)).To(Equal(testNs + "/" + applierName))
		show()
	})

	It("mirrors an edit made through the API to the object it applied, by the person who made it", func() {
		edit("blue")
		Eventually(func(g Gomega) {
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			out, err := gitRun(repo.CheckoutDir, "show", "origin/main:"+gitPath+"/pushed.yaml")
			g.Expect(err).NotTo(HaveOccurred(), out)
			g.Expect(out).To(ContainSubstring("color: blue"))
			g.Expect(out).NotTo(ContainSubstring("configbutler.ai/folder-applier"), "the owner's mark stays out of Git")
			g.Expect(lastAuthor(g, gitPath+"/pushed.yaml")).To(Equal(alice.user))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		show()
	})

	// An editor writes a change under its change key and files the save right after, and a colleague creates an object
	// in the same folder meanwhile, and saves it: an apply comes due to adopt that object, and must leave the window of
	// the change open for its save. The colleague's create lands 0 to 600 ms after the write: the delays under which a
	// save lost its message when an apply closed its window first. In the last round the save waits until that apply
	// ran. The GitTarget's windows wait 30 s for a save here, longer than an adopt takes.
	It("keeps a save's message while a colleague creates an object in the folder, and adopts that object", func() {
		windowsWaitFor := func(idle string) {
			_, err := kubectlRunInNamespace(testNs, "patch", "gittarget", destName, "--type=merge", "-p",
				fmt.Sprintf(`{"spec":{"commit":{"window":{"idleTimeout":%q}}}}`, idle))
			Expect(err).NotTo(HaveOccurred())
		}
		windowsWaitFor("30s")
		DeferCleanup(windowsWaitFor, "0s")
		adopted := func(g Gomega, name string) {
			g.Expect(liveField(g, "configmap", name, `{.metadata.annotations.configbutler\.ai/folder-applier}`)).
				To(Equal(testNs+"/"+applierName), "%s names the FolderApplier", name)
		}

		delays := []time.Duration{0, 300 * time.Millisecond, 600 * time.Millisecond}
		for i, delay := range delays {
			grantee := grantees[i]
			key := fmt.Sprintf("grant-%s-%d", grantee, GinkgoRandomSeed())
			saved := author{user: alice.user, message: "feat: give " + grantee + " access"}
			By(fmt.Sprintf("alice gives %s access, and bob creates and saves a ConfigMap %v after her write",
				grantee, delay))
			newKeyedWriter(alice.user, key).patchConfigMap(testNs, pushedName,
				fmt.Sprintf(`{"data":{"grant":%q}}`, grantee))
			time.Sleep(delay) // when the colleague's create lands is what this shows
			bob.kubectl(testNs, "", "create", "configmap", colleague(i), "--from-literal=a=1")
			bob.kubectl(testNs, commitRequestManifest(testNs, "save-"+colleague(i), destName, "feat: add "+colleague(i),
				"4s"), "create", "-f", "-")
			if i == len(delays)-1 {
				By("bob's ConfigMap is adopted before alice saves: an apply runs while her change waits for its save")
				Eventually(func(g Gomega) { adopted(g, colleague(i)) }, 25*time.Second, time.Second).Should(Succeed())
			}
			By("alice saves her change, and the commit carries her message")
			saved.kubectl(testNs, keyedCommitRequestManifest(testNs, "save-"+key, destName, saved.message, key, "4s"),
				"create", "-f", "-")
			Eventually(func(g Gomega) {
				sha := expectCommitRequestCommitted(g, testNs, "save-"+key, "")
				g.Expect(inGit(g, gitPath+"/pushed.yaml")).To(ContainSubstring("grant: " + grantee))
				saved.expectCommit(g, repo.CheckoutDir, sha, gitPath+"/pushed.yaml")
			}, time.Minute, time.Second).Should(Succeed())
		}

		By("each ConfigMap bob created is adopted: it names the FolderApplier")
		Eventually(func(g Gomega) {
			for i := range delays {
				adopted(g, colleague(i))
			}
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
	})

	// The folder-apply of this suite sends few requests a second, so a commit with many objects is applied slowly. They
	// are ServiceAccounts, which are applied before the ConfigMap that is edited. The first commit changes that ConfigMap
	// too: an apply writes no object its commit leaves as it is. Each save writes the whole object back, as an editor
	// does: had an apply written over one save, the next would carry the older values back, under its own author.
	It("never writes over edits made while pushes are applied, not even for a moment, and Git gets each one", func() {
		const file = gitPath + "/pushed.yaml"
		accounts := func(labels string) string {
			var many []string
			for i := range 100 {
				many = append(many, fmt.Sprintf(
					"apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: many-%03d\n  namespace: %s\n%s",
					i, testNs, labels))
			}
			return strings.Join(many, "---\n")
		}
		// appliedHolds reports whether the last apply succeeded, of a commit that holds commit.
		appliedHolds := func(commit string) bool {
			op := readClaimOperation(Default, testNs, folderApplyClaimResource, claimName)
			Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			return op.Phase == "Succeeded" && isAncestor(repo.CheckoutDir, commit, op.Commit)
		}
		// Save i is alice's when i is odd, bob's when even. It reads the ConfigMap, sets its color, takes the grant
		// away, and writes it back.
		savers := []author{bob, alice}
		save := func(i int) {
			GinkgoHelper()
			clients := impersonatedClients(savers[i%2].user)
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				object, err := clients.CoreV1().ConfigMaps(testNs).Get(context.Background(), pushedName,
					metav1.GetOptions{})
				if err != nil {
					return err
				}
				object.Data["color"] = fmt.Sprintf("save-%d", i)
				delete(object.Data, "grant")
				_, err = clients.CoreV1().ConfigMaps(testNs).Update(context.Background(), object,
					metav1.UpdateOptions{})
				return err
			})).To(Succeed(), "save %d", i)
		}

		By("pushing a commit that changes the ConfigMap, and adds many more objects")
		pushed := pushFilesFromOutside(repo, map[string]string{
			gitPath + "/many.yaml": accounts(""),
			file: fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\n"+
				"data:\n  color: yellow\n  grant: %s\n", pushedName, testNs, grantees[len(grantees)-1]),
		}, "e2e: another writer changes the ConfigMap and adds many objects")
		applyConfigMap(testNs, "folder-apply-third-edit")

		seen := watchField(testNs, "configmap", pushedName, "{.data.color}/{.data.grant}")
		applies := watchField(testNs, folderApplyClaimResource, claimName,
			"{.status.operation.reason}/{.status.repairPending}")
		By("alice takes the grant away while that commit is applied")
		Eventually(func(g Gomega) {
			parts := strings.Split(readFolderApplierOperation(g, testNs), "|")
			g.Expect(parts[2]).To(Equal("Running"))
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, pushed, parts[1])).To(BeTrue(), "the apply of the commit pushed")
		}, 3*time.Minute, 200*time.Millisecond).Should(Succeed())
		save(1)
		Expect(readFolderApplierOperation(Default, testNs)).To(HaveSuffix("|Running"),
			"the edit was made during the apply")

		By("bob and alice go on saving it, one save a second, while another push is found and applied")
		var second string
		last := 1
		for second == "" || !appliedHolds(second) {
			Expect(last).To(BeNumerically("<", 90), "the second push is applied while people keep saving")
			time.Sleep(time.Second) // a person who keeps saving: the pace is what this shows
			last++
			save(last)
			if second == "" {
				second = pushFilesFromOutside(repo, map[string]string{gitPath + "/many.yaml": accounts(
					"  labels: {wave: two}\n")}, "e2e: another writer labels the many objects")
			}
		}
		GinkgoWriter.Printf("\n  %d saves, until the second push was applied\n\n", last)

		By("Git gets every save, under the name of the person who made it, and the grant never again")
		lastSave := fmt.Sprintf("save-%d", last)
		Eventually(func(g Gomega) {
			g.Expect(inGit(g, file)).To(And(ContainSubstring("color: "+lastSave), Not(ContainSubstring("grant:"))))
			g.Expect(lastAuthor(g, file)).To(Equal(savers[last%2].user))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
		commits, err := gitRun(repo.CheckoutDir, "log", "--format=%H %an", pushed+"..origin/main", "--", file)
		Expect(err).NotTo(HaveOccurred(), commits)
		var savedBy []string
		for _, line := range strings.Split(strings.TrimSpace(commits), "\n") {
			commit, who, _ := strings.Cut(line, " ")
			content, err := gitRun(repo.CheckoutDir, "show", commit+":"+file)
			Expect(err).NotTo(HaveOccurred(), content)
			Expect(content).NotTo(ContainSubstring("grant:"), "commit %s gives the grant back", commit)
			if color := savedColor.FindStringSubmatch(content); color != nil {
				savedBy = append(savedBy, color[1]+" by "+who)
			}
		}
		for i := 1; i <= last; i++ {
			Expect(savedBy).To(ContainElement(fmt.Sprintf("save-%d by %s", i, savers[i%2].user)))
		}
		Consistently(func(g Gomega) {
			g.Expect(inGit(g, file)).To(ContainSubstring("color: " + lastSave))
			g.Expect(liveField(g, "configmap", pushedName, "{.data.color}/{.data.grant}")).To(Equal(lastSave + "/"))
		}, 10*time.Second, 2*time.Second).Should(Succeed())

		By("nobody saw an older save after a newer one, nor the grant once taken away, and nothing was repaired")
		values, newest := seen(), 0
		for _, value := range values {
			color, grant, _ := strings.Cut(value, "/")
			var n int
			if _, err := fmt.Sscanf(color, "save-%d", &n); err != nil {
				Expect(newest).To(BeZero(), "%s came back after a save: %v", value, values)
				continue
			}
			Expect(n).To(BeNumerically(">=", newest), "an older save came back: %v", values)
			Expect(grant).To(BeEmpty(), "the grant came back: %v", values)
			newest = n
		}
		Expect(newest).To(Equal(last), "the watch saw the last save: %v", values)
		operations := applies()
		for _, value := range operations {
			Expect(value).NotTo(Or(HavePrefix("Repair/"), HaveSuffix("/true")), "the applies were %v", operations)
		}
		show()
	})

	// The next good commit is compared with the commit applied last, not with the one that was refused: an edit made in
	// between is not written over.
	It("says why a commit is refused, and applies the next good one", func() {
		const beside = "folder-apply-beside-refused"
		written := func(g Gomega) string {
			out, err := kubectlRunInNamespace(testNs, "get", "configmap", beside, "--ignore-not-found", "-o", "name")
			g.Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		By("pushing a ConfigMap the API server refuses, beside a good one")
		pushFilesFromOutside(repo, map[string]string{
			gitPath + "/refused.yaml": fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: folder-apply-refused
  namespace: %s
data:
  "no such key!": x
`, testNs),
			gitPath + "/beside.yaml": fmt.Sprintf(
				"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\n", beside, testNs),
		}, "e2e: another writer adds what cannot be applied")
		applyConfigMap(testNs, "folder-apply-fourth-edit")
		Eventually(func(g Gomega) {
			g.Expect(readClaimOperation(g, testNs, folderApplyClaimResource, claimName).Phase).To(Equal("Failed"))
			why, err := kubectlRunInNamespace(testNs, "get", folderApplyClaimResource, claimName, "-o",
				"jsonpath={.status.operation.message}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(why).To(ContainSubstring("folder-apply-refused"))
			GinkgoWriter.Printf("\n  the claim says: %s\n\n", why)
			cause, err := kubectlRunInNamespace(testNs, "get", "folderapplier", applierName, "-o",
				"jsonpath={.status.operation.cause}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(cause)).To(Equal("WriteRefused"))
		}, 3*time.Minute, time.Second).Should(Succeed())
		Expect(written(Default)).To(BeEmpty(), "the good one is not written without the other")

		By("alice takes a value away from an object of the folder while the commit cannot be applied")
		alice.kubectl(testNs, "", "patch", "configmap", pushedName, "--type=merge", "-p", `{"data":{"color":null}}`)

		By("pushing a commit without it: it is applied, and alice's edit stays, in the cluster and in Git")
		pushed := pushFilesFromOutside(repo, map[string]string{gitPath + "/refused.yaml": ""}, "e2e: take it back")
		applyConfigMap(testNs, "folder-apply-fifth-edit")
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, pushed, op.Commit)).To(BeTrue())
			g.Expect(written(g)).NotTo(BeEmpty())
			g.Expect(inGit(g, gitPath+"/pushed.yaml")).NotTo(ContainSubstring("color:"))
		}, 5*time.Minute, 2*time.Second).Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(liveField(g, "configmap", pushedName, "{.metadata.name}")).To(Equal(pushedName))
			g.Expect(color(g)).To(BeEmpty(), "the commit that was refused is not what the good one is compared with")
			g.Expect(inGit(g, gitPath+"/pushed.yaml")).NotTo(ContainSubstring("color:"))
		}, 6*time.Second, time.Second).Should(Succeed())
		show()
	})

	// No push notice reaches GitOps Reverser in this suite, so it finds a push when its own is rejected: the edit is made,
	// and committed, before anybody knows of the push.
	//
	// appliedAll waits until the cluster runs the tip of the branch.
	appliedAll := func() {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(op.Commit).To(Equal(remoteHead(g, repo.CheckoutDir)))
		}, 3*time.Minute, time.Second).Should(Succeed())
	}
	pushesTakenBack := func() float64 {
		GinkgoHelper()
		value, err := queryPrometheus(fmt.Sprintf(
			`sum(gitopsreverser_apply_push_dropped_total{gitbranch_namespace=%q,what="refused"})`, testNs))
		Expect(err).NotTo(HaveOccurred())
		return value
	}

	It("keeps a push and an edit of one container", func() {
		const name, file = "merged", gitPath + "/merged.yaml"
		deployment := func(image, level string) string {
			return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: %s
spec:
  # Nothing has to run for this.
  replicas: 0
  selector:
    matchLabels:
      app: merged
  template:
    metadata:
      labels:
        app: merged
    spec:
      containers:
        - name: app
          image: %s
          ports:
            - containerPort: 80
            - containerPort: 80
              protocol: UDP
          env:
            - name: LEVEL
              value: %s
`, name, testNs, image, level)
		}
		By("mirroring Deployments and HorizontalPodAutoscalers too")
		_, err := kubectlRunInNamespace(testNs, "patch", "watchrule", ruleName, "--type=json", "-p",
			`[{"op":"add","path":"/spec/rules/-","value":{"apiGroups":["apps"],"resources":["deployments"]}},`+
				`{"op":"add","path":"/spec/rules/-","value":{"apiGroups":["autoscaling"],"resources":["horizontalpodautoscalers"]}}]`)
		Expect(err).NotTo(HaveOccurred())
		waitForStreamsRunning(destName, testNs)

		By("pushing a Deployment, which is applied")
		pushFileFromOutside(repo, file, deployment("merged:1", "info"), "e2e: another writer adds a Deployment")
		applyConfigMap(testNs, "folder-apply-before-merge")
		Eventually(func(g Gomega) {
			g.Expect(liveField(g, "deployment", name, "{.spec.template.spec.containers[0].image}")).
				To(Equal("merged:1"))
		}, 3*time.Minute, time.Second).Should(Succeed())
		appliedAll()

		By("pushing another image, and then changing an environment variable of the container through the API")
		pushed := pushFileFromOutside(repo, file, deployment("merged:2", "info"), "e2e: another writer sets the image")
		alice.kubectl(testNs, "", "patch", "deployment", name, "--type=strategic", "-p",
			`{"spec":{"template":{"spec":{"containers":[{"name":"app","env":[{"name":"LEVEL","value":"debug"}]}]}}}}`)

		By("Git holds both, with nothing else changed, and alice's commit is of her change alone")
		Eventually(func(g Gomega) {
			g.Expect(inGit(g, file)).To(Equal(deployment("merged:2", "debug")))
		}, 2*time.Minute, time.Second).Should(Succeed())
		Expect(lastAuthor(Default, file)).To(Equal(alice.user))
		diff, err := gitRun(
			repo.CheckoutDir,
			"log",
			"-1",
			"--format=",
			"--patch",
			"--unified=0",
			"origin/main",
			"--",
			file,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(diff).To(ContainSubstring("+              value: debug"))
		Expect(diff).NotTo(ContainSubstring("image:"))

		By("the cluster has both as well")
		applied(pushed)
		Expect(liveField(Default, "deployment", name, "{.spec.template.spec.containers[0].image}|"+
			"{.spec.template.spec.containers[0].env[0].value}")).To(Equal("merged:2|debug"))
		Expect(inGit(Default, file)).To(Equal(deployment("merged:2", "debug")))
	})

	It("takes a push back that the API server refuses together with an edit, and never has the two in Git", func() {
		const name, file = "unfit", gitPath + "/unfit.yaml"
		scaler := func(lowest, highest int) string {
			return fmt.Sprintf(`apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: %s
  namespace: %s
spec:
  scaleTargetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: merged
  minReplicas: %d
  maxReplicas: %d
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 80
`, name, testNs, lowest, highest)
		}
		limits := func(g Gomega) string {
			return liveField(g, "horizontalpodautoscaler", name, "{.spec.minReplicas}/{.spec.maxReplicas}")
		}
		ensurePrometheusClient()
		pushFileFromOutside(repo, file, scaler(1, 10), "e2e: another writer adds an autoscaler")
		applyConfigMap(testNs, "folder-apply-before-unfit")
		Eventually(limits, 3*time.Minute, time.Second).Should(Equal("1/10"))
		appliedAll()
		refused := pushesTakenBack()

		By("pushing a minimum of 5, and then setting a maximum of 3 through the API")
		pushFileFromOutside(repo, file, scaler(5, 10), "e2e: another writer sets the minimum")
		alice.kubectl(testNs, "", "patch", "horizontalpodautoscaler", name, "--type=merge", "-p",
			`{"spec":{"maxReplicas":3}}`)

		By("the API server refuses 5 and 3 together, so the push is taken back, and alice's edit follows")
		Eventually(func(g Gomega) {
			content := inGit(g, file)
			g.Expect(content).To(ContainSubstring("minReplicas: 1"))
			g.Expect(content).To(ContainSubstring("maxReplicas: 3"))
		}, 3*time.Minute, time.Second).Should(Succeed())
		Expect(lastAuthor(Default, file)).To(Equal(alice.user))
		message, err := gitRun(repo.CheckoutDir, "log", "-1", "--skip=1", "--format=%B", "origin/main", "--", file)
		Expect(err).NotTo(HaveOccurred())
		Expect(
			message,
		).To(HavePrefix("Take back the push to autoscaling/v2/HorizontalPodAutoscaler/" + testNs + "/" + name))
		Expect(message).To(ContainSubstring("spec.minReplicas"))

		By("no commit has the two together")
		commits, err := gitRun(repo.CheckoutDir, "log", "--format=%H", "origin/main", "--", file)
		Expect(err).NotTo(HaveOccurred())
		for _, commit := range strings.Fields(commits) {
			content, err := gitRun(repo.CheckoutDir, "show", commit+":"+file)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Contains(content, "minReplicas: 5") && strings.Contains(content, "maxReplicas: 3")).
				To(BeFalse(), "commit %s:\n%s", commit, content)
		}

		By("the folder applies again, with nobody doing anything")
		appliedAll()
		Expect(limits(Default)).To(Equal("1/3"))
		waitForMetric(fmt.Sprintf(
			`sum(gitopsreverser_apply_push_dropped_total{gitbranch_namespace=%q,what="refused"})`, testNs),
			func(v float64) bool { return v > refused }, "the push that was taken back is counted")
	})

	// Besides the ConfigMap that was pushed, the ConfigMaps bob created with kubectl, which their adopt made the
	// FolderApplier's own.
	It("deletes an object whose file leaves Git, also one created through the API", func() {
		removed := map[string]string{gitPath + "/pushed.yaml": ""}
		names := []string{pushedName}
		Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
		for i := range grantees {
			out, err := gitRun(repo.CheckoutDir, "grep", "-l", "-E", "^  name: "+colleague(i)+"$", "origin/main", "--",
				gitPath)
			Expect(err).NotTo(HaveOccurred(), out)
			Expect(strings.Fields(out)).To(HaveLen(1), "the file of %s", colleague(i))
			removed[strings.TrimPrefix(strings.TrimSpace(out), "origin/main:")] = ""
			names = append(names, colleague(i))
		}
		pushFilesFromOutside(repo, removed, "e2e: another writer removes them")
		applyConfigMap(testNs, "folder-apply-sixth-edit")
		Eventually(func(g Gomega) {
			for _, name := range names {
				g.Expect(liveField(g, "configmap", name, "{.metadata.name}")).To(BeEmpty(), name)
			}
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			files := gitShowFiles(repo.CheckoutDir)
			for path := range removed {
				g.Expect(files).NotTo(ContainSubstring(path), "it is not written back")
			}
		}, 10*time.Second, 2*time.Second).Should(Succeed())
		show()
	})

	// A folder of its own, of ServiceAccounts, which nothing else of this spec mirrors. GitOps Reverser owns the folder: it
	// is there as long as its GitTarget is.
	It("makes a folder again that is removed from Git, and deletes the objects of one that is emptied", func() {
		const (
			gone     = "folder-apply-gone"
			gonePath = "apps/folder-apply-gone"
		)
		accounts := func(g Gomega) []string {
			out, err := kubectlRunInNamespace(testNs, "get", "serviceaccount", "-l", "demo="+gone, "-o",
				"jsonpath={.items[*].metadata.name}")
			g.Expect(err).NotTo(HaveOccurred())
			return strings.Fields(out)
		}
		account := func(name string) string {
			return fmt.Sprintf("apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: %s\n  namespace: %s\n"+
				"  labels: {demo: %s}\n", name, testNs, gone)
		}

		By("applying a folder of two objects")
		applyFolderApplier(testNs, gone, repo.RepoURLHTTP, gonePath)
		createFolderApplyClaim(testNs, gone, gone, resolveE2ENamespace(), e2eKubeProviderName)
		pushFilesFromOutside(repo, map[string]string{
			gonePath + "/one.yaml": account("gone-one"), gonePath + "/two.yaml": account("gone-two"),
		}, "e2e: another writer adds a folder")
		createGitTarget(gone, testNs, providerName, gonePath, "main")
		DeferCleanup(func() {
			cleanupWatchRule(gone, testNs)
			cleanupGitTarget(gone, testNs)
			cleanupNamespacedResource(testNs, folderApplyClaimResource, gone)
			cleanupNamespacedResource(testNs, "folderapplier", gone)
		})
		_, err := kubectlRunWithStdin(testNs, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  gitTargetRef:
    name: %[1]s
  rules:
    - resources: [serviceaccounts]
      objectSelector:
        matchLabels:
          demo: %[1]s
`, gone, testNs), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred())
		nameApplierClaim(testNs, gone, "FolderApplyClaim", gone, "")
		Eventually(func(g Gomega) {
			g.Expect(accounts(g)).To(ConsistOf("gone-one", "gone-two"))
			g.Expect(readClaimOperation(g, testNs, folderApplyClaimResource, gone).Phase).To(Equal("Succeeded"))
		}, 3*time.Minute, time.Second).Should(Succeed())

		manifests := func(g Gomega) []string {
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			tree, err := gitRun(repo.CheckoutDir, "ls-tree", "-r", "--name-only", "origin/main", "--", gonePath)
			g.Expect(err).NotTo(HaveOccurred())
			return slices.DeleteFunc(strings.Fields(tree), func(path string) bool {
				return !strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".sops.yaml")
			})
		}
		remove := func(paths []string, message string) string {
			files := map[string]string{}
			for _, path := range paths {
				files[path] = ""
			}
			return pushFilesFromOutside(repo, files, message)
		}

		By("removing the whole folder from Git: it is made again, and nothing is deleted")
		uids := func(g Gomega) string {
			out, err := kubectlRunInNamespace(testNs, "get", "serviceaccount", "-l", "demo="+gone, "-o",
				"jsonpath={.items[*].metadata.uid}")
			g.Expect(err).NotTo(HaveOccurred())
			return out
		}
		before := uids(Default)
		removed := remove(append(manifests(Default), gonePath+"/README.md", gonePath+"/.sops.yaml"),
			"e2e: another writer removes the folder")
		applyConfigMap(testNs, "folder-apply-tenth-edit")
		Eventually(func(g Gomega) {
			g.Expect(manifests(g)).To(HaveLen(2))
			op := readClaimOperation(g, testNs, folderApplyClaimResource, gone)
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(isAncestor(repo.CheckoutDir, removed, op.Commit)).To(BeTrue())
		}, 4*time.Minute, 2*time.Second).Should(Succeed())
		Expect(uids(Default)).To(Equal(before), "the same two objects")

		By("removing its objects from Git: both are deleted, and the folder stays")
		emptied := remove(manifests(Default), "e2e: another writer empties the folder")
		applyConfigMap(testNs, "folder-apply-eleventh-edit")
		Eventually(func(g Gomega) {
			g.Expect(accounts(g)).To(BeEmpty())
			op := readClaimOperation(g, testNs, folderApplyClaimResource, gone)
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(manifests(g)).To(BeEmpty())
			g.Expect(isAncestor(repo.CheckoutDir, emptied, op.Commit)).To(BeTrue())
		}, 4*time.Minute, 2*time.Second).Should(Succeed())
		Expect(inGit(Default, gonePath+"/README.md")).NotTo(BeEmpty())
	})

	// A folder of its own: the GitTarget encrypts for the age key in the Secret sops-age-key, and the FolderApplier
	// opens with the same. The WatchRule selects the one Secret: the namespace holds that key and others, too. The
	// folder is namespace-free, as a FolderApplier with targetNamespace wants it, so a new Secret's file may be named by
	// its name alone.
	It("opens an encrypted Secret, and an edit of it is committed encrypted", func() {
		const (
			secrets     = "folder-apply-secrets"
			secretsPath = "apps/folder-apply-secrets"
			file        = secretsPath + "/db.sops.yaml"
			fromGit     = "correct-horse-battery"
			fromKubectl = "staple-tr0ub4dor"
			newSecret   = "battery-horse-token"
		)
		ageKey, err := readSOPSAgeKeyFromFile(getE2EAgeKeyPath())
		Expect(err).NotTo(HaveOccurred())
		recipient, err := deriveAgeRecipient(ageKey)
		Expect(err).NotTo(HaveOccurred())
		password := func(g Gomega) string {
			out, err := kubectlRunInNamespace(testNs, "get", "secret", "db", "--ignore-not-found",
				"-o", "go-template={{.data.password | base64decode}}")
			g.Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		fileCommit := func(g Gomega) string {
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			out, err := gitRun(repo.CheckoutDir, "log", "-1", "--format=%H", "origin/main", "--", file)
			g.Expect(err).NotTo(HaveOccurred(), out)
			return strings.TrimSpace(out)
		}
		showSecret := func(step string) {
			GinkgoHelper()
			inGitNow, _ := gitRun(repo.CheckoutDir, "grep", "-h", "password:", "origin/main", "--", file)
			commit, _ := gitRun(repo.CheckoutDir, "log", "-1", "--format=%h %an: %s", "origin/main", "--", file)
			GinkgoWriter.Printf("\n  %s\n  Git:         %.60s...\n  cluster:     password: %s\n  last commit: %s\n\n",
				step, strings.TrimSpace(inGitNow), password(Default), strings.TrimSpace(commit))
		}

		By("applying a folder that holds an encrypted Secret, with no key")
		applyFolderApplier(testNs, secrets, repo.RepoURLHTTP, secretsPath)
		_, err = kubectlRunInNamespace(testNs, "patch", "folderapplier", secrets, "--type=merge", "-p",
			fmt.Sprintf(`{"spec":{"targetNamespace":%q}}`, testNs))
		Expect(err).NotTo(HaveOccurred())
		createFolderApplyClaim(testNs, secrets, secrets, resolveE2ENamespace(), e2eKubeProviderName)
		encrypted, err := encryptWithControllerSOPS(fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: db
  labels:
    demo: folder-apply
stringData:
  password: %s
`, fromGit), recipient)
		Expect(err).NotTo(HaveOccurred())
		Expect(encrypted).NotTo(ContainSubstring(fromGit))
		pushed := pushFileFromOutside(repo, file, encrypted, "e2e: another writer adds an encrypted Secret")
		createGitTarget(secrets, testNs, providerName, secretsPath, "main")
		_, err = kubectlRunInNamespace(testNs, "patch", "gittarget", secrets, "--type=merge", "-p",
			`{"spec":{"serializeNamespace":false,"placement":{"byType":{"v1/secrets":"secret-{name}.yaml"}}}}`)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			cleanupWatchRule(secrets, testNs)
			cleanupGitTarget(secrets, testNs)
			cleanupNamespacedResource(testNs, folderApplyClaimResource, secrets)
			cleanupNamespacedResource(testNs, "folderapplier", secrets)
		})
		_, err = kubectlRunWithStdin(testNs, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  gitTargetRef:
    name: %[1]s
  rules:
    - resources: [secrets]
      objectSelector:
        matchLabels:
          demo: folder-apply
`, secrets, testNs), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred())
		nameApplierClaim(testNs, secrets, "FolderApplyClaim", secrets, "")
		Eventually(func(g Gomega) {
			why, err := kubectlRunInNamespace(testNs, "get", "folderapplier", secrets, "-o",
				"jsonpath={.status.operation.cause}: {.status.operation.reason}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(why).To(And(HavePrefix("BuildFailed: "), ContainSubstring(file)))
			GinkgoWriter.Printf("\n  the FolderApplier says: %s\n\n", why)
		}, 3*time.Minute, time.Second).Should(Succeed())
		Expect(password(Default)).To(BeEmpty(), "nothing was written")

		By("giving it the key: the Secret is applied, decrypted")
		_, err = kubectlRunInNamespace(testNs, "patch", "folderapplier", secrets, "--type=merge", "-p",
			fmt.Sprintf(`{"spec":{"decryption":{"provider":"sops","secretRef":{"name":%q}}}}`, e2eEncryptionRefName))
		Expect(err).NotTo(HaveOccurred())
		var applied claimOperation
		Eventually(func(g Gomega) {
			g.Expect(password(g)).To(Equal(fromGit))
			applied = readClaimOperation(g, testNs, folderApplyClaimResource, secrets)
			g.Expect(applied.Phase).To(Equal("Succeeded"))
		}, 4*time.Minute, 2*time.Second).Should(Succeed())

		By("its write does not come back to Git")
		Consistently(func(g Gomega) {
			g.Expect(fileCommit(g)).To(Equal(pushed))
			g.Expect(readClaimOperation(g, testNs, folderApplyClaimResource, secrets).Token).To(Equal(applied.Token))
		}, 30*time.Second, 3*time.Second).Should(Succeed())
		showSecret("after the apply:")

		By("editing it with kubectl: the edit is committed encrypted, by the person who made it")
		alice.kubectl(testNs, "", "patch", "secret", "db", "--type=merge", "-p",
			fmt.Sprintf(`{"stringData":{"password":%q}}`, fromKubectl))
		Eventually(func(g Gomega) {
			g.Expect(fileCommit(g)).NotTo(Equal(pushed))
			content := inGit(g, file)
			g.Expect(content).To(And(ContainSubstring("ENC["), Not(ContainSubstring(fromKubectl)),
				Not(ContainSubstring(base64.StdEncoding.EncodeToString([]byte(fromKubectl))))))
			g.Expect(lastAuthor(g, file)).To(Equal(alice.user))
			opened, err := decryptWithControllerSOPS([]byte(content), ageKey)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(opened).To(ContainSubstring(base64.StdEncoding.EncodeToString([]byte(fromKubectl))))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("the next apply of that folder keeps the edit on the cluster")
		next := pushFileFromOutside(repo, secretsPath+"/beside.yaml", fmt.Sprintf(
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: folder-apply-beside\n  namespace: %s\n", testNs),
			"e2e: another writer adds a ConfigMap beside the Secret")
		applyConfigMap(testNs, "folder-apply-eighth-edit")
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, secrets)
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, next, op.Commit)).To(BeTrue())
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
		Consistently(func(g Gomega) { g.Expect(password(g)).To(Equal(fromKubectl)) },
			10*time.Second, 2*time.Second).Should(Succeed())
		showSecret("after an edit with kubectl, and the next apply:")

		By("a new Secret: its file is named by its name alone, and it is encrypted")
		_, err = kubectlRunInNamespace(testNs, "create", "secret", "generic", "api", "--from-literal=token="+newSecret)
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectlRunInNamespace(testNs, "label", "secret", "api", "demo=folder-apply")
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			content := inGit(g, secretsPath+"/secret-api.yaml")
			g.Expect(content).To(ContainSubstring("ENC["))
			g.Expect(content).NotTo(ContainSubstring("namespace:"))
			g.Expect(strings.Contains(content, base64.StdEncoding.EncodeToString([]byte(newSecret)))).To(BeFalse())
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("neither value is in a status, an event or a log")
		var said strings.Builder
		for _, args := range [][]string{
			{"-n", testNs, "get", "folderapplier,folderapplyclaim,gittarget,watchrule,gitbranch,events", "-o", "yaml"},
			{"-n", resolveE2ENamespace(), "get", "events", "-o", "yaml"},
			{"-n", resolveE2ENamespace(), "logs", "deployment/" + folderApplyService, "--tail=-1"},
			{"-n", resolveE2ENamespace(), "logs", "deployment/gitops-reverser", "--tail=-1"},
		} {
			out, err := kubectlRun(args...)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(BeEmpty())
			said.WriteString(out)
		}
		for _, value := range []string{fromGit, fromKubectl, newSecret} {
			// No matcher on the whole: a failure would print it.
			Expect(strings.Contains(said.String(), value)).To(BeFalse())
			Expect(strings.Contains(said.String(), base64.StdEncoding.EncodeToString([]byte(value)))).To(BeFalse())
		}
	})

	// A folder of plain files, which kustomize turns into a ConfigMap: none of them is a manifest, and the request
	// carries them all the same. The ConfigMap is selected by its label: the namespace holds others.
	It("applies a ConfigMap generated from a plain file, and an edit of it lands in that file", func() {
		const (
			site     = "folder-apply-site"
			sitePath = "apps/folder-apply-site"
			file     = sitePath + "/banner.txt"
		)
		banner := func(g Gomega) string {
			out, err := kubectlRunInNamespace(testNs, "get", "configmap", site, "--ignore-not-found",
				"-o", `jsonpath={.data.banner\.txt}`)
			g.Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}

		By("pushing the kustomization and the file it reads")
		applyFolderApplier(testNs, site, repo.RepoURLHTTP, sitePath)
		createFolderApplyClaim(testNs, site, site, resolveE2ENamespace(), e2eKubeProviderName)
		pushFilesFromOutside(repo, map[string]string{
			file: "Closed on Monday\n",
			sitePath + "/kustomization.yaml": fmt.Sprintf(`apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: %s
configMapGenerator:
  - name: %s
    files: [banner.txt]
generatorOptions:
  disableNameSuffixHash: true
  labels: {demo: folder-apply-site}
`, testNs, site),
		}, "e2e: another writer adds a site made of plain files")
		createGitTarget(site, testNs, providerName, sitePath, "main")
		DeferCleanup(func() {
			cleanupWatchRule(site, testNs)
			cleanupGitTarget(site, testNs)
			cleanupNamespacedResource(testNs, folderApplyClaimResource, site)
			cleanupNamespacedResource(testNs, "folderapplier", site)
		})
		_, err := kubectlRunWithStdin(testNs, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  gitTargetRef:
    name: %[1]s
  rules:
    - resources: [configmaps]
      objectSelector:
        matchLabels:
          demo: folder-apply-site
`, site, testNs), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred())
		nameApplierClaim(testNs, site, "FolderApplyClaim", site, "")
		Eventually(banner, 3*time.Minute, time.Second).Should(Equal("Closed on Monday"))

		By("editing the ConfigMap with kubectl: the plain file holds the edit, by the person who made it")
		alice.kubectl(testNs, "", "patch", "configmap", site, "--type=merge", "-p",
			`{"data":{"banner.txt":"Open on Monday\n"}}`)
		Eventually(func(g Gomega) {
			g.Expect(inGit(g, file)).To(Equal("Open on Monday\n"))
			g.Expect(lastAuthor(g, file)).To(Equal(alice.user))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("another writer changes only that file: the ConfigMap follows")
		pushFilesFromOutside(repo, map[string]string{file: "Open every day\n"}, "e2e: another writer edits the file")
		applyConfigMap(testNs, "folder-apply-ninth-edit")
		Eventually(banner, 3*time.Minute, time.Second).Should(Equal("Open every day"))
		Consistently(func(g Gomega) {
			g.Expect(inGit(g, file)).To(Equal("Open every day\n"))
			tree, err := gitRun(repo.CheckoutDir, "ls-tree", "-r", "--name-only", "origin/main", "--", sitePath)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.Fields(tree)).To(ConsistOf(file, sitePath+"/kustomization.yaml",
				sitePath+"/README.md", sitePath+"/.sops.yaml"), // the last two GitOps Reverser adds to each folder
				"no manifest of the ConfigMap beside its generator")
		}, 15*time.Second, 3*time.Second).Should(Succeed())
	})

	// The same folder-apply and the same repository, with a KubeProvider whose audit route nobody posts under.
	It("applies nothing on a cluster whose audit events do not arrive, and says so", func() {
		const (
			silent        = "folder-apply-no-audit"
			unauditedPath = "apps/folder-apply-no-audit"
			waiting       = "folder-apply-waiting"
		)
		writeKubeConfigSecret(testNs, silent, "value", sameClusterKubeConfig())
		applyKubeProviderWithoutAudit(testNs, silent)
		applyFolderApplier(testNs, silent, repo.RepoURLHTTP, unauditedPath)
		createFolderApplyClaim(testNs, silent, silent, testNs, silent)
		Expect(applyGitTargetForKubeProvider(testNs, silent, providerName, unauditedPath, testNs, silent)).
			Error().NotTo(HaveOccurred(), "failed to apply the GitTarget")
		DeferCleanup(func() {
			cleanupGitTarget(silent, testNs)
			cleanupNamespacedResource(testNs, folderApplyClaimResource, silent)
			cleanupNamespacedResource(testNs, "folderapplier", silent)
		})
		nameApplierClaim(testNs, silent, "FolderApplyClaim", silent, "")

		By("the claim is Configured, and the GitTarget is blocked")
		verifyResourceCondition(folderApplyClaimResource, silent, testNs, "Configured", "True", "Succeeded", "")
		verifyResourceCondition("gittarget", silent, testNs, "ApplierClaimReady", "False", "AuditRequired",
			testNs+"."+silent)
		why, err := kubectlRunInNamespace(testNs, "get", "gittarget", silent, "-o",
			`jsonpath={range .status.conditions[?(@.type=="ApplierClaimReady")]}{.reason}: {.message}{end}`)
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("\n  the GitTarget says: %s\n\n", strings.TrimSpace(why))

		By("a commit pushed to its folder is not applied, where the audited folder's is")
		pushed := pushFilesFromOutside(repo, map[string]string{
			unauditedPath + "/waiting.yaml": fmt.Sprintf(
				"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\n", waiting, testNs),
		}, "e2e: another writer adds an object to the folder without audit")
		applyConfigMap(testNs, "folder-apply-seventh-edit")
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, pushed, op.Commit)).To(BeTrue())
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(readClaimOperation(g, testNs, folderApplyClaimResource, silent).Token).To(BeEmpty())
			run, err := kubectlRunInNamespace(testNs, "get", "folderapplier", silent, "-o",
				"jsonpath={.status.operation.id}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(run)).To(BeEmpty(), "no run was asked for")
			out, err := kubectlRunInNamespace(testNs, "get", "configmap", waiting, "--ignore-not-found", "-o", "name")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty())
		}, 20*time.Second, 2*time.Second).Should(Succeed())
	})

	// Who may ask is RBAC and nothing else: with the grant gone the applier refuses the same token, and
	// with it back the claim recovers. The applier keeps an answer of the API server for ten seconds.
	It("is not Configured while no Role lets GitOps Reverser ask", func() {
		By("removing the RoleBinding of the applier's callers")
		_, err := kubectlRunInNamespace(testNs, "delete", "rolebinding", folderApplyService+"-callers")
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			requestClaimReconcile(testNs, folderApplyClaimResource, claimName)
			g.Expect(readConfiguredReason(g, testNs, claimName)).To(Equal("False|DescribeRefused"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		verifyResourceCondition("gittarget", destName, testNs, "ApplierClaimReady", "False", "", "")

		By("granting it again")
		_, err = kubectlRunInNamespace(testNs, "create", "rolebinding", folderApplyService+"-callers",
			"--role="+folderApplyService+"-callers", "--serviceaccount="+resolveE2ENamespace()+":gitops-reverser")
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			requestClaimReconcile(testNs, folderApplyClaimResource, claimName)
			g.Expect(readConfiguredReason(g, testNs, claimName)).To(Equal("True|Succeeded"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})
})

// folderApplyClaimResource is the FolderApplyClaim kind as kubectl names it.
const folderApplyClaimResource = "folderapplyclaim"

// folderApplyImage is folder-apply's image the e2e Taskfile builds and loads
// (_folder-apply-loaded); never pulled.
const folderApplyImage = "folder-apply:e2e"

// folderApplyService names folder-apply's Deployment, ServiceAccount and Service in the operator's
// namespace: the host --folder-apply-url names (config/deployment.yaml).
const folderApplyService = "folder-apply"

// applyKubeProviderWithoutAudit applies a KubeProvider in namespace reaching the operator's own cluster
// through the kubeconfig Secret of its name. Its audit route is its default, which this cluster's API
// server never posts under, so no audit fact ever reaches it. It lets its namespace mirror itself and
// hold an applier there.
func applyKubeProviderWithoutAudit(namespace, name string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: KubeProvider
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  secretRef:
    name: %[1]s
  allowedGitTargets:
    - consumerNamespaces: {from: Same}
      sourceNamespaces: ["{consumer.namespace}"]
  allowedApplierClaims:
    - consumerNamespaces: {from: Same}
      applierNamespaces: ["{consumer.namespace}"]
`, name, namespace)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to apply KubeProvider %s/%s", namespace, name)
}

// deployFolderApply runs folder-apply in the operator's namespace, over plain HTTP, with what it needs: read
// FolderAppliers and write their status, check its callers (system:auth-delegator), and write
// ConfigMaps, ServiceAccounts and Secrets in namespace. GitOps Reverser's ServiceAccount may ask the FolderAppliers of namespace.
func deployFolderApply(namespace string) {
	GinkgoHelper()
	name := folderApplyService
	manifest := fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[1]s
  namespace: %[3]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: %[2]s-%[1]s
rules:
  - apiGroups: [configbutler.ai]
    resources: [folderappliers]
    verbs: [get, list, watch]
  - apiGroups: [configbutler.ai]
    resources: [folderappliers/status]
    verbs: [get, update, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: %[2]s-%[1]s
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: %[2]s-%[1]s}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[3]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: %[2]s-%[1]s-auth-delegator
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: "system:auth-delegator"}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[3]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %[1]s-apply
  namespace: %[2]s
rules:
  - apiGroups: [""]
    resources: [configmaps, serviceaccounts, secrets]
    verbs: [get, list, watch, create, update, patch, delete]
  - apiGroups: [apps]
    resources: [deployments]
    verbs: [get, list, watch, create, update, patch, delete]
  - apiGroups: [autoscaling]
    resources: [horizontalpodautoscalers]
    verbs: [get, list, watch, create, update, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: %[1]s-apply
  namespace: %[2]s
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: %[1]s-apply}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[3]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %[1]s-callers
  namespace: %[2]s
rules:
  - apiGroups: [configbutler.ai]
    resources: [folderappliers]
    verbs: [describe, apply]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: %[1]s-callers
  namespace: %[2]s
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: %[1]s-callers}
subjects: [{kind: ServiceAccount, name: gitops-reverser, namespace: %[3]s}]
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
  namespace: %[3]s
spec:
  replicas: 1
  selector:
    matchLabels: {app: %[1]s}
  template:
    metadata:
      labels: {app: %[1]s}
    spec:
      serviceAccountName: %[1]s
      securityContext:
        runAsNonRoot: true
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: applier
          image: %[4]s
          imagePullPolicy: Never
          args: [--bind-address=:8080, --health-probe-bind-address=:8081, --kube-api-qps=10, --kube-api-burst=10]
          securityContext:
            allowPrivilegeEscalation: false
            capabilities: {drop: [ALL]}
          ports:
            - containerPort: 8080
          readinessProbe:
            httpGet: {path: /readyz, port: 8081}
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[3]s
spec:
  selector: {app: %[1]s}
  ports:
    - port: 8080
      targetPort: 8080
`, name, namespace, resolveE2ENamespace(), folderApplyImage)
	// No namespace on the command line: the manifest names two.
	_, err := kubectlRunWithStdin("", manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to deploy folder-apply")
	_, err = kubectlRunInNamespace(resolveE2ENamespace(), "rollout", "status", "deployment/"+name, "--timeout=3m")
	Expect(err).NotTo(HaveOccurred(), "folder-apply must become ready")
}

// removeFolderApply removes what deployFolderApply made outside namespace.
func removeFolderApply(namespace string) {
	_, _ = kubectlRunInNamespace(resolveE2ENamespace(), "delete", "--ignore-not-found",
		"deployment/"+folderApplyService, "service/"+folderApplyService, "serviceaccount/"+folderApplyService)
	name := namespace + "-" + folderApplyService
	_, _ = kubectlRun("delete", "clusterrolebinding", name, name+"-auth-delegator", "--ignore-not-found")
	_, _ = kubectlRun("delete", "clusterrole", name, "--ignore-not-found")
}

// applyFolderApplier applies the FolderApplier name in namespace, applying path of the main branch of repository.
func applyFolderApplier(namespace, name, repository, path string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: FolderApplier
metadata:
  name: %s
  namespace: %s
spec:
  repository: %s
  branch: main
  path: %s
`, name, namespace, repository, path)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to apply FolderApplier %s/%s", namespace, name)
}

// createFolderApplyClaim creates the FolderApplyClaim name in namespace, for the FolderApplier applier,
// through the KubeProvider kubeProvider of providerNamespace.
func createFolderApplyClaim(namespace, name, applier, providerNamespace, kubeProvider string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: FolderApplyClaim
metadata:
  name: %s
  namespace: %s
spec:
  kubeProviderRef:
    name: %s
    namespace: %s
  folderApplierRef:
    name: %s
`, name, namespace, kubeProvider, providerNamespace, applier)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to create FolderApplyClaim %s/%s", namespace, name)
}

// readFolderApplierOperation is the FolderApplier web's status.operation as id|commit|phase.
func readFolderApplierOperation(g Gomega, namespace string) string {
	out, err := kubectlRunInNamespace(namespace, "get", "folderapplier", "web", "-o",
		"jsonpath={.status.operation.id}|{.status.operation.commit}|{.status.operation.phase}")
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// readConfiguredReason is the FolderApplyClaim's Configured condition as status|reason.
func readConfiguredReason(g Gomega, namespace, name string) string {
	out, err := kubectlRunInNamespace(namespace, "get", folderApplyClaimResource, name, "-o",
		`jsonpath={range .status.conditions[?(@.type=="Configured")]}{.status}|{.reason}{end}`)
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// isAncestor reports whether commit ancestor is in the history of commit descendant.
func isAncestor(checkoutDir, ancestor, descendant string) bool {
	return exec.Command("git", "-C", checkoutDir, "merge-base", "--is-ancestor", ancestor, descendant).Run() == nil
}

// watchField records each value a field of an object has from now on, and returns a function that stops and returns them.
func watchField(namespace, resource, name, jsonPath string) func() []string {
	GinkgoHelper()
	ctx, cancel := context.WithCancel(context.Background())
	DeferCleanup(cancel)
	var seen bytes.Buffer
	cmd := exec.CommandContext(ctx, "kubectl", kubectlArgs("-n", namespace, "get", resource, name, "--watch",
		"-o", "jsonpath="+jsonPath+`{"\n"}`)...)
	cmd.Stdout = &seen
	Expect(cmd.Start()).To(Succeed())
	return func() []string {
		cancel()
		_ = cmd.Wait() // it was stopped
		return strings.Fields(seen.String())
	}
}
