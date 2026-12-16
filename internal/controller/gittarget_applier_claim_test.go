// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/applier"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/watch"
)

// claimTarget is the GitTarget team-a/checkout mirroring through the KubeProvider
// claimLocalProvider on branch main, naming the FluxClaim checkout when named is set.
func claimTarget(named bool) *configbutleraiv1alpha3.GitTarget {
	target := &configbutleraiv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "team-a"},
		Spec: configbutleraiv1alpha3.GitTargetSpec{
			KubeProviderRef: claimProviderRef(claimLocalProvider),
			GitBranchRef:    meta.NamespacedObjectReference{Name: gitBranchNameForTest("platform", "main")},
			Path:            "apps",
		},
	}
	if named {
		target.Spec.ApplierClaimRef = &configbutleraiv1alpha3.ApplierClaimReference{
			Kind: configbutleraiv1alpha3.ApplierClaimKindFlux, Name: "checkout",
		}
	}
	return target
}

// claimDestination is what claimTarget's spec.gitBranchRef resolves to: branch main of the test
// repository.
func claimDestination() gitDestination {
	branch := gitBranch("platform", "team-a")
	return gitDestination{
		key:    ctrlclient.ObjectKeyFromObject(branch),
		branch: branch,
		provider: &configbutleraiv1alpha3.GitProvider{
			Spec: configbutleraiv1alpha3.GitProviderSpec{URL: applierTestRepo},
		},
	}
}

// auditedProvider is claimTarget's KubeProvider, on whose audit route a fact has arrived: its
// GitTargets' folders may be applied back.
func auditedProvider() *configbutleraiv1alpha3.KubeProvider {
	provider := &configbutleraiv1alpha3.KubeProvider{
		ObjectMeta: metav1.ObjectMeta{Name: claimLocalProvider, Namespace: "team-a"},
	}
	provider.Status.AuditRoute = provider.AuditRoute()
	provider.Status.Conditions = []metav1.Condition{{
		Type: KubeProviderConditionAuditFactsReceived, Status: metav1.ConditionTrue, Reason: ReasonFactsReceived,
		LastTransitionTime: metav1.Now(),
	}}
	return provider
}

// readyClaim is the FluxClaim checkout, as its reconciler published it: Ready with status,
// Stalled when stalled, and applying branch of the test repository.
func readyClaim(status metav1.ConditionStatus, reason string, stalled bool, branch string) ctrlclient.Object {
	applierClaim := testFluxClaim(claimLocalProvider)
	stalledStatus := metav1.ConditionFalse
	if stalled {
		stalledStatus = metav1.ConditionTrue
	}
	applierClaim.Status.Conditions = []metav1.Condition{
		{Type: ConditionTypeReady, Status: status, Reason: reason, Message: "as published", ObservedGeneration: 1,
			LastTransitionTime: metav1.Now()},
		{Type: ConditionTypeStalled, Status: stalledStatus, Reason: reason, ObservedGeneration: 1,
			LastTransitionTime: metav1.Now()},
	}
	applierClaim.Status.Source = &configbutleraiv1alpha3.FluxClaimSource{
		URL:    "https://github.com/acme/platform",
		Branch: branch,
	}
	return applierClaim
}

func TestObserveApplierClaim_NoReferenceRemovesTheCondition(t *testing.T) {
	target := claimTarget(false)
	target.Status.Conditions = []metav1.Condition{{Type: GitTargetConditionApplierClaimReady, Status: "True"}}
	st := beginStatus(nil, nil, target)

	r := &GitTargetReconciler{Client: claimTestClient(t)}
	_, present := r.observeApplierClaim(context.Background(), st, target, claimDestination(), auditedProvider())

	assert.False(t, present)
	assert.Nil(t, findCondition(target.Status.Conditions, GitTargetConditionApplierClaimReady))
}

func TestObserveApplierClaim_Verdicts(t *testing.T) {
	cases := []struct {
		name          string
		applierClaim  ctrlclient.Object
		wantStatus    metav1.ConditionStatus
		wantReason    string
		wantMessage   string
		wantStalled   bool
		wantConverged bool
	}{
		{name: "a Ready applier claim whose applier applies this repository and branch",
			applierClaim: readyClaim(metav1.ConditionTrue, ReasonSucceeded, false, "main"),
			wantStatus:   metav1.ConditionTrue, wantReason: ReasonSucceeded, wantConverged: true,
			wantMessage: "FluxClaim team-a/checkout holds Kustomization flux-system/checkout"},
		{name: "no such applier claim, which may be on its way",
			wantStatus: metav1.ConditionFalse, wantReason: ReasonApplierClaimNotFound,
			wantMessage: "FluxClaim team-a/checkout not found"},
		{name: "an applier claim whose applier applies another branch",
			applierClaim: readyClaim(metav1.ConditionTrue, ReasonSucceeded, false, "release"),
			wantStatus:   metav1.ConditionFalse, wantReason: applier.ReasonSourceMismatch, wantStalled: true,
			wantMessage: `applies branch "release", not main`},
		{name: "an applier claim stalled itself",
			applierClaim: readyClaim(metav1.ConditionFalse, applier.ReasonForbidden, true, "main"),
			wantStatus:   metav1.ConditionFalse, wantReason: applier.ReasonForbidden, wantStalled: true,
			wantMessage: "FluxClaim team-a/checkout: as published"},
		{name: "an applier claim whose operation is unresolved, which clears on its own",
			applierClaim: readyClaim(metav1.ConditionFalse, ReasonOperationUnresolved, false, "main"),
			wantStatus:   metav1.ConditionFalse, wantReason: ReasonOperationUnresolved},
		{name: "an applier claim that has not observed this reference yet, which clears once it does",
			applierClaim: readyClaim(metav1.ConditionTrue, applier.ReasonNotReferenced, false, "main"),
			wantStatus:   metav1.ConditionUnknown, wantReason: applier.ReasonNotReferenced,
			wantMessage: "has not observed that this GitTarget names it yet"},
		{name: "an applier claim not checked yet",
			applierClaim: testFluxClaim(claimLocalProvider),
			wantStatus:   metav1.ConditionUnknown, wantReason: ReasonProgressing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var objects []ctrlclient.Object
			if tc.applierClaim != nil {
				objects = append(objects, tc.applierClaim)
			}
			r := &GitTargetReconciler{Client: claimTestClient(t, objects...)}
			target := claimTarget(true)
			st := beginStatus(nil, nil, target)

			verdict, present := r.observeApplierClaim(context.Background(), st, target, claimDestination(),
				auditedProvider())

			require.True(t, present)
			assert.Equal(t, tc.wantStatus, verdict.value.Status, verdict.value.Message)
			assert.Equal(t, tc.wantReason, verdict.value.Reason)
			assert.Contains(t, verdict.value.Message, tc.wantMessage)
			published := findCondition(target.Status.Conditions, GitTargetConditionApplierClaimReady)
			require.NotNil(t, published)
			assert.Equal(t, tc.wantReason, published.Reason)

			rd := newGitTargetReadiness()
			applierClaimReadiness(rd, verdict, present)
			assert.Equal(t, tc.wantConverged, rd.converged())
			assert.Equal(t, tc.wantStalled, !rd.converged() && !rd.converging())
		})
	}
}

// TestObserveApplierClaim_AReadyOfAnOlderGenerationIsNotReady: a Ready the applier claim's reconciler
// published for an earlier spec says nothing about the one it has now.
func TestObserveApplierClaim_AReadyOfAnOlderGenerationIsNotReady(t *testing.T) {
	applierClaim := readyClaim(metav1.ConditionTrue, ReasonSucceeded, false, "main")
	applierClaim.SetGeneration(2)
	r := &GitTargetReconciler{Client: claimTestClient(t, applierClaim)}
	target := claimTarget(true)

	verdict, _ := r.observeApplierClaim(
		context.Background(),
		beginStatus(nil, nil, target),
		target,
		claimDestination(),
		auditedProvider(),
	)

	assert.Equal(t, metav1.ConditionUnknown, verdict.value.Status)
}

// TestApplierClaimToGitTargets_FindsTheTargetsNamingIt: an applier claim event re-runs the GitTargets in its
// namespace that name it by kind and name, and no other.
func TestApplierClaimToGitTargets_FindsTheTargetsNamingIt(t *testing.T) {
	argo := claimTarget(true)
	argo.Name = "argo"
	argo.Spec.ApplierClaimRef.Kind = configbutleraiv1alpha3.ApplierClaimKindArgoCD
	unnamed := claimTarget(false)
	unnamed.Name = "unnamed"
	r := &GitTargetReconciler{Client: claimTestClient(t, claimTarget(true), argo, unnamed)}

	requests := r.applierClaimToGitTargets(context.Background(),
		testFluxClaim(claimLocalProvider))

	require.Len(t, requests, 1)
	assert.Equal(t, "checkout", requests[0].Name)
}

// TestApplierClaimReadinessChanged_IgnoresTheWorkersWrites: the GitTarget re-reads its applier claim when
// Ready, Stalled, the source or the spec moved, and not on every operation transition.
func TestApplierClaimReadinessChanged_IgnoresTheWorkersWrites(t *testing.T) {
	p := applierClaimReadinessChanged()
	before := readyClaim(metav1.ConditionTrue, ReasonSucceeded, false, "main")

	operation := before.DeepCopyObject().(*configbutleraiv1alpha3.FluxClaim)
	operation.Status.Operation = &configbutleraiv1alpha3.ApplyOperation{
		Phase: configbutleraiv1alpha3.ApplyOperationRunning,
	}
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: operation}))

	source := before.DeepCopyObject().(*configbutleraiv1alpha3.FluxClaim)
	source.Status.Source.Branch = "release"
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: source}))

	notReady := readyClaim(metav1.ConditionFalse, applier.ReasonForbidden, true, "main")
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: notReady}))
}

// TestObserveApplierClaim_AFailedReadKeepsThePublishedVerdict: a blip reading the applier claim says
// nothing about it.
func TestObserveApplierClaim_AFailedReadKeepsThePublishedVerdict(t *testing.T) {
	failing := interceptor.NewClient(claimTestClient(t).(ctrlclient.WithWatch), interceptor.Funcs{
		Get: func(context.Context, ctrlclient.WithWatch, ctrlclient.ObjectKey, ctrlclient.Object,
			...ctrlclient.GetOption) error {
			return errors.New("the API server is away")
		},
	})
	r := &GitTargetReconciler{Client: failing}

	target := claimTarget(true)
	verdict, _ := r.observeApplierClaim(
		context.Background(),
		beginStatus(nil, nil, target),
		target,
		claimDestination(),
		auditedProvider(),
	)
	assert.Equal(t, metav1.ConditionUnknown, verdict.value.Status, "nothing published yet")

	target = claimTarget(true)
	target.Status.Conditions = []metav1.Condition{{
		Type: GitTargetConditionApplierClaimReady, Status: metav1.ConditionTrue, Reason: ReasonSucceeded,
	}}
	verdict, _ = r.observeApplierClaim(
		context.Background(),
		beginStatus(nil, nil, target),
		target,
		claimDestination(),
		auditedProvider(),
	)
	assert.Equal(t, metav1.ConditionTrue, verdict.value.Status, "the published verdict stands")
}

// TestObserveApplierClaim_TheTreeSaysWhetherTheFolderIsApplied: once the claim's applier applies
// this repository and branch, the branch's tree says whether it applies spec.path. A proven no
// needs a human, as a source mismatch does; a report about a claim the GitTarget no longer names is
// not read.
func TestObserveApplierClaim_TheTreeSaysWhetherTheFolderIsApplied(t *testing.T) {
	cases := []struct {
		name        string
		report      git.BindingReport
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage string
		wantStalled bool
	}{
		{name: "the applier applies another folder",
			report: git.BindingReport{Claim: "FluxClaim/checkout", Verdict: depgraph.FolderNotApplied,
				Message: "Kustomization flux-system/checkout is declared at clusters/prod/sync.yaml, and applies " +
					"nothing under apps"},
			wantStatus: metav1.ConditionFalse, wantReason: ReasonPathNotApplied, wantStalled: true,
			wantMessage: "FluxClaim team-a/checkout: Kustomization flux-system/checkout is declared at"},
		{name: "the applier applies the folder",
			report: git.BindingReport{Claim: "FluxClaim/checkout", Verdict: depgraph.FolderApplied,
				Message: "Kustomization flux-system/checkout is declared at clusters/prod/sync.yaml, and applies apps"},
			wantStatus: metav1.ConditionTrue, wantReason: ReasonSucceeded, wantMessage: "and applies apps"},
		{name: "the tree does not declare the applier",
			report: git.BindingReport{Claim: "FluxClaim/checkout", Verdict: depgraph.FolderUnknown,
				Message: "the tree declares no Kustomization of that name"},
			wantStatus: metav1.ConditionTrue, wantReason: ReasonSucceeded,
			wantMessage: "the tree declares no Kustomization of that name"},
		{name: "a report about a claim the GitTarget named before",
			report:     git.BindingReport{Claim: "FluxClaim/previous", Verdict: depgraph.FolderNotApplied},
			wantStatus: metav1.ConditionTrue, wantReason: ReasonSucceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := &watch.Manager{Log: logr.Discard()}
			target := claimTarget(true)
			manager.ReportApplierBinding(types.NewResourceReference(target.Name, target.Namespace), tc.report)
			r := &GitTargetReconciler{
				Client:      claimTestClient(t, readyClaim(metav1.ConditionTrue, ReasonSucceeded, false, "main")),
				EventRouter: &watch.EventRouter{WatchManager: manager},
			}
			st := beginStatus(nil, nil, target)

			verdict, present := r.observeApplierClaim(context.Background(), st, target, claimDestination(),
				auditedProvider())

			require.True(t, present)
			assert.Equal(t, tc.wantStatus, verdict.value.Status, verdict.value.Message)
			assert.Equal(t, tc.wantReason, verdict.value.Reason)
			assert.Contains(t, verdict.value.Message, tc.wantMessage)
			assert.Equal(t, tc.wantStalled, verdict.stalled)
		})
	}
}

// TestObserveApplierClaim_ApplyingBackRequiresAudit: a GitTarget whose source cluster sends no audit
// facts cannot tell the applier's writes from edits, so its folder is not applied back. A route no fact
// has reached yet clears once one does; attribution switched off, or a KubeProvider that is gone, needs a
// human.
func TestObserveApplierClaim_ApplyingBackRequiresAudit(t *testing.T) {
	unknown := auditedProvider()
	unknown.Status.Conditions[0].Status = metav1.ConditionUnknown
	unknown.Status.Conditions[0].Reason = ReasonRouteUnused
	off := auditedProvider()
	off.Status.Conditions = nil
	repointed := auditedProvider()
	repointed.Spec.Attribution = &configbutleraiv1alpha3.KubeProviderAttribution{AuditRoute: "a-new-route"}
	cases := []struct {
		name        string
		provider    *configbutleraiv1alpha3.KubeProvider
		wantStatus  metav1.ConditionStatus
		wantMessage string
		wantStalled bool
	}{
		{name: "facts arrive on the provider's route", provider: auditedProvider(), wantStatus: metav1.ConditionTrue,
			wantMessage: "which applies this repository and branch"},
		{name: "no fact has arrived on the route yet", provider: unknown, wantStatus: metav1.ConditionFalse,
			wantMessage: "none has arrived on its audit route"},
		{name: "the facts arrived on a route the provider no longer reads", provider: repointed,
			wantStatus: metav1.ConditionFalse, wantMessage: `none has arrived on its audit route "a-new-route"`},
		{name: "author attribution is off", provider: off, wantStatus: metav1.ConditionFalse, wantStalled: true,
			wantMessage: "author attribution is off"},
		{name: "the KubeProvider is gone", wantStatus: metav1.ConditionFalse, wantStalled: true,
			wantMessage: "which does not exist"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &GitTargetReconciler{
				Client: claimTestClient(t, readyClaim(metav1.ConditionTrue, ReasonSucceeded, false, "main")),
			}
			target := claimTarget(true)

			verdict, present := r.observeApplierClaim(context.Background(), beginStatus(nil, nil, target), target,
				claimDestination(), tc.provider)

			require.True(t, present)
			assert.Equal(t, tc.wantStatus, verdict.value.Status, verdict.value.Message)
			assert.Contains(t, verdict.value.Message, tc.wantMessage)
			assert.Equal(t, tc.wantStalled, verdict.stalled)
			if tc.wantStatus == metav1.ConditionFalse {
				assert.Equal(t, ReasonAuditRequired, verdict.value.Reason)
			}
		})
	}
}

// TestObserveApplierClaim_AnApplierWhoseUserIsNotKnownIsNotAppliedBack: its writes could not be told
// from edits, so the GitTarget says why, and a human sets who the applier writes as.
func TestObserveApplierClaim_AnApplierWhoseUserIsNotKnownIsNotAppliedBack(t *testing.T) {
	claim := readyClaim(metav1.ConditionTrue, ReasonSucceeded, false, "main")
	observed := &git.ObservedAppliers{}
	observed.Observe(claim.(configbutleraiv1alpha3.ApplierClaim), "", "",
		git.ApplierWriters{Unknown: "its kubeconfig runs a plugin; set spec.serviceAccountName"})
	r := &GitTargetReconciler{Client: claimTestClient(t, claim), Observed: observed}
	target := claimTarget(true)

	verdict, _ := r.observeApplierClaim(context.Background(), beginStatus(nil, nil, target), target,
		claimDestination(), auditedProvider())

	assert.Equal(t, metav1.ConditionFalse, verdict.value.Status)
	assert.Equal(t, ReasonApplierIdentityUnknown, verdict.value.Reason)
	assert.Contains(t, verdict.value.Message, "set spec.serviceAccountName")
	assert.True(t, verdict.stalled)
}

// TestObserveApplierClaim_AnApplierNotReadYetIsNotReady: until the claim read who its applier writes
// as, after a restart for one, a branch worker asks it for nothing, and the GitTarget says so.
func TestObserveApplierClaim_AnApplierNotReadYetIsNotReady(t *testing.T) {
	claim := readyClaim(metav1.ConditionTrue, ReasonSucceeded, false, "main")
	r := &GitTargetReconciler{Client: claimTestClient(t, claim), Observed: &git.ObservedAppliers{}}
	target := claimTarget(true)

	verdict, _ := r.observeApplierClaim(context.Background(), beginStatus(nil, nil, target), target,
		claimDestination(), auditedProvider())

	assert.Equal(t, metav1.ConditionUnknown, verdict.value.Status)
	assert.Contains(t, verdict.value.Message, "has not read who its applier writes as")
	assert.False(t, verdict.stalled)
}

// TestObserveApplierClaim_AFolderApplyClaimRequiresAuditAndNoIdentity: audit has to work for a FolderApplier
// as for Flux and Argo CD. It lists what it wrote, so nobody has to be named that it writes as, also before
// its claim read its applier.
func TestObserveApplierClaim_AFolderApplyClaimRequiresAuditAndNoIdentity(t *testing.T) {
	claim := &configbutleraiv1alpha3.FolderApplyClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "team-a", Generation: 1},
		Spec: configbutleraiv1alpha3.FolderApplyClaimSpec{
			KubeProviderRef:  claimProviderRef(claimLocalProvider),
			FolderApplierRef: meta.LocalObjectReference{Name: "web"},
		},
	}
	claim.Status.Conditions = []metav1.Condition{
		{Type: ConditionTypeReady, Status: metav1.ConditionTrue, Reason: ReasonSucceeded, ObservedGeneration: 1,
			LastTransitionTime: metav1.Now()},
		{Type: ConditionTypeStalled, Status: metav1.ConditionFalse, Reason: ReasonSucceeded, ObservedGeneration: 1,
			LastTransitionTime: metav1.Now()},
	}
	claim.Status.Source = &configbutleraiv1alpha3.FolderApplyClaimSource{
		Repository: "https://github.com/acme/platform", Branch: "main", Path: "apps",
	}
	target := claimTarget(true)
	target.Spec.ApplierClaimRef.Kind = configbutleraiv1alpha3.ApplierClaimKindFolderApply
	off, silent := auditedProvider(), auditedProvider()
	off.Status.Conditions = nil
	silent.Status.Conditions[0].Status = metav1.ConditionUnknown

	for _, tc := range []struct {
		name     string
		provider *configbutleraiv1alpha3.KubeProvider
		status   metav1.ConditionStatus
		reason   string
		stalled  bool
	}{
		{name: "facts arrive, and no identity was read", provider: auditedProvider(),
			status: metav1.ConditionTrue, reason: ReasonSucceeded},
		{name: "no fact has arrived", provider: silent, status: metav1.ConditionFalse, reason: ReasonAuditRequired},
		{name: "attribution is off", provider: off, status: metav1.ConditionFalse, reason: ReasonAuditRequired,
			stalled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &GitTargetReconciler{Client: claimTestClient(t, claim), Observed: &git.ObservedAppliers{}}

			verdict, present := r.observeApplierClaim(context.Background(), beginStatus(nil, nil, target), target,
				claimDestination(), tc.provider)

			require.True(t, present)
			assert.Equal(t, tc.status, verdict.value.Status, verdict.value.Message)
			assert.Equal(t, tc.reason, verdict.value.Reason)
			assert.Equal(t, tc.stalled, verdict.stalled)
		})
	}
}
