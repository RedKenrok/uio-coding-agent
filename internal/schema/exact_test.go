package schema

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// numberSchema builds a schema whose one member x has the given rules.
func numberSchema(t *testing.T, rules string) *Schema {
	t.Helper()
	parsed, err := Parse([]byte(`{"type":"object","properties":{"x":{` + rules + `}},"required":["x"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// TestExactNumbers checks that integer and const decisions use the exact decimal value, so the printed digits are the digits that were checked.
func TestExactNumbers(t *testing.T) {
	integer := numberSchema(t, `"type":"integer"`)
	constant := numberSchema(t, `"type":"integer","const":9007199254740992`)
	for _, testCase := range []struct {
		value  string
		schema *Schema
		accept bool
	}{
		{"2.0", integer, true},
		{"1.5", integer, false},
		{"1.00000000000000001", integer, false},
		{"9007199254740992.5", integer, false},
		{"1e-500", integer, false},
		{"1e400", integer, true},
		{"-0.0e-7", integer, true},
		{"1e99999999999999999999", integer, true},
		{"9007199254740992", constant, true},
		{"9007199254740992.000", constant, true},
		{"90071992547409920e-1", constant, true},
		{"9007199254740993", constant, false},
	} {
		output, err := testCase.schema.Answer(`{"x":` + testCase.value + `}`)
		if (err == nil) != testCase.accept {
			t.Errorf("%s: accepted %v, want %v (%v)", testCase.value, err == nil, testCase.accept, err)
		}
		if err == nil && string(output) != `{"x":`+testCase.value+`}` {
			t.Errorf("%s: the output must keep the digits: %s", testCase.value, output)
		}
	}
}

// TestRespellingKeepsResult checks the property behind the exact comparison: another spelling of a number never changes the result, and adding one to an integer always breaks a matching const.
func TestRespellingKeepsResult(t *testing.T) {
	for _, digits := range []string{"0", "7", "120", "9007199254740993", "123456789012345678901234567890"} {
		constant := numberSchema(t, `"type":"integer","const":`+digits)
		for _, spelling := range []string{digits, digits + ".0", digits + "0e-1", digits + "00e-2", digits + "e0", digits + ".000E+0"} {
			if strings.HasPrefix(spelling, "00") {
				// JSON forbids a leading zero before another digit, so the decoder refuses this spelling before the schema sees it.
				continue
			}
			if _, err := constant.Answer(`{"x":` + spelling + `}`); err != nil {
				t.Errorf("%s as %s: %v", digits, spelling, err)
			}
		}
		plusOne := addOne(digits)
		if _, err := constant.Answer(`{"x":` + plusOne + `}`); err == nil {
			t.Errorf("%s must not match %s", plusOne, digits)
		}
	}
}

// addOne adds one to a decimal integer written as digits, without converting it to a machine number.
func addOne(digits string) string {
	bytes := []byte(digits)
	for index := len(bytes) - 1; index >= 0; index-- {
		if bytes[index] != '9' {
			bytes[index]++
			return string(bytes)
		}
		bytes[index] = '0'
	}
	return "1" + string(bytes)
}

// TestDuplicateMembers checks that a member named twice fails in schemas and answers, also when one name is escaped or the object is nested, while valid answers keep their bytes.
func TestDuplicateMembers(t *testing.T) {
	parsed := numberSchema(t, `"type":"integer"`)
	for _, answer := range []string{`{"x":"wrong","x":2}`, `{"x":2,"\u0078":2}`} {
		_, err := parsed.Answer(answer)
		var mismatch *MismatchError
		if !errors.As(err, &mismatch) || mismatch.Rule != "duplicate member" {
			t.Errorf("%s: %v", answer, err)
		}
	}
	nested, err := Parse([]byte(`{"type":"object","properties":{"o":{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}},"required":["o"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nested.Answer(`{"o":{"a":"1","a":"2"}}`); err == nil {
		t.Error("a nested duplicate must fail")
	}
	if output, err := nested.Answer(`{ "o" : { "a" : "1" } }`); err != nil || string(output) != `{"o":{"a":"1"}}` {
		t.Errorf("%s %v", output, err)
	}
	if _, err := Parse([]byte(`{"type":"object","type":"object","additionalProperties":false}`)); err == nil || !strings.Contains(err.Error(), `names the member "type" twice`) {
		t.Errorf("a schema with two type keys must be refused: %v", err)
	}
}

// TestDiagnosticsLeaveOutValues checks that the public message names the location but never a rejected value, an unexpected member name or the list of choices, while the model's correction keeps them.
func TestDiagnosticsLeaveOutValues(t *testing.T) {
	choices := make([]string, 40)
	for index := range choices {
		choices[index] = `"choice-` + strings.Repeat("c", index) + `"`
	}
	parsed, err := Parse([]byte(`{"type":"object","properties":{"o":{"type":"object","properties":{"kind":{"enum":[` + strings.Join(choices, ",") + `]},"tag":{"const":"fixed"}},"required":["kind","tag"],"additionalProperties":false}},"required":["o"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, answer := range []string{
		`{"o":{"kind":"MARKER-secret","tag":"fixed"}}`,
		`{"o":{"kind":"choice-","tag":"MARKER-secret"}}`,
		`{"o":{"kind":"choice-","tag":"fixed","MARKER-secret":1}}`,
	} {
		_, err := parsed.Answer(answer)
		var mismatch *MismatchError
		if !errors.As(err, &mismatch) {
			t.Fatalf("%s: %v", answer, err)
		}
		if strings.Contains(err.Error(), "MARKER") || strings.Contains(err.Error(), "choice-ccc") || !strings.Contains(err.Error(), ".o") {
			t.Errorf("the public message must name the location only: %s", err)
		}
		if !strings.Contains(mismatch.Detail(), "MARKER") {
			t.Errorf("the correction must name the problem: %s", mismatch.Detail())
		}
	}
}

// TestAnnotations checks that $schema, $id, title and $comment are accepted wherever a schema object stands, change nothing about validation, and never reach a provider, while a property named after one stays.
func TestAnnotations(t *testing.T) {
	plain := `{"type":"object","properties":{"title":{"type":"string"},"list":{"type":"array","items":{"type":"integer"}}},"required":["title","list"],"additionalProperties":false}`
	annotated := `{"$schema":"https://json-schema.org/draft/2020-12/schema","$id":"https://example.test/a","title":"Root","$comment":"c","type":"object","properties":{"title":{"title":"T","type":"string"},"list":{"$comment":"c","type":"array","items":{"title":"I","type":"integer"}}},"required":["title","list"],"additionalProperties":false}`
	first, err := Parse([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	second, err := Parse([]byte(annotated))
	if err != nil {
		t.Fatal(err)
	}
	if string(first.Canonical()) != string(second.Canonical()) {
		t.Fatalf("the provider schema must hold no annotations:\n%s\n%s", first.Canonical(), second.Canonical())
	}
	var decoded map[string]any
	if err := json.Unmarshal(second.Canonical(), &decoded); err != nil || decoded["properties"].(map[string]any)["title"] == nil {
		t.Fatalf("a property named title must stay: %s", second.Canonical())
	}
	for _, answer := range []string{`{"title":"a","list":[1]}`, `{"title":"a","list":[1.5]}`, `{"title":1,"list":[]}`} {
		_, firstErr := first.Answer(answer)
		_, secondErr := second.Answer(answer)
		if (firstErr == nil) != (secondErr == nil) {
			t.Errorf("%s: %v %v", answer, firstErr, secondErr)
		}
	}
	if _, err := Parse([]byte(`{"type":"object","title":1,"additionalProperties":false}`)); err == nil {
		t.Error("an annotation must be a string")
	}
	if _, err := Parse([]byte(`{"type":"object","properties":{"a":{"type":"string","pattern":"x","title":"A"}},"required":["a"],"additionalProperties":false}`)); err == nil {
		t.Error("pattern must still be refused")
	}
}
