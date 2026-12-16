// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"
)

// What people do while a slow apply runs.
//
// The other bi-directional specs edit one value around an apply of a handful of objects, which Flux
// finishes before most edits arrive. Into a cluster without API Priority and Fairness, such as a kcp
// workspace, Flux sends at most 5 requests a second for each kind. It first checks every object, two
// requests each and in the order of their names, and then writes the ones that differ
// (docs/bi-directional-flux.md, "How long an apply takes"). So a folder of slowFillers ConfigMaps gives a
// person all the time there is: one apply is
//
//	check every object (about 20 seconds) │ write the ones that differ (about 10 seconds)
//
// and the names decide the rest: "early" is checked and written first, the "late" ones last.

const (
	// slowFillers is how many ConfigMaps only make the apply slow. They carry no label the WatchRule
	// selects: each event waits for its audit fact in turn, and theirs would hold back the events the
	// spec is about.
	slowFillers = 50
	// slowApplyAtLeast is what the apply must take for the spec to have tested anything.
	slowApplyAtLeast = 15 * time.Second
	// slowApplyBudget bounds the apply, the events that wait for their grace one by one, and the Repair.
	slowApplyBudget = 6 * time.Minute

	slowAnnotation = "e2e.configbutler.ai/team"
)

// slowObject is what the spec compares of a ConfigMap: its data, and slowAnnotation when it has it.
type slowObject struct {
	Data map[string]string
	Team string
}

// slowManifest is the ConfigMap name holding object, which the WatchRule mirrors when watched.
func slowManifest(namespace, name string, object slowObject, watched bool) string {
	GinkgoHelper()
	metadata := map[string]any{"name": name, "namespace": namespace}
	if watched {
		metadata["labels"] = map[string]string{timingLabelKey: "true"}
	}
	if object.Team != "" {
		metadata["annotations"] = map[string]string{slowAnnotation: object.Team}
	}
	raw, err := yaml.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata, "data": object.Data,
	})
	Expect(err).NotTo(HaveOccurred())
	return string(raw)
}

// readSlowObject reads a ConfigMap, as JSON or YAML.
func readSlowObject(g Gomega, raw string) slowObject {
	var cm struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	g.Expect(yaml.Unmarshal([]byte(raw), &cm)).To(Succeed())
	team, kept := cm.Metadata.Annotations[slowAnnotation]
	if kept && team == "" {
		team = "(kept, empty)" // a removal must remove the key, not only its value
	}
	return slowObject{Data: cm.Data, Team: team}
}

// slowStates are the ConfigMaps names as main holds them, and as the cluster does, by name.
func (r *echoRun) slowStates(g Gomega, names []string) (map[string]slowObject, map[string]slowObject) {
	inGit, live := map[string]slowObject{}, map[string]slowObject{}
	_, err := gitRun(r.repo.CheckoutDir, "fetch", "origin", "main")
	g.Expect(err).NotTo(HaveOccurred())
	for _, name := range names {
		file, err := gitRun(r.repo.CheckoutDir, "show", "origin/main:"+r.cmFile(name))
		g.Expect(err).NotTo(HaveOccurred(), "%s is not in Git", name)
		inGit[name] = readSlowObject(g, file)
		object, err := r.liveKubectl("get", "configmap", name, "-o", "json")
		g.Expect(err).NotTo(HaveOccurred(), "%s is not on the cluster", name)
		live[name] = readSlowObject(g, object)
	}
	return inGit, live
}

// slowLive is the ConfigMap name as the cluster holds it.
func (r *echoRun) slowLive(g Gomega, name string) slowObject {
	raw, err := r.liveKubectl("get", "configmap", name, "-o", "json")
	g.Expect(err).NotTo(HaveOccurred())
	return readSlowObject(g, raw)
}

// pushFilesFromOutside writes files, by path, and pushes them in one commit the way another writer would. A
// file with no content is removed. It returns the commit that holds them on main.
func pushFilesFromOutside(repo *RepoArtifacts, files map[string]string, message string) string {
	GinkgoHelper()
	var pushed string
	Eventually(func() error {
		for _, args := range [][]string{
			{"fetch", "origin", "main"}, {"checkout", "-B", "main", "origin/main"}, {"reset", "--hard", "origin/main"},
		} {
			if out, err := gitRun(repo.CheckoutDir, args...); err != nil {
				return fmt.Errorf("git %v: %w: %s", args, err, out)
			}
		}
		if err := stageFiles(repo.CheckoutDir, files); err != nil {
			return err
		}
		if _, err := gitRun(repo.CheckoutDir, "diff", "--cached", "--quiet"); err == nil {
			// main holds them already: an earlier push landed although git reported it failed.
			pushed, err = gitRun(repo.CheckoutDir, "rev-parse", "HEAD")
			return err
		}
		for _, args := range [][]string{{"commit", "-m", message}, {"push", "origin", "HEAD:main"}} {
			if out, err := gitRun(repo.CheckoutDir, args...); err != nil {
				return fmt.Errorf("git %v: %w: %s", args, err, out)
			}
		}
		var err error
		pushed, err = gitRun(repo.CheckoutDir, "rev-parse", "HEAD")
		return err
	}, seedPushTimeout, seedPushInterval).Should(Succeed(), "the outside writer kept losing the push race")
	return strings.TrimSpace(pushed)
}

// stageFiles writes files, by path, into the checkout dir, removes those with no content, and stages them, and
// only them.
func stageFiles(dir string, files map[string]string) error {
	var written []string
	for path, content := range files {
		if content == "" {
			if out, err := gitRun(dir, "rm", "--ignore-unmatch", "--", path); err != nil {
				return fmt.Errorf("git rm %s: %w: %s", path, err, out)
			}
			continue
		}
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			return err
		}
		written = append(written, path)
	}
	if len(written) == 0 {
		return nil
	}
	_, err := gitRun(dir, append([]string{"add", "--"}, written...)...)
	return err
}

// appliesPush reports whether an operation applies a commit that holds pushed: the worker can ask for a
// tip on top of it.
func (r *echoRun) appliesPush(g Gomega, operation claimOperation, pushed string) bool {
	if operation.Commit == "" {
		return false
	}
	_, err := gitRun(r.repo.CheckoutDir, "fetch", "origin", "main")
	g.Expect(err).NotTo(HaveOccurred())
	_, err = gitRun(r.repo.CheckoutDir, "merge-base", "--is-ancestor", pushed, operation.Commit)
	return err == nil
}

// pushApplied waits until an apply of a commit that holds pushed has succeeded. Another apply, such as a
// Repair that started just before the push, does not count.
func (r *echoRun) pushApplied(pushed string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		operation := r.applier.operation(g)
		g.Expect(r.appliesPush(g, operation, pushed)).To(BeTrue(), "an apply of %s, not %s", pushed, operation.Commit)
		g.Expect(operation.Phase).To(Equal("Succeeded"))
	}, slowApplyBudget, time.Second).Should(Succeed())
}

// pushAsked waits until an apply of a commit that holds pushed is asked for.
func (r *echoRun) pushAsked(pushed string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(r.appliesPush(g, r.applier.operation(g), pushed)).To(BeTrue(), "the apply is asked for")
	}, echoApplyBudget, 250*time.Millisecond).Should(Succeed())
}

// foreignCommitApplies are how many applies for a Git-side push the claim completed, and how many of
// those took at most slowApplyAtLeast.
func foreignCommitApplies(g Gomega, namespace, claim string) (float64, float64) {
	read := func(series, le string) float64 {
		v, err := queryPrometheus(fmt.Sprintf(`sum(%s{claim_namespace=%q,claim_name=%q,reason="ForeignCommit"%s})`+
			` or vector(0)`, series, namespace, claim, le))
		g.Expect(err).NotTo(HaveOccurred())
		return v
	}
	return read("gitopsreverser_apply_duration_seconds_count", ""),
		read("gitopsreverser_apply_duration_seconds_bucket", fmt.Sprintf(`,le="%g"`, slowApplyAtLeast.Seconds()))
}

// settledForeignCommitApplies reads foreignCommitApplies once neither has changed over two scrapes, called
// after an apply succeeded: by then Prometheus holds it, and every apply before it, as the claim asks for
// no apply while another runs.
func settledForeignCommitApplies(namespace, claim string) (float64, float64) {
	GinkgoHelper()
	const twoScrapes = 12 * time.Second // the e2e Prometheus scrapes every 5 seconds
	var count, fast float64
	Eventually(func(g Gomega) {
		count, fast = foreignCommitApplies(g, namespace, claim)
		g.Consistently(func(g Gomega) {
			nowCount, nowFast := foreignCommitApplies(g, namespace, claim)
			g.Expect([]float64{nowCount, nowFast}).To(Equal([]float64{count, fast}))
		}, twoScrapes, 2*time.Second).Should(Succeed())
	}, 2*time.Minute, time.Second).Should(Succeed())
	return count, fast
}

// editsDuringASlowApply makes every edit a person makes during one slow apply, and expects each in Git and
// on the cluster once the applies are done: a changed value, a removed annotation and a renamed key on
// objects Flux has yet to reach, and an annotation removed from an object Flux just wrote.
func (r *echoRun) editsDuringASlowApply(claim string) {
	GinkgoHelper()
	team := func(value string) slowObject {
		return slowObject{Data: map[string]string{"value": value}, Team: "checkout"}
	}
	start := map[string]slowObject{
		"early-removed": team("v0"),
		"late-changed":  team("v0"),
		"late-removed":  team("v0"),
		"late-renamed":  {Data: map[string]string{"value": "v0", "old-key": "1"}, Team: "checkout"},
	}
	names := []string{"early-removed", "late-changed", "late-removed", "late-renamed"}
	fillers := func(value string) map[string]string {
		files := map[string]string{}
		for i := range slowFillers {
			name := fmt.Sprintf("filler-%02d", i)
			files[r.cmFile(name)] = slowManifest(r.testNs, name,
				slowObject{Data: map[string]string{"value": value}}, false)
		}
		return files
	}

	By("pushing the folder from the Git side, and letting Flux apply it once")
	files := fillers("f0")
	for name, object := range start {
		files[r.cmFile(name)] = slowManifest(r.testNs, name, object, true)
	}
	r.pushApplied(pushFilesFromOutside(r.repo, files, "e2e: a folder that takes Flux a while"))
	Eventually(func(g Gomega) {
		inGit, live := r.slowStates(g, names)
		g.Expect(live).To(Equal(start))
		g.Expect(inGit).To(Equal(start))
	}, slowApplyBudget, 2*time.Second).Should(Succeed())
	// The baseline holds this apply, and any before it: else one is counted with the two below.
	countBefore, fastBefore := settledForeignCommitApplies(r.testNs, claim)

	By("pushing a change to the fillers and to early-removed, and editing the late objects while Flux checks")
	files = fillers("f1")
	files[r.cmFile("early-removed")] = slowManifest(r.testNs, "early-removed", team("v1"), true)
	r.pushAsked(pushFilesFromOutside(r.repo, files, "e2e: change what Flux writes first"))
	edited := time.Now()
	r.editThroughAPI("late-changed", "v-edit")
	_, err := r.liveKubectl("annotate", "configmap", "late-removed", slowAnnotation+"-")
	Expect(err).NotTo(HaveOccurred())
	_, err = r.liveKubectl("patch", "configmap", "late-renamed", "--type=merge", "--field-manager=e2e-editor", "-p",
		`{"data":{"old-key":null,"new-key":"1"}}`)
	Expect(err).NotTo(HaveOccurred())

	By("removing the annotation of early-removed as soon as Flux wrote it, while Flux writes the fillers")
	Eventually(func(g Gomega) {
		g.Expect(r.slowLive(g, "early-removed").Data["value"]).To(Equal("v1"))
	}, slowApplyBudget, 200*time.Millisecond).Should(Succeed())
	_, err = r.liveKubectl("annotate", "configmap", "early-removed", slowAnnotation+"-")
	Expect(err).NotTo(HaveOccurred())
	AddReportEntry("Flux wrote its first object after the edits",
		time.Since(edited).Round(100*time.Millisecond).String())
	// The phase is the branch worker's own record, which it writes when it sees the apply end: read after
	// the removal returned, a phase still open means the removal reached the cluster while the apply ran,
	// which is the case under test.
	Expect(r.applier.operation(Default).Phase).NotTo(Equal("Succeeded"), "the annotation is removed during the apply")

	By("seeing Flux put the late objects back, which it checked after the edits")
	Eventually(func(g Gomega) {
		g.Expect(r.slowLive(g, "late-changed").Data["value"]).To(Equal("v0"), "the apply overwrites the edit")
	}, slowApplyBudget, 200*time.Millisecond).Should(Succeed())

	By("expecting every edit in Git and on the cluster, after the Repair, and no commit by Flux")
	want := maps.Clone(start)
	want["early-removed"] = slowObject{Data: map[string]string{"value": "v1"}}
	want["late-changed"] = team("v-edit")
	want["late-removed"] = slowObject{Data: map[string]string{"value": "v0"}}
	want["late-renamed"] = slowObject{Data: map[string]string{"value": "v0", "new-key": "1"}, Team: "checkout"}
	var inGit, live map[string]slowObject
	everywhere := func(g Gomega) {
		inGit, live = r.slowStates(g, names)
		g.Expect(inGit).To(Equal(want), "Git")
		g.Expect(live).To(Equal(want), "the cluster")
	}
	// Reported also when it fails: which edit is where is what there is to know.
	DeferCleanup(func() {
		raw, _ := json.MarshalIndent(map[string]any{"want": want, "git": inGit, "cluster": live}, "", "  ")
		AddReportEntry("Every edit at the end", string(raw))
	})
	Eventually(everywhere, slowApplyBudget, 2*time.Second).Should(Succeed())
	for _, name := range names {
		expectNoCommitBy(r.repo.CheckoutDir, r.cmFile(name), kcpFluxUser)
	}

	By("pushing another Git-side change, whose apply must bring nothing back")
	r.pushApplied(pushFilesFromOutside(r.repo, fillers("f2"), "e2e: one more change from the Git side"))
	Eventually(everywhere, slowApplyBudget, 2*time.Second).Should(Succeed())

	By("checking that the applies were slow: without it, nothing above was tested")
	Eventually(func(g Gomega) {
		count, fast := foreignCommitApplies(g, r.testNs, claim)
		g.Expect(count - countBefore).To(BeNumerically(">=", 2)) // the two pushes above
		g.Expect(fast).To(Equal(fastBefore), "neither apply took less than %s", slowApplyAtLeast)
	}, time.Minute, 2*time.Second).Should(Succeed())
}
