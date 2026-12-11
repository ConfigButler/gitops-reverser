// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Do the tests have teeth? Each fault below breaks one rule of the graph on purpose, and the test
// switches each on alone and requires some check to fail. A fault no check catches means a rule no
// test guards, or a mechanism nothing depends on; either way it must be looked at, not ignored.
//
// The cheap checks run for every fault; the generated structures only for a fault they let
// through. internal/depgraph/testdata/faults.md lists every check that caught each fault.

// faultCase is one deliberate mistake: the faults it switches on and the rule it breaks.
type faultCase struct {
	faults []string
	breaks string
}

func faultCases() []faultCase {
	return []faultCase{
		// What a kustomize build reads.
		{[]string{faultNoConfigurations},
			"a configurations or openapi file the kustomization lists is an input of the build"},
		{[]string{faultNoConfigurations, faultNoRecordedReads},
			"a file kustomize opened is an input of the build even when no listed field names it"},
		{[]string{faultNoDirectoryProbes}, "a file appearing where a build probed for one reaches the build"},
		{[]string{faultShallowComponents},
			"a replacement in a component of a component can copy one object's value into another"},
		{[]string{faultNoWholeFileRouting}, "a change to a document of a file a build reads whole reaches the build"},
		{[]string{faultNoRenderTargetStatus},
			"an included build's objects are outputs of their own only while it is a render target"},

		// What a Flux Kustomization applies.
		{[]string{faultSourceDeclarations},
			"a Kustomization another Kustomization applies runs as applied (patched, renamed), not as written"},
		{[]string{faultTransformsOnRendered},
			"a parent's substitution into a child Kustomization reaches what the child applies"},
		{[]string{faultTokenPattern},
			"a substitution depends on every variable Flux's expressions look up, defaults and all"},
		{[]string{faultSubstituteValuesUnchecked},
			"a postBuild.substitute value that is not a string fails every object the Kustomization applies"},
		{[]string{faultNoSubstitutionActivation},
			"a variable no object uses still switches substitution on for every object holding \"$\""},
		{[]string{faultNoComponentBuild}, "spec.components join the build, and what they read is its input"},
		{[]string{faultNoGeneratedSet}, "a folder Flux generates a kustomization for fails as one build"},
		{[]string{faultNoMemberFiles},
			"a file that gains a document Flux cannot decode fails the generated kustomization"},
		{[]string{faultNoSourceBinding},
			"the source a Kustomization applies from decides whether each object it applies exists"},
		{[]string{faultNamespaceObjectKept}, "a targetNamespace renames the Namespace objects a Kustomization applies"},
		{[]string{faultNoBootstrapEdges},
			"a cluster root's bootstrap decides whether its other Kustomizations run as its children or alone"},
		{[]string{faultNoEntryPromotion}, "a deployer's parent decides whether it is applied by hand"},
		{[]string{faultNoEntryReads}, "a build decides whether a deployer document it reads is applied by hand"},

		// What an Argo CD Application applies.
		{[]string{faultDetectedTypeFirst}, "an explicit directory source wins over a kustomization in its folder"},
		{[]string{faultNoTypeFiles},
			"a kustomization or Chart.yaml appearing in a directory source changes what the folder applies"},
		{[]string{faultNoGenerationFailure},
			"one directory file that fails to parse fails the Application's whole manifest generation"},
		{[]string{faultYAMLOnlyDirectories}, "a directory source applies JSON manifests as well as YAML"},
		{[]string{faultBaseNameGlob}, "a directory include or exclude matches Argo CD's glob over the relative path"},
		{[]string{faultNoSkipMarker}, "a directory file holding the skip-rendering marker is not applied"},
		{[]string{faultPluginPathOnly}, "a config management plugin or Jsonnet may read any file of the repository"},

		// What an applier observed on a cluster binds.
		{[]string{faultAmbiguousReferenceResolved},
			"a reference the tree holds twice, differently, outside the deployer's own context is a gap"},
		// What a GitTarget's writer builds.
		{[]string{faultReadScopeRootsOnly},
			"a GitTarget's read scope is what its folder's own builds read, whether or not a root includes it"},
		{[]string{faultTargetBuildsNotDrawn},
			"the graph draws the builds of a GitTarget's folder that no root of the tree is, as its writer makes them"},

		{[]string{faultBindingIgnoresPath}, "an applier observed applying one path binds only the declaration of it"},
		{[]string{faultApplierNodeIgnoresPath},
			"two clusters running an applier of one name, each from its own folder, each bind their own"},
		{[]string{faultBindingKeepsURL}, "a bound deployer reads this tree, whatever URL its source spells"},
		{[]string{faultUnboundComplete}, "an applier the tree declares no deployer for is a gap, not an empty scope"},
		{[]string{faultObservedNotDrawn},
			"an applier the tree does not declare applies what the object its cluster runs says"},
		{[]string{faultBindIgnoresFeedingGaps},
			"a bound applier whose build fails applies what the graph cannot list: its binding is not known"},
		{[]string{faultFolderContentByAnyFile},
			"a folder holding only a kustomization or bootstrap files has nothing to apply yet: no proven no"},
		{[]string{faultFolderByDeclaration},
			"a folder that declares a deployer, or holds what it reads, is not a folder it applies"},

		// What a commit arriving from the remote does to the appliers.
		{[]string{faultScopeWithoutProducers},
			"an applier's apply overwrites the documents and rendered objects that become what it applies"},
		{[]string{faultIncomingBeforeOnly},
			"an incoming change affects an applier, and its scope, in the tree after the change as well"},
		{[]string{faultUnheldOnlyWhenReached}, "an applier no claim holds is affected by every incoming change"},

		// What a deployer lands, predicted for the writer's token fence.
		{[]string{faultSourcesPredicted},
			"a variable a substituteFrom source supplies is the cluster's, not predicted from the tree"},
		{[]string{faultPredictionIgnoresSets},
			"an object applied in a set that may fail, or by a deployer whose parent has a gap, is not predicted"},

		// Where the graph stops.
		{[]string{faultNoOpaqueGap}, "output a controller materialises without a file (a ResourceSet) is a gap"},
		{[]string{faultNoForcedSettle}, "Settle never settles a node whose existence changed"},
		{[]string{faultNoForcedChildren},
			"when whether a deployer exists changed, so does whether everything it deploys exists"},

		// What Apply takes over from the graph before.
		{[]string{faultValueBlind}, "Apply draws a piece again when an input it read changed value"},
		{[]string{faultUnrecordedLookup},
			"a reference that resolves to nothing depends on every object that could come to match it"},
		{[]string{faultUnrecordedListing}, "a piece that lists a directory depends on every file that comes or goes"},
		{[]string{faultSharedEdgeDropped}, "a node or edge two pieces draw stays in the graph while one of them does"},
		{[]string{faultTransformKeyWithoutVars},
			"Apply reuses what a deployer made of an object only under the same variables"},
		{[]string{faultParsedByPath}, "Apply reuses a file's documents only while its bytes are the same"},
		{[]string{faultKeepsRemovedFiles}, "Apply drops the files a change removes"},
		{[]string{faultEdgeListsInPlace}, "Apply leaves the graph it started from as it was"},

		// What the writer's queries promise.
		{[]string{faultFailedReadsComplete},
			"what a failed build read before its error is not all it reads: scope and fan-in are unknown"},
		{[]string{faultFailedReadsAnywhere},
			"a failed build reads no more than its kustomizations name: a root failing elsewhere proves nothing"},
		{[]string{faultUnparseableDeclaresNothing},
			"a failed build that names a kustomization it cannot parse may read any file"},
		{[]string{faultOtherInputsReadNothing},
			"a failed build whose generator configuration may read any file may read the one written"},
		{[]string{faultOwnKustomizationUnread},
			"a failed build that names a base may read the base's own kustomization file"},
		{[]string{faultMissingNamesNothing},
			"a failed build that names a file the tree does not hold yet reads it once it is written"},
		{[]string{faultEveryGapUnknown}, "a gap outside a target's builds leaves its read scope complete"},
		{[]string{faultRootsIgnoreGaps}, "an edit that reaches a gap renders every root again"},
		{[]string{faultSettledRootsIgnoreGaps},
			"an edit whose settled walk reaches a gap is compared in every root of its GitTarget"},
		{[]string{faultTargetIgnoresKustomizations},
			"a kustomization coming or going under a GitTarget's folder changes how its writer reads it"},
		{[]string{faultNodesUnderSkipsDocuments}, "a rewrite of a whole folder changes every document in it"},

		// Which generator entry fills which object.
		{[]string{faultGeneratorByRenderedName},
			"a generated object's entry is proven, never read off a name a prefix may have rewritten"},
		{[]string{faultGeneratorOwnBuildOnly}, "a generator entry produces its object at every root that renders it"},
	}
}

// generatorFaults are the faults the generated structures must catch on their own, with no
// described scenario: substitution, components, Argo CD's JSON manifests and plugins, which a
// generator that explores too little lets through. DEPGRAPH_GEN_FAULTS=1 runs it; each takes a
// few hundred sequences.
func generatorFaults() []string {
	return []string{faultTokenPattern, faultNoSubstitutionActivation, faultNoComponentBuild,
		faultYAMLOnlyDirectories, faultPluginPathOnly}
}

func TestGeneratorFindsFaults(t *testing.T) {
	if os.Getenv("DEPGRAPH_GEN_FAULTS") == "" {
		t.Skip("set DEPGRAPH_GEN_FAULTS=1: plays 300 generated sequences per fault")
	}
	for _, f := range generatorFaults() {
		faults[f] = true
		problems := generatedProblems(300, false)
		faults = map[string]bool{}
		assert.NotEmpty(t, problems, "the generated structures let fault %s through", f)
	}
}

// faultCheck is one way the tests can catch a fault.
type faultCheck struct {
	name string
	run  func(t *testing.T) []string
}

func faultChecks() []faultCheck {
	return []faultCheck{
		{"recorded reads are listed", func(t *testing.T) []string { return recordedReadProblems(t) }},
		{"callers' fallbacks", func(*testing.T) []string { return fallbackProblems() }},
		{"described scenarios", func(t *testing.T) []string {
			var out []string
			for _, sc := range loadScenarios(t) {
				problems, _ := runScenario(sc)
				for _, p := range problems {
					out = append(out, sc.name+": "+p)
				}
			}
			return out
		}},
		{"generator attribution", func(t *testing.T) []string { return attributionProblems(t) }},
		{"generated structures", func(*testing.T) []string { return generatedProblems(100, false) }},
	}
}

func TestFaultsAreCaught(t *testing.T) {
	if testing.Short() {
		t.Skip("plays every check once per fault")
	}
	rows := []string{"| Fault | The rule it breaks | Caught by | First problem |", "| --- | --- | --- | --- |"}
	for _, c := range faultCases() {
		name := strings.Join(c.faults, " + ")
		caught, first := runFaultCase(t, c)
		assert.NotEmpty(t, caught, "fault %s breaks %q and no check catches it", name, c.breaks)
		caughtBy := strings.Join(caught, ", ")
		if caughtBy == "" {
			caughtBy = "**nothing**"
		}
		first, _, _ = strings.Cut(first, "\n")
		if len(first) > 160 {
			first = first[:160] + "..."
		}
		rows = append(rows, fmt.Sprintf("| `%s` | %s | %s | %s |", name, c.breaks, caughtBy,
			strings.ReplaceAll(first, "|", "\\|")))
	}
	checkGolden(t, filepath.Join("testdata", "faults.md"), []byte("# Faults and the checks that catch them\n\n"+
		"Generated by `TestFaultsAreCaught`. Each fault breaks one rule of the graph on purpose. Every\n"+
		"check runs for every fault but the generated structures, which run only for a fault the others\n"+
		"let through. The first problem is the first check's.\n\n"+
		strings.Join(rows, "\n")+"\n"))
}

// runFaultCase switches a fault case on, runs the checks, and switches it off: the names of the
// checks that caught it, and the first problem found.
func runFaultCase(t *testing.T, c faultCase) ([]string, string) {
	t.Helper()
	for _, f := range c.faults {
		faults[f] = true
	}
	defer func() { faults = map[string]bool{} }()
	var caught []string
	first := ""
	for _, check := range faultChecks() {
		if check.name == "generated structures" && len(caught) > 0 {
			break // the slow check runs only for a fault the others let through
		}
		if problems := check.run(t); len(problems) > 0 {
			caught = append(caught, check.name)
			if first == "" {
				first = problems[0]
			}
		}
	}
	return caught, first
}
