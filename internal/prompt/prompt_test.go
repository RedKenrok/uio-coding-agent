package prompt

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
)

// TestToolSchemaFreezesItsListLimit protects that the schema declares the list limit it was frozen with, and that a frozen schema stays supported for its own limit while other contracts are refused.
func TestToolSchemaFreezesItsListLimit(t *testing.T) {
	schema := ToolSchema(3)
	var tools []map[string]any
	if err := json.Unmarshal([]byte(schema), &tools); err != nil || len(tools) != 1 {
		t.Fatal(schema, err)
	}
	if !strings.Contains(schema, `"maxItems":3`) || !strings.Contains(schema, "Up to 3 commands") || !strings.Contains(schema, "&&") {
		t.Fatal(schema)
	}
	if err := CheckTools(buildinfo.ToolSchema, schema); err != nil {
		t.Fatal(err)
	}
	for _, frozen := range []string{strings.Replace(schema, `"maxItems":3`, `"maxItems":4`, 1), `[{"name":"bash","parameters":{"type":"object","properties":{"command":{"type":"string"}}}}]`, "[]"} {
		if CheckTools(buildinfo.ToolSchema, frozen) == nil {
			t.Fatal("unsupported contract accepted", frozen)
		}
	}
	if CheckTools(buildinfo.ToolSchema-1, schema) == nil {
		t.Fatal("other schema version accepted")
	}
}

// TestToolSchemaVersion2IsRefused protects against a conversation frozen before the verbatim argument existed being accepted, so a model never sends that argument to a declaration that lacks it, or omits it from one that requires it.
func TestToolSchemaVersion2IsRefused(t *testing.T) {
	schema := ToolSchema(8)
	if !strings.Contains(schema, `"verbatim":{"type":["boolean","null"]}`) || !strings.Contains(schema, `"required":["commands","timeout_seconds","verbatim"]`) || !strings.Contains(schema, "verbatim: true returns") {
		t.Fatal(schema)
	}
	version2 := strings.Replace(strings.Replace(schema, `,"verbatim":{"type":["boolean","null"]}`, "", 1), `,"verbatim"]`, "]", 1)
	if CheckTools(2, version2) == nil || CheckTools(buildinfo.ToolSchema, version2) == nil {
		t.Fatal("version 2 contract accepted")
	}
}
