// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"fmt"
	"io/fs"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	structuralpruning "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/config/crd/bases"
)

// crdSchema is one served version of one of our CRDs, compiled the way the API server compiles it
// for a create: the structural schema for pruning and defaulting, the OpenAPI validator and the CEL
// rules.
type crdSchema struct {
	namespaced bool
	structural *structuralschema.Structural
	validator  apiservervalidation.SchemaValidator
	cel        *cel.Validator
}

// schemaKey names a served version of a kind of ours.
type schemaKey struct {
	apiVersion string
	kind       string
}

// checkedCRDs are the CRDs a check validates documents against: the GitTarget's and the
// WatchRule's.
func checkedCRDs() []string {
	return []string{"configbutler.ai_gittargets.yaml", "configbutler.ai_watchrules.yaml"}
}

// loadSchemas compiles every served version of the GitTarget and WatchRule CRDs the binary embeds.
func loadSchemas() (map[schemaKey]*crdSchema, error) {
	return compileSchemas(bases.CRDs, checkedCRDs())
}

// compileSchemas compiles every served version of the named CRDs in fsys.
func compileSchemas(fsys fs.FS, names []string) (map[schemaKey]*crdSchema, error) {
	out := map[schemaKey]*crdSchema{}
	for _, name := range names {
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		for i := range crd.Spec.Versions {
			version := crd.Spec.Versions[i]
			if !version.Served || version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
				continue
			}
			compiled, err := compileVersion(version.Schema.OpenAPIV3Schema)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", name, version.Name, err)
			}
			compiled.namespaced = crd.Spec.Scope == apiextensionsv1.NamespaceScoped
			out[schemaKey{apiVersion: crd.Spec.Group + "/" + version.Name, kind: crd.Spec.Names.Kind}] = compiled
		}
	}
	return out, nil
}

// compileVersion compiles one version's schema.
func compileVersion(v1 *apiextensionsv1.JSONSchemaProps) (*crdSchema, error) {
	internal := &apiextensions.JSONSchemaProps{}
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		v1,
		internal,
		nil,
	); err != nil {
		return nil, err
	}
	structural, err := structuralschema.NewStructural(internal)
	if err != nil {
		return nil, err
	}
	validator, _, err := apiservervalidation.NewSchemaValidator(internal)
	if err != nil {
		return nil, err
	}
	return &crdSchema{
		structural: structural,
		validator:  validator,
		cel:        cel.NewValidator(structural, true, celconfig.PerCallLimit),
	}, nil
}

// validateAgainstCRD checks obj as the API server checks a create of it: an unknown field is
// refused (kubectl's default field validation is strict), defaults are applied, then the OpenAPI
// schema and the CEL rules run. Transition rules, which compare with a stored object, have nothing
// to compare with on a create and do not run. obj is not changed. It returns every refusal, by
// field path.
func validateAgainstCRD(ctx context.Context, s *crdSchema, obj map[string]any) []string {
	work := runtime.DeepCopyJSON(obj)
	var refusals []string

	pruneOpts := structuralschema.UnknownFieldPathOptions{TrackUnknownFieldPaths: true}
	for _, unknown := range structuralpruning.PruneWithOptions(work, s.structural, true, pruneOpts) {
		refusals = append(refusals, fmt.Sprintf("%s: unknown field", unknown))
	}
	refusals = append(refusals, metadataRefusals(work, s.namespaced)...)

	structuraldefaulting.Default(work, s.structural)
	for _, err := range apiservervalidation.ValidateCustomResource(nil, work, s.validator) {
		refusals = append(refusals, err.Error())
	}
	if s.cel != nil {
		errs, _ := s.cel.Validate(ctx, nil, s.structural, work, nil, celconfig.RuntimeCELCostBudget)
		for _, err := range errs {
			refusals = append(refusals, err.Error())
		}
	}
	return refusals
}

// metadataRefusals checks the object's name and namespace as the API server does for a custom
// resource. A namespace left out is the one kubectl applies into, which is not a refusal.
func metadataRefusals(obj map[string]any, namespaced bool) []string {
	meta, _ := obj["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	namespace, _ := meta["namespace"].(string)
	var errs field.ErrorList
	path := field.NewPath("metadata")
	if name == "" {
		errs = append(errs, field.Required(path.Child("name"), "name is required"))
	} else {
		for _, msg := range apimachineryvalidation.NameIsDNSSubdomain(name, false) {
			errs = append(errs, field.Invalid(path.Child("name"), name, msg))
		}
	}
	if namespaced && namespace != "" {
		for _, msg := range apimachineryvalidation.ValidateNamespaceName(namespace, false) {
			errs = append(errs, field.Invalid(path.Child("namespace"), namespace, msg))
		}
	}
	out := make([]string, 0, len(errs))
	for _, err := range errs {
		out = append(out, err.Error())
	}
	return out
}
