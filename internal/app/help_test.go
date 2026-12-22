package app

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
)

// TestHelpTopics protects the topics: the overview lists each one, "uio help TOPIC" prints it, each stays short enough for a terminal, and "uio help json COMMAND" prints that command's fields.
func TestHelpTopics(t *testing.T) {
	for _, topic := range helpTopics {
		if !strings.Contains(overview, topic.Name) {
			t.Errorf("the overview does not list the %s topic", topic.Name)
		}
		lines := strings.Split(strings.TrimRight(topic.Text, "\n"), "\n")
		if len(lines) > 45 {
			t.Errorf("%s has %d lines; a topic should fit on one screen", topic.Name, len(lines))
		}
		for _, line := range lines {
			if utf8.RuneCountInString(line) > 80 {
				t.Errorf("%s has a line wider than 80 columns: %q", topic.Name, line)
			}
		}
		invocation, printed := helpInvocation(t, nil, topic.Name)
		if err := handleHelp(invocation); err != nil || printed() != topic.Text {
			t.Errorf("%s: %v", topic.Name, err)
		}
	}
	invocation, printed := helpInvocation(t, nil, "json")
	invocation.options.TopicDetail = "status"
	if err := handleHelp(invocation); err != nil || !strings.Contains(printed(), "last_run_usage") {
		t.Fatal(err, printed())
	}
	invocation, _ = helpInvocation(t, nil, "json")
	invocation.options.TopicDetail = "apply_patch"
	if err := handleHelp(invocation); err == nil || !strings.Contains(err.Error(), "has no JSON output") {
		t.Fatal(err)
	}
}

// TestCommandHelpNamesEveryFlag fails when a command accepts a flag that its own help text never names. The reference docs and the overview are checked elsewhere, but a user who runs "uio help COMMAND" reads only that text. The verbosity flags are shared by every command and explained once in the overview, so only the prompt help must name them. A short alias such as -c counts as naming its flag.
func TestCommandHelpNamesEveryFlag(t *testing.T) {
	for _, candidate := range commandTable {
		for _, flag := range candidate.Flags {
			if candidate.Name != "prompt" && slices.Contains(cli.Verbosity, flag) {
				continue
			}
			named := false
			for _, known := range cli.Flags {
				if known.Names[0] == flag {
					named = slices.ContainsFunc(known.Names, func(name string) bool { return strings.Contains(candidate.Help, name) })
				}
			}
			if !named {
				t.Errorf("uio help %s does not name %s", candidate.Name, flag)
			}
		}
	}
}

// TestHelpSuggestsTheNearestWord protects the suggestion for a misspelled command or topic, and the plain refusal of a word that is close to nothing.
func TestHelpSuggestsTheNearestWord(t *testing.T) {
	for word, want := range map[string]string{
		"stauts":     "did you mean status?",
		"exit-code":  "did you mean exit-codes?",
		"enviroment": "did you mean environment?",
		"zzzzzzzz":   "unknown command or topic \"zzzzzzzz\"; run \"uio help\" to list them",
	} {
		invocation, _ := helpInvocation(t, nil, word)
		if err := handleHelp(invocation); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", word, err)
		}
	}
	if _, err := parse([]string{"stauts", "now"}); err == nil || !strings.Contains(err.Error(), "did you mean uio status?") {
		t.Fatal(err)
	}
	if options, err := parse([]string{"stauts"}); err != nil || options.Prompt != "stauts" {
		t.Fatal("a one-word prompt is still sent", options, err)
	}
}

// TestNewSettingsAndModelsForms protects the grammar of multi-pair writes, settings describe, help json COMMAND and models refresh PROVIDER.
func TestNewSettingsAndModelsForms(t *testing.T) {
	options, err := parse([]string{"settings", "set", "providers.local.protocol", "openai-chat", "providers.local.base_url", "http://localhost/v1"})
	if err != nil || len(options.SettingsPairs) != 2 || options.SettingsPairs[1] != [2]string{"providers.local.base_url", "http://localhost/v1"} || options.SettingsKey != "providers.local.protocol" {
		t.Fatal(options, err)
	}
	for _, arguments := range [][]string{{"settings", "set", "a", "b", "c"}, {"settings", "get", "a", "b"}, {"settings", "describe", "get", "model"}, {"help", "status", "json"}, {"models", "refresh", "a", "b"}, {"models", "--describe"}} {
		if _, err := parse(arguments); err == nil {
			t.Errorf("accepted %q", arguments)
		}
	}
	if options, err = parse([]string{"settings", "describe", "--all"}); err != nil || !options.Describe || !options.All {
		t.Fatal(options, err)
	}
	if options, err = parse([]string{"help", "json", "prompt"}); err != nil || options.Topic != "json" || options.TopicDetail != "prompt" {
		t.Fatal(options, err)
	}
	if options, err = parse([]string{"models", "refresh", "local", "--json"}); err != nil || !options.Refresh || options.Provider != "local" {
		t.Fatal(options, err)
	}
}

// TestSettingExamples protects the example write that "uio settings get" ends with: lists, maps and quoted keys come out in a form a shell accepts unchanged.
func TestSettingExamples(t *testing.T) {
	for _, entry := range append(models.Registry(defaultCatalog()), config.RecordFields()...) {
		example := settingExample(entry)
		if !strings.HasPrefix(example, "uio settings set ") {
			t.Fatal(example)
		}
	}
	for key, want := range map[string]string{
		"tools.executable_hints":                   "uio settings set tools.executable_hints git,gh",
		`models."local/qwen3".effort_map`:          `uio settings set 'models."local/qwen3".effort_map' low=low,high=high`,
		"providers.local.api_key_env":              "uio settings set providers.local.api_key_env LOCAL_SERVER_KEY",
		"providers.local.chat.parallel_tool_calls": "uio settings set providers.local.chat.parallel_tool_calls true",
	} {
		entry := findEntry(t, key)
		if got := settingExample(entry); got != want {
			t.Errorf("%s: got %s, want %s", key, got, want)
		}
	}
}

// findEntry describes key the way "uio settings get" does: a record field for any record name, or else a setting of the default catalog.
func findEntry(t *testing.T, key string) config.Entry {
	t.Helper()
	parts, err := config.ParseKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if entry, ok := config.RecordField(parts); ok {
		return entry
	}
	for _, entry := range models.Registry(defaultCatalog()) {
		if entry.Key == key {
			return entry
		}
	}
	t.Fatalf("no setting %s", key)
	return config.Entry{}
}
