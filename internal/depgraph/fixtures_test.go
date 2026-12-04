// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Small trees the tests compose: the building blocks of the generator and the unit tests.

func coverageConfigMap(name, namespace, color string) string {
	ns := ""
	if namespace != "" {
		ns = "\n  namespace: " + namespace
	}
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + ns + "\ndata:\n  color: " + color + "\n"
}

// coverageDeployment is a Deployment reading the ConfigMap named ref.
func coverageDeployment(name, ref string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n" +
		"      containers:\n      - name: app\n        image: app:1\n        envFrom:\n        - configMapRef:\n" +
		"            name: " + ref + "\n"
}

const coverageKustomization = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"

// coverageReplacement copies the source ConfigMap's color into the target's.
const coverageReplacement = "replacements:\n- source:\n    kind: ConfigMap\n    name: source\n" +
	"    fieldPath: data.color\n  targets:\n  - select:\n      kind: ConfigMap\n      name: target\n" +
	"    fieldPaths: [data.color]\n"

func coverageFiles(tree map[string]string) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(tree))
	for _, p := range sortedKeys(tree) {
		out = append(out, manifestedit.FileContent{Path: p, Content: []byte(tree[p])})
	}
	return out
}
