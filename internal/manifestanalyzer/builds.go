// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"path"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// RenderTargets lists the directories of a set of files that a store builds: every render root,
// and one directory of every cycle of kustomizations no root reaches. Relative to the files' root,
// "." for the root itself, sorted.
func RenderTargets(files []manifestedit.FileContent) []string {
	return renderTargets(parseKustomizations(files))
}

// BuildsUnder adapts the builds of a whole tree to a scan anchored at base, a directory of the tree
// ("" for its root): it builds base/dir, and gives every path of the evidence relative to base.
func BuildsUnder(base string, render func(dir string) ([]RenderedEvidence, error)) Builds {
	return rebasedBuilds{base: strings.Trim(path.Clean("/"+base), "/"), render: render}
}

type rebasedBuilds struct {
	base   string
	render func(dir string) ([]RenderedEvidence, error)
}

// Render builds dir, relative to the scan, and rebases what it produced.
func (b rebasedBuilds) Render(dir string) ([]RenderedEvidence, error) {
	objects, err := b.render(b.join(dir))
	if err != nil || b.base == "" {
		return objects, err
	}
	out := make([]RenderedEvidence, len(objects))
	for i, o := range objects {
		out[i] = b.rebase(o)
	}
	return out, nil
}

// join is a directory of the scan as a directory of the tree, "." for the tree root.
func (b rebasedBuilds) join(dir string) string {
	joined := path.Clean(path.Join(b.base, dir))
	if joined == "" {
		return "."
	}
	return joined
}

// rel is a path of the tree relative to the scan's anchor. A path outside it keeps the ".." that
// leads to it, so it names nothing the scan holds.
func (b rebasedBuilds) rel(p string) string {
	if p == "" {
		return ""
	}
	if p == b.base {
		return "."
	}
	if rest, ok := strings.CutPrefix(p, b.base+"/"); ok {
		return rest
	}
	up := strings.Repeat("../", strings.Count(b.base, "/")+1)
	return up + p
}

// rebase copies one object's evidence with its paths relative to the scan. The object itself is
// shared, not copied: a caller must not change it.
func (b rebasedBuilds) rebase(o RenderedEvidence) RenderedEvidence {
	out := o
	out.OriginPath = b.rel(o.OriginPath)
	out.GeneratedIn = b.rel(o.GeneratedIn)
	out.GeneratedBy.ConfiguredIn = b.rel(o.GeneratedBy.ConfiguredIn)
	out.TransformedBy = make([]Transformation, len(o.TransformedBy))
	for i, t := range o.TransformedBy {
		out.TransformedBy[i] = Transformation{ConfiguredIn: b.rel(t.ConfiguredIn), Kind: t.Kind}
	}
	if o.Overrides != nil {
		out.Overrides = b.rebaseOverrides(o.Overrides)
	}
	return out
}

// rebaseOverrides copies one object's attribution with the kustomization each entry is declared in
// relative to the scan.
func (b rebasedBuilds) rebaseOverrides(rd *RenderedOverrides) *RenderedOverrides {
	out := &RenderedOverrides{Object: rd.Object, Images: make(map[string]RenderedImage, len(rd.Images))}
	image := func(e *ImageOverride) *ImageOverride {
		if e == nil {
			return nil
		}
		c := *e
		c.Source = b.rel(e.Source)
		return &c
	}
	for slot, img := range rd.Images {
		out.Images[slot] = RenderedImage{
			Rendered: img.Rendered, Name: image(img.Name), Tag: image(img.Tag), Digest: image(img.Digest),
		}
	}
	if rd.Replicas != nil {
		replicas := *rd.Replicas
		if rd.Replicas.Entry != nil {
			entry := *rd.Replicas.Entry
			entry.Source = b.rel(entry.Source)
			replicas.Entry = &entry
		}
		out.Replicas = &replicas
	}
	return out
}
