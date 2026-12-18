// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/pkg/manifestanalyzer"
)

const namespaceFreeConfigMap = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\ndata:\n  a: b\n"

// Somebody picks a folder to connect as a namespace-free GitTarget, the way an applier with
// targetNamespace wants it. A folder whose documents name no namespace is accepted. One with a file
// naming a namespace, or with a nested kustomization that puts its documents in one, is refused,
// and the refusal names the file, before anybody connects it. Without the option, or with true,
// nothing changes.
func TestScanRepo_SerializeNamespaceFalseRefusesAFolderWhoseDocumentNamesANamespace(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"apps/clean/settings.yaml": namespaceFreeConfigMap,
		"apps/named/settings.yaml": namespaceFreeConfigMap,
		"apps/named/shop.yaml":     settingsYAML,
		"apps/nested/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"resources:\n  - shop\n",
		"apps/nested/shop/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"namespace: shop\nresources:\n  - settings.yaml\n",
		"apps/nested/shop/settings.yaml": namespaceFreeConfigMap,
	}

	plain := scanTree(t, files)
	for _, dir := range []string{"apps/clean", "apps/named", "apps/nested"} {
		assert.True(t, plain[dir].AcceptedByOperator, "%s without the option: %v", dir, plain[dir].RefusalReasons)
	}

	kept := scanTree(t, files, manifestanalyzer.WithSerializeNamespace(true))
	for _, dir := range []string{"apps/clean", "apps/named", "apps/nested"} {
		assert.True(t, kept[dir].AcceptedByOperator, "%s with true: %v", dir, kept[dir].RefusalReasons)
	}

	free := scanTree(t, files, manifestanalyzer.WithSerializeNamespace(false))
	assert.True(t, free["apps/clean"].AcceptedByOperator, "%v", free["apps/clean"].RefusalReasons)

	for dir, file := range map[string]string{
		"apps/named":  "apps/named/shop.yaml",
		"apps/nested": "apps/nested/shop/settings.yaml",
	} {
		cand := free[dir]
		assert.False(t, cand.AcceptedByOperator, dir)
		require.Len(t, cand.RefusalReasons, 1, dir)
		reason := cand.RefusalReasons[0]
		assert.Equal(t, manifestanalyzer.IssueDocumentInOtherNamespace, reason.Code, dir)
		assert.Equal(t, file, reason.Path, dir)
		assert.Equal(t, manifestanalyzer.ActorRepositoryAuthor, reason.Actor, dir)
		assert.NotEmpty(t, reason.Fix, dir)
		assert.Empty(t, cand.SuggestedIgnoredFiles, "%s: a manifest is never suggested to be ignored", dir)
	}
}
