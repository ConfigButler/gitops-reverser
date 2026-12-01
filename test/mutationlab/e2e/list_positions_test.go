//go:build mutationlab_e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8swatch "k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
)

// Row 20: list positions across types. The save barrier (docs/design/save-barrier.md) compares a
// CommitRequest's resourceVersion with the object versions of other types, and lists other types
// at that resourceVersion. Kubernetes leaves resourceVersions opaque and scoped to one resource, so
// what the barrier relies on is measured here, against the API server, not taken from the contract.
// A small namespaced CRD stands in for CommitRequest, so the test runs on any cluster and needs
// nothing of the lab's recorders.
//
// The golden file is test/mutationlab/corpus/list/positions-across-types/measured.yaml. Every
// resourceVersion of a write this test made is written as a placeholder numbered by its numeric
// rank (<rv-1> is the smallest), so the file shows the order and stays the same across runs. A
// list's own resourceVersion taken "now" includes other components' writes, so for it the file
// records the relations the test checked, not a placeholder.

const (
	positionsCorpusDir = "list/positions-across-types"
	positionsSubset    = "positions.lab.configbutler.ai/subset"
	positionsScenario  = "positions"
)

var markersGVR = schema.GroupVersionResource{Group: "positions.lab.configbutler.ai", Version: "v1", Resource: "markers"}

// positionsLab is the clients and namespace of one run, and the watch of its ConfigMaps.
type positionsLab struct {
	kube    kubernetes.Interface
	dyn     dynamic.Interface
	meta    metadata.Interface
	ns      string
	deleted chan k8swatch.Event
}

// write is one request the test made, and the resourceVersion it got.
type write struct {
	Request         string `yaml:"request"`
	ResourceVersion string `yaml:"resourceVersion"`
}

// listed is one object a list showed.
type listed struct {
	Name            string `yaml:"name"`
	ResourceVersion string `yaml:"resourceVersion"`
}

// listOutcome is what one list returned, or how it failed.
type listOutcome struct {
	Call            string   `yaml:"call"`
	ResourceVersion string   `yaml:"listResourceVersion,omitempty"`
	Items           []listed `yaml:"items,omitempty"`
	Pages           []page   `yaml:"pages,omitempty"`
	Error           *failure `yaml:"error,omitempty"`
}

type page struct {
	ResourceVersion string   `yaml:"listResourceVersion"`
	Items           []string `yaml:"items"`
}

type failure struct {
	Code    int32  `yaml:"code"`
	Reason  string `yaml:"reason"`
	Message string `yaml:"message"`
	Took    string `yaml:"took"`
	took    time.Duration
}

// fact is one measured statement and what the test observed for it.
type fact struct {
	ID       string        `yaml:"id"`
	Claim    string        `yaml:"claim"`
	Holds    bool          `yaml:"holds"`
	Writes   []write       `yaml:"writes,omitempty"`
	Lists    []listOutcome `yaml:"lists,omitempty"`
	Observed []string      `yaml:"observed,omitempty"`
}

func TestListPositionsAcrossTypes(t *testing.T) {
	if os.Getenv("LAB_KUBECONTEXT") == "" {
		t.Skip("LAB_KUBECONTEXT not set; run via `task lab-capture`")
	}
	ctx := context.Background()
	lab := newPositionsLab(ctx, t)

	facts := []fact{
		lab.sharedCounter(ctx, t),
		lab.listVersionIsTheClusterRevision(ctx, t),
	}
	exactFact, saveRV := lab.exactListAtAForeignVersion(ctx, t)
	facts = append(facts,
		exactFact,
		lab.exactListPages(ctx, t, saveRV),
		lab.metadataOnlyParity(ctx, t, saveRV),
		lab.exactListOfAQuietCollection(ctx, t),
		lab.exactListInTheFuture(ctx, t),
	)
	lab.exactListLongAgo(ctx, t)

	syncPositions(t, facts)
}

func newPositionsLab(ctx context.Context, t *testing.T) *positionsLab {
	t.Helper()
	cfg, err := restConfig()
	if err != nil {
		t.Fatalf("kube config: %v", err)
	}
	lab := &positionsLab{deleted: make(chan k8swatch.Event, 16)}
	if lab.kube, err = kubernetes.NewForConfig(cfg); err != nil {
		t.Fatalf("kube client: %v", err)
	}
	if lab.dyn, err = dynamic.NewForConfig(cfg); err != nil {
		t.Fatalf("dynamic client: %v", err)
	}
	if lab.meta, err = metadata.NewForConfig(cfg); err != nil {
		t.Fatalf("metadata client: %v", err)
	}
	lab.ensureMarkerCRD(ctx, t)
	lab.ns = fmt.Sprintf("lab-positions-%s", runID())
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: lab.ns}}
	if _, err := lab.kube.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	t.Cleanup(func() {
		_ = lab.kube.CoreV1().Namespaces().Delete(context.Background(), lab.ns, metav1.DeleteOptions{})
	})

	w, err := lab.kube.CoreV1().ConfigMaps(lab.ns).Watch(ctx, metav1.ListOptions{
		LabelSelector: scenarioLabel + "=" + positionsScenario,
	})
	if err != nil {
		t.Fatalf("watch configmaps: %v", err)
	}
	t.Cleanup(w.Stop)
	go func() {
		for event := range w.ResultChan() {
			if event.Type == k8swatch.Deleted {
				lab.deleted <- event
			}
		}
	}()
	return lab
}

// ensureMarkerCRD installs the namespaced Marker CRD and waits until a Marker can be created.
func (lab *positionsLab) ensureMarkerCRD(ctx context.Context, t *testing.T) {
	t.Helper()
	crdGVR := schema.GroupVersionResource{
		Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions",
	}
	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": "markers.positions.lab.configbutler.ai"},
		"spec": map[string]any{
			"group": "positions.lab.configbutler.ai",
			"scope": "Namespaced",
			"names": map[string]any{
				"plural": "markers", "singular": "marker", "kind": "Marker", "listKind": "MarkerList",
			},
			"versions": []any{map[string]any{
				"name": "v1", "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{
					"type": "object", "x-kubernetes-preserve-unknown-fields": true,
				}},
			}},
		},
	}}
	_, err := lab.dyn.Resource(crdGVR).Create(ctx, crd, metav1.CreateOptions{})
	switch {
	case err == nil:
		// Only a CRD this run created is deleted: deleting one another run made deletes its Markers.
		t.Cleanup(func() {
			_ = lab.dyn.Resource(crdGVR).Delete(context.Background(), crd.GetName(), metav1.DeleteOptions{})
		})
	case !apierrors.IsAlreadyExists(err):
		t.Fatalf("create Marker CRD: %v", err)
	}
	deadline := time.Now().Add(time.Minute)
	for {
		_, err := lab.dyn.Resource(markersGVR).Namespace("default").List(ctx, metav1.ListOptions{Limit: 1})
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Marker CRD not served after a minute: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (lab *positionsLab) labels(subset bool) map[string]string {
	labels := map[string]string{scenarioLabel: positionsScenario}
	if subset {
		labels[positionsSubset] = "true"
	}
	return labels
}

func (lab *positionsLab) createConfigMap(
	ctx context.Context,
	t *testing.T,
	name string,
	subset bool,
) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: lab.ns, Labels: lab.labels(subset)},
		Data:       map[string]string{"v": "1"},
	}
	created, err := lab.kube.CoreV1().ConfigMaps(lab.ns).Create(ctx, cm, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create configmap %s: %v", name, err)
	}
	return created
}

func (lab *positionsLab) updateConfigMap(ctx context.Context, t *testing.T, cm *corev1.ConfigMap) *corev1.ConfigMap {
	t.Helper()
	cm.Data["v"] += "+"
	updated, err := lab.kube.CoreV1().ConfigMaps(lab.ns).Update(ctx, cm, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("update configmap %s: %v", cm.Name, err)
	}
	return updated
}

// deleteConfigMap deletes name and returns the resourceVersion its DELETED event carries.
func (lab *positionsLab) deleteConfigMap(ctx context.Context, t *testing.T, name string) string {
	t.Helper()
	if err := lab.kube.CoreV1().ConfigMaps(lab.ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete configmap %s: %v", name, err)
	}
	timeout := time.After(30 * time.Second)
	for {
		select {
		case event := <-lab.deleted:
			obj, ok := event.Object.(*corev1.ConfigMap)
			if ok && obj.Name == name {
				return obj.ResourceVersion
			}
		case <-timeout:
			t.Fatalf("no DELETED event for configmap %s", name)
		}
	}
}

func (lab *positionsLab) writeSecret(ctx context.Context, t *testing.T, name string) string {
	t.Helper()
	secrets := lab.kube.CoreV1().Secrets(lab.ns)
	existing, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		created, err := secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: lab.ns, Labels: lab.labels(false)},
			StringData: map[string]string{"v": "1"},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("create secret %s: %v", name, err)
		}
		return created.ResourceVersion
	}
	if err != nil {
		t.Fatalf("get secret %s: %v", name, err)
	}
	existing.Data["v"] = append(existing.Data["v"], '+')
	updated, err := secrets.Update(ctx, existing, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("update secret %s: %v", name, err)
	}
	return updated.ResourceVersion
}

// writeMarker creates the Marker name, or updates it when it exists, and returns its resourceVersion.
func (lab *positionsLab) writeMarker(ctx context.Context, t *testing.T, name string) string {
	t.Helper()
	markers := lab.dyn.Resource(markersGVR).Namespace(lab.ns)
	existing, err := markers.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		marker := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "positions.lab.configbutler.ai/v1",
			"kind":       "Marker",
			"metadata":   map[string]any{"name": name, "namespace": lab.ns},
			"spec":       map[string]any{"n": int64(1)},
		}}
		created, err := markers.Create(ctx, marker, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("create marker %s: %v", name, err)
		}
		return created.GetResourceVersion()
	}
	if err != nil {
		t.Fatalf("get marker %s: %v", name, err)
	}
	n, _, _ := unstructured.NestedInt64(existing.Object, "spec", "n")
	_ = unstructured.SetNestedField(existing.Object, n+1, "spec", "n")
	updated, err := markers.Update(ctx, existing, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("update marker %s: %v", name, err)
	}
	return updated.GetResourceVersion()
}

// F1: writes to three types, in the order made, get strictly increasing resourceVersions.
func (lab *positionsLab) sharedCounter(ctx context.Context, t *testing.T) fact {
	t.Helper()
	var writes []write
	add := func(request, rv string) { writes = append(writes, write{Request: request, ResourceVersion: rv}) }

	cm := lab.createConfigMap(ctx, t, "f1-a", false)
	add("create configmaps/f1-a", cm.ResourceVersion)
	add("create secrets/f1-s", lab.writeSecret(ctx, t, "f1-s"))
	add("create markers/f1-m", lab.writeMarker(ctx, t, "f1-m"))
	cm = lab.updateConfigMap(ctx, t, cm)
	add("update configmaps/f1-a", cm.ResourceVersion)
	add("update markers/f1-m", lab.writeMarker(ctx, t, "f1-m"))
	deletedRV := lab.deleteConfigMap(ctx, t, "f1-a")
	add("delete configmaps/f1-a (its DELETED event)", deletedRV)
	add("update secrets/f1-s", lab.writeSecret(ctx, t, "f1-s"))

	holds := true
	for i := 1; i < len(writes); i++ {
		if mustVersion(t, writes[i].ResourceVersion) <= mustVersion(t, writes[i-1].ResourceVersion) {
			holds = false
			t.Errorf("F1: %s at %s is not after %s at %s", writes[i].Request, writes[i].ResourceVersion,
				writes[i-1].Request, writes[i-1].ResourceVersion)
		}
	}
	deleteAfterLast := mustVersion(t, deletedRV) > mustVersion(t, cm.ResourceVersion)
	if !deleteAfterLast {
		t.Errorf("F8: DELETED of f1-a at %s is not after its last write at %s", deletedRV, cm.ResourceVersion)
	}
	for i := range writes {
		writes[i].ResourceVersion = rvToken(writes[i].ResourceVersion)
	}
	return fact{
		ID:     "F1",
		Claim:  "Writes to ConfigMaps, Secrets and a custom resource, made one after another, get strictly increasing resourceVersions: one counter across types",
		Holds:  holds,
		Writes: writes,
		Observed: []string{
			fmt.Sprintf(
				"F8, a DELETED event carries a resourceVersion after the object's last write: %t",
				deleteAfterLast,
			),
		},
	}
}

// F2: a list's own resourceVersion is the cluster's revision, past a later write of another type.
func (lab *positionsLab) listVersionIsTheClusterRevision(ctx context.Context, t *testing.T) fact {
	t.Helper()
	cm := lab.createConfigMap(ctx, t, "f2-a", false)
	secretRV := lab.writeSecret(ctx, t, "f1-s")
	markerRV := lab.writeMarker(ctx, t, "f1-m")
	list, err := lab.kube.CoreV1().ConfigMaps(lab.ns).List(ctx, metav1.ListOptions{
		LabelSelector: scenarioLabel + "=" + positionsScenario,
	})
	if err != nil {
		t.Fatalf("F2 list: %v", err)
	}
	at := mustVersion(t, list.ResourceVersion)
	newest := uint64(0)
	var items []listed
	for _, item := range list.Items {
		newest = max(newest, mustVersion(t, item.ResourceVersion))
		items = append(items, listed{Name: item.Name, ResourceVersion: rvToken(item.ResourceVersion)})
	}
	pastOther := at >= mustVersion(t, secretRV) && at >= mustVersion(t, markerRV)
	pastNewest := at > newest
	if !pastOther || !pastNewest {
		t.Errorf(
			"F2: list at %d, newest ConfigMap %d, later secret %s, later marker %s",
			at,
			newest,
			secretRV,
			markerRV,
		)
	}
	return fact{
		ID:    "F2",
		Claim: "A plain list's own resourceVersion is the cluster's revision, not the newest version of the listed type",
		Holds: pastOther && pastNewest,
		Writes: []write{
			{Request: "create configmaps/f2-a", ResourceVersion: rvToken(cm.ResourceVersion)},
			{Request: "update secrets/f1-s", ResourceVersion: rvToken(secretRV)},
			{Request: "update markers/f1-m", ResourceVersion: rvToken(markerRV)},
		},
		Lists: []listOutcome{
			{Call: "list configmaps (consistent, no resourceVersion)", ResourceVersion: "<list-rv-now>", Items: items},
		},
		Observed: []string{
			fmt.Sprintf("the list's resourceVersion is at or past the later Secret and Marker writes: %t", pastOther),
			fmt.Sprintf("the list's resourceVersion is past the newest listed ConfigMap: %t", pastNewest),
		},
	}
}

// F3: a ConfigMap list at a Marker's resourceVersion, Exact, shows the ConfigMaps as they stood at
// that write. It returns that resourceVersion, too, which F4 and F5 list at again.
func (lab *positionsLab) exactListAtAForeignVersion(ctx context.Context, t *testing.T) (fact, string) {
	t.Helper()
	var writes []write
	add := func(request, rv string) {
		writes = append(writes, write{Request: request, ResourceVersion: rvToken(rv)})
	}

	a := lab.createConfigMap(ctx, t, "f3-a", true)
	add("create configmaps/f3-a (subset)", a.ResourceVersion)
	b := lab.createConfigMap(ctx, t, "f3-b", true)
	add("create configmaps/f3-b (subset)", b.ResourceVersion)
	d := lab.createConfigMap(ctx, t, "f3-d", false)
	add("create configmaps/f3-d", d.ResourceVersion)
	save := lab.writeMarker(ctx, t, "f3-save")
	add("create markers/f3-save (R, the stand-in save)", save)
	aAfter := lab.updateConfigMap(ctx, t, a)
	add("update configmaps/f3-a", aAfter.ResourceVersion)
	add("delete configmaps/f3-b (its DELETED event)", lab.deleteConfigMap(ctx, t, "f3-b"))
	c := lab.createConfigMap(ctx, t, "f3-c", true)
	add("create configmaps/f3-c (subset)", c.ResourceVersion)

	all := lab.listConfigMaps(ctx, t, "list configmaps, resourceVersion=R, Exact",
		scenarioLabel+"="+positionsScenario, save, metav1.ResourceVersionMatchExact)
	subset := lab.listConfigMaps(ctx, t, "list configmaps, resourceVersion=R, Exact, subset selector",
		positionsSubset+"=true", save, metav1.ResourceVersionMatchExact)
	now := lab.listConfigMaps(ctx, t, "list configmaps now, subset selector (contrast)",
		positionsSubset+"=true", "", "")

	want := map[string]string{
		"f2-a": "",
		"f3-a": a.ResourceVersion,
		"f3-b": b.ResourceVersion,
		"f3-d": d.ResourceVersion,
	}
	wantSubset := map[string]string{"f3-a": a.ResourceVersion, "f3-b": b.ResourceVersion}
	holds := all.Error == nil && subset.Error == nil &&
		all.ResourceVersion == save && subset.ResourceVersion == save &&
		showsExactly(all.Items, want) && showsExactly(subset.Items, wantSubset)
	if !holds {
		t.Errorf("F3: at R=%s want %v and subset %v; got %+v and %+v", save, want, wantSubset, all, subset)
	}
	for _, outcome := range []*listOutcome{&all, &subset} {
		outcome.ResourceVersion = rvToken(outcome.ResourceVersion)
		tokenize(outcome.Items)
	}
	now.ResourceVersion = "<list-rv-now>"
	tokenize(now.Items)
	return fact{
		ID:     "F3",
		Claim:  "A ConfigMap list at a custom resource's resourceVersion R, with resourceVersionMatch=Exact, is the collection as it stood at R: an object written again after R shows its earlier version, one deleted after R is present, one created after R is absent, and the list reports R",
		Holds:  holds,
		Writes: writes,
		Lists:  []listOutcome{all, subset, now},
	}, save
}

// F3b: the save's own case. The Marker is the newest write, and no ConfigMap is written after it, so
// the ConfigMap watch cache has seen nothing at or past it. An Exact list at it right away still
// answers, at it, and quickly.
func (lab *positionsLab) exactListOfAQuietCollection(ctx context.Context, t *testing.T) fact {
	t.Helper()
	cm := lab.createConfigMap(ctx, t, "f3b-quiet", false)
	save := lab.writeMarker(ctx, t, "f3b-save")
	start := time.Now()
	outcome := lab.listConfigMaps(ctx, t, "list configmaps, resourceVersion=R, Exact, right after R",
		scenarioLabel+"="+positionsScenario, save, metav1.ResourceVersionMatchExact)
	took := time.Since(start)
	t.Logf("F3b: an Exact list at the newest write %s took %s", save, took)
	holds := outcome.Error == nil && outcome.ResourceVersion == save
	if !holds {
		t.Errorf("F3b: Exact list at %s: %+v", save, outcome)
	}
	fast := took < time.Second
	if outcome.Error == nil {
		outcome.ResourceVersion = rvToken(outcome.ResourceVersion)
	}
	tokenize(outcome.Items)
	return fact{
		ID:    "F3b",
		Claim: "An Exact list of a quiet collection at another type's write made just before it answers at once, at that write, though the collection's watch cache saw no event at or past it",
		Holds: holds,
		Writes: []write{
			{Request: "create configmaps/f3b-quiet", ResourceVersion: rvToken(cm.ResourceVersion)},
			{Request: "create markers/f3b-save (R)", ResourceVersion: rvToken(save)},
		},
		Lists:    []listOutcome{outcome},
		Observed: []string{fmt.Sprintf("answered in under a second: %t", fast)},
	}
}

// F4: an Exact list at R, one object a page, reports R on every page and shows the unpaged list.
func (lab *positionsLab) exactListPages(ctx context.Context, t *testing.T, at string) fact {
	t.Helper()
	whole := lab.listConfigMaps(ctx, t, "unpaged", scenarioLabel+"="+positionsScenario, at,
		metav1.ResourceVersionMatchExact)
	opts := metav1.ListOptions{
		LabelSelector: scenarioLabel + "=" + positionsScenario, ResourceVersion: at,
		ResourceVersionMatch: metav1.ResourceVersionMatchExact, Limit: 1,
	}
	var pages []page
	var names []string
	holds := whole.Error == nil
	for range 20 {
		list, err := lab.kube.CoreV1().ConfigMaps(lab.ns).List(ctx, opts)
		if err != nil {
			t.Fatalf("F4 page %d: %v", len(pages)+1, err)
		}
		p := page{ResourceVersion: rvToken(list.ResourceVersion)}
		if list.ResourceVersion != at {
			holds = false
		}
		for _, item := range list.Items {
			p.Items = append(p.Items, item.Name)
			names = append(names, item.Name)
		}
		pages = append(pages, p)
		if list.Continue == "" {
			break
		}
		// A continue token carries the list's resourceVersion: the API server refuses a page that
		// also names resourceVersion or resourceVersionMatch.
		opts.Continue = list.Continue
		opts.ResourceVersion, opts.ResourceVersionMatch = "", ""
	}
	var wholeNames []string
	for _, item := range whole.Items {
		wholeNames = append(wholeNames, item.Name)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != strings.Join(wholeNames, ",") || len(pages) < 2 {
		holds = false
	}
	if !holds {
		t.Errorf("F4: pages %+v, unpaged %v, at %s", pages, wholeNames, at)
	}
	return fact{
		ID:    "F4",
		Claim: "An Exact list at R paged one object at a time reports R on every page, and its pages together are the unpaged list. A continue page names neither resourceVersion nor resourceVersionMatch: its token carries R, and the API server refuses a page that repeats them",
		Holds: holds,
		Lists: []listOutcome{{Call: "list configmaps, resourceVersion=R, Exact, limit=1", Pages: pages}},
	}
}

// F5: a metadata-only list shows the same UIDs, versions and list resourceVersion as the full list.
func (lab *positionsLab) metadataOnlyParity(ctx context.Context, t *testing.T, at string) fact {
	t.Helper()
	selector := scenarioLabel + "=" + positionsScenario
	compare := func(rv string, match metav1.ResourceVersionMatch) bool {
		opts := metav1.ListOptions{LabelSelector: selector, ResourceVersion: rv, ResourceVersionMatch: match}
		full, err := lab.kube.CoreV1().ConfigMaps(lab.ns).List(ctx, opts)
		if err != nil {
			t.Fatalf("F5 full list: %v", err)
		}
		meta, err := lab.meta.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
			Namespace(lab.ns).List(ctx, opts)
		if err != nil {
			t.Fatalf("F5 metadata list: %v", err)
		}
		fullItems := map[string]string{}
		for _, item := range full.Items {
			fullItems[string(item.UID)] = item.ResourceVersion
		}
		metaItems := map[string]string{}
		for _, item := range meta.Items {
			metaItems[string(item.UID)] = item.ResourceVersion
		}
		same := fmt.Sprint(fullItems) == fmt.Sprint(metaItems)
		sameAt := full.ResourceVersion == meta.ResourceVersion
		if rv != "" {
			return same && sameAt
		}
		// Two consistent lists are two reads: their own versions may differ by writes in between.
		return same
	}
	exactSame := compare(at, metav1.ResourceVersionMatchExact)
	nowSame := compare("", "")
	if !exactSame || !nowSame {
		t.Errorf("F5: exact parity %t, plain parity %t", exactSame, nowSame)
	}
	return fact{
		ID:    "F5",
		Claim: "A metadata-only list (PartialObjectMetadataList) shows the same UIDs and object resourceVersions as the full list, and at R the same list resourceVersion",
		Holds: exactSame && nowSame,
		Observed: []string{
			fmt.Sprintf("at R, Exact: same UIDs, versions and list resourceVersion: %t", exactSame),
			fmt.Sprintf("consistent list now: same UIDs and versions: %t", nowSame),
		},
	}
}

// F6: an Exact list at a resourceVersion the cluster has not reached fails; how is recorded.
func (lab *positionsLab) exactListInTheFuture(ctx context.Context, t *testing.T) fact {
	t.Helper()
	now, err := lab.kube.CoreV1().ConfigMaps(lab.ns).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		t.Fatalf("F6 list now: %v", err)
	}
	future := strconv.FormatUint(mustVersion(t, now.ResourceVersion)+10_000_000, 10)
	outcome := lab.listConfigMaps(ctx, t, "list configmaps, resourceVersion=<future-rv> (now + 10000000), Exact",
		scenarioLabel+"="+positionsScenario, future, metav1.ResourceVersionMatchExact)
	if outcome.Error == nil {
		t.Errorf("F6: an Exact list at %s succeeded: %+v", future, outcome)
	} else {
		t.Logf("F6: an Exact list at %s failed after %s: %s", future, outcome.Error.took, outcome.Error.Message)
	}
	outcome.ResourceVersion = ""
	tokenize(outcome.Items)
	return fact{
		ID:    "F6",
		Claim: "An Exact list at a resourceVersion the cluster has not reached fails with 504 Timeout, but only after tens of seconds, so a caller with a shorter deadline sees its own timeout first",
		Holds: outcome.Error != nil,
		Lists: []listOutcome{outcome},
	}
}

// F7: an Exact list at one of the cluster's first resourceVersions. Whether that revision is
// compacted yet depends on the cluster's age, not on the API server, so the outcome is logged and
// kept out of the golden file.
func (lab *positionsLab) exactListLongAgo(ctx context.Context, t *testing.T) {
	t.Helper()
	outcome := lab.listConfigMaps(ctx, t, "list configmaps, resourceVersion=2, Exact",
		scenarioLabel+"="+positionsScenario, "2", metav1.ResourceVersionMatchExact)
	if outcome.Error != nil {
		t.Logf("F7: an Exact list at resourceVersion 2 failed after %s: %d %s: %s",
			outcome.Error.took, outcome.Error.Code, outcome.Error.Reason, outcome.Error.Message)
		return
	}
	t.Logf("F7: an Exact list at resourceVersion 2 succeeded, list resourceVersion %q, %d items",
		outcome.ResourceVersion, len(outcome.Items))
}

// listConfigMaps lists the run's ConfigMaps matching selector, and records the outcome with raw
// resourceVersions; the caller tokenizes them.
func (lab *positionsLab) listConfigMaps(
	ctx context.Context, t *testing.T, call, selector, rv string, match metav1.ResourceVersionMatch,
) listOutcome {
	t.Helper()
	start := time.Now()
	list, err := lab.kube.CoreV1().ConfigMaps(lab.ns).List(ctx, metav1.ListOptions{
		LabelSelector: selector, ResourceVersion: rv, ResourceVersionMatch: match,
	})
	outcome := listOutcome{Call: call}
	if err != nil {
		outcome.Error = describeFailure(err, time.Since(start))
		return outcome
	}
	outcome.ResourceVersion = list.ResourceVersion
	for _, item := range list.Items {
		outcome.Items = append(outcome.Items, listed{Name: item.Name, ResourceVersion: item.ResourceVersion})
	}
	sort.Slice(outcome.Items, func(i, j int) bool { return outcome.Items[i].Name < outcome.Items[j].Name })
	return outcome
}

var digits = regexp.MustCompile(`[0-9]+`)

func describeFailure(err error, took time.Duration) *failure {
	f := &failure{
		Reason: string(apierrors.ReasonForError(err)), Message: digits.ReplaceAllString(err.Error(), "N"), took: took,
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		f.Code = status.Status().Code
	}
	switch {
	case took < time.Second:
		f.Took = "under 1s"
	case took < 5*time.Second:
		f.Took = "1s to 5s"
	case took < 10*time.Second:
		f.Took = "5s to 10s"
	default:
		f.Took = "10s or more"
	}
	return f
}

// showsExactly reports whether items are exactly want, by name, each at its wanted version ("" for
// any version).
func showsExactly(items []listed, want map[string]string) bool {
	if len(items) != len(want) {
		return false
	}
	for _, item := range items {
		rv, ok := want[item.Name]
		if !ok || (rv != "" && rv != item.ResourceVersion) {
			return false
		}
	}
	return true
}

func tokenize(items []listed) {
	for i := range items {
		items[i].ResourceVersion = rvToken(items[i].ResourceVersion)
	}
}

func mustVersion(t *testing.T, rv string) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(rv, 10, 64)
	if err != nil {
		t.Fatalf("resourceVersion %q is not a number", rv)
	}
	return n
}

// rvToken marks a resourceVersion of this run's writes, for syncPositions to number by rank.
func rvToken(rv string) string { return "RV:" + rv + ":RV" }

var rvTokens = regexp.MustCompile(`RV:([0-9]+):RV`)

// renderPositions writes facts as YAML, each marked resourceVersion as <rv-N> by numeric rank.
func renderPositions(t *testing.T, facts []fact) []byte {
	t.Helper()
	var body bytes.Buffer
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)
	if err := enc.Encode(map[string]any{"facts": facts}); err != nil {
		t.Fatalf("encode facts: %v", err)
	}
	seen := map[uint64]struct{}{}
	for _, m := range rvTokens.FindAllStringSubmatch(body.String(), -1) {
		seen[mustVersion(t, m[1])] = struct{}{}
	}
	ranked := make([]uint64, 0, len(seen))
	for n := range seen {
		ranked = append(ranked, n)
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i] < ranked[j] })
	rank := map[string]string{}
	for i, n := range ranked {
		rank[strconv.FormatUint(n, 10)] = fmt.Sprintf("<rv-%d>", i+1)
	}
	out := rvTokens.ReplaceAllStringFunc(body.String(), func(token string) string {
		return rank[rvTokens.FindStringSubmatch(token)[1]]
	})
	header := "# Written by TestListPositionsAcrossTypes (test/mutationlab/e2e/list_positions_test.go).\n" +
		"# What the save barrier relies on about resourceVersions and lists, measured against the API\n" +
		"# server. <rv-N> numbers the resourceVersions of this run's own writes by numeric rank; a\n" +
		"# list taken now also counts other components' writes, so it is <list-rv-now>.\n"
	return []byte(header + out)
}

// syncPositions compares the rendered facts with the golden file, or rewrites it when
// MUTATIONLAB_UPDATE is set.
func syncPositions(t *testing.T, facts []fact) {
	t.Helper()
	got := renderPositions(t, facts)
	path := filepath.Join("..", "corpus", positionsCorpusDir, "measured.yaml")
	if os.Getenv("MUTATIONLAB_UPDATE") != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		t.Logf("updated %s", path)
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("corpus mismatch in %s (run `task lab-corpus-update` to accept); got:\n%s", path, got)
	}
}
