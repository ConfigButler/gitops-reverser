// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// folderApplyGuide is the folder-apply user guide, whose "A complete example" a reader copies.
const folderApplyGuide = "../../docs/bi-directional-folder-apply.md"

// TestFolderApplyGuide_TheCompleteExampleIsAccepted holds the guide's complete example to the API types, with no
// unknown field, and to itself: the FolderApplier applies what the GitTarget writes, the claim asks it, the
// Roles hold what folder-apply needs, and neither the GitTarget nor the WatchRule reaches the private key.
func TestFolderApplyGuide_TheCompleteExampleIsAccepted(t *testing.T) {
	objects := guideExampleObjects(t, folderApplyGuide)

	var applier v1alpha3.FolderApplier
	var account corev1.ServiceAccount
	var provider v1alpha3.GitProvider
	var branch v1alpha3.GitBranch
	var target v1alpha3.GitTarget
	var claim v1alpha3.FolderApplyClaim
	var rule v1alpha3.WatchRule
	decodeStrict(t, objects, "FolderApplier", &applier)
	decodeStrict(t, objects, "ServiceAccount", &account)
	decodeStrict(t, objects, "GitProvider", &provider)
	decodeStrict(t, objects, "GitBranch", &branch)
	decodeStrict(t, objects, "GitTarget", &target)
	decodeStrict(t, objects, v1alpha3.ApplierClaimKindFolderApply, &claim)
	decodeStrict(t, objects, "WatchRule", &rule)

	// The folder is the same on both sides.
	claim.Status.Source = &v1alpha3.FolderApplyClaimSource{
		Repository: applier.Spec.Repository, Branch: applier.Spec.Branch, Path: applier.Spec.Path,
	}
	assert.Empty(t, BindingMismatch(&claim, Binding{RepositoryURL: provider.Spec.URL, Branch: branch.Spec.Branch}))
	assert.Equal(t, target.Spec.Path, applier.Spec.Path)
	assert.Equal(t, types.NamespacedName{Namespace: applier.Namespace, Name: applier.Name}, claim.Applier())

	// The GitOps Reverser objects are wired to each other, all in one namespace.
	assert.Equal(t, provider.Name, branch.Spec.GitProviderRef.Name)
	assert.Equal(t, branch.Name, target.Spec.GitBranchRef.Name)
	assert.Equal(t, v1alpha3.ApplierClaimReference{Kind: claim.ClaimKind(), Name: claim.Name},
		*target.Spec.ApplierClaimRef)
	assert.Equal(t, claim.KubeProviderKey(), target.KubeProviderKey())
	assert.Equal(t, target.Name, rule.Spec.GitTargetRef.Name)
	for _, namespace := range []string{provider.Namespace, branch.Namespace, target.Namespace, claim.Namespace,
		rule.Namespace, account.Namespace} {
		assert.Equal(t, applier.Namespace, namespace)
	}

	// folder-apply may impersonate the ServiceAccount it applies as, and read the key: nothing more.
	assert.Equal(t, account.Name, applier.Spec.ServiceAccountName)
	roles := guideRoles(t, objects)
	assert.ElementsMatch(t, []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{account.Name},
			Verbs: []string{"impersonate"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"},
			ResourceNames: []string{applier.Spec.Decryption.SecretRef.Name}, Verbs: []string{"get"}},
	}, roles["gitops-reverser/gitops-reverser-folder-apply"])
	// What the team's ServiceAccount may write covers what is mirrored.
	team := roles[account.Namespace+"/"+account.Name]
	for _, watched := range rule.Spec.Rules {
		for _, resource := range watched.Resources {
			assert.True(t, slices.ContainsFunc(team, func(r rbacv1.PolicyRule) bool {
				return slices.Contains(r.Resources, resource) && slices.Contains(r.Verbs, "patch")
			}), "the folder may hold %s", resource)
		}
		assert.NotNil(t, watched.ObjectSelector, "a rule for every Secret would commit the private key")
	}

	// GitOps Reverser gets the public key, and does not name the Secret.
	assert.Empty(t, target.Spec.Encryption.SecretRef.Name)
	assert.False(t, target.Spec.Encryption.Age.Recipients.ExtractFromSecret)
	assert.NotEmpty(t, target.Spec.Encryption.Age.Recipients.PublicKeys)
}

// guideRoles are the rules the example's RoleBindings give each ServiceAccount, by namespace/name.
func guideRoles(t *testing.T, objects map[string][]*unstructured.Unstructured) map[string][]rbacv1.PolicyRule {
	t.Helper()
	rules := map[string][]rbacv1.PolicyRule{}
	for _, obj := range objects["Role"] {
		var role rbacv1.Role
		strict(t, obj, &role)
		rules[role.Name] = role.Rules
	}
	out := map[string][]rbacv1.PolicyRule{}
	for _, obj := range objects["RoleBinding"] {
		var binding rbacv1.RoleBinding
		strict(t, obj, &binding)
		require.NotEmpty(t, rules[binding.RoleRef.Name], "the Role %s", binding.RoleRef.Name)
		for _, subject := range binding.Subjects {
			out[subject.Namespace+"/"+subject.Name] = rules[binding.RoleRef.Name]
		}
	}
	return out
}

func strict(t *testing.T, obj *unstructured.Unstructured, into any) {
	t.Helper()
	raw, err := json.Marshal(obj.Object)
	require.NoError(t, err)
	require.NoError(t, yaml.UnmarshalStrict(raw, into))
}
