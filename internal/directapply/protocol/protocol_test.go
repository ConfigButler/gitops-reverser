// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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

func TestMatches_ASecretIsComparedByHashes(t *testing.T) {
	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "data": map[string]any{"motto": "c2VjcmV0"},
	}}
	expect := map[string]string{"/data/motto": ExpectedValue(true, "/data/motto", "c2VjcmV0")}
	require.True(t, strings.HasPrefix(expect["/data/motto"], "sha256:"))
	require.True(t, Matches(secret, expect))
	secret.Object["data"] = map[string]any{"motto": "b3RoZXI="}
	require.False(t, Matches(secret, expect))
}

func TestPointers_EscapeSlashesAndTildes(t *testing.T) {
	obj := map[string]any{"metadata": map[string]any{"labels": map[string]any{"app.kubernetes.io/name": "web"}}}
	p := "/metadata/labels/" + EscapePointer("app.kubernetes.io/name")
	require.Equal(t, "/metadata/labels/app.kubernetes.io~1name", p)
	v, ok := ValueAt(obj, p)
	require.True(t, ok)
	require.Equal(t, "web", v)
}
