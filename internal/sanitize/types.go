// SPDX-License-Identifier: Apache-2.0

package sanitize

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// PartialObjectMeta defines the subset of ObjectMeta fields we preserve
// in GitOps storage. This explicitly documents our sanitization policy.
type PartialObjectMeta struct {
	Name        string            `json:"name,omitempty"        yaml:"name,omitempty"`
	Namespace   string            `json:"namespace,omitempty"   yaml:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"      yaml:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty" yaml:"annotations,omitempty"`
}

// FromUnstructured extracts PartialObjectMeta from an unstructured object.
func (p *PartialObjectMeta) FromUnstructured(obj *unstructured.Unstructured) {
	p.Name = obj.GetName()
	p.Namespace = obj.GetNamespace()
	p.Labels = cleanLabels(obj.GetLabels())
	p.Annotations = cleanAnnotations(obj.GetAnnotations())
}

// cleanLabels removes operational labels that should not be persisted.
func cleanLabels(labels map[string]string) map[string]string {
	if labels == nil {
		return nil
	}

	cleaned := make(map[string]string)
	for k, v := range labels {
		if isOperationalLabel(k) {
			continue
		}
		cleaned[k] = v
	}

	if len(cleaned) == 0 {
		return nil
	}
	return cleaned
}

// cleanAnnotations removes operational annotations.
// Adapted from Kyverno's approach for cleaning system-managed annotations.
func cleanAnnotations(annotations map[string]string) map[string]string {
	if annotations == nil {
		return nil
	}

	cleaned := make(map[string]string)
	for k, v := range annotations {
		if isOperationalAnnotation(k) {
			continue
		}
		cleaned[k] = v
	}

	if len(cleaned) == 0 {
		return nil
	}
	return cleaned
}

// IsStrippedLabel reports whether a label is removed before an object is written to Git.
//
// Exported for the GitTarget Validated gate: a placement template reading such a label could
// never discriminate by it, because the value is gone by the time placement runs. Callers
// outside this package need the predicate, not the stripping.
func IsStrippedLabel(key string) bool { return isOperationalLabel(key) }

// isOperationalLabel reports whether a label is controller bookkeeping.
//
// Note the asymmetry with Argo CD: its `label` and `annotation+label` tracking
// methods stamp `app.kubernetes.io/instance`, which is indistinguishable from the
// standard recommended label that Helm and Kustomize set for legitimate reasons.
// It is therefore NOT stripped, and reverser-managed paths must leave Argo CD on
// its default `annotation` tracking method. See docs/bi-directional.md.
func isOperationalLabel(key string) bool {
	return strings.HasPrefix(key, "kustomize.toolkit.fluxcd.io/") ||
		strings.HasPrefix(key, "kro.run/") ||
		strings.HasPrefix(key, "applyset.kubernetes.io/")
}

// isOperationalAnnotation reports whether an annotation is controller bookkeeping.
//
// Argo CD's tracking annotations are matched EXACTLY, not by prefix. Its
// repo-server stamps `argocd.argoproj.io/tracking-id` onto every non-CRD object it
// applies (the default tracking method is `annotation`), with the value
// `<app>:<group>/<Kind>:<ns>/<name>`, plus `installation-id` when an installation
// ID is configured. That is controller state, not user intent, and committing it
// to Git is actively harmful: Argo never validates a tracking-id against the
// object it reads it from, so a manifest carrying a foreign one makes another
// Application fail to sync with "Shared resource found".
//
// This CANNOT be an `argocd.argoproj.io/` prefix strip. Sibling annotations under
// that prefix — sync-wave, sync-options, compare-options, hook — are user intent
// that belongs in Git, and stripping them would silently drop a user's sync
// ordering. Hence the exact-key match.
//
// `kcp.io/cluster` is matched exactly for the same reason. kcp stamps it on every
// object to name the logical cluster the object was read from, so it is an address
// rather than intent: committed to Git it would pin a manifest to one workspace and
// travel with it into every other. Sibling `kcp.io/` keys are not assumed to be
// bookkeeping too, so this is not a prefix strip either.
//
// `config.kubernetes.io/origin` and `alpha.config.kubernetes.io/transformations` are kustomize's
// build provenance, written by a build whose buildMetadata asks for them: the file and the
// transformers that produced the object. Flux asks for originAnnotations on its own whenever a
// kustomization.yaml has no resources: (fluxcd/pkg/kustomize, kustomize_generator.go), so a
// generator-only folder's objects carry one live. They describe the build, never the source.
//
// Exercised end-to-end against a real Argo CD in
// test/e2e/argocd_bi_directional_e2e_test.go.
func isOperationalAnnotation(key string) bool {
	switch key {
	case "argocd.argoproj.io/tracking-id", "argocd.argoproj.io/installation-id", "kcp.io/cluster",
		"config.kubernetes.io/origin", "alpha.config.kubernetes.io/transformations":
		return true
	// A write names its change and its commit message with these (docs/design/change-carriers.md).
	// They say something about one write, not about the object: in the file the message would sit
	// beside the commit that already carries it, and a bi-directional setup would apply it back.
	// kubernetes.io/change-cause is not among them: it is Kubernetes' own, rollout history reads it,
	// and people keep it in manifests on purpose.
	case "configbutler.ai/change-key", "configbutler.ai/commit-message":
		return true
	// The commit that last changed the object, stamped on the live object by whoever wants to show it
	// there; GitOps Reverser does not write it. It describes Git, so it cannot be in Git: a commit
	// cannot hold its own hash, and a commit that added it would become the object's last commit.
	case "configbutler.ai/last-commit":
		return true
	}

	return strings.HasPrefix(key, "kubectl.kubernetes.io/") ||
		strings.HasPrefix(key, "control-plane.alpha.kubernetes.io/") ||
		strings.HasPrefix(key, "deployment.kubernetes.io/") ||
		strings.HasPrefix(key, "autoscaling.alpha.kubernetes.io/") ||
		strings.HasPrefix(key, "kustomize.toolkit.fluxcd.io/") ||
		strings.HasPrefix(key, "applyset.kubernetes.io/")
}
