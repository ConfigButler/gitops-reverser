// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"strings"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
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

// keepingInSync assesses the four circumstances. plain says the folder holds no kustomization and
// no chart; accepted says the folder checks pass.
func keepingInSync(
	target *configv1alpha3.GitTarget,
	cov []ManifestCoverage,
	plain, accepted bool,
	types []TypeAnswer,
) KeepingInSync {
	out := KeepingInSync{Circumstances: []Circumstance{
		fullMirror(plain, accepted),
		everyManifestCovered(cov, types),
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

// fullMirror is the first circumstance: the folder can be a full mirror.
func fullMirror(plain, accepted bool) Circumstance {
	c := Circumstance{Name: "the folder can be a full mirror"}
	switch {
	case !accepted:
		c.Status, c.Detail = CircumstanceMissing, "the folder checks fail"
	case plain:
		c.Status, c.Detail = CircumstanceMet, "a plain folder of manifests"
	default:
		c.Status = CircumstanceUnknown
		c.Detail = "a kustomize folder or a chart: whether its build renders every manifest it holds, with no " +
			"external base, other owner or injected transform, is not read by this check"
	}
	return c
}

// everyManifestCovered is the second circumstance: every manifest is covered, and every kind resolved.
func everyManifestCovered(cov []ManifestCoverage, types []TypeAnswer) Circumstance {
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
	case unknown > 0:
		c.Status, c.Detail = CircumstanceUnknown, "some kinds or manifests are unknown; "+scope
	default:
		c.Status, c.Detail = CircumstanceMet, "every manifest is selected by its labels in Git; "+scope
	}
	return c
}
