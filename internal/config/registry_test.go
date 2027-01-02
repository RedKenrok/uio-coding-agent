package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestSettingsTableMatchesSchema keeps the hand-written settings table in step with the TOML schema that files are decoded into.
func TestSettingsTableMatchesSchema(t *testing.T) {
	var schema []string
	var visit func(reflect.Type, []string)
	visit = func(structType reflect.Type, parts []string) {
		for i := 0; i < structType.NumField(); i++ {
			field := structType.Field(i)
			name := field.Tag.Get("toml")
			if name == "-" || len(parts) == 0 && (name == "providers" || name == "models") {
				continue
			}
			path := append(slices.Clone(parts), name)
			if field.Type.Kind() == reflect.Struct {
				visit(field.Type, path)
				continue
			}
			key := Key(path)
			schema = append(schema, key)
			entry, ok := scalar(key)
			if !ok {
				t.Errorf("%s has no row in the settings table", key)
				continue
			}
			if entry.Summary == "" {
				t.Errorf("%s has no summary", key)
			}
			if entry.Type != leafKind(field.Type) {
				t.Errorf("%s is %s in the table but %s in the schema", key, entry.Type, leafKind(field.Type))
			}
			value := reflect.ValueOf(entry.value(&Settings{}))
			if value.Type() != field.Type {
				t.Errorf("%s reads a %s, not the %s field", key, value.Type(), field.Type)
			}
		}
	}
	visit(reflect.TypeFor[Settings](), nil)
	for _, entry := range scalars {
		if !slices.Contains(schema, entry.Key) {
			t.Errorf("%s is not a schema field", entry.Key)
		}
	}
}

// TestValidationReadsTableBounds protects that validation takes its bounds and choices from the settings table: values outside them are refused and the edges are accepted.
func TestValidationReadsTableBounds(t *testing.T) {
	for _, change := range []func(*Settings){
		func(settings *Settings) { settings.Output.Theme = "blue" },
		func(settings *Settings) { settings.Output.Verbosity = "loud" },
		func(settings *Settings) { settings.Limits.MaxSteps = -1 },
		func(settings *Settings) { settings.Subagents.MaxCount = MaxLimit + 1 },
		func(settings *Settings) { settings.Limits.TokenBudget = -1 },
		func(settings *Settings) { settings.Retention.DeletedDays = maxRetentionDays + 1 },
	} {
		settings := Defaults()
		change(&settings)
		if settings.ValidateLimits() == nil {
			t.Errorf("accepted %+v", settings)
		}
	}
	settings := Defaults()
	settings.Limits.TokenBudget = 0
	if err := settings.ValidateLimits(); err != nil {
		t.Fatal(err)
	}
}

// TestRecordLeavesMatchSchema keeps the record field table in step with the provider and model record types: every field needs a row with a summary, because "uio settings get" is where a user learns the field, and every row must name a real field.
func TestRecordLeavesMatchSchema(t *testing.T) {
	for kind, recordType := range map[string]reflect.Type{"providers": reflect.TypeFor[Endpoint](), "models": reflect.TypeFor[Capability]()} {
		var fields []string
		var visit func(reflect.Type, string)
		visit = func(structType reflect.Type, prefix string) {
			for i := 0; i < structType.NumField(); i++ {
				field := structType.Field(i)
				name := field.Tag.Get("toml")
				if name == "-" {
					continue
				}
				if field.Type.Kind() == reflect.Struct {
					visit(field.Type, prefix+name+".")
					continue
				}
				fields = append(fields, prefix+name)
			}
		}
		visit(recordType, "")
		for _, field := range fields {
			if recordLeaves[kind][field].Summary == "" {
				t.Errorf("%s.NAME.%s has no summary", kind, field)
			}
		}
		for field := range recordLeaves[kind] {
			if !slices.Contains(fields, field) {
				t.Errorf("%s.NAME.%s is not a record field", kind, field)
			}
		}
	}
}

// TestRecordFieldOfMissingRecord protects describing a field before its record exists, and the suggestion for a misspelled field that keeps the record name.
func TestRecordFieldOfMissingRecord(t *testing.T) {
	entry, ok := RecordField([]string{"providers", "nowhere", "base_url"})
	if !ok || entry.Key != "providers.nowhere.base_url" || entry.Type != "string" || !strings.Contains(entry.Summary, "/v1") {
		t.Fatal(entry, ok)
	}
	if _, ok := RecordField([]string{"providers", "nowhere", "chat"}); ok {
		t.Fatal("described a table as a field")
	}
	if _, err := ParseKey("providers.nowhere.base_ur"); err == nil || !strings.Contains(err.Error(), "did you mean providers.nowhere.base_url?") {
		t.Fatal(err)
	}
	if _, err := ParseKey("limits.max_step"); err == nil || !strings.Contains(err.Error(), "did you mean limits.max_steps?") {
		t.Fatal(err)
	}
	if _, err := ParseKey("max_steps"); err == nil || !strings.Contains(err.Error(), `it is now "limits.max_steps"`) {
		t.Fatal(err)
	}
}
