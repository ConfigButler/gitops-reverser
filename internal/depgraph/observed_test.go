// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// An applier applies the same objects whether the repository declares it or only its cluster holds it.
// Every deployer of the generated trees is taken out of the repository and handed to the graph as its
// cluster runs it: it must apply what it applied while it was declared. The graph that drops the
// declaration by an update, and the one that gets it back, are the graphs New builds.
func TestObservedApplier_AppliesWhatItsDeclarationApplied(t *testing.T) {
	compared := 0
	for seed := range uint64(60) {
		files := coverageFiles(generateTree(seed + 1))
		declared := New(files, Options{SelfURLs: []string{genSelf}})
		documents := deployersOfDocuments(declared)
		for _, dep := range sortedKeys(documents) {
			obj := declared.DeployerObject(dep)
			a := Applier{Kind: applierKindOf(obj), Namespace: obj.GetNamespace(), Name: obj.GetName(),
				Path: appliesDir(obj), Declaration: DeclarationOf(obj), Held: true}
			opts := Options{SelfURLs: []string{genSelf}, Appliers: []Applier{a}}
			bound := declared.WithOptions(opts)

			without := withoutDocument(files, documents[dep])
			byHand := New(without, opts)
			assert.Empty(t, graphDiff(bound.Apply(Diff(files, without)), byHand), "seed %d: %s removed", seed+1, dep)
			assert.Empty(t, graphDiff(byHand.Apply(Diff(without, files)), bound), "seed %d: %s declared", seed+1, dep)

			want, got := bound.Bind(a), byHand.Bind(a)
			if len(got.Deployers) == 0 {
				t.Errorf("seed %d: %s binds nothing once its declaration is gone", seed+1, dep)
				continue
			}
			assert.Equal(t, scopeObjects(bound, want, obj.GetName()), scopeObjects(byHand, got, obj.GetName()),
				"seed %d: what %s applies", seed+1, dep)
			compared++
		}
	}
	assert.Greater(t, compared, 60, "the generated trees hold deployers to compare")
}

// deployersOfDocuments are the Flux Kustomizations and Applications of the tree that one document
// declares, with the key of that document, "<file>#<Kind.group>/...": as written, or as a build renders
// it and a parent applies it.
func deployersOfDocuments(g *Graph) map[string]string {
	out := map[string]string{}
	for id, kind := range g.Nodes() {
		if obj := g.DeployerObject(id); kind != KindDeployer || obj == nil || appliesDir(obj) == "" {
			continue
		}
		var docs []string
		for _, n := range g.Sources(id, EdgeProduces) {
			if key, ok := strings.CutPrefix(n, string(KindDocument)+":"); ok {
				docs = append(docs, key)
			}
		}
		if len(docs) == 1 {
			out[id] = docs[0]
		}
	}
	return out
}

// withoutDocument is files without the document of a key. Another object takes the place of the last
// document of a file, so that a build listing the file still builds.
func withoutDocument(files []manifestedit.FileContent, key string) []manifestedit.FileContent {
	file, _, _ := strings.Cut(key, "#")
	out := slices.Clone(files)
	for i, f := range out {
		if f.Path != file {
			continue
		}
		var kept [][]byte
		for _, doc := range bytes.Split(f.Content, []byte("---\n")) {
			g := New([]manifestedit.FileContent{{Path: file, Content: doc}}, Options{})
			docs := fragDocs(g, file)
			if len(docs) == 1 && strings.TrimPrefix(docs[0].id, string(KindDocument)+":") == key {
				continue
			}
			kept = append(kept, doc)
		}
		if len(kept) == 0 {
			kept = append(kept, []byte(coverageConfigMap("placeholder", "", "gray")))
		}
		out[i].Content = bytes.Join(kept, []byte("---\n"))
	}
	return out
}

// scopeObjects are the objects a binding applies, by identity, without the applier's own: a path that
// holds its declaration applies that too.
func scopeObjects(g *Graph, b Binding, self string) []string {
	var out []string
	for _, id := range sortedKeys(g.ApplyScope(b).Objects) {
		if !strings.HasSuffix(id, "|"+self) || strings.HasPrefix(id, "ConfigMap|") {
			out = append(out, id)
		}
	}
	return out
}

// observedIn is observedKustomization in a namespace.
func observedIn(t *testing.T, namespace, name, path, targetNamespace string) Applier {
	t.Helper()
	a := observedKustomization(t, name, path, targetNamespace)
	obj := observedObject(a)
	obj.SetNamespace(namespace)
	a.Namespace, a.Declaration = namespace, DeclarationOf(obj)
	return a
}

// A bootstrap only its cluster holds applies a child the repository declares, whose namespace comes from
// the bootstrap. The child's claim read an older child. The repository comes first: the child applies what
// its declaration says and nothing of what was read, until the declaration goes, or the bootstrap does.
func TestBind_AChildOfAnUndeclaredBootstrapIsDrawnOnce(t *testing.T) {
	namespaceLess := strings.Replace(queryDeployer("web", "./apps/web", ""), "  namespace: flux-system\n", "", 1) +
		"  targetNamespace: shop\n"
	files := coverageFiles(map[string]string{
		"clusters/prod/web.yaml":   namespaceLess,
		"clusters/prod/other.yaml": coverageConfigMap("other", "", "blue"),
		"apps/web/site.yaml":       coverageConfigMap("site", "", "blue"),
	})
	bootstrap := observedIn(t, "flux-system", "bootstrap", "./clusters/prod", "team-a")
	child := observedIn(t, "team-a", "web", "./apps/web", "before")
	opts := Options{SelfURLs: []string{genSelf}, Appliers: []Applier{bootstrap, child}}
	g := New(files, opts)

	declared := []string{"ConfigMap|shop|site"}
	read := []string{"ConfigMap|before|site"}
	b := g.Bind(child)
	assert.Len(t, b.Deployers, 1)
	assert.False(t, b.ReadFromCluster)
	assert.Equal(t, declared, scopeObjects(g, b, "web"))
	assert.True(t, g.Bind(bootstrap).ReadFromCluster)

	without := withoutFile(files, "clusters/prod/web.yaml")
	gone := g.Apply(Diff(files, without))
	assert.Empty(t, graphDiff(gone, New(without, opts)))
	assert.Equal(t, read, scopeObjects(gone, gone.Bind(child), "web"), "the repository declares it no more")
	assert.Empty(t, graphDiff(gone.Apply(Diff(without, files)), g), "and declares it again")
	settled, _, _ := Settle(changedNodes(files, without), g, gone)
	i := slices.IndexFunc(Incoming(settled, g, gone), func(in IncomingApplier) bool { return in.Applier == child })
	in := Incoming(settled, g, gone)[i]
	assert.True(t, in.Affected, "the commit that removes the declaration changes what the child applies")
	assert.Subset(t, sortedKeys(in.Scope.Objects), append(slices.Clone(declared), read...))

	alone := opts
	alone.Appliers = []Applier{child}
	unapplied := g.WithOptions(alone)
	assert.Empty(t, graphDiff(unapplied, New(files, alone)))
	assert.Equal(t, read, scopeObjects(unapplied, unapplied.Bind(child), "web"),
		"nobody is known to apply the declaration")
	assert.Empty(t, graphDiff(unapplied.WithOptions(opts), g))
}

// withoutFile is files without the one at path.
func withoutFile(files []manifestedit.FileContent, path string) []manifestedit.FileContent {
	return slices.DeleteFunc(slices.Clone(files), func(f manifestedit.FileContent) bool { return f.Path == path })
}

// Two clusters run an applier of one name and path, which the repository does not declare. What one claim
// read is no answer for the other: each binds its own reading, and one not read yet, as after a restart,
// is not known.
func TestBind_WhatOneClusterRunsSaysNothingOfAnother(t *testing.T) {
	files := coverageFiles(map[string]string{"apps/web/site.yaml": coverageConfigMap("site", "", "blue")})
	one := observedIn(t, "flux-system", "web", "./apps/web", "one")
	two := observedIn(t, "flux-system", "web", "./apps/web", "two")
	unread := one
	unread.Declaration = ""
	named := Applier{Kind: one.Kind, Namespace: one.Namespace, Name: one.Name}

	g := New(files, Options{SelfURLs: []string{genSelf}, Appliers: []Applier{one, two}})
	assert.Equal(t, []string{"ConfigMap|one|site"}, scopeObjects(g, g.Bind(one), "web"))
	assert.Equal(t, []string{"ConfigMap|two|site"}, scopeObjects(g, g.Bind(two), "web"))

	g = New(files, Options{SelfURLs: []string{genSelf}, Appliers: []Applier{one, unread, named}})
	assert.True(t, g.Bind(one).Complete())
	for _, a := range []Applier{unread, named} {
		assert.Empty(t, g.Bind(a).Deployers)
		assert.False(t, g.Bind(a).Complete())
	}
}

// A bootstrap only its cluster holds applies middle, which the repository declares, and middle applies
// child. The cluster still runs the middle of before, which gives child another namespace than the
// repository does. middle is drawn from the repository, which does not declare the child its cluster runs:
// that one is still drawn from what its claim read, in whatever order the three are named.
func TestBind_AChildOfAnOutdatedMiddleIsStillKnown(t *testing.T) {
	// declaration is a Kustomization without a namespace, applying its objects into target.
	declaration := func(name, path, target string) string {
		return strings.Replace(queryDeployer(name, path, ""), "  namespace: flux-system\n", "", 1) +
			"  targetNamespace: " + target + "\n"
	}
	files := coverageFiles(map[string]string{
		"bootstrap/middle.yaml": declaration("middle", "./middle", "declared"),
		"middle/child.yaml":     declaration("child", "./child", "shop"),
		"child/site.yaml":       coverageConfigMap("site", "", "blue"),
	})
	for _, ns := range [][2]string{{"m", "a"}, {"m", "z"}} {
		bootstrap := observedIn(t, "flux-system", "bootstrap", "./bootstrap", ns[0])
		middle := observedIn(t, ns[0], "middle", "./middle", ns[1])
		child := observedIn(t, ns[1], "child", "./child", "shop")
		opts := Options{SelfURLs: []string{genSelf}, Appliers: []Applier{bootstrap, middle, child}}
		g := New(files, opts)

		assert.False(t, g.Bind(middle).ReadFromCluster, "the repository declares middle")
		b := g.Bind(child)
		assert.True(t, b.Complete(), "%v", b.Unknown)
		assert.Len(t, b.Deployers, 1)
		assert.True(t, b.ReadFromCluster, "no declaration is of the child in namespace %s", ns[1])
		assert.Equal(t, []string{"ConfigMap|shop|site"}, scopeObjects(g, b, "child"))

		// Once the cluster runs the declared middle, the repository declares its child as well.
		middle = observedIn(t, ns[0], "middle", "./middle", "declared")
		child = observedIn(t, "declared", "child", "./child", "shop")
		opts.Appliers = []Applier{bootstrap, middle, child}
		next := g.WithOptions(opts)
		assert.Empty(t, graphDiff(next, New(files, opts)))
		assert.False(t, next.Bind(child).ReadFromCluster)
		assert.Len(t, next.Bind(child).Deployers, 1)
	}
}

// Three appliers only their cluster holds apply each other's declaration in a ring: each applies the
// others, so none is there only because of another, and what each applies is known.
func TestBind_AppliersThatApplyEachOtherInARingAreKnown(t *testing.T) {
	names := []string{"one", "two", "three"}
	tree := map[string]string{}
	opts := Options{SelfURLs: []string{genSelf}}
	for i, name := range names {
		next := names[(i+1)%len(names)]
		declaration := strings.Replace(queryDeployer(next, "./"+next, ""), "  namespace: flux-system\n", "", 1)
		tree[name+"/next.yaml"] = declaration + "  targetNamespace: ring\n"
		tree[name+"/site.yaml"] = coverageConfigMap(name, "", "blue")
		opts.Appliers = append(opts.Appliers, observedIn(t, "ring", name, "./"+name, "ring"))
	}
	files := coverageFiles(tree)
	g := New(files, opts)
	for i, a := range opts.Appliers {
		b := g.Bind(a)
		assert.True(t, b.Complete(), "%s: %v", a.Name, b.Unknown)
		assert.Contains(t, g.ApplyScope(b).Objects, "ConfigMap|ring|"+names[i])
	}
}
