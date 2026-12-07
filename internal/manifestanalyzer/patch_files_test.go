// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"testing"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// A file listed as BOTH a resource and a patch is a resource first — materialised and
// mirrored, never silently retained as a build input. Before, the global patch-file set
// retained any matching file, so a valid resource that was also patched vanished from the
// store and was never mirrored.
func TestPatchFiles_DualRoleResourceIsMirrored(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "kustomization.yaml", Content: []byte(
			"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
				"resources:\n  - cm.yaml\npatches:\n  - path: cm.yaml\n")},
		{Path: "cm.yaml", Content: []byte(
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app\ndata:\n  k: v\n")},
	}
	store := BuildStoreFromFiles(context.Background(), files, nil, WriterAllowlist())
	if _, managed := store.FilesByPath["cm.yaml"]; !managed {
		t.Fatalf("a file that is both a resource and a patch must be managed, not retained")
	}
}
