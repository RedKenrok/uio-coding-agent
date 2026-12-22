// Package schema reads the JSON Schema that a run's final answer must match and validates answers against it.
//
// It accepts the subset of JSON Schema that every provider's strict structured output mode shares, and refuses anything else before a run starts. Silently ignoring a keyword such as pattern would let a script believe something is enforced that is not. The same subset is validated locally, because a provider's guarantee is not trusted blindly and the prompt fallback has none.
package schema

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Schema is a checked schema together with its canonical rendering.
type Schema struct {
	root        *node
	definitions map[string]*node
	canonical   []byte
}

// node is one schema object. Only the keywords of the supported subset have fields; Parse refuses every other keyword.
type node struct {
	types      []string
	properties map[string]*node
	// order keeps the property names sorted, so error messages name properties in a stable order.
	order    []string
	required []string
	items    *node
	enum     []any
	constant any
	hasConst bool
	anyOf    []*node
	ref      string
}

// keywords are the schema keywords every supported strict mode accepts.
var keywords = []string{"type", "properties", "required", "additionalProperties", "items", "enum", "const", "anyOf", "$defs", "$ref", "description"}

// annotations are the JSON Schema keywords that only name or describe a schema and never restrict a value. Schema generators write them, so uio accepts them, but it removes them from the schema a provider receives, because strict modes refuse unknown keys.
var annotations = []string{"$schema", "$id", "title", "$comment"}

// typeNames are the JSON types a schema may name.
var typeNames = []string{"string", "number", "integer", "boolean", "object", "array", "null"}

// Parse reads and checks a schema document. The error names the JSON path inside the schema and, for the strict shape rules, the fix.
func Parse(document []byte) (*Schema, error) {
	value, err := decode(document)
	var duplicate *MismatchError
	if errors.As(err, &duplicate) {
		return nil, fmt.Errorf("the schema names the member %q twice at %s", duplicate.member, display(duplicate.path))
	}
	if err != nil {
		return nil, fmt.Errorf("schema is not valid JSON: %w", err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("schema must be a JSON object")
	}
	parsed := &Schema{definitions: map[string]*node{}}
	if raw, ok := object["$defs"]; ok {
		definitions, ok := raw.(map[string]any)
		if !ok {
			return nil, errors.New(`"$defs" must be an object at the root`)
		}
		for name, definition := range definitions {
			if parsed.definitions[name], err = parsed.parseNode(definition, ".$defs."+name, false); err != nil {
				return nil, err
			}
		}
	}
	if parsed.root, err = parsed.parseNode(object, "", true); err != nil {
		return nil, err
	}
	// Every strict mode needs an object at the root; OpenAI refuses any other root type.
	if !slices.Equal(parsed.root.types, []string{"object"}) {
		return nil, errors.New(`the root of the schema must be "type": "object"`)
	}
	if err = parsed.checkReferences(); err != nil {
		return nil, err
	}
	if parsed.canonical, err = textutil.EncodeJSON(withoutAnnotations(value)); err != nil {
		return nil, err
	}
	return parsed, nil
}

// Canonical returns the schema as compact JSON with sorted keys, so the same document always renders the same request bytes and the same stored event.
func (parsed *Schema) Canonical() []byte { return parsed.canonical }

// display names a path inside the schema for a message; the empty path is the root.
func display(path string) string {
	if path == "" {
		return "the root"
	}
	return path
}

// parseNode checks one schema object at path. atRoot allows $defs, which only the root may hold.
func (parsed *Schema) parseNode(value any, path string, atRoot bool) (*node, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a schema object", display(path))
	}
	names, err := checkKeywords(object, path, atRoot)
	if err != nil {
		return nil, err
	}
	result := &node{}
	if raw, ok := object["description"]; ok {
		if _, ok := raw.(string); !ok {
			return nil, fmt.Errorf(`"description" must be a string at %s`, display(path))
		}
	}
	if raw, ok := object["$ref"]; ok {
		reference, ok := raw.(string)
		name, local := strings.CutPrefix(reference, "#/$defs/")
		if !ok || !local || name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf(`"$ref" must name a definition as "#/$defs/NAME" at %s`, display(path))
		}
		for _, keyword := range names {
			if keyword != "$ref" && keyword != "description" && !slices.Contains(annotations, keyword) {
				return nil, fmt.Errorf(`"$ref" cannot be combined with %q at %s`, keyword, display(path))
			}
		}
		result.ref = name
		return result, nil
	}
	if raw, ok := object["type"]; ok {
		var err error
		if result.types, err = parseTypes(raw, path); err != nil {
			return nil, err
		}
	}
	if raw, ok := object["enum"]; ok {
		values, ok := raw.([]any)
		if !ok || len(values) == 0 {
			return nil, fmt.Errorf(`"enum" must be a non-empty array at %s`, display(path))
		}
		for _, entry := range values {
			if !scalar(entry) {
				return nil, fmt.Errorf(`"enum" values must be strings, numbers, booleans or null at %s`, display(path))
			}
		}
		result.enum = values
	}
	if raw, ok := object["const"]; ok {
		if !scalar(raw) {
			return nil, fmt.Errorf(`"const" must be a string, number, boolean or null at %s`, display(path))
		}
		result.constant, result.hasConst = raw, true
	}
	if raw, ok := object["anyOf"]; ok {
		choices, ok := raw.([]any)
		if !ok || len(choices) == 0 {
			return nil, fmt.Errorf(`"anyOf" must be a non-empty array at %s`, display(path))
		}
		for index, choice := range choices {
			child, err := parsed.parseNode(choice, fmt.Sprintf("%s.anyOf[%d]", path, index), false)
			if err != nil {
				return nil, err
			}
			result.anyOf = append(result.anyOf, child)
		}
	}
	if result.types == nil && result.enum == nil && !result.hasConst && result.anyOf == nil {
		return nil, fmt.Errorf(`add "type" at %s; every schema object needs "type", "enum", "const", "anyOf" or "$ref"`, display(path))
	}
	if err := parsed.parseObject(object, result, path); err != nil {
		return nil, err
	}
	if raw, ok := object["items"]; ok {
		if !slices.Contains(result.types, "array") {
			return nil, fmt.Errorf(`"items" needs "type": "array" at %s`, display(path))
		}
		child, err := parsed.parseNode(raw, path+".items", false)
		if err != nil {
			return nil, err
		}
		result.items = child
	} else if slices.Contains(result.types, "array") {
		return nil, fmt.Errorf(`add "items" at %s; strict mode needs the type of the array's elements`, display(path))
	}
	return result, nil
}

// checkKeywords returns the keywords of a schema object in sorted order, so errors name them in a stable order, and refuses keywords outside the subset and annotations that are not strings.
func checkKeywords(object map[string]any, path string, atRoot bool) ([]string, error) {
	names := make([]string, 0, len(object))
	for name := range object {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if slices.Contains(annotations, name) {
			if _, ok := object[name].(string); !ok {
				return nil, fmt.Errorf("%q must be a string at %s", name, display(path))
			}
			continue
		}
		if !slices.Contains(keywords, name) {
			return nil, fmt.Errorf("unsupported keyword %q at %s; uio accepts only %s, and the annotations %s, because providers enforce no other keyword in strict mode", name, display(path), strings.Join(keywords, ", "), strings.Join(annotations, ", "))
		}
		if name == "$defs" && !atRoot {
			return nil, fmt.Errorf(`"$defs" is only allowed at the root, not at %s`, display(path))
		}
	}
	return names, nil
}

// withoutAnnotations copies a checked schema without its annotations. It follows only the places where a schema object stands, so a property named "title" or an enum value "$id" stays.
func withoutAnnotations(value any) any {
	object, ok := value.(map[string]any)
	if !ok {
		return value
	}
	copied := make(map[string]any, len(object))
	for name, member := range object {
		if slices.Contains(annotations, name) {
			continue
		}
		switch name {
		case "properties", "$defs":
			if children, ok := member.(map[string]any); ok {
				cleaned := make(map[string]any, len(children))
				for childName, child := range children {
					cleaned[childName] = withoutAnnotations(child)
				}
				member = cleaned
			}
		case "items":
			member = withoutAnnotations(member)
		case "anyOf":
			if choices, ok := member.([]any); ok {
				cleaned := make([]any, len(choices))
				for index, choice := range choices {
					cleaned[index] = withoutAnnotations(choice)
				}
				member = cleaned
			}
		}
		copied[name] = member
	}
	return copied
}

// parseObject checks the object keywords of a schema object. Strict mode enforces every listed property and no other, so uio refuses a schema that leaves either rule out rather than adding it: an optional field would silently become required, and the schema enforced would differ from the one written.
func (parsed *Schema) parseObject(object map[string]any, result *node, path string) error {
	isObject := slices.Contains(result.types, "object")
	_, hasProperties := object["properties"]
	_, hasRequired := object["required"]
	additional, hasAdditional := object["additionalProperties"]
	if !isObject {
		if hasProperties || hasRequired || hasAdditional {
			return fmt.Errorf(`"properties", "required" and "additionalProperties" need "type": "object" at %s`, display(path))
		}
		return nil
	}
	if !hasAdditional {
		return fmt.Errorf(`add "additionalProperties": false at %s`, display(path))
	}
	if closed, ok := additional.(bool); !ok || closed {
		return fmt.Errorf(`"additionalProperties" must be false at %s`, display(path))
	}
	result.properties = map[string]*node{}
	if hasProperties {
		properties, ok := object["properties"].(map[string]any)
		if !ok {
			return fmt.Errorf(`"properties" must be an object at %s`, display(path))
		}
		for name, raw := range properties {
			child, err := parsed.parseNode(raw, path+".properties."+name, false)
			if err != nil {
				return err
			}
			result.properties[name] = child
			result.order = append(result.order, name)
		}
		sort.Strings(result.order)
	}
	if hasRequired {
		list, ok := object["required"].([]any)
		if !ok {
			return fmt.Errorf(`"required" must be an array of property names at %s`, display(path))
		}
		for _, entry := range list {
			name, ok := entry.(string)
			if !ok || slices.Contains(result.required, name) {
				return fmt.Errorf(`"required" must list each property name once at %s`, display(path))
			}
			if _, ok := result.properties[name]; !ok {
				return fmt.Errorf(`"required" names %q, which is not in "properties", at %s`, name, display(path))
			}
			result.required = append(result.required, name)
		}
	}
	for _, name := range result.order {
		if !slices.Contains(result.required, name) {
			return fmt.Errorf(`add %q to "required" at %s; to make a field optional, allow null in its type instead`, name, display(path))
		}
	}
	return nil
}

// parseTypes reads "type", either one type name or an array of distinct names.
func parseTypes(raw any, path string) ([]string, error) {
	invalid := fmt.Errorf(`"type" must be one of %s, or an array of them, at %s`, strings.Join(typeNames, ", "), display(path))
	var names []string
	switch value := raw.(type) {
	case string:
		names = []string{value}
	case []any:
		for _, entry := range value {
			name, ok := entry.(string)
			if !ok {
				return nil, invalid
			}
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, invalid
	}
	for index, name := range names {
		if !slices.Contains(typeNames, name) || slices.Contains(names[:index], name) {
			return nil, invalid
		}
	}
	return names, nil
}

// scalar reports whether a decoded value is a string, number, boolean or null, the values enum and const may hold in every strict mode.
func scalar(value any) bool {
	switch value.(type) {
	case string, json.Number, bool, nil:
		return true
	}
	return false
}

// checkReferences refuses references to missing definitions and recursive definitions. Anthropic's strict mode refuses recursive schemas, and a schema must work with every protocol.
func (parsed *Schema) checkReferences() error {
	names := make([]string, 0, len(parsed.definitions))
	for name := range parsed.definitions {
		names = append(names, name)
	}
	sort.Strings(names)
	if err := parsed.walkReferences(parsed.root, nil); err != nil {
		return err
	}
	for _, name := range names {
		if err := parsed.walkReferences(parsed.definitions[name], []string{name}); err != nil {
			return err
		}
	}
	return nil
}

// walkReferences follows every reference below current; visiting lists the definitions on the way there, so a reference back to one of them is a cycle.
func (parsed *Schema) walkReferences(current *node, visiting []string) error {
	if current.ref != "" {
		definition, ok := parsed.definitions[current.ref]
		if !ok {
			return fmt.Errorf(`"$ref" names the missing definition %q`, current.ref)
		}
		if slices.Contains(visiting, current.ref) {
			return fmt.Errorf("definition %q refers to itself; recursive schemas are not supported", current.ref)
		}
		return parsed.walkReferences(definition, append(slices.Clone(visiting), current.ref))
	}
	children := slices.Clone(current.anyOf)
	if current.items != nil {
		children = append(children, current.items)
	}
	for _, name := range current.order {
		children = append(children, current.properties[name])
	}
	for _, child := range children {
		if err := parsed.walkReferences(child, visiting); err != nil {
			return err
		}
	}
	return nil
}
