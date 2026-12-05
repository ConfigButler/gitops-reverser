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

// Do the tests have teeth? Each fault below breaks one rule of the graph on purpose: a rule the
// review of a1b05229, the output model or the structure generator found missing. The test switches
// each on alone and requires some check to fail. A fault no check catches means a rule no test
// guards, or a mechanism nothing depends on; either way it must be looked at, not ignored.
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
		{
			[]string{faultNoConfigurations},
			"the hand-written list of kustomization fields names every file a build reads",
		},
		{[]string{faultNoConfigurations, faultNoRecordedReads},
			"what kustomize recorded reading covers a field the list forgets (review finding 2)"},
		{[]string{faultShallowComponents}, "cross-object features count at any component depth (review finding 3)"},
		{[]string{faultSourceDeclarations},
			"a deployer another deployer applies runs as applied, not from its document (review finding 4)"},
		{[]string{faultTransformsOnRendered},
			"a deployer's transforms reach the applied objects, where they are fingerprinted (review finding 1)"},
		{[]string{faultNoOpaqueGap}, "opaque output carries a gap (review finding 5)"},
		{[]string{faultNoDirectoryProbes}, "a file appearing where a build probed for one reaches the build"},
		{[]string{faultNoForcedSettle}, "a node whose existence changed is never settled"},
		{[]string{faultNoEntryPromotion}, "a deployer's parent decides whether it is applied by hand"},
		{[]string{faultNoEntryReads}, "a build decides whether a deployer document it reads is applied by hand"},
		{[]string{faultNoGeneratedSet}, "a generated kustomization fails as one build"},
		{[]string{faultStaleRenders}, "Update re-renders a build a provenance edge reaches"},
		{
			[]string{faultNoRenderTargetStatus},
			"an included build's objects are outputs only while it is a render target",
		},
		{[]string{faultNoWholeFileRouting}, "a change to a document of a file read whole reaches the reader"},
		{[]string{faultTokenPattern},
			"a substitution depends on every variable Flux's evaluator looks up (review 2 finding 1)"},
		{[]string{faultNoSubstitutionActivation},
			"whether a substitution runs at all is an input of what it can change (review 2 finding 2)"},
		{[]string{faultNoComponentBuild},
			"a build with components a controller appends depends on what it reads (review 2 finding 3)"},
		{[]string{faultYAMLOnlyDirectories}, "an Argo CD directory applies JSON manifests (review 2 finding 4)"},
		{[]string{faultPluginPathOnly},
			"a plugin or Jsonnet depends on every file of the repository (review 2 finding 5)"},
		{[]string{faultTransformKeyWithoutVars},
			"Update reuses what a deployer made of an object only under the same variables"},
		{[]string{faultDetectedTypeFirst},
			"an explicit directory type wins over what the folder holds (review of 3858e2b1, finding 1)"},
		{[]string{faultNoTypeFiles},
			"the files that decide a detected type reach what the directory applies (generated sequence 1951)"},
		{[]string{faultNoGenerationFailure},
			"a directory file that fails decides the whole manifest generation (review of 3858e2b1, finding 2)"},
		{[]string{faultBaseNameGlob}, "a directory include or exclude matches Argo CD's glob over the relative path"},
		{[]string{faultNoSkipMarker}, "a directory file holding the skip-rendering marker is not applied"},
		{[]string{faultNoMemberFiles},
			"a member file that gains a document Flux cannot decode fails the generated kustomization"},
		{[]string{faultNoForcedChildren},
			"when whether a deployer exists changed, so does whether what it deploys exists"},
		{[]string{faultNoSourceBinding},
			"the source a Kustomization applies from decides whether each object it applies exists"},
		{[]string{faultNamespaceObjectKept}, "a targetNamespace renames the Namespace objects a Kustomization applies"},
		{[]string{faultNoBootstrapEdges},
			"a render target's bootstrap decides whether its other deployers run as its children or as roots"},
	}
}

// generatorFaults are the faults the generated structures must catch on their own, with no
// described scenario: the second review's findings, which a generator that explored too little
// let through. DEPGRAPH_GEN_FAULTS=1 runs it; each takes a few hundred sequences.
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
		"Generated by `TestFaultsAreCaught`. Each fault breaks one rule of the graph on purpose. The\n"+
		"recorded-reads check and the described scenarios run for every fault; the generated structures\n"+
		"run only for a fault both let through. The first problem is the first check's.\n\n"+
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
