// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getsops/sops/v3/cmd/sops/formats"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// A request that says what its push changed has that merged into the objects there are: an edit made through the
// Kubernetes API is never written over.

const testNamespace = "shop"

// pushed is a folder of one kind of object before a push and after it, in a namespace of its own.
type pushed struct {
	*fixture

	faults *faults
	git    map[string]string
	// known is what the operator would send: each object as it was when Git had the same.
	known map[string]*unstructured.Unstructured
	// unfinished are the objects that a run that failed wrote a part of a push to.
	unfinished map[string]protocol.Unfinished
}

// inSync is a folder that was applied: the cluster has what Git has.
func inSync(t *testing.T, files map[string]string) *pushed {
	t.Helper()
	p := &pushed{fixture: newFixture(t, testNamespace, true), faults: &faults{}}
	p.git = p.folder(files)
	p.withFaults(p.faults)
	run := p.run(p.git)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	p.known = map[string]*unstructured.Unstructured{}
	for name, content := range files {
		p.gitHasTheClusters(name, content)
	}
	return p
}

// folder is the fixture's folder with manifests in it, by object name.
func (p *pushed) folder(manifests map[string]string) map[string]string {
	names := slices.Sorted(maps.Keys(manifests))
	files := map[string]string{}
	for i, name := range names {
		names[i] = name + ".yaml"
		files["apps/web/"+names[i]] = manifests[name]
	}
	files["apps/web/kustomization.yaml"] = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
		"namespace: " + p.ns + "\nresources: [" + strings.Join(names, ", ") + "]\n"
	return files
}

// gitHasTheClusters notes that Git has the named object as the cluster has it now. Content is any manifest of it.
func (p *pushed) gitHasTheClusters(name, content string) {
	p.t.Helper()
	if strings.Contains(content, "kind: Secret") {
		return // GitOps Reverser keeps none
	}
	p.known[name] = p.get(content)
}

// get reads the object a manifest describes; nil when it is not there.
func (p *pushed) get(content string) *unstructured.Unstructured {
	p.t.Helper()
	u := p.object(content)
	err := p.env.client.Get(context.Background(), client.ObjectKeyFromObject(u), u)
	if client.IgnoreNotFound(err) != nil {
		require.NoError(p.t, err)
	}
	if err != nil {
		return nil
	}
	return u
}

func (p *pushed) object(content string) *unstructured.Unstructured {
	p.t.Helper()
	u := &unstructured.Unstructured{Object: fromYAML(p.t, content)}
	u.SetNamespace(p.ns)
	return u
}

// edits changes the object a manifest describes through the API, as kubectl does.
func (p *pushed) edits(content string, value any, path ...string) {
	p.t.Helper()
	u := p.get(content)
	require.NoError(p.t, unstructured.SetNestedField(u.Object, value, path...))
	require.NoError(p.t, p.env.client.Update(context.Background(), u, client.FieldOwner("kubectl-edit")))
}

func (p *pushed) deletes(content string) {
	p.t.Helper()
	require.NoError(p.t, p.env.client.Delete(context.Background(), p.object(content)))
}

func (p *pushed) creates(content string) {
	p.t.Helper()
	require.NoError(p.t, p.env.client.Create(context.Background(), p.object(content), client.FieldOwner("kubectl")))
}

// push has the applier apply a commit that makes the folder hold manifests, with what it changed. Git has them then.
func (p *pushed) push(manifests map[string]string) protocol.Run {
	p.t.Helper()
	after := p.folder(manifests)
	run, err := p.applier.Run(context.Background(), p.pushRequest(after), nil)
	require.NoError(p.t, err)
	p.git = after
	return run
}

func (p *pushed) pushRequest(after map[string]string) protocol.Request {
	p.t.Helper()
	req := p.request(after)
	req.Before = map[string][]byte{}
	for path, content := range p.git {
		if now, held := after[path]; !held || now != content {
			req.Before[path] = []byte(content)
		}
	}
	for path := range after {
		if _, had := p.git[path]; !had {
			req.Before[path] = nil
		}
	}
	for name, known := range p.known {
		if known == nil {
			continue
		}
		unfinished, partly := p.unfinished[name]
		if _, touched := req.Before["apps/web/"+name+".yaml"]; !touched && !partly {
			continue
		}
		if partly {
			req.Unfinished = append(req.Unfinished, unfinished)
		}
		sent := known.DeepCopy()
		sent.SetManagedFields(nil)
		unstructured.RemoveNestedField(sent.Object, "status")
		raw, err := json.Marshal(sent.Object)
		require.NoError(p.t, err)
		req.Known = append(req.Known, raw)
	}
	// As over HTTP: null and an empty object are not the same.
	raw, err := json.Marshal(req)
	require.NoError(p.t, err)
	var sent protocol.Request
	require.NoError(p.t, json.Unmarshal(raw, &sent))
	return sent
}

// follows notes that GitOps Reverser follows an object whose content it does not know: one that Git did not have, or an
// encrypted one.
func (p *pushed) follows(name, content string) {
	p.t.Helper()
	if p.known[name] != nil {
		return
	}
	u := p.object(content)
	p.known[name] = objectNamedBy(*refOf(u))
	if live := p.get(content); live != nil {
		p.known[name].SetUID(live.GetUID())
	}
}

// failsHalfway pushes manifests, which are written but for the object b. As GitOps Reverser does, the next request then says
// what Git and the cluster agree on, as the answer has it, beside what they agreed on at the last commit that was applied.
func (p *pushed) failsHalfway(manifests map[string]string) {
	p.t.Helper()
	git := p.git
	p.faults.add("configmaps", "b", forbidden)
	run := p.push(manifests)
	require.Equal(p.t, protocol.CauseWriteRefused, run.Cause, run.Reason)
	p.git, p.unfinished = git, map[string]protocol.Unfinished{}
	for _, agreed := range run.Agreed {
		name := agreed.Object.Name
		was := p.known[name]
		if was == nil {
			was = objectNamedBy(agreed.Object)
		}
		known, err := was.MarshalJSON()
		require.NoError(p.t, err)
		p.unfinished[name] = protocol.Unfinished{Known: known, Wanted: agreed.Wanted}
		now := objectNamedBy(agreed.Object)
		now.SetUID(types.UID(agreed.UID))
		if agreed.Content != nil {
			now = &unstructured.Unstructured{}
			require.NoError(p.t, now.UnmarshalJSON(agreed.Content))
		}
		p.known[name] = now
	}
}

func objectNamedBy(ref protocol.ObjectRef) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetAPIVersion(ref.APIVersion)
	u.SetKind(ref.Kind)
	u.SetNamespace(ref.Namespace)
	u.SetName(ref.Name)
	return u
}

func (p *pushed) succeeds(run protocol.Run, kept ...protocol.Kept) {
	p.t.Helper()
	require.Equal(p.t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	for i := range kept {
		kept[i].Object.Namespace = p.ns
	}
	require.Equal(p.t, kept, run.Kept)
}

// keptFields is an object where an edit won in those fields.
func keptFields(apiVersion, kind, name string, fields ...string) protocol.Kept {
	return protocol.Kept{Object: protocol.ObjectRef{APIVersion: apiVersion, Kind: kind, Name: name},
		Reason: protocol.KeptFieldsEdited, Fields: fields}
}

func fromYAML(t *testing.T, content string) map[string]any {
	t.Helper()
	u := &unstructured.Unstructured{}
	raw, err := yaml.YAMLToJSON([]byte(content))
	require.NoError(t, err)
	require.NoError(t, u.UnmarshalJSON(raw))
	return u.Object
}

func configMapOf(name, data string) string {
	return fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: %s}\ndata: {%s}\n", name, data)
}

func deployment(image, rest string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  %s
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      containers:
        - name: web
          image: %s
          env: [{name: COLOR, value: blue}]
`, rest, image)
}

func dataOf(u *unstructured.Unstructured) map[string]any {
	data, _, _ := unstructured.NestedMap(u.Object, "data")
	return data
}

// containerOf is the first container of a Deployment.
func containerOf(u *unstructured.Unstructured) map[string]any {
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "containers")
	return containers[0].(map[string]any)
}

func TestPush_ToAnObjectThatNobodyEdited(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1', b: '1'")})
	run := p.push(map[string]string{"a": configMapOf("a", "a: '1', b: '9'")})
	p.succeeds(run)
	require.Len(t, run.Written, 1)
	live := p.get(configMapOf("a", ""))
	require.Equal(t, map[string]any{"a": "1", "b": "9"}, dataOf(live))
	require.Equal(t, live.GetResourceVersion(), run.Written[0].Version)
}

func TestPush_ToOtherFieldsThanAnEditKeepsBoth(t *testing.T) {
	p := inSync(t, map[string]string{"web": deployment("nginx:1", "")})
	web := deployment("nginx:1", "")
	p.edits(web, []any{map[string]any{"name": "web", "image": "nginx:1", "env": []any{
		map[string]any{"name": "COLOR", "value": "red"}, map[string]any{"name": "SIZE", "value": "xl"},
	}}}, "spec", "template", "spec", "containers")
	p.succeeds(p.push(map[string]string{"web": deployment("nginx:2", "")}))
	got := containerOf(p.get(web))
	require.Equal(t, "nginx:2", got["image"])
	require.Equal(
		t,
		[]any{map[string]any{"name": "COLOR", "value": "red"}, map[string]any{"name": "SIZE", "value": "xl"}},
		got["env"],
	)
}

func TestPush_ToTheFieldOfAnEditKeepsTheEditAndWritesTheRest(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1', b: '1'")})
	p.edits(configMapOf("a", ""), "2", "data", "a")
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9', b: '9'")})
	p.succeeds(run, keptFields("v1", "ConfigMap", "a", "data.a"))
	require.Equal(t, map[string]any{"a": "2", "b": "9"}, dataOf(p.get(configMapOf("a", ""))))

	raw, err := json.Marshal(run.Kept)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`[{"object":{"apiVersion":"v1","kind":"ConfigMap","namespace":%q,"name":"a"},
		"reason":"FieldsEdited","fields":["data.a"]}]`, p.ns), string(raw))
}

// Nothing of the push is left to write then.
func TestPush_OfOneFieldThatWasEditedWritesNothing(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.edits(configMapOf("a", ""), "2", "data", "a")
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9'")})
	p.succeeds(run, keptFields("v1", "ConfigMap", "a", "data.a"))
	require.Empty(t, run.Written)
}

func TestPush_ToAnObjectThatWasDeletedLeavesItDeleted(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.deletes(configMapOf("a", ""))
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9'")})
	p.succeeds(run, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Name: "a"},
		Reason: protocol.KeptDeleted})
	require.Nil(t, p.get(configMapOf("a", "")))
}

// A finalizer holds it: it is being deleted, and a write would be lost with it.
func TestPush_ToAnObjectThatIsBeingDeletedLeavesIt(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.edits(configMapOf("a", ""), []any{"example.com/hold"}, "metadata", "finalizers")
	p.deletes(configMapOf("a", ""))
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9'")})
	p.succeeds(run, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Name: "a"},
		Reason: protocol.KeptDeleted})
	require.Equal(t, map[string]any{"a": "1"}, dataOf(p.get(configMapOf("a", ""))))
	p.edits(configMapOf("a", ""), []any{}, "metadata", "finalizers")
}

func TestPush_ToAnObjectThatWasMadeAgainLeavesItAsItIs(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.deletes(configMapOf("a", ""))
	p.creates(configMapOf("a", "c: '3'"))
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9'")})
	p.succeeds(run, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Name: "a"},
		Reason: protocol.KeptRecreated})
	require.Empty(t, run.Written)
	require.Equal(t, map[string]any{"c": "3"}, dataOf(p.get(configMapOf("a", ""))))
}

// The file is gone from Git, and the object stays. It is still the applier's, so a second deletion takes it away.
func TestPush_ThatDeletesAnEditedObjectKeepsIt(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.edits(a, "2", "data", "a")
	run := p.push(nil)
	p.succeeds(run, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Name: "a"},
		Reason: protocol.KeptNotDeleted})
	require.Empty(t, run.Deleted)
	require.Equal(t, map[string]any{"a": "2"}, dataOf(p.get(a)))

	// GitOps Reverser puts the file back, with the edit in it, and somebody deletes it again.
	p.git = p.folder(map[string]string{"a": configMapOf("a", "a: '2'")})
	p.gitHasTheClusters("a", a)
	run = p.push(nil)
	p.succeeds(run)
	require.Len(t, run.Deleted, 1)
	require.Nil(t, p.get(a))
}

// A new status is no edit, and neither is what a controller notes in an annotation.
func TestPush_ThatDeletesAnObjectNobodyEditedDeletesIt(t *testing.T) {
	web := deployment("nginx:1", "")
	p := inSync(t, map[string]string{"web": web, "a": configMapOf("a", "a: '1'")})
	p.edits(web, "2", "metadata", "annotations", "deployment.kubernetes.io/revision")
	u := p.get(web)
	require.NoError(t, unstructured.SetNestedField(u.Object, int64(1), "status", "observedGeneration"))
	require.NoError(t, p.env.client.Status().Update(context.Background(), u))

	run := p.push(map[string]string{"a": configMapOf("a", "a: '1'")})
	p.succeeds(run)
	require.Equal(t, []string{string(u.GetUID())}, run.Deleted)
	require.Nil(t, p.get(web))
}

func TestPush_ThatAddsAnObjectCreatesIt(t *testing.T) {
	a, b := configMapOf("a", "a: '1'"), configMapOf("b", "b: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.known["b"] = p.object("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: b}\n") // it was not in the cluster
	run := p.push(map[string]string{"a": a, "b": b})
	p.succeeds(run)
	require.Len(t, run.Written, 1)
	live := p.get(b)
	require.Equal(t, map[string]any{"b": "1"}, dataOf(live))
	require.Equal(t, "test/web", live.GetAnnotations()[protocol.OwnerAnnotation])
}

// Somebody deleted the object through the API, and GitOps Reverser its file. The inventory still lists the object, and
// that is no reason to leave it out when a push adds it again.
func TestPush_ThatAddsAnObjectAgainAfterItWasDeletedCreatesIt(t *testing.T) {
	for name, a := range map[string]string{"a ConfigMap": configMapOf("a", "a: '1'"), "a Secret": secret("a: b")} {
		t.Run(name, func(t *testing.T) {
			p := inSync(t, map[string]string{"a": a})
			p.deletes(a)
			p.git = p.folder(nil)
			if p.known["a"] != nil {
				p.known["a"] = p.object("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n")
			}
			run := p.push(map[string]string{"a": a})
			p.succeeds(run)
			require.Len(t, run.Written, 1)
			require.NotNil(t, p.get(a))
		})
	}
}

// The inventory is stored in the FolderApplier's status, so what is gone may not stay in it.
func TestPush_ForgetsAnObjectThatIsGoneFromGitAndTheCluster(t *testing.T) {
	a, b := configMapOf("a", "a: '1'"), configMapOf("b", "b: '1'")
	p := inSync(t, map[string]string{"a": a, "b": b})
	p.deletes(a)
	p.git = p.folder(map[string]string{"b": b})
	p.succeeds(p.push(map[string]string{"b": configMapOf("b", "b: '9'")}))
	st, err := p.store.Load(context.Background())
	require.NoError(t, err)
	require.Len(t, st.Inventory, 1)
	require.Equal(t, "b", st.Inventory[0].Name)
}

// Somebody makes the same object through the API before the push is applied, or while it is.
func TestPush_ThatAddsAnObjectSomebodyMadeAsWellKeepsBoth(t *testing.T) {
	b := configMapOf("b", "a: '9', b: '9'")
	for name, during := range map[string]bool{"before the apply": false, "during the apply": true} {
		t.Run(name, func(t *testing.T) {
			p := inSync(t, nil)
			p.known["b"] = p.object("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: b}\n")
			byHand := func() { p.creates(configMapOf("b", "a: '2', c: '2'")) }
			if during {
				p.faults.add("configmaps", "b", meanwhile(byHand))
			} else {
				byHand()
			}
			p.succeeds(p.push(map[string]string{"b": b}), keptFields("v1", "ConfigMap", "b", "data.a"))
			require.Equal(t, map[string]any{"a": "2", "b": "9", "c": "2"}, dataOf(p.get(b)))
		})
	}
}

// The folder holds an edited object, a deleted one, and one that is as Git has it, and the push is to another.
func TestPush_SendsNothingForTheObjectsItDidNotChange(t *testing.T) {
	a, b, c := configMapOf("a", "a: '1'"), configMapOf("b", "b: '1'"), configMapOf("c", "c: '1'")
	p := inSync(t, map[string]string{"a": a, "b": b, "c": c, "d": configMapOf("d", "d: '1'")})
	p.edits(a, "2", "data", "a")
	p.deletes(b)
	requests := p.counted(p.faults)
	run := p.push(map[string]string{"a": a, "b": b, "c": c, "d": configMapOf("d", "d: '9'")})
	p.succeeds(run)
	require.Equal(t, 1, requests.writes)
	require.Equal(t, 1, requests.dryRuns)
	require.Equal(t, map[string]any{"a": "2"}, dataOf(p.get(a)))
	require.Nil(t, p.get(b))
}

// The metrics count an object the push did not touch as unchanged, and one that stays deleted not at all.
func TestPush_CountsWhatWasDoneWithEachObject(t *testing.T) {
	a, b, c := configMapOf("a", "a: '1'"), configMapOf("b", "b: '1'"), configMapOf("c", "c: '1'")
	p := inSync(t, map[string]string{"a": a, "b": b, "c": c, "d": configMapOf("d", "d: '1'")})
	p.deletes(b)
	counts := p.counts()
	p.push(map[string]string{"a": configMapOf("a", "a: '9'"), "b": configMapOf("b", "b: '9'"), "c": c})
	objects, _ := counts.read()
	require.Equal(t, map[string]float64{"updated": 1, "unchanged": 1, "deleted": 1}, objects)
}

// An edit that is made after the object was read: the write is refused, and made again from the push, with the edit.
func TestPush_AnEditDuringTheApplyIsNeverWrittenOver(t *testing.T) {
	a := configMapOf("a", "a: '1', b: '1', c: '1'")
	p := inSync(t, map[string]string{"a": a})
	edits := []func(){
		func() { p.edits(a, "2", "data", "a") },
		func() { p.edits(a, "2", "data", "b") },
		func() { p.edits(a, "new", "metadata", "labels", "team") },
	}
	for _, edit := range edits {
		p.faults.add("configmaps", "a", meanwhile(edit))
	}
	run := p.push(map[string]string{"a": configMapOf("a", "a: '1', b: '9', c: '9'")})
	p.succeeds(run, keptFields("v1", "ConfigMap", "a", "data.b"))
	require.Len(t, run.Written, 1)
	live := p.get(a)
	require.Equal(t, map[string]any{"a": "2", "b": "2", "c": "9"}, dataOf(live))
	require.Equal(t, "new", live.GetLabels()["team"])
}

func TestPush_FailsForAnObjectThatKeepsChanging(t *testing.T) {
	a := configMapOf("a", "a: '1', b: '1'")
	p := inSync(t, map[string]string{"a": a})
	for i := range writeRetries + 1 {
		p.faults.add("configmaps", "a", meanwhile(func() { p.edits(a, strconv.Itoa(i+2), "data", "a") }))
	}
	run := p.push(map[string]string{"a": configMapOf("a", "a: '1', b: '9'")})
	require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
	require.Equal(t, map[string]any{"a": strconv.Itoa(writeRetries + 2), "b": "1"}, dataOf(p.get(a)))
}

// An edit that comes after the dry run sets the only field of the push, so nothing is left to write. The object is still
// the applier's: it is deleted once its file is.
func TestPush_AnEditThatLeavesNothingToWriteKeepsTheObjectInTheInventory(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.faults.add("configmaps", "a", meanwhile(func() { p.edits(a, "2", "data", "a") }))
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9'")})
	p.succeeds(run, keptFields("v1", "ConfigMap", "a", "data.a"))
	require.Empty(t, run.Written)

	p.git = p.folder(map[string]string{"a": configMapOf("a", "a: '2'")})
	p.gitHasTheClusters("a", a)
	deleted := p.push(nil)
	p.succeeds(deleted)
	require.Len(t, deleted.Deleted, 1)
}

func TestPush_OfAFinalizerAloneIsWritten(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.succeeds(
		p.push(map[string]string{"a": strings.Replace(a, "{name: a}", "{name: a, finalizers: [example.com/hold]}", 1)}),
	)
	require.Equal(t, []string{"example.com/hold"}, p.get(a).GetFinalizers())
	p.edits(a, []any{}, "metadata", "finalizers")
}

// The push encrypts a file that was plain, so there is a whole known version of the object, and that is used. Compared
// with the file, the default of replicas would look like an edit.
func TestPush_ThatEncryptsAPlainFileIsComparedWithTheKnownVersion(t *testing.T) {
	pair := newKeyPair(t)
	p := inSync(t, map[string]string{"web": deployment("nginx:1", "")})
	p.decrypting(pair.private)
	after := deployment("nginx:1", "replicas: 3")
	p.succeeds(p.push(map[string]string{"web": encryptFor(t, pair.public, after, formats.Yaml, "^env$")}))
	replicas, _, _ := unstructured.NestedInt64(p.get(after).Object, "spec", "replicas")
	require.Equal(t, int64(3), replicas)
}

// An object that is not followed is read at the version the inventory has, and not at that of its last file, which the
// cluster may no longer serve.
func TestPush_ThatDeletesAnObjectThatIsNotFollowedReadsItAsTheInventoryHasIt(t *testing.T) {
	gone := &unstructured.Unstructured{Object: fromYAML(t,
		"apiVersion: test.configbutler.ai/v1beta1\nkind: Menu\nmetadata: {name: lunch}\n")}
	push, err := newPush([]*unstructured.Unstructured{gone}, nil, nil, lastKnown{encrypted: isSecret})
	require.NoError(t, err)
	c, removed := push.removes(InventoryEntry{APIVersion: "test.configbutler.ai/v1", Kind: "Menu", Name: "lunch"})
	require.True(t, removed)
	require.Empty(t, c.apiVersion)
}

// Somebody deletes the object after it was read.
func TestPush_AnObjectDeletedDuringTheApplyStaysDeleted(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.faults.add("configmaps", "a", meanwhile(func() { p.deletes(a) }))
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9'")})
	p.succeeds(run, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Name: "a"},
		Reason: protocol.KeptDeleted})
	require.Nil(t, p.get(a))
}

// An edit after the check of an object that the push deletes: the delete is refused, and the object checked again.
func TestPush_AnEditDuringTheDeletionKeepsTheObject(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.faults.addDelete("a", meanwhile(func() { p.edits(a, "2", "data", "a") }))
	run := p.push(nil)
	p.succeeds(run, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Name: "a"},
		Reason: protocol.KeptNotDeleted})
	require.NotNil(t, p.get(a))
}

func autoscaler(lowest int) string {
	return fmt.Sprintf(`apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: web}
spec:
  scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: web}
  minReplicas: %d
  maxReplicas: 10
`, lowest)
}

// Each is fine without the other. Nothing of the push is written, also not to another object.
func TestPush_RefusedTogetherWithAnEditLeavesTheClusterAsItIs(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"web": autoscaler(1), "a": a})
	p.edits(autoscaler(1), int64(3), "spec", "maxReplicas")
	before := p.get(autoscaler(1)).GetResourceVersion()
	run := p.push(map[string]string{"web": autoscaler(5), "a": configMapOf("a", "a: '9'")})
	require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
	require.Contains(t, run.Reason, "HorizontalPodAutoscaler/"+p.ns+"/web dry run failed")
	require.Contains(t, run.Reason, "maxReplicas")
	require.Empty(t, run.Written)
	require.Equal(t, before, p.get(autoscaler(1)).GetResourceVersion())
	require.Equal(t, map[string]any{"a": "1"}, dataOf(p.get(a)))
}

// The API server filled in replicas: 1 and strategy, and nobody set them.
func TestPush_OfAFieldThatHadItsDefaultIsWritten(t *testing.T) {
	p := inSync(t, map[string]string{"web": deployment("nginx:1", "")})
	p.succeeds(p.push(map[string]string{"web": deployment("nginx:1", "replicas: 3")}))
	replicas, _, _ := unstructured.NestedInt64(p.get(deployment("", "")).Object, "spec", "replicas")
	require.Equal(t, int64(3), replicas)
}

// An autoscaler scales a Deployment whose file says nothing of replicas. That is no conflict with a push of an image.
func TestPush_LeavesAFieldThatTheFileDoesNotHold(t *testing.T) {
	web := deployment("nginx:1", "")
	p := inSync(t, map[string]string{"web": web})
	p.edits(web, int64(5), "spec", "replicas")
	p.succeeds(p.push(map[string]string{"web": deployment("nginx:2", "")}))
	live := p.get(web)
	replicas, _, _ := unstructured.NestedInt64(live.Object, "spec", "replicas")
	require.Equal(t, int64(5), replicas)
	require.Equal(t, "nginx:2", containerOf(live)["image"])
}

// Alice's edit is in Git already, and then somebody pushes another value of that field.
func TestPush_AfterTheEditReachedGitWins(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.edits(configMapOf("a", ""), "2", "data", "a")
	p.git = p.folder(map[string]string{"a": configMapOf("a", "a: '2'")})
	p.gitHasTheClusters("a", configMapOf("a", ""))
	p.succeeds(p.push(map[string]string{"a": configMapOf("a", "a: '9'")}))
	require.Equal(t, map[string]any{"a": "9"}, dataOf(p.get(configMapOf("a", ""))))
}

// kubectl made the field, so kubectl holds it. Nothing is taken over: the push says that it is gone.
func TestPush_RemovesAFieldThatKubectlHolds(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.edits(configMapOf("a", ""), "2", "data", "b")
	p.git = p.folder(map[string]string{"a": configMapOf("a", "a: '1', b: '2'")})
	p.gitHasTheClusters("a", configMapOf("a", ""))
	run := p.push(map[string]string{"a": configMapOf("a", "a: '1'")})
	p.succeeds(run)
	require.Len(t, run.Written, 1)
	require.Equal(t, map[string]any{"a": "1"}, dataOf(p.get(configMapOf("a", ""))))
}

// A request that does not say what its push changed comes after one that did. A field that left Git leaves the cluster
// all the same, though the applier set it with a merge.
func TestPush_AFieldSetByAMergeIsRemovedByAWholeApply(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.succeeds(p.push(map[string]string{"a": configMapOf("a", "a: '1', b: '9'")}))
	run := p.run(p.folder(map[string]string{"a": configMapOf("a", "a: '1'")}))
	p.succeeds(run)
	require.Equal(t, map[string]any{"a": "1"}, dataOf(p.get(configMapOf("a", ""))))
}

// GitOps Reverser does not follow every type of a folder: no edit of such an object reaches Git, so Git's version is
// written, and its file's deletion deletes it.
func TestPush_ToAnObjectThatIsNotFollowedIsWrittenAsGitHasIt(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.known = nil
	p.edits(a, "2", "data", "a")
	p.succeeds(p.push(map[string]string{"a": configMapOf("a", "a: '9'")}))
	require.Equal(t, map[string]any{"a": "9"}, dataOf(p.get(a)))

	p.edits(a, "2", "data", "a")
	run := p.push(nil)
	p.succeeds(run)
	require.Len(t, run.Deleted, 1)
}

// An object that somebody made through the API and that is in Git since: an apply marks it as the FolderApplier's and
// changes nothing else. It is deleted then when its file is.
func TestPush_MarksAnObjectThatWasMadeThroughTheAPI(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, nil)
	p.creates(a)
	p.git = p.folder(map[string]string{"a": a})
	p.edits(a, "2", "data", "a") // not in Git yet
	run := p.push(map[string]string{"a": a})
	p.succeeds(run)
	require.Len(t, run.Written, 1)
	live := p.get(a)
	require.Equal(t, "test/web", live.GetAnnotations()[protocol.OwnerAnnotation])
	require.Equal(t, map[string]any{"a": "2"}, dataOf(live))

	p.git = p.folder(map[string]string{"a": configMapOf("a", "a: '2'")})
	p.gitHasTheClusters("a", a)
	run = p.push(nil)
	p.succeeds(run)
	require.Len(t, run.Deleted, 1)
}

// What another FolderApplier applies is no reason to fail when the push is to something else.
func TestPush_ToAnotherObjectLeavesTheOneOfAnotherFolderApplier(t *testing.T) {
	a, b := configMapOf("a", "a: '1'"), configMapOf("b", "b: '1'")
	p := inSync(t, map[string]string{"a": a, "b": b})
	p.edits(a, "test/other", "metadata", "annotations", protocol.OwnerAnnotation)
	p.succeeds(p.push(map[string]string{"a": a, "b": configMapOf("b", "b: '9'")}))
	p.gitHasTheClusters("a", a)
	require.Equal(t, protocol.CauseOwnedByAnother,
		p.push(map[string]string{"a": configMapOf("a", "a: '9'"), "b": configMapOf("b", "b: '9'")}).Cause)
}

// The first push is written to one object and refused for another. The second one holds the first, and is compared with
// what the first one wrote, or the cluster would keep the first one's value as an edit.
func TestPush_AfterOneThatFailedHalfway(t *testing.T) {
	a, b := configMapOf("a", "a: '1', c: '1'"), configMapOf("b", "b: '1'")
	p := inSync(t, map[string]string{"a": a, "b": b})
	p.failsHalfway(map[string]string{"a": configMapOf("a", "a: '8', c: '1'"), "b": configMapOf("b", "b: '8'")})
	p.edits(a, "2", "data", "c") // and an edit that is not in Git
	p.succeeds(p.push(map[string]string{"a": configMapOf("a", "a: '9', c: '9'"), "b": configMapOf("b", "b: '9'")}),
		keptFields("v1", "ConfigMap", "a", "data.c"))
	require.Equal(t, map[string]any{"a": "9", "c": "2"}, dataOf(p.get(a)))
	require.Equal(t, map[string]any{"b": "9"}, dataOf(p.get(b)))
}

// The folder as it was before the push no longer builds: its key is gone, say. Nobody can tell what the push changed, so
// the run writes nothing and says why. Asked again for the whole folder, it writes it as Git has it.
func TestPush_WhenTheFolderBeforeItDoesNotBuildNothingIsWritten(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.edits(a, "2", "data", "b")
	p.git["apps/web/a.yaml"] = "kind: ["
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9', b: '2'")})
	require.Equal(t, protocol.PhaseFailed, run.Phase)
	require.Equal(t, protocol.CauseBeforeNotBuilt, run.Cause, run.Reason)
	require.Empty(t, run.Written)
	require.Equal(t, map[string]any{"a": "1", "b": "2"}, dataOf(p.get(a)), "the edit is still there")

	p.succeeds(p.run(p.git))
	require.Equal(t, map[string]any{"a": "9", "b": "2"}, dataOf(p.get(a)))
}

// The folder goes to another namespace, and the request says that the push changed nothing: what was applied stays. A
// request that writes the folder as it is moves it.
func TestPush_DeletesOnlyWhatThePushTookOut(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	elsewhere := p.env.namespace(t, "shop-elsewhere")
	cfg, c, _ := p.applier.settings()
	cfg.TargetNamespace = elsewhere
	p.applier.Update(cfg, c, c.RESTMapper())
	run := p.push(map[string]string{"a": a})
	p.succeeds(run)
	require.Empty(t, run.Deleted)
	require.NotNil(t, p.get(a))

	run = p.run(p.git)
	p.succeeds(run)
	require.Len(t, run.Deleted, 1)
	require.Nil(t, p.get(a))
	p.ns = elsewhere
	require.NotNil(t, p.get(a))
}

func secret(data string) string {
	return fmt.Sprintf("apiVersion: v1\nkind: Secret\nmetadata: {name: db}\nstringData: {%s}\n", data)
}

func base64Of(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }

// GitOps Reverser cannot read an encrypted file, and folder-apply can: a push and an edit of one Secret are both kept.
// No value is in what folder-apply says of it.
func TestPush_ToAnEncryptedSecretKeepsAnEdit(t *testing.T) {
	pair := newKeyPair(t)
	encrypted := func(data string) string {
		return encryptFor(t, pair.public, secret(data), formats.Yaml, secretDataRegex)
	}
	p := &pushed{fixture: newFixture(t, testNamespace, true), faults: &faults{}}
	p.withFaults(p.faults)
	p.decrypting(pair.private)
	p.git = p.folder(map[string]string{"db": encrypted("user: alice, password: first, host: one")})
	require.Equal(t, protocol.PhaseSucceeded, p.run(p.git).Phase)

	p.edits(secret(""), base64Of(plaintext), "data", "password")
	run := p.push(map[string]string{"db": encrypted("user: bob, password: hidden-value, host: one")})
	p.succeeds(run, keptFields("v1", "Secret", "db", "data.password"))
	require.Equal(t, map[string]any{"user": base64Of("bob"), "password": base64Of(plaintext), "host": base64Of("one")},
		dataOf(p.get(secret(""))))

	// It is encrypted again with nothing changed in it, which is no change.
	p.edits(secret(""), base64Of("two"), "data", "host")
	again := p.push(map[string]string{"db": encrypted("user: bob, password: hidden-value, host: one")})
	p.succeeds(again)
	require.Empty(t, again.Written)

	// The deletion of its file.
	kept := p.push(nil)
	p.succeeds(kept, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "Secret", Name: "db"},
		Reason: protocol.KeptNotDeleted})
	p.git = p.folder(map[string]string{"db": encrypted("user: bob, password: " + plaintext + ", host: two")})
	deleted := p.push(nil)
	p.succeeds(deleted)
	require.Len(t, deleted.Deleted, 1)

	said := p.says(run) + p.says(again) + p.says(kept) + p.says(deleted)
	for _, value := range []string{plaintext, "hidden-value"} {
		require.NotContains(t, said, value)
		require.NotContains(t, said, base64Of(value))
	}
}

// Nothing in the request says which Secret it was: the inventory does.
func TestPush_ToASecretThatWasDeletedOrMadeAgainLeavesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		again  bool
		reason protocol.KeptReason
	}{
		"deleted": {reason: protocol.KeptDeleted}, "made again": {again: true, reason: protocol.KeptRecreated},
	} {
		t.Run(name, func(t *testing.T) {
			p := inSync(t, map[string]string{"db": secret("a: b")})
			p.deletes(secret(""))
			if tc.again {
				p.creates(secret("c: d"))
			}
			run := p.push(map[string]string{"db": secret("a: x")})
			p.succeeds(run, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "Secret", Name: "db"},
				Reason: tc.reason})
			require.Empty(t, run.Written)
		})
	}
}

// What kubectl and kcp note on an object is never in its file, so it is no edit.
func TestPush_ThatDeletesASecretWithAnnotationsThatGitNeverHolds(t *testing.T) {
	p := inSync(t, map[string]string{"db": secret("a: b")})
	for _, name := range []string{"kubectl.kubernetes.io/last-applied-configuration", "kcp.io/cluster"} {
		p.edits(secret(""), "x", "metadata", "annotations", name)
	}
	run := p.push(nil)
	p.succeeds(run)
	require.Len(t, run.Deleted, 1)
}

// The file does not hold what the API server filled in, and there is no other version to compare with.
func TestPush_ThatDeletesAnEncryptedCustomResource(t *testing.T) {
	serveMenus(t)
	pair := newKeyPair(t)
	lunch := menu("", "{name: soup, price: 4}", "name: Jan")
	for name, tc := range map[string]struct {
		edit    func(p *pushed)
		deleted int
		kept    []protocol.Kept
	}{
		"that nobody edited": {edit: func(*pushed) {}, deleted: 1},
		"that was edited": {
			edit: func(p *pushed) { p.edits(lunch, "Piet", "spec", "supplier", "name") },
			kept: []protocol.Kept{{Object: protocol.ObjectRef{
				APIVersion: "test.configbutler.ai/v1", Kind: "Menu", Name: "lunch"}, Reason: protocol.KeptNotDeleted}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := &pushed{fixture: newFixture(t, testNamespace, true), faults: &faults{}}
			p.withFaults(p.faults)
			p.decrypting(pair.private)
			p.git = p.folder(map[string]string{"lunch": encryptFor(t, pair.public, lunch, formats.Yaml, "^spec$")})
			require.Equal(t, protocol.PhaseSucceeded, p.run(p.git).Phase)
			tc.edit(p)
			run := p.push(nil)
			p.succeeds(run, tc.kept...)
			require.Len(t, run.Deleted, tc.deleted)
		})
	}
}

// A path names an item of a list by its value, which is left out for an object that can hold a decrypted one.
func TestPush_NamesNoItemOfAnObjectThatWasDecrypted(t *testing.T) {
	serveMenus(t)
	pair := newKeyPair(t)
	lunch := func(price int) string {
		return menu(
			"",
			fmt.Sprintf("{name: %s, price: %d}, {name: pie, price: %d}", plaintext, price, price),
			"name: Jan",
		)
	}
	encrypted := func(price int) string {
		return encryptFor(t, pair.public, lunch(price), formats.Yaml, "^spec$")
	}
	p := &pushed{fixture: newFixture(t, testNamespace, true), faults: &faults{}}
	p.withFaults(p.faults)
	p.decrypting(pair.private)
	p.git = p.folder(map[string]string{"lunch": encrypted(4)})
	require.Equal(t, protocol.PhaseSucceeded, p.run(p.git).Phase)

	p.edits(lunch(0), []any{map[string]any{"name": plaintext, "price": int64(5)},
		map[string]any{"name": "pie", "price": int64(5)}}, "spec", "dishes")
	run := p.push(map[string]string{"lunch": encrypted(9)})
	p.succeeds(run, keptFields("test.configbutler.ai/v1", "Menu", "lunch", "spec.dishes"))
	require.NotContains(t, p.says(run), plaintext)
}

func menu(currency, dishes, supplier string) string {
	return fmt.Sprintf(
		"apiVersion: test.configbutler.ai/v1\nkind: Menu\nmetadata: {name: lunch}\nspec: {%s dishes: [%s], "+
			"supplier: {%s}}\n",
		currency,
		dishes,
		supplier,
	)
}

// A custom resource merges as its CRD declares: the dishes by name, and the supplier as one value.
func TestPush_ToACustomResourceMergesAsItsTypeDeclares(t *testing.T) {
	serveMenus(t)
	lunch := menu("", "{name: soup, price: 4}, {name: pie, price: 6}", "name: Jan, city: Delft")
	p := inSync(t, map[string]string{"lunch": lunch})
	p.edits(lunch, []any{
		map[string]any{"name": "soup", "price": int64(5)}, map[string]any{"name": "pie", "price": int64(6)},
		map[string]any{"name": "tea", "price": int64(2)},
	}, "spec", "dishes")
	p.edits(lunch, "Leiden", "spec", "supplier", "city")

	run := p.push(map[string]string{"lunch": menu("currency: USD,",
		"{name: soup, price: 4, note: hot}, {name: pie, price: 7}", "name: Piet, city: Delft")})
	p.succeeds(run, keptFields("test.configbutler.ai/v1", "Menu", "lunch", "spec.supplier"))
	require.Equal(t, map[string]any{
		"currency": "USD",
		"dishes": []any{
			map[string]any{"name": "soup", "price": int64(5), "note": "hot"},
			map[string]any{"name": "pie", "price": int64(7)}, map[string]any{"name": "tea", "price": int64(2)},
		},
		"supplier": map[string]any{"name": "Jan", "city": "Leiden"},
	}, p.get(lunch).Object["spec"])
}

// kustomize puts the folder's namespace on a cluster-scoped custom resource it does not know, and the cluster's version
// has none.
func TestPush_ToAClusterScopedCustomResourceFindsItsKnownVersion(t *testing.T) {
	inFolder := &unstructured.Unstructured{Object: fromYAML(t, ring("one"))}
	inFolder.SetNamespace("shop")
	known, err := readKnown([]json.RawMessage{[]byte(`{"apiVersion": "test.configbutler.ai/v1", "kind": "Ring",
		"metadata": {"name": "one", "uid": "u1"}}`)})
	require.NoError(t, err)
	c := lastKnown{objects: known, encrypted: isSecret}.changeOf(inFolder, nil)
	require.NotNil(t, c)
	require.Equal(t, "u1", c.uid)
}

// serveMenus has the API server serve the type of testdata/menu-crd.yaml, for the rest of the package's tests.
func serveMenus(t *testing.T) {
	t.Helper()
	require.NoError(t, client.IgnoreAlreadyExists(
		shared.client.Create(context.Background(), fromFile(t, "testdata/menu-crd.yaml"))))
	require.Eventually(t, func() bool {
		_, err := shared.client.RESTMapper().RESTMapping(schema.GroupKind{Group: "test.configbutler.ai", Kind: "Menu"})
		return !meta.IsNoMatchError(err) && menusAreDeclared(t)
	}, testWait, testPoll)
}

func menusAreDeclared(t *testing.T) bool {
	t.Helper()
	openAPI, err := openAPIOf(shared.config)
	require.NoError(t, err)
	menu := &unstructured.Unstructured{}
	menu.SetGroupVersionKind(schema.GroupVersionKind{Group: "test.configbutler.ai", Version: "v1", Kind: "Menu"})
	d, err := (&declarations{openAPI: openAPI}).of(context.Background(), menu)
	return err == nil && d != nil
}

// The schema is not read: nothing is written, since a push to one item would lose to an edit of another. The operator
// asks again.
func TestPush_WithoutAnAnswerAboutTheSchemaWritesNothing(t *testing.T) {
	web := deployment("nginx:1", "")
	p := inSync(t, map[string]string{"web": web})
	fails := func(rt http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.Path, "/openapi/v3") {
				return refusal(req, http.StatusServiceUnavailable, "ServiceUnavailable"), nil
			}
			return rt.RoundTrip(req)
		})
	}
	p.config.WrapTransport = fails
	p.restart(true)
	run := p.push(map[string]string{"web": deployment("nginx:2", "")})
	require.Equal(t, protocol.CauseNoAnswer, run.Cause, run.Reason)
	require.Empty(t, run.Written)
}

// The request says more than the folder: what the operator sends is checked.
func TestPush_WithAKnownObjectThatIsNone(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	for _, known := range []string{`{"apiVersion": "v1"}`, `{"kind": "ConfigMap", "metadata": {"name": "a"}}`, `[]`} {
		req := p.pushRequest(maps.Clone(p.git))
		req.Known = []json.RawMessage{[]byte(known)}
		run, err := p.applier.Run(context.Background(), req, nil)
		require.NoError(t, err)
		require.Equal(t, protocol.CauseBuildFailed, run.Cause, known)
		require.Contains(t, run.Reason, "known")
	}
}

// The run's record has what an edit kept, for an operator whose connection broke off.
func TestPush_TheRecordOfTheRunHasWhatWasKept(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.edits(configMapOf("a", ""), "2", "data", "a")
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9'")})
	record, found, err := p.applier.Record(context.Background(), run.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, run.Kept, 1)
	require.Equal(t, run.Kept, record.Kept)
}

func fromFile(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	content, err := os.ReadFile(name)
	require.NoError(t, err)
	return &unstructured.Unstructured{Object: fromYAML(t, string(content))}
}

// Reverting a push is what people do when its apply failed. The files are then what they were, and the object that was
// written is not.
func TestPush_ThatRevertsOneThatFailedHalfway(t *testing.T) {
	b, pushedB := configMapOf("b", "b: '1'"), configMapOf("b", "b: '8'")
	web := deployment("nginx:1", "replicas: 1")
	for name, tc := range map[string]struct {
		// object is the name of the object that is written before the push fails.
		object       string
		before, push string
		edit         func(p *pushed)
		want         func(t *testing.T, p *pushed)
	}{
		"of a changed field": {object: "a", before: configMapOf("a", "a: '1'"), push: configMapOf("a", "a: '9'"),
			want: func(t *testing.T, p *pushed) {
				t.Helper()
				require.Equal(t, map[string]any{"a": "1"}, dataOf(p.get(configMapOf("a", ""))))
			}},
		"of an added field, beside an edit": {object: "a", before: configMapOf("a", "a: '1'"), push: configMapOf("a", "a: '1', c: '9'"),
			edit: func(p *pushed) { p.edits(configMapOf("a", ""), "2", "data", "a") },
			want: func(t *testing.T, p *pushed) {
				t.Helper()
				require.Equal(t, map[string]any{"a": "2"}, dataOf(p.get(configMapOf("a", ""))))
			}},
		"of a new object": {object: "web", push: web, want: func(t *testing.T, p *pushed) {
			t.Helper()
			require.Nil(t, p.get(web))
		}},
		"of a Secret": {object: "db", before: secret("a: '1'"), push: secret("a: '9'"),
			want: func(t *testing.T, p *pushed) {
				t.Helper()
				require.Equal(t, map[string]any{"a": base64Of("1")}, dataOf(p.get(secret(""))))
			}},
	} {
		t.Run(name, func(t *testing.T) {
			before := map[string]string{"b": b}
			if tc.before != "" {
				before[tc.object] = tc.before
			}
			p := inSync(t, before)
			p.follows(tc.object, tc.push)
			p.failsHalfway(map[string]string{tc.object: tc.push, "b": pushedB})
			if tc.edit != nil {
				tc.edit(p)
			}
			p.succeeds(p.push(before))
			tc.want(t, p)
		})
	}
}

// After a restart nobody knows what the failed run wrote to a Secret, since its content is in no request and no answer.
// So reverting the push leaves it, which folder-apply has to say (docs/spec/merge-edits-by-field.md). A correct revert
// makes this test fail: it describes a limit.
func TestPush_ThatRevertsOneThatFailedHalfwayAfterARestartNamesTheSecretItLeaves(t *testing.T) {
	before := map[string]string{"b": configMapOf("b", "b: '1'"), "db": secret("a: '1'")}
	p := inSync(t, before)
	p.follows("db", before["db"])
	p.failsHalfway(map[string]string{"db": secret("a: '9'"), "b": configMapOf("b", "b: '8'")})
	p.restart(true)
	p.succeeds(p.push(before))
	require.Equal(t, map[string]any{"a": base64Of("9")}, dataOf(p.get(secret(""))))
}

func TestPush_ForgetsWhatAFailedRunWroteToASecretOnlyWhenItRestarted(t *testing.T) {
	db := &unstructured.Unstructured{Object: fromYAML(t, secret("a: '1'"))}
	key := keyOf(db)
	known := lastKnown{encrypted: isSecret,
		objects:    map[objectKey]knownObject{key: {apiVersion: "v1", uid: "u1"}},
		unfinished: map[objectKey]unfinished{key: {}}}
	folder := []*unstructured.Unstructured{db}
	packed, err := pack(folder)
	require.NoError(t, err)

	p, err := newPush(folder, folder, packed, known)
	require.NoError(t, err)
	require.Equal(t, []string{"Secret//db"}, p.forgotten())

	known.opened = map[objectKey]protocol.Agreed{key: {UID: "u1"}}
	p, err = newPush(folder, folder, packed, known)
	require.NoError(t, err)
	require.Empty(t, p.forgotten())
}

// The push whose apply failed is tried again with something added. What the API server filled in the first time is no part
// of any file, and is nothing to take out: the selector and the clusterIP of a Service cannot even be changed.
func TestPush_ThatIsTriedAgainKeepsWhatTheAPIServerFilledIn(t *testing.T) {
	service := func(port string) string {
		return "apiVersion: v1\nkind: Service\nmetadata: {name: a}\nspec:\n  selector: {app: web}\n" +
			"  ports: [{name: http, port: " + port + "}]\n"
	}
	b := configMapOf("b", "b: '1'")
	p := inSync(t, map[string]string{"b": b})
	p.follows("a", service("80"))
	p.failsHalfway(map[string]string{"a": service("80"), "b": configMapOf("b", "b: '8'")})
	first := p.get(service("80"))
	require.NotNil(t, first)
	address, _, _ := unstructured.NestedString(first.Object, "spec", "clusterIP")
	require.NotEmpty(t, address)

	run := p.push(map[string]string{"a": service("81"), "b": configMapOf("b", "b: '9'")})
	p.succeeds(run)
	second := p.get(service("81"))
	again, _, _ := unstructured.NestedString(second.Object, "spec", "clusterIP")
	require.Equal(t, address, again)
	ports, _, _ := unstructured.NestedSlice(second.Object, "spec", "ports")
	require.Len(t, ports, 1)
	require.EqualValues(t, 81, ports[0].(map[string]any)["port"])
}

// What Git and the cluster agree on after a run is what the cluster has, but for the edits: those follow in commits.
func TestPush_AnswersWhatGitAndTheClusterAgreeOn(t *testing.T) {
	a, gone := configMapOf("a", "a: '1', b: '1', c: '1'"), configMapOf("gone", "a: '1'")
	kept, again := configMapOf("kept", "a: '1'"), configMapOf("again", "a: '1'")
	p := inSync(
		t,
		map[string]string{"a": a, "gone": gone, "kept": kept, "again": again, "idle": configMapOf("idle", "a: '1'")},
	)
	p.edits(a, "2", "data", "b")
	p.edits(a, "2", "data", "c")
	p.edits(kept, "2", "data", "a")
	p.deletes(again)
	p.creates(configMapOf("again", "a: '3'"))
	p.follows("new", configMapOf("new", ""))

	run := p.push(
		map[string]string{"a": configMapOf("a", "a: '9', b: '9', c: '1'"), "again": configMapOf("again", "a: '9'"),
			"new": configMapOf("new", "a: '9'"), "idle": configMapOf("idle", "a: '1'")},
	)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	agreed := map[string]protocol.Agreed{}
	data := map[string]map[string]any{}
	for _, entry := range run.Agreed {
		agreed[entry.Object.Name] = entry
		if entry.Content != nil {
			u := &unstructured.Unstructured{}
			require.NoError(t, u.UnmarshalJSON(entry.Content))
			require.Equal(t, entry.UID, string(u.GetUID()))
			data[entry.Object.Name] = dataOf(u)
		}
	}
	require.Len(t, agreed, 5, "and nothing of the one that the push did not change")
	require.Equal(t, map[string]any{"a": "9", "b": "9", "c": "1"}, data["a"], "b as Git has it, and c as both had it")
	require.Equal(t, p.get(a).GetResourceVersion(), agreed["a"].Version)
	require.Equal(t, map[string]any{"a": "9"}, data["new"])
	require.Equal(t, map[string]any{"a": "9"}, data["again"], "what Git has of the one that was deleted")
	require.Equal(t, string(p.known["again"].GetUID()), agreed["again"].UID)
	require.Empty(t, agreed["again"].Version, "it is not in the cluster")
	require.Equal(t, protocol.Agreed{Object: agreed["gone"].Object}, agreed["gone"], "neither side has it")
	require.Empty(t, agreed["kept"].UID, "Git does not have it")
	require.Equal(t, p.get(kept).GetResourceVersion(), agreed["kept"].Version, "and the cluster does")
}

// No value of a Secret is in the answer.
func TestPush_AnswersNoContentOfASecret(t *testing.T) {
	p := inSync(t, map[string]string{"db": secret("a: '1'")})
	p.follows("db", secret(""))
	run := p.push(map[string]string{"db": secret("a: '9'")})
	p.succeeds(run)
	require.Len(t, run.Agreed, 1)
	require.Nil(t, run.Agreed[0].Content)
	require.Nil(t, run.Agreed[0].Wanted)
	require.Equal(t, run.Written[0].Version, run.Agreed[0].Version)
}

// Somebody makes an object through the API, Git gets it, and somebody takes its file away before any apply wrote the name
// of the FolderApplier on it. Nobody would ever notice one that stays.
func TestPush_ThatDeletesAnObjectThatNoApplyMarkedYet(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.creates(configMapOf("made", "a: '1'"))
	p.git = p.folder(map[string]string{"a": a, "made": configMapOf("made", "a: '1'")})
	p.gitHasTheClusters("made", configMapOf("made", ""))
	p.succeeds(p.push(map[string]string{"a": a}))
	require.Nil(t, p.get(configMapOf("made", "")))
}

// Somebody makes the object between the dry run and the write that creates it, and no field differs. The API server puts
// the two together without a conflict, and what the file does not have is still an edit that Git does not have.
func TestPush_ThatCreatesAnObjectSomebodyMakesMeanwhileDoesNotCountTheirFieldsAsAgreed(t *testing.T) {
	p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1'")})
	p.follows("new", configMapOf("new", ""))
	p.faults.add("configmaps", "new", meanwhile(func() { p.creates(configMapOf("new", "b: '2'")) }))
	run := p.push(map[string]string{"a": configMapOf("a", "a: '1'"), "new": configMapOf("new", "a: '9'")})
	p.succeeds(run)
	require.Equal(t, map[string]any{"a": "9", "b": "2"}, dataOf(p.get(configMapOf("new", ""))))
	require.Len(t, run.Agreed, 1)
	u := &unstructured.Unstructured{}
	require.NoError(t, u.UnmarshalJSON(run.Agreed[0].Content))
	require.Equal(t, map[string]any{"a": "9"}, dataOf(u))
}
