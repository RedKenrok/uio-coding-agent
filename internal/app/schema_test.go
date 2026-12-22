package app

import (
	"strings"
	"testing"
)

// TestInlineSchemaSize checks that an inline schema has the same size limit as a schema file, with the same message. The command line of an end-to-end test cannot carry one this large.
func TestInlineSchemaSize(t *testing.T) {
	document := `{"type":"object","additionalProperties":false` + strings.Repeat(" ", maxSchemaBytes) + "}"
	if _, err := loadSchema(document); err == nil || !strings.Contains(err.Error(), "larger than 1 MiB") {
		t.Fatal(err)
	}
}
