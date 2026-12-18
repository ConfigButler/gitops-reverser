// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// ConfigError is one setting of the configuration file that the API server or the operator refuses.
// It is never an open question: the file must change before it works.
type ConfigError struct {
	// Object names the document: "GitTarget team-a/shop", "WatchRule team-a/shop", or "document 3"
	// when the document has no kind this check can name.
	Object string `json:"object,omitempty"`
	// Message says what is refused, with the field path.
	Message string `json:"message"`
}

// configuration is the file the team will apply, as this check read it.
type configuration struct {
	target *configv1alpha3.GitTarget
	rules  []*watchRule
	// notChecked names the documents of the file this check does not read.
	notChecked []string
	errors     []ConfigError
}

// watchRule is one WatchRule of the file that names its GitTarget.
type watchRule struct {
	rule configv1alpha3.WatchRule
	// refused says the operator refuses the whole rule (a selector that does not parse), so it
	// watches nothing.
	refused bool
	// selectors are the items' parsed selectors, index-aligned with spec.rules; nil selects
	// everything.
	selectors []labels.Selector
}

// configGroup is the API group of the GitTarget and WatchRule kinds.
const configGroup = "configbutler.ai"

// readConfiguration reads the file the team will apply: one GitTarget, and the WatchRules that name
// it. Every refusal it can decide without a cluster is a ConfigError.
func readConfiguration(ctx context.Context, content []byte) configuration {
	var cfg configuration
	docs, err := splitDocuments(content)
	if err != nil {
		cfg.errors = append(cfg.errors, ConfigError{Message: fmt.Sprintf("the file does not parse: %v", err)})
		return cfg
	}
	targets, rules, ok := cfg.readDocuments(ctx, docs)
	if !ok {
		return cfg
	}
	switch len(targets) {
	case 0:
		cfg.errors = append(cfg.errors, ConfigError{Message: "the file holds no GitTarget"})
		return cfg
	case 1:
		cfg.target = targets[0]
	default:
		names := make([]string, 0, len(targets))
		for _, t := range targets {
			names = append(names, objectName("GitTarget", t.Namespace, t.Name))
		}
		cfg.errors = append(cfg.errors, ConfigError{Message: fmt.Sprintf(
			"the file holds %d GitTargets (%s); check one at a time", len(targets), strings.Join(names, ", "))})
		return cfg
	}
	cfg.errors = append(cfg.errors, targetErrors(cfg.target)...)
	for i := range rules {
		rule, errs := readWatchRule(cfg.target, rules[i])
		cfg.errors = append(cfg.errors, errs...)
		if rule != nil {
			cfg.rules = append(cfg.rules, rule)
		}
	}
	if refusal := sourceNamespacesRefusal(cfg.target, cfg.rules); refusal != "" {
		cfg.errors = append(cfg.errors, ConfigError{
			Object: objectName("GitTarget", cfg.target.Namespace, cfg.target.Name), Message: refusal,
		})
	}
	return cfg
}

// readDocuments reads every document of the file: the GitTargets and WatchRules it decodes, and the
// other documents as not checked. A GitTarget or WatchRule that does not decode is an error. It is
// false when the embedded schemas do not load, which no file can fix.
func (cfg *configuration) readDocuments(
	ctx context.Context,
	docs []map[string]any,
) ([]*configv1alpha3.GitTarget, []configv1alpha3.WatchRule, bool) {
	schemas, err := loadSchemas()
	if err != nil {
		cfg.errors = append(cfg.errors, ConfigError{Message: fmt.Sprintf("the built-in CRD schemas: %v", err)})
		return nil, nil, false
	}
	var targets []*configv1alpha3.GitTarget
	var rules []configv1alpha3.WatchRule
	for i, doc := range docs {
		read := readDocument(ctx, schemas, i+1, doc)
		cfg.errors = append(cfg.errors, read.errors...)
		switch {
		case read.target != nil:
			targets = append(targets, read.target)
		case read.rule != nil:
			rules = append(rules, *read.rule)
		case !read.ours && read.object != "":
			cfg.notChecked = append(cfg.notChecked, read.object)
		}
	}
	return targets, rules, true
}

// splitDocuments splits the file into its YAML documents, each as a JSON-compatible map. An empty
// document is dropped.
func splitDocuments(content []byte) ([]map[string]any, error) {
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(content)))
	var out []map[string]any
	for {
		raw, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var doc map[string]any
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("document %d: %w", len(out)+1, err)
		}
		if len(doc) == 0 {
			continue
		}
		out = append(out, doc)
	}
}

// documentRead is one document of the file, as readDocument read it.
type documentRead struct {
	// object names the document; empty when it has no kind.
	object string
	// ours says it is a GitTarget or a WatchRule, decoded or not.
	ours   bool
	target *configv1alpha3.GitTarget
	rule   *configv1alpha3.WatchRule
	errors []ConfigError
}

// readDocument reads one document of the file. A GitTarget or WatchRule is checked against the CRD
// schema, as the API server checks it on a create, and decoded.
func readDocument(ctx context.Context, schemas map[schemaKey]*crdSchema, index int, doc map[string]any) documentRead {
	apiVersion, _ := doc["apiVersion"].(string)
	kind, _ := doc["kind"].(string)
	meta, _ := doc["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	namespace, _ := meta["namespace"].(string)
	if kind == "" || apiVersion == "" {
		return documentRead{errors: []ConfigError{{
			Object: fmt.Sprintf("document %d", index), Message: "apiVersion and kind are required",
		}}}
	}
	read := documentRead{object: objectName(kind, namespace, name)}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil || gv.Group != configGroup || (kind != "GitTarget" && kind != "WatchRule") {
		return read
	}
	read.ours = true
	s, served := schemas[schemaKey{apiVersion: apiVersion, kind: kind}]
	if !served {
		read.errors = append(read.errors, ConfigError{Object: read.object, Message: fmt.Sprintf(
			"apiVersion %q does not serve kind %s; use %s/%s", apiVersion, kind, configGroup,
			configv1alpha3.GroupVersion.Version)})
		return read
	}
	for _, refusal := range validateAgainstCRD(ctx, s, doc) {
		read.errors = append(read.errors, ConfigError{Object: read.object, Message: refusal})
	}
	var decodeErr error
	if kind == "GitTarget" {
		read.target = &configv1alpha3.GitTarget{}
		decodeErr = runtime.DefaultUnstructuredConverter.FromUnstructured(doc, read.target)
	} else {
		read.rule = &configv1alpha3.WatchRule{}
		decodeErr = runtime.DefaultUnstructuredConverter.FromUnstructured(doc, read.rule)
	}
	if decodeErr != nil {
		read.target, read.rule = nil, nil
		if len(read.errors) == 0 {
			read.errors = append(read.errors, ConfigError{Object: read.object, Message: decodeErr.Error()})
		}
	}
	return read
}

// targetErrors are the GitTarget's refusals beyond its schema: a spec.path the writer refuses.
func targetErrors(target *configv1alpha3.GitTarget) []ConfigError {
	if validTargetPath(target.Spec.Path) {
		return nil
	}
	return []ConfigError{{
		Object: objectName("GitTarget", target.Namespace, target.Name),
		Message: fmt.Sprintf("spec.path %q is not a relative path inside the repository: "+
			"no leading \"/\", no \"\\\" and no \"..\"", target.Spec.Path),
	}}
}

// sourceNamespacesRefusal is the writer's refusal of a GitTarget that declares its folder
// namespace-free (spec.serializeNamespace: false) and that more than one source namespace reaches,
// "" when it makes none.
func sourceNamespacesRefusal(target *configv1alpha3.GitTarget, rules []*watchRule) string {
	sources := reachingNamespaces(target, rules)
	for _, issue := range manifestanalyzer.MultipleSourceNamespacesRefusal(
		declaresNamespaceFree(target), sources.Namespaces, sources.Wildcard, "") {
		return issue.Message
	}
	return ""
}

// validTargetPath mirrors the writer's rule (git.IsValidTargetPath): the repository root, or a clean
// relative path with no "/" prefix, no "\" and no "..". A test pins the two together.
func validTargetPath(p string) bool {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || trimmed == "." {
		return true
	}
	if strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "\\") || strings.Contains(trimmed, "..") {
		return false
	}
	cleaned := strings.Trim(path.Clean(trimmed), "/")
	return cleaned != "" && cleaned != "."
}

// targetFolder is spec.path as a slash path relative to the repository root, "." for the root.
func targetFolder(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || trimmed == "." {
		return "."
	}
	return strings.Trim(path.Clean(trimmed), "/")
}

// readWatchRule checks one WatchRule against the file's GitTarget. A rule that names another
// GitTarget is an error and is not read further; a rule whose selector does not parse is an error,
// and is kept as a refused rule that watches nothing, as the operator refuses it.
func readWatchRule(target *configv1alpha3.GitTarget, rule configv1alpha3.WatchRule) (*watchRule, []ConfigError) {
	object := objectName("WatchRule", rule.Namespace, rule.Name)
	if ref := rule.Spec.GitTargetRef.Name; ref != target.Name {
		return nil, []ConfigError{{Object: object, Message: fmt.Sprintf(
			"spec.gitTargetRef names GitTarget %q, not the file's GitTarget %q", ref, target.Name)}}
	}
	if rule.Namespace != "" && target.Namespace != "" && rule.Namespace != target.Namespace {
		return nil, []ConfigError{{Object: object, Message: fmt.Sprintf(
			"spec.gitTargetRef names a GitTarget in the WatchRule's own namespace %q, and the file's "+
				"GitTarget is in %q", rule.Namespace, target.Namespace)}}
	}
	out := &watchRule{rule: rule, selectors: make([]labels.Selector, len(rule.Spec.Rules))}
	if err := types.ValidateObjectSelectors(rule.Spec.ObjectSelectors()); err != nil {
		out.refused = true
		return out, []ConfigError{{Object: object, Message: err.Error() +
			"; the operator refuses the whole rule (InvalidObjectSelector), so it watches nothing"}}
	}
	for i := range rule.Spec.Rules {
		out.selectors[i] = selectorFor(rule.Spec.Rules[i].ObjectSelector)
	}
	return out, nil
}

// selectorFor is a validated objectSelector as a selector, nil for one that selects everything:
// omitted, or {}. metav1.LabelSelectorAsSelector reads nil as "nothing", which is not what a rule
// means by it.
func selectorFor(selector *metav1.LabelSelector) labels.Selector {
	if selector == nil || (len(selector.MatchLabels) == 0 && len(selector.MatchExpressions) == 0) {
		return nil
	}
	parsed, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil // validated before; unreachable
	}
	return parsed
}

// objectName names a document for a message: "Kind namespace/name", or "Kind name".
func objectName(kind, namespace, name string) string {
	if name == "" {
		name = "(no name)"
	}
	if namespace == "" {
		return kind + " " + name
	}
	return kind + " " + namespace + "/" + name
}
