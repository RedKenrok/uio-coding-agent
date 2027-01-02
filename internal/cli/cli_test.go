package cli

import (
	"strings"
	"testing"
	"time"
)

// testLookup is a minimal command table for the parser tests. The real table lives in internal/app, whose tests cover the full grammar; these tests pin the parser's own rules.
func testLookup(word string) *Spec {
	for _, spec := range []Spec{
		{Name: "prompt", Implicit: true, Flags: With("--name", "--conversation", "--file", "--edit", "--json", "--max-steps"), Args: PromptArgs},
		{Name: "version", Implicit: true, Flags: With("--version"), Args: NoArgs},
		{Name: "help", Args: HelpArgs},
		{Name: "list", Aliases: []string{"ls"}, Flags: []string{"--json"}, Args: NoArgs},
		{Name: "pick", Flags: []string{"--at"}, Unique: true, Args: Optional(SetNewName)},
		{Name: "sweep", Flags: []string{"--older-than", "--dry-run"}, Args: NoArgs},
	} {
		if spec.Name == word || len(spec.Aliases) > 0 && spec.Aliases[0] == word {
			return &spec
		}
	}
	return nil
}

// TestCommandWordsAndPrompts protects how the first argument is read: it selects a command only when it is exactly a command word, and everything after -- is the prompt.
func TestCommandWordsAndPrompts(t *testing.T) {
	for _, testCase := range []struct {
		arguments     []string
		command, text string
	}{
		{[]string{"hello world"}, "prompt", "hello world"},
		{[]string{"--", "fix", "the", "tests"}, "prompt", "fix the tests"},
		{[]string{"--", "list"}, "prompt", "list"},
		{[]string{"ls"}, "list", ""},
		{[]string{"prompt"}, "prompt", "prompt"},
		{[]string{"--version", "-v"}, "version", ""},
	} {
		options, err := Parse(testCase.arguments, testLookup)
		if err != nil || options.Command != testCase.command || options.Prompt != testCase.text {
			t.Errorf("%q: %+v %v", testCase.arguments, options, err)
		}
	}
}

// TestFlagErrors protects the wording of the parse errors, which name the flag or command at fault.
func TestFlagErrors(t *testing.T) {
	for _, testCase := range []struct {
		arguments []string
		want      string
	}{
		{[]string{"fix", "the", "tests"}, "quote the prompt"},
		{[]string{"--json", "list"}, "list is a command, so it is not sent as a prompt"},
		{[]string{"--name", "a", "ls"}, "uio -- ls"},
		{[]string{"--bogus"}, "unknown option --bogus"},
		{[]string{"--name"}, "--name requires a value"},
		{[]string{"list", "--name", "a"}, "invalid options for list"},
		{[]string{"list", "--at", "3"}, "--at requires fork"},
		{[]string{"list", "extra"}, "invalid arguments for list"},
		{[]string{"--max-steps", "-1", "x"}, "--max-steps must be a whole number from 0"},
		{[]string{"-q", "--verbose", "x"}, "conflicting verbosity selections"},
		{[]string{"pick", "--at", "1", "--at", "2"}, "duplicate --at"},
		{[]string{"list", "--", "x"}, "prompt must be one argument"},
	} {
		if _, err := Parse(testCase.arguments, testLookup); err == nil || !strings.Contains(err.Error(), testCase.want) {
			t.Errorf("%q: %v, want %q", testCase.arguments, err, testCase.want)
		}
	}
}

// TestHelpFlagNamesTheCommand protects that -h and --help anywhere before -- ask for help about the command word, even when the rest of the line would be invalid for it.
func TestHelpFlagNamesTheCommand(t *testing.T) {
	for _, testCase := range []struct {
		arguments []string
		topic     string
	}{
		{[]string{"--help"}, ""},
		{[]string{"ls", "--json", "-h"}, "list"},
		{[]string{"fix the tests", "--help"}, ""},
		{[]string{"help", "list"}, "list"},
	} {
		options, err := Parse(testCase.arguments, testLookup)
		if err != nil || options.Command != "help" || options.Topic != testCase.topic {
			t.Errorf("%q: %+v %v", testCase.arguments, options, err)
		}
	}
	if options, err := Parse([]string{"--", "-h"}, testLookup); err != nil || options.Command != "prompt" {
		t.Error("prompt after -- treated as help", options, err)
	}
}

// TestRestoreKeepsAnExplicitEmptyName protects that an empty name argument still counts as given, which clears the name instead of keeping it.
func TestRestoreKeepsAnExplicitEmptyName(t *testing.T) {
	var options Options
	if err := RestoreArgs(&options, []string{"abc", ""}); err != nil || !options.NewNameSet || options.NewName != "" || options.Conversation != "abc" {
		t.Fatal(options, err)
	}
	options = Options{}
	if err := RestoreArgs(&options, []string{"abc"}); err != nil || options.NewNameSet {
		t.Fatal(options, err)
	}
}

// TestParseMoment protects the dates and ages that --since and --older-than accept.
func TestParseMoment(t *testing.T) {
	location := time.FixedZone("CET", 3600)
	now := time.Date(2026, 3, 31, 15, 0, 0, 0, location)
	for value, want := range map[string]time.Time{
		"2026-03-01": time.Date(2026, 3, 1, 0, 0, 0, 0, location),
		"0":          now,
		"12h":        time.Date(2026, 3, 31, 3, 0, 0, 0, location),
		"7d":         time.Date(2026, 3, 24, 15, 0, 0, 0, location),
		"2w":         time.Date(2026, 3, 17, 15, 0, 0, 0, location),
	} {
		if got, err := ParseMoment("--since", value, now); err != nil || !got.Equal(want) {
			t.Error(value, got, err)
		}
	}
	for _, value := range []string{"", "7", "d", "-7d", "+7d", "1m", "7y", "yesterday", "2026-13-01"} {
		if _, err := ParseMoment("--since", value, now); err == nil || !strings.Contains(err.Error(), "--since") {
			t.Error(value, err)
		}
	}
}

// TestOlderThanAge protects the age that --older-than accepts: a whole number of days or hours, or zero alone, within the bound of the retention settings.
func TestOlderThanAge(t *testing.T) {
	for value, hours := range map[string]int{"0": 0, "0d": 0, "12h": 12, "7d": 168, "1d": 24, "2w": 336, "365000d": 8760000} {
		options, err := Parse([]string{"sweep", "--older-than", value}, testLookup)
		if err != nil || options.OlderThanHours == nil || *options.OlderThanHours != hours {
			t.Errorf("%q: %v %v", value, options.OlderThanHours, err)
		}
	}
	for _, value := range []string{"", "7", "d", "-1d", "+1d", "1.5d", "7m", "7 d", "1D", "365001d", "99999999999999999999h", "768614336404564651d", "384307168202282326d"} {
		if _, err := Parse([]string{"sweep", "--older-than", value}, testLookup); err == nil || !strings.Contains(err.Error(), "--older-than") {
			t.Errorf("%q was accepted or refused without naming the flag: %v", value, err)
		}
	}
	if options, err := Parse([]string{"sweep"}, testLookup); err != nil || options.OlderThanHours != nil {
		t.Fatal("cleanup without --older-than must use the settings", options.OlderThanHours, err)
	}
	if _, err := Parse([]string{"list", "--older-than", "1d"}, testLookup); err == nil || err.Error() != "--older-than requires cleanup" {
		t.Fatal(err)
	}
}

// TestStandardFlagSyntax protects --name=value (including values starting with '-'), attached short values (-cREF, -fPATH), and grouped short booleans (-eq, -qv).
func TestStandardFlagSyntax(t *testing.T) {
	options, err := Parse([]string{"--name=work", "--max-steps=7", "-fnote.txt", "-eq", "hello"}, testLookup)
	if err != nil {
		t.Fatal(err)
	}
	if options.Name != "work" || options.Overrides.MaxSteps == nil || *options.Overrides.MaxSteps != 7 || len(options.Files) != 1 || options.Files[0] != "note.txt" || !options.Edit || options.Overrides.Verbosity != "quiet" || options.Prompt != "hello" {
		t.Fatalf("unexpected parsed options: %+v", options)
	}
	// Values starting with '-' work in --name=value and -cREF forms.
	dashOptions, err := Parse([]string{"--name=-dash", "hello"}, testLookup)
	if err != nil || dashOptions.Name != "-dash" {
		t.Fatalf("expected --name=-dash to parse, got %+v %v", dashOptions, err)
	}
	shortConv, err := Parse([]string{"-c-ref", "hello"}, testLookup)
	if err != nil || shortConv.Conversation != "-ref" {
		t.Fatalf("expected -c-ref to parse, got %+v %v", shortConv, err)
	}
	// Grouped conflicting verbosity (-qv) still reports the existing conflict error.
	if _, err := Parse([]string{"-qv", "hello"}, testLookup); err == nil || !strings.Contains(err.Error(), "conflicting verbosity selections") {
		t.Fatalf("expected conflicting verbosity error for -qv, got %v", err)
	}
	// A boolean flag refuses an inline =value.
	if _, err := Parse([]string{"--json=true", "hello"}, testLookup); err == nil || !strings.Contains(err.Error(), "takes no value") {
		t.Fatalf("expected takes no value for --json=true, got %v", err)
	}
}
