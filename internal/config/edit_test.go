package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// edit applies one change through Edit and fails the test when Edit refuses it.
func edit(t *testing.T, path, key string, literal *string) {
	t.Helper()
	if err := Edit(path, key, literal, nil); err != nil {
		t.Fatal(key, err)
	}
}

// text makes the optional literal argument that Edit takes.
func text(literal string) *string { return &literal }

// TestEditSetKeepsOtherSettingsAndComments protects the rule that an edit changes only the lines of the keys it sets: every other setting, comment and the order of the file stay, a new key goes at the end of its table, and a changed value keeps its trailing comment.
func TestEditSetKeepsOtherSettingsAndComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "# leave this comment\n\"model\" = '''openai/gpt-6.1-sol''' # keep\nmax_steps = 42\n[tools]\nenabled = false # hand maintained\n[subagents]\nmodel = \"\"\"openai/gpt-6-sol\"\"\"\n[limits]\ntimeout_seconds = 120\n")
	edit(t, path, "effort", text("'high'"))
	edit(t, path, "subagents.effort", text("'low'"))
	edit(t, path, "limits.max_steps", text("43"))
	loaded, err := LoadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Model != "openai/gpt-6.1-sol" || loaded.Effort != "high" || loaded.Limits.MaxSteps != 43 || loaded.Tools.Enabled || loaded.Subagents.Model != "openai/gpt-6-sol" || loaded.Subagents.Effort != "low" || loaded.Limits.RunTimeout != 120 {
		t.Fatalf("settings lost: %+v", loaded.Settings)
	}
	edit(t, path, "tools.enabled", text("true"))
	content, _ := os.ReadFile(path)
	want := "# leave this comment\n\"model\" = '''openai/gpt-6.1-sol''' # keep\nmax_steps = 42\neffort = 'high'\n[tools]\nenabled = true # hand maintained\n[subagents]\nmodel = \"\"\"openai/gpt-6-sol\"\"\"\neffort = 'low'\n[limits]\ntimeout_seconds = 120\nmax_steps = 43\n"
	if string(content) != want {
		t.Fatalf("the edit changed more than its keys:\n%s", content)
	}
}

// TestEditWithoutChangeWritesNothing protects the trust given to a settings file: setting the value a key already has, or removing a key the file does not hold, leaves the file's bytes alone and creates no file, and with a lock folder no lock file appears beside the settings file.
func TestEditWithoutChangeWritesNothing(t *testing.T) {
	folder := t.TempDir()
	path := filepath.Join(folder, ".agents", "uio.toml")
	locks := filepath.Join(t.TempDir(), "data")
	if changed, err := EditMany(path, locks, []Change{{Key: "effort"}}, nil); err != nil || changed {
		t.Fatal(changed, err)
	}
	if _, err := os.Stat(filepath.Join(folder, ".agents")); !os.IsNotExist(err) {
		t.Fatal("removing a key from an absent file created a folder", err)
	}
	if changed, err := EditMany(path, locks, []Change{{Key: "effort", Literal: text("'high'")}}, nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	writeConfig(t, path, "# chosen by hand\neffort = \"high\"\n")
	before, _ := os.ReadFile(path)
	if changed, err := EditMany(path, locks, []Change{{Key: "effort", Literal: text("'high'")}}, nil); err != nil || changed {
		t.Fatal(changed, err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("an unchanged value rewrote the file:\n%s", after)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("the settings folder holds more than the settings file: %v", entries)
	}
}

// TestEditUnsetLeavesOtherKeysOfEveryTableShape protects removing and replacing one key whichever TOML table shape the file uses (inline, header or dotted), without touching the sibling keys.
func TestEditUnsetLeavesOtherKeysOfEveryTableShape(t *testing.T) {
	for _, body := range []string{
		"tools = { enabled = false, executable_hints = ['git'] }\n",
		"[tools]\nenabled = false\nexecutable_hints = [\n 'git',\n]\n",
		"tools.enabled = false\ntools.executable_hints = ['git']\n",
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		writeConfig(t, path, body)
		edit(t, path, "tools.executable_hints", text("['go','rg']"))
		loaded, err := LoadPaths(path, "")
		if err != nil || !reflect.DeepEqual(loaded.Tools.ExecutableHints, []string{"go", "rg"}) || loaded.Tools.Enabled {
			t.Fatal(body, loaded.Tools, err)
		}
		edit(t, path, "tools.executable_hints", nil)
		loaded, err = LoadPaths(path, "")
		if err != nil || loaded.Tools.ExecutableHints != nil || loaded.Tools.Enabled {
			t.Fatal(body, loaded.Tools, err)
		}
		// Removing a key that is already absent changes nothing and succeeds.
		before, _ := os.ReadFile(path)
		edit(t, path, "tools.executable_hints", nil)
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Fatal(string(before), string(after))
		}
	}
}

// TestEditNestedTablesAndProviderMaps protects editing keys inside provider and model tables, removing empty tables after the last key leaves, and refusing an edit that would leave a record invalid without touching the file.
func TestEditNestedTablesAndProviderMaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'http://localhost:11434/v1'\napi_key_env = ''\n[models.\"local/qwen3-coder\"]\ncontext_window = 131072\nmax_output_tokens = 16384\n")
	edit(t, path, "providers.local.chat.output_token_field", text("'max_completion_tokens'"))
	edit(t, path, "providers.local.replay_fields", text("['reasoning_details']"))
	edit(t, path, `models."local/qwen3-coder".efforts`, text("['low', 'high']"))
	edit(t, path, `models."local/qwen3-coder".effort_map`, text("{low = 'l', high = 'h'}"))
	edit(t, path, `models."openai/gpt-6-sol".max_output_tokens`, text("64000"))
	loaded, err := LoadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	local := loaded.Providers["local"]
	if local.Chat.OutputTokenField != "max_completion_tokens" || len(local.ReplayFields) != 1 || local.URL != "http://localhost:11434/v1" {
		t.Fatal(local)
	}
	if record := loaded.Models["local/qwen3-coder"]; record.Context != 131072 || record.EffortMap["high"] != "h" || len(record.Efforts) != 2 {
		t.Fatal(record)
	}
	if record := loaded.Models["openai/gpt-6-sol"]; record.Output != 64000 {
		t.Fatal("a configured field of an embedded model was lost", record)
	}

	// Removing the last key of a table removes the table, so no empty record is left behind.
	edit(t, path, "providers.local.chat.output_token_field", nil)
	edit(t, path, `models."local/qwen3-coder".effort_map`, nil)
	edit(t, path, `models."openai/gpt-6-sol".max_output_tokens`, nil)
	content, _ := os.ReadFile(path)
	for _, gone := range []string{"[providers.local.chat]", "effort_map", "gpt-6-sol"} {
		if strings.Contains(string(content), gone) {
			t.Fatalf("%s remains:\n%s", gone, content)
		}
	}
	loaded, err = LoadPaths(path, "")
	if err != nil || loaded.Providers["local"].Chat.OutputField() != "max_tokens" || loaded.Models["local/qwen3-coder"].EffortMap != nil || loaded.Models["openai/gpt-6-sol"].Output != 0 {
		t.Fatal(loaded.Providers["local"], loaded.Models["local/qwen3-coder"], err)
	}

	// A change that leaves the record invalid is refused and the file is kept.
	if err = Edit(path, "providers.local.protocol", nil, nil); err == nil {
		t.Fatal("accepted a provider without a protocol")
	}
	if after, _ := os.ReadFile(path); string(after) != string(content) {
		t.Fatal("refused edit changed the file")
	}
}
