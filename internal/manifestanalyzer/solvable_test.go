// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	kustypes "sigs.k8s.io/kustomize/api/types"

	"github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// This file is the test the ask is actually about. An answer that is merely written down
// drifts exactly like the doc comments that caused the original bug: the code space went
// degenerate when a refusal was retired, and nothing said so. Two things are pinned here:
//
//   - every IssueKind constant appears in the table below, discovered from the SOURCE
//     rather than from a list someone remembers to update, so a new kind fails this test
//     until someone decides what it answers; and
//   - every EMISSION PATH produces the answer the table claims, because two kinds answer
//     differently depending on which branch raised them. A per-constant test passes while
//     a new branch quietly reports the wrong thing, which reproduces the original bug one
//     level down.
//
// Solvable is a bool, so "nobody decided" is indistinguishable from "cannot be solved" at
// runtime: false is both the honest answer for most refusals and the value a forgotten
// raise site produces. That is a deliberate trade for a simpler contract, and it is why
// the table below is checked against the SOURCE — the kind list is the one place the
// omission is still visible.
//
// See docs/finished/analyzer-consumer-contract-asks.md (Ask 1).

// classificationByKind is the settled table, in the form this package can check. A kind
// whose answer depends on the branch that raised it lists every branch it can produce, so
// this file never claims a single answer where the code has two.
var classificationByKind = map[IssueKind][]Classification{
	IssueInvalidYAML:          {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueDuplicate:            {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueImpureManagedFile:    {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueMixedFile:            {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueIgnoreShadowsManaged: {{Solvable: true, Actor: ActorPlatformOperator}},
	IssueNonKRM:               {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueForeignFile:          {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueFileTooLarge:         {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueForeignSymlink:       {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueForeignSubmodule:     {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueOutOfScope:           {{Solvable: true, Actor: ActorPlatformOperator}},
	IssueWriteEscapesScope:    {{Solvable: true, Actor: ActorPlatformOperator}},
	IssueChartAtRoot:          {{Solvable: true, Actor: ActorPlatformOperator}},
	IssueWriteIntoChart:       {{Solvable: true, Actor: ActorPlatformOperator}},
	// The team that owns the GitTarget and the WatchRule fixes it: drop the pattern, or leave the
	// object out. For a file the operator cannot manage, rewriting it is the repository author's.
	IssueSecondCopy:      {{Solvable: true, Actor: ActorPlatformOperator}},
	IssueAmbiguousLayout: {{Solvable: true, Actor: ActorPlatformOperator}},
	// The only kind here that is not about the repository at all: the folder is fine and the
	// configuration pointed at it is not, so the actor is the one who owns both objects the fix
	// touches (the GitTarget and the WatchRule).
	IssueMultipleSourceNamespaces: {{Solvable: true, Actor: ActorPlatformOperator}},
	// The setting is right and a file contradicts it, so the remedy is an edit of that file.
	IssueDocumentInOtherNamespace: {{Solvable: true, Actor: ActorRepositoryAuthor}},
	// Same shape: the folder is fine, the template aimed at it is not, and the platform operator
	// owns the template.
	IssueUnrenderedPlacement:    {{Solvable: true, Actor: ActorPlatformOperator}},
	IssueRenderDoesNotMatchLive: {{Solvable: true, Actor: ActorPlatformOperator}},
	IssueWriteFanIn:             {{Solvable: false}},
	IssueUnplaceableEdit:        {{Solvable: false}},
	// A human edited the operator's delete patch, or a file of theirs sits at its path: they rename
	// or remove it.
	IssueUnownedDeletePatch: {{Solvable: true, Actor: ActorRepositoryAuthor}},
	IssueRenderRefused:      {{Solvable: false}},
	// One code, two answers — the case that proves the whole ask. A build file the author
	// broke is one commit from working; a generator is not solvable at all.
	IssueUnsupportedKustomize: {
		{Solvable: true, Actor: ActorRepositoryAuthor},
		{Solvable: false},
	},
	// A kind nothing serves is one CRD install away; a kind that is served but ambiguous,
	// denied, or missing a verb is not solvable from either side.
	IssueUnresolvedKRM: {
		{Solvable: true, Actor: ActorPlatformOperator},
		{Solvable: false},
	},
}

// TestEveryIssueKindIsClassified reads the IssueKind constants out of this package's own
// source, so adding a kind and forgetting to classify it fails here rather than reaching a
// consumer as silence. It is the guard that keeps the table above honest.
func TestEveryIssueKindIsClassified(t *testing.T) {
	kinds := issueKindConstants(t)
	if len(kinds) < 15 {
		t.Fatalf("found only %d IssueKind constants (%v); the source scan is broken, not the code",
			len(kinds), kinds)
	}
	for _, kind := range kinds {
		classes, ok := classificationByKind[IssueKind(kind)]
		if !ok {
			t.Errorf("IssueKind %q is not in the settled table: decide at its raise site whether anyone "+
				"can solve it, and record the answer here. Left alone it reports \"not solvable\", which "+
				"is a claim nobody made.", kind)
			continue
		}
		for _, c := range classes {
			assertCoherent(t, kind, c)
		}
	}
}

// assertCoherent holds the invariant every classification must satisfy: it names an actor
// exactly when someone can act.
func assertCoherent(t *testing.T, what string, c Classification) {
	t.Helper()
	if c.Solvable && c.Actor == ActorUnknown {
		t.Errorf("%q is solvable but names no actor, so it renders as \"fix your repository\" to "+
			"someone who may not be able to", what)
	}
	if !c.Solvable && c.Actor != ActorUnknown {
		t.Errorf("%q names an actor for a refusal nobody can solve", what)
	}
}

// issueKindConstants parses the package's non-test sources and returns the value of every
// constant declared with the IssueKind type. Reflection cannot enumerate constants, and a
// hand-kept list is the thing that drifted in the first place.
func issueKindConstants(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	fset := token.NewFileSet()
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		out = append(out, issueKindsInFile(file)...)
	}
	return out
}

// issueKindsInFile collects the string value of every `X IssueKind = "..."` const spec.
func issueKindsInFile(file *ast.File) []string {
	var out []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if ok && gen.Tok == token.CONST {
			out = append(out, issueKindsInDecl(gen)...)
		}
	}
	return out
}

// issueKindsInDecl collects the IssueKind-typed constants of one const block.
func issueKindsInDecl(gen *ast.GenDecl) []string {
	var out []string
	for _, spec := range gen.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if ident, ok := vs.Type.(*ast.Ident); !ok || ident.Name != "IssueKind" {
			continue
		}
		out = append(out, stringLiterals(vs.Values)...)
	}
	return out
}

// stringLiterals unquotes every string-literal expression in values.
func stringLiterals(values []ast.Expr) []string {
	var out []string
	for _, value := range values {
		lit, ok := value.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			continue
		}
		if s, err := strconv.Unquote(lit.Value); err == nil {
			out = append(out, s)
		}
	}
	return out
}

// wantIssue is one refusal a case expects, and the classification a consumer must see on
// it. A slice rather than a map keyed by kind: the point is what one emission path
// produces, never a claim about the whole enum.
type wantIssue struct {
	kind  IssueKind
	class Classification
}

// TestAcceptanceEmissionPathsAreClassified drives the real gate over folders that raise
// each structural refusal and asserts what a consumer would actually receive. It is the
// half a per-constant test cannot do: it fails when a NEW branch emits an existing kind
// without classifying it.
func TestAcceptanceEmissionPathsAreClassified(t *testing.T) {
	cases := map[string]struct {
		fsys   fstest.MapFS
		mapper typeset.Lookup
		policy AcceptancePolicy
		want   []wantIssue
	}{
		"invalid yaml": {
			fsys: fstest.MapFS{"broken.yaml": {Data: []byte(brokenYAML)}},
			want: []wantIssue{{
				kind:  IssueInvalidYAML,
				class: Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			}},
		},
		"non-krm yaml": {
			fsys: fstest.MapFS{"values.yaml": {Data: []byte(plainYAML)}},
			want: []wantIssue{{
				kind:  IssueNonKRM,
				class: Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			}},
		},
		"duplicate identity": {
			fsys: fstest.MapFS{
				"a.yaml": {Data: []byte(configMapCYAML)},
				"b.yaml": {Data: []byte(configMapCYAML)},
			},
			want: []wantIssue{{
				kind:  IssueDuplicate,
				class: Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			}},
		},
		"impure managed file": {
			fsys: fstest.MapFS{"mixed.yaml": {Data: []byte(deployYAML + "---\n" + plainYAML)}},
			want: []wantIssue{{
				kind:  IssueImpureManagedFile,
				class: Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			}},
		},
		"managed resource in a build directive": {
			fsys:   fstest.MapFS{"kustomization.yaml": {Data: []byte(kustomizationY + "---\n" + deployYAML)}},
			policy: AcceptancePolicy{Allowlist: DefaultAllowlist()},
			want: []wantIssue{{
				kind:  IssueMixedFile,
				class: Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			}},
		},
		"foreign file": {
			fsys: fstest.MapFS{
				"deploy.yaml": {Data: []byte(deployYAML)},
				"notes.txt":   {Data: []byte("scratch\n")},
			},
			want: []wantIssue{{
				kind:  IssueForeignFile,
				class: Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			}},
		},
		"out of scope": {
			fsys:   fstest.MapFS{"deploy.yaml": {Data: []byte(deployYAML)}},
			mapper: typeset.NewSnapshotRegistry(sampleClusterSnapshot()),
			policy: AcceptancePolicy{
				InScope: func(ri types.ResourceIdentifier) bool { return ri.Namespace == "kube-system" },
			},
			want: []wantIssue{{
				kind:  IssueOutOfScope,
				class: Classification{Solvable: true, Actor: ActorPlatformOperator},
			}},
		},
		// The two unresolved-krm branches, which is the split the raise site exists to
		// record: a Widget nothing serves is a CRD the platform operator can install; a
		// Secret the policy denies is not something anyone can solve from here.
		"unresolved krm, kind not served": {
			fsys:   fstest.MapFS{"w.yaml": {Data: []byte(widgetYAMLDoc)}},
			mapper: typeset.NewSnapshotRegistry(typeset.Snapshot{Generation: 1}),
			want: []wantIssue{{
				kind:  IssueUnresolvedKRM,
				class: Classification{Solvable: true, Actor: ActorPlatformOperator},
			}},
		},
		"unresolved krm, kind served but not followable": {
			fsys:   fstest.MapFS{"secret.yaml": {Data: []byte(plainSecretYAML)}},
			mapper: typeset.NewSnapshotRegistry(sampleClusterSnapshot()),
			want: []wantIssue{{
				kind:  IssueUnresolvedKRM,
				class: Classification{Solvable: false},
			}},
		},
		// Both unsupported-kustomize branches, through the real gate.
		"unsupported kustomize, the author's own file": {
			fsys: fstest.MapFS{
				"kustomization.yaml": {Data: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
					"kind: Kustomization\nresources: [\n")},
			},
			policy: AcceptancePolicy{Allowlist: DefaultAllowlist()},
			want: []wantIssue{{
				kind:  IssueUnsupportedKustomize,
				class: Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			}},
		},
		"unsupported kustomize, context we do not read": {
			fsys: fstest.MapFS{
				"kustomization.yaml": {Data: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
					"kind: Kustomization\nhelmCharts:\n  - name: podinfo\n    repo: https://example.com\n")},
			},
			policy: AcceptancePolicy{Allowlist: DefaultAllowlist()},
			want: []wantIssue{{
				kind:  IssueUnsupportedKustomize,
				class: Classification{Solvable: false},
			}},
		},
		"unsupported kustomize, the support boundary": {
			fsys: fstest.MapFS{
				"kustomization.yaml": {Data: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
					"kind: Kustomization\nsecretGenerator:\n  - name: settings\n    literals:\n      - a=b\n")},
			},
			policy: AcceptancePolicy{Allowlist: DefaultAllowlist()},
			want: []wantIssue{{
				kind:  IssueUnsupportedKustomize,
				class: Classification{Solvable: false},
			}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := buildStoreFS(context.Background(), tc.fsys, tc.mapper, tc.policy.Allowlist)
			acc := Accept(store, tc.policy)
			if acc.Accepted {
				t.Fatalf("expected a refusal to classify, got an accepted folder")
			}
			for _, want := range tc.want {
				assertIssueClassified(t, acc, want)
			}
		})
	}
}

// assertIssueClassified asserts the gate raised the expected kind, and that a consumer
// reading it is told what it can do about it.
func assertIssueClassified(t *testing.T, acc Acceptance, want wantIssue) {
	t.Helper()
	for _, issue := range acc.Issues {
		if issue.Kind != want.kind {
			continue
		}
		if got := (Classification{Solvable: issue.Solvable, Actor: issue.Actor}); got != want.class {
			t.Errorf("%s at %s: classification = %+v, want %+v", issue.Kind, issue.Path, got, want.class)
		}
		return
	}
	t.Fatalf("expected a %s refusal, got %+v", want.kind, acc.Issues)
}

// TestForeignEntryRefusalsAreClassified covers the symlink and submodule raise sites,
// which no in-memory filesystem can produce. They are the rule the whole table follows:
// solvability describes the FOLDER, not the rule: we will never follow a symlink, yet the
// folder in front of the reader is one `git rm` from being adoptable.
func TestForeignEntryRefusalsAreClassified(t *testing.T) {
	store := &ManifestStore{Foreign: []ForeignEntry{
		{Kind: ForeignSymlink, Path: "link.yaml"},
		{Kind: ForeignSubmodule, Path: "vendor"},
		{Kind: ForeignFile, Path: "notes.txt"},
	}}
	issues := foreignContentRefusals(store)
	if len(issues) != 3 {
		t.Fatalf("want three foreign refusals, got %+v", issues)
	}
	want := Classification{Solvable: true, Actor: ActorRepositoryAuthor}
	for _, issue := range issues {
		if got := (Classification{Solvable: issue.Solvable, Actor: issue.Actor}); got != want {
			t.Errorf("%s at %s: classification = %+v, want %+v", issue.Kind, issue.Path, got, want)
		}
	}
}

// TestIgnoreShadowsManagedRefusalIsClassified covers the spec.ignoredFiles parse-time raise
// site: the GitTarget's owner narrows the pattern.
func TestIgnoreShadowsManagedRefusalIsClassified(t *testing.T) {
	_, issues := ParseIgnorePatterns([]string{"*"})
	if len(issues) != 1 || issues[0].Kind != IssueIgnoreShadowsManaged {
		t.Fatalf("want one ignore-shadows-managed refusal, got %+v", issues)
	}
	want := Classification{Solvable: true, Actor: ActorPlatformOperator}
	if got := (Classification{Solvable: issues[0].Solvable, Actor: issues[0].Actor}); got != want {
		t.Errorf("classification = %+v, want %+v", got, want)
	}
}

// TestEveryUnsupportedKustomizeFeatureIsClassified walks kustomize's OWN type: every
// field outside the modelled subset can refuse a folder by name, so every one of them
// must carry an answer. A kustomize bump that adds a field fails here instead of shipping
// a refusal that says nothing.
func TestEveryUnsupportedKustomizeFeatureIsClassified(t *testing.T) {
	modelled := supportedKustomizationFields()
	classes := kustomizeFeatureClassification()
	kt := reflect.TypeOf(kustypes.Kustomization{})
	for i := range kt.NumField() {
		field := kt.Field(i)
		if _, ok := modelled[field.Name]; ok {
			continue
		}
		key := kustomizationFieldKey(field)
		if _, ok := classes[key]; !ok {
			t.Errorf("unmodelled kustomization field %q (%s) is unclassified: it would refuse a folder "+
				"and report \"not solvable\" by default, which is a claim nobody made.", key, field.Name)
		}
	}
	for _, f := range []string{
		featureUnparseable, featureRemoteBase, featureMalformedImages, featureMalformedReplicas,
		featurePatchInline, featurePatchJSON6902, featurePatchOutsideTree, featureRenderFailed,
	} {
		if _, ok := classes[f]; !ok {
			t.Errorf("feature %q is missing from the classification map", f)
		}
	}
	for f, c := range classes {
		assertCoherent(t, f, c)
	}
}

// TestClassifyKustomizeFeatures_SolvableOnlyWhenEveryConstructIs pins the reduction rule.
// A folder holding both a typo and a generator is not adoptable once the typo is fixed, so
// telling its author to go fix something would be a confident wrong sentence.
func TestClassifyKustomizeFeatures_SolvableOnlyWhenEveryConstructIs(t *testing.T) {
	solvable := Classification{Solvable: true, Actor: ActorRepositoryAuthor}
	unsolvable := Classification{Solvable: false}

	cases := map[string]struct {
		features []string
		want     Classification
	}{
		"nothing at all":         {nil, Classification{}},
		"unrecognised only":      {[]string{"someFutureField"}, unsolvable},
		"the author's file":      {[]string{featureUnparseable}, solvable},
		"context we do not read": {[]string{featureRemoteBase}, unsolvable},
		"the boundary":           {[]string{"secretGenerator"}, unsolvable},
		"solvable and not":       {[]string{featureUnparseable, featureRemoteBase}, unsolvable},
		"two unsolvable":         {[]string{featureRemoteBase, "vars"}, unsolvable},
		// An unrecognised construct is a construct we cannot vouch for, so the answer is the
		// conservative one: fixing the typo would not be enough, and saying otherwise sends
		// the author off to fix something that leaves the folder just as unadoptable.
		"solvable and unrecognised": {[]string{"someFutureField", featureUnparseable}, unsolvable},
		"unsolvable over all":       {[]string{featureUnparseable, featureRemoteBase, "replacements"}, unsolvable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := classifyKustomizeFeatures(tc.features); got != tc.want {
				t.Errorf("classifyKustomizeFeatures(%v) = %+v, want %+v", tc.features, got, tc.want)
			}
		})
	}
}

// TestIssuesToReasons_CarriesClassification pins the projection a consumer of ScanRepo
// actually reads. issuesToReasons is the single choke point through which every issue
// becomes a refusal reason, so a check that classifies itself must arrive intact.
func TestIssuesToReasons_CarriesClassification(t *testing.T) {
	reasons := issuesToReasons([]AcceptanceIssue{{
		Kind:     IssueOutOfScope,
		Path:     "web/deploy.yaml",
		Message:  "out of scope",
		Solvable: true,
		Actor:    ActorPlatformOperator,
	}}, "apps")
	if len(reasons) != 1 {
		t.Fatalf("want one reason, got %+v", reasons)
	}
	if reasons[0].Solvable != true || reasons[0].Actor != ActorPlatformOperator {
		t.Errorf("reason = %+v, want the issue's own classification", reasons[0])
	}
	if reasons[0].Path != "apps/web/deploy.yaml" {
		t.Errorf("path = %q, want the file from the repository root", reasons[0].Path)
	}
}

// refusedStructuralReasonIn returns the first refused-structural reason in a report.
func refusedStructuralReasonIn(rep RepoReport) (RefusalReason, bool) {
	for _, cand := range rep.Candidates {
		for _, reason := range cand.RefusalReasons {
			if reason.Code == ReasonRefusedStructural {
				return reason, true
			}
		}
	}
	return RefusalReason{}, false
}

// TestRefusedStructuralIsClassified pins the one refusal reason that is not an IssueKind.
// It reads as the support boundary, and answers "no" whenever the constructs behind it are
// unknown — but a root refused only because its build file does not parse says so, because
// the gate says so for the very same folder when a NESTED kustomization declares it. Two
// answers about one directory is the bug this whole document is about.
func TestRefusedStructuralIsClassified(t *testing.T) {
	const kustHeader = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - deploy.yaml\n"

	cases := map[string]struct {
		kustomization string
		want          Classification
	}{
		"a generator is not solvable": {
			kustomization: kustHeader + "secretGenerator:\n  - name: settings\n    literals:\n      - a=b\n",
			want:          Classification{Solvable: false},
		},
		"helm inflation is not solvable": {
			kustomization: kustHeader + "helmCharts:\n  - name: podinfo\n    repo: https://example.com\n",
			want:          Classification{Solvable: false},
		},
		"an unparseable build file is the author's to solve": {
			kustomization: "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [\n",
			want:          Classification{Solvable: true, Actor: ActorRepositoryAuthor},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"app/kustomization.yaml": {Data: []byte(tc.kustomization)},
				"app/deploy.yaml":        {Data: []byte(deployYAML)},
			}
			rep := scanTree(fsys)

			reason, ok := refusedStructuralReasonIn(rep)
			if !ok {
				t.Fatalf("expected a refused-structural candidate, got %+v", rep.Candidates)
			}
			if got := (Classification{Solvable: reason.Solvable, Actor: reason.Actor}); got != tc.want {
				t.Errorf("refused-structural reason = %+v, want %+v", reason, tc.want)
			}
		})
	}
}

// TestUnsupportedKustomizeDetailAgreesWithClassification pins the half of the ask that is
// prose. A refusal carries two answers about one folder — the Solvable field and the
// sentence a consumer renders verbatim — and for the solvable branch they used to
// contradict each other: "solvable: true" beside "uses unsupported feature(s):
// unparseable". Either alone is fine; together they tell the author both that they can fix
// it and that they cannot.
//
// The rule pinned here is one-directional on purpose: the phrase "unsupported feature" may
// appear only where nothing can be done about it.
func TestUnsupportedKustomizeDetailAgreesWithClassification(t *testing.T) {
	const unsupportedPhrase = "unsupported feature"

	cases := map[string]struct {
		class        Classification
		features     []string
		decodeErr    string
		wantContains string
	}{
		"a solvable fault does not call itself unsupported": {
			class:        Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			features:     []string{featureUnparseable},
			decodeErr:    `invalid Kustomization: json: unknown field "spec"`,
			wantContains: `can be fixed in the repository: unparseable (invalid Kustomization: json: unknown field "spec")`,
		},
		"a solvable fault with no decoder detail still reads as fixable": {
			class:        Classification{Solvable: true, Actor: ActorRepositoryAuthor},
			features:     []string{featurePatchOutsideTree},
			wantContains: "can be fixed in the repository: patches-outside-tree",
		},
		"an unsupported construct keeps the stem it always had": {
			class:        Classification{Solvable: false},
			features:     []string{"secretGenerator", "namePrefix"},
			wantContains: "kustomization uses unsupported feature(s): secretGenerator, namePrefix",
		},
		"no features at all is the conservative sentence": {
			class:        Classification{},
			wantContains: "kustomization uses an unsupported feature the operator cannot map back to editable source",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := unsupportedKustomizeDetail(tc.class, tc.features, tc.decodeErr)
			if !strings.Contains(got, tc.wantContains) {
				t.Errorf("detail = %q, want it to contain %q", got, tc.wantContains)
			}
			if tc.class.Solvable && strings.Contains(got, unsupportedPhrase) {
				t.Errorf("a solvable refusal describes itself as an %q: %q", unsupportedPhrase, got)
			}
		})
	}
}

// TestRefusedStructuralDetailNeverContradictsSolvable is the same rule enforced where a
// consumer meets it: through a real scan, over every fixture in the layout corpus, on the
// value the report actually carries. The unit test above pins the function; this pins that
// the function is the only thing producing these sentences.
func TestRefusedStructuralDetailNeverContradictsSolvable(t *testing.T) {
	var checked int
	for _, dir := range corpusFixtureDirs(t) {
		rep := scanTree(os.DirFS(dir))
		for _, cand := range rep.Candidates {
			for _, reason := range cand.RefusalReasons {
				if reason.Code != ReasonRefusedStructural {
					continue
				}
				checked++
				if reason.Solvable && strings.Contains(reason.Detail, "unsupported feature") {
					t.Errorf("%s %s: solvable refusal describes an unsupported feature: %q",
						dir, cand.Path, reason.Detail)
				}
			}
		}
	}
	// The corpus holds seven of these, six not solvable and one solvable. A refactor that
	// stops emitting them would pass the loop above vacuously.
	if checked == 0 {
		t.Fatal("no refused-structural refusals in the corpus; this test proved nothing")
	}
}

// TestStructureOnlyScanNeverNamesThePlatformOperator pins the guarantee the Actor doc
// comment now states: a scan that cannot see a cluster never names the person whose fix
// requires one.
//
// It is worth a test rather than a sentence because the guarantee is negative and holds for
// two unrelated reasons — AcceptancePolicy.InScope is nil on this path, and a not-ready type
// registry resolves every document to MappingNoSource rather than MappingNotFollowable — so
// either one being weakened would make a consumer's dead branch suddenly live, with no
// compile error anywhere.
func TestStructureOnlyScanNeverNamesThePlatformOperator(t *testing.T) {
	var refusals int
	for _, dir := range corpusFixtureDirs(t) {
		rep := scanTree(os.DirFS(dir))
		for _, cand := range rep.Candidates {
			for _, reason := range cand.RefusalReasons {
				refusals++
				if reason.Actor == ActorPlatformOperator {
					t.Errorf("%s %s: structure-only scan named the platform operator: %+v",
						dir, cand.Path, reason)
				}
			}
		}
	}
	if refusals == 0 {
		t.Fatal("no refusals in the corpus; this test proved nothing")
	}
}

// corpusFixtureDirs lists the layout corpus's fixture directories: every directory two
// levels below the corpus root (tier/fixture), each of which is one repository to scan.
func corpusFixtureDirs(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts")
	tiers, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read corpus root: %v", err)
	}
	var out []string
	for _, tier := range tiers {
		if !tier.IsDir() {
			continue
		}
		fixtures, err := os.ReadDir(filepath.Join(root, tier.Name()))
		if err != nil {
			t.Fatalf("read corpus tier %s: %v", tier.Name(), err)
		}
		for _, fixture := range fixtures {
			if fixture.IsDir() {
				out = append(out, filepath.Join(root, tier.Name(), fixture.Name()))
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("no fixtures under %s", root)
	}
	return out
}
