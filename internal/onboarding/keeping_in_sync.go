// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"fmt"
	"strings"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// CircumstanceStatus is where one circumstance for keeping a folder in sync stands.
type CircumstanceStatus string

const (
	// CircumstanceMet is a circumstance the check established.
	CircumstanceMet CircumstanceStatus = "checked"
	// CircumstanceMissing is a circumstance the check found not to hold.
	CircumstanceMissing CircumstanceStatus = "missing"
	// CircumstanceUnknown is a circumstance the check lacked the evidence for.
	CircumstanceUnknown CircumstanceStatus = "unknown"
	// CircumstanceConfirm is a judgment only the team makes. The CLI keeps no state between runs,
	// so check, which asks nothing, never marks one as made.
	CircumstanceConfirm CircumstanceStatus = "for you to confirm"
)

// Circumstance is one of the four under which spec.prune.mode "Always" is the best way to hold the
// folder.
type Circumstance struct {
	Name   string             `json:"name"`
	Status CircumstanceStatus `json:"status"`
	Detail string             `json:"detail,omitempty"`
}

// KeepingInSync is the checklist for prune mode "Always", whatever mode the file sets.
type KeepingInSync struct {
	Circumstances []Circumstance `json:"circumstances"`
	// Warning names the missing circumstances when the file sets "Always" anyway.
	Warning string `json:"warning,omitempty"`
	// Advice says what to keep until every circumstance holds.
	Advice string `json:"advice"`
}

// keepingInSync assesses the four circumstances: the first from what the folder holds and what the
// graph says of it, the second from the coverage.
func keepingInSync(
	target *configv1alpha3.GitTarget,
	cov []ManifestCoverage,
	mirror mirrorEvidence,
	types []TypeAnswer,
) KeepingInSync {
	out := KeepingInSync{Circumstances: []Circumstance{
		fullMirror(mirror),
		everyManifestCovered(cov, types, mirror.failure),
		{
			Name:   "the removals of a first sync under \"Always\" have been reviewed",
			Status: CircumstanceConfirm,
			Detail: "this check cannot read the cluster, so it estimates no first sync; to see one, point a " +
				"first GitTarget at a branch nothing deploys and read its first commit",
		},
		{
			Name:   "nothing in the folder is kept by hand in Git alone",
			Status: CircumstanceConfirm,
			Detail: "only you know",
		},
	}}
	out.Advice = "until every circumstance holds, keep the default, \"OnEvent\", which removes nothing by inference"
	if target.EffectivePruneMode() == configv1alpha3.PruneAlways {
		var missing []string
		for _, c := range out.Circumstances {
			if c.Status == CircumstanceMissing {
				missing = append(missing, c.Name)
			}
		}
		if len(missing) > 0 {
			out.Warning = "spec.prune.mode is \"Always\", and this does not hold: " + strings.Join(missing, "; ")
		}
	}
	return out
}

// mirrorEvidence is what decides whether the folder can be a full mirror.
type mirrorEvidence struct {
	// accepted says the folder checks pass.
	accepted bool
	// kustomize says the folder holds a kustomization; chart that it holds a Helm chart.
	kustomize, chart bool
	// unrendered counts the manifests the folder holds that its builds do not render.
	unrendered int
	// outside are the files its builds read outside the folder; readsComplete says that is all.
	outside       []string
	readsComplete bool
	// failure is why a build of the folder fails, "" when none does.
	failure string
	// transforms name the appliers that apply the folder and transform it; mayTransform those that
	// may apply it and would.
	transforms, mayTransform []string
}

// mirrorEvidenceOf reads the evidence from the folder's scan and graph.
func mirrorEvidenceOf(store *manifestanalyzer.ManifestStore, cov []ManifestCoverage, accepted bool,
	fg *folderGraph,
) mirrorEvidence {
	m := mirrorEvidence{
		accepted: accepted, kustomize: len(store.Kustomizations) > 0, chart: len(store.Charts) > 0 || store.RootChart,
		outside: fg.reads.Outside, readsComplete: fg.reads.Complete, failure: fg.failure(),
	}
	if m.kustomize {
		for _, c := range cov {
			if c.NotRendered || (c.Build == "" && c.Generator == "" && !store.ListedByKustomization(c.Path)) {
				m.unrendered++
			}
		}
	}
	for _, a := range fg.applied.Appliers {
		if len(a.Transforms) == 0 {
			continue
		}
		named := fmt.Sprintf("%s sets %s", a.Name, strings.Join(a.Transforms, ", "))
		if a.Applies == ApplierApplies {
			m.transforms = append(m.transforms, named)
		} else {
			m.mayTransform = append(m.mayTransform, named)
		}
	}
	return m
}

// fullMirror is the first circumstance: the folder can be a full mirror. A plain folder can; a
// kustomize folder can when its builds render every manifest it holds, read nothing outside it and
// no applier transforms what they render. Objects another applier owns are the cluster's to say.
func fullMirror(m mirrorEvidence) Circumstance {
	c := Circumstance{Name: "the folder can be a full mirror"}
	var missing, unknown []string
	if !m.accepted {
		missing = append(missing, "the folder checks fail")
	}
	if len(m.transforms) > 0 {
		missing = append(missing, strings.Join(m.transforms, "; ")+": the cluster holds what that makes, not "+
			"what Git holds")
	}
	if len(m.mayTransform) > 0 {
		unknown = append(unknown, strings.Join(m.mayTransform, "; ")+", if it applies the folder")
	}
	switch {
	case m.chart:
		unknown = append(unknown, "a Helm chart: whether what it renders can be mirrored is not read by this check")
	case m.kustomize:
		missing, unknown = kustomizeMirror(m, missing, unknown)
	}
	switch {
	case len(missing) > 0:
		c.Status, c.Detail = CircumstanceMissing, strings.Join(missing, "; ")
	case len(unknown) > 0:
		c.Status, c.Detail = CircumstanceUnknown, strings.Join(unknown, "; ")
	case m.kustomize:
		c.Status = CircumstanceMet
		c.Detail = "a kustomize folder whose builds render every manifest it holds, with no base outside it and no " +
			"applier transform; objects another applier owns are the cluster's to say"
	default:
		c.Status, c.Detail = CircumstanceMet, "a plain folder of manifests"
	}
	return c
}

// kustomizeMirror adds what a kustomize folder misses, or leaves unknown, for a full mirror.
func kustomizeMirror(m mirrorEvidence, missing, unknown []string) ([]string, []string) {
	if m.failure != "" {
		return missing, append(unknown, m.failure)
	}
	if m.unrendered > 0 {
		missing = append(missing, countDetail(m.unrendered, "manifest the folder holds is", "manifests the "+
			"folder holds are")+" not rendered by its build: the sweep leaves them alone")
	}
	if len(m.outside) > 0 {
		missing = append(missing, fmt.Sprintf("its build reads %s outside the folder (%s): a base the sync "+
			"cannot mirror", plural(len(m.outside), "file"), strings.Join(m.outside, ", ")))
	}
	if !m.readsComplete {
		unknown = append(unknown, "what its build reads is not complete")
	}
	return missing, unknown
}

// plural is n with a noun, plural when n is not 1.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// everyManifestCovered is the second circumstance: every manifest is covered, and every kind resolved.
// failure is why a build of the folder fails: what it renders, and so its coverage, is then unknown.
func everyManifestCovered(cov []ManifestCoverage, types []TypeAnswer, failure string) Circumstance {
	c := Circumstance{Name: "every manifest is covered, and the rules watch only what you mean"}
	notCovered, unknown := 0, 0
	for _, m := range cov {
		switch m.Answer {
		case CoverageOutside, CoverageNotSelected:
			notCovered++
		case CoverageUnknown:
			unknown++
		case CoverageSelected:
		}
	}
	for _, t := range types {
		if !t.Known {
			unknown++
		}
	}
	scope := "each rule watches every object of its types in its namespace, not only the folder's: " +
		"how many more that is needs the cluster"
	switch {
	case notCovered > 0:
		c.Status = CircumstanceMissing
		c.Detail = countDetail(notCovered, "manifest is outside every rule or not selected by its labels in Git",
			"manifests are outside every rule or not selected by their labels in Git")
	case failure != "":
		c.Status, c.Detail = CircumstanceUnknown, failure+", so what it renders is unknown"
	case unknown > 0:
		c.Status, c.Detail = CircumstanceUnknown, "some kinds or manifests are unknown; "+scope
	default:
		c.Status, c.Detail = CircumstanceMet, "every manifest is selected by its labels in Git; "+scope
	}
	return c
}
