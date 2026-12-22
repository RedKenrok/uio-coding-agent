package models

import (
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// TestEmbeddedRecordsDecode protects the records file that ships in the binary: it decodes without unknown keys, and every record passes the same checks as a record from a settings file, against the built-in providers.
func TestEmbeddedRecordsDecode(t *testing.T) {
	records := embeddedRecords()
	if len(records) == 0 {
		t.Fatal("no embedded records")
	}
	if err := validateRecords(config.Defaults(), records); err != nil {
		t.Fatal(err)
	}
}

// Each call to embeddedRecords must return records that share no pointers or slices with earlier calls or with sibling records. A caller that edits a record, such as a settings override applying a price, would otherwise change the built-in defaults for every later lookup in the same process.
func TestDefaultRecordsShareNothing(t *testing.T) {
	records := embeddedRecords()
	*records["openai/gpt-6-sol"].InputPrice = 99
	records["openai/gpt-6-sol"].Efforts[0] = "changed"
	for _, name := range []string{"openrouter/openai/gpt-6-sol", "chatgpt/gpt-6-sol"} {
		record := embeddedRecords()[name]
		if record.Efforts[0] != "none" || record.InputPrice != nil && *record.InputPrice != 2 {
			t.Fatal(name, record)
		}
	}
	if record := records["openrouter/openai/gpt-6-sol"]; *record.InputPrice != 2 || record.Efforts[0] != "none" {
		t.Fatal("records of one embeddedRecords call share storage", record)
	}
}

// A local endpoint whose requests carry no effort field cannot take a record that lists efforts, because the effort could never reach the model.
func TestExplicitEffortsNeedAnEffortField(t *testing.T) {
	directory := t.TempDir()
	user := filepath.Join(directory, "user.toml")
	writeConfig(t, user, "[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'http://127.0.0.1:8080/v1'\nmodel_listing = 'disabled'\n[providers.local.chat]\neffort_parameter = 'disabled'\n[models.\"local/namespace/model:tag\"]\ncontext_window = 8192\nmax_output_tokens = 2048\nefforts = []\n")
	if _, err := loadPaths(user, ""); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(directory, "project.toml")
	writeConfig(t, project, "[models.\"local/namespace/model:tag\"]\nefforts = ['low']\n")
	if _, err := loadPaths(user, project); err == nil {
		t.Fatal("allowed explicit effort with disabled wire field")
	}
}

// A settings file that asserts one field of an embedded model keeps every other field of the embedded record.
func TestConfiguredFieldOverlaysEmbeddedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "[models.\"openai/gpt-6-sol\"]\nmax_output_tokens = 64000\n")
	catalog, err := loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if record := catalog.Models["openai/gpt-6-sol"]; record.Output != 64000 || record.InputPrice == nil || record.Context != 1050000 || len(record.Efforts) != 6 {
		t.Fatal(record)
	}
	if origin := catalog.EffectiveOrigin([]string{"models", "openai/gpt-6-sol", "max_output_tokens"}); origin.Kind != "user_config" {
		t.Fatal(origin)
	}
}
