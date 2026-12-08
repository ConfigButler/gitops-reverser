// SPDX-License-Identifier: Apache-2.0

package manifestedit

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const kustomizationFixture = `# pin the app image here
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: app
resources:
  - deployment.yaml
images:
  - name: ghcr.io/example/podinfo # tracked by the product
    newTag: "6.4.0" # deployed version
replicas:
  - name: web
    count: 3
`

func imagesTagEdit(value string) KustomizationEdit {
	return KustomizationEdit{
		Section: KustomizationSectionImages, EntryIndex: 0,
		EntryName: "ghcr.io/example/podinfo", Field: "newTag", Value: value,
	}
}

func TestPatchKustomization_UpdatesEntryPreservingHandAuthoring(t *testing.T) {
	res, diags := PatchKustomization("kustomization.yaml", []byte(kustomizationFixture),
		[]KustomizationEdit{imagesTagEdit("6.5.0")})
	if res.Mode != EditPatched {
		t.Fatalf("Mode = %q, want patched (diags %+v)", res.Mode, diags)
	}
	got := string(res.Content)
	for _, want := range []string{
		"# pin the app image here",
		"# tracked by the product",
		"# deployed version",
		`newTag: "6.4.0"`,
	} {
		if want == `newTag: "6.4.0"` {
			if strings.Contains(got, want) {
				t.Errorf("old value must be gone:\n%s", got)
			}
			continue
		}
		if !strings.Contains(got, want) {
			t.Errorf("hand-authored content %q must survive:\n%s", want, got)
		}
	}
	if !strings.Contains(got, `newTag: "6.5.0"`) {
		t.Errorf("new value must keep its quoting style:\n%s", got)
	}
	// Unrelated sections stay put.
	if !strings.Contains(got, "namespace: app") || !strings.Contains(got, "count: 3") {
		t.Errorf("unrelated fields must be untouched:\n%s", got)
	}
}

func TestPatchKustomization_QuotesValuesThatWouldChangeType(t *testing.T) {
	content := "images:\n- name: app\n  newTag: stable\n"
	res, diags := PatchKustomization("kustomization.yaml", []byte(content), []KustomizationEdit{{
		Section: KustomizationSectionImages, EntryIndex: 0,
		EntryName: "app", Field: "newTag", Value: "1.29",
	}})
	if res.Mode != EditPatched {
		t.Fatalf("Mode = %q, want patched (diags %+v)", res.Mode, diags)
	}
	if !strings.Contains(string(res.Content), `newTag: "1.29"`) {
		t.Errorf("a float-looking tag must stay a string:\n%s", res.Content)
	}
}

func TestPatchKustomization_UpdatesReplicaCountAsInteger(t *testing.T) {
	res, diags := PatchKustomization("kustomization.yaml", []byte(kustomizationFixture),
		[]KustomizationEdit{{
			Section: KustomizationSectionReplicas, EntryIndex: 0,
			EntryName: "web", Field: "count", Value: "5",
		}})
	if res.Mode != EditPatched {
		t.Fatalf("Mode = %q, want patched (diags %+v)", res.Mode, diags)
	}
	if !strings.Contains(string(res.Content), "count: 5") {
		t.Errorf("count must be a plain integer:\n%s", res.Content)
	}
}

func TestPatchKustomization_SameValueIsNoChange(t *testing.T) {
	res, diags := PatchKustomization("kustomization.yaml", []byte(kustomizationFixture),
		[]KustomizationEdit{imagesTagEdit("6.4.0")})
	if res.Mode != EditNoChange {
		t.Fatalf("Mode = %q, want no-change (diags %+v)", res.Mode, diags)
	}
	if string(res.Content) != kustomizationFixture {
		t.Errorf("no-change must return the original bytes")
	}
}

func TestDocumentBody(t *testing.T) {
	content := []byte("a: 1\n---\n# second\nb: 2\n")
	body, ok := DocumentBody(content, 1)
	if !ok || string(body) != "# second\nb: 2\n" {
		t.Errorf("DocumentBody(1) = %q, %v; want the exact second-document bytes", body, ok)
	}
	if _, ok := DocumentBody(content, 2); ok {
		t.Errorf("an out-of-range index must report ok=false")
	}
	if _, ok := DocumentBody(content, -1); ok {
		t.Errorf("a negative index must report ok=false")
	}
}

// DocumentBodies holds every document DocumentBody indexes, empty ones included, which
// DocumentCount does not count.
func TestDocumentBodies(t *testing.T) {
	content := []byte("a: 1\n---\n---\nb: 2\n")
	bodies := DocumentBodies(content)
	if len(bodies) != 3 || DocumentCount(content) != 2 {
		t.Fatalf("DocumentBodies = %q, DocumentCount = %d; want three bodies, two counted",
			bodies, DocumentCount(content))
	}
	for i, body := range bodies {
		if want, _ := DocumentBody(content, i); string(body) != string(want) {
			t.Errorf("DocumentBodies[%d] = %q; DocumentBody says %q", i, body, want)
		}
	}
}

// All-or-nothing: any edit that cannot land skips the whole call, byte-for-byte.
func TestPatchKustomization_RefusalsLeaveContentUntouched(t *testing.T) {
	cases := []struct {
		name    string
		content string
		edit    KustomizationEdit
	}{
		{"entry name mismatch at pinned index", kustomizationFixture, KustomizationEdit{
			Section: KustomizationSectionImages, EntryIndex: 0,
			EntryName: "someone/else", Field: "newTag", Value: "1",
		}},
		{"index out of range", kustomizationFixture, KustomizationEdit{
			Section: KustomizationSectionImages, EntryIndex: 7,
			EntryName: "ghcr.io/example/podinfo", Field: "newTag", Value: "1",
		}},
		{"field not declared on entry", kustomizationFixture, KustomizationEdit{
			Section: KustomizationSectionImages, EntryIndex: 0,
			EntryName: "ghcr.io/example/podinfo", Field: "digest", Value: "sha256:abc",
		}},
		{"missing section", "namespace: app\n", imagesTagEdit("1")},
		{"multi-document file", kustomizationFixture + "---\nnamespace: other\n", imagesTagEdit("1")},
		{"unparseable", "images: [::\n", imagesTagEdit("1")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, diags := PatchKustomization("kustomization.yaml", []byte(tc.content),
				[]KustomizationEdit{tc.edit})
			if res.Mode != EditSkipped {
				t.Fatalf("Mode = %q, want skipped", res.Mode)
			}
			if string(res.Content) != tc.content {
				t.Errorf("a refused edit must leave the bytes untouched")
			}
			if len(diags) == 0 {
				t.Errorf("a refusal must carry a diagnostic")
			}
		})
	}
}

func TestAppendKustomizationResource_AddsEntryPreservingHandAuthoring(t *testing.T) {
	res, diags := AppendKustomizationResource("kustomization.yaml", []byte(kustomizationFixture), "debug-toolbox.yaml")
	if res.Mode != EditPatched {
		t.Fatalf("Mode = %q, want patched (diags %+v)", res.Mode, diags)
	}
	got := string(res.Content)
	for _, want := range []string{
		"# pin the app image here",
		"resources:\n  - deployment.yaml\n  - debug-toolbox.yaml\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q in:\n%s", want, got)
		}
	}
	// Unrelated sections stay put.
	if !strings.Contains(got, "namespace: app") || !strings.Contains(got, "count: 3") {
		t.Errorf("unrelated fields must be untouched:\n%s", got)
	}
}

func TestAppendKustomizationResource_IdempotentWhenAlreadyListed(t *testing.T) {
	res, _ := AppendKustomizationResource("kustomization.yaml", []byte(kustomizationFixture), "deployment.yaml")
	if res.Mode != EditNoChange {
		t.Fatalf("Mode = %q, want no-change for an entry that is already listed", res.Mode)
	}
	if string(res.Content) != kustomizationFixture {
		t.Errorf("a no-op must leave the bytes byte-identical")
	}
}

// TestAppendKustomizationResource_AnEmptyResourcesKeyIsAnEmptyList: removing a kustomization's last
// resources: entry by hand leaves the key with no value, a YAML null. The key is there, so the entry
// is appended to it; a skip would leave the new file in the kustomize root, unrendered.
func TestAppendKustomizationResource_AnEmptyResourcesKeyIsAnEmptyList(t *testing.T) {
	for _, content := range []string{
		"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n",
		"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: ~\nnamespace: app\n",
	} {
		res, diags := AppendKustomizationResource("kustomization.yaml", []byte(content), "w.yaml")
		require.Equal(t, EditPatched, res.Mode, "diagnostics %+v", diags)
		assert.Contains(t, string(res.Content), "resources:\n  - w.yaml\n")
		removed, _ := RemoveKustomizationResource("kustomization.yaml", []byte(content), "w.yaml")
		assert.Equal(t, EditNoChange, removed.Mode, "an empty list holds no entry to remove")
	}
}

func TestAppendKustomizationOverride_AddsImageEntryToExistingSection(t *testing.T) {
	res, diags := AppendKustomizationOverride(
		"kustomization.yaml", []byte(kustomizationFixture), KustomizationSectionImages, "nginx", "newTag", "1.29")
	if res.Mode != EditPatched {
		t.Fatalf("Mode = %q, want patched (diags %+v)", res.Mode, diags)
	}
	got := string(res.Content)
	// The existing entry survives with its comments; the new entry is appended, tag quoted.
	for _, want := range []string{
		"# pin the app image here",
		"newTag: \"6.4.0\" # deployed version",
		"- name: nginx",
		"newTag: \"1.29\"",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q in:\n%s", want, got)
		}
	}
}

func TestAppendKustomizationOverride_CreatesReplicasSectionWhenAbsent(t *testing.T) {
	// A kustomization with no replicas: section yet gains one with a single entry.
	src := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: app\n" +
		"resources:\n  - ../../base\n"
	res, diags := AppendKustomizationOverride(
		"kustomization.yaml", []byte(src), KustomizationSectionReplicas, "web", "count", "5")
	if res.Mode != EditPatched {
		t.Fatalf("Mode = %q, want patched (diags %+v)", res.Mode, diags)
	}
	got := string(res.Content)
	if !strings.Contains(got, "replicas:") || !strings.Contains(got, "- name: web") ||
		!strings.Contains(got, "count: 5") {
		t.Errorf("expected a new replicas: section with the entry:\n%s", got)
	}
	// count must be an integer, never a quoted string.
	if strings.Contains(got, "count: \"5\"") || strings.Contains(got, "count: '5'") {
		t.Errorf("count must be integer-typed:\n%s", got)
	}
	// The base reference must survive untouched.
	if !strings.Contains(got, "- ../../base") {
		t.Errorf("resources: must be untouched:\n%s", got)
	}
}

func TestAppendKustomizationOverride_IdempotentWhenEntryAlreadyAuthored(t *testing.T) {
	res, _ := AppendKustomizationOverride(
		"kustomization.yaml", []byte(kustomizationFixture),
		KustomizationSectionImages, "ghcr.io/example/podinfo", "newTag", "6.4.0")
	if res.Mode != EditNoChange {
		t.Fatalf("Mode = %q, want no-change for an entry that already sets that value", res.Mode)
	}
	if string(res.Content) != kustomizationFixture {
		t.Errorf("a no-op must leave the bytes byte-identical")
	}
}

func TestAppendKustomizationOverride_RefusesUnknownSection(t *testing.T) {
	res, diags := AppendKustomizationOverride(
		"kustomization.yaml", []byte(kustomizationFixture), "patches", "web", "path", "p.yaml")
	if res.Mode != EditSkipped || len(diags) == 0 {
		t.Fatalf("an unknown section must skip with a diagnostic; got %q diags=%+v", res.Mode, diags)
	}
	if string(res.Content) != kustomizationFixture {
		t.Errorf("a skip must leave the bytes untouched")
	}
}

func TestAppendKustomizationPatch_CreatesPatchesSectionWhenAbsent(t *testing.T) {
	src := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: app\n" +
		"resources:\n  - ../../base\n"
	res, diags := AppendKustomizationPatch("kustomization.yaml", []byte(src), "shared-delete.yaml")
	if res.Mode != EditPatched {
		t.Fatalf("Mode = %q, want patched (diags %+v)", res.Mode, diags)
	}
	got := string(res.Content)
	if !strings.Contains(got, "patches:") || !strings.Contains(got, "path: shared-delete.yaml") {
		t.Errorf("expected a new patches: section naming the file:\n%s", got)
	}
	if !strings.Contains(got, "- ../../base") {
		t.Errorf("resources: must be untouched:\n%s", got)
	}
}

func TestAppendKustomizationPatch_IdempotentWhenAlreadyListed(t *testing.T) {
	src := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
		"patches:\n  - path: shared-delete.yaml\n"
	res, _ := AppendKustomizationPatch("kustomization.yaml", []byte(src), "shared-delete.yaml")
	if res.Mode != EditNoChange {
		t.Fatalf("Mode = %q, want no-change for a patch already listed", res.Mode)
	}
	if string(res.Content) != src {
		t.Errorf("a no-op must leave the bytes byte-identical")
	}
}

func TestRemoveKustomizationResource_DropsEntryPreservingHandAuthoring(t *testing.T) {
	withExtra, _ := AppendKustomizationResource(
		"kustomization.yaml",
		[]byte(kustomizationFixture),
		"debug-toolbox.yaml",
	)

	res, diags := RemoveKustomizationResource("kustomization.yaml", withExtra.Content, "debug-toolbox.yaml")
	if res.Mode != EditPatched {
		t.Fatalf("Mode = %q, want patched (diags %+v)", res.Mode, diags)
	}
	got := string(res.Content)
	if strings.Contains(got, "debug-toolbox.yaml") {
		t.Errorf("the entry must be gone:\n%s", got)
	}
	// The hand-authoring, the surviving entry, and every unrelated section stay put.
	for _, want := range []string{"# pin the app image here", "- deployment.yaml", "namespace: app", "count: 3"} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q preserved in:\n%s", want, got)
		}
	}
}

func TestRemoveKustomizationResource_IdempotentWhenNotListed(t *testing.T) {
	res, _ := RemoveKustomizationResource("kustomization.yaml", []byte(kustomizationFixture), "never-there.yaml")
	if res.Mode != EditNoChange {
		t.Fatalf("Mode = %q, want no-change for an entry that is not listed", res.Mode)
	}
	if string(res.Content) != kustomizationFixture {
		t.Errorf("a no-op must leave the bytes byte-identical")
	}
}

func TestRemoveKustomizationResource_RefusalsLeaveContentUntouched(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"no resources sequence", "namespace: app\n"},
		{"resources is not a sequence", "resources: not-a-list\n"},
		{"multi-document file", kustomizationFixture + "---\nnamespace: other\n"},
		{"unparseable", "resources: [::\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, diags := RemoveKustomizationResource("kustomization.yaml", []byte(tc.content), "deployment.yaml")
			if res.Mode != EditSkipped {
				t.Fatalf("Mode = %q, want skipped", res.Mode)
			}
			if string(res.Content) != tc.content {
				t.Errorf("a refused removal must leave the bytes untouched")
			}
			if len(diags) == 0 {
				t.Errorf("a refusal must carry a diagnostic")
			}
		})
	}
}

func TestAppendKustomizationResource_RefusalsLeaveContentUntouched(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"no resources sequence", "namespace: app\nimages:\n  - name: x\n    newTag: \"1\"\n"},
		{"resources is not a sequence", "resources: not-a-list\n"},
		{"multi-document file", kustomizationFixture + "---\nnamespace: other\n"},
		{"unparseable", "resources: [::\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, diags := AppendKustomizationResource("kustomization.yaml", []byte(tc.content), "new.yaml")
			if res.Mode != EditSkipped {
				t.Fatalf("Mode = %q, want skipped", res.Mode)
			}
			if string(res.Content) != tc.content {
				t.Errorf("a refused append must leave the bytes untouched")
			}
			if len(diags) == 0 {
				t.Errorf("a refusal must carry a diagnostic")
			}
		})
	}
}

// A configMapGenerator edit finds its entry by name and namespace in the bytes as they stand, so an
// entry the file does not hold, or holds twice, is skipped rather than mis-edited.
func TestConfigMapGeneratorEdits_SkipAnEntryNotHeldOnce(t *testing.T) {
	content := []byte("configMapGenerator:\n  - name: menu\n    literals:\n      - A=1\n")

	res, _ := EditConfigMapGeneratorLiterals("kustomization.yaml", content, GeneratorEntryID{Name: "flags"},
		[]LiteralEdit{{Key: "A", Value: "2"}})
	require.Equal(t, EditSkipped, res.Mode)
	res, _ = RemoveConfigMapGeneratorEntry("kustomization.yaml", content,
		GeneratorEntryID{Name: "menu", Namespace: "eu"})
	require.Equal(t, EditSkipped, res.Mode, "the entry has no namespace")
	twice := []byte("configMapGenerator:\n  - name: menu\n  - name: menu\n")
	res, _ = RemoveConfigMapGeneratorEntry("kustomization.yaml", twice, GeneratorEntryID{Name: "menu"})
	require.Equal(t, EditSkipped, res.Mode)

	res, _ = EditConfigMapGeneratorLiterals("kustomization.yaml", content, GeneratorEntryID{Name: "menu"},
		[]LiteralEdit{{Key: "A", Remove: true}, {Key: "Z", Remove: true}})
	require.Equal(t, EditPatched, res.Mode)
	require.Equal(t, "configMapGenerator:\n  - name: menu\n", string(res.Content),
		"an emptied literals: goes, and removing an absent key is a no-op")
}

// TestConfigMapGeneratorEdits_FollowAnEarlierEditOfTheFile: removing the first of two entries moves
// the second up, and the edits that follow still find it; entries of one name in two namespaces are
// told apart.
func TestConfigMapGeneratorEdits_FollowAnEarlierEditOfTheFile(t *testing.T) {
	content := []byte(`configMapGenerator:
  - name: menu
    namespace: eu
    literals: [A=1]
  - name: menu
    namespace: us
    literals: [A=1]
  - name: flags
    literals: [B=1]
`)
	res, diags := RemoveConfigMapGeneratorEntry("kustomization.yaml", content,
		GeneratorEntryID{Name: "menu", Namespace: "eu"})
	require.Equal(t, EditPatched, res.Mode, "%v", diags)
	res, diags = EditConfigMapGeneratorLiterals("kustomization.yaml", res.Content, GeneratorEntryID{Name: "flags"},
		[]LiteralEdit{{Key: "B", Value: "2"}})
	require.Equal(t, EditPatched, res.Mode, "%v", diags)
	res, diags = RemoveConfigMapGeneratorEntry("kustomization.yaml", res.Content,
		GeneratorEntryID{Name: "menu", Namespace: "us"})
	require.Equal(t, EditPatched, res.Mode, "%v", diags)
	require.Equal(t, "configMapGenerator:\n  - name: flags\n    literals: [B=2]\n", string(res.Content))
}

// Comments in a literals: list are the author's, and an edit keeps them: an edited item keeps its
// head and line comments, a removed item takes only its own, and a comment below the list stays
// below it whichever item ends up last.
func TestEditConfigMapGeneratorLiterals_KeepsComments(t *testing.T) {
	const in = `configMapGenerator:
  - name: branding
    literals:
      # The colour scheme of the shop front.
      - THEME=dark # light or dark
      # Shown under the logo.
      - SLOGAN=Coffee first.
      - TIPS=on # off during the rush
    # Ask the barista before changing the branding.
`
	cases := map[string]struct {
		edit LiteralEdit
		want string
	}{
		"edit an item": {LiteralEdit{Key: "THEME", Value: "light"}, `configMapGenerator:
  - name: branding
    literals:
      # The colour scheme of the shop front.
      - THEME=light # light or dark
      # Shown under the logo.
      - SLOGAN=Coffee first.
      - TIPS=on # off during the rush
    # Ask the barista before changing the branding.
`},
		"remove an item": {LiteralEdit{Key: "SLOGAN", Remove: true}, `configMapGenerator:
  - name: branding
    literals:
      # The colour scheme of the shop front.
      - THEME=dark # light or dark
      - TIPS=on # off during the rush
    # Ask the barista before changing the branding.
`},
		"remove the last item": {LiteralEdit{Key: "TIPS", Remove: true}, `configMapGenerator:
  - name: branding
    literals:
      # The colour scheme of the shop front.
      - THEME=dark # light or dark
      # Shown under the logo.
      - SLOGAN=Coffee first.
    # Ask the barista before changing the branding.
`},
		"append an item": {LiteralEdit{Key: "OPEN", Value: "08:00"}, `configMapGenerator:
  - name: branding
    literals:
      # The colour scheme of the shop front.
      - THEME=dark # light or dark
      # Shown under the logo.
      - SLOGAN=Coffee first.
      - TIPS=on # off during the rush
      - OPEN=08:00
    # Ask the barista before changing the branding.
`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res, diags := EditConfigMapGeneratorLiterals(
				"kustomization.yaml",
				[]byte(in),
				GeneratorEntryID{Name: "branding"},
				[]LiteralEdit{tc.edit},
			)
			require.Equal(t, EditPatched, res.Mode, "%v", diags)
			require.Equal(t, tc.want, string(res.Content))
		})
	}
}

// A files: edit keeps the author's comments, as a literals: edit does: an appended item takes the
// comment below the list along, a removed item takes only its own, an emptied list drops the key,
// and an entry with none gains one.
func TestEditConfigMapGeneratorFiles_KeepsComments(t *testing.T) {
	const in = `configMapGenerator:
  - name: empty
  - name: site
    files:
      # The pages of the site.
      - docs/guide.md # the long one
      - docs/faq.md
    # Ask the writers before changing the docs.
`
	cases := map[string]struct {
		id   string
		edit FileSourceEdit
		want string
	}{
		"append an item": {"site", FileSourceEdit{Source: "docs/contact.md"}, `configMapGenerator:
  - name: empty
  - name: site
    files:
      # The pages of the site.
      - docs/guide.md # the long one
      - docs/faq.md
      - docs/contact.md
    # Ask the writers before changing the docs.
`},
		"remove an item": {"site", FileSourceEdit{Source: "docs/guide.md", Remove: true}, `configMapGenerator:
  - name: empty
  - name: site
    files:
      - docs/faq.md
    # Ask the writers before changing the docs.
`},
		"an item already listed is not listed twice": {"site", FileSourceEdit{Source: "docs/faq.md"}, in},
		"an entry with no files: gains one": {"empty", FileSourceEdit{Source: "motd.txt"}, `configMapGenerator:
  - name: empty
    files:
      - motd.txt
  - name: site
    files:
      # The pages of the site.
      - docs/guide.md # the long one
      - docs/faq.md
    # Ask the writers before changing the docs.
`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res, diags := EditConfigMapGeneratorFiles("kustomization.yaml", []byte(in),
				GeneratorEntryID{Name: tc.id}, []FileSourceEdit{tc.edit})
			require.Contains(t, []EditMode{EditPatched, EditNoChange}, res.Mode, "%v", diags)
			require.Equal(t, tc.want, string(res.Content))
		})
	}

	res, diags := EditConfigMapGeneratorFiles("kustomization.yaml", []byte(in), GeneratorEntryID{Name: "site"},
		[]FileSourceEdit{{Source: "docs/guide.md", Remove: true}, {Source: "docs/faq.md", Remove: true}})
	require.Equal(t, EditPatched, res.Mode, "%v", diags)
	require.NotContains(t, string(res.Content), "files:", "an emptied list drops the key")
}
