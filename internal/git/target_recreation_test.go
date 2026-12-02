// SPDX-License-Identifier: Apache-2.0

package git

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// A GitTarget deleted and created again under its name starts again at the same generation, with
// another spec. A footprint is proven against the GitTarget's UID as well as its generation, so no
// proof of the old GitTarget is used for the new one: not its cached index, not an open window's
// proof, not the check before a commit. Without the UID, a GitTarget recreated as an overlay was
// proven with its predecessor's plain folder, and the base's window stayed open beside it.

// recreateAt deletes the fixture's GitTarget name, at generation 1 with UID "old-<name>", once its
// footprint is proven and cached, and creates it again at path with UID "new-<name>" and the same
// generation. It hands the loop the TargetChange the reconcile then sends.
func recreateAt(f *echoFixture, name, path string, prove Event) {
	f.t.Helper()
	var old configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, keyOf(name), &old))
	old.Generation, old.UID = 1, types.UID("old-"+name)
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &old))
	before := f.loop.proveEvents(name, "default", []Event{prove})
	require.False(f.t, before.everywhere, "precondition: the old GitTarget's folder is proven self-contained")
	require.NoError(f.t, f.worker.Client.Delete(f.worker.ctx, &old))

	fresh := old.DeepCopy()
	fresh.ResourceVersion, fresh.UID, fresh.Spec.Path = "", types.UID("new-"+name), path
	require.NoError(f.t, f.worker.Client.Create(f.worker.ctx, fresh))
	f.loop.handleQueueItem(WorkItem{TargetChange: targetChangeOf(fresh)})
}

// The recreated GitTarget's folder reads outside its spec.path, so its writes are unknown everywhere;
// the old GitTarget's cached index, of a self-contained folder, is not reused.
func TestTargetRecreation_TheOldIndexIsNotReused(t *testing.T) {
	f := newAdmissionFixture(t, "recreation-index", map[string]string{
		"overlay/kustomization.yaml": kustomizationOf("../" + echoTarget),
		echoTarget + "/kustomization.yaml": kustomizationOf(
			"default/configmaps/x.yaml", "default/configmaps/z.yaml", "default/configmaps/q.yaml"),
	})
	recreateAt(f, echoTarget, "overlay", echoEvent("x", "x2"))

	after := f.loop.proveEvents(echoTarget, "default", []Event{echoEvent("x", "x2")})
	assert.True(t, after.everywhere, "the recreated GitTarget reads another folder, got %s", after.String())
	rev, ok := f.loop.currentRevision(echoTarget, "default")
	require.True(t, ok)
	assert.Equal(t, "new-"+echoTarget, rev.uid)
	assert.False(t, f.worker.provenOnCheckout(ResolvedTargetMetadata{Name: echoTarget, Namespace: "default"},
		footprintRevision{uid: "old-" + echoTarget, generation: rev.generation, resets: rev.resets,
			commits: rev.commits}),
		"a commit proven against the old GitTarget is not checked as if proven against the new one")
}

// The resync lifecycle: team-b is recreated as an overlay over team-a while alice's window edits the
// base, and its first resync asks for the image the base held. The resync must land after alice's
// window, so the overlay renders the resync's image. Reusing the old team-b's cached index, of a
// self-contained folder, kept alice's window open beside the resync, which found nothing to change
// against the base Git held; alice's base commit, landing after, showed through the overlay.
func TestTargetRecreation_ARecreatedOverlaysResyncLandsAfterTheBaseWindow(t *testing.T) {
	overlay := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: production\n" +
		"resources:\n- ../team-a\nimages:\n- name: ghcr.io/example/podinfo\n  newName: ghcr.io/example/podinfo\n"
	f := newAdmissionFixture(t, "recreation-overlay", map[string]string{
		echoTarget + "/deployment.yaml":    overlayBaseDeploymentYAML,
		echoTarget + "/kustomization.yaml": kustomizationOf("deployment.yaml"),
		"overlay/kustomization.yaml":       overlay,
	})
	f.worker.mapper = deploymentAndConfigMapMapper()
	bumpGitTarget(f, echoTarget, func(target *configv1alpha3.GitTarget) { target.Spec.SerializeNamespace = new(bool) })
	bootstrapTeamB(f)
	recreateAt(f, "team-b", "overlay", teamBEvent("bob", "b2"))
	f.writeWindow(baseEdit("ghcr.io/example/podinfo:6.5.0"))

	require.NoError(t, resyncOf(f, "team-b", desiredOf(overlayEdit("ghcr.io/example/podinfo:6.3.0"))).Err)
	assert.Empty(t, f.loop.windows.all(), "the overlay's resync closed the base's window first")

	f.loop.pushPending()
	assert.Contains(t, f.onMain(echoTarget+"/deployment.yaml"), "image: ghcr.io/example/podinfo:6.5.0",
		"alice's base edit is published")
	resources, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).
		Run(filesys.MakeFsOnDisk(), filepath.Join(f.worker.repoPath(), "overlay"))
	require.NoError(t, err)
	rendered, err := resources.AsYaml()
	require.NoError(t, err)
	assert.Contains(t, string(rendered), "image: ghcr.io/example/podinfo:6.3.0", "the resync's overlay image stands")
}
