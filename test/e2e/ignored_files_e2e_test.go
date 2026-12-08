// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"os"
	"path"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs prove spec.ignoredFiles and the default ignore patterns end to end
// (docs/future/dependency-graph-plan-and-backlog.md, "The folder rule"; use cases R1, R4 and R12 in
// docs/future/adopting-a-repository-use-cases.md). A folder another team owns, holding a license,
// docs, scripts and a Helm chart, is adopted with no commit to it: the defaults ignore the license and
// docs, one entry names the scripts, and the chart needs none. A pattern set later that takes the
// Markdown back refuses the folder, naming the file. A watched object an ignored manifest already
// declares is refused as a second copy, naming both files.
//
// Every GitTarget here sets spec.ignoredFiles when it is created, so no spec depends on a refused
// GitTarget recovering, which the blocked-stream resync timing makes non-deterministic in e2e.
var _ = Describe("Manager Ignored Files", Label("manager", "ignored-files"), Ordered, func() {
	var (
		testNs       string
		repo         *RepoArtifacts
		providerName = "ignored-files-provider"
	)

	const repoName = "e2e-ignored-files"

	BeforeAll(func() {
		By("creating the ignored-files test namespace")
		testNs = testNamespaceFor("manager-ignored-files")
		_, _ = kubectlRun("create", "namespace", testNs) // idempotent; ignore AlreadyExists

		By("setting up Gitea repo and credentials")
		repo = SetupRepo(resolveE2EContext(), testNs, fmt.Sprintf("%s-%d", repoName, GinkgoRandomSeed()))

		_, err := kubectlRunInNamespace(testNs, "apply", "-f", repo.SecretsYAML)
		Expect(err).NotTo(HaveOccurred(), "failed to apply git secrets to test namespace")
		applySOPSAgeKeyToNamespace(testNs)

		By("creating the GitProvider")
		createGitProviderWithURLInNamespace(providerName, testNs, repo.GitSecretHTTP, repo.RepoURLHTTP)
		verifyResourceStatus("gitprovider", providerName, testNs, "True", "Succeeded", "")
	})

	AfterAll(func() {
		deleteGitProvider(testNs, providerName)
		cleanupNamespace(testNs)
	})

	It("adopts a folder with a license, docs, scripts and a chart, and refuses it once !*.md takes Markdown back",
		func() {
			const (
				destName = "ignored-files-shop"
				ruleName = "ignored-files-shop-rule"
				gitPath  = "e2e/ignored-files/shop"
				cmName   = "shop-settings"
			)
			DeferCleanup(func() {
				cleanupWatchRule(ruleName, testNs)
				cleanupGitTarget(destName, testNs)
			})

			By("seeding a folder the application team owns")
			seedRenderedFolderIntoRepo(repo, testNs, writeAdoptedTeamFolder(), gitPath)

			By("pointing a GitTarget at it, naming only scripts/ in spec.ignoredFiles")
			createGitTargetIgnoring(destName, testNs, providerName, gitPath, "main", []string{"scripts/"})
			Expect(applyFromTemplate("test/e2e/templates/manager/watchrule-configmap.tmpl", struct {
				Name            string
				Namespace       string
				DestinationName string
			}{Name: ruleName, Namespace: testNs, DestinationName: destName}, testNs)).To(Succeed())

			By("the folder is accepted and a watched ConfigMap is mirrored beside the team's files")
			applyConfigMap(testNs, cmName)
			waitForFilePresent(repo, path.Join(gitPath, testNs, "configmaps", cmName+".yaml"))
			waitForGitTargetGitPathAccepted(destName, testNs)

			By("taking Markdown back with !*.md refuses the folder, naming docs/guide.md")
			_, err := kubectlRunInNamespace(testNs, "patch", "gittarget", destName, "--type", "merge",
				"-p", `{"spec":{"ignoredFiles":["scripts/","!*.md"]}}`)
			Expect(err).NotTo(HaveOccurred(), "failed to patch spec.ignoredFiles")
			waitForGitTargetGitPathRefused(destName, testNs, "UnsupportedContent")
			verifyResourceCondition("gittarget", destName, testNs,
				"GitPathAccepted", "False", "UnsupportedContent", "docs/guide.md")
		})

	It("refuses a watched ConfigMap an ignored manifest already declares, naming both files", func() {
		const (
			destName = "ignored-files-legacy"
			ruleName = "ignored-files-legacy-rule"
			gitPath  = "e2e/ignored-files/legacy"
			cmName   = "legacy-settings"
		)
		DeferCleanup(func() {
			cleanupWatchRule(ruleName, testNs)
			cleanupGitTarget(destName, testNs)
		})

		By("seeding a folder whose legacy/ manifest declares a ConfigMap the cluster runs")
		seedRenderedFolderIntoRepo(repo, testNs, writeLegacyManifestFolder(testNs, cmName), gitPath)
		applyConfigMap(testNs, cmName)

		By("a GitTarget that ignores legacy/ and a WatchRule that watches ConfigMaps")
		createGitTargetIgnoring(destName, testNs, providerName, gitPath, "main", []string{"legacy/"})
		Expect(applyFromTemplate("test/e2e/templates/manager/watchrule-configmap.tmpl", struct {
			Name            string
			Namespace       string
			DestinationName string
		}{Name: ruleName, Namespace: testNs, DestinationName: destName}, testNs)).To(Succeed())

		By("the first resync of ConfigMaps is refused, naming the ignored file and the planned one")
		waitForGitTargetGitPathRefused(destName, testNs, "WriteBoundaryRefused")
		verifyResourceCondition("gittarget", destName, testNs,
			"GitPathAccepted", "False", "WriteBoundaryRefused", "legacy/settings.yaml")
		verifyResourceCondition("gittarget", destName, testNs,
			"GitPathAccepted", "False", "WriteBoundaryRefused", "second copy")
	})
})

// writeAdoptedTeamFolder renders a folder an application team keeps: a license and docs the default
// patterns ignore, a script spec.ignoredFiles names, and a Helm chart, templates with {{ included,
// which needs no entry.
func writeAdoptedTeamFolder() string {
	GinkgoHelper()
	dir, err := os.MkdirTemp("", "gitops-reverser-e2e-ignored-files-*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(dir) })
	files := map[string]string{
		"LICENSE":                      "Apache-2.0\n",
		"docs/guide.md":                "# How the shop is deployed\n",
		"scripts/deploy.sh":            "#!/bin/sh\nkubectl apply -k .\n",
		"chart/Chart.yaml":             "apiVersion: v2\nname: shop\nversion: 0.1.0\n",
		"chart/values.yaml":            "replicas: 2\n",
		"chart/templates/_helpers.tpl": "{{- define \"shop.name\" -}}shop{{- end }}\n",
		"chart/templates/deployment.yaml": "apiVersion: apps/v1\nkind: Deployment\n" +
			"metadata:\n  name: {{ include \"shop.name\" . }}\nspec:\n  replicas: {{ .Values.replicas }}\n",
	}
	writeFolderFiles(dir, files)
	return dir
}

// writeLegacyManifestFolder renders a folder whose legacy/settings.yaml declares ConfigMap ns/name.
func writeLegacyManifestFolder(ns, name string) string {
	GinkgoHelper()
	dir, err := os.MkdirTemp("", "gitops-reverser-e2e-legacy-*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(dir) })
	writeFolderFiles(dir, map[string]string{
		"legacy/settings.yaml": "apiVersion: v1\nkind: ConfigMap\n" +
			"metadata:\n  name: " + name + "\n  namespace: " + ns + "\ndata:\n  test-key: test-value\n",
	})
	return dir
}

// writeFolderFiles writes each file, slash-relative to dir, creating its directories.
func writeFolderFiles(dir string, files map[string]string) {
	GinkgoHelper()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		Expect(os.MkdirAll(filepath.Dir(full), 0o750)).To(Succeed())
		Expect(os.WriteFile(full, []byte(content), 0o600)).To(Succeed())
	}
}
