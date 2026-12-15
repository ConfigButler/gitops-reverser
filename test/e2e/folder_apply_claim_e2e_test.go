// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A FolderApplyClaim, named by a GitTarget's spec.applierClaimRef, against a stub FolderApplier in the
// cluster (test/e2e/folderapplystub): the FolderApplyClaim is Configured from what the applier answers
// it applies, and GitOps Reverser asks it, with a signed request, to apply the commits it decides
// on. The stub applies nothing and ends every request Succeeded at once, so the spec follows the
// protocol, not an apply. It checks every signature itself, and logs each request it takes.
// See docs/configuration.md, "GitOps Reverser's own applier".
var _ = Describe("Manager FolderApplyClaim", Label("manager", "folder-apply-claim"), Ordered, func() {
	const (
		providerName = "folder-apply-claim-provider"
		destName     = "folder-apply-claim-dest"
		ruleName     = "folder-apply-claim-rule"
		claimName    = "folder-apply-claim"
		signingName  = "folder-apply-claim-signing"
		gitPath      = "apps/folder-apply"
	)
	var (
		testNs string
		repo   *RepoArtifacts
	)

	BeforeAll(func() {
		testNs = testNamespaceFor("manager-folder-apply-claim")
		_, _ = kubectlRun("create", "namespace", testNs)

		By("setting up the Gitea repo, its credentials and the GitProvider")
		repo = SetupRepo(resolveE2EContext(), testNs, fmt.Sprintf("e2e-folder-apply-claim-%d", GinkgoRandomSeed()))
		_, err := kubectlRunInNamespace(testNs, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to test namespace")
		applySOPSAgeKeyToNamespace(testNs)
		createGitProviderWithURLInNamespace(providerName, testNs, repo.GitSecretHTTP, repo.RepoURLHTTP)
		verifyResourceStatus("gitprovider", providerName, testNs, "True", "Succeeded", "")
		configureRepoOriginWithCredentials(repo, testNs)

		By("running the stub FolderApplier, which applies the GitTarget's folder of main")
		createSigningSecret(testNs, signingName, "the-shared-signing-key")
		deployFolderApplyStub(testNs, signingName, repo.RepoURLHTTP, "main", gitPath)
	})

	AfterAll(func() {
		cleanupWatchRule(ruleName, testNs)
		cleanupGitTarget(destName, testNs)
		cleanupNamespacedResource(testNs, folderApplyClaimResource, claimName)
		deleteGitProvider(testNs, providerName)
		cleanupNamespace(testNs)
	})

	// Naming the FolderApplyClaim converges the FolderApplier once (a CatchUp), as soon as the branch has
	// a tip: the request names that tip, and the claim follows the applier's operation to its end.
	It("is Configured from what the FolderApplier answers, and asks it to apply the tip", func() {
		By("mirroring a first API edit, so the branch has a tip GitOps Reverser pushed")
		createGitTarget(destName, testNs, providerName, gitPath, "main")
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
		createFolderApplyClaim(testNs, claimName, stubURL(testNs), signingName)
		verifyResourceCondition(folderApplyClaimResource, claimName, testNs, "Ready", "True", "NotReferenced", "")
		Expect(stubRequests(Default, testNs, "accepted")).To(BeEmpty())

		By("naming it from the GitTarget: Configured from the describe answer")
		nameApplierClaim(testNs, destName, "FolderApplyClaim", claimName, "")
		verifyResourceCondition(folderApplyClaimResource, claimName, testNs, "Configured", "True", "Succeeded",
			"applies folder "+gitPath)
		verifyResourceCondition("gittarget", destName, testNs, "ApplierClaimReady", "True", "", "")

		By("the converge asks for the tip, signed, and the operation ends as the applier says")
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Reason).To(Equal("CatchUp"))
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(op.Commit).To(Equal(remoteHead(g, repo.CheckoutDir)))
			g.Expect(stubRequests(g, testNs, "accepted")).To(ContainElement(stubRequest{
				Event: "accepted", ID: op.Token, Commit: op.Commit, Reason: "CatchUp",
			}))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
		Expect(stubRequests(Default, testNs, "refused")).To(BeEmpty(),
			"every request GitOps Reverser sent is signed with the shared key")
	})

	// GitOps Reverser finds a Git-side push when its next push is rejected; the fetch that follows is
	// a ForeignCommit, and the FolderApplier is asked to apply the commit that holds it.
	It("asks the FolderApplier to apply a commit pushed to Git", func() {
		By("pushing a Git-side change, then an API edit that finds it")
		pushed := pushFileFromOutside(repo, "outside/notes.md", "pushed from outside\n",
			"e2e: another writer pushes to main")
		applyConfigMap(testNs, "folder-apply-second-edit")

		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, folderApplyClaimResource, claimName)
			g.Expect(op.Reason).To(Equal("ForeignCommit"))
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, pushed, op.Commit)).To(BeTrue(),
				"the request names a commit that holds the push")
			g.Expect(stubRequests(g, testNs, "accepted")).To(ContainElement(stubRequest{
				Event: "accepted", ID: op.Token, Commit: op.Commit, Reason: "ForeignCommit",
			}))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
	})

	// The signing key is rotated on GitOps Reverser's side only (spec.auth is immutable, so a key
	// changes in its Secret): the FolderApplier, still on the old key, refuses the describe call, and
	// the claim is no longer Configured, so its GitTarget's applier claim is not ready.
	It("is not Configured while the FolderApplier refuses its signature", func() {
		setSigningKey(testNs, signingName, "a-key-the-applier-does-not-share")
		requestClaimReconcile(testNs, folderApplyClaimResource, claimName)

		verifyResourceCondition(folderApplyClaimResource, claimName, testNs, "Configured", "False", "DescribeRefused",
			"must answer what it applies")
		verifyResourceCondition("gittarget", destName, testNs, "ApplierClaimReady", "False", "", "")
		Eventually(func(g Gomega) {
			g.Expect(stubRequests(g, testNs, "refused")).To(ContainElement(stubRequest{
				Event: "refused", Call: "describe",
			}))
		}, time.Minute, 2*time.Second).Should(Succeed())
	})
})

const (
	// folderApplyClaimResource is the FolderApplyClaim kind as kubectl names it.
	folderApplyClaimResource = "folderapplyclaim"
	// folderApplyStub names the stub FolderApplier's Deployment and Service in a spec's namespace.
	folderApplyStub = "folder-apply-stub"
)

// createSigningSecret creates the Secret name in namespace whose "token" key is key.
func createSigningSecret(namespace, name, key string) {
	GinkgoHelper()
	_, err := kubectlRunInNamespace(namespace, "create", "secret", "generic", name, "--from-literal=token="+key)
	Expect(err).NotTo(HaveOccurred(), "failed to create the signing Secret %s/%s", namespace, name)
}

// setSigningKey replaces the "token" key of the Secret name in namespace. The stub FolderApplier
// read its key when it started, so it keeps the old one.
func setSigningKey(namespace, name, key string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %s
stringData:
  token: %q
`, name, key)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to set the signing key of %s/%s", namespace, name)
}

// deployFolderApplyStub runs the stub FolderApplier in namespace, signing with the token of the
// Secret signingSecret, and answering that it applies path of branch of repository.
func deployFolderApplyStub(namespace, signingSecret, repository, branch, path string) {
	GinkgoHelper()
	name := folderApplyStub
	manifest := fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  replicas: 1
  selector:
    matchLabels: {app: %[1]s}
  template:
    metadata:
      labels: {app: %[1]s}
    spec:
      containers:
        - name: stub
          # Built and loaded by the e2e Taskfile (_folder-apply-stub-loaded); never pulled.
          image: folder-apply-stub:e2e
          imagePullPolicy: Never
          env:
            - name: SIGNING_KEY
              valueFrom: {secretKeyRef: {name: %[3]s, key: token}}
            - {name: REPOSITORY, value: %[4]q}
            - {name: BRANCH, value: %[5]q}
            - {name: APPLIED_PATH, value: %[6]q}
            - {name: URL_PATH, value: /appliers/web}
          ports:
            - containerPort: 8080
          readinessProbe:
            tcpSocket: {port: 8080}
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  selector: {app: %[1]s}
  ports:
    - port: 8080
      targetPort: 8080
`, name, namespace, signingSecret, repository, branch, path)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to deploy the stub FolderApplier")
	_, err = kubectlRunInNamespace(namespace, "rollout", "status", "deployment/"+name, "--timeout=3m")
	Expect(err).NotTo(HaveOccurred(), "the stub FolderApplier must become ready")
}

// stubURL is the URL the stub FolderApplier in namespace serves the protocol at.
func stubURL(namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc:8080/appliers/web", folderApplyStub, namespace)
}

// createFolderApplyClaim creates the FolderApplyClaim name in namespace, for the FolderApplier at url, signing
// with the Secret signingSecret, through the install's KubeProvider.
func createFolderApplyClaim(namespace, name, url, signingSecret string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: FolderApplyClaim
metadata:
  name: %s
  namespace: %s
spec:
%s
  url: %s
  auth:
    hmac:
      secretRef:
        name: %s
`, name, namespace, localKubeProviderRef(), url, signingSecret)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to create FolderApplyClaim %s/%s", namespace, name)
}

// stubRequest is one line the stub FolderApplier logs: a request it took, or a call it refused.
type stubRequest struct {
	Event  string `json:"event"`
	Call   string `json:"call,omitempty"`
	ID     string `json:"id,omitempty"`
	Commit string `json:"commit,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// stubRequests is every line of event the stub FolderApplier in namespace has logged.
func stubRequests(g Gomega, namespace, event string) []stubRequest {
	out, err := kubectlRunInNamespace(namespace, "logs", "deployment/"+folderApplyStub)
	g.Expect(err).NotTo(HaveOccurred())
	var lines []stubRequest
	for _, line := range strings.Split(out, "\n") {
		var r stubRequest
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &r) == nil && r.Event == event {
			lines = append(lines, r)
		}
	}
	return lines
}

// isAncestor reports whether commit ancestor is in the history of commit descendant.
func isAncestor(checkoutDir, ancestor, descendant string) bool {
	return exec.Command("git", "-C", checkoutDir, "merge-base", "--is-ancestor", ancestor, descendant).Run() == nil
}
