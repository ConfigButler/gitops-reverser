// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kustypes "sigs.k8s.io/kustomize/api/types"
)

func TestGeneratorEntryOf(t *testing.T) {
	plain := func(name string) GeneratorCandidate { return GeneratorCandidate{Name: name, Creates: true} }
	hashed := func(name string) GeneratorCandidate {
		return GeneratorCandidate{Name: name, Hashed: true, Creates: true}
	}
	prefix := []Transformation{{ConfiguredIn: "app/kustomization.yaml", Kind: "PrefixTransformer"}}
	namespace := []Transformation{{ConfiguredIn: "overlay/kustomization.yaml", Kind: "NamespaceTransformer"}}
	labels := []Transformation{{ConfiguredIn: "app/kustomization.yaml", Kind: "LabelTransformer"}}
	images := []Transformation{{ConfiguredIn: "app/kustomization.yaml", Kind: "ImageTagTransformer"}}
	replace := GeneratorCandidate{Name: "settings", Replaces: true}
	tests := []struct {
		name          string
		candidates    []GeneratorCandidate
		rendered      string
		namespace     string
		transformedBy []Transformation
		// namesConfigured is a build with a configurations: file (RenderedEvidence.NamesConfigured).
		namesConfigured bool
		want            int
		proven          bool
	}{
		{
			name:       "the only entry that creates an object, whatever renamed it",
			candidates: []GeneratorCandidate{plain("site")}, rendered: "prod-site", transformedBy: prefix,
			want: 0, proven: true,
		},
		{
			name: "a merge entry beside it does not count",
			candidates: []GeneratorCandidate{
				{Name: "settings", Creates: false}, plain("site"),
			},
			rendered: "prod-site", transformedBy: prefix, want: 1, proven: true,
		},
		{
			name:       "under a prefix, one entry renders the other's name: not proven",
			candidates: []GeneratorCandidate{plain("site"), plain("prod-site")}, rendered: "prod-site",
			transformedBy: prefix, proven: false,
		},
		{
			name:       "no renaming transformation: the name proves the entry",
			candidates: []GeneratorCandidate{plain("site"), plain("prod-site")}, rendered: "prod-site",
			transformedBy: labels, want: 1, proven: true,
		},
		{
			name:       "a hashed entry is matched with its hash suffix",
			candidates: []GeneratorCandidate{hashed("site"), hashed("api")}, rendered: "site-tf28tfk457",
			want: 0, proven: true,
		},
		{
			name:       "a suffix that is no content hash proves nothing",
			candidates: []GeneratorCandidate{hashed("site"), hashed("api")}, rendered: "site-extra",
			proven: false,
		},
		{
			name:       "an unhashed entry does not match a hashed name",
			candidates: []GeneratorCandidate{plain("site"), plain("api")}, rendered: "site-tf28tfk457",
			proven: false,
		},
		{
			name: "two entries of one name, told apart by their own namespace",
			candidates: []GeneratorCandidate{
				{Name: "site", Namespace: "a", Creates: true}, {Name: "site", Namespace: "b", Creates: true},
			},
			rendered: "site", namespace: "b", want: 1, proven: true,
		},
		{
			name: "two entries of one name under a namespace: transformation: not proven",
			candidates: []GeneratorCandidate{
				{Name: "site", Namespace: "a", Creates: true}, {Name: "site", Namespace: "b", Creates: true},
			},
			rendered: "site", namespace: "b", transformedBy: namespace, proven: false,
		},
		{
			name:       "no entry creates an object",
			candidates: []GeneratorCandidate{{Name: "site"}}, rendered: "site", proven: false,
		},
		{
			name:       "a replace entry makes the object it replaces: it is not the creating entry's",
			candidates: []GeneratorCandidate{replace, plain("sidecar")}, rendered: "settings",
			want: 0, proven: true,
		},
		{
			name:       "beside a replace entry, the creating entry is proven by its name",
			candidates: []GeneratorCandidate{replace, plain("sidecar")}, rendered: "sidecar",
			want: 1, proven: true,
		},
		{
			name:       "beside a replace entry, a prefix leaves the creating entry unproven",
			candidates: []GeneratorCandidate{replace, plain("sidecar")}, rendered: "prod-settings",
			transformedBy: prefix, proven: false,
		},
		{
			name:       "an images: entry keeps names with kustomize's own field specs",
			candidates: []GeneratorCandidate{plain("site"), plain("prod-site")}, rendered: "prod-site",
			transformedBy: images, want: 1, proven: true,
		},
		{
			name:       "an images: entry in a build with configured field specs may rename",
			candidates: []GeneratorCandidate{plain("site"), plain("prod-site")}, rendered: "prod-site",
			transformedBy: images, namesConfigured: true, proven: false,
		},
		{
			name: "a build with configured field specs may rename with no transformation recorded",
			candidates: []GeneratorCandidate{
				{Name: "site", Namespace: "a", Creates: true},
				{Name: "site", Namespace: "b", Hashed: true, Creates: true},
			},
			rendered: "site-69h296mb92", namespace: "a", namesConfigured: true, proven: false,
		},
		{
			name:       "the only entry that creates an object, in a build with configured field specs",
			candidates: []GeneratorCandidate{plain("site")}, rendered: "prod-site", namesConfigured: true,
			want: 0, proven: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{}
			obj.SetName(tt.rendered)
			obj.SetNamespace(tt.namespace)
			got, proven := GeneratorEntryOf(tt.candidates, RenderedEvidence{
				Object: obj, TransformedBy: tt.transformedBy, NamesConfigured: tt.namesConfigured,
			})
			assert.Equal(t, tt.proven, proven)
			if tt.proven {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestGeneratorCandidateOf(t *testing.T) {
	off := &kustypes.GeneratorOptions{DisableNameSuffixHash: true}
	tests := []struct {
		name   string
		args   kustypes.GeneratorArgs
		global *kustypes.GeneratorOptions
		want   GeneratorCandidate
	}{
		{
			name: "no options: hashed, and it creates",
			args: kustypes.GeneratorArgs{Name: "site"},
			want: GeneratorCandidate{Name: "site", Hashed: true, Creates: true},
		},
		{
			name: "the kustomization's generatorOptions turn the hash off",
			args: kustypes.GeneratorArgs{Name: "site", Namespace: "web"}, global: off,
			want: GeneratorCandidate{Name: "site", Namespace: "web", Creates: true},
		},
		{
			name: "the entry's own options turn the hash off",
			args: kustypes.GeneratorArgs{Name: "site", Behavior: "create", Options: off},
			want: GeneratorCandidate{Name: "site", Creates: true},
		},
		{
			name: "a merge entry creates nothing",
			args: kustypes.GeneratorArgs{Name: "site", Behavior: "merge"}, global: off,
			want: GeneratorCandidate{Name: "site"},
		},
		{
			name: "a replace entry replaces",
			args: kustypes.GeneratorArgs{Name: "site", Behavior: "replace"}, global: off,
			want: GeneratorCandidate{Name: "site", Replaces: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, GeneratorCandidateOf(tt.args, tt.global))
		})
	}
}
