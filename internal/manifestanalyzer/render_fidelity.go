// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
)

var renderTokenPattern = regexp.MustCompile(`\$\{[^{}]+\}`)

// RenderDivergence identifies a rendered ${...} value that is not present unchanged in the
// sanitized live object. Field is a human-readable structured path; Token is the first token in
// the rendered scalar, retained so the refusal tells an operator why the field is protected.
type RenderDivergence struct {
	Field string
	Token string
	// Predicted is what the deployer that substitutes the field makes of the token, when one is
	// known (RenderTokenDivergencesPredicted): the live value differs from it too, so it is an edit
	// over the token. Empty with Substituted false when no prediction was made.
	Predicted   string
	Substituted bool
}

// HoldsRenderToken reports a scalar that holds a ${...} token.
func HoldsRenderToken(v interface{}) bool {
	s, ok := v.(string)
	return ok && renderTokenPattern.MatchString(s)
}

// RenderTokenDivergences returns every rendered ${...} scalar whose matching live field is absent
// or differs. It walks parsed object values, never YAML source bytes: comments therefore do not
// participate, and a token kustomize overwrote in the render is not considered. Only ${...} is a
// token; native Kubernetes $(...) syntax is deliberately outside this predicate.
func RenderTokenDivergences(rendered, live map[string]interface{}) []RenderDivergence {
	return RenderTokenDivergencesPredicted(rendered, live, nil)
}

// RenderTokenDivergencesPredicted is RenderTokenDivergences with a prediction: predicted is the
// object as the deployer that applies it lands it, substitution and all, when the tree alone says
// what that is (docs/spec/dependency-graph-on-the-write-path.md, step 6). A live value equal to the
// prediction at a token's place is the substitution, not an edit: it is no divergence, and the
// token is put back in live, so a source form built from live keeps the token and never writes the
// expansion into Git. A live value that differs from the prediction too is an edit over the token,
// and the divergence carries the prediction. A nil predicted object predicts nothing.
func RenderTokenDivergencesPredicted(rendered, live, predicted map[string]interface{}) []RenderDivergence {
	var out []RenderDivergence
	w := tokenWalk{out: &out, predicting: predicted != nil}
	w.walk(rendered, live, predicted, "")
	return out
}

// tokenWalk walks a rendered object beside its live object and its prediction.
type tokenWalk struct {
	out        *[]RenderDivergence
	predicting bool
}

// walk compares one rendered value with live and predicted, and reports whether live, a scalar,
// is to be replaced by the rendered token: the prediction explains it.
func (w tokenWalk) walk(rendered, live, predicted interface{}, field string) bool {
	switch rendered := rendered.(type) {
	case string:
		return w.scalar(rendered, live, predicted, field)
	case map[string]interface{}:
		liveMap, _ := live.(map[string]interface{})
		predictedMap, _ := predicted.(map[string]interface{})
		keys := make([]string, 0, len(rendered))
		for key := range rendered {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			var liveValue, predictedValue interface{}
			if liveMap != nil {
				liveValue = liveMap[key]
			}
			if predictedMap != nil {
				predictedValue = predictedMap[key]
			}
			if w.walk(rendered[key], liveValue, predictedValue, joinRenderFidelityField(field, key)) {
				liveMap[key] = rendered[key]
			}
		}
	case []interface{}:
		w.list(rendered, live, predicted, field)
	}
	return false
}

// scalar compares one rendered scalar: only one holding a ${...} token is checked.
func (w tokenWalk) scalar(rendered string, live, predicted interface{}, field string) bool {
	match := renderTokenPattern.FindString(rendered)
	if match == "" {
		return false
	}
	if liveValue, ok := live.(string); ok && liveValue == rendered {
		return false
	}
	// A substitution can land a typed value: Flux substitutes the text, and "${REPLICAS}" becomes
	// the integer 3.
	predictedPresent := predicted != nil && isScalar(predicted)
	if w.predicting && predictedPresent && live != nil && sameScalar(live, predicted) {
		return true
	}
	divergence := RenderDivergence{Field: field, Token: match}
	if w.predicting && predictedPresent {
		divergence.Predicted, divergence.Substituted = fmt.Sprint(predicted), true
	}
	*w.out = append(*w.out, divergence)
	return false
}

// isScalar reports a YAML scalar as an unstructured object holds it.
func isScalar(v interface{}) bool {
	switch v.(type) {
	case string, bool, int, int32, int64, float32, float64:
		return true
	}
	return false
}

// sameScalar reports two scalars equal, a number whatever its Go type: a prediction parsed from
// YAML and a live object decoded from JSON can spell 3 as int64 and float64. Two integers compare
// exactly, as do two floats. An integer and a float compare only where a float64 holds every integer
// exactly, up to 2^53 either way: past it, adjacent integers share a float64, and the float may be
// one that a distinct integer was rounded to, so the two are not proven equal.
func sameScalar(a, b interface{}) bool {
	if !isScalar(a) || !isScalar(b) {
		return false
	}
	ai, aInt := integer(a)
	bi, bInt := integer(b)
	af, aFloat := float(a)
	bf, bFloat := float(b)
	switch {
	case aInt && bInt:
		return ai == bi
	case aFloat && bFloat:
		return af == bf
	case aInt && bFloat:
		return integerIsFloat(ai, bf)
	case aFloat && bInt:
		return integerIsFloat(bi, af)
	}
	return a == b
}

// maxExactFloatInteger is 2^53: every integer up to it, either way, is a float64 of its own.
const maxExactFloatInteger = 1 << 53

// integerIsFloat reports whether f is exactly the integer i, both within the range a float64 holds
// every integer of.
func integerIsFloat(i int64, f float64) bool {
	if i > maxExactFloatInteger || i < -maxExactFloatInteger ||
		math.IsNaN(f) || math.Abs(f) > maxExactFloatInteger || f != math.Trunc(f) {
		return false
	}
	return int64(f) == i
}

// integer is an integer scalar as an int64, and whether it is one.
func integer(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

// float is a floating-point scalar as a float64, and whether it is one.
func float(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float32:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

func (w tokenWalk) list(rendered []interface{}, live, predicted interface{}, field string) {
	liveList, _ := live.([]interface{})
	predictedList, _ := predicted.([]interface{})
	renderedByName, renderedNamed := renderFidelityNamedList(rendered)
	liveByName, liveNamed := renderFidelityNamedList(liveList)
	predictedByName, _ := renderFidelityNamedList(predictedList)
	if renderedNamed && liveNamed {
		for _, item := range rendered {
			name := renderFidelityName(item)
			w.walk(renderedByName[name], liveByName[name], predictedByName[name], renderFidelityListField(field, name))
		}
		return
	}
	for index, item := range rendered {
		var liveItem, predictedItem interface{}
		if index < len(liveList) {
			liveItem = liveList[index]
		}
		if index < len(predictedList) {
			predictedItem = predictedList[index]
		}
		if w.walk(item, liveItem, predictedItem, renderFidelityListField(field, strconv.Itoa(index))) {
			liveList[index] = item
		}
	}
}

func renderFidelityNamedList(items []interface{}) (map[string]interface{}, bool) {
	if len(items) == 0 {
		return map[string]interface{}{}, true
	}
	byName := make(map[string]interface{}, len(items))
	for _, item := range items {
		name := renderFidelityName(item)
		if name == "" {
			return nil, false
		}
		if _, duplicate := byName[name]; duplicate {
			return nil, false
		}
		byName[name] = item
	}
	return byName, true
}

func renderFidelityName(value interface{}) string {
	item, ok := value.(map[string]interface{})
	if !ok {
		return ""
	}
	name, _ := item["name"].(string)
	return name
}

func joinRenderFidelityField(field, key string) string {
	if field == "" {
		return key
	}
	return field + "." + key
}

func renderFidelityListField(field, item string) string {
	return field + "[" + item + "]"
}
