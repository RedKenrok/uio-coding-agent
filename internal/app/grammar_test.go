package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
)

// parse parses arguments against the real command table, as the application does.
func parse(arguments []string) (cli.Options, error) {
	return cli.Parse(arguments, grammar(commandTable))
}

// TestGrammar protects the basic accept and reject rules of the command line: prompt words need no quoting after --, a stray word is rejected rather than treated as a prompt, and flags that exclude each other are refused.
func TestGrammar(t *testing.T) {
	good := [][]string{{"hello world"}, {"--", "fix", "the", "tests"}, {"--name", "a", "hello"}, {"history", "-c", "thing", "--events"}, {"continue", "-"}, {"clear"}, {"--version", "--verbose"}, {"--tools=off", "hello"}, {"--set", "checks.commands=", "hello"}}
	for _, arguments := range good {
		if _, err := parse(arguments); err != nil {
			t.Errorf("%q: %v", arguments, err)
		}
	}
	bad := [][]string{{"fix", "the", "tests"}, {"clear", "the", "cache"}, {"status", "extra"}, {"name"}, {"-c", "a", "--new", "hello"}, {"--new", "--name", "a", "hello"}, {"--name"}, {"--max-steps", "-1", "hello"}, {"--timeout", "soon", "hello"}, {"--bogus", "hello"}, {"history", "--new"}, {"--version", "hello"}}
	for _, arguments := range bad {
		if _, err := parse(arguments); err == nil {
			t.Errorf("accepted %q", arguments)
		}
	}
	options, err := parse([]string{"--", "status"})
	if err != nil || options.Command != "prompt" || options.Prompt != "status" {
		t.Fatal(options, err)
	}
}

// TestMaintenanceGrammar protects the argument and flag rules of fork, delete, restore and cleanup, including the bounds of --at and the rule that each flag belongs to one command.
func TestMaintenanceGrammar(t *testing.T) {
	for _, arguments := range [][]string{{"fork"}, {"fork", "branch", "--at", "42"}, {"delete", "abc"}, {"delete", "abc", "--purge"}, {"restore", "abc", ""}, {"restore", "abc", "new name"}, {"cleanup", "--dry-run"}, {"cleanup", "--older-than", "7d", "--dry-run", "--json"}, {"cleanup", "--older-than", "0"}, {"--", "gc"}} {
		if _, err := parse(arguments); err != nil {
			t.Errorf("%q: %v", arguments, err)
		}
	}
	for _, arguments := range [][]string{{"fork", "a", "b"}, {"fork", "--at", ""}, {"delete"}, {"restore"}, {"cleanup", "extra"}, {"status", "--dry-run"}, {"delete", "a", "--at", "1"}, {"fork", "--name", "a"}, {"cleanup", "--purge"}, {"restore", "a", "--purge"}, {"restore", "a", "--name", "b"}, {"restore", "a", "b", "c"}, {"gc"}, {"gc", "--dry-run"}, {"cleanup", "--older-than", "7"}, {"delete", "a", "--older-than", "1d"}} {
		if _, err := parse(arguments); err == nil {
			t.Errorf("accepted %q", arguments)
		}
	}
	options, err := parse([]string{"restore", "abc", ""})
	if err != nil || !options.NewNameSet || options.NewName != "" || options.Conversation != "abc" {
		t.Fatal(options, err)
	}
}

// TestSettingsAndVerbosityGrammar protects the forms of the settings command and the verbosity flags, which must not mix with each other or with writes.
func TestSettingsAndVerbosityGrammar(t *testing.T) {
	for _, arguments := range [][]string{{"settings"}, {"settings", "get", "model", "--json"}, {"settings", "--conversation", "abc"}, {"settings", "set", "--scope", "project", "tools.executable_hints", "[]"}, {"settings", "unset", "effort"}, {"-q", "hello"}, {"-q", "--quiet", "hello"}} {
		if _, err := parse(arguments); err != nil {
			t.Errorf("%q: %v", arguments, err)
		}
	}
	for _, arguments := range [][]string{{"settings", "set", "model"}, {"settings", "unset", "effort", "extra"}, {"settings", "set", "effort", "'low'", "--model", "foo"}, {"settings", "get", "model", "--scope", "project"}, {"settings", "--scope", "global"}, {"-q", "-v", "hello"}, {"--verbosity", "quiet", "hello"}} {
		if _, err := parse(arguments); err == nil {
			t.Errorf("accepted %q", arguments)
		}
	}
	options, err := parse([]string{"--", "settings"})
	if err != nil || options.Command != "prompt" || options.Prompt != "settings" {
		t.Fatal(options, err)
	}
}

// TestDelegationFlagsAndMixedWrites protects the subagent flags: an empty value is a real choice that selects the provider default, and the flags cannot be combined with a settings write.
func TestDelegationFlagsAndMixedWrites(t *testing.T) {
	for _, arguments := range [][]string{
		{"--subagent-model", "openai/gpt-6-sol", "--subagent-effort", "", "task"},
		{"settings", "--subagent-effort", ""},
	} {
		options, err := parse(arguments)
		if err != nil || options.Overrides.SubagentEffort == nil || *options.Overrides.SubagentEffort != "" {
			t.Fatal(options, err)
		}
	}
	for _, flag := range []string{"--subagent-model", "--subagent-effort"} {
		if _, err := parse([]string{"settings", "set", "effort", "\"low\"", flag, ""}); err == nil {
			t.Fatal("mixed write accepted", flag)
		}
	}
}

// TestThemeIsNotAFlag protects the decision that the theme is a setting only, so a --theme flag stays unknown.
func TestThemeIsNotAFlag(t *testing.T) {
	if _, err := parse([]string{"--theme", "dark", "hello"}); err == nil {
		t.Fatal("--theme accepted")
	}
}

// TestHelpCommandAndFlags protects every way to ask for help: the help command, --help and -h after any command, and the escape that makes help a plain prompt word.
func TestHelpCommandAndFlags(t *testing.T) {
	for _, testCase := range []struct {
		arguments []string
		topic     string
	}{
		{[]string{"help"}, ""},
		{[]string{"help", "settings"}, "settings"},
		{[]string{"--help"}, ""},
		{[]string{"settings", "set", "--help"}, "settings"},
		{[]string{"compact", "-h"}, "compact"},
		{[]string{"list", "-h"}, "list"},
		{[]string{"fix the tests", "--help"}, ""},
	} {
		options, err := parse(testCase.arguments)
		if err != nil || options.Command != "help" || options.Topic != testCase.topic {
			t.Errorf("%q: %+v %v", testCase.arguments, options, err)
		}
	}
	if _, err := parse([]string{"help", "a", "b"}); err == nil {
		t.Error("extra help argument accepted")
	}
	if options, err := parse([]string{"--", "help"}); err != nil || options.Command != "prompt" || options.Prompt != "help" {
		t.Error("prompt after -- treated as help", options, err)
	}
}

// TestCompactGrammar protects the rule that compact takes an optional focus note and no options besides -c and --json, so the actions and generation options of the earlier review workflow stay usage errors.
func TestCompactGrammar(t *testing.T) {
	for _, arguments := range [][]string{{"compact"}, {"compact", "--json"}, {"compact", "keep the migration findings"}, {"compact", "-c", "main", "keep the migration findings", "--json"}} {
		if _, err := parse(arguments); err != nil {
			t.Fatal(arguments, err)
		}
	}
	for _, arguments := range [][]string{{"compact", "one", "two"}, {"compact", "--list"}, {"compact", "--show", "id"}, {"compact", "--accept", "id"}, {"compact", "--discard", "id"}, {"compact", "--at", "12"}, {"compact", "--model", "fake/echo"}, {"compact", "--effort", "low"}, {"compact", "--max-tokens", "10"}, {"compact", "--timeout", "60"}, {"compact", "--tools=off"}} {
		if _, err := parse(arguments); err == nil {
			t.Fatal("accepted", arguments)
		}
	}
}

// TestCommandTableIsComplete protects the table as the only list of commands: every command has a help topic and summary, every flag it names exists, and "uio help" mentions it.
func TestCommandTableIsComplete(t *testing.T) {
	words := map[string]bool{}
	for _, candidate := range commandTable {
		if candidate.Help == "" || candidate.Summary == "" || candidate.Args == nil || candidate.run == nil {
			t.Errorf("%s is missing help, summary, arguments or a handler", candidate.Name)
		}
		for _, word := range append([]string{candidate.Name}, candidate.Aliases...) {
			if words[word] {
				t.Errorf("%s is listed twice", word)
			}
			words[word] = true
		}
		for _, name := range candidate.Flags {
			if !slices.ContainsFunc(cli.Flags, func(flag cli.Flag) bool { return flag.Names[0] == name }) {
				t.Errorf("%s accepts unknown flag %s", candidate.Name, name)
			}
		}
		if !candidate.Implicit && !candidate.Hidden && !strings.Contains(overview, candidate.Name) {
			t.Errorf("the overview does not mention %s", candidate.Name)
		}
	}
}

// TestHistoryGrammar protects the forms of history, status and list: several references only with history --runs, -c for the other views, --reasoning only with the transcript, and rejection of removed forms.
func TestHistoryGrammar(t *testing.T) {
	options, err := parse([]string{"history", "--runs", "a", "b", "--json"})
	if err != nil || options.HistoryView != "runs" || strings.Join(options.Conversations, ",") != "a,b" || options.Conversation != "a" || !options.JSON {
		t.Fatal(options, err)
	}
	if options, err = parse([]string{"history", "--reasoning", "-c", "a"}); err != nil || options.HistoryView != "reasoning" || options.Conversation != "a" {
		t.Fatal(options, err)
	}
	if options, err = parse([]string{"history", "--runs"}); err != nil || len(options.Conversations) != 0 || options.HistoryView != "runs" {
		t.Fatal(options, err)
	}
	if options, err = parse([]string{"history", "--events", "-c", "a"}); err != nil || options.HistoryView != "events" || options.Conversation != "a" {
		t.Fatal(options, err)
	}
	if options, err = parse([]string{"status", "--requests", "-c", "a"}); err != nil || options.Conversation != "a" || !options.Requests {
		t.Fatal(options, err)
	}
	if options, err = parse([]string{"list", "--active", "--name", "worker"}); err != nil || !options.Active || options.Name != "worker" {
		t.Fatal(options, err)
	}
	for _, arguments := range [][]string{
		{"history", "usage"},
		{"history", "events"},
		{"history", "runs"},
		{"history", "checks"},
		{"history", "a"},
		{"history", "--events", "a"},
		{"history", "--runs", "a", "-c", "b"},
		{"history", "--events", "--reasoning"},
		{"history", "--events", "--runs"},
		{"history", "--settings"},
		{"history", "--runs", "--settings"},
		{"history", "--events", "--settings", "--limit", "1"},
		{"history", "--runs", ""},
		{"usage", "-c", "a"},
		{"usage", "--current"},
		{"usage", "--reasoning"},
		{"usage", "cache", "--by", "day"},
		{"diff", "--current"},
		{"cleanup", "--usage"},
		{"continue"},
		{"continue", "--project"},
		{"list", "--name", "worker"},
		{"status", "--requests", "--files"},
		{"status", "--requests", "--instructions"},
		{"ps"},
		{"ls"},
		{"context"},
		{"trust", "remove"},
		{"trust", "--remove", "x"},
		{"settings", "--describe"},
	} {
		if _, err := parse(arguments); err == nil {
			t.Errorf("accepted %q", arguments)
		}
	}
}
