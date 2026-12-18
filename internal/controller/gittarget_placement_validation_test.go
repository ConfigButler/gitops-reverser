// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

func TestValidatePlacementPolicy(t *testing.T) {
	cases := []struct {
		name string
		spec *configbutleraiv1alpha3.GitTargetPlacementSpec
		ok   bool
	}{
		{"nil spec is valid", nil, true},
		{"empty spec is valid", &configbutleraiv1alpha3.GitTargetPlacementSpec{}, true},
		{
			"byType plus an identity-complete default",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType:  map[string]string{"v1/configmaps": "{namespace}/configmaps.yaml"},
				Default: "{groupPath}/{version}/{resource}/{namespace}/{name}.yaml",
			},
			true,
		},
		{
			"bundling default is valid when Secrets have an identity-complete route",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType:  map[string]string{"v1/secrets": "{namespace}/secrets/{name}.yaml"},
				Default: "all.yaml",
			},
			true,
		},
		{
			"the versionless built-in default is accepted (#295)",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{namespace}/{groupPath}/{resource}/{name}.yaml",
			},
			true,
		},
		{
			// A namespace fallback still discriminates by namespace, so it must satisfy the
			// identity-completeness a sensitive route requires rather than being read as a
			// different variable that happens to start the same way.
			"a Secret route may name its own cluster bucket",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType:  map[string]string{"v1/secrets": "{namespace|_global}/secrets/{name}.yaml"},
				Default: "all.yaml",
			},
			true,
		},
		{
			// A fallback naming a real namespace is a bundling choice, not a collision: scope is a
			// property of the type, so the namespaced resources sharing that folder are all of
			// other types and render other paths.
			"a namespace fallback may name a real namespace",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{namespace|team-a}/{groupPath}/{resource}/{name}.yaml",
			},
			true,
		},
		{
			"a fallback on a variable that is never absent is refused",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{namespace}/{groupPath}/{resource}/{name|orphan}.yaml",
			},
			false,
		},
		{
			"a label variable passes the static gate with no object to read it from",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{label:app.kubernetes.io/instance}/{namespace}/" +
					"{groupPath}/{resource}/{name}.yaml",
			},
			true,
		},
		{
			"a label does not supply the type identity a default needs to stay Secret-safe",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{label:app.kubernetes.io/instance}/{namespace}/{name}.yaml",
			},
			false,
		},
		{
			"a fallback bucket no label value could reach is accepted",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{label:team|_none}/{namespace}/{groupPath}/{resource}/{name}.yaml",
			},
			true,
		},
		{
			"an empty fallback is a declared segment collapse, not a typo",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{label:team|}/{namespace}/{groupPath}/{resource}/{name}.yaml",
			},
			true,
		},
		{
			"a fallback that would invent a directory is rejected",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{label:team|a/b}/{namespace}/{groupPath}/{resource}/{name}.yaml",
			},
			false,
		},
		{
			"a label key Kubernetes would reject is rejected here, not per resource",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{label:not a key}/{namespace}/{name}.yaml",
			},
			false,
		},
		{
			"a label the writer strips can never place anything, so it is rejected at the gate",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType: map[string]string{
					"v1/configmaps": "{label:kustomize.toolkit.fluxcd.io/name}/configmaps.yaml",
				},
			},
			false,
		},
		{
			"app.kubernetes.io/instance survives sanitization and stays usable",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType: map[string]string{
					"v1/configmaps": "{label:app.kubernetes.io/instance}/configmaps.yaml",
				},
			},
			true,
		},
		{
			"annotations are not a placement variable",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{annotation:team}/{namespace}/{name}.yaml",
			},
			false,
		},
		{
			"bundling default with no Secret route is rejected",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "all.yaml",
			},
			false,
		},
		{
			"bundling default with a non-identity-complete Secret route is rejected",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType:  map[string]string{"v1/secrets": "secrets.yaml"},
				Default: "all.yaml",
			},
			false,
		},
		{
			"Secret byType route must be identity-complete even without a default",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType: map[string]string{"v1/secrets": "secrets/{name}.yaml"},
			},
			false,
		},
		{
			"identity-complete Secret route needs no .sops suffix",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType: map[string]string{"v1/secrets": "{namespace}/secret-{name}.yaml"},
			},
			true,
		},
		{
			"a .sops suffix on a Secret route is still accepted",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType: map[string]string{"v1/secrets": "{namespace}/secret-{name}.sops.yaml"},
			},
			true,
		},
		{
			"unknown template variable",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{groupPath}/{version}/{resource}/{namespace}/{name}-{bogus}.yaml",
			},
			false,
		},
		{
			"template escapes spec.path with a parent traversal",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "../outside.yaml",
			},
			false,
		},
		{
			"template does not end in a YAML suffix",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType: map[string]string{"v1/configmaps": "{namespace}/{name}.txt"},
			},
			false,
		},
		{
			"malformed byType key",
			&configbutleraiv1alpha3.GitTargetPlacementSpec{
				ByType: map[string]string{"not-a-type-key": "all.yaml"},
			},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, msg := validatePlacementPolicy(tc.spec, false)
			if ok != tc.ok {
				t.Errorf("validatePlacementPolicy() = (%v, %q), want ok=%v", ok, msg, tc.ok)
			}
			if !tc.ok && msg == "" {
				t.Errorf("an invalid policy must carry a message")
			}
		})
	}
}

// TestValidatePlacementPolicy_NamespaceFreeFolderNamesASecretByItsName: a folder declared
// namespace-free holds one source namespace, so a Secret's name alone is its whole identity there,
// and "secret-{name}.yaml" is accepted. Everywhere else the same route still needs {namespace}, and
// a route without {name} is refused in both.
func TestValidatePlacementPolicy_NamespaceFreeFolderNamesASecretByItsName(t *testing.T) {
	byName := &configbutleraiv1alpha3.GitTargetPlacementSpec{
		ByType:  map[string]string{"v1/secrets": "secret-{name}.yaml"},
		Default: "{kindLower}-{name}.yaml",
	}
	ok, msg := validatePlacementPolicy(byName, true)
	assert.True(t, ok, "a namespace-free folder: %s", msg)

	ok, msg = validatePlacementPolicy(byName, false)
	assert.False(t, ok)
	assert.Contains(t, msg, "include {name} and {namespace}")

	oneFile := &configbutleraiv1alpha3.GitTargetPlacementSpec{
		ByType: map[string]string{"v1/secrets": "secrets.yaml"},
	}
	ok, msg = validatePlacementPolicy(oneFile, true)
	assert.False(t, ok, "two Secrets of one namespace would still share secrets.yaml")
	assert.Contains(t, msg, "include {name})")
}

func TestValidPlacementTypeKeySyntax(t *testing.T) {
	cases := []struct {
		key  string
		want bool
	}{
		{"v1/secrets", true},
		{"apps/v1/deployments", true},
		{"cert-manager.io/v1/certificates", true},
		{"", false},
		{"v1", false},
		{"a/b/c/d", false},
		{"v1//secrets", false},
		{"/v1/secrets", false},
		{"apps/v1/deployments ", false},  // trailing space can never match the resolver's exact GVR key
		{" apps/v1/deployments", false},  // leading space
		{"apps/v1/ deployments", false},  // padded middle segment
		{"apps/v1/deployments\t", false}, // trailing tab
	}
	for _, tc := range cases {
		if got := validPlacementTypeKeySyntax(tc.key); got != tc.want {
			t.Errorf("validPlacementTypeKeySyntax(%q) = %v, want %v", tc.key, got, tc.want)
		}
	}
}

// TestEvaluateValidatedGate_InvalidPlacementPolicy proves the wiring, not just the
// pure function: an otherwise-valid GitTarget (provider found, branch allowed, no
// path conflict) whose declared placement policy is invalid must fail the
// Validated gate with reason InvalidConfig, not just make validatePlacementPolicy
// return false in isolation.
func TestEvaluateValidatedGate_InvalidPlacementPolicy(t *testing.T) {
	const ns = "default"
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, configbutleraiv1alpha3.AddToScheme(scheme))

	provider := &configbutleraiv1alpha3.GitProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "provider-a", Namespace: ns},
		Spec: configbutleraiv1alpha3.GitProviderSpec{
			AllowedGitBranches: branchesFromSame("main"),
		},
	}
	target := &configbutleraiv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "target-a", Namespace: ns},
		Spec: configbutleraiv1alpha3.GitTargetSpec{
			KubeProviderRef: testKubeProviderRef(),
			GitBranchRef:    meta.NamespacedObjectReference{Name: gitBranchNameForTest("provider-a", "main")},
			Path:            "apps",
			Placement: &configbutleraiv1alpha3.GitTargetPlacementSpec{
				Default: "{bogus}/all.yaml",
			},
		},
	}

	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(provider, target).Build()
	reconciler := &GitTargetReconciler{Client: client}
	st := beginStatus(client, nil, target)

	branch := &configbutleraiv1alpha3.GitBranch{
		ObjectMeta: metav1.ObjectMeta{Name: gitBranchNameForTest("provider-a", "main"), Namespace: ns},
	}
	dest := gitDestination{key: target.GitBranchKey(), branch: branch, provider: provider}
	validated, msg, err := reconciler.evaluateValidatedGate(context.Background(), st, target, dest)

	require.NoError(t, err)
	assert.False(t, validated)
	assert.Contains(t, msg, GitTargetReasonInvalidConfig)

	cond := apimeta.FindStatusCondition(target.Status.Conditions, GitTargetConditionValidated)
	require.NotNil(t, cond, "Validated condition must be set")
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, GitTargetReasonInvalidConfig, cond.Reason)
	assert.Contains(t, cond.Message, "bogus")
}
