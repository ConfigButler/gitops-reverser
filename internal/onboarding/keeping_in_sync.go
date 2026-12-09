// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"fmt"
	"path"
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
	mirror manifestanalyzer.MirrorEvidence,
	types []TypeAnswer,
	report *CheckReport,
) KeepingInSync {
	out := KeepingInSync{Circumstances: []Circumstance{
		fullMirror(mirror),
		everyManifestCovered(cov, types, mirror.Failure, report.Estimate),
		removalsReviewed(report.Estimate, report.EstimateWithheld),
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

// removalsReviewed is the third circumstance. Only the team reviews the removals; the estimate says
// what they are, and while one is undecided, a collection could not be read, or the operator refuses
// one the file names, they cannot be reviewed. withheld is why a check of a cluster gives no estimate.
func removalsReviewed(e *EstimateReport, withheld string) Circumstance {
	c := Circumstance{
		Name:   "the removals of a first sync under \"Always\" have been reviewed",
		Status: CircumstanceConfirm,
		Detail: "this check read no cluster, so it estimates no first sync; run it with --kubeconfig, or point a " +
			"first GitTarget at a branch nothing deploys and read its first commit",
	}
	if withheld != "" {
		c.Detail = "no estimate: " + withheld + "; point a first GitTarget at a branch nothing deploys and read " +
			"its first commit"
	}
	if e == nil || len(e.Estimates) == 0 {
		return c
	}
	switch {
	case len(e.Incomplete) > 0:
		c.Status, c.Detail = CircumstanceUnknown, "the estimate is incomplete: a collection could not be read"
	case len(e.Undecided) > 0:
		c.Status = CircumstanceUnknown
		c.Detail = fmt.Sprintf("%d objects another applier owns are not decided by the estimate", len(e.Undecided))
	case len(e.NotWatched) > 0:
		c.Status = CircumstanceUnknown
		c.Detail = "the estimate leaves out what the operator would not watch: " + strings.Join(e.NotWatched, "; ")
	default:
		c.Detail = estimateDetail(e) + "; review the removals file by file in the estimate"
	}
	return c
}

// ruleScopeText says that a rule watches more than the folder, and how many more objects that is when
// the cluster was listed.
func ruleScopeText(estimate *EstimateReport) string {
	const scope = "each rule watches every object of its types in its namespace, not only the folder's: "
	switch {
	case estimate == nil || len(estimate.Incomplete) > 0:
		return scope + "how many more that is needs the cluster"
	case len(estimate.BeyondFolder) > 0:
		return scope + "the cluster holds more (" + strings.Join(estimate.BeyondFolder, ", ") +
			"), which the first sync adds"
	default:
		return scope + "no more live objects than the folder holds"
	}
}

// mirrorEvidenceOf reads the evidence for the full-mirror rule from the folder's scan and graph. A
// folder is a kustomize folder when the writer makes a build of it: a Flux Kustomization saved as
// kustomization.yaml makes none.
func mirrorEvidenceOf(store *manifestanalyzer.ManifestStore, cov []ManifestCoverage, accepted bool,
	fg *folderGraph,
) manifestanalyzer.MirrorEvidence {
	m := manifestanalyzer.MirrorEvidence{
		Accepted: accepted, Kustomize: len(fg.builds) > 0, Chart: len(store.Charts) > 0 || store.RootChart,
		Outside: fg.reads.Outside, ReadsComplete: fg.reads.Complete, Failure: fg.failure(),
		Appliers: fg.applied.Appliers,
	}
	if !m.Kustomize {
		return m
	}
	for _, c := range cov {
		switch {
		case c.NotRendered:
			m.Unrendered++
		case c.Build == "" && c.Generator == "" && !store.ListedByKustomization(c.Path) &&
			manifestanalyzer.UnderKustomization(path.Join(fg.folder, c.Path), fg.kustomizationDirs):
			m.Unlisted++
		}
	}
	return m
}

// fullMirror is the first circumstance: the folder can be a full mirror, by the rule discovery
// answers it by too (manifestanalyzer.FullMirror).
func fullMirror(m manifestanalyzer.MirrorEvidence) Circumstance {
	answer := manifestanalyzer.FullMirror(m)
	status := map[manifestanalyzer.MirrorVerdict]CircumstanceStatus{
		manifestanalyzer.MirrorYes: CircumstanceMet, manifestanalyzer.MirrorNo: CircumstanceMissing,
		manifestanalyzer.MirrorUnknown: CircumstanceUnknown,
	}[answer.Answer]
	return Circumstance{Name: "the folder can be a full mirror", Status: status, Detail: answer.Detail}
}

// everyManifestCovered is the second circumstance: every manifest is covered, and every kind resolved.
// failure is why a build of the folder fails: what it renders, and so its coverage, is then unknown.
func everyManifestCovered(cov []ManifestCoverage, types []TypeAnswer, failure string,
	estimate *EstimateReport,
) Circumstance {
	c := Circumstance{Name: "every manifest is covered, and the rules watch only what you mean"}
	notCovered, unknown := 0, 0
	for _, m := range distinctObjects(cov) {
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
	scope := ruleScopeText(estimate)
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
