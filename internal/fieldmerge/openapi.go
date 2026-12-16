// SPDX-License-Identifier: Apache-2.0

package fieldmerge

import (
	"encoding/json"
	"fmt"
	"reflect"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/kube-openapi/pkg/schemaconv"
	"k8s.io/kube-openapi/pkg/spec3"
	smdschema "sigs.k8s.io/structured-merge-diff/v6/schema"
)

// groupVersionKindExtension names, on a type of an OpenAPI document, the kinds that are it.
const groupVersionKindExtension = "x-kubernetes-group-version-kind"

// FromOpenAPI is how each kind of an OpenAPI v3 document, as /openapi/v3/<group version> serves it, merges. It
// reads the declarations through the library behind server-side apply, and keeps nothing else of the document.
func FromOpenAPI(document []byte) (map[schema.GroupVersionKind]*Declaration, error) {
	var parsed spec3.OpenAPI
	if err := json.Unmarshal(document, &parsed); err != nil {
		return nil, fmt.Errorf("parse the OpenAPI document: %w", err)
	}
	if parsed.Components == nil {
		return map[schema.GroupVersionKind]*Declaration{}, nil
	}
	types, err := schemaconv.ToSchemaFromOpenAPI(parsed.Components.Schemas, false)
	if err != nil {
		return nil, fmt.Errorf("read the types of the OpenAPI document: %w", err)
	}
	r := declarationReader{types: types, named: map[string]*Declaration{}}
	out := map[schema.GroupVersionKind]*Declaration{}
	for name, model := range parsed.Components.Schemas {
		var kinds []struct{ Group, Version, Kind string }
		raw, held := model.Extensions[groupVersionKindExtension]
		if !held || decodeInto(raw, &kinds) != nil || len(kinds) != 1 {
			// None, or a type every group shares, such as DeleteOptions.
			continue
		}
		typeName := name
		out[schema.GroupVersionKind(kinds[0])] = r.read(smdschema.TypeRef{NamedType: &typeName})
	}
	return out, nil
}

func decodeInto(from, into any) error {
	raw, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

// declarationReader turns the types of a schema into declarations. named holds those of the named types, a type
// that refers to itself included.
type declarationReader struct {
	types *smdschema.Schema
	named map[string]*Declaration
}

func (r *declarationReader) read(ref smdschema.TypeRef) *Declaration {
	// A reference can make the list or map it names atomic, which is another declaration than the type's own.
	shared := ref.NamedType != nil && ref.ElementRelationship == nil
	if shared {
		if known, ok := r.named[*ref.NamedType]; ok {
			return known
		}
	}
	d := &Declaration{}
	if shared {
		r.named[*ref.NamedType] = d
	}
	atom, ok := r.types.Resolve(ref)
	if !ok {
		return d
	}
	if atom.Map != nil {
		r.readMap(d, atom.Map)
	}
	if atom.List != nil {
		r.readList(d, atom.List)
	}
	return d
}

func (r *declarationReader) readMap(d *Declaration, m *smdschema.Map) {
	if m.ElementRelationship == smdschema.Atomic {
		d.AtomicMap = true
		return
	}
	for _, field := range m.Fields {
		if d.Fields == nil {
			d.Fields = make(map[string]*Declaration, len(m.Fields))
		}
		d.Fields[field.Name] = r.read(field.Type)
	}
	if !isZeroRef(m.ElementType) {
		d.Values = r.read(m.ElementType)
	}
}

func (r *declarationReader) readList(d *Declaration, l *smdschema.List) {
	d.Items = r.read(l.ElementType)
	if l.ElementRelationship != smdschema.Associative {
		return
	}
	if len(l.Keys) == 0 {
		d.List = ListSet
		return
	}
	d.List = ListKeyed
	defaults := map[string]any{}
	if item, ok := r.types.Resolve(l.ElementType); ok && item.Map != nil {
		for _, field := range item.Map.Fields {
			// A built-in type carries the zero value of every required field as its default, and the API server
			// fills none of them in: a key that is left out is missing.
			if value := reflect.ValueOf(field.Default); value.IsValid() && !value.IsZero() {
				defaults[field.Name] = field.Default
			}
		}
	}
	for _, name := range l.Keys {
		d.Keys = append(d.Keys, Key{Name: name, Default: defaults[name]})
	}
}

func isZeroRef(ref smdschema.TypeRef) bool {
	return ref.NamedType == nil && ref.Inlined.Scalar == nil && ref.Inlined.List == nil && ref.Inlined.Map == nil
}
