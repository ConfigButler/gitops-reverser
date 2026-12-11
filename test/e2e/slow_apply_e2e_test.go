// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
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
	// selects: each event of a kcp workspace waits out the attribution grace, and theirs would hold back
	// the events the spec is about.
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
	return slowObject{Data: cm.Data, Team: cm.Metadata.Annotations[slowAnnotation]}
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

// pushFilesFromOutside writes files, by path, and pushes them in one commit the way another writer would.
func pushFilesFromOutside(repo *RepoArtifacts, files map[string]string, message string) {
	GinkgoHelper()
	Eventually(func() error {
		for _, args := range [][]string{
			{"fetch", "origin", "main"}, {"checkout", "-B", "main", "origin/main"}, {"reset", "--hard", "origin/main"},
		} {
			if out, err := gitRun(repo.CheckoutDir, args...); err != nil {
				return fmt.Errorf("git %v: %w: %s", args, err, out)
			}
		}
		for path, content := range files {
			full := filepath.Join(repo.CheckoutDir, path)
			if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
				return err
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				return err
			}
		}
		for _, args := range [][]string{{"add", "-A"}, {"commit", "-m", message}, {"push", "origin", "HEAD:main"}} {
			if out, err := gitRun(repo.CheckoutDir, args...); err != nil {
				return fmt.Errorf("git %v: %w: %s", args, err, out)
			}
		}
		return nil
	}, seedPushTimeout, seedPushInterval).Should(Succeed(), "the outside writer kept losing the push race")
}

// applyDone waits until the applier has no apply running, and returns the operation that ended last.
func (r *echoRun) applyDone() claimOperation {
	GinkgoHelper()
	var last claimOperation
	Eventually(func(g Gomega) {
		last = r.applier.operation(g)
		g.Expect(last.Phase).To(Equal("Succeeded"), "the apply of %s for %s", last.Commit, last.Reason)
	}, slowApplyBudget, time.Second).Should(Succeed())
	return last
}

// applyAsked waits until another apply is asked for than the one of token.
func (r *echoRun) applyAsked(token string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(r.applier.operation(g).Token).NotTo(Equal(token), "the apply is asked for")
	}, echoApplyBudget, 250*time.Millisecond).Should(Succeed())
}

// foreignCommitApplies are how many applies for a Git-side push the claim completed, and the seconds they
// took together.
func foreignCommitApplies(g Gomega, namespace, claim string) (float64, float64) {
	read := func(series string) float64 {
		v, err := queryPrometheus(fmt.Sprintf(`sum(%s{claim_namespace=%q,`+
			`claim_name=%q,reason="ForeignCommit"}) or vector(0)`, series, namespace, claim))
		g.Expect(err).NotTo(HaveOccurred())
		return v
	}
	return read("gitopsreverser_apply_duration_seconds_count"), read("gitopsreverser_apply_duration_seconds_sum")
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
	token := r.applier.operation(Default).Token
	files := fillers("f0")
	for name, object := range start {
		files[r.cmFile(name)] = slowManifest(r.testNs, name, object, true)
	}
	pushFilesFromOutside(r.repo, files, "e2e: a folder that takes Flux a while")
	r.applyAsked(token)
	Eventually(func(g Gomega) {
		inGit, live := r.slowStates(g, names)
		g.Expect(live).To(Equal(start))
		g.Expect(inGit).To(Equal(start))
	}, slowApplyBudget, 2*time.Second).Should(Succeed())
	token = r.applyDone().Token
	countBefore, sumBefore := foreignCommitApplies(Default, r.testNs, claim)

	By("pushing a change to the fillers and to early-removed, and editing the late objects while Flux checks")
	files = fillers("f1")
	files[r.cmFile("early-removed")] = slowManifest(r.testNs, "early-removed", team("v1"), true)
	pushFilesFromOutside(r.repo, files, "e2e: change what Flux writes first")
	r.applyAsked(token)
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
	Expect(r.applier.operation(Default).Phase).NotTo(Equal("Succeeded"), "the annotation is removed during the apply")

	By("seeing Flux put the late objects back, which it checked after the edits")
	Eventually(func(g Gomega) {
		g.Expect(r.slowLive(g, "late-changed").Data["value"]).To(Equal("v0"), "the apply overwrites the edit")
	}, slowApplyBudget, 200*time.Millisecond).Should(Succeed())

	By("expecting every edit in Git and on the cluster, after the Repair")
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

	By("pushing another Git-side change, whose apply must bring nothing back")
	token = r.applyDone().Token
	pushFilesFromOutside(r.repo, fillers("f2"), "e2e: one more change from the Git side")
	r.applyAsked(token)
	r.applyDone()
	Eventually(everywhere, slowApplyBudget, 2*time.Second).Should(Succeed())

	By("checking that the applies were slow: without it, nothing above was tested")
	Eventually(func(g Gomega) {
		count, sum := foreignCommitApplies(g, r.testNs, claim)
		g.Expect(count - countBefore).To(BeNumerically(">=", 2)) // the two pushes above
		g.Expect((sum - sumBefore) / (count - countBefore)).To(BeNumerically(">=", slowApplyAtLeast.Seconds()))
	}, time.Minute, 2*time.Second).Should(Succeed())
}
