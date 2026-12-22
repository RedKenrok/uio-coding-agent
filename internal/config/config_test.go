package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRetentionConfiguration protects the default retention periods, the refusal of negative or absurdly large values, and that zero is accepted to disable an age or delay.
func TestRetentionConfiguration(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", directory)
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil || loaded.Retention != (Retention{30, 7, 24}) {
		t.Fatal(loaded.Retention, err)
	}
	for _, value := range []string{"inactive_days = -1", "deleted_days = -1", "inactive_days = 365001"} {
		if err = os.WriteFile(path, []byte("[retention]\n"+value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = Load(); err == nil {
			t.Fatal("accepted invalid retention", value)
		}
	}
	if err = os.WriteFile(path, []byte("[retention]\ninactive_days = 0\ndeleted_days = 2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err = Load()
	if err != nil || loaded.Retention != (Retention{0, 2, 24}) {
		t.Fatal(loaded.Retention, err)
	}
}

// TestRenamedKeysKeepWorking protects settings files written for an older uio: a renamed key sets its new key with a warning, the command line accepts the old name too, and a renamed key whose unit changed is ignored with a warning instead of being read in the wrong unit.
func TestRenamedKeysKeepWorking(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", directory)
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("[retention]\nunnamed_days = 3\n[limits]\ntool_output_model_bytes = 9000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Retention.InactiveDays != 3 || loaded.Tools.OutputTokens != Defaults().Tools.OutputTokens {
		t.Fatal(loaded.Retention, loaded.Tools.OutputTokens)
	}
	warnings := strings.Join(loaded.Warnings, "\n")
	for _, want := range []string{"\"retention.unnamed_days\" is now called \"retention.inactive_days\"", "\"limits.tool_output_model_bytes\" was replaced by \"tools.output_tokens\""} {
		if !strings.Contains(warnings, want) {
			t.Errorf("missing warning %s in:\n%s", want, warnings)
		}
	}
	if parts, err := ParseKey("retention.unnamed_days"); err != nil || Key(parts) != "retention.inactive_days" {
		t.Fatal(parts, err)
	}
}
