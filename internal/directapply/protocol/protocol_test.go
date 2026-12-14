// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestReadEvents_AReportWithoutAnEndIsBroken(t *testing.T) {
	var buf bytes.Buffer
	w := NewEventWriter(&buf)
	require.NoError(t, w.Write(Event{Event: EventPlan}))
	var got []Event
	err := ReadEvents(strings.NewReader(buf.String()), func(ev Event) { got = append(got, ev) })
	require.ErrorIs(t, err, ErrReportBroken)
	require.Len(t, got, 1)

	require.NoError(t, w.Write(Event{Event: EventEnd, Phase: PhaseSucceeded}))
	require.NoError(t, ReadEvents(strings.NewReader(buf.String()), func(Event) {}))
	require.ErrorIs(t, ReadEvents(strings.NewReader(buf.String()+"{not json\n"), func(Event) {}), ErrReportBroken)
}

// managed gives obj a managedFields entry of manager, by Apply, owning fieldsV1.
func managed(obj *unstructured.Unstructured, manager, fieldsV1 string) *unstructured.Unstructured {
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{{
		Manager: manager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1",
		FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(fieldsV1),
	}})
	return obj
}

func testKey(t *testing.T) []byte {
	t.Helper()
	key, err := NewKey()
	require.NoError(t, err)
	return key
}

func TestExpected_ASecretIsComparedByHashes(t *testing.T) {
	key := testKey(t)
	secret := managed(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "data": map[string]any{"motto": "c2VjcmV0"},
	}}, "applier", `{"f:data":{"f:motto":{}}}`)
	expect := Expected(secret, "applier", key)
	require.Len(t, expect, 1)
	require.True(t, strings.HasPrefix(expect["/f:data/f:motto"], "hmac-sha256:"), "%v", expect)
	require.True(t, Matches(secret, expect, key))
	secret.Object["data"] = map[string]any{"motto": "b3RoZXI="}
	require.False(t, Matches(secret, expect, key))
}

// A hash of a Secret's value checks a guess only with the request's key: the same value under
// another key, or the plain SHA-256 of a guess, says nothing.
func TestExpected_ASecretsHashChecksAGuessOnlyWithTheRequestsKey(t *testing.T) {
	secret := managed(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"namespace": "team", "name": "db"},
		"data": map[string]any{"pin": "MTIzNA==", "copy": "MTIzNA=="},
	}}, "applier", `{"f:data":{"f:pin":{},"f:copy":{}}}`)
	key := testKey(t)
	expect := Expected(secret, "applier", key)
	unkeyed := sha256.Sum256([]byte(`"MTIzNA=="`))
	for field, value := range expect {
		require.NotContains(t, value, hex.EncodeToString(unkeyed[:]), "%s holds no unkeyed hash", field)
		require.NotContains(t, value, "MTIzNA", "%s holds no value", field)
	}
	require.NotEqual(t, expect["/f:data/f:pin"], expect["/f:data/f:copy"], "two fields holding one value differ")
	require.False(t, Matches(secret, expect, testKey(t)), "another key checks nothing")
	require.NotEqual(t, Expected(secret, "applier", testKey(t)), expect, "each request hashes anew")
}

// The applier owns one container of a list; a sidecar someone adds is another item, and changes
// nothing the expectations compare.
func TestExpected_ListItemsAreComparedByKey(t *testing.T) {
	deployment := func(containers ...any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": containers}}},
		}}
	}
	web := map[string]any{"name": "web", "image": "nginx:1.28"}
	dry := managed(
		deployment(web),
		"applier",
		`{"f:spec":{"f:template":{"f:spec":{"f:containers":{"k:{\"name\":\"web\"}":{".":{},"f:name":{},"f:image":{}}}}}}}`,
	)
	expect := Expected(dry, "applier", nil)
	require.Contains(t, expect, `/f:spec/f:template/f:spec/f:containers/k:{"name":"web"}/f:image`)

	sidecar := map[string]any{"name": "sidecar", "image": "busybox"}
	require.True(
		t,
		Matches(deployment(sidecar, web), expect, nil),
		"a sidecar before the item changes nothing compared",
	)
	require.False(t, Matches(deployment(map[string]any{"name": "web", "image": "nginx:hotfix"}), expect, nil))
}

func TestRemoveField_RemovesAFieldInsideAListItem(t *testing.T) {
	obj := map[string]any{"spec": map[string]any{"containers": []any{
		map[string]any{"name": "web", "image": "nginx"}, map[string]any{"name": "sidecar", "image": "busybox"},
	}}}
	p, ok := ParseFieldKey(`/f:spec/f:containers/k:{"name":"sidecar"}/f:image`)
	require.True(t, ok)
	require.True(t, RemoveField(obj, p))
	require.Equal(t, map[string]any{"name": "sidecar"}, obj["spec"].(map[string]any)["containers"].([]any)[1])

	item, ok := ParseFieldKey(`/f:spec/f:containers/k:{"name":"web"}`)
	require.True(t, ok)
	require.True(t, RemoveField(obj, item))
	require.Len(t, obj["spec"].(map[string]any)["containers"], 1)
	require.False(t, RemoveField(obj, item), "gone")
}

func TestPointers_EscapeSlashesAndTildes(t *testing.T) {
	obj := map[string]any{"metadata": map[string]any{"labels": map[string]any{"app.kubernetes.io/name": "web"}}}
	p := "/metadata/labels/" + EscapePointer("app.kubernetes.io/name")
	require.Equal(t, "/metadata/labels/app.kubernetes.io~1name", p)
	v, ok := ValueAt(obj, p)
	require.True(t, ok)
	require.Equal(t, "web", v)
}
