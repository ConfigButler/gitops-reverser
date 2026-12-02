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

// Change carriers (docs/design/change-carriers.md) are the ways a person names a change, and says why
// they made it, on the write itself: with the real kubectl binary, impersonating them, as they would
// at a terminal.
//
//   - configbutler.ai/commit-message in a manifest: kubectl apply of a folder is one commit, under that
//     message, with no CommitRequest written by hand. GitOps Reverser files the CommitRequest itself.
//   - kubectl's own kubernetes.io/change-cause, both ways kubectl fills it: the deprecated --record,
//     whose command line commits as "chore: <command>", and kubectl annotate after a change.
//   - kubectl scale --record, which writes the scale and the annotation in two requests: one commit.
//   - A bad key or message is refused at the terminal, by the change.configbutler.ai policy.
//   - A GitTarget's spec.commit.changeKey.fromAuditID reads a client's own Audit-ID shape, and the
//     default subject names the change.
//
// Every save is awaited before the next spec starts, so each spec begins with no window open. The
// GitTarget's own window is long: only a save closes a window here.
//
// Not Serial: the spec owns its namespace and Gitea repository.
var _ = Describe("Change carriers", Label("change-carriers", "commit-request", "audit-consumer"), Ordered,
	func() {
		const (
			basePath     = "e2e/change-carriers"
			commitWindow = "120s"
			policy       = "change.configbutler.ai"
		)
		var p windowedDeploymentPipeline
		alice := author{user: "alice", message: "chore: alice's starting point"}
		file := func(name string) string {
			return path.Join(basePath, p.ns, "apps/deployments", name+".yaml")
		}

		// created creates name as alice, saves it, and returns the commit: each spec's command then
		// starts from a Deployment already in Git, and from no open window.
		created := func(name string) string {
			GinkgoHelper()
			alice.create(p.ns, name)
			alice.save(p.ns, "save-"+name, p.gitTarget)
			return awaitSave(p, "save-"+name)
		}

		BeforeAll(func() {
			By("the install ships the change policy")
			_, err := kubectlRun("get", "validatingadmissionpolicy", policy)
			Expect(err).NotTo(HaveOccurred(), "the install applies config/policy/change-policy.yaml")
			_, err = kubectlRun("get", "validatingadmissionpolicybinding", policy)
			Expect(err).NotTo(HaveOccurred())

			p = setupWindowedDeploymentPipeline("change-carriers", basePath, commitWindow)
			By("seeding the branch, so the folder's bootstrap files are committed")
			created(fmt.Sprintf("seed-%d", GinkgoRandomSeed()))
		})

		AfterAll(func() {
			cleanupPipeline(p.ns, p.gitProvider, p.gitTarget, p.watchRule)
			cleanupNamespace(p.ns)
		})

		It("saves a folder applied with a commit-message annotation as one commit, under that message", func() {
			seed := GinkgoRandomSeed()
			api, web := fmt.Sprintf("checkout-api-%d", seed), fmt.Sprintf("checkout-web-%d", seed)
			message := fmt.Sprintf("feat: add the checkout (SHOP-%d)", seed%10000)
			base := pulledHead(p.repo.CheckoutDir)

			By("alice applies two manifests that both say why, with kubectl apply")
			bundle := annotatedDeployment(p.ns, api, "configbutler.ai/commit-message", message) + "---\n" +
				annotatedDeployment(p.ns, web, "configbutler.ai/commit-message", message)
			alice.kubectl(p.ns, bundle, "apply", "-f", "-")

			By("GitOps Reverser files the save itself, and it commits")
			save := filedSave(p.ns, message)
			sha := awaitSave(p, save)

			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				diagnostics := recentCommitDiagnostics(p.repo.CheckoutDir, basePath)
				g.Expect(commitsSince(g, p.repo.CheckoutDir, base)).To(ConsistOf(sha),
					"one apply, one commit\n%s", diagnostics)
				saved := author{user: alice.user, message: message}
				saved.expectCommit(g, p.repo.CheckoutDir, sha, file(api), file(web))
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, sha, "Commit-Request")).
					To(ConsistOf(HavePrefix(p.ns+"/"+save+" ")), "the commit names the request GitOps Reverser filed")
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, sha, "Change")).
					To(ConsistOf(HavePrefix("msg-")), "the message keyed its change")
				g.Expect(fileAt(g, p.repo.CheckoutDir, sha, file(api))).NotTo(ContainSubstring("configbutler.ai/"),
					"the annotation is about the write, not the object: it stays out of Git")
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("the filed CommitRequest names its author and where its message came from")
			out, err := kubectlRunInNamespace(p.ns, "get", "commitrequest", save, "-o",
				`jsonpath={.status.author.username} {.metadata.annotations.configbutler\.ai/message-from}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(out)).To(Equal("alice commit-message"))
		})

		It("refuses a bad change key or commit message at the terminal, and says why", func() {
			name := fmt.Sprintf("refused-%d", GinkgoRandomSeed())
			for annotation, value := range map[string]string{
				"configbutler.ai/change-key":     "Checkout_Limits",
				"configbutler.ai/commit-message": "fix the limits\nChange: checkout",
			} {
				out, err := kubectlRunWithStdin(p.ns, annotatedDeployment(p.ns, name, annotation, value),
					"apply", "-f", "-", "--as="+alice.user, "--as-group=system:masters")
				Expect(err).To(HaveOccurred(), "kubectl apply with a bad %s must fail", annotation)
				Expect(out).To(ContainSubstring(policy), "the policy refused it")
				Expect(out).To(ContainSubstring(annotation+" must"), "and the message names the annotation")
			}
			_, err := kubectlRunInNamespace(p.ns, "get", "deployment", name)
			Expect(err).To(HaveOccurred(), "nothing was created")
		})

		It("commits kubectl set image --record as chore, with the command kubectl recorded", func() {
			name := fmt.Sprintf("storefront-%d", GinkgoRandomSeed())
			base := created(name)

			By("alice changes the image with the deprecated --record flag")
			alice.kubectl(p.ns, "", "set", "image", "deployment/"+name, "pause=registry.k8s.io/pause:3.9", "--record")

			By("kubectl recorded the command in kubernetes.io/change-cause")
			cause := changeCause(p.ns, name)
			Expect(cause).To(HavePrefix("kubectl set image deployment/" + name + " pause=registry.k8s.io/pause:3.9"))
			Expect(cause).To(ContainSubstring("--record=true"))

			save := filedSave(p.ns, cause)
			sha := awaitSave(p, save)
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				g.Expect(commitsSince(g, p.repo.CheckoutDir, base)).To(ConsistOf(sha))
				g.Expect(commitSubject(g, p.repo.CheckoutDir, sha)).To(Equal("chore: "+cause),
					"a recorded command is housekeeping")
				g.Expect(changedFiles(g, p.repo.CheckoutDir, sha)).To(Equal([]string{file(name)}))
				content := fileAt(g, p.repo.CheckoutDir, sha, file(name))
				g.Expect(content).To(ContainSubstring("image: registry.k8s.io/pause:3.9"))
				g.Expect(content).To(ContainSubstring("kubernetes.io/change-cause"),
					"kubectl's own annotation stays in Git: rollout history reads it")
			}, time.Minute, 2*time.Second).Should(Succeed())
			expectMessageFrom(p.ns, save, "recorded-command")
		})

		It("commits kubectl scale --record, two requests, as one commit", func() {
			name := fmt.Sprintf("worker-%d", GinkgoRandomSeed())
			base := created(name)

			By("alice scales with --record: kubectl writes the scale, then the annotation in a second request")
			alice.kubectl(p.ns, "", "scale", "deployment/"+name, "--replicas=1", "--record")
			cause := changeCause(p.ns, name)
			Expect(cause).To(HavePrefix("kubectl scale deployment/" + name))

			save := filedSave(p.ns, cause)
			sha := awaitSave(p, save)
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				g.Expect(commitsSince(g, p.repo.CheckoutDir, base)).To(ConsistOf(sha),
					"the scale and its annotation are one change\n%s",
					recentCommitDiagnostics(p.repo.CheckoutDir, basePath))
				g.Expect(commitSubject(g, p.repo.CheckoutDir, sha)).To(Equal("chore: " + cause))
				g.Expect(fileAt(g, p.repo.CheckoutDir, sha, file(name))).To(ContainSubstring("replicas: 1"),
					"the scale is in the commit its annotation saved")
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, sha, "Change")).To(BeEmpty(),
					"it saved alice's keyless window, the one holding the scale")
			}, time.Minute, 2*time.Second).Should(Succeed())
		})

		It("saves a change under the sentence kubectl annotate gives it right after", func() {
			name := fmt.Sprintf("queue-%d", GinkgoRandomSeed())
			sentence := fmt.Sprintf("scale the queue for the peak (INC-%d)", GinkgoRandomSeed()%10000)
			base := created(name)

			By("alice scales, then says why, the way the Deployment guide shows")
			alice.kubectl(p.ns, "", "scale", "deployment/"+name, "--replicas=1")
			alice.kubectl(p.ns, "", "annotate", "deployment/"+name, "kubernetes.io/change-cause="+sentence)

			save := filedSave(p.ns, sentence)
			sha := awaitSave(p, save)
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				g.Expect(commitsSince(g, p.repo.CheckoutDir, base)).To(ConsistOf(sha))
				saved := author{user: alice.user, message: sentence}
				saved.expectCommit(g, p.repo.CheckoutDir, sha, file(name))
				g.Expect(fileAt(g, p.repo.CheckoutDir, sha, file(name))).To(ContainSubstring("replicas: 1"))
			}, time.Minute, 2*time.Second).Should(Succeed())
			expectMessageFrom(p.ns, save, "change-cause")
		})

		It("reads a client's Audit-ID by the GitTarget's pattern, and names the change in the subject", func() {
			By("a pattern without its one capture group is refused")
			patchChangeKeyPattern(p.ns, p.gitTarget, `edit/.+`)
			verifyResourceCondition("gittarget", p.gitTarget, p.ns, "Validated", "False", "InvalidConfig",
				"spec.commit.changeKey.fromAuditID")

			By("the browser app's shape, edit/<key>/<request>, is read with one")
			patchChangeKeyPattern(p.ns, p.gitTarget, `edit/([a-z0-9-]+)/.+`)
			verifyResourceCondition("gittarget", p.gitTarget, p.ns, "Validated", "True", "", "")
			// The refused spec may have stopped the GitTarget's streams: a write before they run again
			// would be folded into their replay instead of being a live, keyed write.
			waitForStreamsRunning(p.gitTarget, p.ns)

			seed := GinkgoRandomSeed()
			key := fmt.Sprintf("cart-limits-%d", seed)
			name := fmt.Sprintf("cart-%d", seed)
			base := pulledHead(p.repo.CheckoutDir)
			tab := newAuditIDWriter(alice.user, key, func(n int64) string { return fmt.Sprintf("edit/%s/%d", key, n) })
			tab.create(p.ns, name)

			By("a save of the key, with no message of its own, commits under the default subject")
			alice.kubectl(p.ns, keyedSaveWithoutMessage(p.ns, "save-"+name, p.gitTarget, key), "create", "-f", "-")
			sha := awaitSave(p, "save-"+name)
			Eventually(func(g Gomega) {
				pullLatestRepoState(g, p.repo.CheckoutDir)
				g.Expect(commitsSince(g, p.repo.CheckoutDir, base)).To(ConsistOf(sha))
				g.Expect(commitSubject(g, p.repo.CheckoutDir, sha)).To(Equal("chore: sync 1 resource in change " + key))
				g.Expect(commitTrailerValues(g, p.repo.CheckoutDir, sha, "Change")).To(ConsistOf(key))
				g.Expect(changedFiles(g, p.repo.CheckoutDir, sha)).To(Equal([]string{file(name)}))
			}, time.Minute, 2*time.Second).Should(Succeed())

			// Not a DeferCleanup: in an Ordered container the last spec's cleanup runs after AfterAll
			// deleted the GitTarget.
			patchChangeKeyPattern(p.ns, p.gitTarget, "")
		})
	})

// annotatedDeployment is deploymentManifest with one annotation.
func annotatedDeployment(namespace, name, annotation, value string) string {
	manifest := deploymentManifest(namespace, name)
	return strings.Replace(manifest, "metadata:\n  name: "+name+"\n",
		fmt.Sprintf("metadata:\n  name: %s\n  annotations:\n    %s: %q\n", name, annotation, value), 1)
}

// filedSave waits for the CommitRequest GitOps Reverser filed for a write that carried message, and
// returns its name.
func filedSave(namespace, message string) string {
	GinkgoHelper()
	var name string
	Eventually(func(g Gomega) {
		out, err := kubectlRunInNamespace(namespace, "get", "commitrequests", "-o",
			`jsonpath={range .items[?(@.metadata.annotations.configbutler\.ai/message-from)]}`+
				`{.metadata.name}{"\t"}{.spec.message}{"\n"}{end}`)
		g.Expect(err).NotTo(HaveOccurred())
		var found []string
		for _, line := range nonEmptyTrimmedLines(out) {
			if n, m, ok := strings.Cut(line, "\t"); ok && m == message {
				found = append(found, n)
			}
		}
		g.Expect(found).To(HaveLen(1), "one CommitRequest filed for %q", message)
		name = found[0]
	}, time.Minute, time.Second).Should(Succeed())
	return name
}

// changeCause is the kubernetes.io/change-cause the Deployment carries now.
func changeCause(namespace, name string) string {
	GinkgoHelper()
	out, err := kubectlRunInNamespace(namespace, "get", "deployment", name, "-o",
		`jsonpath={.metadata.annotations.kubernetes\.io/change-cause}`)
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(out)).NotTo(BeEmpty(), "kubectl set kubernetes.io/change-cause")
	return strings.TrimSpace(out)
}

// expectMessageFrom asserts where the message of the filed request came from.
func expectMessageFrom(namespace, request, from string) {
	GinkgoHelper()
	out, err := kubectlRunInNamespace(namespace, "get", "commitrequest", request, "-o",
		`jsonpath={.metadata.annotations.configbutler\.ai/message-from}`)
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(out)).To(Equal(from))
}

// commitSubject is the first line of commit sha's message.
func commitSubject(g Gomega, checkoutDir, sha string) string {
	out, err := gitRun(checkoutDir, "show", "-s", "--format=%s", sha)
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// patchChangeKeyPattern sets the GitTarget's spec.commit.changeKey.fromAuditID; empty removes it.
func patchChangeKeyPattern(namespace, gitTarget, pattern string) {
	GinkgoHelper()
	patch := `{"spec":{"commit":{"changeKey":null}}}`
	if pattern != "" {
		patch = fmt.Sprintf(`{"spec":{"commit":{"changeKey":{"fromAuditID":%q}}}}`, pattern)
	}
	_, err := kubectlRunInNamespace(namespace, "patch", "gittarget", gitTarget, "--type=merge", "-p", patch)
	Expect(err).NotTo(HaveOccurred())
}

// keyedSaveWithoutMessage is a CommitRequest of the change key that sets no message, so the commit
// is worded by the GitTarget's liveTemplate.
func keyedSaveWithoutMessage(namespace, name, gitTarget, key string) string {
	return fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: CommitRequest
metadata:
  name: %s
  namespace: %s
spec:
  gitTargetRef:
    name: %s
  changeKey: %q
  window:
    attachTimeout: "8s"
    maxDuration: "8s"
`, name, namespace, gitTarget, key)
}
