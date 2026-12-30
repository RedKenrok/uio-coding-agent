package prompt

import (
	"slices"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
)

// TestToolSchemaFreezesItsListLimit protects that the schema declares the list limit it was frozen with, and that a frozen schema stays supported for its own limit, also with the wording of an earlier release, while other contracts are refused.
func TestToolSchemaFreezesItsListLimit(t *testing.T) {
	schema := ToolSchema(3, false)
	if names := ToolNames(schema); !slices.Equal(names, []string{"bash"}) {
		t.Fatal(schema, names)
	}
	if !strings.Contains(schema, `"maxItems":3`) || !strings.Contains(schema, "Up to 3 commands") || !strings.Contains(schema, "&&") {
		t.Fatal(schema)
	}
	if err := CheckTools(buildinfo.ToolSchema, schema); err != nil {
		t.Fatal(err)
	}
	if err := CheckTools(buildinfo.ToolSchema, strings.Replace(schema, "300 seconds", "60 seconds", 1)); err != nil {
		t.Fatal("a conversation with an earlier description lost its tools", err)
	}
	for _, frozen := range []string{strings.Replace(schema, `"minItems":1`, `"minItems":2`, 1), `[{"name":"bash","parameters":{"type":"object","properties":{"command":{"type":"string"}}}}]`, "[]"} {
		if CheckTools(buildinfo.ToolSchema, frozen) == nil {
			t.Fatal("unsupported contract accepted", frozen)
		}
	}
	if CheckTools(buildinfo.ToolSchema-1, schema) == nil {
		t.Fatal("other schema version accepted")
	}
}

// TestToolSchemaDeclaresSession protects the declaration of bash_session: it stands behind that of bash, whose bytes stay the same, so conversations with and without it both run tools. A declaration with other parameters is refused.
func TestToolSchemaDeclaresSession(t *testing.T) {
	without, with := ToolSchema(3, false), ToolSchema(3, true)
	if names := ToolNames(with); !slices.Equal(names, []string{"bash", "bash_session"}) || !strings.HasPrefix(with, strings.TrimSuffix(without, "]")+",") {
		t.Fatal(with, names)
	}
	if err := CheckTools(buildinfo.ToolSchema, with); err != nil {
		t.Fatal(err)
	}
	if CheckTools(buildinfo.ToolSchema, strings.Replace(with, `"script":{"type":"string"}`, `"script":{"type":"array"}`, 1)) == nil {
		t.Fatal("an altered declaration was accepted")
	}
}

// TestToolSchemaVersion2IsRefused protects against a conversation frozen before the verbatim argument existed being accepted, so a model never sends that argument to a declaration that lacks it, or omits it from one that requires it.
func TestToolSchemaVersion2IsRefused(t *testing.T) {
	schema := ToolSchema(8, false)
	if !strings.Contains(schema, `"verbatim":{"type":["boolean","null"]}`) || !strings.Contains(schema, `"required":["commands","timeout_seconds","verbatim"]`) || !strings.Contains(schema, "verbatim: true returns") {
		t.Fatal(schema)
	}
	version2 := strings.Replace(strings.Replace(schema, `,"verbatim":{"type":["boolean","null"]}`, "", 1), `,"verbatim"]`, "]", 1)
	if CheckTools(2, version2) == nil || CheckTools(buildinfo.ToolSchema, version2) == nil {
		t.Fatal("version 2 contract accepted")
	}
}
