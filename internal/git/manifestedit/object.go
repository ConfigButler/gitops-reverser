// SPDX-License-Identifier: Apache-2.0

package manifestedit

import (
	"encoding/json"
	"errors"
	"slices"

	"gopkg.in/yaml.v3"
	utiljson "k8s.io/apimachinery/pkg/util/json"
)

// DocumentObject is the object one document of a file holds, as the tools that apply it read it, typed as the API
// machinery decodes JSON. It is false for a document that holds no mapping, or cannot be read.
//
// Those tools read YAML 1.1, and this editor's library reads most of a file as YAML 1.2. They differ in two kinds of
// plain value. A date is text to them, and a time to the library; yes, on and y are true to them, and text to the
// library. What is read here may be written again in another place of the file, where the difference would change the
// value, so it is read their way. A key is taken as the file spells it.
func DocumentObject(content []byte, index int) (map[string]any, bool) {
	docs := splitDocuments(string(content))
	if index < 0 || index >= len(docs) {
		return nil, false
	}
	root, empty, err := decodeDoc(docs[index].body)
	if err != nil || empty {
		return nil, false
	}
	if _, disallowed := hasDisallowed(root); disallowed {
		// An alias or a merge key: the library resolves those only for the document as a whole.
		var whole map[string]any
		if root.Decode(&whole) != nil {
			return nil, false
		}
		return asJSONObject(whole)
	}
	value, err := nodeValue(root)
	if err != nil {
		return nil, false
	}
	object, isMap := value.(map[string]any)
	if !isMap {
		return nil, false
	}
	return asJSONObject(object)
}

func asJSONObject(object map[string]any) (map[string]any, bool) {
	raw, err := json.Marshal(object)
	if err != nil || object == nil {
		return nil, false
	}
	out := map[string]any{}
	return out, utiljson.Unmarshal(raw, &out) == nil
}

// nodeValue is a node's value as the tools that apply the file read it: see DocumentObject.
func nodeValue(node *yaml.Node) (any, error) {
	switch node.Kind {
	case yaml.MappingNode:
		out := make(map[string]any, len(node.Content)/2) //nolint:mnd // a key and a value
		for i := 0; i+1 < len(node.Content); i += 2 {
			value, err := nodeValue(node.Content[i+1])
			if err != nil {
				return nil, err
			}
			out[node.Content[i].Value] = value
		}
		return out, nil
	case yaml.SequenceNode:
		out := make([]any, len(node.Content))
		for i, item := range node.Content {
			value, err := nodeValue(item)
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	case yaml.ScalarNode:
		return scalarValue(node)
	case yaml.DocumentNode, yaml.AliasNode:
	}
	return nil, errors.New("not a value of a manifest")
}

func scalarValue(node *yaml.Node) (any, error) {
	if node.ShortTag() == "!!timestamp" {
		return node.Value, nil
	}
	if node.Style == 0 && node.ShortTag() == "!!str" {
		switch {
		case slices.Contains([]string{"y", "Y", "yes", "Yes", "YES", "on", "On", "ON"}, node.Value):
			return true, nil
		case slices.Contains([]string{"n", "N", "no", "No", "NO", "off", "Off", "OFF"}, node.Value):
			return false, nil
		}
	}
	var value any
	err := node.Decode(&value)
	return value, err
}
