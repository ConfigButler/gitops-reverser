// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The CommitWindow suite checks the record GitOps Reverser keeps of each commit window
// (docs/configuration.md#commit-window-records): a write no save follows leaves a Committed window
// with no request, owned by its GitTarget, and writes that end where Git already is leave a NoChange
// window. The save's side, a request and its window naming each other, is in the Save Request suite.
//
// Not Serial: the spec owns its namespace, Gitea repo and GitTarget, so every window it reads is its
// own.
var _ = Describe("CommitWindow records", Label("commit-window-record", "audit-consumer"), Ordered, func() {
	var p windowedDeploymentPipeline

	// Long enough that two writes made back to back land in one window, short enough that a window
	// closes on its own within the assertion timeout.
	const commitWindow = "15s"

	BeforeAll(func() {
		p = setupWindowedDeploymentPipeline("commit-window-record", "e2e/commit-window-record", commitWindow)
	})

	AfterAll(func() {
		cleanupPipeline(p.ns, p.gitProvider, p.gitTarget, p.watchRule)
		cleanupNamespace(p.ns)
	})

	deployName := fmt.Sprintf("window-record-%d", GinkgoRandomSeed())

	It("records a window no save closed: committed, owned by its GitTarget, with no request", func() {
		By("creating a Deployment, which opens a window that closes on its idle timeout")
		applyScaleTestDeployment(p.ns, deployName, 0)

		var head string
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, p.repo.CheckoutDir)
			head = remoteBranchHead(g, p.repo.CheckoutDir)
			g.Expect(head).NotTo(BeEmpty(), "the window closes on its own and commits")
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("finding the window that published the commit")
		Eventually(func(g Gomega) {
			window, found := commitWindowWith(g, p.ns, func(w commitWindowRecord) bool {
				return w.Status.Commit == head
			})
			g.Expect(found).To(BeTrue(), "a CommitWindow names commit %s\n%s", head, describeCommitWindows(p.ns))
			g.Expect(window.Status.Outcome).To(Equal("Committed"))
			g.Expect(window.Status.CloseReason).To(Equal("IdleTimeout"))
			g.Expect(window.Status.CommitRequest).To(BeNil(), "no save attached to this window")
			g.Expect(window.Status.PushedAt).NotTo(BeEmpty())
			g.Expect(window.Status.WriteCount).To(BeNumerically(">=", 1))
			g.Expect(window.objectNames()).To(ContainElement(deployName))
			g.Expect(window.Spec.GitTargetRef.Name).To(Equal(p.gitTarget))
			g.Expect(window.Metadata.Name).To(HavePrefix(p.gitTarget + "-"))
			g.Expect(window.Metadata.OwnerReferences).To(ContainElement(SatisfyAll(
				HaveField("Kind", "GitTarget"), HaveField("Name", p.gitTarget))),
				"the window is owned by its GitTarget, so deleting the target deletes its windows")
			g.Expect(window.Metadata.Annotations).To(HaveKey("configbutler.ai/delete-after"))
			g.Expect(window.Metadata.Annotations).To(HaveKey("configbutler.ai/commit-window-id"))
			g.Expect(window.condition("Ready")).To(Equal("True/Committed"))
			g.Expect(window.condition("Stalled")).To(Equal("False/Committed"))
			if !configuredAuthorModeEnabled() {
				g.Expect(window.Status.Author.Attribution).To(Equal("Resolved"))
				g.Expect(window.Status.Author.Username).NotTo(BeEmpty())
			}
		}, time.Minute, 2*time.Second).Should(Succeed())
	})

	It("records a window whose writes end where Git already is as NoChange", func() {
		var head string
		Eventually(func(g Gomega) {
			pullLatestRepoState(g, p.repo.CheckoutDir)
			head = remoteBranchHead(g, p.repo.CheckoutDir)
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("labelling the Deployment and taking the label off again, inside one window")
		_, err := kubectlRunInNamespace(p.ns, "label", "deployment", deployName, "e2e-window-record=transient")
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectlRunInNamespace(p.ns, "label", "deployment", deployName, "e2e-window-record-")
		Expect(err).NotTo(HaveOccurred())

		By("waiting for that window to end NoChange")
		Eventually(func(g Gomega) {
			window, found := commitWindowWith(g, p.ns, func(w commitWindowRecord) bool {
				return w.Status.Outcome == "NoChange" && slices.Contains(w.objectNames(), deployName)
			})
			g.Expect(found).To(BeTrue(), "a NoChange window holds the Deployment\n%s", describeCommitWindows(p.ns))
			g.Expect(window.Status.Commit).To(BeEmpty(), "a window that changed nothing has no commit")
			g.Expect(window.Status.WriteCount).To(BeNumerically(">=", 2), "both writes joined the one window")
			g.Expect(window.condition("Ready")).To(Equal("True/NoChange"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		Consistently(func(g Gomega) {
			pullLatestRepoState(g, p.repo.CheckoutDir)
			g.Expect(remoteBranchHead(g, p.repo.CheckoutDir)).To(Equal(head), "nothing was committed")
		}, 5*time.Second, time.Second).Should(Succeed())
	})
})

// commitWindowRecord is the part of a CommitWindow these specs read.
type commitWindowRecord struct {
	Metadata struct {
		Name            string            `json:"name"`
		Annotations     map[string]string `json:"annotations"`
		OwnerReferences []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		GitTargetRef struct {
			Name string `json:"name"`
		} `json:"gitTargetRef"`
	} `json:"spec"`
	Status struct {
		Author struct {
			Username    string `json:"username"`
			Attribution string `json:"attribution"`
		} `json:"author"`
		WriteCount    int    `json:"writeCount"`
		CloseReason   string `json:"closeReason"`
		Outcome       string `json:"outcome"`
		Commit        string `json:"commit"`
		PushedAt      string `json:"pushedAt"`
		CommitRequest *struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
			UID       string `json:"uid"`
		} `json:"commitRequest"`
		Objects []struct {
			Name string `json:"name"`
		} `json:"objects"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
			Reason string `json:"reason"`
		} `json:"conditions"`
	} `json:"status"`
}

// condition is "<status>/<reason>" of the window's condition conditionType, or empty.
func (w commitWindowRecord) condition(conditionType string) string {
	for _, c := range w.Status.Conditions {
		if c.Type == conditionType {
			return c.Status + "/" + c.Reason
		}
	}
	return ""
}

// objectNames are the names of the objects the window recorded.
func (w commitWindowRecord) objectNames() []string {
	names := make([]string, 0, len(w.Status.Objects))
	for _, object := range w.Status.Objects {
		names = append(names, object.Name)
	}
	return names
}

// commitWindows reads every CommitWindow in namespace.
func commitWindows(g Gomega, namespace string) []commitWindowRecord {
	out, err := kubectlRunInNamespace(namespace, "get", "commitwindows", "-o", "json")
	g.Expect(err).NotTo(HaveOccurred(), "list the CommitWindows of %s", namespace)
	var list struct {
		Items []commitWindowRecord `json:"items"`
	}
	g.Expect(json.Unmarshal([]byte(out), &list)).To(Succeed())
	return list.Items
}

// commitWindowWith returns the first CommitWindow in namespace that matches.
func commitWindowWith(g Gomega, namespace string, match func(commitWindowRecord) bool) (commitWindowRecord, bool) {
	for _, window := range commitWindows(g, namespace) {
		if match(window) {
			return window, true
		}
	}
	return commitWindowRecord{}, false
}

// commitWindowNamed reads the CommitWindow name in namespace.
func commitWindowNamed(g Gomega, namespace, name string) commitWindowRecord {
	out, err := kubectlRunInNamespace(namespace, "get", "commitwindow", name, "-o", "json")
	g.Expect(err).NotTo(HaveOccurred(), "read CommitWindow %s/%s", namespace, name)
	var window commitWindowRecord
	g.Expect(json.Unmarshal([]byte(out), &window)).To(Succeed())
	return window
}

// describeCommitWindows is the table kubectl prints of namespace's CommitWindows, for a failure report.
func describeCommitWindows(namespace string) string {
	out, err := kubectlRunInNamespace(namespace, "get", "commitwindows", "-o", "wide")
	if err != nil {
		return "CommitWindows: " + err.Error()
	}
	return "CommitWindows:\n" + strings.TrimSpace(out)
}
