// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// folder-apply in this cluster, applying into a kcp workspace the GitTarget mirrors, with no Flux between: the way
// a platform that gives each customer a workspace runs it. The FolderApplier applies the repository's root, as an
// identity of its own that the kubeconfig of spec.kubeConfig holds, into spec.targetNamespace, and leaves out what
// spec.ignore names. The GitTarget keeps the namespace out of the files (spec.serializeNamespace: false).
//
// The first spec pins what the applier needs of kcp's server-side apply: without it nothing here holds.
var _ = Describe("folder-apply into a kcp workspace", Label("source-cluster", "folder-apply"), Ordered, func() {
	const (
		ws     = "folder-apply-kcp"
		folder = "live"
		file   = folder + "/web.yaml"
		person = "kcp-admin"
		// movedTo is the namespace in the workspace the folder moves to.
		movedTo = "shop-eu"
		// factsNamespace is another one there, which is not mirrored.
		factsNamespace = "facts"
	)
	var (
		// namespace is the one in the workspace the folder is applied to: nothing in this cluster has that name.
		namespace    = "shop"
		testNs, hash string
		// pushed is the commit that holds the first ConfigMap.
		pushed string
		kcp    *kcpTunnel
		repo   *RepoArtifacts
		hookID int64
	)
	live := func(g Gomega, name, jsonPath string) string {
		out, err := kcp.wsKubectl(hash, "-n", namespace, "get", "configmap", name, "--ignore-not-found",
			"-o", "jsonpath="+jsonPath)
		g.Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	operation := func(g Gomega) claimOperation { return readClaimOperation(g, testNs, folderApplyClaimResource, ws) }
	// applied waits until a commit that holds pushed is applied.
	applied := func(pushed string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			op := operation(g)
			why, err := kubectlRunInNamespace(testNs, "get", folderApplyClaimResource, ws, "-o",
				"jsonpath={.status.operation.message}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(op.Phase).To(Equal("Succeeded"), why)
			g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
			g.Expect(isAncestor(repo.CheckoutDir, pushed, op.Commit)).To(BeTrue())
		}, 3*time.Minute, time.Second).Should(Succeed())
	}
	inGit := func(g Gomega, path string) string {
		g.Expect(runGitIn(repo.CheckoutDir, "fetch", "origin", "main")).To(Succeed())
		out, err := gitRun(repo.CheckoutDir, "show", "origin/main:"+path)
		g.Expect(err).NotTo(HaveOccurred(), out)
		return out
	}
	configMap := func(name, color string) string {
		return fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\ndata:\n  color: %s\n", name, color)
	}

	BeforeAll(func() {
		skipUnlessSourceClusterEnabled()
		if !kcpAvailable() {
			Skip("kcp is not installed; run this corner via `task test-e2e-source-cluster`")
		}
		testNs = testNamespaceFor("folder-apply-kcp")
		_, _ = kubectlRun("create", "namespace", testNs)
		DeferCleanup(cleanupNamespace, testNs)
		kcp = startKcpTunnel()
		DeferCleanup(kcp.stop)
		DeferCleanup(kcp.deleteWorkspace, ws)
		hash = kcp.createWorkspace(ws)
		for _, ns := range []string{namespace, movedTo, factsNamespace} {
			_, err := kcp.wsKubectl(hash, "create", "namespace", ns)
			Expect(err).NotTo(HaveOccurred())
		}

		By("setting up the repository, with a folder of manifests and a folder that is none of the workspace's")
		repo = SetupRepo(resolveE2EContext(), testNs, fmt.Sprintf("e2e-folder-apply-kcp-%d", GinkgoRandomSeed()))
		_, err := kubectlRunInNamespace(testNs, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred())
		createReadyGitProvider(ws, testNs, repo.GitSecretHTTP, repo.RepoURLHTTP)
		configureRepoOriginWithCredentials(repo, testNs)
		hookID = registerOperatorReceiver(testNs, ws, repo.RepoName)
		DeferCleanup(func() { deleteRepoHook(repo.RepoName, hookID) })
		pushFileFromOutside(
			repo,
			".platform/values.yaml",
			"replicas: 2\n",
			"e2e: what the platform keeps beside the folder",
		)
		pushFileFromOutside(repo, folder+"/.sops.yaml", "creation_rules: []\n", "e2e: how the folder is encrypted")
		pushed = pushFileFromOutside(repo, file, configMap("web", "green"), "e2e: another writer adds a ConfigMap")

		By("mirroring the workspace")
		writeKubeConfigSecret(testNs, ws, "value", kcp.operatorKubeConfig(hash))
		_, err = applyKubeProviderWithAuditRoute(testNs, ws, ws, nil, true, hash)
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectlRunInNamespace(testNs, "patch", "kubeprovider", ws, "--type=merge", "-p",
			`{"spec":{"allowedApplierClaims":[{"consumerNamespaces":{"from":"Same"},`+
				`"applierNamespaces":["{consumer.namespace}"]}]}}`)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			cleanupWatchRule(ws, testNs)
			cleanupGitTarget(ws, testNs)
			cleanupNamespacedResource(testNs, folderApplyClaimResource, ws)
			cleanupNamespacedResource(testNs, "folderapplier", ws)
			deleteKubeProvider(testNs, ws)
		})
		_, err = kubectlRunWithStdin(
			testNs,
			gitBranchManifest(testNs, ws)+fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  gitBranchRef: {name: %[3]s}
  kubeProviderRef: {name: %[1]s}
  path: %[4]s
  serializeNamespace: false
  commit: {window: {idleTimeout: "0s"}}
---
apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  gitTargetRef: {name: %[1]s}
  rules:
    - resources: [configmaps]
      sourceNamespace: %[5]s
`, ws, testNs, gitBranchName(ws, "main"), folder, namespace),
			"apply",
			"-f",
			"-",
		)
		Expect(err).NotTo(HaveOccurred())

		By("applying the root of the repository into the workspace")
		deployFolderApply(testNs)
		DeferCleanup(removeFolderApply, testNs)
		writeKubeConfigSecret(testNs, ws+"-applier", "value.yaml", kcp.fluxKubeConfig(hash))
		_, err = kubectlRunWithStdin(testNs, fmt.Sprintf(`apiVersion: configbutler.ai/v1alpha3
kind: FolderApplier
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  repository: %[3]s
  branch: main
  kubeConfig: {secretRef: {name: %[1]s-applier}}
  targetNamespace: %[4]s
  ignore: |
    /.platform/
`, ws, testNs, repo.RepoURLHTTP, namespace), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred())
		createFolderApplyClaim(testNs, ws, ws, testNs, ws)
		nameApplierClaim(testNs, ws, "FolderApplyClaim", ws, "")
		verifyResourceCondition(folderApplyClaimResource, ws, testNs, "Configured", "True", "Succeeded", "")
		verifyResourceCondition("gittarget", ws, testNs, "ApplierClaimReady", "True", "", "", "180s")
	})

	It("finds in kcp what it relies on: a stale apply, or one of a field another holds, is a conflict", func() {
		const name = "facts"
		field := func(jsonPath string) string {
			out, err := kcp.wsKubectl(hash, "-n", factsNamespace, "get", "configmap", name, "-o", "jsonpath="+jsonPath)
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		apply := func(value, version, manager string, more ...string) (string, error) {
			manifest := filepath.Join(GinkgoT().TempDir(), "cm.yaml")
			Expect(os.WriteFile(manifest, fmt.Appendf(nil, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n"+
				"  namespace: %s\n  resourceVersion: %q\ndata:\n  value: %q\n", name, factsNamespace, version, value), 0o600)).
				To(Succeed())
			return kcp.wsKubectl(hash, append([]string{"apply", "--server-side", "--field-manager=" + manager,
				"-f", manifest}, more...)...)
		}
		_, err := apply("1", "", "applier")
		Expect(err).NotTo(HaveOccurred())
		read := field("{.metadata.resourceVersion}")
		_, err = kcp.wsKubectl(hash, "-n", factsNamespace, "patch", "configmap", name, "--type=merge", "-p",
			`{"data":{"by":"a person"}}`)
		Expect(err).NotTo(HaveOccurred())

		out, err := apply("2", read, "applier", "--force-conflicts")
		Expect(err).To(HaveOccurred(), "an apply at the version before the edit")
		Expect(out + err.Error()).To(ContainSubstring("the object has been modified"))
		_, err = apply("2", field("{.metadata.resourceVersion}"), "applier", "--force-conflicts")
		Expect(err).NotTo(HaveOccurred())
		out, err = apply("3", "", "another")
		Expect(err).To(HaveOccurred(), "an apply of a field another manager holds")
		Expect(out + err.Error()).To(ContainSubstring(`conflict with "applier"`))
		Expect(field("{.data.value}/{.data.by}")).To(Equal("2/a person"))
	})

	It("finds in kcp what a merge relies on: a patch lands only in the content it tests", func() {
		const name = "content"
		_, err := kcp.wsKubectl(hash, "-n", factsNamespace, "create", "configmap", name,
			"--from-literal=value=<1>")
		Expect(err).NotTo(HaveOccurred())
		patch := func(data, labels string) (string, error) {
			return kcp.wsKubectl(
				hash,
				"-n",
				factsNamespace,
				"patch",
				"configmap",
				name,
				"--type=json",
				"-p",
				fmt.Sprintf(
					`[{"op":"test","path":"/data","value":%s},{"op":"test","path":"/metadata/labels","value":%s},`+
						`{"op":"replace","path":"/data/value","value":"2"}]`,
					data,
					labels,
				),
			)
		}
		_, err = patch(`{"value":"<0>"}`, "null")
		Expect(err).To(HaveOccurred(), "the data is another one")
		_, err = kcp.wsKubectl(hash, "-n", factsNamespace, "label", "configmap", name, "team=api")
		Expect(err).NotTo(HaveOccurred())
		_, err = patch(`{"value":"<1>"}`, "null")
		Expect(err).To(HaveOccurred(), "somebody added the first label")
		_, err = patch(`{"value":"<1>"}`, `{"team":"api"}`)
		Expect(err).NotTo(HaveOccurred())
	})

	It("applies the repository into the workspace, in its target namespace and without what it ignores", func() {
		applied(pushed)
		Expect(live(Default, "web", `{.data.color}|{.metadata.annotations.configbutler\.ai/folder-applier}`)).
			To(Equal("green|" + testNs + "/" + ws))
	})

	It("mirrors an edit made in the workspace, by the person who made it, and keeps it through the next apply", func() {
		_, err := kcp.wsKubectl(hash, "-n", namespace, "patch", "configmap", "web", "--type=merge", "-p",
			`{"data":{"color":"blue"}}`)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			content := inGit(g, file)
			g.Expect(content).To(ContainSubstring("color: blue"))
			g.Expect(content).NotTo(ContainSubstring("namespace:"), "the FolderApplier says where the folder goes")
			author, err := gitRun(repo.CheckoutDir, "log", "-1", "--format=%an", "origin/main", "--", file)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(author)).To(Equal(person))
		}, 2*time.Minute, time.Second).Should(Succeed())

		By("another writer adds an object: it is applied beside the edit")
		applied(
			pushFileFromOutside(repo, folder+"/more.yaml", configMap("more", "red"), "e2e: another writer adds one"),
		)
		Expect(live(Default, "more", "{.data.color}")).To(Equal("red"))
		Consistently(func(g Gomega) {
			g.Expect(live(g, "web", "{.data.color}")).To(Equal("blue"))
			g.Expect(inGit(g, file)).To(ContainSubstring("color: blue"))
		}, 15*time.Second, 3*time.Second).Should(Succeed())
	})

	It("leaves an object the commit does not change at the version it has, also right after it was created", func() {
		version := func(name string) string { return live(Default, name, "{.metadata.resourceVersion}") }
		created := pushFileFromOutside(
			repo,
			folder+"/new.yaml",
			configMap("new", "red"),
			"e2e: another writer adds one",
		)
		applied(created)
		before := version("new")
		Expect(before).NotTo(BeEmpty())

		applied(pushFileFromOutside(repo, folder+"/more.yaml", configMap("more", "orange"), "e2e: another change"))
		Expect(live(Default, "more", "{.data.color}")).To(Equal("orange"))
		Expect(version("new")).To(Equal(before))
	})

	// serializeNamespace: false says no file names a namespace. One that names another is never matched to the object
	// targetNamespace makes of it, so its first edit would write a second file and every apply after it would fail
	// with an ID conflict. The folder is refused instead, naming the file, and accepted again once it is fixed.
	It("refuses the folder while a file in it names another namespace, and writes the edit once it is fixed", func() {
		const elsewhere = folder + "/elsewhere.yaml"
		named := strings.Replace(configMap("elsewhere", "red"), "  name: elsewhere\n",
			"  name: elsewhere\n  namespace: "+factsNamespace+"\n", 1)
		applied(pushFileFromOutside(repo, elsewhere, named, "e2e: another writer adds a file of another namespace"))
		_, err := kcp.wsKubectl(hash, "-n", namespace, "patch", "configmap", "elsewhere", "--type=merge", "-p",
			`{"data":{"color":"violet"}}`)
		Expect(err).NotTo(HaveOccurred())
		verifyResourceCondition("gittarget", ws, testNs, "GitPathAccepted", "False", "DocumentInOtherNamespace",
			"elsewhere.yaml", "90s")
		Expect(inGit(Default, elsewhere)).To(ContainSubstring("color: red"), "nothing was written")

		By("taking the namespace out of the file: the folder is accepted, and the edit lands in that file")
		applied(pushFileFromOutside(repo, elsewhere, configMap("elsewhere", "red"), "e2e: the file names no namespace"))
		verifyResourceCondition("gittarget", ws, testNs, "GitPathAccepted", "True", "", "", "120s")
		Eventually(func(g Gomega) {
			g.Expect(inGit(g, elsewhere)).To(ContainSubstring("color: violet"))
			files, err := gitRun(repo.CheckoutDir, "grep", "-l", "name: elsewhere", "origin/main", "--", folder)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.Fields(files)).To(HaveLen(1), "one file for the object, never a second")
		}, 2*time.Minute, time.Second).Should(Succeed())
	})

	It("moves the folder to another namespace, and Git keeps every file and every edit", func() {
		_, err := kubectlRunInNamespace(testNs, "patch", "folderapplier", ws, "--type=merge", "-p",
			fmt.Sprintf(`{"spec":{"targetNamespace":%q}}`, movedTo))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := kubectlRunInNamespace(testNs, "get", "folderapplier", ws, "-o",
				"jsonpath={.metadata.generation}/{.status.observedGeneration}")
			g.Expect(err).NotTo(HaveOccurred())
			generation, observed, _ := strings.Cut(strings.TrimSpace(out), "/")
			g.Expect(observed).To(Equal(generation))
		}, time.Minute, time.Second).Should(Succeed())

		By("the next commit moves it: applied where it goes, and then deleted where it was")
		applied(pushFileFromOutside(repo, folder+"/more.yaml", configMap("more", "yellow"), "e2e: another change"))
		for _, name := range []string{"web", "more"} {
			Expect(live(Default, name, "{.metadata.name}")).To(BeEmpty())
		}
		namespace = movedTo
		Expect(live(Default, "web", "{.data.color}")).To(Equal("blue"), "the edit made in the namespace before")
		Expect(live(Default, "more", "{.data.color}")).To(Equal("yellow"))
		Consistently(func(g Gomega) {
			g.Expect(inGit(g, file)).To(ContainSubstring("color: blue"))
			g.Expect(inGit(g, folder+"/more.yaml")).To(ContainSubstring("color: yellow"))
		}, 15*time.Second, 3*time.Second).Should(Succeed())

		By("pointing the WatchRule there: an edit made there is mirrored")
		_, err = kubectlRunInNamespace(testNs, "patch", "watchrule", ws, "--type=json", "-p",
			fmt.Sprintf(`[{"op":"replace","path":"/spec/rules/0/sourceNamespace","value":%q}]`, movedTo))
		Expect(err).NotTo(HaveOccurred())
		verifyResourceCondition("watchrule", ws, testNs, "Ready", "True", "", "", "120s")
		_, err = kcp.wsKubectl(hash, "-n", movedTo, "patch", "configmap", "more", "--type=merge", "-p",
			`{"data":{"color":"red"}}`)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(inGit(g, folder+"/more.yaml")).To(ContainSubstring("color: red"))
		}, 2*time.Minute, time.Second).Should(Succeed())
		Expect(inGit(Default, file)).To(ContainSubstring("color: blue"))
	})

	It(
		"deletes in the workspace what leaves Git, leaves alone what is annotated, and commits nothing of its own",
		func() {
			_, err := kcp.wsKubectl(
				hash,
				"-n",
				namespace,
				"annotate",
				"configmap",
				"web",
				"configbutler.ai/reconcile=disabled",
			)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				g.Expect(inGit(g, file)).To(ContainSubstring("configbutler.ai/reconcile: disabled"))
			}, 2*time.Minute, time.Second).Should(Succeed())
			applied(
				pushFilesFromOutside(
					repo,
					map[string]string{folder + "/more.yaml": ""},
					"e2e: another writer removes one",
				),
			)
			Expect(live(Default, "more", "{.metadata.name}")).To(BeEmpty())
			Expect(live(Default, "web", "{.data.color}")).To(Equal("blue"))
			for _, path := range []string{file, folder + "/more.yaml"} {
				expectNoCommitByKcpFlux(repo.CheckoutDir, path)
			}
		},
	)
})
