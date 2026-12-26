package core

import (
	"strings"
	"testing"
)

// TestStartValueArgument protects how a start value is shown: as the user typed the flag, with quotes where a shell needs them, whole numbers also after they were stored as JSON, long values shortened and secrets hidden.
func TestStartValueArgument(t *testing.T) {
	for _, testCase := range []struct {
		value StartValue
		want  string
	}{
		{StartValue{"tools.enabled", false, "--tools"}, "--tools=off"},
		{StartValue{"tools.enabled", true, "--tools"}, "--tools=on"},
		{StartValue{"sandbox.network", "proxy", "--network"}, "--network"},
		{StartValue{"sandbox.network", "off", "--network"}, "--network=off"},
		{StartValue{"limits.max_tokens", 25000000.0, "--max-tokens"}, "--max-tokens 25000000"},
		{StartValue{"tools.output_tokens", int64(4000), "--set"}, "--set tools.output_tokens=4000"},
		{StartValue{"checks.commands", []any{"go test ./...", "go vet"}, "--set"}, "--set checks.commands='go test ./...,go vet'"},
		{StartValue{"checks.commands", []any{}, "--set"}, "--set checks.commands="},
		{StartValue{`models."local/a".effort_map`, map[string]any{"low": "low"}, "--set"}, `--set 'models."local/a".effort_map={"low":"low"}'`},
		{StartValue{"hooks.after_run", []any{"API_TOKEN=private-value notify"}, "--set"}, "--set hooks.after_run='API_TOKEN=[redacted] notify'"},
	} {
		if got := testCase.value.Argument(); got != testCase.want {
			t.Errorf("%s, want %s", got, testCase.want)
		}
	}
	long := StartValue{"checks.commands", []any{strings.Repeat("a", 200)}, "--set"}.Argument()
	if len(long) > 100 || !strings.Contains(long, "...") {
		t.Fatal(long)
	}
}

// TestRedactedStartValues protects the JSON form: text inside lists and maps is redacted, the stored values stay as they are, and no values give an empty list.
func TestRedactedStartValues(t *testing.T) {
	stored := []StartValue{{"hooks.after_run", []any{"password=private-value"}, "--set"}, {"models.x.effort_map", map[string]any{"low": "token=private-value"}, "--set"}, {"limits.max_steps", 5.0, "--max-steps"}}
	redacted := RedactedStartValues(stored)
	if redacted[0].Value.([]any)[0] != "password=[redacted]" || redacted[1].Value.(map[string]any)["low"] != "token=[redacted]" || redacted[2].Value != 5.0 || stored[0].Value.([]any)[0] != "password=private-value" {
		t.Fatal(redacted, stored)
	}
	if RedactedStartValues(nil) == nil {
		t.Fatal("no start values must be an empty list")
	}
}
