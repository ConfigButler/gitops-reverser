// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// A write that cannot be planned over the view (the checkout does not hold every decided write yet,
// or the writer refuses it) touches its folder as a resync does, and its own objects: never less
// than the plan it stands for.

const coarseDeploy = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: default\n" +
	"spec:\n  template:\n    spec:\n      containers:\n      - name: web\n        image: nginx:%s\n"

func coarseFile(p, c string) manifestedit.FileContent {
	return manifestedit.FileContent{Path: p, Content: []byte(c)}
}

// TestCoarseWriteTouch_ReadsWhatItsFolderRendersThrough: GitTarget prod's overlay renders base, which
// GitTarget base writes. An edit of the base reaches what the overlay renders, so a write of prod
// that cannot be planned depends on it, as the planned write and a resync of prod do.
func TestCoarseWriteTouch_ReadsWhatItsFolderRendersThrough(t *testing.T) {
	files := []manifestedit.FileContent{
		coarseFile("base/kustomization.yaml", "resources:\n- deploy.yaml\n"),
		coarseFile("base/deploy.yaml", fmt.Sprintf(coarseDeploy, "1")),
		coarseFile("overlays/prod/kustomization.yaml", "resources:\n- ../../base\nnamespace: prod\n"),
	}
	opts := depgraph.Options{Targets: []depgraph.Target{
		{Name: "ns/base", Path: "base"}, {Name: "ns/prod", Path: "overlays/prod"},
	}}
	view := &treeView{graph: depgraph.New(files, opts)}
	prod := ResolvedTargetMetadata{Name: "prod", Namespace: "ns", Path: "overlays/prod"}
	baseEdit := changeTouch(view.graph, []depgraph.FileChange{
		{Path: "base/deploy.yaml", Content: []byte(fmt.Sprintf(coarseDeploy, "2"))},
	})

	coarse := coarseWriteTouch(view, prod, nil, viewRevision{}, "the checkout does not hold every decided write yet")
	_, dependent := dependenceOf(coarse, baseEdit)
	assert.True(t, dependent, "the coarse write reads what the overlay renders through")
}

// TestCoarseWriteTouch_TwoWritesOfOneObjectDependOnEachOther: two writes of one object in a folder the
// view holds nothing of yet, neither planned: their touches share the object.
func TestCoarseWriteTouch_TwoWritesOfOneObjectDependOnEachOther(t *testing.T) {
	view := &treeView{graph: depgraph.New([]manifestedit.FileContent{
		coarseFile("other/x.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"),
	}, depgraph.Options{Targets: []depgraph.Target{{Name: "ns/new", Path: "apps"}, {Name: "ns/other", Path: "other"}}})}
	md := ResolvedTargetMetadata{Name: "new", Namespace: "ns", Path: "apps"}
	why := "the checkout does not hold every decided write yet"
	a := coarseWriteTouch(view, md, []Event{configMapTargetEvent("cfg", "alice", "new")}, viewRevision{}, why)
	b := coarseWriteTouch(view, md, []Event{configMapTargetEvent("cfg", "bob", "new")}, viewRevision{}, why)
	_, dependent := dependenceOf(a, b)
	assert.True(t, dependent)
}
