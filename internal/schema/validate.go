package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// MismatchError says why an answer does not match the schema. Error gives the public message, which names the location and the rule but never a value from the answer, an unknown member name or the list of allowed values, because it reaches stderr and the result's message. Detail gives the model's correction, which may include them.
type MismatchError struct {
	// Location names the position in the answer in jq notation, built only from names the schema defines, or is empty when the position cannot be named safely.
	Location string
	// Rule is the schema rule that failed, such as "type" or "enum".
	Rule           string
	public, detail string
	// path and member name a duplicate member, so a schema with one can be reported in full to the person who wrote it.
	path, member string
}

// maximumLocation bounds the length of a location in the public message.
const maximumLocation = 200

// Error is the public message, redacted.
func (mismatch *MismatchError) Error() string {
	return textutil.Redact(mismatch.public)
}

// Detail is the message for the model's correction.
func (mismatch *MismatchError) Detail() string { return mismatch.detail }

// mismatchAt builds a MismatchError at path. public must not hold a value from the answer.
func mismatchAt(path, rule, public, detail string) *MismatchError {
	location := where(path)
	if len(location) > maximumLocation {
		location = location[:maximumLocation] + "..."
	}
	return &MismatchError{Location: location, Rule: rule, public: location + ": " + public, detail: where(path) + ": " + detail}
}

// Answer reads a final answer as one JSON value and checks it against the schema. It returns the value as compact JSON, with members in the order the model wrote them and numbers as written, so the printed output is exactly what was validated. An answer that is one Markdown code block around the JSON is accepted, because the fence adds nothing a script could misread and asking again would only cost a step.
func (parsed *Schema) Answer(text string) ([]byte, error) {
	trimmed := unfence(strings.TrimSpace(text))
	value, err := decode([]byte(trimmed))
	var mismatch *MismatchError
	if errors.As(err, &mismatch) {
		return nil, err
	}
	if err != nil {
		// A syntax error names at most one character of the answer, and passes through the redaction anyway.
		message := "the answer is not one JSON value: " + err.Error()
		return nil, &MismatchError{Rule: "json", public: message, detail: message}
	}
	if err = parsed.validate(parsed.root, value, ""); err != nil {
		return nil, err
	}
	return compactJSON(trimmed)
}

// CompactAnswer reproduces a previously accepted value without applying today's schema rules to a historical answer.
func CompactAnswer(text string) ([]byte, error) {
	return compactJSON(unfence(strings.TrimSpace(text)))
}

// compactJSON preserves the order of object members and the spelling of numbers.
func compactJSON(text string) ([]byte, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(text)); err != nil {
		return nil, err
	}
	return compact.Bytes(), nil
}

// unfence returns the content of a text that is exactly one fenced code block, and the text unchanged otherwise.
func unfence(text string) string {
	if !strings.HasPrefix(text, "```") || !strings.HasSuffix(text, "```") || len(text) < 6 {
		return text
	}
	opening, rest, found := strings.Cut(text, "\n")
	// The opening line may name a language, such as json, but nothing that could be part of the value.
	if !found || strings.ContainsAny(strings.TrimPrefix(opening, "```"), "{[\" ") {
		return text
	}
	body := strings.TrimSuffix(rest, "```")
	if strings.Contains(body, "```") {
		return text
	}
	return strings.TrimSpace(body)
}

// where names a position in the answer for an error message, in jq notation.
func where(path string) string {
	if path == "" {
		return "the answer"
	}
	return path
}

// validate checks value against one schema object at path.
func (parsed *Schema) validate(schema *node, value any, path string) error {
	if schema.ref != "" {
		return parsed.validate(parsed.definitions[schema.ref], value, path)
	}
	if schema.types != nil && !slices.ContainsFunc(schema.types, func(name string) bool { return hasType(value, name) }) {
		expected := fmt.Sprintf("expected %s, got %s", strings.Join(schema.types, " or "), typeOf(value))
		return mismatchAt(path, "type", expected, expected)
	}
	if schema.enum != nil && !slices.ContainsFunc(schema.enum, func(allowed any) bool { return equal(allowed, value) }) {
		return mismatchAt(path, "enum", fmt.Sprintf("the value is not one of the %d allowed values", len(schema.enum)), fmt.Sprintf("%s is not one of the allowed values %s", brief(value), brief(schema.enum)))
	}
	if schema.hasConst && !equal(schema.constant, value) {
		return mismatchAt(path, "const", "the value is not the required constant", fmt.Sprintf("expected %s, got %s", brief(schema.constant), brief(value)))
	}
	if schema.anyOf != nil {
		var public, detail []string
		for _, choice := range schema.anyOf {
			err := parsed.validate(choice, value, path)
			if err == nil {
				public = nil
				break
			}
			var mismatch *MismatchError
			if !errors.As(err, &mismatch) {
				return err
			}
			public = append(public, mismatch.public)
			detail = append(detail, mismatch.detail)
		}
		if public != nil {
			return mismatchAt(path, "anyOf", "matches none of the anyOf choices ("+strings.Join(public, "; ")+")", "matches none of the anyOf choices ("+strings.Join(detail, "; ")+")")
		}
	}
	switch typed := value.(type) {
	case map[string]any:
		if schema.properties == nil {
			return nil
		}
		for _, name := range schema.order {
			member, ok := typed[name]
			if !ok {
				missing := fmt.Sprintf("missing required member %q", name)
				return mismatchAt(path, "required", missing, missing)
			}
			if err := parsed.validate(schema.properties[name], member, path+"."+name); err != nil {
				return err
			}
		}
		for name := range typed {
			if _, ok := schema.properties[name]; !ok {
				return mismatchAt(path, "additionalProperties", "a member that the schema does not list is not allowed", fmt.Sprintf("member %q is not allowed", name))
			}
		}
	case []any:
		if schema.items == nil {
			return nil
		}
		for index, element := range typed {
			if err := parsed.validate(schema.items, element, fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
		}
	}
	return nil
}

// hasType reports whether a decoded value is of the named JSON type. An integer is a number without a fractional part, as JSON Schema defines it, so 1.0 is an integer.
func hasType(value any, name string) bool {
	switch typed := value.(type) {
	case nil:
		return name == "null"
	case bool:
		return name == "boolean"
	case string:
		return name == "string"
	case []any:
		return name == "array"
	case map[string]any:
		return name == "object"
	case json.Number:
		if name == "number" {
			return true
		}
		number, ok := parseDecimal(typed)
		return name == "integer" && ok && number.integer()
	}
	return false
}

// typeOf names the JSON type of a decoded value for an error message.
func typeOf(value any) string {
	for _, name := range []string{"null", "boolean", "string", "array", "object", "integer", "number"} {
		if hasType(value, name) {
			return name
		}
	}
	return "unknown"
}

// equal compares two decoded scalars. Numbers compare by their exact decimal value, so 1 and 1.0 are the same, and 9007199254740993 differs from 9007199254740992 although float64 cannot tell them apart.
func equal(left, right any) bool {
	leftNumber, leftIsNumber := left.(json.Number)
	rightNumber, rightIsNumber := right.(json.Number)
	if leftIsNumber && rightIsNumber {
		leftValue, leftOK := parseDecimal(leftNumber)
		rightValue, rightOK := parseDecimal(rightNumber)
		return leftOK && rightOK && leftValue.equal(rightValue)
	}
	if leftIsNumber || rightIsNumber {
		return false
	}
	return left == right
}

// brief renders a value for an error message, cut so one long string cannot flood the message.
func brief(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	if runes := []rune(string(encoded)); len(runes) > 80 {
		return string(runes[:77]) + "..."
	}
	return string(encoded)
}
