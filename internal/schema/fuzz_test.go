package schema

import (
	"strconv"
	"strings"
	"testing"
)

// FuzzParseAndAnswer feeds random schemas and answers to Parse and the validator. Neither may panic, whatever the input.
func FuzzParseAndAnswer(f *testing.F) {
	f.Add(review, `{"findings":[],"blocking":true}`)
	f.Add(`{"type":"object","properties":{"x":{"type":"integer","const":9007199254740992}},"required":["x"],"additionalProperties":false}`, `{"x":9007199254740993}`)
	f.Add(`{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":false}`, `{"x":1e-500}`)
	f.Add(`{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":false}`, `{"x":"wrong","x":2}`)
	f.Add(`{"$schema":"s","title":"t","type":"object","additionalProperties":false}`, `{}`)
	f.Add(`{"type":"object","type":"object","additionalProperties":false}`, `[[[[[]]]]]`)
	f.Fuzz(func(t *testing.T, document, answer string) {
		parsed, err := Parse([]byte(document))
		if err != nil {
			return
		}
		_, _ = parsed.Answer(answer)
	})
}

// FuzzRespelling checks that writing an integer another way never changes whether it matches a const, and that one more never matches.
func FuzzRespelling(f *testing.F) {
	f.Add("7", uint8(0))
	f.Add("9007199254740993", uint8(3))
	f.Add("123456789012345678901234567890", uint8(40))
	f.Fuzz(func(t *testing.T, digits string, shift uint8) {
		digits = strings.TrimLeft(strings.Map(func(character rune) rune {
			if character >= '0' && character <= '9' {
				return character
			}
			return -1
		}, digits), "0")
		if digits == "" || len(digits) > 200 {
			return
		}
		constant := numberSchema(t, `"type":"integer","const":`+digits)
		zeros := strings.Repeat("0", int(shift))
		for _, spelling := range []string{digits, digits + "." + zeros + "0", digits + zeros + "e-" + strconv.Itoa(int(shift)), digits + "E+0", "-0." + digits + "e0"} {
			_, err := constant.Answer(`{"x":` + spelling + `}`)
			want := !strings.HasPrefix(spelling, "-")
			if (err == nil) != want {
				t.Fatalf("%s as %s: matched %v, want %v (%v)", digits, spelling, err == nil, want, err)
			}
		}
		if _, err := constant.Answer(`{"x":` + addOne(digits) + `}`); err == nil {
			t.Fatalf("%s must not match %s", addOne(digits), digits)
		}
	})
}

// FuzzMemberOrder checks that the order of object members in an answer never changes whether it matches.
func FuzzMemberOrder(f *testing.F) {
	f.Add("a", int64(1), true)
	f.Add("", int64(-5), false)
	parsed, err := Parse([]byte(`{"type":"object","properties":{"name":{"type":"string"},"count":{"type":"integer"},"done":{"type":"boolean"}},"required":["name","count","done"],"additionalProperties":false}`))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, name string, count int64, done bool) {
		quoted := strings.ReplaceAll(strings.ReplaceAll(name, "\\", "\\\\"), "\"", "\\\"")
		members := []string{`"name":"` + quoted + `"`, `"count":` + strconv.FormatInt(count, 10), `"done":` + map[bool]string{true: "true", false: "false"}[done]}
		_, first := parsed.Answer("{" + members[0] + "," + members[1] + "," + members[2] + "}")
		_, second := parsed.Answer("{" + members[2] + "," + members[0] + "," + members[1] + "}")
		if (first == nil) != (second == nil) {
			t.Fatalf("the order changed the outcome: %v %v", first, second)
		}
	})
}
