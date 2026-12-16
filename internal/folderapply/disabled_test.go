// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// disable annotates a ConfigMap configbutler.ai/reconcile: disabled, or takes that away again.
func (fx *fixture) disable(name string, disabled bool) {
	fx.edit(name, func(cm *unstructured.Unstructured) {
		annotations := cm.GetAnnotations()
		delete(annotations, ReconcileAnnotation)
		if disabled {
			annotations[ReconcileAnnotation] = "disabled"
		}
		cm.SetAnnotations(annotations)
	})
}

func (fx *fixture) color() string {
	color, _, _ := unstructured.NestedString(fx.live("ConfigMap", "settings").Object, "data", "color")
	return color
}

// withColor is webFolder with another value in settings.
func withColor(ns, color string, flags ...string) map[string]string {
	files := webFolder(ns, 1, flags...)
	files["apps/web/settings.yaml"] = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\ndata:\n  color: " +
		color + "\n"
	return files
}

// An object somebody annotated configbutler.ai/reconcile: disabled on the cluster is neither written nor pruned,
// and the rest of the folder is applied. Once the annotation is gone the object is the folder's again, its prune
// included.
func TestScenario_AnObjectAnnotatedReconcileDisabledIsLeftAsItIs(t *testing.T) {
	fx := newFixture(t, "s-disabled", true)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(withColor(fx.ns, "blue", "alpha")).Phase)
	fx.disable("settings", true)
	fx.disable("flag-alpha", true)
	version := fx.live("ConfigMap", "settings").GetResourceVersion()

	run := fx.run(withColor(fx.ns, "green", "alpha", "beta"))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 1, "flag-beta alone")
	require.Equal(t, version, fx.live("ConfigMap", "settings").GetResourceVersion())

	run = fx.run(withColor(fx.ns, "green", "beta"))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Empty(t, run.Deleted, "flag-alpha left the folder, and stays")
	fx.live("ConfigMap", "flag-alpha")

	fx.disable("settings", false)
	uid := string(fx.live("ConfigMap", "settings").GetUID())
	files := withColor(fx.ns, "green", "beta")
	files["apps/web/kustomization.yaml"] = "namespace: " + fx.ns + "\nresources: [deployment.yaml]\n"
	run = fx.run(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Contains(t, run.Deleted, uid, "its uid was kept while it was left alone")
}

// The annotation in Git does the same: the object is not created.
func TestScenario_AnObjectGitAnnotatesReconcileDisabledIsNotWritten(t *testing.T) {
	fx := newFixture(t, "s-disabled-in-git", true)
	files := withColor(fx.ns, "blue", "alpha")
	files["apps/web/flag-alpha.yaml"] = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: flag-alpha\n" +
		"  annotations: {" + ReconcileAnnotation + ": disabled}\n"
	run := fx.run(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 2)
}

// Annotated between the read and the write, the object is read again after the conflict, and left as it is.
func TestScenario_AnObjectAnnotatedReconcileDisabledMeanwhileIsNotWritten(t *testing.T) {
	fx := newFixture(t, "s-disabled-meanwhile", false)
	require.Equal(t, protocol.PhaseSucceeded, fx.run(withColor(fx.ns, "blue")).Phase)
	var f faults
	f.add("configmaps", "settings", meanwhile(func() { fx.disable("settings", true) }))
	fx.withFaults(&f)
	run := fx.run(withColor(fx.ns, "green"))
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Equal(t, "blue", fx.color())
	require.Empty(t, run.Written)
}

// A Namespace left as it is is not waited for: waiting lists every Namespace, which an applier that may
// write one namespace is often not allowed to.
func TestScenario_ANamespaceLeftAsItIsIsNotWaitedFor(t *testing.T) {
	fx := newFixture(t, "s-disabled-namespace", false)
	var listed atomic.Bool
	wrapped := fx.config.WrapTransport
	fx.config.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		if wrapped != nil {
			rt = wrapped(rt)
		}
		return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces" {
				listed.Store(true)
			}
			return rt.RoundTrip(r)
		})
	}
	fx.restart(false)
	files := webFolder(fx.ns, 1)
	files["apps/web/kustomization.yaml"] += "  - namespace.yaml\n"
	files["apps/web/namespace.yaml"] = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: x\n"
	require.Equal(t, protocol.PhaseSucceeded, fx.run(files).Phase)
	require.True(t, listed.Load(), "one that is written is")
	listed.Store(false)
	files["apps/web/namespace.yaml"] += "  annotations: {" + ReconcileAnnotation + ": disabled}\n"
	run := fx.run(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.False(t, listed.Load())
}
