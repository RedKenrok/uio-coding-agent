package schema

import (
	"strings"
	"testing"
)

// review is the CI gate schema of the structured output guide.
const review = `{
  "type": "object",
  "properties": {
    "blocking": {"type": "boolean", "description": "true when at least one finding must be fixed before merging"},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "file": {"type": "string"},
          "line": {"type": ["integer", "null"]},
          "severity": {"enum": ["low", "medium", "high"]},
          "message": {"type": "string"}
        },
        "required": ["file", "line", "severity", "message"],
        "additionalProperties": false
      }
    }
  },
  "required": ["blocking", "findings"],
  "additionalProperties": false
}`

// yesNo is the inline schema of the guide's shell control flow example.
const yesNo = `{"type":"object","properties":{"answer":{"type":"boolean"}},"required":["answer"],"additionalProperties":false}`

// TestGuideSchemasParse protects the example schemas the documentation shows, including definitions, references and anyOf.
func TestGuideSchemasParse(t *testing.T) {
	commit := `{"type":"object","properties":{"subject":{"type":"string"},"body":{"type":"string"}},"required":["subject","body"],"additionalProperties":false}`
	shared := `{"$defs":{"issue":{"type":"object","properties":{"file":{"type":"string"},"kind":{"anyOf":[{"const":"bug"},{"type":"null"}]}},"required":["file","kind"],"additionalProperties":false}},"type":"object","properties":{"package":{"type":"string"},"issues":{"type":"array","items":{"$ref":"#/$defs/issue"}}},"required":["package","issues"],"additionalProperties":false}`
	for _, document := range []string{review, yesNo, commit, shared} {
		if _, err := Parse([]byte(document)); err != nil {
			t.Errorf("%v\n%s", err, document)
		}
	}
}

// TestRefusedKeywords protects the subset: every keyword outside it is refused with its path, because a provider would not enforce it.
func TestRefusedKeywords(t *testing.T) {
	for _, keyword := range []string{`"pattern":"x"`, `"minimum":1`, `"maximum":2`, `"minLength":1`, `"maxLength":2`, `"format":"email"`, `"default":"a"`, `"oneOf":[{"type":"string"}]`, `"allOf":[{"type":"string"}]`, `"not":{"type":"null"}`, `"minItems":1`, `"examples":["a"]`} {
		document := `{"type":"object","properties":{"name":{"type":"string",` + keyword + `}},"required":["name"],"additionalProperties":false}`
		_, err := Parse([]byte(document))
		name := strings.Trim(strings.SplitN(keyword, ":", 2)[0], `"`)
		if err == nil || !strings.Contains(err.Error(), `unsupported keyword "`+name+`" at .properties.name`) {
			t.Errorf("%s: %v", keyword, err)
		}
	}
	for _, document := range []string{
		`{"type":"object","definitions":{},"additionalProperties":false}`,
	} {
		if _, err := Parse([]byte(document)); err == nil || !strings.Contains(err.Error(), "unsupported keyword") {
			t.Errorf("%s: %v", document, err)
		}
	}
}

// TestStrictShape protects the strict shape rules at nested paths, with the fix in the message, and the other structural refusals.
func TestStrictShape(t *testing.T) {
	for _, testCase := range []struct{ document, message string }{
		{strings.Replace(review, `"required": ["file", "line", "severity", "message"],
        "additionalProperties": false`, `"required": ["file", "line", "severity", "message"]`, 1), `add "additionalProperties": false at .properties.findings.items`},
		{strings.Replace(review, `"required": ["file", "line", "severity", "message"]`, `"required": ["file", "severity", "message"]`, 1), `add "line" to "required" at .properties.findings.items`},
		{`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`, `add "additionalProperties": false at the root`},
		{`{"type":"object","properties":{},"required":[],"additionalProperties":true}`, `"additionalProperties" must be false at the root`},
		{`{"type":"object","properties":{"a":{"type":"string"}},"required":["a","b"],"additionalProperties":false}`, `"required" names "b"`},
		{`{"type":"array","items":{"type":"string"}}`, `root of the schema must be "type": "object"`},
		{`{"type":"object","properties":{"a":{"type":"array"}},"required":["a"],"additionalProperties":false}`, `add "items" at .properties.a`},
		{`{"type":"object","properties":{"a":{}},"required":["a"],"additionalProperties":false}`, `add "type" at .properties.a`},
		{`{"type":"object","properties":{"a":{"type":"date"}},"required":["a"],"additionalProperties":false}`, `"type" must be one of`},
		{`{"type":"object","properties":{"a":{"enum":[{"x":1}]}},"required":["a"],"additionalProperties":false}`, `"enum" values must be`},
		{`{"type":"object","properties":{"a":{"$ref":"#/$defs/missing"}},"required":["a"],"additionalProperties":false}`, `missing definition "missing"`},
		{`{"$defs":{"node":{"type":"object","properties":{"next":{"anyOf":[{"$ref":"#/$defs/node"},{"type":"null"}]}},"required":["next"],"additionalProperties":false}},"type":"object","properties":{"head":{"$ref":"#/$defs/node"}},"required":["head"],"additionalProperties":false}`, `recursive schemas are not supported`},
		{`{"type":"object","properties":{"a":{"$ref":"#/$defs/x","type":"string"}},"required":["a"],"additionalProperties":false,"$defs":{"x":{"type":"string"}}}`, `"$ref" cannot be combined with "type"`},
		{`{"type":"object","properties":{"a":{"type":"object","$defs":{},"additionalProperties":false}},"required":["a"],"additionalProperties":false}`, `only allowed at the root`},
		{`{"type":"object"} trailing`, `not valid JSON`},
		{`[1]`, `must be a JSON object`},
	} {
		if _, err := Parse([]byte(testCase.document)); err == nil || !strings.Contains(err.Error(), testCase.message) {
			t.Errorf("want %q, got %v", testCase.message, err)
		}
	}
}

// TestCanonical protects the canonical rendering: whitespace and key order do not change the bytes, and numbers keep their spelling.
func TestCanonical(t *testing.T) {
	first, err := Parse([]byte(`{ "type": "object", "additionalProperties": false, "properties": {"n": {"enum": [1.50, 2]}}, "required": ["n"] }`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := Parse([]byte(`{"required":["n"],"properties":{"n":{"enum":[1.50,2]}},"additionalProperties":false,"type":"object"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"additionalProperties":false,"properties":{"n":{"enum":[1.50,2]}},"required":["n"],"type":"object"}`
	if string(first.Canonical()) != want || string(second.Canonical()) != want {
		t.Fatalf("%s\n%s", first.Canonical(), second.Canonical())
	}
}

// TestAnswer protects validation of answers: valid values come back compact with their member order, and each kind of mismatch names its path in the answer.
func TestAnswer(t *testing.T) {
	parsed, err := Parse([]byte(review))
	if err != nil {
		t.Fatal(err)
	}
	valid := "{\n  \"findings\": [{\"file\": \"a.go\", \"line\": 3.0, \"severity\": \"high\", \"message\": \"é\"}],\n  \"blocking\": true\n}"
	for _, text := range []string{valid, "```json\n" + valid + "\n```", "  " + valid + "\n"} {
		compact, err := parsed.Answer(text)
		if err != nil || string(compact) != `{"findings":[{"file":"a.go","line":3.0,"severity":"high","message":"é"}],"blocking":true}` {
			t.Errorf("%q: %s %v", text, compact, err)
		}
	}
	for _, testCase := range []struct{ text, message string }{
		{`Sure! {"blocking":true,"findings":[]}`, "not one JSON value"},
		{`{"blocking":true,"findings":[]} and more`, "not one JSON value"},
		{"```json\n{\"blocking\":true}\n```\nDone.", "not one JSON value"},
		{`{"blocking":"yes","findings":[]}`, ".blocking: expected boolean, got string"},
		{`{"findings":[]}`, `the answer: missing required member "blocking"`},
		{`{"blocking":false,"findings":[],"extra":1}`, `the answer: a member that the schema does not list is not allowed`},
		{`{"blocking":false,"findings":[{"file":"a","line":1.5,"severity":"high","message":"m"}]}`, ".findings[0].line: expected integer or null, got number"},
		{`{"blocking":false,"findings":[{"file":"a","line":null,"severity":"urgent","message":"m"}]}`, `.findings[0].severity: the value is not one of the 3 allowed values`},
		{`[]`, "the answer: expected object, got array"},
	} {
		if _, err := parsed.Answer(testCase.text); err == nil || !strings.Contains(err.Error(), testCase.message) {
			t.Errorf("want %q, got %v", testCase.message, err)
		}
	}
	shared, err := Parse([]byte(`{"$defs":{"kind":{"anyOf":[{"const":"bug"},{"type":"null"}]}},"type":"object","properties":{"kind":{"$ref":"#/$defs/kind"}},"required":["kind"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Answer(`{"kind":null}`); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Answer(`{"kind":"feature"}`); err == nil || !strings.Contains(err.Error(), ".kind: matches none of the anyOf choices") {
		t.Fatal(err)
	}
}
