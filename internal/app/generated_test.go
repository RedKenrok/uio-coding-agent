package app

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/models"
)

// update rewrites the generated files instead of comparing them; "go generate ./internal/app" sets it.
var update = flag.Bool("update", false, "rewrite the shell completions and generated reference sections")

// TestGeneratedFiles protects the generated files: the shell completions and two reference sections come from the command table and the settings registry, and comparing them here keeps them from drifting when either changes.
func TestGeneratedFiles(t *testing.T) {
	root := filepath.Join("..", "..")
	for path, content := range map[string]string{
		"completions/uio.bash": bashCompletion(commandTable),
		"completions/_uio":     zshCompletion(commandTable),
		"completions/uio.fish": fishCompletion(commandTable),
		"man/uio.1":            manPage(commandTable),
	} {
		checkGenerated(t, filepath.Join(root, path), func(string) string { return content })
	}
	checkGenerated(t, filepath.Join(root, "docs/reference/commands.md"), func(document string) string {
		document = replaceSection(t, document, "## Command list", commandList())
		document = replaceSection(t, document, "## Prompt options", promptOptionsBlock())
		document = replaceSection(t, document, "## Command reference", commandReferenceSection())
		return document
	})
	checkGenerated(t, filepath.Join(root, "docs/reference/settings.md"), func(document string) string {
		return replaceSection(t, document, "## Built-in scalar and limit defaults", defaultsTable())
	})
}

// TestManPageKeepsQuotes protects the quotes of the syntax lines: uio refuses several loose words, and a macro of the manual page drops an unescaped quote without a message.
func TestManPageKeepsQuotes(t *testing.T) {
	page := manPage(commandTable)
	if !strings.Contains(page, ".B uio \\(dqPROMPT\\(dq\n") {
		t.Error("the synopsis does not show the quotes around PROMPT")
	}
	for line := range strings.Lines(page) {
		if strings.Contains(line, "\"") && !strings.HasPrefix(line, ".TH ") {
			t.Errorf("unescaped quote in %q", line)
		}
	}
}

// TestDocumentedFormsMatchTheTable protects the usage lines that the reference repeats in its text blocks: each line that starts with "uio " followed by a command word must be one of the forms the command table prints, so a changed form cannot leave an old copy behind.
func TestDocumentedFormsMatchTheTable(t *testing.T) {
	document, err := os.ReadFile(filepath.Join("..", "..", "docs", "reference", "commands.md"))
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	words := map[string]bool{}
	for _, candidate := range commandTable {
		for _, form := range forms(candidate.Help) {
			known[form] = true
		}
		words[candidate.Name] = true
	}
	inText := false
	for number, line := range strings.Split(string(document), "\n") {
		switch {
		case line == "```text":
			inText = true
		case line == "```":
			inText = false
		case inText:
			fields := strings.Fields(line)
			// Example output and prompts also start with "uio"; only a line naming a command word is a usage line.
			if len(fields) < 2 || fields[0] != "uio" || !words[fields[1]] {
				continue
			}
			if !known[line] {
				t.Errorf("docs/reference/commands.md:%d: %q is not a form of the command table", number+1, line)
			}
		}
	}
}

// checkGenerated compares a generated file with what generate makes of its current content, and rewrites the file instead when the update flag is set.
func checkGenerated(t *testing.T, path string, generate func(current string) string) {
	t.Helper()
	current, err := os.ReadFile(path)
	if err != nil {
		if *update && os.IsNotExist(err) {
			current = nil
		} else {
			t.Fatal(err)
		}
	}
	want := generate(string(current))
	if want == string(current) {
		return
	}
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(want), 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Errorf("%s differs from the command table or settings registry; run \"go generate ./internal/app\"", path)
}

// replaceSection replaces the body of a generated level-2 section, from its heading to the next level-2 heading.
func replaceSection(t *testing.T, document, heading, body string) string {
	t.Helper()
	start := strings.Index(document, "\n"+heading+"\n")
	if start < 0 {
		t.Fatalf("missing generated section %q", heading)
	}
	start += len(heading) + 2
	end := strings.Index(document[start:], "\n## ")
	if end < 0 {
		end = len(document) - start
	}
	return document[:start] + "\n" + body + document[start+end:]
}

// commandList is the reference table of command forms, in table order.
func commandList() string {
	var builder strings.Builder
	builder.WriteString("Generated from the command table; `uio help COMMAND` prints the same forms with details.\n\n| Command | Purpose |\n| --- | --- |\n")
	for _, candidate := range commandTable {
		if candidate.Hidden {
			continue
		}
		var quoted []string
		for _, form := range forms(candidate.Help) {
			// A pipe inside a table cell ends the cell unless escaped, even in a code span.
			quoted = append(quoted, "`"+strings.ReplaceAll(form, "|", `\|`)+"`")
		}
		purpose := strings.ToUpper(candidate.Summary[:1]) + candidate.Summary[1:] + "."
		if len(candidate.Aliases) > 0 {
			purpose += " Alias: `" + strings.Join(candidate.Aliases, "`, `") + "`."
		}
		fmt.Fprintf(&builder, "| %s | %s |\n", strings.Join(quoted, "<br>"), purpose)
	}
	return builder.String()
}

// promptOptionsBlock renders the prompt help text from the command table inside a text code fence.
func promptOptionsBlock() string {
	promptCommand := findCommand(commandTable, "prompt")
	if promptCommand == nil {
		return ""
	}
	return "Generated from the command table (`uio help prompt`).\n\n```text\n" + strings.TrimRight(promptCommand.Help, "\n") + "\n```\n"
}

// commandReferenceSection renders the usage forms and help body of every non-hidden subcommand directly from the command table.
func commandReferenceSection() string {
	var builder strings.Builder
	builder.WriteString("Generated from the command table (`uio help COMMAND`).\n")
	for _, candidate := range commandTable {
		if candidate.Hidden || candidate.Name == "prompt" {
			continue
		}
		head, body, _ := strings.Cut(strings.TrimRight(candidate.Help, "\n"), "\n\n")
		fmt.Fprintf(&builder, "\n### `%s`\n\n```text\n%s\n```\n", candidate.Name, head)
		if body != "" {
			fmt.Fprintf(&builder, "\n```\n%s\n```\n", body)
		}
	}
	return builder.String()
}

// defaultsTable lists every everyday setting with the value a new conversation gets and the same summary "uio settings get KEY" prints.
func defaultsTable() string {
	var builder strings.Builder
	builder.WriteString("Generated from the settings registry. Values describe a new conversation without overrides; model metadata and provider defaults are separate transport records. `uio settings get KEY` prints the same purpose with the choices or range a setting accepts.\n\n| Key | Type | Default | Scope | Purpose |\n| --- | --- | --- | --- | --- |\n")
	for _, entry := range models.Registry(defaultCatalog()) {
		if catalogKey(entry.Key) {
			continue
		}
		value := "`" + valueLabel(entry.Effective) + "`"
		if entry.Source.Kind == "derived" {
			value = entry.Source.Detail
		}
		fmt.Fprintf(&builder, "| `%s` | %s | %s | %s | %s |\n", entry.Key, entry.Type, value, entry.Scope, entry.Summary)
	}
	return builder.String()
}

// forms returns the usage lines that start a help text. An indented line continues the form above it, and text after two spaces is a note rather than part of the form.
func forms(help string) []string {
	head, _, _ := strings.Cut(help, "\n\n")
	var result []string
	for _, line := range strings.Split(head, "\n") {
		if strings.HasPrefix(line, " ") && len(result) > 0 {
			result[len(result)-1] += " " + strings.TrimSpace(line)
			continue
		}
		form, _, _ := strings.Cut(line, "  ")
		result = append(result, form)
	}
	return result
}
