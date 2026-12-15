// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// GitOps Reverser's own applier (cmd/applier), deployed in the spec's namespace, applying the folder of
// a GitTarget that mirrors through a KubeProvider no audit fact reaches: its audit route is its default,
// which the cluster's API server never posts under. The DirectClaim presents GitOps Reverser's
// ServiceAccount token, which the applier checks with a TokenReview and a SubjectAccessReview. The
// applier reports every write it makes, and that report, not audit, tells its writes from edits:
//
//   - a commit pushed to Git is applied, and the object the applier creates is not taken for an
//     object created through the API (which would ask for one more apply, to adopt it);
//   - an edit made through the API is mirrored to Git.
//
// See docs/future/direct-applier-plan.md, step 4.
var _ = Describe("Manager DirectApplier", Label("manager", "direct-applier"), Ordered, func() {
	const (
		providerName = "direct-applier-git"
		kubeProvider = "direct-applier-no-audit"
		destName     = "direct-applier-dest"
		ruleName     = "direct-applier-rule"
		claimName    = "direct-applier"
		applierName  = "web"
		gitPath      = "apps/direct"
		pushedName   = "direct-pushed"
	)
	var (
		testNs string
		repo   *RepoArtifacts
	)

	BeforeAll(func() {
		testNs = testNamespaceFor("manager-direct-applier")
		_, _ = kubectlRun("create", "namespace", testNs)

		By("setting up the Gitea repo, its credentials and the GitProvider")
		repo = SetupRepo(resolveE2EContext(), testNs, fmt.Sprintf("e2e-direct-applier-%d", GinkgoRandomSeed()))
		_, err := kubectlRunInNamespace(testNs, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to test namespace")
		applySOPSAgeKeyToNamespace(testNs)
		createGitProviderWithURLInNamespace(providerName, testNs, repo.GitSecretHTTP, repo.RepoURLHTTP)
		verifyResourceStatus("gitprovider", providerName, testNs, "True", "Succeeded", "")
		configureRepoOriginWithCredentials(repo, testNs)

		By("declaring a KubeProvider no audit fact reaches")
		writeKubeConfigSecret(testNs, kubeProvider, "value", sameClusterKubeConfig())
		applyKubeProviderWithoutAudit(testNs, kubeProvider)

		By("running the DirectApplier, and the DirectApplier object of the GitTarget's folder")
		deployDirectApplier(testNs)
		applyDirectApplier(testNs, applierName, repo.RepoURLHTTP, "main", gitPath)
		verifyResourceCondition("directapplier", applierName, testNs, "Ready", "True", "Serving", "")
	})

	AfterAll(func() {
		cleanupWatchRule(ruleName, testNs)
		cleanupGitTarget(destName, testNs)
		cleanupNamespacedResource(testNs, directClaimResource, claimName)
		cleanupNamespacedResource(testNs, "directapplier", applierName)
		deleteGitProvider(testNs, providerName)
		deleteDirectApplierClusterAccess(testNs)
		cleanupNamespace(testNs)
	})

	It("is Configured on a cluster without audit, and applies the tip when first named", func() {
		By("mirroring a first API edit through the KubeProvider without audit")
		Expect(applyGitTargetForKubeProvider(testNs, destName, providerName, gitPath, testNs, kubeProvider)).
			Error().NotTo(HaveOccurred(), "failed to apply the GitTarget")
		Expect(applyFromTemplate("test/e2e/templates/manager/watchrule-resources.tmpl", struct {
			Name, Namespace, DestinationName, Resources string
		}{Name: ruleName, Namespace: testNs, DestinationName: destName, Resources: `"configmaps"`},
			testNs)).To(Succeed(), "failed to apply the WatchRule")
		applyConfigMap(testNs, "direct-applier-first-edit")
		Eventually(func(g Gomega) {
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(gitShowFiles(repo.CheckoutDir)).To(ContainSubstring("direct-applier-first-edit"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("naming a DirectClaim that presents GitOps Reverser's ServiceAccount token")
		createDirectClaimWithToken(testNs, claimName, directApplierURL(testNs, applierName), kubeProvider)
		nameApplierClaim(testNs, destName, "DirectClaim", claimName, "")
		verifyResourceCondition(directClaimResource, claimName, testNs, "Configured", "True", "Succeeded",
			"applies folder "+gitPath)
		verifyResourceCondition("gittarget", destName, testNs, "ApplierClaimReady", "True", "", "")

		By("the converge applies the tip, and the DirectApplier records the run it made")
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, directClaimResource, claimName)
			g.Expect(op.Reason).To(Equal("CatchUp"))
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(op.Commit).To(Equal(remoteHead(g, repo.CheckoutDir)))
			applied := readDirectApplierOperation(g, testNs, applierName)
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
		applyConfigMap(testNs, "direct-applier-second-edit")

		var applied claimOperation
		Eventually(func(g Gomega) {
			op := readClaimOperation(g, testNs, directClaimResource, claimName)
			g.Expect(op.Reason).To(Equal("ForeignCommit"))
			g.Expect(op.Phase).To(Equal("Succeeded"))
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, pushed, op.Commit)).To(BeTrue(),
				"the request names a commit that holds the push")
			color, err := kubectlRunInNamespace(testNs, "get", "configmap", pushedName, "-o", "jsonpath={.data.color}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(color)).To(Equal("green"))
			applied = op
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("the ConfigMap the DirectApplier created is its own write: no apply to adopt it follows")
		Consistently(func(g Gomega) {
			op := readClaimOperation(g, testNs, directClaimResource, claimName)
			g.Expect(op.Token).To(Equal(applied.Token), "an object taken for an API create asks for a CatchUp")
		}, 30*time.Second, 3*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			inventory, err := kubectlRunInNamespace(testNs, "get", "directapplier", applierName, "-o",
				`jsonpath={.status.inventory[?(@.name=="`+pushedName+`")].uid}`)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(inventory)).NotTo(BeEmpty(), "the inventory holds its uid")
		}, time.Minute, 2*time.Second).Should(Succeed())
	})

	It("mirrors an edit made through the API to the object it applied", func() {
		_, err := kubectlRunInNamespace(testNs, "patch", "configmap", pushedName, "--type=merge", "-p",
			`{"data":{"color":"blue"}}`)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			out, err := gitRun(repo.CheckoutDir, "show", "origin/main:"+gitPath+"/pushed.yaml")
			g.Expect(err).NotTo(HaveOccurred(), out)
			g.Expect(out).To(ContainSubstring("color: blue"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
	})
})

// directApplierImage is the DirectApplier's image the e2e Taskfile builds and loads
// (_direct-applier-loaded); never pulled.
const directApplierImage = "gitops-reverser-applier:e2e"

// directApplierService names the DirectApplier's Deployment, ServiceAccount and Service in a spec's
// namespace.
const directApplierService = "direct-applier"

// directApplierURL is where the DirectApplier in namespace serves the DirectApplier name.
func directApplierURL(namespace, name string) string {
	return fmt.Sprintf("http://%s.%s.svc:8080/appliers/%s/%s", directApplierService, namespace, namespace, name)
}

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

// deployDirectApplier runs the DirectApplier in namespace, over plain HTTP, with what it needs: read
// DirectAppliers and write their status, check its callers (system:auth-delegator), and write
// ConfigMaps in namespace. GitOps Reverser's ServiceAccount may ask the DirectAppliers of namespace.
func deployDirectApplier(namespace string) {
	GinkgoHelper()
	name := directApplierService
	manifest := fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[1]s
  namespace: %[2]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: %[2]s-%[1]s
rules:
  - apiGroups: [configbutler.ai]
    resources: [directappliers]
    verbs: [get, list, watch]
  - apiGroups: [configbutler.ai]
    resources: [directappliers/status]
    verbs: [get, update, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: %[2]s-%[1]s
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: %[2]s-%[1]s}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[2]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: %[2]s-%[1]s-auth-delegator
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: "system:auth-delegator"}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[2]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %[1]s-apply
  namespace: %[2]s
rules:
  - apiGroups: [""]
    resources: [configmaps]
    verbs: [get, list, watch, create, update, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: %[1]s-apply
  namespace: %[2]s
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: %[1]s-apply}
subjects: [{kind: ServiceAccount, name: %[1]s, namespace: %[2]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %[1]s-callers
  namespace: %[2]s
rules:
  - apiGroups: [configbutler.ai]
    resources: [directappliers]
    verbs: [describe, apply, plan]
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
  namespace: %[2]s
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
          args: [--bind-address=:8080, --health-probe-bind-address=:8081]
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
  namespace: %[2]s
spec:
  selector: {app: %[1]s}
  ports:
    - port: 8080
      targetPort: 8080
`, name, namespace, resolveE2ENamespace(), directApplierImage)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to deploy the DirectApplier")
	_, err = kubectlRunInNamespace(namespace, "rollout", "status", "deployment/"+name, "--timeout=3m")
	Expect(err).NotTo(HaveOccurred(), "the DirectApplier must become ready")
}

// deleteDirectApplierClusterAccess removes the cluster-scoped grants deployDirectApplier made.
func deleteDirectApplierClusterAccess(namespace string) {
	name := namespace + "-" + directApplierService
	_, _ = kubectlRun("delete", "clusterrolebinding", name, name+"-auth-delegator", "--ignore-not-found")
	_, _ = kubectlRun("delete", "clusterrole", name, "--ignore-not-found")
}

// applyDirectApplier applies the DirectApplier name in namespace, applying path of branch of repository.
func applyDirectApplier(namespace, name, repository, branch, path string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: DirectApplier
metadata:
  name: %s
  namespace: %s
spec:
  repository: %s
  branch: %s
  path: %s
`, name, namespace, repository, branch, path)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to apply DirectApplier %s/%s", namespace, name)
}

// createDirectClaimWithToken creates the DirectClaim name in namespace, for the DirectApplier at url,
// presenting GitOps Reverser's ServiceAccount token, through the KubeProvider kubeProvider of namespace.
func createDirectClaimWithToken(namespace, name, url, kubeProvider string) {
	GinkgoHelper()
	manifest := fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: DirectClaim
metadata:
  name: %s
  namespace: %s
spec:
  kubeProviderRef:
    name: %s
  url: %s
  auth:
    serviceAccountToken: {}
`, name, namespace, kubeProvider, url)
	_, err := kubectlRunWithStdin(namespace, manifest, "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred(), "failed to create DirectClaim %s/%s", namespace, name)
}

// readDirectApplierOperation is the DirectApplier's status.operation as id|commit|phase.
func readDirectApplierOperation(g Gomega, namespace, name string) string {
	out, err := kubectlRunInNamespace(namespace, "get", "directapplier", name, "-o",
		"jsonpath={.status.operation.id}|{.status.operation.commit}|{.status.operation.phase}")
	g.Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}
