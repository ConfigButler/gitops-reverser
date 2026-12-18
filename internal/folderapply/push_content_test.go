// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// A merge lands while the content of the object is what was merged. The status is no part of that, and everything else
// is: the tests run against a real API server, since it is the one that checks.

// alwaysBefore runs do before each patch of the named object, dry runs too, for the rest of the test.
func (p *pushed) alwaysBefore(resource, name string, do func()) {
	p.config.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPatch && strings.HasSuffix(req.URL.Path, "/"+resource+"/"+name) {
				do()
			}
			return rt.RoundTrip(req)
		})
	}
	p.restart(true)
}

// reports writes the status of the object a manifest describes, as its controller does.
func (p *pushed) reports(content string, value int64, field string) {
	p.t.Helper()
	u := p.get(content)
	require.NoError(p.t, unstructured.SetNestedField(u.Object, value, "status", field))
	require.NoError(p.t, p.env.client.Status().Update(context.Background(), u, client.FieldOwner("controller")))
}

func TestPush_AStatusThatChangesAllTheTimeDoesNotStopTheWrite(t *testing.T) {
	serveMenus(t)
	lunch := menu("", "{name: soup, price: 4}", "name: Jan")
	for name, tc := range map[string]struct {
		resource, object, before, after, field string
	}{
		"a Deployment": {"deployments", "web", deployment("nginx:1", ""), deployment("nginx:2", ""), "observedGeneration"},
		"a custom resource": {"menus", "lunch", lunch, menu("currency: USD,", "{name: soup, price: 4}", "name: Jan"),
			"served"},
	} {
		t.Run(name, func(t *testing.T) {
			p := inSync(t, map[string]string{tc.object: tc.before})
			var n int64
			p.alwaysBefore(tc.resource, tc.object, func() { n++; p.reports(tc.before, n, tc.field) })
			run := p.push(map[string]string{tc.object: tc.after})
			p.succeeds(run)
			require.Equal(t, int64(2), n, "one dry run and one write, and neither is sent again")
			live := p.get(tc.after)
			require.Len(t, run.Written, 1)
			require.Equal(t, live.GetResourceVersion(), run.Written[0].Version)
			status, _, _ := unstructured.NestedInt64(live.Object, "status", tc.field)
			require.Equal(t, n, status)
		})
	}
}

// Each edit lands after the object was read, once before the dry run and once before the write. It stays, and so does
// the rest of the push.
func TestPush_AnEditOfAnyPartIsSeenBetweenTheReadAndTheWrite(t *testing.T) {
	serveMenus(t)
	a := configMapOf("a", "a: '1', b: '1'")
	lunch := menu("", "{name: soup, price: 4}", "name: Jan, city: Delft")
	type part struct {
		path  []string
		value any
	}
	meta := map[string]part{
		"the first label":      {[]string{"metadata", "labels"}, map[string]any{"team": "api"}},
		"a finalizer":          {[]string{"metadata", "finalizers"}, []any{"example.com/hold"}},
		"an annotation":        {[]string{"metadata", "annotations", "example.com/note"}, "api"},
		"nothing of the field": {[]string{"metadata", "labels", "other"}, "api"},
	}
	for name, tc := range map[string]struct {
		resource, object, before string
		after                    string
		edits                    map[string]part
		pushed                   []string
		want                     any
	}{
		"a ConfigMap": {"configmaps", "a", a, strings.Replace(configMapOf("a", "a: '1', b: '9'"), "{name: a}",
			"{name: a, labels: {team: git}, annotations: {example.com/note: git}}", 1),
			map[string]part{
				"the data":                   {[]string{"data", "a"}, "2"},
				"a field that was not there": {[]string{"binaryData"}, map[string]any{"c": "Yw=="}},
			}, []string{"data", "b"}, "9"},
		"a custom resource": {"menus", "lunch", lunch, strings.Replace(
			menu("currency: USD,", "{name: soup, price: 4}", "name: Jan, city: Delft"), "{name: lunch}",
			"{name: lunch, labels: {team: git}, annotations: {example.com/note: git}}", 1),
			map[string]part{"the spec": {[]string{"spec", "supplier", "city"}, "Leiden"}},
			[]string{"spec", "currency"}, "USD"},
	} {
		for what, e := range meta {
			tc.edits[what] = e
		}
		for what, e := range tc.edits {
			for when, dryRun := range map[string]bool{"before the dry run": true, "before the write": false} {
				t.Run(name+"/"+what+"/"+when, func(t *testing.T) {
					p := inSync(t, map[string]string{tc.object: tc.before})
					p.faults.rules = append(p.faults.rules, &faultRule{
						method: http.MethodPatch, resource: tc.resource, name: tc.object, dryRun: dryRun,
						act: meanwhile(func() { p.edits(tc.before, e.value, e.path...) }),
					})
					run := p.push(map[string]string{tc.object: tc.after})
					require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
					live := p.get(tc.before)
					got, _, _ := unstructured.NestedFieldNoCopy(live.Object, e.path...)
					if want, isMap := e.value.(map[string]any); isMap {
						require.Subset(t, got, want)
					} else {
						require.Equal(t, e.value, got)
					}
					got, _, _ = unstructured.NestedFieldNoCopy(live.Object, tc.pushed...)
					require.Equal(t, tc.want, got)
					p.edits(tc.before, []any{}, "metadata", "finalizers")
				})
			}
		}
	}
}

// The first annotation of an object that had none, also not the FolderApplier's.
func TestPush_TheFirstAnnotationDuringTheApplyStays(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, nil)
	p.creates(a)
	p.git = p.folder(map[string]string{"a": a})
	require.Empty(t, p.get(a).GetAnnotations())
	p.faults.add("configmaps", "a", meanwhile(func() {
		p.edits(a, map[string]any{"note": "api"}, "metadata", "annotations")
	}))
	p.succeeds(p.push(map[string]string{"a": a}))
	require.Equal(t, map[string]string{"note": "api", protocol.OwnerAnnotation: "test/web"}, p.get(a).GetAnnotations())
}

// The API server compares the JSON as text: what it escapes, and how it writes a number, has to be the same on both
// sides, or no push to such an object would ever land.
func TestPush_ToAnObjectWithCharactersThatJSONEscapes(t *testing.T) {
	held := `a: "<b> & 'c' \" \\ é   \t\n 😀", b: '1'`
	p := inSync(t, map[string]string{"a": configMapOf("a", held)})
	run := p.push(map[string]string{"a": configMapOf("a", strings.Replace(held, "b: '1'", "b: '<9>'", 1))})
	p.succeeds(run)
	require.Len(t, run.Written, 1)
	require.Equal(t, "<9>", dataOf(p.get(configMapOf("a", "")))["b"])
}

// A merge patch takes null for "remove", and a JSON patch does not.
func TestPush_OfAnExplicitNullIsWritten(t *testing.T) {
	serveMenus(t)
	closing := func(at string) string {
		return menu("closes: "+at+",", "{name: soup, price: 4}", "name: Jan")
	}
	for name, before := range map[string]string{
		"in place of a value": closing("'22:00'"),
		"where nothing was":   menu("", "{name: soup, price: 4}", "name: Jan"),
	} {
		t.Run(name, func(t *testing.T) {
			p := inSync(t, map[string]string{"lunch": before})
			run := p.push(map[string]string{"lunch": closing("null")})
			p.succeeds(run)
			require.Len(t, run.Written, 1)
			spec := p.get(before).Object["spec"].(map[string]any)
			require.Contains(t, spec, "closes")
			require.Nil(t, spec["closes"])

			p.git = p.folder(map[string]string{"lunch": closing("null")})
			p.gitHasTheClusters("lunch", before)
			p.succeeds(p.push(map[string]string{"lunch": closing("'23:00'")}))
			require.Equal(t, "23:00", p.get(before).Object["spec"].(map[string]any)["closes"])
		})
	}
}

// The object is not valid, whoever looks: it is sent once, and the reason is the API server's.
func TestPush_ThatIsNotValidIsRefusedAtOnceWithTheAPIServersReason(t *testing.T) {
	p := inSync(t, map[string]string{"web": autoscaler(1)})
	requests := p.counted(p.faults)
	run := p.push(map[string]string{"web": autoscaler(50)})
	require.Equal(t, protocol.CauseWriteRefused, run.Cause)
	require.Contains(t, run.Reason, "must be greater than or equal to `minReplicas`")
	require.Equal(t, 1, requests.dryRuns)
	require.Zero(t, requests.writes)
}

// The edit that makes the push invalid comes after the object was read: first the content is another one, and then it
// is the same and refused.
func TestPush_AnEditDuringTheApplyThatDoesNotFitThePushIsRefused(t *testing.T) {
	for when, dryRun := range map[string]bool{"before the dry run": true, "before the write": false} {
		t.Run(when, func(t *testing.T) {
			p := inSync(t, map[string]string{"web": autoscaler(1)})
			p.faults.rules = append(p.faults.rules, &faultRule{
				method: http.MethodPatch, resource: "horizontalpodautoscalers", name: "web", dryRun: dryRun,
				act: meanwhile(func() { p.edits(autoscaler(1), int64(3), "spec", "maxReplicas") }),
			})
			run := p.push(map[string]string{"web": autoscaler(5)})
			require.Equal(t, protocol.CauseWriteRefused, run.Cause)
			require.Contains(t, run.Reason, "maxReplicas")
			require.Empty(t, run.Written)
			requireKept(t, run, protocol.KeptRefused, p.ns, "spec.minReplicas")
			lowest, _, _ := unstructured.NestedInt64(p.get(autoscaler(1)).Object, "spec", "minReplicas")
			require.Equal(t, int64(1), lowest)
		})
	}
}

// It is deleted and made again with the same content after it was read. That is another object.
func TestPush_AnObjectMadeAgainDuringTheApplyIsLeft(t *testing.T) {
	a := configMapOf("a", "a: '1'")
	p := inSync(t, map[string]string{"a": a})
	p.faults.add("configmaps", "a", meanwhile(func() {
		again := p.get(a)
		p.deletes(a)
		again.SetResourceVersion("")
		again.SetUID("")
		require.NoError(t, p.env.client.Create(context.Background(), again))
	}))
	run := p.push(map[string]string{"a": configMapOf("a", "a: '9'")})
	p.succeeds(run, protocol.Kept{Object: protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Name: "a"},
		Reason: protocol.KeptRecreated})
	require.Equal(t, map[string]any{"a": "1"}, dataOf(p.get(a)))
}

func TestPointer_EscapesTheNameOfAField(t *testing.T) {
	require.Equal(t, "/metadata/labels/example.com~1a~0b", pointer("/metadata/labels", "example.com/a~b"))
}

// A ConfigMap without data is a whole object all the same.
func TestReadKnown_TellsAWholeObjectFromOneThatIsOnlyNamed(t *testing.T) {
	for entry, whole := range map[string]bool{
		`{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"namespace": "shop", "name": "a"}}`:                 false,
		`{"apiVersion": "v1", "kind": "Secret", "metadata": {"namespace": "shop", "name": "a", "uid": "u1"}}`:       false,
		`{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "a", "uid": "u1", "resourceVersion": "7"}}`: true,
		`{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "a"}, "data": {"a": "1"}}`:                  true,
	} {
		known, err := readKnown([]json.RawMessage{[]byte(entry)})
		require.NoError(t, err)
		require.Len(t, known, 1)
		for _, k := range known {
			require.Equal(t, whole, k.whole, entry)
		}
	}
}

// requireKept requires that the run kept an edit of the HorizontalPodAutoscaler, and of nothing else.
func requireKept(t *testing.T, run protocol.Run, reason protocol.KeptReason, ns string, fields ...string) {
	t.Helper()
	require.Equal(t, []protocol.Kept{{Reason: reason, Fields: fields, Object: protocol.ObjectRef{
		APIVersion: "autoscaling/v2", Kind: "HorizontalPodAutoscaler", Namespace: ns, Name: "web"}}}, run.Kept)
}

// Whoever asked takes the push to such an object back, so it is only named when an edit is in the way and the API
// server refused what the two make together.
func TestPush_ThatIsRefusedNamesTheObjectOnlyWhenItWasEdited(t *testing.T) {
	t.Run("an edit that does not fit", func(t *testing.T) {
		p := inSync(t, map[string]string{"web": autoscaler(1)})
		p.edits(autoscaler(1), int64(3), "spec", "maxReplicas")
		requireKept(t, p.push(map[string]string{"web": autoscaler(5)}), protocol.KeptRefused, p.ns, "spec.minReplicas")
	})
	t.Run("nobody edited it", func(t *testing.T) {
		p := inSync(t, map[string]string{"web": autoscaler(1)})
		run := p.push(map[string]string{"web": autoscaler(50)})
		require.Equal(t, protocol.CauseWriteRefused, run.Cause)
		require.Empty(t, run.Kept)
	})
	t.Run("the applier may not write it", func(t *testing.T) {
		p := inSync(t, map[string]string{"a": configMapOf("a", "a: '1', b: '1'")})
		p.edits(configMapOf("a", ""), "2", "data", "a")
		p.faults.add("configmaps", "a", forbidden)
		run := p.push(map[string]string{"a": configMapOf("a", "a: '1', b: '9'")})
		require.Equal(t, protocol.CauseWriteRefused, run.Cause)
		require.Empty(t, run.Kept)
	})
}

func TestRefusesContent(t *testing.T) {
	gr := schema.GroupResource{Resource: "configmaps"}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"not valid":      {apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, "a", nil), true},
		"cannot be read": {apierrors.NewBadRequest("unknown field"), true},
		"an admission webhook": {apierrors.NewForbidden(gr, "a",
			errors.New(`admission webhook "x" denied the request: no`)), true},
		"no right":          {apierrors.NewForbidden(gr, "a", errors.New("User cannot patch")), false},
		"a full quota":      {apierrors.NewForbidden(gr, "a", errors.New("exceeded quota: q")), false},
		"changed meanwhile": {apierrors.NewConflict(gr, "a", errContentChanged), false},
		"no answer":         {errConnectionReset, false},
	} {
		require.Equal(t, tc.want, refusesContent(tc.err), name)
		require.Equal(t, tc.want, refusesContent(withhold(tc.err)), name+", withheld")
	}
}

// An edit that GitOps Reverser refuses is put back, and no other: not of the object beside it, nor of the one the same
// push changed.
func TestPush_ReappliesOnlyTheObjectsItIsAskedTo(t *testing.T) {
	a, b, c := configMapOf("a", "a: '1'"), configMapOf("b", "b: '1'"), configMapOf("c", "a: '1', c: '1'")
	p := inSync(t, map[string]string{"a": a, "b": b, "c": c})
	p.edits(a, "refused", "data", "a")
	p.edits(b, "2", "data", "b")
	p.edits(c, "2", "data", "c")
	req := p.pushRequest(p.folder(map[string]string{"a": a, "b": b, "c": configMapOf("c", "a: '9', c: '1'")}))
	req.Reapply = []protocol.ObjectRef{{APIVersion: "v1", Kind: "ConfigMap", Namespace: p.ns, Name: "a"}}
	run, err := p.applier.Run(context.Background(), req, nil)
	require.NoError(t, err)
	p.succeeds(run)
	require.Equal(t, map[string]any{"a": "1"}, dataOf(p.get(a)))
	require.Equal(t, map[string]any{"b": "2"}, dataOf(p.get(b)))
	require.Equal(t, map[string]any{"a": "9", "c": "2"}, dataOf(p.get(c)))
}

// The dry run asks about every object, so whoever asked knows all that does not fit at once.
func TestPush_NamesEveryObjectOfAStageThatIsRefused(t *testing.T) {
	named := func(name string, lowest int) string {
		return strings.Replace(autoscaler(lowest), "{name: web}", "{name: "+name+"}", 1)
	}
	p := inSync(t, map[string]string{"one": named("one", 1), "two": named("two", 1), "three": named("three", 1)})
	for _, name := range []string{"one", "two"} {
		p.edits(named(name, 1), int64(3), "spec", "maxReplicas")
	}
	run := p.push(map[string]string{"one": named("one", 5), "two": named("two", 5), "three": named("three", 5)})
	require.Equal(t, protocol.CauseWriteRefused, run.Cause)
	require.Empty(t, run.Written)
	require.Len(t, run.Kept, 2)
	require.Equal(t, []string{"one", "two"}, []string{run.Kept[0].Object.Name, run.Kept[1].Object.Name})
	require.Contains(t, run.Reason, "/one dry run failed")
	require.Contains(t, run.Reason, "/two dry run failed")
}
